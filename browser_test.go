package main

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBrowserRequest(t *testing.T) {
	const commitURL = "https://github.com/example/project/commit/abc123?view=split#files"
	const loopbackURL = "http://[::1]:3000/"
	for _, tt := range []struct {
		name, input, opened, reply string
		openErr                    error
	}{
		{name: "commit", input: commitURL, opened: commitURL, reply: "ok\n"},
		{name: "loopback", input: loopbackURL, opened: loopbackURL, reply: "ok\n"},
		{name: "file", input: "file:///tmp/report.html", reply: "invalid web url\n"},
		{name: "custom scheme", input: "x-apple.systempreferences:foo", reply: "invalid web url\n"},
		{name: "missing host", input: "https:/path", reply: "invalid web url\n"},
		{name: "control character", input: "https://example.com/\tpath", reply: "invalid web url\n"},
		{name: "oversized", input: "https://example.com/" + strings.Repeat("x", maxBrowserURL), reply: ""},
		{name: "open failed", input: commitURL, opened: commitURL, reply: "could not open the browser on the Mac\n", openErr: errors.New("open failed")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server, client := net.Pipe()
			defer client.Close()
			require.NoError(t, client.SetDeadline(time.Now().Add(5*time.Second)))
			opened := make(chan string, 1)
			go func() {
				browserRequest(context.Background(), server, func(_ context.Context, raw string) error {
					opened <- raw
					return tt.openErr
				})
				close(opened)
			}()
			_, _ = io.WriteString(client, tt.input+"\n")
			reply, err := io.ReadAll(client)
			require.NoError(t, err)
			assert.Equal(t, tt.reply, string(reply))
			assert.Equal(t, tt.opened, <-opened)
		})
	}
}
