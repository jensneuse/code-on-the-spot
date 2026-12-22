package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/oauth2"
)

// The IAP TCP forwarding protocol as gcloud speaks it in
// lib/googlecloudsdk/api_lib/compute/iap_tunnel_websocket*.py.
const (
	iapSubprotocol = "relay.tunnel.cloudproxy.app"
	iapOrigin      = "bot:iap-tunneler"

	iapTagConnectSuccessSID   = 0x0001
	iapTagReconnectSuccessAck = 0x0002
	iapTagData                = 0x0004
	iapTagAck                 = 0x0007

	iapMaxDataFrame = 16384
	// Acking every frame costs both ends CPU; the SDK acks once more than two
	// frames are outstanding, or when it has nothing else to send for a while.
	iapAckWindow   = 2 * iapMaxDataFrame
	iapAckInterval = 2 * time.Second

	iapOpenTimeout      = 60 * time.Second
	iapReconnectTimeout = 15 * time.Minute
	iapMaxPending       = 4 << 20
	// Someone waits at the terminal: a reconnect gives up early on a network
	// that swallows packets and tries again soon, unlike the SDK, which backs
	// off to 20 seconds.
	iapReopenTimeout       = 5 * time.Second
	iapReconnectSleep      = 500 * time.Millisecond
	iapReconnectMaxSleep   = 2 * time.Second
	iapReconnectJitter     = 500 * time.Millisecond
	iapCloseReauthRequired = 4004
	iapCloseConnectFailed  = 4003
)

// iapTunnelURL is the endpoint root; tests point it at a fake server.
var iapTunnelURL = "wss://tunnel.cloudproxy.app/v4"

// A lost network leaves the TCP connection open without an error, for a
// minute or more. IAP answers websocket pings, so a missing answer shows the
// loss within seconds. Tests shorten both.
var (
	iapPingInterval = 2 * time.Second
	iapPingTimeout  = 4 * time.Second
)

// iapDropError marks a failure the SDK answers with a reconnect: the
// connection broke, or IAP asked for reauthentication. Everything else ends
// the tunnel.
type iapDropError struct{ err error }

func (e iapDropError) Error() string { return e.err.Error() }
func (e iapDropError) Unwrap() error { return e.err }

// iapTunnel copies conn over an IAP TCP forwarding tunnel to port of the
// instance until either side closes or ctx ends. Every connect and reconnect
// takes a token from ts, so a tunnel outlives the token it started with.
func iapTunnel(ctx context.Context, ts oauth2.TokenSource, project, zone, instance string, port int, conn io.ReadWriteCloser) error {
	defer func() { _ = conn.Close() }()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	t := &iapTunnelState{ts: ts, project: project, zone: zone, instance: instance, port: port, local: conn}
	// The SDK queues at most 5 local chunks, which keeps a stalled tunnel
	// from buffering unbounded local input.
	in := make(chan []byte, 5)
	go readLocal(ctx, conn, in)

	ws, err := t.connect(ctx)
	if err != nil {
		return err
	}
	for {
		err := t.run(ctx, ws, in)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if _, ok := errors.AsType[iapDropError](err); !ok {
			return err
		}
		logger.Info("iap tunnel dropped, reconnecting", "instance", instance, "err", err)
		if ws, err = t.reconnect(ctx); err != nil {
			return err
		}
		logger.Info("iap tunnel reconnected", "instance", instance)
	}
}

func readLocal(ctx context.Context, r io.Reader, in chan<- []byte) {
	defer close(in)
	for {
		buf := make([]byte, iapMaxDataFrame)
		n, err := r.Read(buf)
		if n > 0 {
			select {
			case in <- buf[:n]:
			case <-ctx.Done():
				return
			}
		}
		if err != nil {
			return
		}
	}
}

type iapTunnelState struct {
	ts                      oauth2.TokenSource
	project, zone, instance string
	port                    int
	local                   io.Writer
	sid                     []byte

	activity   atomic.Uint64 // counts frames read and delivered
	delivering atomic.Bool   // the reader waits for the local side

	mu          sync.Mutex
	received    uint64 // data bytes from IAP, the ack offset of a reconnect
	acked       uint64 // the last ack sent to IAP
	confirmed   uint64 // data bytes IAP acked
	unconfirmed [][]byte
}

func (t *iapTunnelState) url() string {
	q := url.Values{"newWebsocket": {"True"}, "zone": {t.zone}}
	if t.sid == nil {
		q.Set("project", t.project)
		q.Set("port", strconv.Itoa(t.port))
		q.Set("instance", t.instance)
		q.Set("interface", "nic0")
		return iapTunnelURL + "/connect?" + q.Encode()
	}
	q.Set("sid", string(t.sid))
	q.Set("ack", strconv.FormatUint(t.received, 10))
	return iapTunnelURL + "/reconnect?" + q.Encode()
}

// connect opens a websocket and waits for IAP to confirm the session. On a
// reconnect it resends what IAP did not ack before the drop.
func (t *iapTunnelState) connect(ctx context.Context) (*websocket.Conn, error) {
	tok, err := t.ts.Token()
	if err != nil {
		return nil, iapTokenError(err)
	}
	// The handshake gets the same bound as the session confirmation: a proxy
	// that never answers the upgrade must not hang the tunnel.
	timeout := iapOpenTimeout
	if t.sid != nil {
		timeout = iapReopenTimeout
	}
	dctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ws, resp, err := websocket.Dial(dctx, t.url(), &websocket.DialOptions{
		HTTPHeader: http.Header{
			"Authorization": {"Bearer " + tok.AccessToken},
			"Origin":        {iapOrigin},
			"User-Agent":    {"spot"},
		},
		Subprotocols: []string{iapSubprotocol},
	})
	if err != nil {
		if resp != nil && resp.StatusCode/10 == 40 {
			err = fmt.Errorf("%w (may be due to missing permissions)", err)
		}
		return nil, iapDropError{fmt.Errorf("iap tunnel connect: %w", err)}
	}
	if err := t.handshake(ctx, ws, timeout); err != nil {
		_ = ws.CloseNow()
		if websocket.CloseStatus(err) == iapCloseConnectFailed {
			err = fmt.Errorf("%w (failed to connect to port %d)", err, t.port)
		}
		return nil, fmt.Errorf("iap tunnel connect: %w", err)
	}
	return ws, nil
}

func (t *iapTunnelState) handshake(ctx context.Context, ws *websocket.Conn, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		f, err := readIAPFrame(ctx, ws)
		if err != nil {
			return err
		}
		switch f.tag {
		case iapTagConnectSuccessSID:
			t.sid = f.data
			return nil
		case iapTagReconnectSuccessAck:
			if err := t.confirm(f.ack); err != nil {
				return err
			}
			for _, p := range t.unconfirmed {
				if err := ws.Write(ctx, websocket.MessageBinary, iapDataFrame(p)); err != nil {
					return iapDropError{err}
				}
			}
			return nil
		case iapTagData, iapTagAck:
			return fmt.Errorf("received tag %#x before connected", f.tag)
		}
	}
}

func (t *iapTunnelState) reconnect(ctx context.Context) (*websocket.Conn, error) {
	deadline := time.Now().Add(iapReconnectTimeout)
	sleep := iapReconnectSleep
	for {
		ws, err := t.connect(ctx)
		if _, ok := errors.AsType[iapDropError](err); !ok {
			return ws, err
		}
		wait := min(sleep+rand.N(iapReconnectJitter), iapReconnectMaxSleep)
		if time.Now().Add(wait).After(deadline) {
			return nil, fmt.Errorf("iap tunnel: no reconnect within %v: %w", iapReconnectTimeout, err)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait):
		}
		sleep = time.Duration(float64(sleep) * 1.5)
	}
}

// iapTokenError keeps retrying a token that failed for a transient reason
// and gives up on one that needs the user, as google-auth classifies them.
func iapTokenError(err error) error {
	err = fmt.Errorf("iap tunnel access token: %w", err)
	if re, ok := errors.AsType[*oauth2.RetrieveError](err); ok && re.Response != nil &&
		!slices.Contains([]int{500, 503, 504, 408, 429}, re.Response.StatusCode) &&
		!slices.Contains([]string{"internal_failure", "server_error", "temporarily_unavailable"}, re.ErrorCode) {
		return err
	}
	return iapDropError{err}
}

// run carries the tunnel over one websocket. It returns nil when either side
// closed normally and an iapDropError when the websocket should be replaced.
func (t *iapTunnelState) run(ctx context.Context, ws *websocket.Conn, in <-chan []byte) error {
	ackNeeded := make(chan struct{}, 1)
	readErr := make(chan error, 1)
	go func() { readErr <- t.readWS(ctx, ws, ackNeeded) }()
	pingCtx, stopPing := context.WithCancel(ctx)
	var pinger sync.WaitGroup
	pinger.Go(func() { t.closeWhenDead(pingCtx, ws) })
	defer func() { stopPing(); pinger.Wait() }()
	ackTick := time.NewTicker(iapAckInterval)
	defer ackTick.Stop()

	for {
		// Local input waits while IAP has not acked a lot of sent data, so a
		// stalled tunnel does not buffer an upload in memory.
		inCh := in
		if t.pending() > iapMaxPending {
			inCh = nil
		}
		var err error
		select {
		case rerr := <-readErr:
			_ = ws.CloseNow()
			return rerr
		case <-ctx.Done():
			_ = ws.Close(websocket.StatusNormalClosure, "")
			waitReader(readErr)
			return ctx.Err()
		case p, ok := <-inCh:
			if !ok {
				// Local EOF: everything read is sent, so the SDK says goodbye
				// without waiting for acks.
				_ = ws.Close(websocket.StatusNormalClosure, "")
				waitReader(readErr)
				return nil
			}
			err = t.send(ctx, ws, p)
		case <-ackNeeded:
			err = t.sendAck(ctx, ws)
		case <-ackTick.C:
			err = t.sendAck(ctx, ws)
		}
		if err != nil {
			// The reader knows why: a close frame from IAP or the drop itself.
			_ = ws.CloseNow()
			return <-readErr
		}
	}
}

// closeWhenDead pings IAP and closes the websocket when nothing comes back,
// which ends its reader with an iapDropError. Any frame counts as an answer:
// a pong can queue behind data on a slow network. It also cannot be read
// while the local side is not taking data, which says nothing about IAP.
func (t *iapTunnelState) closeWhenDead(ctx context.Context, ws *websocket.Conn) {
	for sleepCtx(ctx, iapPingInterval) == nil {
		before := t.activity.Load()
		pctx, cancel := context.WithTimeout(ctx, iapPingTimeout)
		err := ws.Ping(pctx)
		cancel()
		if ctx.Err() != nil {
			return
		}
		if err == nil || t.delivering.Load() || t.activity.Load() != before {
			continue
		}
		logger.Info("iap tunnel is not answering", "instance", t.instance, "err", err)
		_ = ws.CloseNow()
		return
	}
}

// waitReader gives the websocket reader a moment to finish after a close.
// It may be blocked writing to a local side that stopped reading, which
// must not keep the tunnel from ending.
func waitReader(readErr <-chan error) {
	select {
	case <-readErr:
	case <-time.After(5 * time.Second):
	}
}

// pending is the number of sent bytes IAP has not acked.
func (t *iapTunnelState) pending() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := 0
	for _, c := range t.unconfirmed {
		n += len(c)
	}
	return n
}

func (t *iapTunnelState) send(ctx context.Context, ws *websocket.Conn, p []byte) error {
	// Tracked before the write so that an ack racing the write is valid and
	// a chunk whose write fails is resent after the reconnect.
	t.mu.Lock()
	t.unconfirmed = append(t.unconfirmed, p)
	t.mu.Unlock()
	return ws.Write(ctx, websocket.MessageBinary, iapDataFrame(p))
}

func (t *iapTunnelState) sendAck(ctx context.Context, ws *websocket.Conn) error {
	t.mu.Lock()
	n, due := t.received, t.received > t.acked
	t.mu.Unlock()
	if !due {
		return nil
	}
	if err := ws.Write(ctx, websocket.MessageBinary, iapAckFrame(n)); err != nil {
		return err
	}
	t.mu.Lock()
	t.acked = n
	t.mu.Unlock()
	return nil
}

func (t *iapTunnelState) readWS(ctx context.Context, ws *websocket.Conn, ackNeeded chan<- struct{}) error {
	for {
		f, err := readIAPFrame(ctx, ws)
		if err != nil {
			if websocket.CloseStatus(err) == websocket.StatusNormalClosure {
				return nil
			}
			return err
		}
		t.activity.Add(1)
		switch f.tag {
		case iapTagData:
			t.mu.Lock()
			t.received += uint64(len(f.data))
			due := t.received-t.acked > iapAckWindow
			t.mu.Unlock()
			if due {
				select {
				case ackNeeded <- struct{}{}:
				default:
				}
			}
			t.delivering.Store(true)
			_, err := t.local.Write(f.data)
			t.activity.Add(1)
			t.delivering.Store(false)
			if err != nil {
				return fmt.Errorf("iap tunnel local write: %w", err)
			}
		case iapTagAck:
			if err := t.confirm(f.ack); err != nil {
				return err
			}
		case iapTagConnectSuccessSID, iapTagReconnectSuccessAck:
			return fmt.Errorf("received tag %#x after connected", f.tag)
		}
	}
}

// confirm drops the sent data IAP acked through offset n.
func (t *iapTunnelState) confirm(n uint64) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if n < t.confirmed {
		return fmt.Errorf("out-of-order ack for %d bytes after %d", n, t.confirmed)
	}
	for n > t.confirmed && len(t.unconfirmed) > 0 {
		c := t.unconfirmed[0]
		if left := n - t.confirmed; uint64(len(c)) > left {
			t.unconfirmed[0] = c[left:]
			t.confirmed = n
		} else {
			t.unconfirmed = t.unconfirmed[1:]
			t.confirmed += uint64(len(c))
		}
	}
	if n > t.confirmed {
		return fmt.Errorf("ack for %d bytes exceeds the %d bytes sent", n, t.confirmed)
	}
	return nil
}

type iapFrame struct {
	tag  uint16
	data []byte // the SID or the data
	ack  uint64
}

// readIAPFrame reads one message. A broken connection and IAP's request to
// reauthenticate come back as iapDropError; a close frame with any other code
// is IAP ending the session.
func readIAPFrame(ctx context.Context, ws *websocket.Conn) (iapFrame, error) {
	typ, msg, err := ws.Read(ctx)
	if err != nil {
		if code := websocket.CloseStatus(err); code == -1 || code == iapCloseReauthRequired {
			return iapFrame{}, iapDropError{err}
		}
		return iapFrame{}, err
	}
	if typ != websocket.MessageBinary {
		return iapFrame{}, fmt.Errorf("unexpected websocket message type %v", typ)
	}
	return parseIAPFrame(msg)
}

// parseIAPFrame decodes a frame; bytes after it are discarded and unknown
// tags are returned for the caller to ignore, as the SDK does.
func parseIAPFrame(b []byte) (iapFrame, error) {
	if len(b) < 2 {
		return iapFrame{}, errors.New("incomplete iap frame")
	}
	f := iapFrame{tag: binary.BigEndian.Uint16(b)}
	b = b[2:]
	switch f.tag {
	case iapTagConnectSuccessSID, iapTagData:
		if len(b) < 4 || uint64(len(b)-4) < uint64(binary.BigEndian.Uint32(b)) {
			return iapFrame{}, fmt.Errorf("incomplete iap frame with tag %#x", f.tag)
		}
		f.data = b[4 : 4+binary.BigEndian.Uint32(b)]
	case iapTagReconnectSuccessAck, iapTagAck:
		if len(b) < 8 {
			return iapFrame{}, fmt.Errorf("incomplete iap frame with tag %#x", f.tag)
		}
		f.ack = binary.BigEndian.Uint64(b)
	}
	return f, nil
}

func iapDataFrame(p []byte) []byte {
	f := binary.BigEndian.AppendUint16(make([]byte, 0, 6+len(p)), iapTagData)
	f = binary.BigEndian.AppendUint32(f, uint32(len(p)))
	return append(f, p...)
}

func iapAckFrame(n uint64) []byte {
	return binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint16(nil, iapTagAck), n)
}
