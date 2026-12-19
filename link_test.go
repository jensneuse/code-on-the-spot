package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPaneID(t *testing.T) {
	assert.Equal(t, "4C1A6E3B-0000-4000-8000-000000000000", paneID("w0t12p3:4C1A6E3B-0000-4000-8000-000000000000"))
	assert.Equal(t, "", paneID("w0t12p3:../../x"))
	assert.Equal(t, "", paneID(""))
}

func TestLinkCandidates(t *testing.T) {
	for text, want := range map[string][]string{
		"docs/plan.md":              {"docs/plan.md"},
		"docs/plan.md:12":           {"docs/plan.md:12", "docs/plan.md"},
		"docs/plan.md:439-443,":     {"docs/plan.md:439-443,", "docs/plan.md:439-443", "docs/plan.md"},
		"main.go:12:4":              {"main.go:12:4", "main.go"},
		"(/tmp/a.md).":              {"(/tmp/a.md).", "/tmp/a.md"},
		"`~/plan.md`":               {"`~/plan.md`", "~/plan.md"},
		"file:///data/a b.md#L3-L9": {"/data/a b.md#L3-L9", "/data/a b.md"},
		"--dedicated":               {"--dedicated"},
		"a\nb":                      nil,
		"":                          nil,
	} {
		assert.Equal(t, want, linkCandidates(text), text)
	}
}

func TestFindLink(t *testing.T) {
	work := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(work, "docs"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(work, "docs", "it's $x.md"), nil, 0o600))
	for text, want := range map[string]string{
		"docs/it's $x.md:3": "file " + work + "/docs/it's $x.md\n",
		"docs/../docs":      "dir " + work + "/docs\n",
		"$(touch pwned)":    "",
	} {
		// No tmux and no GNU realpath on the Mac: the worktree is the base.
		script := `tmux() { false; }; realpath() { python3 -c 'import os,sys; print(os.path.normpath(sys.argv[1]))' "$3"; }; ` +
			findLink(linkCandidates(text), work, "'=x'")
		cmd := exec.Command("bash", "-c", script)
		cmd.Dir = work
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		assert.Equal(t, want, string(out), text)
	}
	assert.NoFileExists(t, filepath.Join(work, "pwned"))
}

func TestLinkDest(t *testing.T) {
	for file, want := range map[string]string{
		"/data/work/r/s/docs/plan.md":   "/links/docs/plan.md",
		"/home/spot/.claude/plans/a.md": "/links/home/spot/.claude/plans/a.md",
		"/data/work/r/s/../../../x":     "/links/data/x",
		"/data/work/r/s2/a.md":          "/links/data/work/r/s2/a.md",
	} {
		got, err := linkDest("/links", "/data/work/r/s", file)
		require.NoError(t, err)
		assert.Equal(t, want, got, file)
	}
	for _, file := range []string{"", "../x", "/"} {
		_, err := linkDest("/links", "/data/work/r/s", file)
		assert.Error(t, err, file)
	}
}

func TestOpenArgs(t *testing.T) {
	dir := t.TempDir()
	for name, tc := range map[string]struct{ content, flag string }{
		"plan.md":     {"# Plan", ""},
		"shot.PNG":    {"\x89PNG\x00", ""},
		"run.command": {"#!/bin/sh\n", "-t"},
		"main.go":     {"package main", "-t"},
		"cut.go":      {strings.Repeat("a", 8191) + "é", "-t"},
		"tool":        {"\xcf\xfa\xed\xfe\x00", "-R"},
	} {
		p := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(p, []byte(tc.content), 0o600))
		want := []string{p}
		if tc.flag != "" {
			want = []string{tc.flag, p}
		}
		got, err := openArgs(p)
		require.NoError(t, err)
		assert.Equal(t, want, got, name)
	}
	// A folder named like an app must not launch.
	app := filepath.Join(dir, "x.app")
	require.NoError(t, os.Mkdir(app, 0o700))
	got, err := openArgs(app)
	require.NoError(t, err)
	assert.Equal(t, []string{"-R", app}, got)
}

// TestFileLink runs spot-term's rewrite of file links from the startup script.
func TestFileLink(t *testing.T) {
	script, err := os.ReadFile("vm/startup.sh")
	require.NoError(t, err)
	_, rest, ok := strings.Cut(string(script), "cat > /usr/local/bin/spot-term <<'EOF'\n")
	require.True(t, ok)
	src, _, ok := strings.Cut(rest, "\nEOF\n")
	require.True(t, ok)
	for in, want := range map[string]string{
		"\x1b]8;id=1;file:///a/b.md\x1b\\":                   "\x1b]8;id=1;file:///a/b.md#spot\x1b\\",
		"\x1b]8;;file://spot/a/b.md\a":                       "\x1b]8;;file:///a/b.md#spot\a",
		"\x1b]8;;file:///a/b.go#L12\x1b\\":                   "\x1b]8;;file:///a/b.go#L12\x1b\\",
		"\x1b]8;;https://example.com/a\x1b\\x\x1b]8;;\x1b\\": "\x1b]8;;https://example.com/a\x1b\\x\x1b]8;;\x1b\\",
	} {
		cmd := exec.Command("python3", "-c", `import os, sys
ns = {"__name__": "spot_term"}
exec(sys.argv[1], ns)
sys.stdout.buffer.write(ns["filter_out"](sys.stdin.buffer.read(), None, None)[0])`, src)
		cmd.Stdin = strings.NewReader(in)
		out, err := cmd.Output()
		require.NoError(t, err)
		assert.Equal(t, want, string(out))
	}
}
