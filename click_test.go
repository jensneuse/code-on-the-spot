package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// vmScript returns a script that vm/startup.sh installs at path.
func vmScript(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile("vm/startup.sh")
	require.NoError(t, err)
	_, rest, found := strings.Cut(string(data), "cat > "+path+" <<'EOF'\n")
	require.True(t, found)
	script, _, found := strings.Cut(rest, "\nEOF\n")
	require.True(t, found)
	return script + "\n"
}

func TestSpotClick(t *testing.T) {
	wrapped := "\n https://example.com/auth?a=1&code_chal\n lenge=abcdefghijklmnopqrstuvwxyz0123456\n 789&state=xyz\n ──────\n"
	const wrappedURL = "https://example.com/auth?a=1&code_challenge=abcdefghijklmnopqrstuvwxyz0123456789&state=xyz"
	for _, tc := range []struct {
		name   string
		screen string
		info   string // width, height, history, scroll position
		x, y   int
		opened string
	}{
		{name: "first line of a wrapped url", screen: wrapped, x: 5, y: 1, opened: wrappedURL},
		{name: "middle line of a wrapped url", screen: wrapped, x: 5, y: 2, opened: wrappedURL},
		{name: "last line of a wrapped url", screen: wrapped, x: 5, y: 3, opened: wrappedURL},
		{name: "right of a wrapped url", screen: wrapped, x: 30, y: 3},
		{name: "below a wrapped url", screen: wrapped, x: 2, y: 4},
		{name: "url wrapped by the terminal", screen: "  go https://example.com/abcdefghijklmno\npqrs/t\n", x: 2, y: 1, opened: "https://example.com/abcdefghijklmnopqrs/t"},
		{name: "url on one line is the terminal's", screen: "see https://example.com/a\nnext\n", x: 10, y: 0},
		{name: "full line followed by outdented text", screen: " https://example.com/abcdefghijklmnopqr\nnext\n", x: 5, y: 0},
		{name: "text before a wrapped url", screen: "  go https://example.com/abcdefghijklmno\npqrs/t\n", x: 3, y: 0},
		{name: "sentence punctuation", screen: " (https://example.com/abcdefghijklmno_(b\n c)).\n", x: 10, y: 0, opened: "https://example.com/abcdefghijklmno_(bc)"},
		{name: "wide characters", screen: "日本 https://example.com/abcdefghijklmno\npqrs\n", x: 5, y: 0, opened: "https://example.com/abcdefghijklmnopqrs"},
		{name: "before a url after wide characters", screen: "日本 https://example.com/abcdefghijklmno\npqrs\n", x: 4, y: 0},
		{name: "shell syntax stays one argument", screen: "https://example.com/$(id);'x'abcdefghijk\nlm\n", x: 1, y: 0, opened: "https://example.com/$(id);'x'abcdefghijklm"},
		{name: "scrolled back", screen: "old\nhttps://example.com/old?abcdefghijklmnop\nqr\n", info: "40 10 5 5", x: 1, y: 1, opened: "https://example.com/old?abcdefghijklmnopqr"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			write := func(name, data string) {
				require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(data), 0o700))
			}
			info := tc.info
			if info == "" {
				info = "40 10 0 "
			}
			write("click.py", vmScript(t, "/usr/local/bin/spot-click"))
			write("screen", tc.screen)
			write("info", info+"\n")
			write("tmux", "#!/bin/sh\ncase $1 in\ndisplay-message) cat \"$STUB/info\" ;;\ncapture-pane) cat \"$STUB/screen\" ;;\nesac\n")
			write("spot-browser", "#!/bin/sh\nprintf '%s|' \"$@\" >> \"$STUB/opened\"\n")
			cmd := exec.Command("python3", filepath.Join(dir, "click.py"), "%1", strconv.Itoa(tc.x), strconv.Itoa(tc.y))
			cmd.Env = append(os.Environ(), "STUB="+dir, "PATH="+dir+":"+os.Getenv("PATH"))
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, string(out))
			opened, _ := os.ReadFile(filepath.Join(dir, "opened"))
			want := ""
			if tc.opened != "" {
				want = tc.opened + "|"
			}
			assert.Equal(t, want, string(opened))
		})
	}
}
