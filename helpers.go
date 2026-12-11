package main

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// A session runs its own harness in the tmux session <repo>-<name>. More
// harnesses and shells in the same worktree each run in a tmux session of
// their own, <repo>-<name>~<harness>-<n> (a helper), so every terminal pane
// attaches to exactly one of them. The session finishes when the last of
// them quits.

var validHelper = regexp.MustCompile(`^(claude|codex|agy|opencode|shell)-[0-9]{1,3}$`)

func (r repo) helperPrefix(name string) string { return r.tmuxName(name) + "~" }

// target is the tmux session the terminal attaches to.
func (a *App) target(r repo, name string) string {
	if a.helper != "" {
		return shellQuote("=" + r.helperPrefix(name) + a.helper)
	}
	return r.tmuxTarget(name)
}

func helperHarness(label string) string {
	h, _, _ := strings.Cut(label, "-")
	return h
}

// startHelper starts cmd (a harness and its arguments) next to the session's
// own harness, as label or the next free <harness>-<n>, and returns the label.
func (a *App) startHelper(r repo, name string, s session, label string, cmd []string) (string, error) {
	if cmd[0] == "codex" {
		// Codex asks to trust every new folder (codexTrusted).
		cmd = slices.Concat([]string{"codex", "-c", `projects={"` + r.work(name) + `"={trust_level="trusted"}}`}, cmd[1:])
	}
	var env []string
	for _, v := range a.sessionVars(r, name, session{Harness: cmd[0], Base: s.Base}) {
		env = append(env, "-e", shellQuote(v))
	}
	pick := fmt.Sprintf(`n=1; while tmux has-session -t "=%s%s-$n" 2>/dev/null; do n=$((n+1)); done; l=%s-$n`, r.helperPrefix(name), cmd[0], cmd[0])
	if label != "" {
		pick = "l=" + shellQuote(label)
	}
	out, err := a.remote(fmt.Sprintf(`%s
tmux new-session -d -s %s"$l" -c %s %s %s && echo "$l"`, pick, shellQuote(r.helperPrefix(name)), shellQuote(r.work(name)),
		strings.Join(env, " "), shellQuote(shellJoin(append([]string{"spot-harness"}, cmd...)))))
	if err != nil {
		return "", fmt.Errorf("start %s in session %s: %w", cmd[0], name, err)
	}
	label = strings.TrimSpace(out)
	if !validHelper.MatchString(label) {
		return "", fmt.Errorf("start %s in session %s: unexpected name %q", cmd[0], name, label)
	}
	return label, nil
}

// helpers lists the labels of the session's running helpers.
func (a *App) helpers(r repo, name string) ([]string, error) {
	out, err := a.remote(fmt.Sprintf("tmux ls -F '#{session_name}' 2>/dev/null | sed -n %s || true", shellQuote("s/^"+r.helperPrefix(name)+"//p")))
	if err != nil {
		return nil, err
	}
	return parseHelpers(out), nil
}

func parseHelpers(out string) []string {
	var labels []string
	for l := range strings.FieldsSeq(out) {
		if validHelper.MatchString(l) {
			labels = append(labels, l)
		}
	}
	slices.Sort(labels)
	return labels
}

// findHelper picks the helper named want: a label (codex-2), or a harness
// with one helper running.
func findHelper(labels []string, want, name string) (string, error) {
	if slices.Contains(labels, want) {
		return want, nil
	}
	var match []string
	for _, l := range labels {
		if helperHarness(l) == want {
			match = append(match, l)
		}
	}
	switch len(match) {
	case 0:
		return "", fmt.Errorf("no %s runs in session %s; spot %s %s starts one", want, name, want, name)
	case 1:
		return match[0], nil
	}
	return "", fmt.Errorf("several %s run in session %s; name one: %s", want, name, strings.Join(match, ", "))
}

// closeHelper ends one helper; the session finishes when nothing is left.
func (a *App) closeHelper(r repo, name, want string) error {
	s, err := a.readSession(r, name)
	if err != nil {
		return err
	}
	if s == nil {
		return fmt.Errorf("no session %s for %s", name, r.name)
	}
	if want == s.Harness {
		return fmt.Errorf("%s is session %s's own harness; quit it in its terminal, or remove the session: spot rm %s", want, name, name)
	}
	labels, err := a.helpers(r, name)
	if err != nil {
		return err
	}
	label, err := findHelper(labels, want, name)
	if err != nil {
		return err
	}
	if _, err := a.remote("tmux kill-session -t " + shellQuote("="+r.helperPrefix(name)+label)); err != nil {
		return fmt.Errorf("close %s: %w", label, err)
	}
	a.say("closed %s in session %s", label, name)
	if a.sessionState(r, name) == "exited" {
		return a.finish(r, name, *s)
	}
	return nil
}

// helperDetached reports how an attach to a helper ended, and finishes the
// session when that helper was the last thing running in it.
func (a *App) helperDetached(r repo, name string, s session, err error, closed bool) error {
	labels, lerr := a.helpers(r, name)
	if lerr != nil {
		return lerr
	}
	if slices.Contains(labels, a.helper) {
		if err != nil && !closed {
			return fmt.Errorf("attach: %w", err)
		}
		a.say("detached; %s keeps running. Reattach with: spot attach %s %s", a.helper, name, a.helper)
		return nil
	}
	a.say("%s ended", a.helper)
	if a.sessionState(r, name) == "exited" {
		return a.finish(r, name, s)
	}
	return nil
}

// chooseHelper points the attach at the harness want (a harness or a label),
// unless that is the session's own.
func (a *App) chooseHelper(r repo, name, want string) error {
	s, err := a.readSession(r, name)
	if err != nil {
		return err
	}
	if s == nil {
		return fmt.Errorf("no session %s for %s", name, r.name)
	}
	if want == s.Harness {
		return nil
	}
	labels, err := a.helpers(r, name)
	if err != nil {
		return err
	}
	a.helper, err = findHelper(labels, want, name)
	return err
}
