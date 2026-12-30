package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
	"google.golang.org/api/compute/v1"
)

const sshHost = "spot-vm"

// errVMStopped is returned by ensureUp when the VM is stopped and starting
// it was not allowed (a reconnect must not undo an idle stop).
var errNoHostKeys = errors.New("the VM has not published its host keys yet")

var errVMStopped = errors.New("the VM is stopped")

// sshKey returns the public half of spot's own key, creating it on first use.
func (a *App) sshKey() (string, error) {
	priv := filepath.Join(a.dir, "id_ed25519")
	if pub, err := publicKeyOf(priv); !errors.Is(err, fs.ErrNotExist) {
		return pub, err
	}
	_, privKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", err
	}
	block, err := ssh.MarshalPrivateKey(privKey, "spot")
	if err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(a.dir, ".key-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(pem.EncodeToMemory(block)); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	// Link fails when another spot process created the key first; both then
	// use that one.
	if err := os.Link(tmp.Name(), priv); err != nil && !errors.Is(err, fs.ErrExist) {
		return "", err
	}
	pub, err := publicKeyOf(priv)
	if err != nil {
		return "", err
	}
	return pub, os.WriteFile(priv+".pub", []byte(pub), 0o644)
}

// publicKeyOf derives the authorized_keys line from the private key file.
func publicKeyOf(priv string) (string, error) {
	data, err := os.ReadFile(priv)
	if err != nil {
		return "", err
	}
	signer, err := ssh.ParsePrivateKey(data)
	if err != nil {
		return "", fmt.Errorf("%s: %w", priv, err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey()))) + " spot\n", nil
}

// writeSSHConfig points the spot-vm host at the instance through an IAP
// tunnel. The host key alias carries the instance ID, so a recreated VM
// does not trip host key checking.
func (a *App) writeSSHConfig(inst *compute.Instance) error {
	conf := fmt.Sprintf(`Host %[1]s
  HostName %[2]s
  User spot
  IdentityFile %[3]s/id_ed25519
  IdentitiesOnly yes
  UserKnownHostsFile %[3]s/known_hosts-%[4]d
  GlobalKnownHostsFile none
  HostKeyAlias spot-%[4]d
  StrictHostKeyChecking yes
  ProxyCommand %[5]s tunnel %[6]s %[7]s %[2]s %%p
  ControlMaster auto
  ControlPath %[3]s/cm-sa-%[4]d
  ControlPersist 10m
  ServerAliveInterval 15
  ServerAliveCountMax 4
  SetEnv TERM=xterm-256color
`, sshHost, inst.Name, a.dir, inst.Id, shellQuote(a.exe), a.cfg.Project, a.cfg.Zone)
	return os.WriteFile(a.sshConfig, []byte(conf), 0o600)
}

// ssh returns a command running args (already shell-quoted) on the VM.
func (a *App) ssh(flags []string, remote string) *exec.Cmd {
	args := append([]string{"-F", a.sshConfig}, flags...)
	args = append(args, sshHost)
	if remote != "" {
		args = append(args, remote)
	}
	return exec.Command("ssh", args...)
}

// remote runs a shell snippet on the VM and returns its stdout.
func (a *App) remote(script string) (string, error) {
	cmd := a.ssh(nil, script)
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	return string(out), err
}

// ensureUp creates or starts the VM and waits until it accepts commands.
func (a *App) ensureUp(ctx context.Context) error {
	if flag, err := a.budgetExceeded(ctx); err != nil {
		return err
	} else if flag != "" {
		return fmt.Errorf("monthly budget spent (period starting %s); the budget guard stopped the VM", flag)
	}
	inst, err := a.instance(ctx)
	if err != nil {
		return err
	}
	if inst == nil {
		if !a.allowStart {
			return errors.New("the VM was deleted")
		}
		if a.dedicated != "" && !a.newDedicated {
			return fmt.Errorf("the dedicated VM %s does not exist (spot ls lists them)", a.dedicated)
		}
		a.say("creating %s (%s, spot) in %s; first boot installs toolchains, about 5 minutes", a.cfg.Name, a.cfg.Machine, a.cfg.Zone)
		if err := a.createInstance(ctx); err != nil {
			if a.dedicated != "" && strings.Contains(err.Error(), "QUOTA_EXCEEDED") {
				return fmt.Errorf("create instance: %w\nspot ls lists the dedicated VMs; spot <harness> <session> runs another harness in an existing session, spot rm --dedicated <id> deletes a VM", err)
			}
			return fmt.Errorf("create instance: %w", err)
		}
		a.created = true
		if inst, err = a.instance(ctx); err != nil {
			return err
		}
		if inst == nil {
			return fmt.Errorf("the VM %s disappeared after creation", a.cfg.Name)
		}
	}
	// spot reconfigures and starts only a VM it created.
	if inst.Labels["spot"] != "vm" {
		return fmt.Errorf("instance %s exists without the label spot=vm; it is not spot's VM", inst.Name)
	}
	if err := a.syncMetadata(ctx, inst); err != nil {
		return fmt.Errorf("update metadata: %w", err)
	}
	if err := a.dropPublicIP(ctx, inst); err != nil {
		return fmt.Errorf("remove public IP: %w", err)
	}
	for inst.Status != "RUNNING" {
		switch inst.Status {
		case "TERMINATED", "STOPPED", "SUSPENDED":
			if !a.allowStart {
				return errVMStopped
			}
			// The rule may have changed since the VM was created.
			if err := a.checkFirewall(ctx); err != nil {
				return err
			}
			a.say("starting %s", a.cfg.Name)
			if err := a.startInstance(ctx, inst.Status == "SUSPENDED"); err != nil {
				return fmt.Errorf("start instance: %w", err)
			}
		default:
			time.Sleep(3 * time.Second)
		}
		if inst, err = a.instance(ctx); err != nil {
			return err
		}
		if inst == nil {
			return fmt.Errorf("the VM %s disappeared", a.cfg.Name)
		}
	}
	if err := a.writeSSHConfig(inst); err != nil {
		return err
	}
	if err := a.waitReady(ctx, inst); err != nil {
		return err
	}
	if a.created {
		if err := a.syncConfig(); err != nil {
			a.say("harness config: %v; retry with spot sync-config", err)
		}
	}
	return nil
}

// syncMetadata brings the VM's spot-managed metadata (startup script,
// hardening flags) to what this binary carries. The startup script runs on
// the next boot. A spot that was rebuilt while it ran leaves the script to
// the new binary: otherwise old and new terminals replace each other's
// script on every reconnect, which takes seconds and fails when they race.
func (a *App) syncMetadata(ctx context.Context, inst *compute.Instance) error {
	want, err := a.managedMetadata()
	if err != nil {
		return err
	}
	if self.replaced() {
		delete(want, "startup-script")
	}
	md := inst.Metadata
	if md == nil {
		md = &compute.Metadata{}
		inst.Metadata = md
	}
	changed := false
	// The legacy key would authorize keys besides spot's.
	if i := slices.IndexFunc(md.Items, func(it *compute.MetadataItems) bool { return it.Key == "sshKeys" }); i >= 0 {
		md.Items = slices.Delete(md.Items, i, i+1)
		changed = true
	}
	for k, v := range want {
		i := slices.IndexFunc(md.Items, func(it *compute.MetadataItems) bool { return it.Key == k })
		switch {
		case i < 0:
			md.Items = append(md.Items, &compute.MetadataItems{Key: k, Value: new(v)})
		case md.Items[i].Value == nil || *md.Items[i].Value != v:
			md.Items[i].Value = new(v)
		default:
			continue
		}
		changed = true
	}
	if !changed {
		return nil
	}
	op, err := a.gce.Instances.SetMetadata(a.cfg.Project, a.cfg.Zone, inst.Name, md).Context(ctx).Do()
	if err != nil {
		return err
	}
	if err := a.waitZoneOp(ctx, op); err != nil {
		return err
	}
	if inst.Status == "RUNNING" {
		a.say("updated the VM's metadata; a new startup script applies on the next boot")
	}
	return nil
}

// managedMetadata is the instance metadata spot owns. It is reconciled on
// every connect, so config changes reach the VM and no other SSH key stays.
func (a *App) managedMetadata() (map[string]string, error) {
	pub, err := a.sshKey()
	if err != nil {
		return nil, err
	}
	return map[string]string{
		"startup-script":    startupScript,
		"ssh-keys":          "spot:" + strings.TrimSpace(pub),
		"spot-idle-minutes": strconv.Itoa(a.cfg.IdleMinutes),
		"spot-max-hours":    strconv.Itoa(a.cfg.MaxHours),
		// The guest agent publishes the SSH host keys here, so spot can pin
		// them instead of trusting the first connection.
		"enable-guest-attributes": "TRUE",
		// Only spot's own key, never project-wide keys.
		"block-project-ssh-keys": "TRUE",
		"enable-oslogin":         "FALSE",
	}, nil
}

// pinHostKeys enrolls the VM's SSH host keys once per instance, read from
// its guest attributes through the authenticated Compute API. Later changes
// are not accepted: a changed key fails SSH's strict host key check.
func (a *App) pinHostKeys(ctx context.Context, inst *compute.Instance) error {
	path := filepath.Join(a.dir, fmt.Sprintf("known_hosts-%d", inst.Id))
	alias := fmt.Sprintf("spot-%d ", inst.Id)
	if _, err := os.Stat(path); err == nil {
		return nil
	}
	attrs, err := a.gce.Instances.GetGuestAttributes(a.cfg.Project, a.cfg.Zone, inst.Name).QueryPath("hostkeys/").Context(ctx).Do()
	if isNotFound(err) {
		return errNoHostKeys
	}
	if err != nil {
		return err
	}
	var lines []string
	if attrs.QueryValue != nil {
		for _, e := range attrs.QueryValue.Items {
			key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(e.Key + " " + strings.TrimSpace(e.Value)))
			if err != nil || key.Type() != e.Key {
				return fmt.Errorf("invalid host key %q from guest attributes", e.Key)
			}
			lines = append(lines, alias+strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))))
		}
	}
	if len(lines) == 0 {
		return errNoHostKeys
	}
	// Written whole or not at all: a partial file would pin a partial key set.
	tmp, err := os.CreateTemp(a.dir, "known_hosts-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(strings.Join(lines, "\n") + "\n"); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func (a *App) waitReady(ctx context.Context, inst *compute.Instance) error {
	deadline := time.Now().Add(20 * time.Minute)
	said := false
	for {
		// The VM may go down while we wait (idle stop, preemption).
		cur, err := a.instance(ctx)
		if err == nil && (cur == nil || cur.Status != "RUNNING") {
			return errVMStopped
		}
		var stderr strings.Builder
		err = a.pinHostKeys(ctx, inst)
		// The startup script publishes the host keys within seconds of boot;
		// a VM that booted with an older spot's script never does.
		if errors.Is(err, errNoHostKeys) && cur != nil {
			if started, perr := time.Parse(time.RFC3339, cur.LastStartTimestamp); perr == nil && time.Since(started) > 5*time.Minute {
				return errors.New("the VM booted without publishing its host keys (an older spot's startup script); restart it: spot restart")
			}
		}
		if err == nil {
			probe := a.ssh([]string{"-o", "ConnectTimeout=20"}, "test -f /run/spot/ready")
			probe.Stderr = &stderr
			err = probe.Run()
		}
		if err == nil {
			if err := a.forwardCredentials(); err != nil {
				return err
			}
			if err := a.matchCuaDriver(); err != nil {
				a.say("cua-driver on the VM: %v", err)
			}
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("VM not ready after 20 minutes (%s); see /var/log/spot-startup.log via `spot ssh`: %w", strings.TrimSpace(stderr.String()), err)
		}
		if !said {
			a.say("waiting for the VM to finish booting")
			said = true
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
}

// forwardCredentials copies the GitHub token, the global secrets and the
// current repository's into RAM on the VM (cleared on every stop) and sets the git
// identity, so agents can fetch, commit, push and call APIs.
// A failed lookup keeps what the VM already has.
func (a *App) forwardCredentials() error {
	token, err := exec.Command("gh", "auth", "token").Output()
	if err != nil || len(strings.TrimSpace(string(token))) == 0 {
		a.say("gh auth token failed; the VM keeps its GitHub token, if any")
	}
	// Without --global, so an identity set only in this repository counts.
	name, _ := exec.Command("git", "config", "user.name").Output()
	email, _ := exec.Command("git", "config", "user.email").Output()
	// Any spot command from the Mac counts as someone being there for the
	// idle watchdog's max_hours cap.
	script := "umask 077"
	if a.allowStart {
		script += "; date +%s > /run/spot/presence"
	}
	if len(strings.TrimSpace(string(token))) > 0 {
		script += "; cat > /run/spot/gh-token.tmp && mv /run/spot/gh-token.tmp /run/spot/gh-token"
	}
	for k, v := range map[string][]byte{"user.name": name, "user.email": email} {
		if s := strings.TrimSpace(string(v)); s != "" {
			script += fmt.Sprintf("; git config --global %s %s", k, shellQuote(s))
		}
	}
	cmd := a.ssh(nil, script)
	cmd.Stdin = strings.NewReader(strings.TrimSpace(string(token)))
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return err
	}
	// The global secrets and those of the repository the command runs in
	// (secrets.go).
	scopes := []string{globalScope}
	if r, err := currentRepo(); err == nil {
		scopes = append(scopes, r.name)
	}
	for _, scope := range scopes {
		if err := a.pushSecrets(scope); err != nil {
			a.say("secrets of %s: %v; the VM keeps the ones it has", scope, err)
		}
	}
	return nil
}

// down stops the VM. Without force it refuses while a terminal is attached
// to a session: stopping would cut that agent off mid-work.
func (a *App) down(ctx context.Context, force bool) error {
	inst, err := a.instance(ctx)
	if err != nil || inst == nil {
		return err
	}
	if inst.Labels["spot"] != "vm" {
		return fmt.Errorf("instance %s exists without the label spot=vm; it is not spot's VM", inst.Name)
	}
	if inst.Status == "TERMINATED" {
		a.say("%s is already stopped", a.cfg.Name)
		return nil
	}
	if !force && inst.Status == "RUNNING" {
		out, err := a.remote("tmux list-clients -F '#{session_name}' 2>/dev/null | sort -u")
		if err != nil {
			return fmt.Errorf("check for attached terminals (--force skips it): %w", err)
		}
		if attached := strings.Fields(out); len(attached) > 0 {
			return fmt.Errorf("terminals are attached to %s; detach them or pass --force", strings.Join(attached, ", "))
		}
	}
	op, err := a.gce.Instances.Stop(a.cfg.Project, a.cfg.Zone, a.cfg.Name).Context(ctx).Do()
	if err != nil {
		return err
	}
	return a.waitZoneOp(ctx, op)
}

func (a *App) status(ctx context.Context) error {
	inst, err := a.instance(ctx)
	if err != nil {
		return err
	}
	if a.dedicated == "" {
		vms, err := a.dedicatedVMs(ctx)
		if err != nil {
			return err
		}
		for _, vm := range vms {
			fmt.Printf("%s: %s (spot status --dedicated %s)\n", dedicatedName(a.cfg.Name, vm.id), vm.status, vm.id)
		}
	}
	if inst == nil {
		fmt.Printf("%s: not created (spot up creates it)\n", a.cfg.Name)
		return nil
	}
	fmt.Printf("%s: %s, %s spot in %s, idle stop after %dm\n", inst.Name, inst.Status,
		filepath.Base(inst.MachineType), a.cfg.Zone, a.cfg.IdleMinutes)
	if flag, err := a.budgetExceeded(ctx); err == nil && flag != "" {
		fmt.Printf("budget: spent for the period starting %s; spot up refuses to start\n", flag)
	}
	if inst.Status != "RUNNING" {
		return nil
	}
	if err := a.writeSSHConfig(inst); err != nil {
		return err
	}
	if err := a.pinHostKeys(ctx, inst); err != nil {
		return err
	}
	out, err := a.remote(`uptime; df -h --output=size,used,avail,pcent / | tail -1 | sed 's/^/boot: /'; df -h --output=size,used,avail,pcent /data | tail -1 | sed 's/^/data: /'; ` +
		`du -sh /data/cache/go-build 2>/dev/null | sed 's/^/go build cache: /'; ` +
		`ls /run/spot/jobs | wc -l | sed 's/^/running jobs: /'; tmux ls 2>/dev/null || echo 'no sessions'`)
	fmt.Print(out)
	return err
}
