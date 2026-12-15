package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
	"golang.org/x/term"
)

// Files dropped onto the terminal arrive as a bracketed paste of their
// shell-escaped Mac paths, which the harness on the VM cannot open. During
// an attach spot reads the keyboard itself, uploads the files of such a
// paste to the VM and pastes their VM paths instead.

const (
	pasteStart = "\x1b[200~"
	pasteEnd   = "\x1b[201~"
	// maxPaste bounds a paste held back while waiting for its end.
	maxPaste = 1 << 20
)

// stdinKeys reads the terminal for the rest of the run: a read pending when
// an attach ends must not swallow the next keystrokes.
var stdinKeys = sync.OnceValue(func() <-chan []byte {
	ch := make(chan []byte, 16)
	go func() {
		defer close(ch)
		for {
			buf := make([]byte, 4096)
			n, err := os.Stdin.Read(buf)
			if n > 0 {
				ch <- buf[:n]
			}
			if err != nil {
				return
			}
		}
	}()
	return ch
})

// dropTarget is where an attach uploads dropped files.
type dropTarget struct {
	ctl  string // the attach's SSH master
	dir  string // the session's upload directory on the VM
	tmux string // tmux target for notices
}

// runAttach runs the attach's ssh with the terminal's input passed through
// a pty of spot's, which lets spot rewrite pastes of dropped files. The pty
// is ssh's controlling terminal, so ssh learns of every resize from it.
func (a *App) runAttach(ctx context.Context, cmd *exec.Cmd, d dropTarget) error {
	in := int(os.Stdin.Fd())
	if !term.IsTerminal(in) {
		cmd.Stdin = os.Stdin
		return runKillable(ctx, cmd)
	}
	ptm, pts, err := pty.Open()
	if err != nil {
		return err
	}
	defer ptm.Close()
	resize := func() {
		if ws, err := pty.GetsizeFull(os.Stdin); err == nil {
			_ = pty.Setsize(ptm, ws)
		}
	}
	resize()
	// ssh switches its terminal, the pty, to raw mode; the real terminal is
	// spot's to switch.
	old, err := term.MakeRaw(in)
	if err != nil {
		_ = pts.Close()
		return err
	}
	defer func() { _ = term.Restore(in, old) }()
	gate := &mouseGate{out: cmd.Stdout}
	cmd.Stdin, cmd.Stdout = pts, gate
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	err = cmd.Start()
	_ = pts.Close()
	if err != nil {
		return err
	}
	// Nothing but echo before ssh's raw mode comes out of the pty.
	go func() { _, _ = io.Copy(io.Discard, ptm) }()

	done := make(chan struct{})
	followed := make(chan struct{})
	go func() {
		defer close(followed)
		gate.followCommand(done, mouseModifiers)
	}()
	winch := make(chan os.Signal, 1)
	signal.Notify(winch, syscall.SIGWINCH)
	defer signal.Stop(winch)
	f := &pasteFilter{out: ptm, rewrite: func(p string) string { return a.dropFiles(d, p) }}
	go func() {
		keys := stdinKeys()
		var flush <-chan time.Time
		for {
			select {
			case <-done:
				return
			case <-winch:
				resize()
			case <-flush:
				f.flush()
				flush = nil
			case b, ok := <-keys:
				if !ok {
					return
				}
				f.write(b)
				flush = nil
				if f.pending() {
					// A lone Escape key may be the start of a paste marker;
					// it goes through when nothing follows soon.
					flush = time.After(50 * time.Millisecond)
				}
			}
		}
	}()
	err = runKilled(ctx, cmd)
	close(done)
	// Nothing may reach the terminal after the caller resets it.
	<-followed
	return err
}

// runKillable starts cmd and waits for it; ending ctx kills it.
func runKillable(ctx context.Context, cmd *exec.Cmd) error {
	if err := cmd.Start(); err != nil {
		return err
	}
	return runKilled(ctx, cmd)
}

// runKilled waits for the started cmd; ending ctx kills it.
func runKilled(ctx context.Context, cmd *exec.Cmd) error {
	stop := context.AfterFunc(ctx, func() { _ = cmd.Process.Kill() })
	defer stop()
	return cmd.Wait()
}

// pasteFilter passes terminal input to out and hands the content of each
// bracketed paste to rewrite.
type pasteFilter struct {
	out     io.Writer
	rewrite func(string) string
	buf     []byte
	inPaste bool
}

func (f *pasteFilter) write(p []byte) {
	f.buf = append(f.buf, p...)
	for {
		if !f.inPaste {
			i := bytes.Index(f.buf, []byte(pasteStart))
			if i < 0 {
				// Hold back what may be the start of a marker.
				keep := partialSuffix(f.buf, pasteStart)
				f.emit(f.buf[:len(f.buf)-keep])
				f.buf = f.buf[len(f.buf)-keep:]
				return
			}
			f.emit(f.buf[:i])
			f.buf = f.buf[i+len(pasteStart):]
			f.inPaste = true
			continue
		}
		i := bytes.Index(f.buf, []byte(pasteEnd))
		if i < 0 {
			if len(f.buf) > maxPaste {
				f.flush()
			}
			return
		}
		content := string(f.buf[:i])
		f.buf = f.buf[i+len(pasteEnd):]
		f.inPaste = false
		f.emit([]byte(pasteStart + f.rewrite(content) + pasteEnd))
	}
}

// pending reports input held back.
func (f *pasteFilter) pending() bool { return len(f.buf) > 0 || f.inPaste }

// flush passes on what is held back unchanged.
func (f *pasteFilter) flush() {
	if f.inPaste {
		f.emit([]byte(pasteStart))
		f.inPaste = false
	}
	f.emit(f.buf)
	f.buf = nil
}

func (f *pasteFilter) emit(b []byte) {
	if len(b) > 0 {
		_, _ = f.out.Write(b)
	}
}

// partialSuffix is the length of the longest suffix of b that is a proper
// prefix of marker.
func partialSuffix(b []byte, marker string) int {
	for n := min(len(b), len(marker)-1); n > 0; n-- {
		if bytes.Equal(b[len(b)-n:], []byte(marker[:n])) {
			return n
		}
	}
	return 0
}

// droppedPaths returns the paths of a paste that consists of nothing but
// existing absolute paths on the Mac, as terminals paste dropped files.
func droppedPaths(paste string) ([]string, bool) {
	words, ok := shellWords(strings.TrimRight(paste, " \t\r\n"))
	if !ok || len(words) == 0 {
		return nil, false
	}
	home, _ := os.UserHomeDir()
	for i, w := range words {
		if rest, ok := strings.CutPrefix(w, "~/"); ok && home != "" {
			w = filepath.Join(home, rest)
		}
		if !filepath.IsAbs(w) {
			return nil, false
		}
		if _, err := os.Stat(w); err != nil {
			return nil, false
		}
		words[i] = w
	}
	return words, true
}

// shellWords splits s like a shell: backslash escapes, single and double
// quotes. It fails on an unterminated quote.
func shellWords(s string) ([]string, bool) {
	var words []string
	var cur strings.Builder
	inWord := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\\' && i+1 < len(s):
			i++
			cur.WriteByte(s[i])
			inWord = true
		case c == '\'' || c == '"':
			j := strings.IndexByte(s[i+1:], c)
			if j < 0 {
				return nil, false
			}
			cur.WriteString(s[i+1 : i+1+j])
			i += j + 1
			inWord = true
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			if inWord {
				words = append(words, cur.String())
				cur.Reset()
				inWord = false
			}
		default:
			cur.WriteByte(c)
			inWord = true
		}
	}
	if inWord {
		words = append(words, cur.String())
	}
	return words, true
}

// escapePath escapes a path the way terminals paste dropped files.
func escapePath(p string) string {
	var b strings.Builder
	for _, r := range p {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("/._-+@%,:=", r) || r > 127) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// dropFiles uploads the files of a paste of dropped files and returns the
// paste with their VM paths; any other paste comes back unchanged.
func (a *App) dropFiles(d dropTarget, paste string) string {
	paths, ok := droppedPaths(paste)
	if !ok {
		return paste
	}
	vmPaths := make([]string, 0, len(paths))
	for _, p := range paths {
		a.notice(d.ctl, d.tmux, "spot: uploading "+filepath.Base(p)+" to the VM")
		vm, err := a.upload(d, p)
		if err != nil {
			a.notice(d.ctl, d.tmux, fmt.Sprintf("spot: uploading %s failed (%v); pasted its Mac path", filepath.Base(p), err))
			return paste
		}
		vmPaths = append(vmPaths, escapePath(vm))
	}
	a.notice(d.ctl, d.tmux, fmt.Sprintf("spot: uploaded %d file(s) to %s", len(paths), d.dir))
	trimmed := strings.TrimRight(paste, " \t\r\n")
	return strings.Join(vmPaths, " ") + paste[len(trimmed):]
}

// upload copies a file, or a directory as a tar, into a directory of its own
// under the session's upload directory and returns its VM path.
func (a *App) upload(d dropTarget, path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	dir := d.dir + "/" + newUUID()[:8]
	name := filepath.Base(path)
	var stderr strings.Builder
	if !info.IsDir() {
		f, err := os.Open(path)
		if err != nil {
			return "", err
		}
		defer f.Close()
		cmd := a.attached(d.ctl, fmt.Sprintf("mkdir -p %s && cat > %s", shellQuote(dir), shellQuote(dir+"/"+name)))
		cmd.Stdin, cmd.Stderr = f, &stderr
		if err := cmd.Run(); err != nil {
			return "", fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
		}
		return dir + "/" + name, nil
	}
	tar := exec.Command("tar", "--no-xattrs", "--no-mac-metadata", "-cf", "-", "-C", filepath.Dir(path), name)
	cmd := a.attached(d.ctl, fmt.Sprintf("mkdir -p %[1]s && tar -xf - -C %[1]s", shellQuote(dir)))
	pipe, err := tar.StdoutPipe()
	if err != nil {
		return "", err
	}
	cmd.Stdin, cmd.Stderr = pipe, &stderr
	if err := tar.Start(); err != nil {
		return "", err
	}
	err = cmd.Run()
	if werr := tar.Wait(); err == nil && werr != nil {
		err = fmt.Errorf("tar: %w", werr)
	}
	if err != nil {
		return "", fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return dir + "/" + name, nil
}

// notice shows msg in the attached terminal's tmux status line.
func (a *App) notice(ctl, tmuxTarget, msg string) {
	_ = a.attached(ctl, "tmux display-message -d 5000 -t "+tmuxTarget+" "+shellQuote(msg)).Run()
}
