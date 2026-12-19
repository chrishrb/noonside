//go:build integration

package integration

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/chrishrb/noonside/internal/modules/identity"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mcpPost sends one JSON-RPC request to /api/v1/mcp.
func (e *env) mcpPost(token string, method string, params any) (int, http.Header, obj) {
	e.t.Helper()
	b, err := json.Marshal(obj{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	require.NoError(e.t, err)
	req, err := http.NewRequest("POST", e.server.URL+"/api/v1/mcp", bytes.NewReader(b))
	require.NoError(e.t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := http.DefaultClient.Do(req)
	require.NoError(e.t, err)
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	var out obj
	if res.StatusCode == 200 {
		require.NoError(e.t, json.Unmarshal(raw, &out), string(raw))
	}
	return res.StatusCode, res.Header, out
}

// mcpTool calls a tool and returns its text and whether it is an error.
func (e *env) mcpTool(token, name string, args obj) (string, bool) {
	e.t.Helper()
	status, _, out := e.mcpPost(token, "tools/call", obj{"name": name, "arguments": args})
	require.Equal(e.t, 200, status)
	require.NotContains(e.t, out, "error", "%v", out)
	res := out["result"].(obj)
	isErr, _ := res["isError"].(bool)
	return res["content"].([]any)[0].(obj)["text"].(string), isErr
}

func TestRemoteMCP(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	superEmail := uniq("mcp-super")
	superID := e.createUser(superEmail, "mcp-password-1", true)
	userEmail := uniq("mcp-user")
	userID := e.createUser(userEmail, "mcp-password-1", false)

	_, _, err := e.Identity.CreateAccessToken(ctx, userID, "x", 24*time.Hour)
	require.ErrorIs(t, err, identity.ErrNotSuperadmin)
	_, _, err = e.Identity.CreateAccessToken(ctx, superID, "x", 400*24*time.Hour)
	require.Error(t, err)

	token, tok, err := e.Identity.CreateAccessToken(ctx, superID, "claude code", 24*time.Hour)
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(token, identity.AccessTokenPrefix))

	// Without or with a wrong token: 401 (the latter with a challenge).
	status, _, _ := e.mcpPost("", "tools/list", obj{})
	assert.Equal(t, 401, status)
	status, hdr, _ := e.mcpPost(identity.AccessTokenPrefix+"wrong", "tools/list", obj{})
	assert.Equal(t, 401, status)
	assert.Contains(t, hdr.Get("WWW-Authenticate"), `Bearer error="invalid_token"`)
	// A GoTrue access token is not enough either.
	status, _, _ = e.mcpPost(e.login(superEmail, "mcp-password-1").token, "tools/list", obj{})
	assert.Equal(t, 401, status)
	// And the personal access token works nowhere else.
	pat := &client{e: e, http: e.anon().http, token: token}
	pat.do("GET", "/admin/systems", nil, 401, nil)

	status, _, out := e.mcpPost(token, "initialize", obj{
		"protocolVersion": "2025-06-18", "capabilities": obj{}, "clientInfo": obj{"name": "test", "version": "0"},
	})
	require.Equal(t, 200, status)
	assert.Contains(t, out["result"].(obj)["instructions"], "Read-only")
	status, _, out = e.mcpPost(token, "tools/list", obj{})
	require.Equal(t, 200, status)
	var names []string
	for _, tl := range out["result"].(obj)["tools"].([]any) {
		names = append(names, tl.(obj)["name"].(string))
		assert.Equal(t, true, tl.(obj)["annotations"].(obj)["readOnlyHint"])
	}
	assert.ElementsMatch(t, []string{"list_systems", "system_debug", "energy_days", "events", "overview", "daily_energy"}, names)

	sid := e.systemOwnedBy(userID, "MCP PV")
	text, isErr := e.mcpTool(token, "list_systems", obj{})
	require.False(t, isErr, text)
	assert.Contains(t, text, sid)
	assert.NotContains(t, text, "@") // no owner emails

	text, isErr = e.mcpTool(token, "system_debug", obj{"system_id": sid})
	require.False(t, isErr, text)
	var sys obj
	require.NoError(t, json.Unmarshal([]byte(text), &sys))
	assert.Equal(t, "MCP PV", sys["system"].(obj)["name"])

	text, isErr = e.mcpTool(token, "overview", obj{"system_id": sid, "period": "year", "date": "2026-06-01"})
	require.False(t, isErr, text)
	assert.Contains(t, text, `"period":"year"`)

	text, isErr = e.mcpTool(token, "energy_days", obj{"system_id": sid, "from": "2026-06-02", "to": "2026-06-01"})
	assert.True(t, isErr)
	assert.Contains(t, text, "400 to must not be before from")
	text, isErr = e.mcpTool(token, "system_debug", obj{"system_id": "00000000-0000-4000-8000-000000000000"})
	assert.True(t, isErr)
	assert.Contains(t, text, "404")

	list, err := e.Identity.ListAccessTokens(ctx)
	require.NoError(t, err)
	for _, l := range list {
		if l.ID == tok.ID {
			assert.NotNil(t, l.LastUsedAt)
		}
	}

	// Losing superadmin disables the token, and so does revoking it.
	require.NoError(t, e.Identity.SetSuperadmin(ctx, superID, false))
	status, _, _ = e.mcpPost(token, "tools/list", obj{})
	assert.Equal(t, 401, status)
	require.NoError(t, e.Identity.SetSuperadmin(ctx, superID, true))
	status, _, _ = e.mcpPost(token, "tools/list", obj{})
	assert.Equal(t, 200, status)
	require.NoError(t, e.Identity.RevokeAccessToken(ctx, tok.ID))
	status, _, _ = e.mcpPost(token, "tools/list", obj{})
	assert.Equal(t, 401, status)
}
