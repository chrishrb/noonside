package analyticsapi

import (
	"context"
	"encoding/json"
	"math"
	"slices"
	"sort"
	"time"

	"github.com/chrishrb/noonside/internal/modules/alerting"
	"github.com/chrishrb/noonside/internal/modules/systems"
	"github.com/chrishrb/noonside/internal/modules/telemetry"
	"github.com/chrishrb/noonside/internal/platform/httpapi"
	"github.com/chrishrb/noonside/internal/platform/httpapi/generated"
	"github.com/go-faster/jx"
	"github.com/google/uuid"
)

// Superadmin debug views: read-only, for diagnosing wrong values. They show
// what is stored next to what the overview makes of it and leave out
// members, the address and data source credentials.

// debugMaxDays bounds a debug range.
const debugMaxDays = 400

func (h *Handler) GetDebugSystem(ctx context.Context, params generated.GetDebugSystemParams) (*generated.DebugSystem, error) {
	if _, err := httpapi.RequireSuperadmin(ctx); err != nil {
		return nil, err
	}
	sys, err := h.systems.GetSystem(ctx, params.SystemId)
	if err != nil {
		return nil, err
	}
	invs, err := h.systems.ListInverters(ctx, sys.ID)
	if err != nil {
		return nil, err
	}
	first, err := h.telemetry.FirstDataDay(ctx, sys.ID)
	if err != nil {
		return nil, err
	}
	dss, err := h.sources.ListDataSources(ctx, sys.ID)
	if err != nil {
		return nil, err
	}
	alerts, err := h.alerting.ListAlerts(ctx, sys.ID, alerting.AlertFilter{OpenOnly: true, Limit: 100})
	if err != nil {
		return nil, err
	}

	info := generated.DebugSystemInfo{
		ID: sys.ID, Name: sys.Name, Timezone: sys.Timezone, PeakPowerKwp: sys.PeakPowerKWp,
		CommissionedAt:       httpapi.OptDate(sys.CommissionedAt),
		FirstDataDay:         httpapi.OptDate(first),
		MinuteRetentionYears: httpapi.OptInt(sys.MinuteRetentionYears),
		MinuteCutoff:         httpapi.OptDate(sys.MinuteCutoff(h.now())),
		Planes:               make([]generated.DebugPlane, len(sys.Planes)),
	}
	for i, p := range sys.Planes {
		info.Planes[i] = generated.DebugPlane{ID: p.ID, Name: p.Name, Kwp: p.KWp, TiltDeg: p.TiltDeg, AzimuthDeg: p.AzimuthDeg}
	}
	out := &generated.DebugSystem{
		System:      info,
		Inverters:   make([]generated.DebugInverter, len(invs)),
		DataSources: make([]generated.DebugDataSource, len(dss)),
		OpenAlerts:  make([]generated.DebugAlert, len(alerts)),
	}
	for i, inv := range invs {
		out.Inverters[i] = generated.DebugInverter{
			ID: inv.ID, Name: inv.Name, ExternalRef: inv.ExternalRef, Model: inv.Model,
			PeakPowerKwp: inv.PeakPowerKWp, MaxAcPowerW: httpapi.OptFloat(inv.MaxACPowerW),
			PlaneID: httpapi.OptUUID(inv.PlaneID), SortOrder: inv.SortOrder,
		}
	}
	for i, ds := range dss {
		// Never the config: it holds hosts, user names and sealed secrets.
		out.DataSources[i] = generated.DebugDataSource{
			ID: ds.ID, Kind: ds.Kind, Name: ds.Name, Enabled: ds.Enabled,
			PollIntervalS: int(ds.PollInterval / time.Second),
			LastRunAt:     httpapi.OptTime(ds.LastRunAt), LastSuccessAt: httpapi.OptTime(ds.LastSuccessAt),
			LastError: ds.LastError, State: generated.DebugDataSourceState(rawObject(ds.State)),
			UploadAt: httpapi.OptTime(ds.UploadAt), ImportedUploadAt: httpapi.OptTime(ds.ImportedUploadAt),
		}
	}
	for i, a := range alerts {
		out.OpenAlerts[i] = generated.DebugAlert{
			Kind: a.Kind, SubjectKey: a.SubjectKey, OpenedAt: a.OpenedAt, LastSeenAt: a.LastSeenAt,
			Details: generated.DebugAlertDetails(rawMap(a.Details)),
		}
	}
	return out, nil
}

func (h *Handler) GetDebugDays(ctx context.Context, params generated.GetDebugDaysParams) (*generated.DebugDays, error) {
	if _, err := httpapi.RequireSuperadmin(ctx); err != nil {
		return nil, err
	}
	sys, err := h.systems.GetSystem(ctx, params.SystemId)
	if err != nil {
		return nil, err
	}
	loc := sys.Loc()
	from, to, err := debugRange(params.From, params.To, loc)
	if err != nil {
		return nil, err
	}
	invs, err := h.systems.ListInverters(ctx, sys.ID)
	if err != nil {
		return nil, err
	}
	rows, err := h.telemetry.DebugDays(ctx, sys.ID, loc, from, to)
	if err != nil {
		return nil, err
	}
	months, err := h.telemetry.Energy(ctx, sys.ID, "month", from, to)
	if err != nil {
		return nil, err
	}
	first, err := h.telemetry.FirstDataDay(ctx, sys.ID)
	if err != nil {
		return nil, err
	}

	days := debugDays(sys, invs, rows, from, to, first, dateOf(h.now(), loc))
	out := &generated.DebugDays{
		Timezone: sys.Timezone, From: params.From, To: params.To,
		Days: days, Months: make([]generated.DebugMonth, len(months)),
	}
	for i, b := range months {
		out.Months[i] = generated.DebugMonth{Month: b.Start, InverterID: b.InverterID, EnergyWh: b.EnergyWh, Corrected: b.Corrected}
	}
	return out, nil
}

func (h *Handler) GetDebugEvents(ctx context.Context, params generated.GetDebugEventsParams) (*generated.DebugEvents, error) {
	if _, err := httpapi.RequireSuperadmin(ctx); err != nil {
		return nil, err
	}
	sys, err := h.systems.GetSystem(ctx, params.SystemId)
	if err != nil {
		return nil, err
	}
	from, to, err := debugRange(params.From, params.To, sys.Loc())
	if err != nil {
		return nil, err
	}
	events, err := h.telemetry.ListEvents(ctx, sys.ID, telemetry.EventFilter{From: &from, To: &to, Limit: 1000})
	if err != nil {
		return nil, err
	}
	rejections, err := h.telemetry.ListIngestRejectionsIn(ctx, sys.ID, from, to)
	if err != nil {
		return nil, err
	}
	out := &generated.DebugEvents{
		Events:     make([]generated.DebugEvent, len(events)),
		Rejections: make([]generated.DebugDayRejection, len(rejections)),
	}
	for i, e := range events {
		out.Events[i] = generated.DebugEvent{
			InverterID: e.InverterID, StartedAt: e.StartedAt, EndedAt: httpapi.OptTime(e.EndedAt),
			StatusCode: httpapi.OptInt(e.StatusCode), StatusText: e.StatusText,
			ErrorCode: httpapi.OptInt(e.ErrorCode), ErrorText: e.ErrorText,
			PowerLimitPct: httpapi.OptInt(e.PowerLimitPct),
		}
	}
	for i, r := range rejections {
		out.Rejections[i] = generated.DebugDayRejection{
			InverterID: r.InverterID, Day: r.Day, Reason: r.Reason, Count: r.Count,
			Sample: generated.DebugDayRejectionSample(rawMap(r.Sample)),
		}
	}
	return out, nil
}

// debugRange turns the inclusive local days [from, to] into local midnights
// [from, to+1).
func debugRange(from, to time.Time, loc *time.Location) (time.Time, time.Time, error) {
	f := time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, loc)
	t := time.Date(to.Year(), to.Month(), to.Day(), 0, 0, 0, 0, loc).AddDate(0, 0, 1)
	if !t.After(f) {
		return f, t, httpapi.BadRequest("to must not be before from")
	}
	if t.Sub(f) > (debugMaxDays+1)*24*time.Hour {
		return f, t, httpapi.BadRequest("at most 400 days")
	}
	return f, t, nil
}

// debugDays converts the stored rows, flags suspicious ones and adds a
// no_data row for every inverter and past day without anything stored.
func debugDays(sys *systems.System, invs []systems.Inverter, rows []telemetry.DebugDay, from, to time.Time, first *time.Time, today time.Time) []generated.DebugDay {
	order := map[uuid.UUID]int{}
	capWh := map[uuid.UUID]float64{}
	for i, inv := range invs {
		order[inv.ID] = i
		kwp := inv.PeakPowerKWp
		if kwp <= 0 {
			kwp = sys.PeakPowerKWp
		}
		capWh[inv.ID] = kwp * telemetry.MaxWhPerKWpDay
	}

	// The median day per inverter, over days with energy.
	values := map[uuid.UUID][]float64{}
	for _, r := range rows {
		if v := effective(r); r.HasDaily && v > 0 {
			values[r.InverterID] = append(values[r.InverterID], v)
		}
	}
	median := map[uuid.UUID]float64{}
	for id, vs := range values {
		sort.Float64s(vs)
		median[id] = vs[len(vs)/2]
	}

	seen := map[uuid.UUID]map[string]bool{}
	out := make([]generated.DebugDay, 0, len(rows))
	for _, r := range rows {
		if seen[r.InverterID] == nil {
			seen[r.InverterID] = map[string]bool{}
		}
		seen[r.InverterID][r.Day.Format(time.DateOnly)] = true
		d := generated.DebugDay{
			InverterID: r.InverterID, Day: r.Day,
			ManualEnergyWh: httpapi.OptFloat(r.ManualEnergyWh), PacMaxW: httpapi.OptFloat(r.PacMaxW),
			MinuteSamples: r.MinuteSamples, MinuteEdayMaxWh: httpapi.OptFloat(r.MinuteEdayMaxWh),
			MinuteIntegralWh: httpapi.OptFloat(roundPtr(r.MinuteIntegralWh)),
			MinuteFirst:      httpapi.OptTime(r.MinuteFirst), MinuteLast: httpapi.OptTime(r.MinuteLast),
			Rejections: make([]generated.DebugRejection, len(r.Rejections)), Flags: []string{},
		}
		for i, x := range r.Rejections {
			d.Rejections[i] = generated.DebugRejection{Reason: x.Reason, Count: x.Count, Sample: generated.DebugRejectionSample(rawMap(x.Sample))}
		}
		d.Flags = dayFlags(r, capWh[r.InverterID], median[r.InverterID])
		if r.HasDaily {
			d.EnergyWh = generated.NewOptFloat64(r.EnergyWh)
			d.EffectiveWh = generated.NewOptFloat64(effective(r))
		}
		out = append(out, d)
	}

	start := from
	if first != nil {
		f := time.Date(first.Year(), first.Month(), first.Day(), 0, 0, 0, 0, from.Location())
		if f.After(start) {
			start = f
		}
	}
	end := minTime(to, today) // today is not over yet
	for day := start; day.Before(end); day = day.AddDate(0, 0, 1) {
		key := day.Format(time.DateOnly)
		utcDay := time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, time.UTC)
		for _, inv := range invs {
			if !seen[inv.ID][key] {
				out = append(out, generated.DebugDay{
					InverterID: inv.ID, Day: utcDay,
					Rejections: []generated.DebugRejection{}, Flags: []string{"no_data"},
				})
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].Day.Equal(out[j].Day) {
			return out[i].Day.Before(out[j].Day)
		}
		return order[out[i].InverterID] < order[out[j].InverterID]
	})
	return out
}

func effective(r telemetry.DebugDay) float64 {
	if r.ManualEnergyWh != nil {
		return *r.ManualEnergyWh
	}
	return r.EnergyWh
}

// dayFlags marks what looks wrong about a day; see DebugDay.flags in api.yaml.
func dayFlags(r telemetry.DebugDay, capWh, median float64) []string {
	flags := []string{}
	if !r.HasDaily {
		flags = append(flags, "no_daily")
	}
	if r.ManualEnergyWh != nil {
		flags = append(flags, "manual")
	}
	if r.HasDaily && r.MinuteEdayMaxWh != nil {
		dev, minute := r.EnergyWh, *r.MinuteEdayMaxWh
		switch {
		case dev > minute*1.05 && dev-minute > 50:
			flags = append(flags, "device_gt_minute")
		case minute > dev*1.05 && minute-dev > 50:
			flags = append(flags, "minute_gt_device")
		}
	}
	if r.MinuteEdayMaxWh != nil && r.MinuteIntegralWh != nil {
		e, in := *r.MinuteEdayMaxWh, *r.MinuteIntegralWh
		if math.Abs(e-in) > 0.15*math.Max(e, in) && math.Abs(e-in) > 100 {
			flags = append(flags, "integral_mismatch")
		}
	}
	v := effective(r)
	if r.HasDaily && capWh > 0 && v > capWh {
		flags = append(flags, "above_kwp_cap")
	}
	if r.HasDaily && median > 0 && v > 3*median {
		flags = append(flags, "outlier")
	}
	if len(r.Rejections) > 0 {
		flags = append(flags, "rejected")
	}
	return slices.Clip(flags)
}

func roundPtr(v *float64) *float64 {
	if v == nil {
		return nil
	}
	r := round(*v, 1)
	return &r
}

// rawObject turns a JSON object into raw values (nil or invalid: empty).
func rawObject(b []byte) map[string]jx.Raw {
	out := map[string]jx.Raw{}
	var m map[string]json.RawMessage
	if json.Unmarshal(b, &m) == nil {
		for k, v := range m {
			out[k] = jx.Raw(v)
		}
	}
	return out
}

func rawMap(m map[string]any) map[string]jx.Raw {
	out := map[string]jx.Raw{}
	for k, v := range m {
		if b, err := json.Marshal(v); err == nil {
			out[k] = jx.Raw(b)
		}
	}
	return out
}
