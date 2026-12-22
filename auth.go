package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

// spot acts as this service account; README, Google Cloud setup.
const serviceAccountName = "spot-cli"

const cloudPlatformScope = "https://www.googleapis.com/auth/cloud-platform"

var errNoKey = errors.New("no service account key in the Keychain; set one up with spot auth (see the README)")

// keyTokenSource mints access tokens from the service account key in the
// Keychain. Tokens and their expiry are cached per project in a mode 600
// file for up to an hour, so most spot commands and every SSH connection
// skip the Keychain.
type keyTokenSource struct {
	ctx            context.Context
	project, cache string
	minLife        time.Duration // a cached token with less left is replaced
}

type cachedToken struct {
	AccessToken string    `json:"access_token"`
	Expiry      time.Time `json:"token_expiry"`
	KeyID       string    `json:"key_id"`
}

// keyIDFile names the id of the key spot auth stored last. A cached token
// counts only if it was minted from that key, so a token minted from the
// old key during a rotation is never used after it.
func keyIDFile(cache string) string { return strings.TrimSuffix(cache, ".json") + ".key-id" }

// cached returns the cached token, or nil when it is missing, too old or
// minted from another key than keyID.
func (k keyTokenSource) cached(keyID []byte) *oauth2.Token {
	var tok cachedToken
	if data, err := os.ReadFile(k.cache); err == nil && json.Unmarshal(data, &tok) == nil &&
		tok.KeyID != "" && tok.KeyID == string(keyID) && time.Until(tok.Expiry) > k.minLife {
		return &oauth2.Token{AccessToken: tok.AccessToken, Expiry: tok.Expiry}
	}
	return nil
}

// fromReplaced lets the spot that replaced this one's binary mint the token
// into the cache, after the Keychain refused this process with loadErr.
func (k keyTokenSource) fromReplaced(b spotBinary, loadErr error) (*oauth2.Token, error) {
	if err := b.run(k.ctx, "token", k.project); err != nil {
		if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() == 1 {
			return nil, err
		}
		return nil, fmt.Errorf("%w (%v)", loadErr, err)
	}
	keyID, _ := os.ReadFile(keyIDFile(k.cache))
	if tok := k.cached(keyID); tok != nil {
		return tok, nil
	}
	return nil, loadErr
}

func (k keyTokenSource) Token() (*oauth2.Token, error) {
	keyID, _ := os.ReadFile(keyIDFile(k.cache))
	if tok := k.cached(keyID); tok != nil {
		return tok, nil
	}
	key, err := loadKey(k.project)
	if errors.Is(err, errKeychainRefused) && self.replaced() {
		return k.fromReplaced(self, err)
	}
	if err != nil {
		return nil, err
	}
	var id struct {
		KeyID string `json:"private_key_id"`
	}
	if err := json.Unmarshal(key, &id); err != nil {
		return nil, fmt.Errorf("service account key in the Keychain: %w", err)
	}
	// A key stored before the id file existed; spot auth replaces it later.
	if len(keyID) == 0 {
		if err := writePrivate(keyIDFile(k.cache), []byte(id.KeyID)); err != nil {
			return nil, err
		}
	}
	// A network that goes away during the request must not hang a reconnect.
	ctx := context.WithValue(k.ctx, oauth2.HTTPClient, &http.Client{Timeout: 10 * time.Second})
	creds, err := google.CredentialsFromJSONWithType(ctx, key, google.ServiceAccount, cloudPlatformScope)
	if err != nil {
		return nil, fmt.Errorf("service account key in the Keychain: %w", err)
	}
	t, err := creds.TokenSource.Token()
	if err != nil {
		return nil, err
	}
	// The cache only saves time; a token that cannot be cached still works.
	if data, err := json.Marshal(cachedToken{AccessToken: t.AccessToken, Expiry: t.Expiry, KeyID: id.KeyID}); err == nil {
		if err := writePrivate(k.cache, data); err != nil {
			fmt.Fprintln(os.Stderr, "spot: cache the access token:", err)
		}
	}
	return t, nil
}

func tokenCache(dir, project string) string {
	return filepath.Join(dir, "token-"+project+".json")
}

func newTokenSource(ctx context.Context, project, dir string) oauth2.TokenSource {
	return oauth2.ReuseTokenSource(nil, keyTokenSource{ctx: ctx, project: project, cache: tokenCache(dir, project), minLife: 5 * time.Minute})
}

// writePrivate replaces path with data, readable only by the user.
func writePrivate(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// storeKey reads the key (JSON) of the project's spot-cli service account
// from r, checks that it mints a token, and stores it in the login Keychain,
// replacing an earlier one.
func storeKey(ctx context.Context, cfg Config, dir string, r io.Reader) error {
	key, err := io.ReadAll(io.LimitReader(r, 64<<10))
	if err != nil {
		return err
	}
	var id struct {
		ProjectID   string `json:"project_id"`
		ClientEmail string `json:"client_email"`
		KeyID       string `json:"private_key_id"`
	}
	if err := json.Unmarshal(key, &id); err != nil {
		return fmt.Errorf("not a service account key: %w", err)
	}
	// A key of another account would quietly give spot that account's rights.
	if want := serviceAccountName + "@" + cfg.Project + ".iam.gserviceaccount.com"; id.ClientEmail != want || id.ProjectID != cfg.Project {
		return fmt.Errorf("the key belongs to %s in project %s; spot needs a key of %s", id.ClientEmail, id.ProjectID, want)
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	creds, err := google.CredentialsFromJSONWithType(ctx, key, google.ServiceAccount, cloudPlatformScope)
	if err != nil {
		return fmt.Errorf("not a service account key: %w", err)
	}
	// A new key takes a few seconds to be accepted.
	for start := time.Now(); ; {
		_, err := creds.TokenSource.Token()
		if err == nil {
			break
		}
		if time.Since(start) > time.Minute {
			return fmt.Errorf("the key does not work: %w", err)
		}
		if err := sleepCtx(ctx, 5*time.Second); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := saveKey(cfg.Project, key); err != nil {
		return fmt.Errorf("store the key in the Keychain: %w", err)
	}
	// Tokens from the previous key are no longer used.
	if err := writePrivate(keyIDFile(tokenCache(dir, cfg.Project)), []byte(id.KeyID)); err != nil {
		return err
	}
	fmt.Printf("stored the key of %s in the login Keychain\n", id.ClientEmail)
	return nil
}

// tunnel is the SSH ProxyCommand: it carries stdin and stdout through an
// IAP TCP tunnel to the instance's port, as the service account. Every
// connect and reconnect takes a fresh token, so a tunnel survives network
// drops for as long as it runs.
func tunnel(ctx context.Context, dir, project, zone, name, port string) error {
	p, err := strconv.Atoi(port)
	if err != nil {
		return fmt.Errorf("port %q: %w", port, err)
	}
	// Not the reusing source: each reconnect reads the cache, which honors a
	// key rotation since the tunnel started.
	ts := keyTokenSource{ctx: ctx, project: project, cache: tokenCache(dir, project), minLife: 5 * time.Minute}
	// SSH ends its ProxyCommand with a signal when it is done.
	if err := iapTunnel(ctx, ts, project, zone, name, p, stdio{}); !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

// stdio is the ProxyCommand's connection: SSH writes to its stdin and reads
// its stdout.
type stdio struct{}

func (stdio) Read(b []byte) (int, error)  { return os.Stdin.Read(b) }
func (stdio) Write(b []byte) (int, error) { return os.Stdout.Write(b) }
func (stdio) Close() error                { return errors.Join(os.Stdin.Close(), os.Stdout.Close()) }
