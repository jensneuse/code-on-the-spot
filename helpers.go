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
// own harness, as the next free <harness>-<n>, and returns the label.
func (a *App) startHelper(r repo, name string, s session, cmd []string) (string, error) {
	h := session{Harness: cmd[0], Base: s.Base}
	record := shellQuote(r.conversationPath(r.helperPrefix(name))) + `"$l"`
	// The conversation of an earlier helper with this label is not this one's.
	pick := fmt.Sprintf(`n=1; while tmux has-session -t "=%[1]s%[2]s-$n" 2>/dev/null; do n=$((n+1)); done; l=%[2]s-$n
rm -f %[3]s`, r.helperPrefix(name), cmd[0], record)
	if h.Harness == "opencode" && !slices.ContainsFunc(cmd[1:], picksOpencodeSession) {
		// spot-conversations cannot see which conversation opencode has
		// open, so spot chooses its ID.
		h.ID = newOpencodeID()
		cmd = slices.Concat([]string{"opencode", "--session", h.ID}, cmd[1:])
		pick += fmt.Sprintf("\nmkdir -p %s && echo %s > %s", shellQuote(r.conversationPath("")), h.ID, record)
	}
	return a.launchHelper(r, name, pick, h, helperCommand(r, name, cmd))
}

func picksOpencodeSession(arg string) bool {
	flag, _, _ := strings.Cut(arg, "=")
	return slices.Contains([]string{"-s", "--session", "-c", "--continue"}, flag)
}

// resumeHelper starts the attached helper again after the VM stopped, with
// the conversation it had open.
func (a *App) resumeHelper(r repo, name string, s session) error {
	h, err := a.resumeSession(r, r.helperPrefix(name)+a.helper, session{Harness: helperHarness(a.helper), Base: s.Base})
	if err != nil {
		return err
	}
	cmd := helperCommand(r, name, []string{h.Harness})
	if h.ID != "" {
		a.say("resuming %s", a.helper)
		cmd = "bash -lc " + shellQuote("spot-term bash -c "+shellQuote(h.command(true)))
	} else {
		a.say("starting %s again", a.helper)
	}
	_, err = a.launchHelper(r, name, "l="+shellQuote(a.helper), h, cmd)
	return err
}

// helperCommand starts a harness with a conversation of its own.
func helperCommand(r repo, name string, cmd []string) string {
	if cmd[0] == "codex" {
		// Codex asks to trust every new folder (codexTrusted).
		cmd = slices.Concat([]string{"codex", "-c", `projects={"` + r.work(name) + `"={trust_level="trusted"}}`}, cmd[1:])
	}
	return shellJoin(append([]string{"spot-harness"}, cmd...))
}

// launchHelper runs cmd in the helper's tmux session; pick is VM shell that
// sets its label, $l.
func (a *App) launchHelper(r repo, name, pick string, h session, cmd string) (string, error) {
	var env []string
	for _, v := range a.sessionVars(r, name, h) {
		env = append(env, "-e", shellQuote(v))
	}
	out, err := a.remote(fmt.Sprintf(`%s
tmux new-session -d -s %s"$l" -c %s %s %s && echo "$l"`, pick, shellQuote(r.helperPrefix(name)), shellQuote(r.work(name)),
		strings.Join(env, " "), shellQuote(cmd)))
	if err != nil {
		return "", fmt.Errorf("start %s in session %s: %w", h.Harness, name, err)
	}
	label := strings.TrimSpace(out)
	if !validHelper.MatchString(label) {
		return "", fmt.Errorf("start %s in session %s: unexpected name %q", h.Harness, name, label)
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
	tmux := r.helperPrefix(name) + label
	if _, err := a.remote("tmux kill-session -t " + shellQuote("="+tmux) + " && rm -f " + shellQuote(r.conversationPath(tmux))); err != nil {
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
	if err == nil {
		return nil
	}
	// One that ran when the VM stopped: attaching resumes its conversation.
	out, rerr := a.remote(fmt.Sprintf("ls %s 2>/dev/null | sed -n %s", shellQuote(r.conversationPath("")), shellQuote("s/^"+r.helperPrefix(name)+"//p")))
	if rerr != nil {
		return rerr
	}
	if h, rerr := findHelper(parseHelpers(out), want, name); rerr == nil {
		a.helper = h
		return nil
	}
	return err
}
