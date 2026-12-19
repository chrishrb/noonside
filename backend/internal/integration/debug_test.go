//go:build integration

package integration

import (
	"testing"
	"time"

	"github.com/chrishrb/noonside/internal/platform/auth"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDebugEndpoints(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	superEmail := uniq("debug-super")
	e.createUser(superEmail, "debug-password-1", true)
	super := e.login(superEmail, "debug-password-1")
	ownerEmail := uniq("debug-owner")
	ownerID := e.createUser(ownerEmail, "debug-password-1", false)
	owner := e.login(ownerEmail, "debug-password-1")

	sid := e.systemOwnedBy(ownerID, "Debug PV")
	require.NoError(t, e.Systems.UpsertMember(ctx, uuid.MustParse(sid), ownerID, auth.RoleOwner))
	owner.do("PATCH", "/systems/"+sid, obj{
		"timezone": "Europe/Berlin", "location": "", "minute_retention_years": 1,
	}, 200, nil)
	var inv obj
	owner.do("POST", "/systems/"+sid+"/inverters", obj{"external_ref": "1", "name": "WR 1", "peak_power_kwp": 5}, 201, &inv)
	invID := inv["id"].(string)

	loc, err := time.LoadLocation("Europe/Berlin")
	require.NoError(t, err)
	now := time.Now().In(loc)
	day1 := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc).AddDate(0, 0, -3)
	day2, day3 := day1.AddDate(0, 0, -1), day1.AddDate(0, 0, -2)
	date := func(t time.Time) string { return t.Format(time.DateOnly) }

	var key obj
	owner.do("POST", "/systems/"+sid+"/api-keys", obj{"name": "gw", "scopes": []string{"data:ingest"}}, 201, &key)
	device := &client{e: e, http: e.anon().http, apiKey: key["key"].(string)}

	// day1: 2 h of minute data at 1 kW (eday up to 2 kWh), then a daily
	// value of 5 kWh, which ingest keeps as the larger one.
	var ms []obj
	for i := 0; i <= 24; i++ {
		at := day1.Add(10*time.Hour + time.Duration(i)*5*time.Minute)
		ms = append(ms, obj{"inverter": "1", "time": at.Format(time.RFC3339), "pac_w": 1000, "eday_wh": float64(i) * 2000 / 24})
	}
	device.do("POST", "/systems/"+sid+"/ingest/measurements", obj{"measurements": ms}, 200, nil)
	device.do("POST", "/systems/"+sid+"/ingest/daily", obj{"days": []obj{
		{"inverter": "1", "date": date(day1), "energy_wh": 5000},
		{"inverter": "1", "date": date(day2), "energy_wh": 100000}, // above 12 kWh/kWp: rejected
	}}, 200, nil)
	// day3: a manual value only.
	owner.do("PUT", "/systems/"+sid+"/days/"+date(day3)+"/energy", obj{"inverters": []obj{{"inverter_id": invID, "energy_kwh": 3}}}, 200, nil)

	base := "/admin/debug/systems/" + sid
	q := "?from=" + date(day3) + "&to=" + date(day1)
	for _, path := range []string{base, base + "/days" + q, base + "/events" + q} {
		owner.do("GET", path, nil, 403, nil)
	}
	super.do("GET", base+"/days?from="+date(day1)+"&to="+date(day3), nil, 400, nil)
	super.do("GET", base+"/days?from="+date(day1.AddDate(-2, 0, 0))+"&to="+date(day1), nil, 400, nil)

	var sys obj
	super.do("GET", base, nil, 200, &sys)
	assert.Equal(t, "Europe/Berlin", sys["system"].(obj)["timezone"])
	assert.NotContains(t, sys["system"].(obj), "location")
	assert.NotContains(t, sys, "members")
	invs := sys["inverters"].([]any)
	require.Len(t, invs, 1)
	assert.Equal(t, "1", invs[0].(obj)["external_ref"])
	for _, ds := range sys["data_sources"].([]any) {
		assert.NotContains(t, ds.(obj), "config")
	}

	var days obj
	super.do("GET", base+"/days"+q, nil, 200, &days)
	byDay := map[string]obj{}
	for _, d := range days["days"].([]any) {
		byDay[d.(obj)["day"].(string)] = d.(obj)
	}
	require.Len(t, byDay, 3)

	d1 := byDay[date(day1)]
	assert.InDelta(t, 5000, d1["energy_wh"], 1e-6)
	assert.InDelta(t, 5000, d1["effective_wh"], 1e-6)
	assert.InDelta(t, 2000, d1["minute_eday_max_wh"], 1e-3)
	assert.InDelta(t, 2000, d1["minute_integral_wh"], 1) // 24 intervals of 5 min at 1 kW
	assert.EqualValues(t, 25, d1["minute_samples"])
	assert.Contains(t, d1["flags"], "device_gt_minute")
	assert.NotContains(t, d1["flags"], "integral_mismatch")

	d2 := byDay[date(day2)]
	assert.NotContains(t, d2, "energy_wh")
	assert.Contains(t, d2["flags"], "rejected")
	assert.Contains(t, d2["flags"], "no_daily")
	require.Len(t, d2["rejections"], 1)
	assert.Equal(t, "daily_above_limit", d2["rejections"].([]any)[0].(obj)["reason"])

	d3 := byDay[date(day3)]
	assert.InDelta(t, 3000, d3["manual_energy_wh"], 1e-6)
	assert.InDelta(t, 3000, d3["effective_wh"], 1e-6)
	assert.Contains(t, d3["flags"], "manual")

	// The months are what the overview's year view shows.
	var ov obj
	owner.do("GET", "/systems/"+sid+"/overview?period=year&date="+date(day1), nil, 200, &ov)
	perMonth := map[string]float64{}
	for _, m := range days["months"].([]any) {
		perMonth[m.(obj)["month"].(string)[:7]] += m.(obj)["energy_wh"].(float64) / 1000
	}
	for _, t0 := range []time.Time{day1, day3} {
		assert.InDelta(t, ov["total"].([]any)[int(t0.Month())-1], perMonth[t0.Format("2006-01")], 0.01)
	}

	var ev obj
	super.do("GET", base+"/events"+q, nil, 200, &ev)
	rej := ev["rejections"].([]any)
	require.Len(t, rej, 1)
	assert.Equal(t, date(day2), rej[0].(obj)["day"])
}
