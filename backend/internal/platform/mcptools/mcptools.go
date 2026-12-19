// Package mcptools defines noonside's read-only MCP tools for debugging data
// with an agent. The same tools are served locally over stdio by `noonside
// mcp` (calling a remote API) and remotely by the API under /api/v1/mcp
// (calling the handlers in-process); a Backend hides the difference.
package mcptools

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Backend answers the tools with the API's JSON responses. Dates are local
// calendar dates of the system (midnight UTC).
type Backend interface {
	// ListSystems returns GET /admin/systems.
	ListSystems(ctx context.Context) ([]byte, error)
	DebugSystem(ctx context.Context, systemID uuid.UUID) ([]byte, error)
	// DebugDays and DebugEvents take inclusive days.
	DebugDays(ctx context.Context, systemID uuid.UUID, from, to time.Time) ([]byte, error)
	DebugEvents(ctx context.Context, systemID uuid.UUID, from, to time.Time) ([]byte, error)
	// Overview returns GET /systems/{id}/overview (date zero: today,
	// inverters nil: all).
	Overview(ctx context.Context, systemID uuid.UUID, period string, date time.Time, inverters []uuid.UUID) ([]byte, error)
	// DailyEnergy takes an exclusive end, like the API.
	DailyEnergy(ctx context.Context, systemID uuid.UUID, from, to time.Time) ([]byte, error)
}

// Options configure New.
type Options struct {
	// Prepare runs before every tool call and returns the context the
	// backend is called with (e.g. with the caller from the request's
	// token); an error fails the call. Nil: the context as is.
	Prepare func(ctx context.Context, req *mcp.CallToolRequest) (context.Context, error)
}

// Instructions tell the agent how to use the tools.
const Instructions = `Read-only access to a noonside installation (PV monitoring) for debugging wrong values.
Suggested flow for a wrong number in the overview:
1. system_debug: time zone, kWp, inverters (external_ref = Solar-Log index), data sources (last error, state), open alerts.
2. overview with the same period/date as the UI (year → monthly kWh in total[], per inverter in series[]).
3. energy_days for the suspicious month(s) (only_flagged first): per inverter and local day the device value (energy_wh, the importer keeps the larger value), manual correction, minute data (max eday, ∫pac dt) and ingest rejections. months[] are the exact sums the overview uses.
4. events for status/error events and rejections.
Then compare with the code: telemetry.Energy / UpsertDailyEnergy (backend/internal/modules/telemetry/store_timeseries.go), the Solar-Log importer (backend/internal/modules/datasources/solarlog). Dates are local to the system (YYYY-MM-DD); minute data is only kept for the retention window.`

var readOnly = &mcp.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true}

type systemArg struct {
	SystemID string `json:"system_id" jsonschema:"the system's id (uuid)"`
}

type rangeArgs struct {
	SystemID string `json:"system_id" jsonschema:"the system's id (uuid)"`
	From     string `json:"from" jsonschema:"first local day, YYYY-MM-DD (inclusive)"`
	To       string `json:"to" jsonschema:"last local day, YYYY-MM-DD (inclusive); at most 400 days after from"`
}

type daysArgs struct {
	SystemID    string `json:"system_id" jsonschema:"the system's id (uuid)"`
	From        string `json:"from" jsonschema:"first local day, YYYY-MM-DD (inclusive)"`
	To          string `json:"to" jsonschema:"last local day, YYYY-MM-DD (inclusive); at most 400 days after from"`
	OnlyFlagged bool   `json:"only_flagged,omitempty" jsonschema:"return only days with flags (months are always complete)"`
	InverterID  string `json:"inverter_id,omitempty" jsonschema:"only this inverter"`
}

type overviewArgs struct {
	SystemID  string `json:"system_id" jsonschema:"the system's id (uuid)"`
	Period    string `json:"period" jsonschema:"day, month, year or total"`
	Date      string `json:"date,omitempty" jsonschema:"any local day inside the period, YYYY-MM-DD (default today)"`
	Inverters string `json:"inverters,omitempty" jsonschema:"comma-separated inverter ids (default all)"`
}

// New returns an MCP server with the tools over b.
func New(b Backend, opts Options) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "noonside", Version: "1"}, &mcp.ServerOptions{Instructions: Instructions})
	prepare := opts.Prepare
	if prepare == nil {
		prepare = func(ctx context.Context, _ *mcp.CallToolRequest) (context.Context, error) { return ctx, nil }
	}

	add(s, prepare, &mcp.Tool{
		Name: "list_systems", Annotations: readOnly,
		Description: "All systems (superadmin): id, name, time zone, kWp, inverter count.",
	}, func(ctx context.Context, _ struct{}) ([]byte, error) {
		body, err := b.ListSystems(ctx)
		if err != nil {
			return nil, err
		}
		return listSystems(body)
	})

	add(s, prepare, &mcp.Tool{
		Name: "system_debug", Annotations: readOnly,
		Description: "A system's internals: time zone, kWp, planes, minute data retention, inverters with external_ref, data sources (status, last error, state; no credentials) and open alerts.",
	}, func(ctx context.Context, in systemArg) ([]byte, error) {
		id, err := parseID(in.SystemID)
		if err != nil {
			return nil, err
		}
		return b.DebugSystem(ctx, id)
	})

	add(s, prepare, &mcp.Tool{
		Name: "energy_days", Annotations: readOnly,
		Description: "Per inverter and local day: stored daily energy (energy_wh), manual correction, effective value, minute data (samples, max eday, ∫pac dt), ingest rejections and flags (no_data, no_daily, manual, device_gt_minute, minute_gt_device, integral_mismatch, above_kwp_cap, outlier, rejected). months[] are the monthly sums the overview shows. Keep ranges to a month or two unless only_flagged is set.",
	}, func(ctx context.Context, in daysArgs) ([]byte, error) {
		id, from, to, err := parseRange(in.SystemID, in.From, in.To)
		if err != nil {
			return nil, err
		}
		body, err := b.DebugDays(ctx, id, from, to)
		if err != nil || (!in.OnlyFlagged && in.InverterID == "") {
			return body, err
		}
		return filterDays(body, in.OnlyFlagged, in.InverterID)
	})

	add(s, prepare, &mcp.Tool{
		Name: "events", Annotations: readOnly,
		Description: "Inverter status/error events (newest first, at most 1000) and ingest rejections (kept 90 days) in a range of local days.",
	}, func(ctx context.Context, in rangeArgs) ([]byte, error) {
		id, from, to, err := parseRange(in.SystemID, in.From, in.To)
		if err != nil {
			return nil, err
		}
		return b.DebugEvents(ctx, id, from, to)
	})

	add(s, prepare, &mcp.Tool{
		Name: "overview", Annotations: readOnly,
		Description: "Exactly what the web app's overview shows (GET /systems/{id}/overview): day = power curve in W (5-min buckets), month = daily kWh, year = monthly kWh, total = yearly kWh; total[] per bucket, series[] per inverter, summary (energy, target, PR).",
	}, func(ctx context.Context, in overviewArgs) ([]byte, error) {
		id, err := parseID(in.SystemID)
		if err != nil {
			return nil, err
		}
		switch in.Period {
		case "day", "month", "year", "total":
		default:
			return nil, fmt.Errorf("period: want day, month, year or total, got %q", in.Period)
		}
		var date time.Time
		if in.Date != "" {
			if date, err = parseDate("date", in.Date); err != nil {
				return nil, err
			}
		}
		var invs []uuid.UUID
		for _, s := range strings.Split(in.Inverters, ",") {
			if s = strings.TrimSpace(s); s == "" {
				continue
			}
			inv, err := uuid.Parse(s)
			if err != nil {
				return nil, fmt.Errorf("inverters: not a uuid: %q", s)
			}
			invs = append(invs, inv)
		}
		return b.Overview(ctx, id, in.Period, date, invs)
	})

	add(s, prepare, &mcp.Tool{
		Name: "daily_energy", Annotations: readOnly,
		Description: "Daily energy per inverter as the API serves it (GET /systems/{id}/daily-energy), manual corrections applied; from and to are both inclusive here.",
	}, func(ctx context.Context, in rangeArgs) ([]byte, error) {
		id, from, to, err := parseRange(in.SystemID, in.From, in.To)
		if err != nil {
			return nil, err
		}
		return b.DailyEnergy(ctx, id, from, to.AddDate(0, 0, 1))
	})

	return s
}

// add registers a tool whose handler returns JSON text.
func add[In any](s *mcp.Server, prepare func(context.Context, *mcp.CallToolRequest) (context.Context, error), t *mcp.Tool, h func(context.Context, In) ([]byte, error)) {
	mcp.AddTool(s, t, func(ctx context.Context, req *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
		ctx, err := prepare(ctx, req)
		if err != nil {
			return nil, nil, err
		}
		body, err := h(ctx, in)
		if err != nil {
			return nil, nil, err
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(body)}}}, nil, nil
	})
}

func parseID(s string) (uuid.UUID, error) {
	id, err := uuid.Parse(s)
	if err != nil {
		return uuid.Nil, fmt.Errorf("system_id: not a uuid: %q", s)
	}
	return id, nil
}

func parseDate(name, s string) (time.Time, error) {
	t, err := time.Parse(time.DateOnly, s)
	if err != nil {
		return t, fmt.Errorf("%s: want YYYY-MM-DD, got %q", name, s)
	}
	return t, nil
}

func parseRange(id, from, to string) (uuid.UUID, time.Time, time.Time, error) {
	sid, err := parseID(id)
	if err != nil {
		return sid, time.Time{}, time.Time{}, err
	}
	f, err := parseDate("from", from)
	if err != nil {
		return sid, f, time.Time{}, err
	}
	t, err := parseDate("to", to)
	return sid, f, t, err
}

// listSystems keeps only what identifies a system: the owners (emails) stay
// out.
func listSystems(body []byte) ([]byte, error) {
	var list []struct {
		System struct {
			ID           string  `json:"id"`
			Name         string  `json:"name"`
			Timezone     string  `json:"timezone"`
			PeakPowerKWp float64 `json:"peak_power_kwp"`
		} `json:"system"`
		InverterCount int `json:"inverter_count"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, err
	}
	type row struct {
		ID            string  `json:"id"`
		Name          string  `json:"name"`
		Timezone      string  `json:"timezone"`
		PeakPowerKWp  float64 `json:"peak_power_kwp"`
		InverterCount int     `json:"inverter_count"`
	}
	out := make([]row, len(list))
	for i, l := range list {
		out[i] = row{l.System.ID, l.System.Name, l.System.Timezone, l.System.PeakPowerKWp, l.InverterCount}
	}
	return json.Marshal(out)
}

func filterDays(body []byte, onlyFlagged bool, inverterID string) ([]byte, error) {
	var res struct {
		Timezone string            `json:"timezone"`
		From     string            `json:"from"`
		To       string            `json:"to"`
		Days     []json.RawMessage `json:"days"`
		Months   []json.RawMessage `json:"months"`
	}
	if err := json.Unmarshal(body, &res); err != nil {
		return nil, err
	}
	res.Days = slices.DeleteFunc(res.Days, func(raw json.RawMessage) bool {
		var d struct {
			InverterID string   `json:"inverter_id"`
			Flags      []string `json:"flags"`
		}
		_ = json.Unmarshal(raw, &d)
		return (onlyFlagged && len(d.Flags) == 0) || (inverterID != "" && d.InverterID != inverterID)
	})
	if inverterID != "" {
		res.Months = slices.DeleteFunc(res.Months, func(raw json.RawMessage) bool {
			var m struct {
				InverterID string `json:"inverter_id"`
			}
			_ = json.Unmarshal(raw, &m)
			return m.InverterID != inverterID
		})
	}
	return json.Marshal(res)
}
