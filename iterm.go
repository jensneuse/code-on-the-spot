package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/term"
)

// In iTerm2, spot gives its panes a profile of their own, "spot": the
// user's profile plus Cmd-D, Cmd-Shift-D and Cmd-T opening a split or a tab
// that runs spot pick. spot switches a pane to it while attached and back
// afterwards, so these keys change only in spot's panes. A Cmd-click there
// goes to spot link, which opens files of the VM (link.go).

const (
	itermProfile = "spot"
	// A fixed GUID: the key bindings name the profile by it.
	itermGUID = "5b0f6d7e-2c4a-4f1e-9a53-7370ee5b0001"
	// Key binding actions, from iTerm2's iTermKeyBindingAction.h.
	itermNewTabWithProfile            = 27
	itermSplitHorizontallyWithProfile = 28
	itermSplitVerticallyWithProfile   = 29
	itermCmd                          = 0x100000
	itermShift                        = 0x20000
)

func inITerm() bool {
	return os.Getenv("TERM_PROGRAM") == "iTerm.app" && term.IsTerminal(int(os.Stdout.Fd()))
}

// itermProfileJSON is the Dynamic Profile: parent's settings and key
// bindings, plus spot's three and spot link for Cmd-clicks.
func itermProfileJSON(parent string, parentKeys map[string]any, command, linkCommand string) ([]byte, error) {
	keys := maps.Clone(parentKeys)
	if keys == nil {
		keys = map[string]any{}
	}
	bind := func(ch rune, mods, action int) {
		keys[fmt.Sprintf("0x%x-0x%x", ch, mods)] = map[string]any{"Action": action, "Text": itermGUID}
	}
	bind('t', itermCmd, itermNewTabWithProfile)
	bind('d', itermCmd, itermSplitVerticallyWithProfile)
	bind('d', itermCmd|itermShift, itermSplitHorizontallyWithProfile)
	bind('D', itermCmd|itermShift, itermSplitHorizontallyWithProfile)
	return json.MarshalIndent(map[string]any{"Profiles": []any{map[string]any{
		"Name":                        itermProfile,
		"Guid":                        itermGUID,
		"Dynamic Profile Parent Name": parent,
		"Custom Command":              "Yes",
		"Command":                     command,
		"Keyboard Map":                keys,
		// "raw command" runs for any clicked text, not only for paths that
		// exist on the Mac. iTerm fills in the pane's ID and the text,
		// escaped for the shell.
		"Semantic History": map[string]any{"action": "raw command", "text": linkCommand + ` \(id) \1`},
	}}}, "", "  ")
}

// itermProfileParent is the parent's name in a Dynamic Profile spot wrote.
func itermProfileParent(data []byte) string {
	var p struct {
		Profiles []struct {
			Parent string `json:"Dynamic Profile Parent Name"`
		}
	}
	if json.Unmarshal(data, &p) != nil || len(p.Profiles) == 0 {
		return ""
	}
	return p.Profiles[0].Parent
}

// itermParentKeys reads the key bindings of the iTerm profile named parent,
// which a Dynamic Profile's own key bindings would otherwise replace.
func itermParentKeys(home, parent string) map[string]any {
	plist := filepath.Join(home, "Library", "Preferences", "com.googlecode.iterm2.plist")
	for i := 0; ; i++ {
		name, err := exec.Command("plutil", "-extract", fmt.Sprintf("New Bookmarks.%d.Name", i), "raw", "-o", "-", plist).Output()
		if err != nil {
			return nil
		}
		if strings.TrimSpace(string(name)) != parent {
			continue
		}
		// As XML: plutil refuses to write some maps (an empty one) as JSON.
		out, err := exec.Command("plutil", "-extract", fmt.Sprintf("New Bookmarks.%d.Keyboard Map", i), "xml1", "-o", "-", plist).Output()
		if err != nil {
			return nil
		}
		keys, err := parsePlist(out)
		if err != nil {
			logger.Warn("iterm key bindings", "err", err)
			return nil
		}
		m, _ := keys.(map[string]any)
		return m
	}
}

// parsePlist decodes an XML property list of dictionaries, arrays, strings,
// numbers and booleans.
func parsePlist(data []byte) (any, error) {
	d := xml.NewDecoder(bytes.NewReader(data))
	for {
		tok, err := d.Token()
		if err != nil {
			return nil, err
		}
		if se, ok := tok.(xml.StartElement); ok && se.Name.Local != "plist" {
			return plistValue(d, se)
		}
	}
}

func plistValue(d *xml.Decoder, se xml.StartElement) (any, error) {
	switch se.Name.Local {
	case "dict":
		m := map[string]any{}
		key := ""
		for {
			tok, err := d.Token()
			if err != nil {
				return nil, err
			}
			switch t := tok.(type) {
			case xml.EndElement:
				return m, nil
			case xml.StartElement:
				if t.Name.Local == "key" {
					if err := d.DecodeElement(&key, &t); err != nil {
						return nil, err
					}
					continue
				}
				v, err := plistValue(d, t)
				if err != nil {
					return nil, err
				}
				m[key] = v
			}
		}
	case "array":
		var a []any
		for {
			tok, err := d.Token()
			if err != nil {
				return nil, err
			}
			switch t := tok.(type) {
			case xml.EndElement:
				return a, nil
			case xml.StartElement:
				v, err := plistValue(d, t)
				if err != nil {
					return nil, err
				}
				a = append(a, v)
			}
		}
	case "true", "false":
		return se.Name.Local == "true", d.Skip()
	}
	var text string
	if err := d.DecodeElement(&text, &se); err != nil {
		return nil, err
	}
	switch se.Name.Local {
	case "integer":
		return strconv.ParseInt(strings.TrimSpace(text), 10, 64)
	case "real":
		return strconv.ParseFloat(strings.TrimSpace(text), 64)
	case "string":
		return text, nil
	}
	return nil, fmt.Errorf("unsupported plist element %s", se.Name.Local)
}

// ensureItermProfile writes spot's Dynamic Profile, based on the profile
// of the pane spot runs in.
func (a *App) ensureItermProfile() {
	if a.itermReady {
		return
	}
	a.itermReady = true
	home, err := os.UserHomeDir()
	if err != nil {
		return
	}
	p := filepath.Join(home, "Library", "Application Support", "iTerm2", "DynamicProfiles", "spot.json")
	old, _ := os.ReadFile(p)
	parent := os.Getenv("ITERM_PROFILE")
	if parent == itermProfile || parent == "" {
		// A pane spot opened: keep the parent the profile already has.
		parent = cmp.Or(itermProfileParent(old), "Default")
	}
	shell := cmp.Or(os.Getenv("SHELL"), "/bin/zsh")
	data, err := itermProfileJSON(parent, itermParentKeys(home, parent), shell+` -lc "exec `+shellQuote(a.exe)+` pick"`, shellQuote(a.exe)+" link")
	if err != nil || bytes.Equal(old, data) {
		return
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		logger.Warn("iterm profile", "err", err)
		return
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		logger.Warn("iterm profile", "err", err)
		return
	}
	if err := os.Rename(tmp, p); err != nil {
		logger.Warn("iterm profile", "err", err)
		return
	}
	if old == nil {
		a.say("added the iTerm profile spot: in a spot pane, Cmd-D splits right, Cmd-Shift-D splits below and Cmd-T opens a tab, each asking what to run; Cmd-click opens a file of the VM")
	}
}

// paneRecord tells spot pick, in a split or tab opened from a spot pane,
// which session that pane was attached to.
type paneRecord struct {
	Root    string `json:"root"`
	Session string `json:"session"`
}

// paneKeys are the iTerm window-and-tab and window parts of
// ITERM_SESSION_ID (w0t1p2:<uuid>), most specific first.
func paneKeys(id string) []string {
	loc, _, _ := strings.Cut(id, ":")
	w, t, ok := strings.Cut(loc, "t")
	if !ok || !strings.HasPrefix(w, "w") {
		return nil
	}
	tab, _, _ := strings.Cut(t, "p")
	return []string{w + "t" + tab, w}
}

func (a *App) recordPane(r repo, name string) {
	data, err := json.Marshal(paneRecord{Root: r.root, Session: name})
	if err != nil {
		return
	}
	dir := filepath.Join(a.dir, "iterm")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	for _, k := range paneKeys(os.Getenv("ITERM_SESSION_ID")) {
		_ = os.WriteFile(filepath.Join(dir, k+".json"), data, 0o600)
	}
}

func readPane(dir string) (paneRecord, bool) {
	for _, k := range paneKeys(os.Getenv("ITERM_SESSION_ID")) {
		data, err := os.ReadFile(filepath.Join(dir, "iterm", k+".json"))
		var rec paneRecord
		if err == nil && json.Unmarshal(data, &rec) == nil && rec.Root != "" && validName.MatchString(rec.Session) {
			return rec, true
		}
	}
	return paneRecord{}, false
}

// itermAttach switches the pane to spot's profile for an attach, whose SSH
// master and tmux target the pane's links go through, and returns the
// function that switches it back.
func (a *App) itermAttach(r repo, name, ctl, tmux string) func() {
	if !inITerm() {
		return func() {}
	}
	a.ensureItermProfile()
	a.recordPane(r, name)
	forgetLinks := a.recordLinks(r, name, ctl, tmux)
	fmt.Print("\x1b]1337;SetProfile=" + itermProfile + "\a")
	orig := os.Getenv("ITERM_PROFILE")
	return func() {
		forgetLinks()
		if orig != "" && orig != itermProfile {
			fmt.Print("\x1b]1337;SetProfile=" + orig + "\a")
		}
	}
}

// pick asks what to run in a new split or tab and returns the directory
// and spot arguments to run it with; ok is false for a plain shell.
func pick(dir string) (root string, args []string, another, ok bool) {
	rec, known := readPane(dir)
	if !known || !term.IsTerminal(int(os.Stdin.Fd())) {
		fmt.Println("spot: no spot session is known for this iTerm window; here is a shell.")
		return "", nil, false, false
	}
	harnessKeys := []struct {
		key     byte
		harness string
	}{{'c', "claude"}, {'x', "codex"}, {'g', "agy"}, {'o', "opencode"}, {'s', "shell"}}
	fmt.Printf("Open in session %s (%s):\r\n\r\n", rec.Session, filepath.Base(rec.Root))
	for _, h := range harnessKeys {
		fmt.Printf("  %c  %s\r\n", h.key, h.harness)
	}
	fmt.Print("\r\n  n  new session, then a letter above\r\n  esc  a plain shell here\r\n")
	old, err := term.MakeRaw(int(os.Stdin.Fd()))
	if err != nil {
		return "", nil, false, false
	}
	defer func() { _ = term.Restore(int(os.Stdin.Fd()), old) }()
	fresh := false
	buf := make([]byte, 1)
	for {
		if _, err := os.Stdin.Read(buf); err != nil {
			return "", nil, false, false
		}
		switch buf[0] {
		case 'n':
			fresh = true
			fmt.Print("\r\nnew session with: ")
			continue
		case 0x1b, 'q', 3, 4:
			fmt.Print("\r\n")
			return "", nil, false, false
		}
		for _, h := range harnessKeys {
			if buf[0] == h.key {
				fmt.Print("\r\n")
				if fresh {
					return rec.Root, []string{h.harness}, false, true
				}
				return rec.Root, []string{h.harness, rec.Session}, true, true
			}
		}
	}
}

type anotherKey struct{}

// runPick is spot pick: the command of spot's iTerm profile.
func runPick(ctx context.Context, dir string) (int, error) {
	root, args, another, ok := pick(dir)
	if ok {
		if err := os.Chdir(root); err != nil {
			return 1, err
		}
		if another {
			ctx = context.WithValue(ctx, anotherKey{}, true)
		}
		return run(ctx, args)
	}
	shell := cmp.Or(os.Getenv("SHELL"), "/bin/zsh")
	return 1, syscall.Exec(shell, []string{shell, "-l"}, os.Environ())
}
