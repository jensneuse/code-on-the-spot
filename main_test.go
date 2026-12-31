package main

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestShellQuote(t *testing.T) {
	got := shellJoin([]string{"go", "test", "./...", "it's", "a b", "", "$HOME"})
	assert.Equal(t, `go test ./... 'it'\''s' 'a b' '' '$HOME'`, got)
}

func TestSessionCommand(t *testing.T) {
	claude := session{Harness: "claude", ID: "1234", Args: []string{"--model", "opus 5"}}
	assert.Equal(t, `claude --session-id 1234 --dangerously-skip-permissions --model 'opus 5'`, claude.command(false))
	// Falls back to a new conversation only when --resume itself failed, not
	// when a signal (VM shutdown) killed it; the exit status is kept.
	assert.Equal(t, `claude --resume 1234 --dangerously-skip-permissions --model 'opus 5'; rc=$?; if [ $rc -gt 0 ] && [ $rc -lt 128 ]; then claude --session-id 1234 --dangerously-skip-permissions --model 'opus 5'; rc=$?; fi; (exit $rc)`, claude.command(true))

	codex := session{Harness: "codex", Args: []string{"-m", "o3"}}
	// Codex trusts the worktree, $PWD when the command runs, without asking.
	assert.Equal(t, `codex -c "projects={\"$PWD\"={trust_level=\"trusted\"}}" --dangerously-bypass-approvals-and-sandbox -m o3`, codex.command(false))
	assert.Equal(t, `codex -c "projects={\"$PWD\"={trust_level=\"trusted\"}}" resume --last --dangerously-bypass-approvals-and-sandbox -m o3`, codex.command(true))
	adopted := session{Harness: "codex", ID: "01a00000-0000-7000-8000-000000000001"}
	assert.Equal(t, `codex -c "projects={\"$PWD\"={trust_level=\"trusted\"}}" resume 01a00000-0000-7000-8000-000000000001 --dangerously-bypass-approvals-and-sandbox`, adopted.command(true))

	agy := session{Harness: "agy", Args: []string{"--model", "carbon"}}
	assert.Equal(t, `agy --dangerously-skip-permissions --model carbon`, agy.command(false))
	assert.Equal(t, `agy --continue --dangerously-skip-permissions --model carbon`, agy.command(true))
	agy.ID = "1234"
	assert.Equal(t, `agy --conversation 1234 --dangerously-skip-permissions --model carbon`, agy.command(true))

	assert.Equal(t, `bash -l; rc=$?; [ $rc -lt 128 ] || rc=1; (exit $rc)`, session{Harness: "shell"}.command(false))
	assert.Equal(t, `bash -l --norc; rc=$?; [ $rc -lt 128 ] || rc=1; (exit $rc)`, session{Harness: "shell", Args: []string{"--norc"}}.command(true))

	oc := session{Harness: "opencode", ID: "ses_1", Args: []string{"-p", "hi"}}
	assert.Equal(t, `opencode --standalone --session ses_1 --dangerously-skip-permissions -p hi`, oc.command(false))
	assert.Equal(t, `opencode --standalone --session ses_1 --dangerously-skip-permissions -p hi`, oc.command(true))
	assert.Equal(t, `opencode --standalone --session ses_1 --auto`, session{Harness: "opencode", ID: "ses_1", Args: []string{"--auto"}}.command(true))

	// A harness that was cut off while it worked resumes with a prompt.
	claude.Prompt, codex.Prompt, agy.Prompt, oc.Prompt = "go on", "go on", "go on", "go on"
	assert.Equal(t, `claude --resume 1234 'go on' --dangerously-skip-permissions --model 'opus 5'; rc=$?; if [ $rc -gt 0 ] && [ $rc -lt 128 ]; then claude --session-id 1234 --dangerously-skip-permissions --model 'opus 5'; rc=$?; fi; (exit $rc)`, claude.command(true))
	const trusted = `codex -c "projects={\"$PWD\"={trust_level=\"trusted\"}}"`
	assert.Equal(t, trusted+` resume --last 'go on' --dangerously-bypass-approvals-and-sandbox -m o3; rc=$?; if [ $rc -eq 2 ]; then `+
		trusted+` resume --last --dangerously-bypass-approvals-and-sandbox -m o3; rc=$?; fi; (exit $rc)`, codex.command(true))
	assert.Equal(t, `agy --conversation 1234 --dangerously-skip-permissions --model carbon --prompt-interactive 'go on'`, agy.command(true))
	// opencode only fills its input with the prompt; Enter submits it.
	assert.Equal(t, `(n=0; for _ in $(seq 60); do sleep 1; [ "$(cat "/run/spot/agents/${TMUX_PANE#%}" 2>/dev/null)" != working ] && [ $n -lt 5 ] || break; `+
		`if tmux capture-pane -p -t "$TMUX_PANE" | grep -F 'go on' >/dev/null; then tmux send-keys -t "$TMUX_PANE" Enter; n=$((n+1)); fi; done) & `+
		`opencode --standalone --session ses_1 --dangerously-skip-permissions -p hi --prompt 'go on'`, oc.command(true))

	// A mode the user chose replaces yolo mode.
	assert.Equal(t, `claude --session-id 1 --permission-mode plan`, session{Harness: "claude", ID: "1", Args: []string{"--permission-mode", "plan"}}.command(false))
	assert.Equal(t, `codex -c "projects={\"$PWD\"={trust_level=\"trusted\"}}" -s read-only`, session{Harness: "codex", Args: []string{"-s", "read-only"}}.command(false))
	assert.Equal(t, `agy --mode=plan`, session{Harness: "agy", Args: []string{"--mode=plan"}}.command(false))
}

func TestTmuxName(t *testing.T) {
	assert.Equal(t, "wunder-fix_login_1", repo{name: "wunder"}.tmuxName("fix.login:1"))
}

// TestSnapshot checks that the snapshot commit holds staged, unstaged and
// untracked changes, leaves ignored files out, and leaves the index alone.
func TestSnapshot(t *testing.T) {
	dir := t.TempDir()
	git := func(args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		return strings.TrimSpace(string(out))
	}
	write := func(name, content string) {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644))
	}
	git("init", "-q")
	write(".gitignore", "ignored\n")
	write("a", "1")
	git("add", ".")
	git("commit", "-qm", "init")
	write("a", "2")
	write("b", "new")
	write("ignored", "x")
	git("add", "a")
	staged := git("diff", "--cached", "--name-only")

	t.Setenv("GIT_COMMITTER_NAME", "t")
	t.Setenv("GIT_COMMITTER_EMAIL", "t@t")
	t.Setenv("GIT_AUTHOR_NAME", "t")
	t.Setenv("GIT_AUTHOR_EMAIL", "t@t")
	commit, err := snapshot(dir)
	require.NoError(t, err)

	assert.Equal(t, ".gitignore\na\nb", git("ls-tree", "--name-only", commit))
	assert.Equal(t, "2", git("show", commit+":a"))
	assert.Equal(t, git("rev-parse", "HEAD"), git("rev-parse", commit+"^"))
	assert.Equal(t, staged, git("diff", "--cached", "--name-only"))
	assert.Equal(t, "?? b", git("status", "--porcelain", "--untracked-files=all", "b"))
}

func TestSSHKeyIsCreatedOnceAndReused(t *testing.T) {
	a := &App{dir: t.TempDir()}
	first, err := a.sshKey()
	require.NoError(t, err)
	second, err := a.sshKey()
	require.NoError(t, err)
	assert.Equal(t, first, second)
	pub, err := os.ReadFile(filepath.Join(a.dir, "id_ed25519.pub"))
	require.NoError(t, err)
	assert.Equal(t, first, string(pub))
}

func TestSnapshotWithoutCommitsAndWithoutFilters(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("GIT_COMMITTER_NAME", "t")
	t.Setenv("GIT_COMMITTER_EMAIL", "t@t")
	t.Setenv("GIT_AUTHOR_NAME", "t")
	t.Setenv("GIT_AUTHOR_EMAIL", "t@t")
	git := func(args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		return strings.TrimSpace(string(out))
	}
	ran := filepath.Join(t.TempDir(), "filter-ran")
	git("init", "-q")
	git("config", "filter.x.clean", "touch "+ran+"; tr a-z A-Z")
	git("config", "filter.x.required", "true")
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitattributes"), []byte("*.txt filter=x\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hi\n"), 0o644))

	commit, err := snapshot(dir)
	require.NoError(t, err)

	assert.Equal(t, ".gitattributes\na.txt", git("ls-tree", "--name-only", commit))
	assert.Equal(t, "hi", git("show", commit+":a.txt"))
	assert.Equal(t, "", git("log", "--format=%P", "-1", commit))
	_, err = os.Stat(ran)
	assert.ErrorIs(t, err, fs.ErrNotExist)
}
