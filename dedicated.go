package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// A dedicated VM runs one session without neighbours (benchmarks). Every
// session started with --dedicated gets a VM of its own, <name>-dedicated-<id>
// with a data disk of its own (the prefix lets an IAM condition allow
// deleting only these); removing the session deletes both. Commands on an
// existing dedicated VM name it by the ID spot ls prints.
// spot remembers which sessions live where, so spot attach and spot rm find
// them without the flag.

const dedicatedFlag = "--dedicated"

// legacyDedicatedID names <name>-dedicated, the single dedicated VM older
// spot versions created.
const legacyDedicatedID = "dedicated"

var validDedicatedID = regexp.MustCompile(`^[a-z0-9]{1,20}$`)

// dedicatedName is the name of the dedicated VM with this ID.
func dedicatedName(base, id string) string {
	if id == legacyDedicatedID {
		return base + "-dedicated"
	}
	return base + "-dedicated-" + id
}

// startsDedicated tells the commands for which --dedicated creates a new VM.
func startsDedicated(cmd string) bool { return slices.Contains(harnesses, cmd) || cmd == "adopt" }

// cutDedicated removes --dedicated from args before any "--", and for
// commands on an existing VM the ID after it.
func cutDedicated(args []string) (rest []string, dedicated bool, id string, err error) {
	end := len(args)
	if i := slices.Index(args, "--"); i >= 0 {
		end = i
	}
	i := slices.Index(args[:end], dedicatedFlag)
	if i < 0 {
		return args, false, "", nil
	}
	if i == 0 {
		return nil, false, "", errors.New("put --dedicated after the command")
	}
	rest = slices.Delete(slices.Clone(args), i, i+1)
	if startsDedicated(rest[0]) {
		return rest, true, "", nil
	}
	if i+1 >= end || !validDedicatedID.MatchString(args[i+1]) {
		return nil, false, "", errors.New("--dedicated needs the ID of a dedicated VM (spot ls lists them)")
	}
	return slices.Delete(rest, i, i+1), true, args[i+1], nil
}

func newDedicatedID() string {
	b := make([]byte, 3)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// useDedicated points the app at the dedicated VM with this ID.
func (a *App) useDedicated(id string) {
	if a.dedicated != "" {
		return
	}
	a.dedicated = id
	a.cfg.Name = dedicatedName(a.cfg.Name, id)
	a.sshConfig = filepath.Join(a.dir, "ssh_config-"+id)
}

func (a *App) dedicatedRecord(r repo, name string) string {
	return filepath.Join(a.dir, "dedicated", r.name, name)
}

// dedicatedID returns the ID of the session's dedicated VM, or "".
func (a *App) dedicatedID(r repo, name string) string {
	id, _ := a.readDedicated(r, name)
	return id
}

// readDedicated returns the ID of the session's dedicated VM and the
// repository's top level on this Mac, into which the cleanup of stale VMs
// fetches (cleanup.go). Records of older spot versions hold no top level;
// a command that finds the session from its repository adds it.
func (a *App) readDedicated(r repo, name string) (id, root string) {
	data, err := os.ReadFile(a.dedicatedRecord(r, name))
	if err != nil {
		return "", ""
	}
	id, root, _ = strings.Cut(strings.TrimSpace(string(data)), "\n")
	if !validDedicatedID.MatchString(id) {
		id = legacyDedicatedID // older spot versions left the record empty
	}
	if root == "" && r.root != "" {
		a.writeDedicated(r, name, id)
		root = r.root
	}
	return id, root
}

func (a *App) writeDedicated(r repo, name, id string) {
	p := a.dedicatedRecord(r, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err == nil {
		_ = os.WriteFile(p, []byte(id+"\n"+r.root+"\n"), 0o600)
	}
}

// markDedicated records the session on the current dedicated VM, or forgets it.
func (a *App) markDedicated(r repo, name string, on bool) {
	if !on {
		_ = os.Remove(a.dedicatedRecord(r, name))
		return
	}
	a.writeDedicated(r, name, a.dedicated)
}

// checkDedicatedName refuses a new session under the name of one that
// lives on a dedicated VM.
func (a *App) checkDedicatedName(r repo, name string) error {
	if id := a.dedicatedID(r, name); id != "" {
		return fmt.Errorf("session %s is on dedicated VM %s; spot attach %s resumes it, spot rm %s removes it", name, id, name, name)
	}
	return nil
}

type dedicatedVM struct {
	id, status string
	stopped    time.Time // when a TERMINATED VM stopped
}

// dedicatedVMs lists the project's dedicated VMs.
func (a *App) dedicatedVMs(ctx context.Context) ([]dedicatedVM, error) {
	list, err := a.gce.Instances.List(a.cfg.Project, a.cfg.Zone).Filter("labels.spot=vm").Context(ctx).Do()
	if err != nil {
		return nil, fmt.Errorf("list the dedicated VMs (spot's role needs compute.instances.list, see the README's Google Cloud setup): %w", err)
	}
	var vms []dedicatedVM
	for _, inst := range list.Items {
		id, ok := strings.CutPrefix(inst.Name, a.cfg.Name+"-dedicated-")
		if inst.Name == dedicatedName(a.cfg.Name, legacyDedicatedID) {
			id, ok = legacyDedicatedID, true
		}
		if !ok || !validDedicatedID.MatchString(id) {
			continue
		}
		vm := dedicatedVM{id: id, status: inst.Status}
		if inst.Status == "TERMINATED" {
			vm.stopped, _ = time.Parse(time.RFC3339, inst.LastStopTimestamp)
		}
		vms = append(vms, vm)
	}
	return vms, nil
}

// listDedicated prints the dedicated VMs, each with the session of r it
// holds as far as this Mac knows.
func (a *App) listDedicated(ctx context.Context, r repo) error {
	sessions := map[string]string{}
	entries, _ := os.ReadDir(filepath.Join(a.dir, "dedicated", r.name))
	for _, e := range entries {
		if validName.MatchString(e.Name()) {
			sessions[a.dedicatedID(r, e.Name())] = e.Name()
		}
	}
	vms, err := a.dedicatedVMs(ctx)
	for _, vm := range vms {
		s := sessions[vm.id]
		if s == "" {
			s = "(no session of " + r.name + " known here)"
		}
		fmt.Printf("%-24s %-10s dedicated VM %s: spot ssh --dedicated %s\n", s, strings.ToLower(vm.status), vm.id, vm.id)
	}
	return err
}

// deleteDedicated deletes the current dedicated VM and its data disk, and
// forgets the sessions recorded on it.
func (a *App) deleteDedicated(ctx context.Context) error {
	inst, err := a.instance(ctx)
	if err != nil {
		return err
	}
	if inst != nil {
		if inst.Labels["spot"] != "vm" {
			return fmt.Errorf("instance %s exists without the label spot=vm; it is not spot's VM", inst.Name)
		}
		op, err := a.gce.Instances.Delete(a.cfg.Project, a.cfg.Zone, inst.Name).Context(ctx).Do()
		if err != nil {
			return fmt.Errorf("delete %s (spot needs the role spotCliDedicated, see the README's Google Cloud setup): %w", inst.Name, err)
		}
		if err := a.waitZoneOp(ctx, op); err != nil {
			return err
		}
	}
	disk, err := a.gce.Disks.Get(a.cfg.Project, a.cfg.Zone, a.cfg.Name+dataDiskSuffix).Context(ctx).Do()
	if err != nil && !isNotFound(err) {
		return err
	}
	if err == nil {
		if disk.Labels["spot"] != "data" {
			return fmt.Errorf("disk %s exists without the label spot=data; it is not spot's disk", disk.Name)
		}
		op, err := a.gce.Disks.Delete(a.cfg.Project, a.cfg.Zone, disk.Name).Context(ctx).Do()
		if err != nil {
			return fmt.Errorf("delete %s (spot needs the role spotCliDedicated, see the README's Google Cloud setup): %w", disk.Name, err)
		}
		if err := a.waitZoneOp(ctx, op); err != nil {
			return err
		}
	}
	records, _ := filepath.Glob(filepath.Join(a.dir, "dedicated", "*", "*"))
	for _, p := range records {
		if a.dedicatedID(repo{name: filepath.Base(filepath.Dir(p))}, filepath.Base(p)) == a.dedicated {
			_ = os.Remove(p)
		}
	}
	a.say("deleted %s and its data disk", a.cfg.Name)
	return nil
}
