package main

import (
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// tmux's mouse mode takes the mouse from the terminal, and with it the
// terminal's own links. While Command is held spot gives the mouse back, so
// links underline and open as they do in a local shell.

// commandPoll is short enough that a quick Command-click finds the mouse
// already released.
const commandPoll = 20 * time.Millisecond

// mouseModes are the modes that turn mouse reporting on, in tmux's order:
// the last one set decides what the terminal reports.
var mouseModes = []int{9, 1000, 1002, 1003}

type streamState int

const (
	ground streamState = iota
	escape
	csi
	controlString
	controlStringEscape
)

// mouseGate passes the attach's output to the terminal and can suspend the
// mouse reporting that the output asks for.
type mouseGate struct {
	mu        sync.Mutex
	out       io.Writer
	modes     []int // mouse modes the output has on
	want      bool  // suspension asked for
	suspended bool  // suspension the terminal is in
	state     streamState
	params    []byte
	runeLeft  int // bytes missing from a UTF-8 character
}

func (g *mouseGate) Write(p []byte) (int, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]byte, 0, len(p)+64)
	for _, c := range p {
		out = append(out, c)
		out = append(out, g.next(c)...)
	}
	if _, err := g.out.Write(out); err != nil {
		return 0, err
	}
	return len(p), nil
}

// suspend switches reporting off or back on, after the current escape
// sequence or character when the output stopped inside one.
func (g *mouseGate) suspend(on bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.want = on
	if s := g.apply(); s != "" {
		_, _ = io.WriteString(g.out, s)
	}
}

// apply returns what brings the terminal to the suspension asked for.
func (g *mouseGate) apply() string {
	if g.want == g.suspended || g.state != ground || g.runeLeft > 0 {
		return ""
	}
	g.suspended = g.want
	final := "h"
	if g.suspended {
		final = "l"
	}
	var b strings.Builder
	for _, m := range mouseModes {
		if slices.Contains(g.modes, m) {
			fmt.Fprintf(&b, "\x1b[?%d%s", m, final)
		}
	}
	return b.String()
}

// next follows the output by one byte and returns what to write after it.
func (g *mouseGate) next(c byte) string {
	switch g.state {
	case ground:
		switch {
		case c == 0x1b:
			g.state, g.runeLeft = escape, 0
		case c >= 0xf0:
			g.runeLeft = 3
		case c >= 0xe0:
			g.runeLeft = 2
		case c >= 0xc0:
			g.runeLeft = 1
		case utf8.RuneStart(c):
			g.runeLeft = 0
		case g.runeLeft > 0:
			g.runeLeft--
		}
	case escape:
		switch {
		case c == '[':
			g.state, g.params = csi, g.params[:0]
		case strings.IndexByte("]P^_X", c) >= 0:
			g.state = controlString
		case c == 0x1b || c >= 0x20 && c <= 0x2f:
		default:
			g.state = ground
		}
	case csi:
		switch {
		case c == 0x1b:
			g.state = escape
		case c >= 0x40 && c <= 0x7e:
			g.state = ground
			if g.setModes(string(g.params), c) && g.suspended && g.want {
				// The sequence took the mouse back: suspend again.
				g.suspended = false
			}
		case len(g.params) < 256:
			g.params = append(g.params, c)
		}
	case controlString:
		switch c {
		case 0x07:
			g.state = ground
		case 0x1b:
			g.state = controlStringEscape
		}
	case controlStringEscape:
		g.state = controlString
		if c == '\\' {
			g.state = ground
		}
	}
	return g.apply()
}

// setModes records the mouse modes of a DEC private mode sequence and
// reports whether it turned one on.
func (g *mouseGate) setModes(params string, final byte) bool {
	list, private := strings.CutPrefix(params, "?")
	if !private || final != 'h' && final != 'l' {
		return false
	}
	on := false
	for p := range strings.SplitSeq(list, ";") {
		m, err := strconv.Atoi(p)
		if err != nil || !slices.Contains(mouseModes, m) {
			continue
		}
		g.modes = slices.DeleteFunc(g.modes, func(have int) bool { return have == m })
		if final == 'h' {
			g.modes = append(g.modes, m)
			on = true
		}
	}
	return on
}

// followCommand suspends mouse reporting while Command is held. A press and
// its release must go to the same side, so nothing changes while a mouse
// button is down.
func (g *mouseGate) followCommand(done <-chan struct{}, state func() (command, button bool)) {
	tick := time.NewTicker(commandPoll)
	defer tick.Stop()
	held := false
	for {
		select {
		case <-done:
			return
		case <-tick.C:
			if command, button := state(); command != held && !button {
				held = command
				g.suspend(held)
			}
		}
	}
}
