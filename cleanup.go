package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// A dedicated VM nobody resumes keeps costing its disks. Once a day a spot
// command starts `spot sweep` in the background, which starts every
// dedicated VM stopped for over staleAfter whose session this Mac knows,
// finishes the session like a harness exit (commits fetched into local
// spot/<name>, VM deleted when nothing is left uncommitted) and stops a VM
// it keeps. The next spot command prints what it did.

const (
	staleAfter = 7 * 24 * time.Hour
	sweepEvery = 24 * time.Hour
)

func (a *App) noticesPath() string { return filepath.Join(a.dir, "notices") }

// showNotices prints what a background sweep reported, once.
func (a *App) showNotices() {
	p := a.noticesPath()
	shown := p + ".shown"
	if os.Rename(p, shown) != nil {
		return
	}
	data, _ := os.ReadFile(shown)
	_ = os.Remove(shown)
	_, _ = os.Stderr.Write(data)
}

// startSweep starts `spot sweep` in the background at most once a day, and
// only while this Mac knows dedicated sessions.
func (a *App) startSweep() {
	if records, _ := filepath.Glob(filepath.Join(a.dir, "dedicated", "*", "*")); len(records) == 0 {
		return
	}
	stamp := filepath.Join(a.dir, "sweep-stamp")
	if fi, err := os.Stat(stamp); err == nil && time.Since(fi.ModTime()) < sweepEvery {
		return
	}
	if err := os.WriteFile(stamp, nil, 0o600); err != nil {
		return
	}
	cmd := exec.Command(a.exe, "sweep")
	// Its own session: closing the terminal does not end it.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		logger.Warn("start sweep", "err", err)
		return
	}
	_ = cmd.Process.Release()
}

// stale tells whether the cleanup handles this dedicated VM.
func stale(vm dedicatedVM, now time.Time) bool {
	return vm.status == "TERMINATED" && !vm.stopped.IsZero() && now.Sub(vm.stopped) > staleAfter
}

// dedicatedSession returns the one session this Mac recorded on the
// dedicated VM, with the repository it fetches into.
func (a *App) dedicatedSession(id string) (r repo, name string, ok bool) {
	records, _ := filepath.Glob(filepath.Join(a.dir, "dedicated", "*", "*"))
	n := 0
	for _, p := range records {
		rr := repo{name: filepath.Base(filepath.Dir(p))}
		recID, root := a.readDedicated(rr, filepath.Base(p))
		if recID != id {
			continue
		}
		n++
		rr.root = root
		r, name = rr, filepath.Base(p)
	}
	if n != 1 || r.root == "" {
		return repo{}, "", false
	}
	if fi, err := os.Stat(r.root); err != nil || !fi.IsDir() {
		return repo{}, "", false
	}
	return r, name, true
}

// sweepDedicated cleans up the stale dedicated VMs (`spot sweep`).
func (a *App) sweepDedicated(ctx context.Context) error {
	vms, err := a.dedicatedVMs(ctx)
	if err != nil {
		return err
	}
	for _, vm := range vms {
		if !stale(vm, time.Now()) {
			continue
		}
		r, name, ok := a.dedicatedSession(vm.id)
		if !ok {
			logger.Info("stale dedicated VM without a session known here", "id", vm.id)
			continue
		}
		d := &App{cfg: a.cfg, dir: a.dir, sshConfig: a.sshConfig, gce: a.gce, exe: a.exe, allowStart: true, notices: a.noticesPath()}
		d.useDedicated(vm.id)
		d.say("dedicated VM %s (session %s) was stopped for %d days; spot finishes the session", vm.id, name, int(time.Since(vm.stopped).Hours()/24))
		if err := d.cleanStale(ctx, r, name); err != nil {
			d.say("cleaning up dedicated VM %s: %v", vm.id, err)
		}
	}
	return nil
}

// cleanStale finishes the session on the current dedicated VM, which
// deletes the VM when nothing is left uncommitted, and stops a VM it keeps.
func (a *App) cleanStale(ctx context.Context, r repo, name string) error {
	if err := a.ensureUp(ctx); err != nil {
		return err
	}
	s, err := a.readSession(r, name)
	if err != nil {
		return errors.Join(err, a.down(ctx, false))
	}
	if s == nil {
		// spot-gc removes a stopped session that holds no work.
		a.say("session %s is gone from the VM", name)
		return a.deleteDedicated(ctx)
	}
	// finish takes the exit marker; one the harness left keeps its status.
	exit := shellQuote(r.exitPath(name))
	out, err := a.remote(fmt.Sprintf(`if [ -e %[1]s ]; then echo had; else echo 0 > %[1]s; fi`, exit))
	if err != nil {
		return errors.Join(err, a.down(ctx, false))
	}
	if err := a.finish(r, name, *s); err != nil {
		if strings.TrimSpace(out) != "had" {
			_, _ = a.remote("rm -f " + exit)
		}
		return errors.Join(err, a.down(ctx, false))
	}
	if inst, err := a.instance(ctx); err != nil || inst == nil {
		return err
	}
	return a.down(ctx, false)
}
