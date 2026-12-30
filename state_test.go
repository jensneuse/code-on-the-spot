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

// TestSessionState runs the state script against a fake tmux.
func TestSessionState(t *testing.T) {
	r := repo{name: "repo"}
	for _, tc := range []struct {
		name  string
		tmux  []string // running tmux sessions
		files []string // in .spot
		want  string
	}{
		{"running", []string{"repo-s", "repo-s~codex-1"}, []string{"s.json"}, "running"},
		{"own harness quit", []string{"repo-s~codex-1"}, []string{"s.json", "s.exit"}, "helpers"},
		// A helper's terminal reconnected first after the VM stopped: the
		// session's own harness was killed, not quit, and must be resumed.
		{"killed with the VM, helper back", []string{"repo-s~codex-1"}, []string{"s.json"}, "ended"},
		{"finishing next to a helper", []string{"repo-s~codex-1"}, []string{"s.json", "s.finishing"}, "helpers"},
		{"exited", nil, []string{"s.json", "s.exit"}, "exited"},
		{"finishing", nil, []string{"s.json", "s.finishing"}, "finishing"},
		{"killed with the VM", nil, []string{"s.json"}, "ended"},
		{"removed", nil, nil, "removed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			spot := filepath.Join(dir, "work", "repo", ".spot")
			require.NoError(t, os.MkdirAll(spot, 0o755))
			for _, f := range append([]string{"../../../ready"}, tc.files...) {
				require.NoError(t, os.WriteFile(filepath.Join(spot, f), nil, 0o644))
			}
			require.NoError(t, os.WriteFile(filepath.Join(dir, "sessions"), []byte(strings.Join(append(tc.tmux, ""), "\n")), 0o644))
			fake := "#!/bin/sh\ncase $1 in\nhas-session) grep -qxF -- \"${3#=}\" " + dir + "/sessions ;;\nls) cat " + dir + "/sessions ;;\nesac\n"
			require.NoError(t, os.WriteFile(filepath.Join(dir, "tmux"), []byte(fake), 0o755))

			script := strings.NewReplacer("/data/work", dir+"/work", "/run/spot/ready", dir+"/ready").Replace(r.stateScript("s"))
			cmd := exec.Command("bash", "-c", script)
			cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"))
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, string(out))
			assert.Equal(t, tc.want, strings.TrimSpace(string(out)))
		})
	}
}

// TestSpotConversations runs the lookups of spot-conversations from the
// startup script.
func TestSpotConversations(t *testing.T) {
	script, err := os.ReadFile("vm/startup.sh")
	require.NoError(t, err)
	_, rest, ok := strings.Cut(string(script), "cat > /usr/local/bin/spot-conversations <<'EOF'\n")
	require.True(t, ok)
	src, _, ok := strings.Cut(rest, "\nEOF\n")
	require.True(t, ok)

	home := t.TempDir()
	write := func(name, content string) string {
		p := filepath.Join(home, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
		return p
	}
	const own, sub, old = "01a28e80-4d25-7881-a67e-2a9e01c113dd", "01a28e8b-9c61-7cb2-9321-ed3042073f5d", "01a20000-0000-7000-8000-000000000001"
	write(".claude/sessions/42.json", `{"pid":42,"sessionId":"`+own+`"}`)
	rollouts := []string{
		write("rollout-2026-12-18T00-00-00-"+old+".jsonl", `{"payload":{"source":"cli"}}`+"\n"),
		write("rollout-2026-12-19T00-00-00-"+own+".jsonl", `{"payload":{"source":"cli"}}`+"\n{}\n"),
		write("rollout-2026-12-19T00-00-01-"+sub+".jsonl", `{"payload":{"source":{"subagent":{}}}}`+"\n"),
	}
	cmd := exec.Command("python3", append([]string{"-c", `import json, sys
ns = {"__name__": "spot_conversations"}
exec(sys.argv[1], ns)
own, rollouts = sys.argv[2], sys.argv[3:]
# spot-term (1) runs node (2), which runs codex (3); codex runs another (4).
names = {"1": "spot-term", "2": "node", "3": "codex", "4": "codex"}
children = {"1": ["2"], "2": ["3"], "3": ["4"]}
print(json.dumps([
    ns["find"]("1", "codex", names, children), ns["find"]("1", "agy", names, children),
    ns["claude"]("42", []), ns["claude"]("43", []),
    ns["codex"]("3", rollouts), ns["codex"]("3", []),
    ns["agy"]("5", ["/x/log/cli.log", "/x/presence/" + own + ".lock"]), ns["agy"]("5", []),
]))`, src, own}, rollouts...)...)
	cmd.Env = append(os.Environ(), "HOME="+home)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	assert.Equal(t, `["3", null, "`+own+`", "", "`+own+`", "", "`+own+`", ""]`, strings.TrimSpace(string(out)))
}

// TestResumeWorking runs spot-term from the startup script around a harness
// that reports its state, and resumes the session from what is left.
func TestResumeWorking(t *testing.T) {
	const id = "01a28e80-4d25-7881-a67e-2a9e01c113dd"
	const report = `printf '\033]7501;state=%s\033\\' `
	for _, tc := range []struct {
		name, harness, system string
		prompt                string
	}{
		{"killed while working", report + "working; kill -9 $$", "running", continuePrompt},
		{"killed while waiting", report + "working; " + report + "idle; kill -9 $$", "running", ""},
		{"stops working in the shutdown", report + "working; " + report + "idle; exit 0", "stopping", continuePrompt},
		{"quits", report + "working; exit 0", "running", ""},
		{"never worked", report + "idle; kill -9 $$", "running", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := diskEnv{t, t.TempDir()}
			e.write("bin/tmux", "#!/bin/sh\necho repo-s\n")
			e.write("bin/systemctl", "#!/bin/sh\necho "+tc.system+"\n")
			e.write("data/work/repo/.spot/conversations/repo-s", id+"\n")
			s := strings.NewReplacer("/data/work", e.dir+"/data/work", "/run/spot", e.dir+"/run/spot")
			e.write("spot-term", s.Replace(vmScript(t, "/usr/local/bin/spot-term")))
			cmd := exec.Command("python3", filepath.Join(e.dir, "spot-term"), "sh", "-c", tc.harness)
			cmd.Env = append(os.Environ(), "PATH="+e.dir+"/bin:"+os.Getenv("PATH"), "SPOT_REPO=repo", "TMUX_PANE=%7")
			_ = cmd.Run() // the harness's status

			out, err := exec.Command("sh", "-c", s.Replace(repo{name: "repo"}.resumeScript("repo-s"))).Output()
			require.NoError(t, err)
			assert.Equal(t, session{Harness: "claude", ID: id, Prompt: tc.prompt}, session{Harness: "claude", ID: "old"}.resumed(string(out)))
		})
	}
}
