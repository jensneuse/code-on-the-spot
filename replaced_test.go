package main

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
)

// rebuiltBinary is a spot binary replaced by script since it started.
func rebuiltBinary(t *testing.T, script string) spotBinary {
	t.Helper()
	path := filepath.Join(t.TempDir(), "spot")
	require.NoError(t, os.WriteFile(path, []byte("old"), 0o700))
	b := newBinary(path)
	assert.Equal(t, false, b.replaced())
	require.NoError(t, os.WriteFile(path+".new", []byte("#!/bin/sh\n"+script), 0o700))
	require.NoError(t, os.Rename(path+".new", path))
	assert.Equal(t, true, b.replaced())
	return b
}

func TestBinaryReplacedIgnoresMissingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "spot")
	assert.Equal(t, false, newBinary(path).replaced())
	require.NoError(t, os.WriteFile(path, nil, 0o700))
	b := newBinary(path)
	require.NoError(t, os.Remove(path))
	assert.Equal(t, false, b.replaced())
}

func TestTokenFromReplacedBinary(t *testing.T) {
	cache := tokenCache(t.TempDir(), "p1")
	require.NoError(t, os.WriteFile(keyIDFile(cache), []byte("k1"), 0o600))
	expiry := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	b := rebuiltBinary(t, fmt.Sprintf(`[ "$*" = "token p1" ] || exit 2
echo '{"access_token":"fresh","token_expiry":"%s","key_id":"k1"}' > %s
`, expiry.Format(time.RFC3339), shellQuote(cache)))
	k := keyTokenSource{ctx: t.Context(), project: "p1", cache: cache, minLife: 5 * time.Minute}

	tok, err := k.fromReplaced(b, errKeychainRefused)
	require.NoError(t, err)
	assert.Equal(t, &oauth2.Token{AccessToken: "fresh", Expiry: expiry}, tok)
}

func TestTokenFromReplacedBinaryFails(t *testing.T) {
	for _, tc := range []struct {
		name, script, want string
		auth               bool
	}{
		{"offline is retried", "echo 'spot: offline' >&2; exit 1", "spot token: exit status 1: spot: offline", false},
		{"refused ends the wait", "echo 'spot: denied' >&2; exit 3", "the Keychain refused access (spot token: exit status 3: spot: denied)", true},
		{"a spot without the command", "echo 'spot: unknown' >&2; exit 2", "the Keychain refused access (spot token: exit status 2: spot: unknown)", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k := keyTokenSource{ctx: t.Context(), project: "p1", cache: tokenCache(t.TempDir(), "p1"), minLife: 5 * time.Minute}
			_, err := k.fromReplaced(rebuiltBinary(t, tc.script), errKeychainRefused)
			require.Error(t, err)
			assert.Equal(t, tc.want, err.Error())
			// The Compute client wraps token errors in a url.Error.
			assert.Equal(t, tc.auth, isAuthError(&url.Error{Op: "Get", URL: "https://compute", Err: err}))
		})
	}
}
