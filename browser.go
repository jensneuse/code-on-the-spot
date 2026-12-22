package main

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/url"
	"os/exec"
	"strings"
	"time"
	"unicode"
)

const maxBrowserURL = 8192

// serveBrowser accepts browser requests forwarded by the attach's SSH master.
func serveBrowser(ctx context.Context, listener net.Listener, open func(context.Context, string) error) {
	for {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		browserRequest(ctx, conn, open)
	}
}

func browserRequest(ctx context.Context, conn net.Conn, open func(context.Context, string) error) {
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	line, err := bufio.NewReaderSize(conn, maxBrowserURL+1).ReadSlice('\n')
	if err != nil {
		return
	}
	raw := string(line[:len(line)-1])
	reply := "invalid web url\n"
	if u, err := url.Parse(raw); err == nil && (u.Scheme == "http" || u.Scheme == "https") &&
		u.Hostname() != "" && !strings.ContainsRune(raw, '\\') &&
		strings.IndexFunc(raw, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }) < 0 {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := open(ctx, raw); err != nil {
			logger.Warn("open browser from VM", "err", err)
			reply = "could not open the browser on the Mac\n"
		} else {
			reply = "ok\n"
		}
	}
	_ = conn.SetWriteDeadline(time.Now().Add(time.Second))
	_, _ = io.WriteString(conn, reply)
}

// openFromVM opens a link a program on the VM asked for and says so in the
// attached terminal: nobody may have clicked it. The message and the log name
// only the host, because links can carry sign-in codes.
func (a *App) openFromVM(ctl, tmux string) func(context.Context, string) error {
	return func(ctx context.Context, raw string) error {
		if err := exec.CommandContext(ctx, "/usr/bin/open", raw).Run(); err != nil {
			return err
		}
		u, err := url.Parse(raw)
		if err != nil {
			return err
		}
		logger.Info("link from the VM opened", "host", u.Hostname())
		// tmux expands # and % in messages.
		host := strings.NewReplacer("#", "", "%", "").Replace(u.Hostname())
		go a.notice(ctl, tmux, "spot: opened a link to "+host+" on the Mac")
		return nil
	}
}
