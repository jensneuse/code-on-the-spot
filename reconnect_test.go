package main

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/api/compute/v1"
	"google.golang.org/api/option"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// fakeCompute answers the Compute API with rt.
func fakeCompute(t *testing.T, rt roundTripFunc) *compute.Service {
	t.Helper()
	gce, err := compute.NewService(t.Context(), option.WithHTTPClient(&http.Client{Transport: rt}))
	require.NoError(t, err)
	return gce
}

func jsonResponse(r *http.Request, body string) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(strings.NewReader(body)), Request: r}
}

// TestWaitForReconnectAfterHang: a request sent into a lost network never
// returns, and the next one finds the network back.
func TestWaitForReconnectAfterHang(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		requests := 0
		a := &App{cfg: Config{Project: "p", Zone: "z-a", Name: "spot"}, gce: fakeCompute(t, func(r *http.Request) (*http.Response, error) {
			requests++
			if requests == 1 {
				<-r.Context().Done()
				return nil, r.Context().Err()
			}
			return jsonResponse(r, `{"name":"spot","status":"RUNNING"}`), nil
		})}
		start := time.Now()
		startOK, err := a.waitForReconnect(t.Context(), start, "s")
		require.NoError(t, err)
		assert.Equal(t, false, startOK)
		assert.Equal(t, 6*time.Second, time.Since(start))
		assert.Equal(t, 2, requests)
	})
}

// TestSyncMetadataOfReplacedBinary: a spot that was rebuilt while it ran
// does not put its old startup script back.
func TestSyncMetadataOfReplacedBinary(t *testing.T) {
	a := &App{dir: t.TempDir(), gce: fakeCompute(t, func(r *http.Request) (*http.Response, error) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL)
		return nil, io.EOF
	})}
	want, err := a.managedMetadata()
	require.NoError(t, err)
	want["startup-script"] = "the new binary's"
	inst := &compute.Instance{Status: "RUNNING", Metadata: &compute.Metadata{}}
	for k, v := range want {
		inst.Metadata.Items = append(inst.Metadata.Items, &compute.MetadataItems{Key: k, Value: new(v)})
	}
	old := self
	self = rebuiltBinary(t, "")
	t.Cleanup(func() { self = old })
	assert.NoError(t, a.syncMetadata(t.Context(), inst))
}
