package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Ports from 1024 up to here are forwarded automatically; above it are the
// ephemeral ports test servers and language servers pick at random.
const maxAutoPort = 10000

// remoteCuaSocket is the path the harnesses' cua-driver MCP server uses on
// the VM; while a terminal is attached it links to that attach's socket.
const remoteCuaSocket = "/run/spot/cua-driver.sock"

// loopbackReachable are the listen addresses a forward to the VM's
// localhost reaches.
var loopbackReachable = []string{"127.0.0.1", "0.0.0.0", "*", "[::]", "[::1]"}

// listeningPorts returns the TCP ports in [1024, maxAutoPort] listening on
// the VM's loopback or on every interface.
func (a *App) listeningPorts(ctl string) ([]int, error) {
	out, err := a.attached(ctl, "ss -Hltn").Output()
	if err != nil {
		return nil, err
	}
	var ports []int
	for line := range strings.SplitSeq(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 4 {
			continue
		}
		addr := f[3]
		i := strings.LastIndex(addr, ":")
		p, err := strconv.Atoi(addr[i+1:])
		if err == nil && p >= 1024 && p <= maxAutoPort && slices.Contains(loopbackReachable, addr[:i]) && !slices.Contains(ports, p) {
			ports = append(ports, p)
		}
	}
	slices.Sort(ports)
	return ports, nil
}

// forward adds or cancels (op "forward" or "cancel") 127.0.0.1:port on the
// Mac -> localhost:port on the VM on the attach's SSH master at ctl.
func (a *App) forward(ctl, op string, port int) error {
	// Browsers try localhost on ::1 first; a Mac program there would get
	// the visit, and binding 127.0.0.1 next to it does not fail.
	if op == "forward" {
		for _, host := range []string{"127.0.0.1", "::1"} {
			if c, err := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(port)), 300*time.Millisecond); err == nil {
				_ = c.Close()
				logger.Info("port taken on the Mac", "port", port, "host", host)
				return fmt.Errorf("port %d is taken on the Mac", port)
			}
		}
	}
	spec := fmt.Sprintf("127.0.0.1:%d:localhost:%d", port, port)
	out, err := exec.Command("ssh", "-F", a.sshConfig, "-o", "ControlPath="+ctl, "-O", op, "-L", spec, sshHost).CombinedOutput()
	if err != nil {
		err = fmt.Errorf("%s port %d: %s", op, port, strings.TrimSpace(string(out)))
		logger.Warn("port forward failed", "op", op, "port", port, "err", err)
		return err
	}
	logger.Info("port forward", "op", op, "port", port)
	return nil
}

// attached runs a command over the attach's own SSH master at ctl, never
// over a connection of its own. It ends with the attach, and its errors
// stay off the terminal, which shows the harness.
func (a *App) attached(ctl, remote string) *exec.Cmd {
	cmd := a.ssh([]string{"-o", "ControlPath=" + ctl, "-o", "ControlMaster=no"}, remote)
	cmd.Stderr = logLines("ssh over the attach", "remote", remote)
	return cmd
}

// autoForward forwards every port that listens on the VM for two polls in
// a row, until ctx ends, and tells the attached terminal through tmux. A
// port taken on the Mac is retried; a forward whose VM listener went away
// is cancelled.
func (a *App) autoForward(ctx context.Context, ctl, tmuxTarget string) {
	forwarded := map[int]bool{}
	reported := map[int]bool{}
	var seen []int
	tell := func(msg string) { a.notice(ctl, tmuxTarget, msg) }
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(3 * time.Second):
		}
		ports, err := a.listeningPorts(ctl)
		if err != nil {
			continue
		}
		for p := range forwarded {
			if !slices.Contains(ports, p) {
				_ = a.forward(ctl, "cancel", p)
				delete(forwarded, p)
			}
		}
		for p := range reported {
			if !slices.Contains(ports, p) {
				delete(reported, p)
			}
		}
		for _, p := range ports {
			if forwarded[p] || !slices.Contains(seen, p) {
				continue
			}
			if err := a.forward(ctl, "forward", p); err != nil {
				if !reported[p] {
					reported[p] = true
					tell(fmt.Sprintf("spot: VM port %d not forwarded, the Mac port is taken; retrying, or use spot open %d <local-port>", p, p))
				}
				continue
			}
			forwarded[p] = true
			tell(fmt.Sprintf("spot: VM port %d is at http://localhost:%d", p, p))
		}
		seen = ports
	}
}

// open forwards a VM port to the Mac, opens it in the browser and keeps the
// forward until Ctrl-C.
func (a *App) open(ctx context.Context, remotePort, localPort int) error {
	if err := a.ensureUp(ctx); err != nil {
		return err
	}
	// spot holds the port from the start, so nothing else can take it between
	// the check and the forward; each connection is carried by its own
	// stream over the shared SSH connection.
	l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", localPort))
	if err != nil {
		return fmt.Errorf("local port %d is taken: %w", localPort, err)
	}
	stop := context.AfterFunc(ctx, func() { _ = l.Close() })
	defer stop()
	url := fmt.Sprintf("http://127.0.0.1:%d", localPort)
	_ = exec.Command("open", url).Run()
	a.say("VM port %d is at %s; Ctrl-C ends the forward", remotePort, url)
	for {
		c, err := l.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		go func() {
			defer c.Close()
			cmd := a.ssh([]string{"-W", fmt.Sprintf("localhost:%d", remotePort)}, "")
			cmd.Stdout, cmd.Stderr = c, os.Stderr
			// A pipe rather than c as stdin: Wait would otherwise wait for
			// the browser to close first.
			stdin, err := cmd.StdinPipe()
			if err != nil {
				return
			}
			if err := cmd.Start(); err != nil {
				return
			}
			go func() { _, _ = io.Copy(stdin, c); _ = stdin.Close() }()
			_ = cmd.Wait()
		}()
	}
}

// cuaSocket returns the Mac's cua-driver daemon socket when it is running.
func cuaSocket() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	sock := filepath.Join(home, "Library", "Caches", "cua-driver", "cua-driver.sock")
	if fi, err := os.Stat(sock); err != nil || fi.Mode()&os.ModeSocket == 0 {
		return ""
	}
	return sock
}

// matchCuaDriver installs the Mac's cua-driver version on the VM: the MCP
// proxy there refuses a daemon of another version.
func (a *App) matchCuaDriver() error {
	out, err := exec.Command("cua-driver", "--version").Output()
	if err != nil {
		return nil // no cua-driver on the Mac
	}
	f := strings.Fields(string(out))
	if len(f) < 2 {
		return fmt.Errorf("unexpected cua-driver version %q", out)
	}
	version := f[1]
	if !regexp.MustCompile(`^[0-9]+(\.[0-9]+)*$`).MatchString(version) {
		return fmt.Errorf("unexpected cua-driver version %q", version)
	}
	script := fmt.Sprintf(`v=$(~/.local/bin/cua-driver --version 2>/dev/null | awk '{print $2}')
[ "$v" = %[1]s ] && exit
echo 'spot: installing cua-driver '%[1]s' on the VM to match the Mac' >&2
curl -fsSL https://cua.ai/driver/install.sh | CUA_DRIVER_RS_VERSION=%[1]s CUA_DRIVER_NO_CONNECT=1 CUA_DRIVER_NO_TEST=1 bash >/dev/null`, shellQuote(version))
	_, err = a.remote(script)
	return err
}

// forwarding is an attach's own SSH master. It owns the browser, cua-driver
// and port forwards; the terminal is a client of it, so
// stopping the master ends every forwarded stream when the terminal detaches.
type forwarding struct {
	ctl           string // control socket of the master
	sock          string // this attach's cua-driver socket on the VM, "" without cua-driver
	master        *exec.Cmd
	browser       net.Listener
	browserRemote string
	stopBrowser   context.CancelFunc
	// alive is the master's stdin. Its remote command reads until EOF, so
	// when spot dies, even by SIGKILL, the master's session ends with it.
	alive io.WriteCloser
}

// startForwarding starts the master of an attach to the tmux target.
func (a *App) startForwarding(tmux string) (*forwarding, error) {
	f := &forwarding{ctl: filepath.Join(a.dir, fmt.Sprintf("attach-%d", os.Getpid()))}
	flags := []string{"-M", "-T", "-o", "ControlPath=" + f.ctl, "-o", "ControlPersist=no", "-o", "ExitOnForwardFailure=yes"}
	browserName := "web-" + newUUID()[:8] + ".sock"
	browserPath := filepath.Join(a.dir, browserName)
	browser, err := net.Listen("unix", browserPath)
	if err != nil {
		return nil, fmt.Errorf("listen for browser requests: %w", err)
	}
	browserCtx, cancel := context.WithCancel(context.Background())
	f.browser, f.stopBrowser = browser, cancel
	f.browserRemote = "/run/spot/" + browserName
	flags = append(flags, "-R", f.browserRemote+":"+browserPath)
	go serveBrowser(browserCtx, browser, a.openFromVM(f.ctl, tmux))
	started := false
	defer func() {
		if !started {
			f.closeBrowser()
		}
	}()
	local := cuaSocket()
	if local != "" {
		// Each attach forwards to its own path and points the harnesses'
		// fixed path at it, so attaches from two terminals do not remove or
		// take over each other's socket.
		f.sock = fmt.Sprintf("/run/spot/cua-%s.sock", newUUID()[:8])
		flags = append(flags, "-R", f.sock+":"+local)
	}
	f.master = a.ssh(flags, "trap "+shellQuote("rm -f "+f.browserRemote)+" EXIT; cat >/dev/null")
	var stderr strings.Builder
	f.master.Stderr = io.MultiWriter(&stderr, logLines("ssh attach master", "ctl", f.ctl))
	alive, err := f.master.StdinPipe()
	if err != nil {
		return nil, err
	}
	f.alive = alive
	if err := f.master.Start(); err != nil {
		return nil, err
	}
	exited := make(chan struct{})
	go func() { _ = f.master.Wait(); close(exited) }()
	for range 120 {
		select {
		case <-exited:
			return nil, fmt.Errorf("SSH connection for the attach failed: %s", strings.TrimSpace(stderr.String()))
		case <-time.After(250 * time.Millisecond):
		}
		if exec.Command("ssh", "-F", a.sshConfig, "-o", "ControlPath="+f.ctl, "-O", "check", sshHost).Run() == nil {
			if f.sock != "" {
				_ = a.ssh(nil, "ln -sfn "+shellQuote(f.sock)+" "+remoteCuaSocket).Run()
			}
			started = true
			return f, nil
		}
	}
	f.stop()
	return nil, fmt.Errorf("SSH connection timed out")
}

// stop ends the master and with it every forward and forwarded stream.
func (f *forwarding) stop() {
	f.closeBrowser()
	_ = f.alive.Close()
	_ = f.master.Process.Kill()
	_ = os.Remove(f.ctl)
}

func (f *forwarding) closeBrowser() {
	f.stopBrowser()
	_ = f.browser.Close()
}

// cleanup is the VM command that removes this attach's socket and, when
// the harnesses' path pointed at it, points that path at the socket of
// another attached terminal if one still answers.
func (f *forwarding) cleanup() string {
	if f == nil {
		return "true"
	}
	removeBrowser := "rm -f " + shellQuote(f.browserRemote) + "\n"
	if f.sock == "" {
		return removeBrowser
	}
	return removeBrowser + fmt.Sprintf(`rm -f %[1]s
[ -e %[2]s ] && exit 0
rm -f %[2]s
for s in /run/spot/cua-*.sock; do
  [ -S "$s" ] && python3 -c 'import socket,sys; socket.socket(socket.AF_UNIX).connect(sys.argv[1])' "$s" 2>/dev/null && { ln -sfn "$s" %[2]s; break; }
done; true`, shellQuote(f.sock), remoteCuaSocket)
}
