package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// errKeychainRefused is macOS denying this process a Keychain item, or the
// user declining the prompt for it.
var errKeychainRefused = errors.New("the Keychain refused access")

// refusedCode is the exit code of spot token when waiting does not help
// (isAuthError), unlike being offline.
const refusedCode = 3

// spotBinary is a spot binary as it was on disk when this process started.
// After a rebuild, macOS no longer matches a running spot with its file and
// refuses it the Keychain without a prompt. Such a process, usually a
// terminal attached for days, lets the new binary do the Keychain work.
type spotBinary struct {
	path string
	info os.FileInfo
}

var self = func() spotBinary {
	path, err := os.Executable()
	if err != nil {
		return spotBinary{}
	}
	return newBinary(path)
}()

func newBinary(path string) spotBinary {
	info, err := os.Stat(path)
	if err != nil {
		return spotBinary{}
	}
	return spotBinary{path: path, info: info}
}

// replaced reports whether another binary took this one's place.
func (b spotBinary) replaced() bool {
	if b.info == nil {
		return false
	}
	now, err := os.Stat(b.path)
	return err == nil && (!os.SameFile(b.info, now) || !b.info.ModTime().Equal(now.ModTime()))
}

// run runs the binary now on disk. Secrets never pass through its output.
func (b spotBinary) run(ctx context.Context, args ...string) error {
	logger.Info("spot was rebuilt, using the new binary", "args", args)
	var stderr strings.Builder
	cmd := exec.CommandContext(ctx, b.path, args...)
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("spot %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return nil
}
