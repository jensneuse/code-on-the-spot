package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"time"

	"golang.org/x/oauth2"
	"google.golang.org/api/compute/v1"
	"google.golang.org/api/googleapi"
)

// session is stored on the VM next to its worktree, so any Mac terminal
// can reattach and resume it.
type session struct {
	Harness string   `json:"harness"`
	ID      string   `json:"id,omitzero"`
	Base    string   `json:"base"`
	Args    []string `json:"args,omitzero"`
	// Prompt is sent to a resumed harness: continuePrompt or nothing.
	Prompt string `json:"-"`
}

// continuePrompt is what a harness hears that was working when it was cut off.
const continuePrompt = "The VM stopped or this session was killed while you were working, and spot has resumed the conversation. " +
	"Commands, servers, background tasks and subagents that were running are gone, and a step may be half done: " +
	"check the current state first, then continue where you left off."

var harnesses = []string{"claude", "codex", "agy", "opencode", "shell"}

var (
	unsafeName = regexp.MustCompile(`[^A-Za-z0-9_-]`)
	validName  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
	// Claude's and Codex's conversation IDs are UUIDs, opencode's start with
	// ses_ (hex when spot chooses it, mixed case when opencode does).
	validID  = regexp.MustCompile(`^([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}|ses_[0-9A-Za-z]{26})$`)
	validSHA = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)
)

// checkName accepts one path component. run- is reserved for the worktrees
// of spot run, which spot-gc removes after 14 days.
func checkName(name string) error {
	if !validName.MatchString(name) || strings.HasPrefix(name, "run-") {
		return fmt.Errorf("invalid session name %q: use letters, digits, - and _ (not starting with run-)", name)
	}
	return nil
}

// tmuxTarget addresses exactly this session; tmux otherwise matches prefixes.
func (r repo) tmuxTarget(name string) string { return shellQuote("=" + r.tmuxName(name)) }

func (r repo) tmuxName(name string) string { return unsafeName.ReplaceAllString(r.name+"-"+name, "_") }

func (r repo) statePath(name string) string {
	return "/data/work/" + r.name + "/.spot/" + name + ".json"
}

// command is the shell command starting the harness. A resumed session
// continues its conversation: Claude and opencode by the ID spot chose at
// launch, an adopted conversation by its ID, Codex and agy without a known
// ID by the most recent conversation in the worktree. The ID spot-conversations
// recorded on the VM takes the place of all of these (resumeSession).
// yoloMode holds each harness's flags for running without permission
// prompts (the VM is the sandbox) and the flags with which a user picks
// another mode instead.
var yoloMode = map[string]struct{ flags, overrides []string }{
	"claude": {[]string{"--dangerously-skip-permissions"}, []string{"--permission-mode", "--dangerously-skip-permissions"}},
	"codex": {[]string{"--dangerously-bypass-approvals-and-sandbox"}, []string{"--approve-for-me", "-a", "--ask-for-approval", "-s", "--sandbox",
		"--full-auto", "--dangerously-bypass-approvals-and-sandbox"}},
	"agy":      {[]string{"--dangerously-skip-permissions"}, []string{"--mode", "--dangerously-skip-permissions"}},
	"opencode": {[]string{"--dangerously-skip-permissions"}, []string{"--auto", "--yolo", "--dangerously-skip-permissions"}},
}

// args are the session's arguments, after the yolo mode flags unless the
// user chose a mode.
func (s session) args() []string {
	m := yoloMode[s.Harness]
	for _, a := range s.Args {
		name, _, _ := strings.Cut(a, "=")
		if slices.Contains(m.overrides, name) {
			return s.Args
		}
	}
	return append(slices.Clone(m.flags), s.Args...)
}

// codexTrusted starts Codex with the worktree trusted: otherwise it asks
// to trust every new worktree before the session starts. The shell expands
// $PWD, the worktree, when the command runs.
const codexTrusted = `codex -c "projects={\"$PWD\"={trust_level=\"trusted\"}}"`

func (s session) command(resume bool) string {
	args := s.args()
	if s.Harness == "shell" {
		// bash exits with the status of the last command, 130 after a
		// Ctrl-C: that must not read as a signal, which keeps the session.
		return shellJoin(append([]string{"bash", "-l"}, args...)) + "; rc=$?; [ $rc -lt 128 ] || rc=1; (exit $rc)"
	}
	if s.Harness == "opencode" {
		// --session opens the session, or creates it with that ID on the
		// first prompt: a resume needs nothing else. --standalone gives the
		// session a server of its own instead of the shared background
		// service, which a stale server on its fixed port would block.
		submit := ""
		if resume && s.Prompt != "" {
			args = append(args, "--prompt", s.Prompt)
			submit = opencodeSubmit(s.Prompt)
		}
		return submit + shellJoin(append([]string{"opencode", "--standalone", "--session", s.ID}, args...))
	}
	if !resume {
		if s.Harness == "claude" {
			args = append([]string{"--session-id", s.ID}, args...)
		}
		if s.Harness == "codex" {
			return codexTrusted + " " + shellJoin(args)
		}
		return shellJoin(append([]string{s.Harness}, args...))
	}
	switch s.Harness {
	case "claude":
		// --resume fails when the first session never got a message. Only
		// that failure starts a new conversation: a signal (VM shutdown)
		// must keep its status so no exit marker is written.
		joined := ""
		if len(args) > 0 {
			joined = " " + shellJoin(args)
		}
		prompt := ""
		if s.Prompt != "" {
			prompt = " " + shellQuote(s.Prompt)
		}
		return fmt.Sprintf("claude --resume %[1]s%[3]s%[2]s; rc=$?; if [ $rc -gt 0 ] && [ $rc -lt 128 ]; then claude --session-id %[1]s%[2]s; rc=$?; fi; (exit $rc)", s.ID, joined, prompt)
	case "codex":
		// An adopted conversation has its ID; spot cannot choose one for a
		// new Codex conversation.
		which := "--last"
		if s.ID != "" {
			which = s.ID
		}
		plain := codexTrusted + " " + shellJoin(append([]string{"resume", which}, args...))
		if s.Prompt == "" {
			return plain
		}
		// Codex takes one prompt and exits with 2 when the session's
		// arguments hold another.
		return codexTrusted + " " + shellJoin(append([]string{"resume", which, s.Prompt}, args...)) +
			"; rc=$?; if [ $rc -eq 2 ]; then " + plain + "; rc=$?; fi; (exit $rc)"
	default:
		if s.Prompt != "" {
			args = append(args, "--prompt-interactive", s.Prompt)
		}
		if s.ID != "" {
			return shellJoin(append([]string{"agy", "--conversation", s.ID}, args...))
		}
		return shellJoin(append([]string{"agy", "--continue"}, args...))
	}
}

// opencodeSubmit presses Enter in opencode's pane once the prompt is on the
// screen: in an existing session opencode only fills its input with --prompt.
// It presses up to five times until opencode reports that it works, in case
// opencode was not ready for the first; Enter does nothing on an empty input.
func opencodeSubmit(prompt string) string {
	start := prompt[:min(len(prompt), 40)]
	return `(n=0; for _ in $(seq 60); do sleep 1; [ "$(cat "/run/spot/agents/${TMUX_PANE#%}" 2>/dev/null)" != working ] && [ $n -lt 5 ] || break; ` +
		`if tmux capture-pane -p -t "$TMUX_PANE" | grep -F ` + shellQuote(start) + ` >/dev/null; then tmux send-keys -t "$TMUX_PANE" Enter; n=$((n+1)); fi; done) & `
}

func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

func newOpencodeID() string { return "ses_" + strings.ReplaceAll(newUUID(), "-", "")[:26] }

func (a *App) readSession(r repo, name string) (*session, error) {
	out, err := a.remote("cat " + shellQuote(r.statePath(name)) + " 2>/dev/null || true")
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(out) == "" {
		return nil, nil
	}
	var s session
	if err := json.Unmarshal([]byte(out), &s); err != nil {
		return nil, err
	}
	// The state file is on the VM; its fields end up in shell commands.
	if !slices.Contains(harnesses, s.Harness) || !validSHA.MatchString(s.Base) || (s.ID != "" && !validID.MatchString(s.ID)) {
		return nil, fmt.Errorf("session %s has invalid state", name)
	}
	return &s, nil
}

// startSession creates a worktree on the VM from the local HEAD and runs
// the harness in it, or reattaches when the session already exists.
func (a *App) startSession(ctx context.Context, harness, name string, args []string) error {
	r, err := currentRepo()
	if err != nil {
		return err
	}
	if name == "" {
		name = time.Now().Format("0102-150405")
	}
	if a.dedicated != "" {
		if err := a.checkDedicatedName(r, name); err != nil {
			return err
		}
	} else if id := a.dedicatedID(r, name); id != "" {
		a.useDedicated(id)
	}
	if err := a.ensureUp(ctx); err != nil {
		return err
	}
	if s, err := a.readSession(r, name); err != nil {
		return err
	} else if s != nil {
		if harness == s.Harness && len(args) == 0 && !a.another {
			a.say("reusing session %s", name)
		} else {
			// Another harness in the same worktree, next to the session's own.
			a.newHelper = append([]string{harness}, args...)
		}
		return a.attachLoop(ctx, r, name)
	}
	s := session{Harness: harness, Args: args}
	switch harness {
	case "claude":
		s.ID = newUUID()
	case "opencode":
		s.ID = newOpencodeID()
	}
	return a.createSession(ctx, r, name, s, nil)
}

// createSession creates the session's worktree on the VM from the local
// HEAD, starts the harness and attaches. An adoption also brings the working
// tree's changes and the conversation, which the harness resumes.
func (a *App) createSession(ctx context.Context, r repo, name string, s session, ad *adoption) error {
	// Two terminals starting the same name: only one gets the claim, and the
	// other must not replace its branch or worktree.
	claim := shellQuote(r.startingPath(name))
	if _, err := a.remote(fmt.Sprintf(`set -e
mkdir -p %[1]s
if [ -e %[2]s ]; then echo "spot: session %[4]s exists" >&2; exit 3; fi
if ! mkdir %[3]s 2>/dev/null; then
  [ -n "$(find %[3]s -maxdepth 0 -mmin +10)" ] || { echo "spot: another terminal is starting session %[4]s" >&2; exit 3; }
  touch %[3]s
fi`, shellQuote("/data/work/"+r.name+"/.spot"), shellQuote(r.statePath(name)), claim, name)); err != nil {
		return fmt.Errorf("claim session %s: %w", name, err)
	}
	if err := a.ensureMirror(r); err != nil {
		return err
	}
	base, err := gitOut(r.root, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	s.Base = base
	branch := "spot/" + name
	// Without a state file a branch of that name is left from a start that
	// failed, so it is replaced.
	refspecs := []string{"+HEAD:refs/heads/" + branch}
	if ad != nil {
		refspecs = append(refspecs, "+"+ad.snapshot+":"+adoptRef(name))
	}
	if err := a.gitToVM(r.root, append([]string{"push", "-q", "--no-verify", a.mirrorURL(r)}, refspecs...)...); err != nil {
		return fmt.Errorf("push HEAD to the VM: %w", err)
	}
	state, err := json.Marshal(s)
	if err != nil {
		return err
	}
	// The state file is written last, once the worktree is complete: a
	// session exists only when it can be resumed as it was started.
	w := r.work(name)
	script := fmt.Sprintf(`set -e
mkdir -p %[1]s
if [ -d %[3]s ]; then git -C %[2]s worktree remove --force %[3]s; fi
git -C %[2]s worktree add -q %[3]s %[4]s`,
		shellQuote("/data/work/"+r.name+"/.spot"), shellQuote(r.mirror()), shellQuote(w), shellQuote(branch))
	if ad != nil {
		script += "\n" + restoreSnapshot(r.mirror(), w, adoptRef(name))
	}
	if _, err := a.remote(script); err != nil {
		return fmt.Errorf("create worktree on the VM: %w", err)
	}
	if _, err := a.copyIncludes(r, "tar -x -C "+shellQuote(w)); err != nil {
		return err
	}
	if ad != nil {
		if err := conversationStores[s.Harness].upload(a, r, name, ad.conv); err != nil {
			return err
		}
	}
	started, err := json.Marshal(map[string]string{"event": "start", "time": time.Now().UTC().Format(time.RFC3339), "session": name,
		"harness": s.Harness, "id": s.ID, "branch": branch, "worktree": w, "vm": a.cfg.Name})
	if err != nil {
		return err
	}
	if _, err := a.remote(fmt.Sprintf("printf '%%s' %s > %s && printf '%%s\\n' %s >> %s && rmdir %s", shellQuote(string(state)), shellQuote(r.statePath(name)),
		shellQuote(string(started)), shellQuote(r.historyPath()), claim)); err != nil {
		return fmt.Errorf("save the session state on the VM: %w", err)
	}
	if a.dedicated != "" {
		a.markDedicated(r, name, true)
	}
	if err := a.launch(r, name, s, ad != nil); err != nil {
		return err
	}
	a.say("session %s: %s in %s on branch %s", name, s.Harness, w, branch)
	return a.attachLoop(ctx, r, name)
}

func (r repo) exitPath(name string) string {
	return "/data/work/" + r.name + "/.spot/" + name + ".exit"
}

// finishingPath is the exit marker once a terminal has claimed finishing
// the session, so a second terminal that saw the same exit leaves it alone.
// A claim older than 10 minutes is from a finish that died.
func (r repo) finishingPath(name string) string {
	return "/data/work/" + r.name + "/.spot/" + name + ".finishing"
}

// uploadsDir holds the files dropped onto the session's terminals.
// historyPath is the repository's session log on the VM, which spot-info
// reads: one JSON line per started and removed session.
func (r repo) historyPath() string { return "/data/work/" + r.name + "/.spot/history.jsonl" }

// sessionVars hand the harness its spot context, which spot-info prints and
// the guidance points to.
func (a *App) sessionVars(r repo, name string, s session) []string {
	vars := []string{
		"SPOT_REPO=" + r.name,
		"SPOT_SESSION=" + name,
		"SPOT_BRANCH=spot/" + name,
		"SPOT_HARNESS=" + s.Harness,
		"SPOT_VM=" + a.cfg.Name,
		"SPOT_WORKTREE=" + r.work(name),
		"SPOT_UPLOADS=" + r.uploadsDir(name),
		"SPOT_OUTBOX=" + r.outboxDir(name),
	}
	if s.ID != "" {
		vars = append(vars, "SPOT_CONVERSATION_ID="+s.ID)
	}
	return vars
}

func (r repo) uploadsDir(name string) string {
	return "/data/work/" + r.name + "/.spot/uploads/" + name
}

// startingPath is held while a terminal creates the session.
func (r repo) startingPath(name string) string {
	return "/data/work/" + r.name + "/.spot/" + name + ".starting"
}

// stoppedPath marks when spot-gc first saw the session stopped; empty
// stopped sessions are removed 7 days later.
func (r repo) stoppedPath(name string) string {
	return "/data/work/" + r.name + "/.spot/" + name + ".stopped"
}

// conversationPath holds the ID of the conversation last open in a tmux
// session of the repository, which spot-conversations on the VM records.
func (r repo) conversationPath(tmux string) string {
	return "/data/work/" + r.name + "/.spot/conversations/" + tmux
}

// resumeScript prints the ID of the conversation last open in a tmux session,
// and "working" when its harness was cut off while it worked (spot-term).
func (r repo) resumeScript(tmux string) string {
	p := r.conversationPath(tmux)
	return fmt.Sprintf("cat %s 2>/dev/null; echo; [ ! -e %s ] || echo working", shellQuote(p), shellQuote(p+".working"))
}

// resumed is s with what resumeScript printed.
func (s session) resumed(out string) session {
	for _, f := range strings.Fields(out) {
		switch {
		case f == "working":
			s.Prompt = continuePrompt
		case validID.MatchString(f):
			s.ID = f
		}
	}
	return s
}

// resumeSession is s with the conversation last open in its tmux session: the
// user may have switched to another one, and several harnesses in a worktree
// cannot tell theirs apart by which is the most recent. A harness that was
// cut off while it worked is told to continue.
func (a *App) resumeSession(r repo, tmux string, s session) (session, error) {
	out, err := a.remote(r.resumeScript(tmux))
	if err != nil {
		return s, fmt.Errorf("read the conversation of %s: %w", tmux, err)
	}
	s = s.resumed(out)
	if s.Prompt != "" && s.Harness != "shell" {
		a.say("%s was cut off while it was working; telling it to continue", s.Harness)
	}
	return s, nil
}

// launch starts the harness in tmux. The exit marker is written only when
// the harness quits by itself: a signal (VM shutdown, preemption) leaves
// none, so the session is resumed instead of finished.
func (a *App) launch(r repo, name string, s session, resume bool) error {
	exit := shellQuote(r.exitPath(name))
	// spot-term carries the harness's notifications through tmux to the Mac.
	// The session's environment reaches the windows opened next to the
	// harness too.
	var env []string
	for _, v := range a.sessionVars(r, name, s) {
		env = append(env, "-e", shellQuote(v))
	}
	inner := "spot-term bash -c " + shellQuote(s.command(resume)) + "; rc=$?; [ $rc -lt 128 ] && echo $rc > " + exit
	_, err := a.remote(fmt.Sprintf("rm -f %s; touch %s; tmux new-session -d -s %s -n %s %s -c %s %s",
		exit, shellQuote(r.statePath(name)), shellQuote(r.tmuxName(name)), shellQuote(s.Harness), strings.Join(env, " "),
		shellQuote(r.work(name)), shellQuote("bash -lc "+shellQuote(inner))))
	return err
}

// attachLoop attaches the terminal to the session and keeps it attached:
// a dropped connection (network loss, laptop sleep) reconnects by itself,
// and a preempted VM is restarted and the conversation resumed. Only a VM
// the idle watchdog stopped waits for Enter, so an open terminal does not
// undo the idle stop. Detaching (Ctrl-] d, or closing the terminal) leaves
// the session running; when the harness exits, the session is finished.
// With a.helper set it attaches to that helper instead (helpers.go).
func (a *App) attachLoop(ctx context.Context, r repo, name string) error {
	reconnecting, failures := false, 0
	attachedAt := time.Now()
	for {
		s, err := a.prepareAttach(ctx, r, name, reconnecting)
		if err != nil {
			failures++
			if !reconnecting || ctx.Err() != nil || failures > 30 {
				return err
			}
			// The VM may be shutting down: wait again, and start it only when
			// that wait finds it preempted or the user asks.
			a.say("reconnect failed (%v)", err)
			if err := sleepCtx(ctx, 5*time.Second); err != nil {
				return err
			}
			if a.allowStart, err = a.waitForReconnect(ctx, attachedAt, name); err != nil {
				return err
			}
			continue
		}
		if s == nil {
			return nil // nothing left to attach to
		}
		if a.newHelper != nil {
			label, err := a.startHelper(r, name, *s, a.newHelper)
			if err != nil {
				return err
			}
			a.helper, a.newHelper = label, nil
			a.say("%s runs next to %s in session %s; spot attach %s %s comes back to it", label, s.Harness, name, name, label)
		}
		tmux := a.target(r, name)
		reconnecting, a.allowStart = false, true
		attachedAt = time.Now()
		fwd, err := a.startForwarding(tmux)
		lost := err != nil
		if err != nil {
			failures++
			if failures > 30 {
				return err
			}
			a.say("%v", err)
			if err := sleepCtx(ctx, 5*time.Second); err != nil {
				return err
			}
		} else {
			failures = 0
			// ssh's own messages go to the log: a lost connection is
			// reported below, on a clean screen.
			attach := a.ssh([]string{"-t", "-o", "ControlPath=" + fwd.ctl}, "tmux attach -t "+tmux)
			attach.Stdout, attach.Stderr = os.Stdout, logLines("ssh attach", "session", name)
			logger.Info("attach", "session", name, "ctl", fwd.ctl)
			fwdCtx, stopForwarding := context.WithCancel(ctx)
			go a.autoForward(fwdCtx, fwd.ctl, tmux)
			go a.pollOutbox(fwdCtx, fwd.ctl, tmux, r, name)
			go a.syncClipboard(fwdCtx, fwd.ctl)
			// A closed terminal or SIGTERM cancels ctx; end the attach so the
			// cleanup below still runs.
			restoreProfile := a.itermAttach(r, name, fwd.ctl, tmux)
			err = a.runAttach(ctx, attach, dropTarget{ctl: fwd.ctl, dir: r.uploadsDir(name), tmux: tmux})
			restoreProfile()
			stopForwarding()
			logger.Info("attach ended", "session", name, "err", err)
			if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() == 255 {
				lost = true
				// tmux never got to restore the terminal: leave its screen
				// and modes, so the message below is not drawn over a
				// stale harness screen.
				fmt.Print(resetTerminal)
			}
			fwd.stop()
		}
		if !lost {
			// Revoke the agent's access to this Mac at once; the VM side of
			// the closed connection can linger until sshd's keepalive drops it.
			_ = a.ssh(nil, fwd.cleanup()).Run()
			if a.helper != "" {
				return a.helperDetached(r, name, *s, err, ctx.Err() != nil)
			}
			switch a.sessionState(r, name) {
			case "helpers":
				a.say(harnessQuit, s.Harness)
				return nil
			case "running":
				if err != nil && ctx.Err() == nil {
					return fmt.Errorf("attach: %w", err)
				}
				a.say("detached; the session keeps running. Reattach with: spot attach %s", name)
				return nil
			case "exited":
				return a.finish(r, name, *s)
			case "removed":
				a.say("session %s was removed", name)
				return nil
			case "finishing":
				a.say("another terminal is finishing session %s", name)
				return nil
			case "ended":
				a.say("%s ended without an exit status; spot attach %s starts it again", s.Harness, name)
				return nil
			}
		}
		if a.allowStart, err = a.waitForReconnect(ctx, attachedAt, name); err != nil {
			return err
		}
		reconnecting = true
	}
}

const harnessQuit = "%s exited; the session finishes when the harnesses next to it quit too (spot ls lists them)"

// prepareAttach wakes the VM and makes sure the harness runs, resuming its
// conversation when needed. It returns nil when the session had already
// exited and is now finished, or when a reconnecting terminal's harness has
// quit while others run next to it.
func (a *App) prepareAttach(ctx context.Context, r repo, name string, reconnecting bool) (*session, error) {
	if err := a.ensureUp(ctx); err != nil {
		return nil, err
	}
	s, err := a.readSession(r, name)
	if err != nil {
		return nil, err
	}
	if s == nil {
		return nil, fmt.Errorf("no session %s for %s", name, r.name)
	}
	if a.helper != "" {
		labels, err := a.helpers(r, name)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(labels, a.helper) {
			// Gone with a stopped VM.
			if err := a.resumeHelper(r, name, *s); err != nil {
				return nil, err
			}
		}
		return s, nil
	}
	switch a.sessionState(r, name) {
	case "helpers":
		// The session's own harness has quit; another one still runs. It
		// has a terminal of its own, which a reconnect must not mirror.
		if reconnecting {
			a.say(harnessQuit, s.Harness)
			return nil, nil
		}
		labels, err := a.helpers(r, name)
		if err != nil || len(labels) == 0 {
			return nil, fmt.Errorf("session %s: %s exited and nothing else runs (%v)", name, s.Harness, err)
		}
		a.helper = labels[0]
		a.say("%s has exited; attaching to %s", s.Harness, a.helper)
	case "exited":
		return nil, a.finish(r, name, *s)
	case "gone", "ended":
		// ensureUp waited for the VM to be ready, so a session without its
		// harness reads as ended here: preempted, or kept with changes.
		a.say("resuming %s", name)
		resumed, err := a.resumeSession(r, r.tmuxName(name), *s)
		if err != nil {
			return nil, err
		}
		if err := a.launch(r, name, resumed, true); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// sessionState is running (harness in tmux), helpers (harness quit by itself
// while others run next to it), exited (harness quit by itself), gone or
// ended (killed, for example with the VM: resumable) or "" when unreachable.
// Helpers alone do not mean the harness quit: after a VM stop, a helper's
// terminal may have reconnected first.
func (a *App) sessionState(r repo, name string) string {
	out, err := a.remote(r.stateScript(name))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

func (r repo) stateScript(name string) string {
	return fmt.Sprintf(`if tmux has-session -t %[1]s 2>/dev/null; then echo running
elif { [ -e %[2]s ] || [ -e %[3]s ]; } && tmux ls -F '#{session_name}' 2>/dev/null | grep -q %[5]s; then echo helpers
elif [ -e %[2]s ] || [ -n "$(find %[3]s -mmin +10 2>/dev/null)" ]; then echo exited
elif [ -e %[3]s ]; then echo finishing
elif [ ! -e %[4]s ]; then echo removed
elif [ -e /run/spot/ready ]; then echo ended
else echo gone; fi`,
		r.tmuxTarget(name), shellQuote(r.exitPath(name)), shellQuote(r.finishingPath(name)), shellQuote(r.statePath(name)),
		shellQuote("^"+r.helperPrefix(name)))
}

// waitForReconnect returns once the session can be reattached: right away
// when the VM still runs (the connection dropped), after the network is
// back, or when the VM was preempted. A VM stopped by the idle watchdog
// waits for Enter. startOK tells whether the caller may start the VM.
// resetTerminal leaves the alternate screen, turns off mouse reporting,
// bracketed paste and focus events, shows the cursor and clears the screen.
const resetTerminal = "\x1b[?1049l\x1b[?1000l\x1b[?1002l\x1b[?1003l\x1b[?1006l\x1b[?2004l\x1b[?1004l\x1b[?25h\x1b[2J\x1b[H"

func (a *App) waitForReconnect(ctx context.Context, since time.Time, name string) (startOK bool, err error) {
	a.say("disconnected from session %s; it keeps running on the VM. Reconnecting by itself (Ctrl-C to quit)", name)
	for ctx.Err() == nil {
		// A request can hang on a network that is gone.
		reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		inst, err := a.instance(reqCtx)
		cancel()
		switch {
		case isAuthError(err):
			return false, err
		case err != nil:
			// Offline or asleep: keep trying.
		case inst == nil:
			return false, fmt.Errorf("the VM was deleted")
		case inst.Status == "RUNNING":
			return false, nil
		case inst.Status == "TERMINATED" || inst.Status == "STOPPED":
			if a.preemptedSince(ctx, inst, since) {
				a.say("the VM was preempted; starting it again and resuming %s", name)
				return true, nil
			}
			a.say("the VM stopped after being idle. Press Enter to wake it and resume %s, Ctrl-C to quit.", name)
			return true, waitEnter(ctx)
		}
		if err := sleepCtx(ctx, time.Second); err != nil {
			return false, err
		}
	}
	return false, ctx.Err()
}

// waitEnter waits for a line on stdin or for ctx to end.
func waitEnter(ctx context.Context) error {
	keys := stdinKeys()
	for {
		select {
		case b, ok := <-keys:
			if !ok {
				return io.EOF
			}
			if bytes.ContainsAny(b, "\r\n") {
				return nil
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// preemptedSince reports whether GCP preempted the VM after the given time.
func (a *App) preemptedSince(ctx context.Context, inst *compute.Instance, since time.Time) bool {
	ops, err := a.gce.ZoneOperations.List(a.cfg.Project, a.cfg.Zone).Context(ctx).
		Filter(fmt.Sprintf(`operationType = "compute.instances.preempted" AND targetId = %d`, inst.Id)).Do()
	if err != nil {
		return false
	}
	// Only a preemption after the VM's last start explains that it is down:
	// when someone started it again since, a later stop was the idle stop.
	if started, err := time.Parse(time.RFC3339, inst.LastStartTimestamp); err == nil && started.After(since) {
		since = started
	}
	for _, op := range ops.Items {
		if t, err := time.Parse(time.RFC3339, op.InsertTime); err == nil && t.After(since) {
			return true
		}
	}
	return false
}

// finish fetches the session's commits into local branches and removes the
// worktree when nothing is left uncommitted, like agyw. The agent may have
// committed on a detached HEAD or another branch: spot/<name> moves to the
// worktree's HEAD when that only adds commits; when the two diverged, HEAD
// is kept as spot/<name>-head, so neither tip loses its ref.
func (a *App) finish(r repo, name string, s session) error {
	finished := false
	branch, head := "spot/"+name, "spot/"+name+"-head"
	// The claim's last line names its owner. A claim older than 10 minutes
	// can be taken over, so every later step checks it still owns it.
	token := newUUID()[:12]
	owned := fmt.Sprintf(`[ "$(tail -n1 %s 2>/dev/null)" = %s ]`, shellQuote(r.finishingPath(name)), token)
	defer func() {
		// A failed finish hands the session back, so spot attach retries it.
		if !finished {
			_, _ = a.remote(fmt.Sprintf("%s && mv %s %s", owned, shellQuote(r.finishingPath(name)), shellQuote(r.exitPath(name))))
		}
	}()
	out, err := a.remote(fmt.Sprintf(`set -e
w=%[1]s; m=%[2]s; b=refs/heads/%[3]s; x=refs/heads/%[4]s; c=%[7]s
if mv %[6]s "$c" 2>/dev/null || [ -n "$(find "$c" -mmin +10 2>/dev/null)" ]; then echo %[8]s >> "$c"; else echo busy; exit 0; fi
st=$(git -C "$w" status --porcelain --untracked-files=all)
h=$(git -C "$w" rev-parse HEAD)
t=$(git -C "$m" rev-parse -q --verify "$b" || true)
diverged=0
if [ -z "$t" ] || git -C "$m" merge-base --is-ancestor "$t" "$h"; then git -C "$m" update-ref "$b" "$h"
elif ! git -C "$m" merge-base --is-ancestor "$h" "$t"; then git -C "$m" update-ref "$x" "$h"; diverged=1; fi
refs="$b"; [ "$diverged" = 1 ] && refs="$b $x"
ahead=$(git -C "$m" rev-list --count $refs ^%[5]s)
rc=$(head -n1 "$c")
echo "$(printf '%%s' "$st" | grep -c . || true) $ahead $rc $diverged"`,
		shellQuote(r.work(name)), shellQuote(r.mirror()), branch, head, s.Base, shellQuote(r.exitPath(name)), shellQuote(r.finishingPath(name)), token))
	if err != nil {
		return fmt.Errorf("worktree status: %w", err)
	}
	if strings.TrimSpace(out) == "busy" {
		finished = true
		a.say("another terminal is finishing session %s", name)
		return nil
	}
	var dirty, ahead, rc, diverged int
	if n, err := fmt.Sscan(out, &dirty, &ahead, &rc, &diverged); n != 4 {
		return fmt.Errorf("unexpected worktree status %q: %v", out, err)
	}
	if rc != 0 {
		a.say("%s exited with status %d", s.Harness, rc)
	}
	if ahead > 0 {
		refs := []string{branch}
		if diverged == 1 {
			refs = append(refs, head)
		}
		for _, ref := range refs {
			if err := a.fetchBranch(r, ref); err != nil {
				return err
			}
		}
		a.say("fetched %d commit(s) into local %s", ahead, strings.Join(refs, " and "))
	}
	if dirty > 0 {
		// Without the exit marker the session is stopped, and spot attach
		// resumes the harness instead of finishing it again.
		if _, err := a.remote(owned + " && rm -f " + shellQuote(r.finishingPath(name))); err != nil {
			return fmt.Errorf("another terminal took over finishing session %s: %w", name, err)
		}
		finished = true
		a.say("%d uncommitted change(s) kept on the VM in %s; spot attach %s resumes, spot rm %s discards", dirty, r.work(name), name, name)
		return nil
	}
	// Clean and fetched: force also removes submodules and read-only build output.
	if err := a.removeSession(r, name, true, owned); err != nil {
		return err
	}
	finished = true
	return nil
}

// fetchBranch fetches a VM branch into the local branch of the same name,
// fast-forward only. A local branch that has moved on is left alone and
// the commits land in a new branch instead.
func (a *App) fetchBranch(r repo, ref string) error {
	if a.gitToVM(r.root, "fetch", "-q", a.mirrorURL(r), ref+":"+ref) == nil {
		return nil
	}
	alt := ref + "-" + time.Now().Format("0102-150405")
	if err := a.gitToVM(r.root, "fetch", "-q", a.mirrorURL(r), ref+":"+alt); err != nil {
		return fmt.Errorf("fetch %s: %w", ref, err)
	}
	a.say("local %s has diverged; fetched into %s", ref, alt)
	return nil
}

// removeSession removes the session's worktree, state and branch on the VM.
// Without force a worktree with changes is kept, and so is the state.
// removeSession removes the session; guard, when set, is a VM shell test that
// must still hold.
func (a *App) removeSession(r repo, name string, force bool, guard string) error {
	flag := ""
	if force {
		flag = "--force "
	}
	if guard == "" {
		guard = "true"
	}
	script := fmt.Sprintf(`set -e
%[11]s || { echo "spot: another terminal took over session %[12]s" >&2; exit 3; }
tmux kill-session -t %[1]s 2>/dev/null || true
tmux ls -F '#{session_name}' 2>/dev/null | grep %[16]s | while read -r h; do tmux kill-session -t "=$h"; done
head=$(git -C %[2]s rev-parse -q --verify refs/heads/%[7]s || true)
if [ -d %[3]s ]; then git -C %[2]s worktree remove %[6]s%[3]s; fi
git -C %[2]s worktree prune
for br in %[7]s %[8]s; do
  if git -C %[2]s rev-parse -q --verify "refs/heads/$br" >/dev/null; then git -C %[2]s branch -q -D "$br"; fi
done
printf '{"event":"removed","time":"%%s","session":"%[12]s","head":"%%s"}\n' "$(date -u +%%FT%%TZ)" "$head" >> %[14]s
rm -f %[4]s %[5]s %[9]s %[10]s %[17]s %[17]s~*
rm -rf %[13]s %[15]s`,
		r.tmuxTarget(name), shellQuote(r.mirror()), shellQuote(r.work(name)), shellQuote(r.statePath(name)), shellQuote(r.exitPath(name)), flag,
		shellQuote("spot/"+name), shellQuote("spot/"+name+"-head"), shellQuote(r.finishingPath(name)), shellQuote(r.stoppedPath(name)), guard, name, shellQuote(r.uploadsDir(name)), shellQuote(r.historyPath()), shellQuote(r.outboxDir(name)),
		shellQuote("^"+r.helperPrefix(name)), shellQuote(r.conversationPath(r.tmuxName(name))))
	if _, err := a.remote(script); err != nil {
		return fmt.Errorf("remove session %s: %w", name, err)
	}
	a.say("removed session %s", name)
	if a.dedicated != "" {
		// The VM was the session's own.
		return a.deleteDedicated(context.Background())
	}
	return nil
}

type sessionInfo struct {
	name, status, harness, lastUsed string
	helpers                         []string
}

// sessions lists the repository's sessions on the VM: running (harness in
// tmux), stopped (resumable) or exited (harness quit, result not fetched).
func (a *App) sessions(r repo) ([]sessionInfo, error) {
	out, err := a.remote(fmt.Sprintf(`cd %s 2>/dev/null || exit 0
for f in $(ls -t *.json 2>/dev/null); do n=${f%%.json}
  t=$(printf %%s %s-"$n" | tr -c 'A-Za-z0-9_-' _)
  hs=$(tmux ls -F '#{session_name}' 2>/dev/null | sed -n "s/^$t~//p" | tr '\n' ,)
  if tmux has-session -t "=$t" 2>/dev/null || [ -n "$hs" ]; then st=running; elif [ -e "$n.exit" ]; then st=exited; else st=stopped; fi
  echo "$n $st $(jq -r .harness "$f") $(date -u -r "$f" +%%Y-%%m-%%dT%%H:%%MZ) ${hs:-,}"
done`, shellQuote("/data/work/"+r.name+"/.spot"), shellQuote(r.name)))
	var list []sessionInfo
	for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		if f := strings.Fields(line); len(f) == 5 {
			list = append(list, sessionInfo{f[0], f[1], f[2], f[3], parseHelpers(strings.ReplaceAll(f[4], ",", " "))})
		}
	}
	return list, err
}

func (a *App) listSessions(r repo) error {
	list, err := a.sessions(r)
	for _, s := range list {
		fmt.Printf("%-24s %-8s %-7s last used %s\n", s.name, s.status, strings.Join(append([]string{s.harness}, s.helpers...), ", "), s.lastUsed)
	}
	if len(list) == 0 && err == nil {
		fmt.Println("no sessions")
	}
	return err
}

// pickSession returns the only session, or lists them when there are several.
func (a *App) pickSession(r repo) (string, error) {
	list, err := a.sessions(r)
	if err != nil {
		return "", err
	}
	switch len(list) {
	case 0:
		return "", fmt.Errorf("no sessions for %s", r.name)
	case 1:
		return list[0].name, checkName(list[0].name)
	}
	_ = a.listSessions(r)
	return "", errors.New("several sessions; name one: spot attach <name>")
}

func (a *App) login(harness string) error {
	cmd := map[string]string{"claude": "claude", "codex": "codex login --device-auth", "agy": "agy", "opencode": "opencode auth login"}[harness]
	if cmd == "" {
		return errors.New("usage: spot login claude|codex|agy|opencode")
	}
	ssh := a.ssh([]string{"-t"}, "bash -lc "+shellQuote(cmd))
	ssh.Stdin, ssh.Stdout, ssh.Stderr = os.Stdin, os.Stdout, os.Stderr
	return ssh.Run()
}

// isAuthError tells a lost permission or sign-in, which waiting does not
// fix, from being offline.
func isAuthError(err error) bool {
	if errors.Is(err, errNoKey) || errors.Is(err, errKeychainRefused) {
		return true
	}
	// Google refused the service account key (deleted or disabled).
	if _, ok := errors.AsType[*oauth2.RetrieveError](err); ok {
		return true
	}
	gerr, ok := errors.AsType[*googleapi.Error](err)
	return ok && (gerr.Code == 401 || gerr.Code == 403)
}
