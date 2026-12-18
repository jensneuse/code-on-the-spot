package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"

	"golang.org/x/term"
)

// Secrets live in the login keychain as one generic password per scope, of
// this service: a JSON object from environment variable name to value. The
// scope is a repository's name, or globalScope for every session (repository
// names always end in -<hex>, so they never clash with it). On every connect
// spot writes them to RAM on the VM (/run/spot/env/<scope>, gone on every
// stop), where login shells export the global ones and then their
// repository's.
const secretsService = "code-on-the-spot-secrets"

const globalScope = "global"

var errNotInKeychain = errors.New("not in the keychain")

var validEnvName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func envPath(scope string) string { return "/run/spot/env/" + scope }

func loadSecrets(scope string) (map[string]string, error) {
	data, err := keychainLoad(secretsService, scope)
	if errors.Is(err, errNotInKeychain) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	secrets := map[string]string{}
	if err := json.Unmarshal(data, &secrets); err != nil {
		return nil, fmt.Errorf("secrets of %s in the keychain: %w", scope, err)
	}
	return secrets, nil
}

func saveSecrets(scope string, secrets map[string]string) error {
	data, err := json.Marshal(secrets)
	if err != nil {
		return err
	}
	return keychainSave(secretsService, scope, "spot secrets ("+scope+")", data)
}

// envFile is the shell script the VM's login shells source. Its first line
// names the secrets, for SPOT_SECRETS.
func envFile(secrets map[string]string) string {
	if len(secrets) == 0 {
		return ""
	}
	names := slices.Sorted(maps.Keys(secrets))
	var b strings.Builder
	fmt.Fprintf(&b, "# spot secrets: %s\n", strings.Join(names, " "))
	for _, k := range names {
		fmt.Fprintf(&b, "export %s=%s\n", k, shellQuote(secrets[k]))
	}
	return b.String()
}

// readSecret reads a value from the terminal without echo, or from a pipe
// (such as `op read op://...`) without its trailing newline.
func readSecret(in *os.File, name string) (string, error) {
	var data []byte
	var err error
	if term.IsTerminal(int(in.Fd())) {
		fmt.Fprintf(os.Stderr, "value of %s: ", name)
		data, err = term.ReadPassword(int(in.Fd()))
		fmt.Fprintln(os.Stderr)
	} else {
		data, err = io.ReadAll(in)
	}
	if err != nil {
		return "", err
	}
	v := strings.TrimRight(string(data), "\r\n")
	if v == "" {
		return "", fmt.Errorf("empty value for %s", name)
	}
	return v, nil
}

// pushSecrets writes a scope's secrets to RAM on the VM, or removes the
// file when there are none. Values go through stdin, never the command line.
func (a *App) pushSecrets(scope string) error {
	secrets, err := loadSecrets(scope)
	if errors.Is(err, errKeychainRefused) && self.replaced() {
		args := []string{"push-secrets", scope}
		if a.dedicated != "" {
			args = append(args, "--dedicated", a.dedicated)
		}
		return self.run(context.Background(), args...)
	}
	if err != nil {
		return err
	}
	path := shellQuote(envPath(scope))
	script := "rm -f " + path
	if len(secrets) > 0 {
		script = "umask 077; mkdir -p /run/spot/env; cat > " + path + ".tmp && mv " + path + ".tmp " + path
	}
	cmd := a.ssh(nil, script)
	cmd.Stdin = strings.NewReader(envFile(secrets))
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// secret runs spot secret set|rm|ls [--global] for the current repository,
// or for every session, and hands a change to the VM right away when it is
// running.
func (a *App) secret(ctx context.Context, args []string) error {
	global := slices.Contains(args, "--global") || slices.Contains(args, "-g")
	args = slices.DeleteFunc(args, func(s string) bool { return s == "--global" || s == "-g" })
	if len(args) == 0 || args[0] == "ls" && len(args) != 1 || args[0] != "ls" && len(args) != 2 {
		return errSecretUsage
	}
	r, rerr := currentRepo()
	if args[0] == "ls" {
		scopes := []string{globalScope}
		if rerr == nil && !global {
			scopes = append(scopes, r.name)
		}
		for _, scope := range scopes {
			secrets, err := loadSecrets(scope)
			if err != nil {
				return err
			}
			label := "global"
			if scope != globalScope {
				label = "repository " + scope
			}
			for _, k := range slices.Sorted(maps.Keys(secrets)) {
				fmt.Printf("%s\t%s\n", k, label)
			}
		}
		return nil
	}
	scope := globalScope
	if !global {
		if rerr != nil {
			return fmt.Errorf("%w; --global stores a secret for every session", rerr)
		}
		scope = r.name
	}
	secrets, err := loadSecrets(scope)
	if err != nil {
		return err
	}
	name := args[1]
	if !validEnvName.MatchString(name) {
		return fmt.Errorf("invalid name %q: letters, digits and _, not starting with a digit", name)
	}
	switch args[0] {
	case "set":
		v, err := readSecret(os.Stdin, name)
		if err != nil {
			return err
		}
		secrets[name] = v
	case "rm":
		if _, ok := secrets[name]; !ok {
			return fmt.Errorf("no secret %s in %s", name, scope)
		}
		delete(secrets, name)
	default:
		return errSecretUsage
	}
	if err := saveSecrets(scope, secrets); err != nil {
		return err
	}
	inst, err := a.instance(ctx)
	if err != nil {
		return err
	}
	if inst == nil || inst.Status != "RUNNING" {
		a.say("stored; %s gets the change at its next start", a.cfg.Name)
		return nil
	}
	// ensureUp forwards the secrets with the other credentials.
	a.allowStart = false
	if err := a.ensureUp(ctx); err != nil {
		return err
	}
	a.say("%s has the change; new shells and harness starts pick it up,", a.cfg.Name)
	a.say("a running harness reloads with: . /etc/profile.d/spot.sh")
	return nil
}

var errSecretUsage = errors.New("usage: spot secret set|rm <NAME> [--global], spot secret ls [--global]")
