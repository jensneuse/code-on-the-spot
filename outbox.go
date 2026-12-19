package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// The outbox carries files from the VM to the Mac: spot-send on the VM puts
// them in the session's outbox, and the attached terminal downloads each one
// to ~/Downloads/spot/<repo>/<session>/ and removes it from the VM. Files
// sent while no terminal is attached wait for the next attach.

func (r repo) outboxDir(name string) string {
	return "/data/work/" + r.name + "/.spot/outbox/" + name
}

// outboxName reports whether name, as listed in the outbox, is a finished
// file to fetch: spot-send writes under a dot name and renames when done.
func outboxName(name string) bool {
	return name != "" && !strings.HasPrefix(name, ".") && !strings.ContainsAny(name, "/\x00") && filepath.Base(name) == name
}

// freePath returns dir/name, or dir/"base (n).ext" when that is taken.
func freePath(dir, name string) string {
	p := filepath.Join(dir, name)
	ext := filepath.Ext(name)
	for n := 2; ; n++ {
		if _, err := os.Lstat(p); os.IsNotExist(err) {
			return p
		}
		p = filepath.Join(dir, strings.TrimSuffix(name, ext)+" ("+strconv.Itoa(n)+")"+ext)
	}
}

// pollOutbox downloads what arrives in the session's outbox until ctx ends.
func (a *App) pollOutbox(ctx context.Context, ctl, tmuxTarget string, r repo, name string) {
	home, err := os.UserHomeDir()
	if err != nil {
		return
	}
	dest := filepath.Join(home, "Downloads", "spot", r.name, name)
	box := r.outboxDir(name)
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(3 * time.Second):
		}
		out, err := a.attached(ctl, "ls -1A "+shellQuote(box)+" 2>/dev/null || true").Output()
		if err != nil {
			continue
		}
		for f := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
			if !outboxName(f) {
				continue
			}
			// Every terminal of the session polls: the one whose rename wins
			// downloads the file (spot-send's names never start with a dot).
			claimed := box + "/.claimed-" + strconv.Itoa(os.Getpid()) + "-" + f
			if a.attached(ctl, "mv -- "+shellQuote(box+"/"+f)+" "+shellQuote(claimed)).Run() != nil {
				continue
			}
			p, err := a.fetchOutbox(ctl, claimed, dest, f)
			if err != nil {
				_ = a.attached(ctl, "mv -- "+shellQuote(claimed)+" "+shellQuote(box+"/"+f)).Run()
				logger.Warn("outbox download failed", "file", f, "err", err)
				a.notice(ctl, tmuxTarget, "spot: could not copy "+f+" to the Mac: "+err.Error())
				continue
			}
			logger.Info("outbox download", "file", f, "path", p)
			a.notice(ctl, tmuxTarget, "spot: "+f+" is on the Mac at "+p)
			notify(f + " arrived in Downloads")
		}
	}
}

// fetchOutbox downloads remote to a free path in dest, then removes remote.
func (a *App) fetchOutbox(ctl, remote, dest, name string) (string, error) {
	if err := os.MkdirAll(dest, 0o700); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(dest, ".spot-download-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	cmd := a.attached(ctl, "cat -- "+shellQuote(remote))
	cmd.Stdout = tmp
	err = cmd.Run()
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", fmt.Errorf("download: %w", err)
	}
	p := freePath(dest, name)
	if err := os.Rename(tmp.Name(), p); err != nil {
		return "", err
	}
	if err := a.attached(ctl, "rm -f -- "+shellQuote(remote)).Run(); err != nil {
		logger.Warn("outbox remove failed", "file", remote, "err", err)
	}
	return p, nil
}
