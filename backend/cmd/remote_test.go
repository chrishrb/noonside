package cmd

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeInstallation is a GoTrue that rotates refresh tokens and an API that
// accepts only the newest access token.
func fakeInstallation(t *testing.T) (*httptest.Server, *atomic.Int32) {
	var gen atomic.Int32
	gen.Store(1)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /auth/v1/token", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch r.URL.Query().Get("grant_type") {
		case "password":
			if body["password"] != "pw" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error_description":"Invalid login credentials"}`))
				return
			}
		case "refresh_token":
			if body["refresh_token"] != fmt.Sprintf("r%d", gen.Load()) {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error_description":"Invalid Refresh Token: Already Used"}`))
				return
			}
			gen.Add(1)
		}
		g := gen.Load()
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": fmt.Sprintf("a%d", g), "refresh_token": fmt.Sprintf("r%d", g), "expires_in": 3600})
	})
	mux.HandleFunc("GET /api/v1/ping", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != fmt.Sprintf("Bearer a%d", gen.Load()) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"message":"unauthorized"}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	mux.HandleFunc("GET /api/v1/missing", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"not found"}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, &gen
}

func TestRemoteClientRefresh(t *testing.T) {
	srv, gen := fakeInstallation(t)
	path := filepath.Join(t.TempDir(), "credentials.json")
	t.Setenv("NOONSIDE_CREDENTIALS", path)

	_, err := goTrueToken(t.Context(), srv.Client(), srv.URL+"/auth/v1", "password", map[string]string{"password": "wrong"})
	require.ErrorContains(t, err, "Invalid login credentials")

	tok, err := goTrueToken(t.Context(), srv.Client(), srv.URL+"/auth/v1", "password", map[string]string{"password": "pw"})
	require.NoError(t, err)
	c := &remoteCredentials{URL: srv.URL}
	c.apply(tok)
	require.NoError(t, writeCredentials(path, c))

	client, err := newRemoteClient("default")
	require.NoError(t, err)
	body, err := client.get(t.Context(), "/ping", nil)
	require.NoError(t, err)
	assert.JSONEq(t, `{"ok":true}`, string(body))

	// Expired: refreshed and written back with the rotated refresh token.
	client.cached.ExpiresAt = time.Now()
	stored, err := readCredentials(path)
	require.NoError(t, err)
	stored.ExpiresAt = time.Now()
	require.NoError(t, writeCredentials(path, stored))
	_, err = client.get(t.Context(), "/ping", nil)
	require.NoError(t, err)
	stored, err = readCredentials(path)
	require.NoError(t, err)
	assert.Equal(t, "r2", stored.RefreshToken)
	assert.Equal(t, int32(2), gen.Load())

	// Another process refreshed meanwhile: its token is picked up from the
	// file after a 401, without using the spent refresh token.
	other, err := newRemoteClient("default")
	require.NoError(t, err)
	other.cached.ExpiresAt = time.Now()
	_, err = other.get(t.Context(), "/ping", nil) // refreshes to generation 3
	require.NoError(t, err)
	_, err = client.get(t.Context(), "/ping", nil) // still holds a2: 401, then reads a3
	require.NoError(t, err)
	assert.Equal(t, int32(3), gen.Load())

	_, err = client.get(t.Context(), "/missing", nil)
	assert.EqualError(t, err, "GET /missing: 404 not found")
}

func TestNormalizeURL(t *testing.T) {
	for in, want := range map[string]string{
		"https://app.example.com/": "https://app.example.com",
		"http://localhost:5173":    "http://localhost:5173",
	} {
		got, err := normalizeURL(in)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}
	for _, in := range []string{"", "app.example.com", "http://app.example.com", "ftp://x"} {
		_, err := normalizeURL(in)
		assert.Error(t, err, in)
	}
}
