package mcptools

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeBackend struct {
	calls []string
	from  time.Time
	to    time.Time
}

func (f *fakeBackend) ListSystems(context.Context) ([]byte, error) {
	f.calls = append(f.calls, "list")
	return []byte(`[{"system":{"id":"s1","name":"PV","timezone":"Europe/Berlin","peak_power_kwp":9.9,"location":"Street 1"},
		"inverter_count":2,"owners":[{"email":"owner@example.com"}]}]`), nil
}

func (f *fakeBackend) DebugSystem(context.Context, uuid.UUID) ([]byte, error) {
	return nil, errors.New("404 not found")
}

func (f *fakeBackend) DebugDays(_ context.Context, _ uuid.UUID, from, to time.Time) ([]byte, error) {
	f.from, f.to = from, to
	return []byte(`{"timezone":"UTC","from":"2026-01-01","to":"2026-01-02","days":[
		{"inverter_id":"a","day":"2026-01-01","flags":[]},
		{"inverter_id":"a","day":"2026-01-02","flags":["outlier"]},
		{"inverter_id":"b","day":"2026-01-02","flags":["manual"]}],
		"months":[{"inverter_id":"a"},{"inverter_id":"b"}]}`), nil
}

func (f *fakeBackend) DebugEvents(context.Context, uuid.UUID, time.Time, time.Time) ([]byte, error) {
	return []byte(`{}`), nil
}

func (f *fakeBackend) Overview(_ context.Context, _ uuid.UUID, period string, date time.Time, invs []uuid.UUID) ([]byte, error) {
	f.calls = append(f.calls, period+" "+date.Format(time.DateOnly))
	return []byte(`{}`), nil
}

func (f *fakeBackend) DailyEnergy(_ context.Context, _ uuid.UUID, from, to time.Time) ([]byte, error) {
	f.from, f.to = from, to
	return []byte(`{}`), nil
}

func connect(t *testing.T, b Backend) *mcp.ClientSession {
	ct, st := mcp.NewInMemoryTransports()
	ss, err := New(b, Options{}).Connect(t.Context(), st, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(t.Context(), ct, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func call(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (string, bool) {
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
	require.NoError(t, err)
	return res.Content[0].(*mcp.TextContent).Text, res.IsError
}

func TestTools(t *testing.T) {
	b := &fakeBackend{}
	cs := connect(t, b)
	sid := uuid.NewString()

	text, isErr := call(t, cs, "list_systems", map[string]any{})
	require.False(t, isErr, text)
	assert.JSONEq(t, `[{"id":"s1","name":"PV","timezone":"Europe/Berlin","peak_power_kwp":9.9,"inverter_count":2}]`, text)

	text, isErr = call(t, cs, "energy_days", map[string]any{"system_id": sid, "from": "2026-01-01", "to": "2026-01-02", "only_flagged": true, "inverter_id": "a"})
	require.False(t, isErr, text)
	var days struct {
		Days   []json.RawMessage `json:"days"`
		Months []json.RawMessage `json:"months"`
	}
	require.NoError(t, json.Unmarshal([]byte(text), &days))
	assert.Len(t, days.Days, 1)
	assert.Len(t, days.Months, 1)

	// daily_energy is inclusive for the agent, exclusive for the API.
	_, isErr = call(t, cs, "daily_energy", map[string]any{"system_id": sid, "from": "2026-01-01", "to": "2026-01-31"})
	require.False(t, isErr)
	assert.Equal(t, "2026-02-01", b.to.Format(time.DateOnly))

	_, isErr = call(t, cs, "overview", map[string]any{"system_id": sid, "period": "year", "date": "2026-05-04"})
	require.False(t, isErr)
	assert.Contains(t, b.calls, "year 2026-05-04")

	for _, tc := range []struct {
		name string
		args map[string]any
		want string
	}{
		{"system_debug", map[string]any{"system_id": "nope"}, "not a uuid"},
		{"system_debug", map[string]any{"system_id": sid}, "404 not found"},
		{"events", map[string]any{"system_id": sid, "from": "1.1.2026", "to": "2026-01-02"}, "from: want YYYY-MM-DD"},
		{"overview", map[string]any{"system_id": sid, "period": "week"}, "period"},
	} {
		text, isErr := call(t, cs, tc.name, tc.args)
		assert.True(t, isErr, tc.name)
		assert.Contains(t, text, tc.want)
	}

	tools, err := cs.ListTools(t.Context(), nil)
	require.NoError(t, err)
	for _, tl := range tools.Tools {
		assert.True(t, tl.Annotations.ReadOnlyHint, tl.Name)
	}
}
