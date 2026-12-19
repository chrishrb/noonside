package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// A remote is a noonside installation the CLI talks to over its API as a
// signed-in user (noonside login, noonside mcp). Its credentials file holds
// the GoTrue refresh token and the current access token; GoTrue rotates the
// refresh token on every use, so the file is rewritten under a lock.

type remoteCredentials struct {
	URL          string    `json:"url"`
	AuthURL      string    `json:"auth_url"` // GoTrue, usually <url>/auth/v1
	RefreshToken string    `json:"refresh_token"`
	AccessToken  string    `json:"access_token,omitempty"`
	ExpiresAt    time.Time `json:"expires_at,omitempty"`
}

func credentialsPath(profile string) (string, error) {
	if p := os.Getenv("NOONSIDE_CREDENTIALS"); p != "" {
		return p, nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	name := "credentials.json"
	if profile != "" && profile != "default" {
		name = "credentials-" + profile + ".json"
	}
	return filepath.Join(dir, "noonside", name), nil
}

func normalizeURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimRight(raw, "/"))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return "", fmt.Errorf("invalid url %q (want https://host)", raw)
	}
	if u.Scheme == "http" && u.Hostname() != "localhost" && u.Hostname() != "127.0.0.1" {
		return "", errors.New("http is only allowed for localhost")
	}
	return u.Scheme + "://" + u.Host + u.Path, nil
}

// tokenResponse is GoTrue's answer to /token.
type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int    `json:"expires_in"`
}

// goTrueToken calls <authURL>/token?grant_type=<grant> with body.
func goTrueToken(ctx context.Context, client *http.Client, authURL, grant string, body any) (*tokenResponse, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, authURL+"/token?grant_type="+grant, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	data, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode != http.StatusOK {
		var e struct {
			Msg         string `json:"msg"`
			Description string `json:"error_description"`
		}
		_ = json.Unmarshal(data, &e)
		msg := e.Description
		if msg == "" {
			msg = e.Msg
		}
		return nil, fmt.Errorf("sign-in failed (%d): %s", res.StatusCode, msg)
	}
	var t tokenResponse
	if err := json.Unmarshal(data, &t); err != nil {
		return nil, err
	}
	if t.AccessToken == "" || t.RefreshToken == "" {
		return nil, errors.New("sign-in failed: no tokens in the answer")
	}
	return &t, nil
}

func (c *remoteCredentials) apply(t *tokenResponse) {
	c.AccessToken, c.RefreshToken = t.AccessToken, t.RefreshToken
	c.ExpiresAt = time.Now().Add(time.Duration(t.ExpiresIn) * time.Second)
}

func writeCredentials(path string, c *remoteCredentials) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func readCredentials(path string) (*remoteCredentials, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("not signed in: run `noonside login --url https://<host>` first (%s)", path)
	}
	if err != nil {
		return nil, err
	}
	var c remoteCredentials
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &c, nil
}

// withLock runs fn while holding an exclusive lock on path+".lock", so
// several processes never use the same refresh token twice.
func withLock(path string, fn func() error) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) }()
	return fn()
}

// remoteClient calls a remote's API as the signed-in user.
type remoteClient struct {
	path   string
	http   *http.Client
	url    string
	cached remoteCredentials
}

func newRemoteClient(profile string) (*remoteClient, error) {
	path, err := credentialsPath(profile)
	if err != nil {
		return nil, err
	}
	c, err := readCredentials(path)
	if err != nil {
		return nil, err
	}
	return &remoteClient{path: path, http: &http.Client{Timeout: 60 * time.Second}, url: c.URL, cached: *c}, nil
}

// token returns a valid access token, refreshing it (and rewriting the
// credentials file) when it expires within a minute or force is set.
func (r *remoteClient) token(ctx context.Context, force bool) (string, error) {
	if !force && r.cached.AccessToken != "" && time.Until(r.cached.ExpiresAt) > time.Minute {
		return r.cached.AccessToken, nil
	}
	err := withLock(r.path, func() error {
		// Another process may have refreshed meanwhile.
		c, err := readCredentials(r.path)
		if err != nil {
			return err
		}
		if c.AccessToken != "" && time.Until(c.ExpiresAt) > time.Minute && c.AccessToken != r.cached.AccessToken {
			r.cached = *c
			return nil
		}
		t, err := goTrueToken(ctx, r.http, c.authURL(), "refresh_token", map[string]string{"refresh_token": c.RefreshToken})
		if err != nil {
			return fmt.Errorf("%w (sign in again with `noonside login`)", err)
		}
		c.apply(t)
		if err := writeCredentials(r.path, c); err != nil {
			return err
		}
		r.cached = *c
		return nil
	})
	return r.cached.AccessToken, err
}

// get calls GET /api/v1<path> and returns the body; an error answer
// becomes an error with the API's message.
func (r *remoteClient) get(ctx context.Context, path string, query url.Values) ([]byte, error) {
	for attempt := 0; ; attempt++ {
		tok, err := r.token(ctx, attempt > 0)
		if err != nil {
			return nil, err
		}
		u := r.url + "/api/v1" + path
		if len(query) > 0 {
			u += "?" + query.Encode()
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Accept", "application/json")
		res, err := r.http.Do(req)
		if err != nil {
			return nil, err
		}
		body, err := io.ReadAll(io.LimitReader(res.Body, 32<<20))
		_ = res.Body.Close()
		if err != nil {
			return nil, err
		}
		if res.StatusCode == http.StatusUnauthorized && attempt == 0 {
			continue
		}
		if res.StatusCode >= 300 {
			var e struct {
				Message string `json:"message"`
			}
			_ = json.Unmarshal(body, &e)
			if e.Message == "" {
				e.Message = http.StatusText(res.StatusCode)
			}
			return nil, fmt.Errorf("GET %s: %d %s", path, res.StatusCode, e.Message)
		}
		return body, nil
	}
}

func (c *remoteCredentials) authURL() string {
	if c.AuthURL != "" {
		return c.AuthURL
	}
	return c.URL + "/auth/v1"
}
