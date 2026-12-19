package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// A path an agent prints names a file on the VM, which a click on the Mac
// cannot open. spot's iTerm profile hands every Cmd-click to spot link, which
// finds the file on the VM, copies it over the pane's attach to
// ~/Downloads/spot/<repo>/<session>/links/ and opens the copy.

// linkRecord tells spot link which attach the clicked pane belongs to.
type linkRecord struct {
	Repo      string `json:"repo"`
	Session   string `json:"session"`
	Dedicated string `json:"dedicated,omitempty"` // ID of the session's dedicated VM
	Ctl       string `json:"ctl"`                 // the attach's SSH master
	Tmux      string `json:"tmux"`                // tmux target, quoted for the shell
}

var validPane = regexp.MustCompile(`^[0-9A-Fa-f-]{36}$`)

// paneID is the iTerm session's own ID, the part of ITERM_SESSION_ID
// (w0t1p2:<uuid>) that stays the same when the pane moves.
func paneID(id string) string {
	_, pane, _ := strings.Cut(id, ":")
	if !validPane.MatchString(pane) {
		return ""
	}
	return pane
}

func linkRecordPath(dir, pane string) string {
	return filepath.Join(dir, "iterm", "link-"+pane+".json")
}

// recordLinks lets spot link find this attach from its pane, until the
// returned function is called.
func (a *App) recordLinks(r repo, name, ctl, tmux string) func() {
	pane := paneID(os.Getenv("ITERM_SESSION_ID"))
	if pane == "" {
		return func() {}
	}
	p := linkRecordPath(a.dir, pane)
	data, err := json.Marshal(linkRecord{Repo: r.name, Session: name, Dedicated: a.dedicated, Ctl: ctl, Tmux: tmux})
	if err == nil {
		err = os.WriteFile(p, data, 0o600)
	}
	if err != nil {
		logger.Warn("link record", "err", err)
	}
	return func() { _ = os.Remove(p) }
}

var (
	webURL = regexp.MustCompile(`^(https?://|mailto:)`)
	// bareURL is a URL printed without its scheme, such as github.com/a/b.
	bareURL    = regexp.MustCompile(`^([a-z0-9-]+\.)+[a-z]{2,}/`)
	lineSuffix = regexp.MustCompile(`(:[0-9]+(-[0-9]+)?(:[0-9]+)?|#L[0-9]+(C[0-9]+)?(-L?[0-9]+(C[0-9]+)?)?)$`)
)

// linkCandidates are the paths a clicked text may name, best first: as it
// is, without the punctuation around it, and without a line number.
func linkCandidates(text string) []string {
	text = strings.TrimPrefix(strings.TrimSpace(text), "file://")
	var c []string
	add := func(s string) {
		if s != "" && !strings.ContainsAny(s, "\n\r\x00") && !slices.Contains(c, s) {
			c = append(c, s)
		}
	}
	bare := strings.TrimRight(strings.TrimLeft(text, "\"'`([{<*"), "\"'`)]}>*.,;:!?")
	for _, s := range []string{text, bare} {
		add(s)
		add(lineSuffix.ReplaceAllString(s, ""))
	}
	return c
}

// findLink is the VM command that prints the kind (file or dir) and the
// absolute path of the first candidate that exists, looked up in the
// worktree and in the directory the pane is in.
func findLink(candidates []string, work, tmux string) string {
	return fmt.Sprintf(`w=%s; d=$(tmux display-message -p -t %s '#{pane_current_path}' 2>/dev/null)
for c in %s; do
  case $c in
  /*) set -- "$c" ;;
  "~/"*) set -- "$HOME/${c#??}" ;;
  *) set -- "$w/$c" "${d:-$w}/$c" ;;
  esac
  for f; do
    if [ -f "$f" ]; then echo "file $(realpath -s -- "$f")"; exit; fi
    if [ -d "$f" ]; then echo "dir $(realpath -s -- "$f")"; exit; fi
  done
done`, shellQuote(work), tmux, shellJoin(candidates))
}

// linkDest is where the copy of the VM file goes: below dir, at its path in
// the worktree, or at its whole path when it lies outside.
func linkDest(dir, work, file string) (string, error) {
	rel, ok := strings.CutPrefix(path.Clean(file), work+"/")
	if !ok {
		rel = strings.TrimPrefix(rel, "/")
	}
	if !path.IsAbs(file) || !filepath.IsLocal(rel) {
		return "", fmt.Errorf("unexpected path %q", file)
	}
	return filepath.Join(dir, filepath.FromSlash(rel)), nil
}

// viewable are the types whose default app shows a file without running it.
var viewable = []string{".md", ".markdown", ".txt", ".log", ".json", ".pdf", ".html", ".htm",
	".png", ".jpg", ".jpeg", ".gif", ".webp", ".svg"}

// openArgs are the arguments of open(1) for a file that came from the VM.
// An agent chooses what its links name, so a click must never run anything:
// other text (a .command script, say) opens in the text editor, and any
// other file is only shown in Finder.
func openArgs(file string) ([]string, error) {
	fi, err := os.Stat(file)
	if err != nil {
		return nil, err
	}
	if fi.IsDir() {
		return []string{"-R", file}, nil
	}
	if slices.Contains(viewable, strings.ToLower(filepath.Ext(file))) {
		return []string{file}, nil
	}
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	head, err := io.ReadAll(io.LimitReader(f, 8192))
	if err != nil {
		return nil, err
	}
	if isText(head) {
		return []string{"-t", file}, nil
	}
	return []string{"-R", file}, nil
}

// isText reports whether head, the start of a file, is UTF-8 text; its last
// character may be cut off.
func isText(head []byte) bool {
	for range utf8.UTFMax - 1 {
		if utf8.Valid(head) {
			break
		}
		head = head[:len(head)-1]
	}
	return utf8.Valid(head) && !bytes.Contains(head, []byte{0})
}

func openOnMac(file string) error {
	args, err := openArgs(file)
	if err != nil {
		return err
	}
	return exec.Command("open", args...).Run()
}

// link opens what was Cmd-clicked in the iTerm pane: a web address in the
// browser, a file on the VM as a copy on the Mac.
func (a *App) link(pane, text string) error {
	if webURL.MatchString(text) {
		return exec.Command("open", text).Run()
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	downloads := filepath.Join(home, "Downloads", "spot")
	candidates := linkCandidates(text)
	// What spot-send or an earlier click brought to the Mac.
	for _, c := range candidates {
		if rest, ok := strings.CutPrefix(c, "~/"); ok {
			c = filepath.Join(home, rest)
		}
		if c = filepath.Clean(c); strings.HasPrefix(c, downloads+"/") {
			if _, err := os.Stat(c); err == nil {
				return openOnMac(c)
			}
		}
	}
	if !validPane.MatchString(pane) {
		return fmt.Errorf("unexpected iTerm session %q", pane)
	}
	var rec linkRecord
	data, err := os.ReadFile(linkRecordPath(a.dir, pane))
	if err == nil {
		err = json.Unmarshal(data, &rec)
	}
	if err != nil {
		notify("this pane is not attached to a spot session; detach and attach it again to open its links")
		return fmt.Errorf("link record: %w", err)
	}
	if rec.Dedicated != "" {
		a.useDedicated(rec.Dedicated)
	}
	r := repo{name: rec.Repo}
	tell := func(msg string) { a.notice(rec.Ctl, rec.Tmux, "spot: "+msg) }
	if len(candidates) == 0 {
		return nil
	}
	out, err := a.attached(rec.Ctl, findLink(candidates, r.work(rec.Session), rec.Tmux)).Output()
	if err != nil {
		return fmt.Errorf("find %q on the VM: %w", text, err)
	}
	kind, file, _ := strings.Cut(strings.TrimSuffix(string(out), "\n"), " ")
	switch kind {
	case "file":
	case "dir":
		tell(file + " is a folder; spot-send copies it to the Mac as a zip")
		return nil
	default:
		if u := candidates[len(candidates)-1]; bareURL.MatchString(u) {
			return exec.Command("open", "https://"+u).Run()
		}
		// Any Cmd-clicked word arrives here; only a path deserves an answer.
		if strings.ContainsAny(text, "/.") {
			tell("no file " + candidates[0] + " on the VM")
		}
		return nil
	}
	p, err := linkDest(filepath.Join(downloads, r.name, rec.Session, "links"), r.work(rec.Session), file)
	if err == nil {
		err = a.fetchLink(rec.Ctl, file, p)
	}
	if err == nil {
		err = openOnMac(p)
	}
	if err != nil {
		tell("could not open " + file + " on the Mac: " + err.Error())
		return err
	}
	logger.Info("link opened", "file", file, "path", p)
	tell("opened a copy of " + file)
	return nil
}

// fetchLink copies the VM file to p, replacing an earlier copy. The copy is
// read-only, so nobody edits it expecting the VM to see the change.
func (a *App) fetchLink(ctl, file, p string) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".spot-link-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	cmd := a.attached(ctl, "cat -- "+shellQuote(file))
	cmd.Stdout = tmp
	if err := errors.Join(cmd.Run(), tmp.Chmod(0o400), tmp.Close()); err != nil {
		return fmt.Errorf("download: %w", err)
	}
	return os.Rename(tmp.Name(), p)
}

// notify shows a macOS notification.
func notify(msg string) {
	_ = exec.Command("osascript", "-e", "on run argv\ndisplay notification (item 1 of argv) with title \"spot\"\nend run", msg).Run()
}
