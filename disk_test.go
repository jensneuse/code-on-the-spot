package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// diskEnv runs scripts from the startup script against a fake df and a
// temporary root.
type diskEnv struct {
	t   *testing.T
	dir string
}

func newDiskEnv(t *testing.T) diskEnv {
	e := diskEnv{t, t.TempDir()}
	e.write("bin/df", "#!/bin/sh\nfor p; do :; done\ncase $p in */data) f=data ;; *) f=root ;; esac\necho 'Use% Avail'; cat \""+e.dir+"/use-$f\"\n")
	e.write("bin/sudo", "#!/bin/sh\n")
	e.write("bin/docker", "#!/bin/sh\necho \"$*\" >> \""+e.dir+"/docker.log\"\n")
	return e
}

func (e diskEnv) write(name, data string) {
	p := filepath.Join(e.dir, name)
	require.NoError(e.t, os.MkdirAll(filepath.Dir(p), 0o755))
	require.NoError(e.t, os.WriteFile(p, []byte(data), 0o755))
}

func (e diskEnv) use(root, data string) {
	e.write("use-root", root+"% 2097152\n")
	e.write("use-data", data+"% 10485760\n")
}

// age sets a path's modification time.
func (e diskEnv) age(name string, d time.Duration) {
	at := time.Now().Add(-d)
	require.NoError(e.t, os.Chtimes(filepath.Join(e.dir, name), at, at))
}

func (e diskEnv) run(interpreter, script, stdin string, args ...string) string {
	e.t.Helper()
	s := vmScript(e.t, "/usr/local/bin/"+script)
	// In one pass: e.dir may itself be under /tmp.
	var paths []string
	for _, p := range []string{"/data/work", "/data/cache", "/data/spot-idle.log", "/tmp", "/run/spot"} {
		paths = append(paths, p, e.dir+p)
	}
	e.write("script", strings.NewReplacer(paths...).Replace(s))
	cmd := exec.Command(interpreter, append([]string{filepath.Join(e.dir, "script")}, args...)...)
	cmd.Env = append(os.Environ(), "PATH="+e.dir+"/bin:"+os.Getenv("PATH"))
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.Output()
	require.NoError(e.t, err)
	return string(out)
}

func TestSpotDiskHook(t *testing.T) {
	const rest = "and generated files in your own worktree that can be made again (build outputs, test binaries, logs), whoever made them. " +
		"Then go on with your task, and tell the user in your answer what you deleted and which large files you left."
	const low = "spot: the disk /data of this VM is 86% full (10G free). When it is full, builds fail and the coding agents on this VM crash. " +
		"Run `spot-disk` now: it lists what takes the space. Delete what you created and no longer need, " + rest
	const critical = "spot: the disk / of this VM is 96% full (2G free). When it is full, builds fail and the coding agents on this VM crash. " +
		"Stop what you are doing and run `spot-disk` now: it lists what takes the space. Delete what you created and no longer need, " + rest
	claude := func(id string) string { return `{"session_id":"` + id + `","hook_event_name":"PreToolUse"}` }

	// notice returns the message in a harness's output format.
	notice := func(out string) string {
		var v struct {
			HookSpecificOutput struct{ HookEventName, AdditionalContext string }
		}
		if out == "" {
			return ""
		}
		require.NoError(t, json.Unmarshal([]byte(out), &v))
		assert.Equal(t, "PreToolUse", v.HookSpecificOutput.HookEventName)
		return v.HookSpecificOutput.AdditionalContext
	}

	e := newDiskEnv(t)
	hook := func(harness, stdin string) string { return e.run("python3", "spot-disk", stdin, "hook", harness) }

	e.use("50", "84")
	assert.Equal(t, "", hook("claude", claude("a")), "enough space")
	e.use("50", "86")
	assert.Equal(t, low, notice(hook("claude", claude("a"))), "low")
	assert.Equal(t, "", hook("claude", claude("a")), "said already")
	assert.Equal(t, low, notice(hook("codex", claude("b"))), "another conversation")
	e.use("96", "86")
	assert.Equal(t, critical, notice(hook("claude", claude("a"))), "worse")
	e.age("run/spot/disk/a", 6*time.Minute)
	assert.Equal(t, critical, notice(hook("claude", claude("a"))), "critical again after 5 minutes")
	e.use("50", "86")
	e.age("run/spot/disk/a", 6*time.Minute)
	assert.Equal(t, "", hook("claude", claude("a")), "low again only after 30 minutes")
	e.age("run/spot/disk/a", 31*time.Minute)
	assert.Equal(t, low, notice(hook("claude", claude("a"))), "low after 30 minutes")

	want, err := json.Marshal(map[string]any{"injectSteps": []any{map[string]any{"systemMessage": map[string]any{"systemMessage": low}}}})
	require.NoError(t, err)
	assert.JSONEq(t, string(want), hook("agy", `{"conversationId":"c","invocationNum":0}`))
	assert.Equal(t, "{}\n", hook("agy", `{"conversationId":"c","invocationNum":1}`))
	assert.Equal(t, "{}\n", hook("agy", `{"conversationId":"../../x"}`), "an id that is no file name")
}

func TestSpotPrune(t *testing.T) {
	const wipe = "image prune -af --filter until=72h\nbuilder prune -af --filter until=72h\nsystem prune -af\n"
	const keep = "image prune -af --filter until=72h\nbuilder prune -af --filter until=72h\n"
	for _, tc := range []struct {
		name   string
		use    string
		job    bool
		left   []string
		docker string
	}{
		{"enough space", "50", false, []string{"data/cache/go-build/new", "data/cache/go-build/old", "tmp/go-build2", "tmp/other"}, keep},
		{"low keeps what a build may use", "85", false, []string{"data/cache/go-build/new", "tmp/go-build2", "tmp/other"}, keep},
		{"nearly full", "92", false, []string{"tmp/go-build2", "tmp/other"}, wipe},
		{"nearly full under a job", "92", true, []string{"data/cache/go-build/new", "tmp/go-build2", "tmp/other"}, keep},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newDiskEnv(t)
			e.use("50", tc.use)
			e.write("data/cache/go-build/new", "")
			e.write("data/cache/go-build/old", "")
			e.age("data/cache/go-build/old", 3*time.Hour)
			e.write("tmp/go-build1/b001/x.test", "")
			e.age("tmp/go-build1", 3*time.Hour)
			e.write("tmp/go-build2/b001/x.test", "")
			e.write("tmp/other/file", "")
			e.age("tmp/other", 3*time.Hour)
			require.NoError(t, os.MkdirAll(filepath.Join(e.dir, "data/cache/golangci-lint"), 0o755))
			require.NoError(t, os.MkdirAll(filepath.Join(e.dir, "run/spot/jobs"), 0o755))
			if tc.job {
				job := exec.Command("sleep", "60")
				require.NoError(t, job.Start())
				defer func() { _ = job.Process.Kill(); _ = job.Wait() }()
				e.write("run/spot/jobs/"+strconv.Itoa(job.Process.Pid), "")
			}
			e.run("bash", "spot-prune", "")
			var left []string
			for _, g := range []string{"data/cache/go-build/*", "tmp/*"} {
				m, err := filepath.Glob(filepath.Join(e.dir, g))
				require.NoError(t, err)
				for _, p := range m {
					rel, err := filepath.Rel(e.dir, p)
					require.NoError(t, err)
					left = append(left, rel)
				}
			}
			assert.Equal(t, tc.left, left)
			docker, err := os.ReadFile(filepath.Join(e.dir, "docker.log"))
			require.NoError(t, err)
			assert.Equal(t, tc.docker, string(docker))
		})
	}
}

// TestSwap runs the swap block of the startup script.
func TestSwap(t *testing.T) {
	data, err := os.ReadFile("vm/startup.sh")
	require.NoError(t, err)
	_, rest, ok := strings.Cut(string(data), "\nswap=/data/swapfile\n")
	require.True(t, ok)
	block, _, ok := strings.Cut(rest, "\nfi\n")
	require.True(t, ok)

	for _, tc := range []struct {
		name, active, availKB, mkswap string
		out, calls                    string
		file                          bool
	}{
		{name: "new boot", availKB: "27262976", mkswap: "exit 0", calls: "fallocate -l 16G F\nmkswap F\nswapon F\n", file: true},
		{name: "already on", active: "F", availKB: "27262976", mkswap: "exit 0", file: true},
		{name: "little space", availKB: "27262975", mkswap: "exit 0", out: "no swap: less than 26 GB free on /data\n"},
		{name: "mkswap fails", availKB: "27262976", mkswap: "exit 1", out: "swap failed\n", calls: "fallocate -l 16G F\nmkswap F\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := diskEnv{t, t.TempDir()}
			swap := filepath.Join(e.dir, "swapfile")
			e.write("swapfile", "last boot")
			e.write("calls", "")
			log := "echo \"${0##*/} $*\" >> '" + e.dir + "/calls'\n"
			e.write("bin/swapon", "#!/bin/sh\ncase $1 in --show*) echo '"+strings.ReplaceAll(tc.active, "F", swap)+"'; exit ;; esac\n"+log)
			e.write("bin/df", "#!/bin/sh\necho Avail; echo "+tc.availKB+"\n")
			e.write("bin/fallocate", "#!/bin/sh\n"+log+": > \"$3\"\n")
			e.write("bin/mkswap", "#!/bin/sh\n"+log+tc.mkswap+"\n")
			cmd := exec.Command("bash", "-c", "set -euo pipefail\nswap='"+swap+"'\n"+block+"\nfi\n")
			cmd.Env = append(os.Environ(), "PATH="+e.dir+"/bin:"+os.Getenv("PATH"))
			out, err := cmd.Output()
			require.NoError(t, err)
			assert.Equal(t, tc.out, string(out))
			calls, err := os.ReadFile(filepath.Join(e.dir, "calls"))
			require.NoError(t, err)
			assert.Equal(t, tc.calls, strings.ReplaceAll(string(calls), swap, "F"))
			_, err = os.Stat(swap)
			assert.Equal(t, tc.file, err == nil)
		})
	}
}
