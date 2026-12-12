// Command spot runs coding agents and builds on a shared GCP Spot VM.
package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"google.golang.org/api/compute/v1"
)

const usage = `spot runs coding agents and builds on a shared GCP Spot VM.

  spot claude|codex|agy|opencode [name] [-- args]  new session: worktree on the VM from HEAD, harness in tmux
  spot shell [name] [-- args]                      new session like the above, with a bash shell instead of a harness
  spot adopt [harness] [id] [name] [-- args]       move a Claude, Codex or opencode conversation and the working tree to a new session
  spot claude|codex|agy|opencode|shell <session>   on an existing session: another harness next to its own, same worktree
  spot attach [name] [harness]                     reattach from any terminal; wakes the VM and resumes the conversation
  spot close <name> <harness>                      end a harness that runs next to the session's own
  spot pick                                        ask what to run in this terminal (the command of spot's iTerm profile)
  spot ls                                          sessions of the current repository: running, stopped or exited
  spot rm <name>                                   discard a session's worktree and branch on the VM (and its dedicated VM)
  spot run [--] <cmd...>                           run a command on the VM against the current working tree
  spot open <vm-port> [local-port]                 forward a VM port to the Mac and open it in the browser
  spot up | status                                 start or inspect the VM
  spot down | restart [--force]                    stop, or stop and start, the VM; refuses while a terminal is attached
  spot ssh [cmd]                                   shell on the VM
  spot ssh <name>                                  shell in the session's worktree, on its dedicated VM if it has one
  spot login claude|codex|agy|opencode             sign a harness in on the VM (once)
  spot sync-config                                 copy the harnesses' settings, instructions and skills to the VM
  spot secret set <NAME> [--global]                store an API key in the Keychain (prompt, or piped) for this
                                                   repository's sessions, or every session; they get it as $NAME
  spot secret rm <NAME> [--global] | ls            remove one, or list their names
  spot auth < key.json                             store the service account key in the login Keychain
  spot <harness>|shell|adopt --dedicated ...       start the session on a new VM of its own (for benchmarks)
  spot <command> --dedicated <id>                  run the command on that dedicated VM (IDs from spot ls)
  spot rm --dedicated <id>                         delete a dedicated VM, its disk and everything on it

While attached, ports listening on the VM (1024-10000) are forwarded to the
same localhost port on the Mac. On the VM, gh browse and other commands using
BROWSER open web links on the Mac. The Mac's cua-driver is available to the
agent on the VM, and images on the Mac's clipboard paste with Ctrl-V. The VM
stops itself after idle_minutes without activity.
Config: ~/.config/spot/config.json. Log: ~/.config/spot/log/spot.log.
`

// App holds what every command needs.
type App struct {
	cfg       Config
	dir       string
	sshConfig string
	gce       *compute.Service
	exe       string // this binary, for the SSH ProxyCommand
	// allowStart lets ensureUp start a stopped VM; a reconnect clears it
	// until it knows the VM was preempted or the user asked.
	allowStart bool
	created    bool   // ensureUp created the VM, which then gets the harness config
	dedicated  string // the ID of the dedicated VM worked on (see dedicated.go)
	// newDedicated lets ensureUp create the dedicated VM; a deleted one
	// stays deleted.
	newDedicated bool
	// newHelper is a harness and its arguments to start next to the
	// session's own once attached; helper is the one attached to
	// (helpers.go). another starts a helper even for the session's own
	// harness (spot pick).
	newHelper  []string
	helper     string
	another    bool
	itermReady bool // spot's iTerm profile is written (iterm.go)
	// notices, when set, receives what say prints, for the next command
	// to show (cleanup.go).
	notices string
}

func (a *App) say(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	logger.Info("say", "msg", msg)
	fmt.Fprintln(os.Stderr, "spot: "+msg)
	if a.notices != "" {
		if f, err := os.OpenFile(a.notices, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
			_, _ = fmt.Fprintln(f, "spot: "+msg)
			_ = f.Close()
		}
	}
}

func shellQuote(s string) string {
	if s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_./=:@,+") == "" {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func shellJoin(args []string) string {
	quoted := make([]string, len(args))
	for i, s := range args {
		quoted[i] = shellQuote(s)
	}
	return strings.Join(quoted, " ")
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGHUP, syscall.SIGTERM)
	start := time.Now()
	code, err := run(ctx, os.Args[1:])
	stop()
	if err != nil && code == 0 {
		code = 1
	}
	logger.Info("exit", "code", code, "err", err, "took", time.Since(start).Round(time.Millisecond))
	if err != nil {
		fmt.Fprintln(os.Stderr, "spot:", err)
	}
	os.Exit(code)
}

func run(ctx context.Context, args []string) (int, error) {
	if len(args) == 0 || slices.Contains([]string{"-h", "--help", "help"}, args[0]) {
		fmt.Print(usage)
		return 0, nil
	}
	dir, err := configDir()
	if err != nil {
		return 1, err
	}
	setupLog(dir, args)
	logger.Info("start", "args", args)
	if len(args) == 1 && args[0] == "pick" {
		return runPick(ctx, dir)
	}
	// The clicked text is no flag, whatever it says.
	isLink := len(args) == 3 && args[0] == "link"
	var dedicated bool
	var dedicatedID string
	if !isLink {
		if args, dedicated, dedicatedID, err = cutDedicated(args); err != nil {
			return 2, err
		}
	}
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return 2, nil
	}
	cfg, err := loadConfig(dir)
	if err != nil {
		return 1, fmt.Errorf("config: %w", err)
	}
	switch {
	case args[0] == "auth" && len(args) == 1:
		return 0, storeKey(ctx, cfg, dir, os.Stdin)
	case args[0] == "tunnel" && len(args) == 5:
		// The SSH ProxyCommand; not for people. It names the VM itself, so a
		// config edit cannot redirect a running attach to another VM.
		if err := tunnel(ctx, dir, args[1], args[2], args[3], args[4]); err != nil {
			return 1, err
		}
		return 0, nil
	case args[0] == "token" && len(args) == 2:
		// Refreshes the cached token for a spot whose binary was replaced
		// (replaced.go); not for people.
		if _, err := newTokenSource(ctx, args[1], dir).Token(); isAuthError(err) {
			return refusedCode, err
		} else if err != nil {
			return 1, err
		}
		return 0, nil
	}
	exe, err := os.Executable()
	if err != nil {
		return 1, err
	}
	if isLink {
		// Run by iTerm for a Cmd-click in a spot pane (link.go); not for people.
		a := &App{cfg: cfg, dir: dir, sshConfig: filepath.Join(dir, "ssh_config"), exe: exe}
		if err := a.link(args[1], args[2]); err != nil {
			return 1, err
		}
		return 0, nil
	}
	gce, err := newCompute(ctx, cfg, dir)
	if err != nil {
		return 1, err
	}
	a := &App{cfg: cfg, dir: dir, sshConfig: filepath.Join(dir, "ssh_config"), gce: gce, exe: exe, allowStart: true,
		another: ctx.Value(anotherKey{}) != nil}
	if dedicated {
		a.useDedicated(cmp.Or(dedicatedID, newDedicatedID()))
		a.newDedicated = dedicatedID == ""
	}
	cmd, rest := args[0], args[1:]
	if cmd == "sweep" && len(rest) == 0 && !dedicated {
		// Started by startSweep; not for people.
		return 0, a.sweepDedicated(ctx)
	}
	if cmd == "push-secrets" && len(rest) == 1 {
		// Run by a spot whose binary was replaced (replaced.go); not for people.
		return 0, a.pushSecrets(rest[0])
	}
	a.showNotices()
	a.startSweep()

	switch {
	case slices.Contains(harnesses, cmd):
		var name string
		if len(rest) > 0 && rest[0] != "--" {
			name, rest = rest[0], rest[1:]
		}
		if len(rest) > 0 && rest[0] == "--" {
			rest = rest[1:]
		}
		if name != "" {
			if err := checkName(name); err != nil {
				return 2, err
			}
		}
		return 0, a.startSession(ctx, cmd, name, rest)
	case cmd == "adopt":
		var harness, id, name string
		if len(rest) > 0 && slices.Contains(harnesses, rest[0]) {
			harness, rest = rest[0], rest[1:]
		}
		if len(rest) > 0 && validID.MatchString(rest[0]) {
			id, rest = rest[0], rest[1:]
		}
		if len(rest) > 0 && rest[0] != "--" {
			name, rest = rest[0], rest[1:]
			if err := checkName(name); err != nil {
				return 2, err
			}
		}
		if len(rest) > 0 && rest[0] == "--" {
			rest = rest[1:]
		}
		return 0, a.adopt(ctx, harness, id, name, rest)
	case cmd == "close" && len(rest) == 2:
		if err := checkName(rest[0]); err != nil {
			return 2, err
		}
		r, err := currentRepo()
		if err != nil {
			return 1, err
		}
		if id := a.dedicatedID(r, rest[0]); id != "" {
			a.useDedicated(id)
		}
		if err := a.ensureUp(ctx); err != nil {
			return 1, err
		}
		return 0, a.closeHelper(r, rest[0], rest[1])
	case cmd == "attach" && len(rest) <= 2:
		r, err := currentRepo()
		if err != nil {
			return 1, err
		}
		name := ""
		if len(rest) >= 1 {
			name = rest[0]
			if err := checkName(name); err != nil {
				return 2, err
			}
			if id := a.dedicatedID(r, name); id != "" {
				a.useDedicated(id)
			}
		}
		if err := a.ensureUp(ctx); err != nil {
			return 1, err
		}
		if name == "" {
			if name, err = a.pickSession(r); err != nil {
				return 1, err
			}
		}
		if len(rest) == 2 {
			if err := a.chooseHelper(r, name, rest[1]); err != nil {
				return 1, err
			}
		}
		return 0, a.attachLoop(ctx, r, name)
	case cmd == "rm" && len(rest) == 0 && a.dedicated != "":
		return 0, a.deleteDedicated(ctx)
	case cmd == "ls" || cmd == "rm" && len(rest) == 1:
		if cmd == "rm" {
			if err := checkName(rest[0]); err != nil {
				return 2, err
			}
		}
		r, err := currentRepo()
		if err != nil {
			return 1, err
		}
		if cmd == "rm" {
			if id := a.dedicatedID(r, rest[0]); id != "" {
				a.useDedicated(id)
			}
		}
		if err := a.ensureUp(ctx); err != nil {
			return 1, err
		}
		if cmd == "ls" {
			if err := a.listSessions(r); err != nil || a.dedicated != "" {
				return 0, err
			}
			return 0, a.listDedicated(ctx, r)
		}
		return 0, a.removeSession(r, rest[0], true, "")
	case cmd == "run":
		if len(rest) > 0 && rest[0] == "--" {
			rest = rest[1:]
		}
		if len(rest) == 0 {
			return 2, fmt.Errorf("usage: spot run [--] <cmd...>")
		}
		return a.run(ctx, rest)
	case cmd == "open" && len(rest) >= 1 && len(rest) <= 2:
		remotePort, err := strconv.Atoi(rest[0])
		if err != nil {
			return 2, fmt.Errorf("usage: spot open <vm-port> [local-port]")
		}
		localPort := remotePort
		if len(rest) == 2 {
			if localPort, err = strconv.Atoi(rest[1]); err != nil {
				return 2, fmt.Errorf("usage: spot open <vm-port> [local-port]")
			}
		}
		return 0, a.open(ctx, remotePort, localPort)
	case cmd == "up":
		return 0, a.ensureUp(ctx)
	case cmd == "sync-config" && len(rest) == 0:
		if err := a.ensureUp(ctx); err != nil {
			return 1, err
		}
		if a.created {
			return 0, nil // ensureUp copied it
		}
		return 0, a.syncConfig()
	case (cmd == "down" || cmd == "restart") && len(rest) <= 1:
		force := len(rest) == 1
		if force && rest[0] != "--force" {
			break
		}
		if err := a.down(ctx, force); err != nil {
			return 1, err
		}
		if cmd == "down" {
			return 0, nil
		}
		return 0, a.ensureUp(ctx)
	case cmd == "status":
		return 0, a.status(ctx)
	case cmd == "ssh":
		session := ""
		if r, err := currentRepo(); err == nil && len(rest) == 1 && validName.MatchString(rest[0]) {
			// spot ssh <session> opens a shell in the session's worktree,
			// on its dedicated VM if it has one.
			session = rest[0]
			if id := a.dedicatedID(r, session); id != "" {
				a.useDedicated(id)
			}
			session = fmt.Sprintf("if [ -e %s ]; then cd %s && exec bash -l; fi; ", shellQuote(r.statePath(session)), shellQuote(r.work(session)))
		}
		if err := a.ensureUp(ctx); err != nil {
			return 1, err
		}
		remote := shellJoin(rest)
		if session != "" {
			remote = session + "exec " + remote
		}
		if remote == "" && a.dedicated != "" {
			// A dedicated VM holds one session: start in its worktree.
			remote = `cd "$(tmux ls -F '#{session_path}' 2>/dev/null | head -n1)" 2>/dev/null; exec bash -l`
		}
		ssh := a.ssh([]string{"-t"}, remote)
		ssh.Stdin, ssh.Stdout, ssh.Stderr = os.Stdin, os.Stdout, os.Stderr
		return 0, ssh.Run()
	case cmd == "secret":
		if err := a.secret(ctx, rest); errors.Is(err, errSecretUsage) {
			return 2, err
		} else if err != nil {
			return 1, err
		}
		return 0, nil
	case cmd == "login" && len(rest) == 1:
		if err := a.ensureUp(ctx); err != nil {
			return 1, err
		}
		return 0, a.login(rest[0])
	}
	fmt.Fprint(os.Stderr, usage)
	return 2, nil
}
