package main

import (
	"bytes"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestMouseGate(t *testing.T) {
	const on = "\x1b[?1006h\x1b[?1000h\x1b[?1002h"
	const suspend, resume = "\x1b[?1000l\x1b[?1002l", "\x1b[?1000h\x1b[?1002h"
	const hold, release = "<hold>", "<release>"
	for _, tc := range []struct {
		name  string
		steps []string
		want  string
	}{
		{name: "output passes unchanged", steps: []string{on, "a\x1b[1mé\x1b]0;t\x07"}, want: on + "a\x1b[1mé\x1b]0;t\x07"},
		{name: "hold and release", steps: []string{on, hold, "x", release}, want: on + suspend + "x" + resume},
		{name: "nothing to suspend", steps: []string{"x", hold, release}, want: "x"},
		{name: "mouse turned on while held", steps: []string{hold, "\x1b[?1003hx", release}, want: "\x1b[?1003h\x1b[?1003lx\x1b[?1003h"},
		{name: "mouse turned off while held", steps: []string{on, hold, "\x1b[?1000l\x1b[?1002l", release}, want: on + suspend + suspend},
		{name: "several modes in one sequence", steps: []string{"\x1b[?25;1002;1006h", hold}, want: "\x1b[?25;1002;1006h\x1b[?1002l"},
		{name: "sequence split over writes", steps: []string{"\x1b[?10", "00h", hold}, want: "\x1b[?1000h\x1b[?1000l"},
		{name: "hold inside a sequence", steps: []string{on, "\x1b[3", hold, "1mx"}, want: on + "\x1b[31m" + suspend + "x"},
		{name: "hold inside a title", steps: []string{on, "\x1b]0;ti", hold, "tle\x1b\\x"}, want: on + "\x1b]0;title\x1b\\" + suspend + "x"},
		{name: "hold inside a character", steps: []string{on, "\xe6\x97", hold, "\xa5x"}, want: on + "日" + suspend + "x"},
		{name: "hold and release inside a sequence", steps: []string{on, "\x1b[3", hold, release, "1mx"}, want: on + "\x1b[31mx"},
		{name: "release while a sequence takes the mouse", steps: []string{"\x1b[?1000h", hold, "\x1b[?1002", release, "h"},
			want: "\x1b[?1000h\x1b[?1000l\x1b[?1002h\x1b[?1000h\x1b[?1002h"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			g := &mouseGate{out: &out}
			for _, s := range tc.steps {
				switch s {
				case hold:
					g.suspend(true)
				case release:
					g.suspend(false)
				default:
					n, err := g.Write([]byte(s))
					assert.NoError(t, err)
					assert.Equal(t, len(s), n)
				}
			}
			assert.Equal(t, tc.want, out.String())
		})
	}
}

func TestFollowCommandWaitsForTheButton(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var out bytes.Buffer
		g := &mouseGate{out: &out}
		_, _ = g.Write([]byte("\x1b[?1000h"))
		out.Reset()
		var mu sync.Mutex
		var command, button bool
		done := make(chan struct{})
		go g.followCommand(done, func() (bool, bool) {
			mu.Lock()
			defer mu.Unlock()
			return command, button
		})
		time.Sleep(commandPoll / 2)
		step := func(c, b bool) string {
			mu.Lock()
			command, button = c, b
			mu.Unlock()
			time.Sleep(commandPoll)
			synctest.Wait()
			g.mu.Lock()
			defer g.mu.Unlock()
			defer out.Reset()
			return out.String()
		}
		assert.Equal(t, "", step(true, true))
		assert.Equal(t, "\x1b[?1000l", step(true, false))
		assert.Equal(t, "", step(false, true))
		assert.Equal(t, "\x1b[?1000h", step(false, false))
		close(done)
	})
}
