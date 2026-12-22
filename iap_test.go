package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
)

func TestIAPFrameEncoding(t *testing.T) {
	assert.Equal(t, []byte{0, 4, 0, 0, 0, 2, 'h', 'i'}, iapDataFrame([]byte("hi")))
	assert.Equal(t, []byte{0, 7, 1, 2, 3, 4, 5, 6, 7, 8}, iapAckFrame(0x0102030405060708))
}

func TestParseIAPFrame(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   []byte
		want iapFrame
		err  string
	}{
		{name: "connect success sid", in: []byte{0, 1, 0, 0, 0, 3, 's', 'i', 'd'}, want: iapFrame{tag: iapTagConnectSuccessSID, data: []byte("sid")}},
		{name: "data with trailing bytes", in: []byte{0, 4, 0, 0, 0, 2, 'h', 'i', 'x'}, want: iapFrame{tag: iapTagData, data: []byte("hi")}},
		{name: "empty data", in: []byte{0, 4, 0, 0, 0, 0}, want: iapFrame{tag: iapTagData, data: []byte{}}},
		{name: "ack", in: []byte{0, 7, 0, 0, 0, 0, 0, 0, 1, 0}, want: iapFrame{tag: iapTagAck, ack: 256}},
		{name: "reconnect success ack", in: []byte{0, 2, 0, 0, 0, 0, 0, 0, 0, 9}, want: iapFrame{tag: iapTagReconnectSuccessAck, ack: 9}},
		{name: "unknown tag", in: []byte{0, 9, 1}, want: iapFrame{tag: 9}},
		{name: "no tag", in: []byte{0}, err: "incomplete iap frame"},
		{name: "short length", in: []byte{0, 4, 0, 0}, err: "incomplete iap frame with tag 0x4"},
		{name: "short data", in: []byte{0, 1, 0, 0, 0, 3, 's'}, err: "incomplete iap frame with tag 0x1"},
		{name: "short ack", in: []byte{0, 7, 0, 0, 0, 0, 0, 0, 1}, err: "incomplete iap frame with tag 0x7"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseIAPFrame(tc.in)
			if tc.err != "" {
				require.Error(t, err)
				assert.Equal(t, tc.err, err.Error())
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestIAPConfirm(t *testing.T) {
	s := &iapTunnelState{unconfirmed: [][]byte{[]byte("aaaa"), []byte("bbbb"), []byte("cc")}}

	require.NoError(t, s.confirm(6))
	assert.Equal(t, uint64(6), s.confirmed)
	assert.Equal(t, [][]byte{[]byte("bb"), []byte("cc")}, s.unconfirmed)

	require.NoError(t, s.confirm(6))
	assert.Equal(t, [][]byte{[]byte("bb"), []byte("cc")}, s.unconfirmed)

	err := s.confirm(5)
	require.Error(t, err)
	assert.Equal(t, "out-of-order ack for 5 bytes after 6", err.Error())

	err = s.confirm(11)
	require.Error(t, err)
	assert.Equal(t, "ack for 11 bytes exceeds the 10 bytes sent", err.Error())
	assert.Equal(t, uint64(10), s.confirmed)
	assert.Equal(t, [][]byte{}, s.unconfirmed)
}

func TestIAPURL(t *testing.T) {
	s := &iapTunnelState{project: "proj", zone: "zone-a", instance: "vm-1", port: 22}
	assert.Equal(t, "wss://tunnel.cloudproxy.app/v4/connect?instance=vm-1&interface=nic0&newWebsocket=True&port=22&project=proj&zone=zone-a", s.url())

	s.sid, s.received = []byte("s\xff /"), 42
	assert.Equal(t, "wss://tunnel.cloudproxy.app/v4/reconnect?ack=42&newWebsocket=True&sid=s%FF+%2F&zone=zone-a", s.url())
}

type countingTokens struct{ n atomic.Int32 }

func (c *countingTokens) Token() (*oauth2.Token, error) {
	return &oauth2.Token{AccessToken: fmt.Sprint("tok-", c.n.Add(1))}, nil
}

type fakeIAPConn func(ctx context.Context, ws *websocket.Conn, query url.Values)

// fakeIAP serves the IAP relay protocol; connection n is handled by conns[n].
type fakeIAP struct {
	t     *testing.T
	conns []fakeIAPConn

	mu      sync.Mutex
	paths   []string
	headers []string
}

func (f *fakeIAP) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	n := len(f.paths)
	f.paths = append(f.paths, r.URL.Path)
	f.headers = append(f.headers, r.Header.Get("Authorization")+"|"+r.Header.Get("Origin")+"|"+r.Header.Get("User-Agent"))
	f.mu.Unlock()
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{iapSubprotocol}, InsecureSkipVerify: true})
	if !assert.NoError(f.t, err) {
		return
	}
	defer func() { _ = ws.CloseNow() }()
	assert.Equal(f.t, iapSubprotocol, ws.Subprotocol())
	if n >= len(f.conns) {
		f.t.Errorf("unexpected connection %d to %s", n, r.URL.Path)
		return
	}
	f.conns[n](r.Context(), ws, r.URL.Query())
}

func (f *fakeIAP) seen() (paths, headers []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.paths, f.headers
}

func startFakeIAP(t *testing.T, conns ...fakeIAPConn) *fakeIAP {
	f := &fakeIAP{t: t, conns: conns}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	old := iapTunnelURL
	iapTunnelURL = "ws://" + srv.Listener.Addr().String() + "/v4"
	t.Cleanup(func() { iapTunnelURL = old })
	return f
}

func serverWrite(t *testing.T, ctx context.Context, ws *websocket.Conn, frame []byte) {
	assert.NoError(t, ws.Write(ctx, websocket.MessageBinary, frame))
}

func serverRead(t *testing.T, ctx context.Context, ws *websocket.Conn) (iapFrame, bool) {
	_, msg, err := ws.Read(ctx)
	if err != nil {
		return iapFrame{}, false
	}
	f, err := parseIAPFrame(msg)
	return f, assert.NoError(t, err)
}

func sidFrame(sid string) []byte {
	b := []byte{0, iapTagConnectSuccessSID, 0, 0, 0, byte(len(sid))}
	return append(b, sid...)
}

func reconnectAckFrame(n uint64) []byte {
	b := iapAckFrame(n)
	b[1] = iapTagReconnectSuccessAck
	return b
}

func pattern(n, seed int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte((i*7 + seed) % 251)
	}
	return b
}

// TestIAPTunnelReconnect drops the websocket mid-stream in both directions and
// checks that the reconnect resumes both streams at the acked offsets, with
// a fresh token, without losing or duplicating a byte.
func TestIAPTunnelReconnect(t *testing.T) {
	up := pattern(200000, 1)  // local to VM
	down := pattern(70000, 2) // VM to local
	const sid = "s\xff /"

	handoff := make(chan []byte, 1)
	type result struct {
		up      []byte
		lastAck uint64
		query   url.Values
	}
	done := make(chan result, 1)

	f := startFakeIAP(t,
		func(ctx context.Context, ws *websocket.Conn, _ url.Values) {
			serverWrite(t, ctx, ws, sidFrame(sid))
			for i := 0; i < 40000; i += 10000 {
				serverWrite(t, ctx, ws, iapDataFrame(down[i:i+10000]))
			}
			// Ack less than received, so the client must resend the rest.
			// Drop only after the client acked all 40000 bytes, so the
			// reconnect URL's ack is known.
			var got []byte
			acked, clientAcked := false, false
			for len(got) < 50000 || !clientAcked {
				fr, ok := serverRead(t, ctx, ws)
				if !ok {
					return
				}
				switch fr.tag {
				case iapTagData:
					got = append(got, fr.data...)
				case iapTagAck:
					clientAcked = fr.ack == 40000
				}
				if !acked && len(got) >= 20000 {
					serverWrite(t, ctx, ws, iapAckFrame(20000))
					acked = true
				}
			}
			handoff <- got
			_ = ws.CloseNow()
		},
		func(ctx context.Context, ws *websocket.Conn, query url.Values) {
			got := <-handoff
			ack, err := strconv.Atoi(query.Get("ack"))
			if !assert.NoError(t, err) {
				return
			}
			serverWrite(t, ctx, ws, reconnectAckFrame(uint64(len(got))))
			for i := ack; i < len(down); i += 10000 {
				serverWrite(t, ctx, ws, iapDataFrame(down[i:min(i+10000, len(down))]))
			}
			var lastAck uint64
			for len(got) < len(up) || lastAck != uint64(len(down)) {
				fr, ok := serverRead(t, ctx, ws)
				if !ok {
					return
				}
				switch fr.tag {
				case iapTagData:
					got = append(got, fr.data...)
					serverWrite(t, ctx, ws, iapAckFrame(uint64(len(got))))
				case iapTagAck:
					lastAck = fr.ack
				}
			}
			done <- result{up: got, lastAck: lastAck, query: query}
			// Wait for the client's close.
			_, _, err = ws.Read(ctx)
			assert.Equal(t, websocket.StatusNormalClosure, websocket.CloseStatus(err))
		},
	)

	local, remote := net.Pipe()
	tunnelErr := make(chan error, 1)
	go func() {
		tunnelErr <- iapTunnel(t.Context(), &countingTokens{}, "proj", "zone-a", "vm-1", 22, local)
	}()
	writeErr := make(chan error, 1)
	go func() {
		_, err := remote.Write(up)
		writeErr <- err
	}()
	gotDown := make([]byte, len(down))
	_, err := io.ReadFull(remote, gotDown)
	require.NoError(t, err)
	require.NoError(t, <-writeErr)
	res := <-done
	require.NoError(t, remote.Close())
	require.NoError(t, <-tunnelErr)

	assert.Equal(t, down, gotDown)
	assert.Equal(t, up, res.up)
	assert.Equal(t, uint64(len(down)), res.lastAck)
	assert.Equal(t, url.Values{"sid": {sid}, "ack": {"40000"}, "zone": {"zone-a"}, "newWebsocket": {"True"}}, res.query)
	paths, headers := f.seen()
	assert.Equal(t, []string{"/v4/connect", "/v4/reconnect"}, paths)
	assert.Equal(t, []string{"Bearer tok-1|bot:iap-tunneler|spot", "Bearer tok-2|bot:iap-tunneler|spot"}, headers)
}

// TestIAPTunnelSilentDrop loses the network without an error on the
// connection: IAP stops answering, and the tunnel must replace it.
func TestIAPTunnelSilentDrop(t *testing.T) {
	oldInterval, oldTimeout := iapPingInterval, iapPingTimeout
	iapPingInterval, iapPingTimeout = 10*time.Millisecond, 100*time.Millisecond
	t.Cleanup(func() { iapPingInterval, iapPingTimeout = oldInterval, oldTimeout })

	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	f := startFakeIAP(t,
		func(ctx context.Context, ws *websocket.Conn, _ url.Values) {
			serverWrite(t, ctx, ws, sidFrame("sid"))
			// Without a read, the server answers no ping.
			<-release
		},
		func(ctx context.Context, ws *websocket.Conn, _ url.Values) {
			serverWrite(t, ctx, ws, reconnectAckFrame(0))
			serverWrite(t, ctx, ws, iapDataFrame([]byte("back")))
			_, _, _ = ws.Read(ctx)
		},
	)
	local, remote := net.Pipe()
	tunnelErr := make(chan error, 1)
	go func() {
		tunnelErr <- iapTunnel(t.Context(), &countingTokens{}, "proj", "zone-a", "vm-1", 22, local)
	}()
	require.NoError(t, remote.SetReadDeadline(time.Now().Add(10*time.Second)))
	got := make([]byte, 4)
	_, err := io.ReadFull(remote, got)
	require.NoError(t, err)
	assert.Equal(t, "back", string(got))
	require.NoError(t, remote.Close())
	require.NoError(t, <-tunnelErr)
	paths, _ := f.seen()
	assert.Equal(t, []string{"/v4/connect", "/v4/reconnect"}, paths)
}

// TestIAPTunnelSlowLocal keeps the websocket while the local side does not
// take data, although no pong can be read meanwhile.
func TestIAPTunnelSlowLocal(t *testing.T) {
	oldInterval, oldTimeout := iapPingInterval, iapPingTimeout
	iapPingInterval, iapPingTimeout = 10*time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() { iapPingInterval, iapPingTimeout = oldInterval, oldTimeout })

	f := startFakeIAP(t, func(ctx context.Context, ws *websocket.Conn, _ url.Values) {
		serverWrite(t, ctx, ws, sidFrame("sid"))
		serverWrite(t, ctx, ws, iapDataFrame([]byte("slow")))
		for {
			if _, _, err := ws.Read(ctx); err != nil {
				return
			}
		}
	})
	local, remote := net.Pipe()
	tunnelErr := make(chan error, 1)
	go func() {
		tunnelErr <- iapTunnel(t.Context(), &countingTokens{}, "proj", "zone-a", "vm-1", 22, local)
	}()
	time.Sleep(300 * time.Millisecond)
	got := make([]byte, 4)
	_, err := io.ReadFull(remote, got)
	require.NoError(t, err)
	assert.Equal(t, "slow", string(got))
	require.NoError(t, remote.Close())
	require.NoError(t, <-tunnelErr)
	paths, _ := f.seen()
	assert.Equal(t, []string{"/v4/connect"}, paths)
}

func TestIAPTunnelClose(t *testing.T) {
	closeAfterSID := func(code websocket.StatusCode, reason string) fakeIAPConn {
		return func(ctx context.Context, ws *websocket.Conn, _ url.Values) {
			serverWrite(t, ctx, ws, sidFrame("sid"))
			assert.NoError(t, ws.Close(code, reason))
		}
	}
	for _, tc := range []struct {
		name  string
		conns []fakeIAPConn
		paths []string
		err   string
	}{
		{
			name: "port closed",
			conns: []fakeIAPConn{func(ctx context.Context, ws *websocket.Conn, _ url.Values) {
				assert.NoError(t, ws.Close(4003, "failed to connect to backend"))
			}},
			paths: []string{"/v4/connect"},
			err:   `iap tunnel connect: failed to get reader: received close frame: status = StatusCode(4003) and reason = "failed to connect to backend" (failed to connect to port 22)`,
		},
		{
			name:  "normal close",
			conns: []fakeIAPConn{closeAfterSID(websocket.StatusNormalClosure, "")},
			paths: []string{"/v4/connect"},
		},
		{
			name: "reauthentication then error",
			conns: []fakeIAPConn{
				closeAfterSID(iapCloseReauthRequired, "reauth"),
				func(ctx context.Context, ws *websocket.Conn, _ url.Values) {
					serverWrite(t, ctx, ws, reconnectAckFrame(0))
					assert.NoError(t, ws.Close(4033, "not authorized"))
				},
			},
			paths: []string{"/v4/connect", "/v4/reconnect"},
			err:   `failed to get reader: received close frame: status = StatusCode(4033) and reason = "not authorized"`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := startFakeIAP(t, tc.conns...)
			local, remote := net.Pipe()
			t.Cleanup(func() { _ = remote.Close() })
			err := iapTunnel(t.Context(), &countingTokens{}, "proj", "zone-a", "vm-1", 22, local)
			if tc.err == "" {
				assert.NoError(t, err)
			} else if assert.Error(t, err) {
				assert.Equal(t, tc.err, err.Error())
			}
			paths, _ := f.seen()
			assert.Equal(t, tc.paths, paths)
		})
	}
}
