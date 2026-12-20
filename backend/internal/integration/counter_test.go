//go:build integration

package integration

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An inverter that keeps yesterday's eday counter until it wakes up (WR 6 of
// a Solar-Log system): a dull day must not be booked with yesterday's total,
// also when the night's readings arrive in a batch of their own.
func TestCarriedOverCounter(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	ownerEmail := uniq("counter-owner")
	ownerID := e.createUser(ownerEmail, "counter-password-1", false)
	owner := e.login(ownerEmail, "counter-password-1")
	sid := e.systemOwnedBy(ownerID, "Counter PV")
	owner.do("PATCH", "/systems/"+sid, obj{"timezone": "Europe/Berlin", "location": "", "minute_retention_years": 1}, 200, nil)
	var inv obj
	owner.do("POST", "/systems/"+sid+"/inverters", obj{"external_ref": "6", "name": "WR 6", "peak_power_kwp": 7.8}, 201, &inv)
	invID := uuid.MustParse(inv["id"].(string))
	var key obj
	owner.do("POST", "/systems/"+sid+"/api-keys", obj{"name": "gw", "scopes": []string{"data:ingest"}}, 201, &key)
	device := &client{e: e, http: e.anon().http, apiKey: key["key"].(string)}

	loc, err := time.LoadLocation("Europe/Berlin")
	require.NoError(t, err)
	now := time.Now().In(loc)
	dayA := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc).AddDate(0, 0, -5)
	dayB := dayA.AddDate(0, 0, 1)

	// samples returns the 5-minute readings of a day from..to (minutes after
	// midnight) with eday(minute), producing pacW between 08:00 and 16:00.
	samples := func(day time.Time, from, to int, pacW float64, eday func(min int) float64) []obj {
		var out []obj
		for min := from; min <= to; min += 5 {
			pac := 0.0
			if min >= 8*60 && min < 16*60 {
				pac = pacW
			}
			out = append(out, obj{"inverter": "6", "time": day.Add(time.Duration(min) * time.Minute).Format(time.RFC3339),
				"pac_w": pac, "eday_wh": eday(min)})
		}
		return out
	}
	// The counter rises by step Wh per 5 minutes between 08:00 and 16:00.
	ramp := func(start, step float64) func(int) float64 {
		return func(min int) float64 {
			switch {
			case min < 8*60:
				return start
			case min > 16*60:
				return start + step*96
			}
			return start + step*float64(min-8*60)/5
		}
	}
	push := func(ms []obj) {
		device.do("POST", "/systems/"+sid+"/ingest/measurements", obj{"measurements": ms}, 200, nil)
	}
	stored := func(day time.Time) float64 {
		var wh float64
		require.NoError(t, e.db.Pool().QueryRow(ctx, `SELECT energy_wh FROM inverter_daily WHERE inverter_id = $1 AND day = $2`,
			invID, day.Format(time.DateOnly)).Scan(&wh))
		return wh
	}

	// Day A: a normal sunny day, 0 → 19,200 Wh.
	push(samples(dayA, 5, 23*60+55, 2400, ramp(0, 200)))
	assert.InDelta(t, 19200, stored(dayA), 1e-6)

	// Day B: yesterday's total + 1 Wh until 08:00, then a reset and 960 Wh.
	dull := func(min int) float64 {
		if min < 8*60 {
			return 19201
		}
		return ramp(0, 10)(min)
	}
	push(samples(dayB, 5, 6*60, 120, dull)) // the night's upload alone
	assert.InDelta(t, 1, stored(dayB), 1e-6)
	push(samples(dayB, 6*60+5, 23*60+55, 120, dull))
	assert.InDelta(t, 961, stored(dayB), 1e-6)

	// The device's own daily total carries the counter too (Solar-Log's
	// days.js): on a day the minute data explains, it can't raise it.
	device.do("POST", "/systems/"+sid+"/ingest/daily", obj{"days": []obj{
		{"inverter": "6", "date": date(dayB), "energy_wh": 19201},
		{"inverter": "6", "date": date(dayA), "energy_wh": 19300},
	}}, 200, nil)
	assert.InDelta(t, 961, stored(dayB), 1e-6)
	assert.InDelta(t, 19300, stored(dayA), 1e-6) // plain days keep the larger value

	// Day C: carried over, but the power says much more than the counter
	// (a counter that misbehaves otherwise): nothing is trusted, the larger
	// value stays and the repair leaves it.
	dayC := dayB.AddDate(0, 0, 1)
	push(samples(dayC, 5, 23*60+55, 2400, func(min int) float64 {
		if min < 8*60 {
			return 961
		}
		return ramp(0, 10)(min)
	}))
	device.do("POST", "/systems/"+sid+"/ingest/daily", obj{"days": []obj{{"inverter": "6", "date": date(dayC), "energy_wh": 5000}}}, 200, nil)
	assert.InDelta(t, 5000, stored(dayC), 1e-6)

	// Repair: a day stored before the fix (the larger value wins on ingest).
	_, err = e.db.Pool().Exec(ctx, `UPDATE inverter_daily SET energy_wh = 19201 WHERE inverter_id = $1 AND day = $2`, invID, date(dayB))
	require.NoError(t, err)
	sysID := uuid.MustParse(sid)
	from, to := dayA.AddDate(0, 0, -1), dayC.AddDate(0, 0, 1)
	days, err := e.Telemetry.RepairDailyEnergy(ctx, sysID, loc, from, to, false)
	require.NoError(t, err)
	require.Len(t, days, 1)
	assert.Equal(t, date(dayB), days[0].Day.Format(time.DateOnly))
	assert.InDelta(t, 19201, days[0].StoredWh, 1e-6)
	assert.InDelta(t, 961, days[0].CounterWh, 1e-6)
	assert.InDelta(t, 19201, stored(dayB), 1e-6) // dry run

	_, err = e.Telemetry.RepairDailyEnergy(ctx, sysID, loc, from, to, true)
	require.NoError(t, err)
	assert.InDelta(t, 961, stored(dayB), 1e-6)
	assert.InDelta(t, 19300, stored(dayA), 1e-6) // normal days stay
	assert.InDelta(t, 5000, stored(dayC), 1e-6)  // untrusted days stay
	days, err = e.Telemetry.RepairDailyEnergy(ctx, sysID, loc, from, to, false)
	require.NoError(t, err)
	assert.Empty(t, days)

	// The debug view no longer flags the day.
	superEmail := uniq("counter-super")
	e.createUser(superEmail, "counter-password-1", true)
	var dbg obj
	e.login(superEmail, "counter-password-1").do("GET", "/admin/debug/systems/"+sid+"/days?from="+date(dayB)+"&to="+date(dayB), nil, 200, &dbg)
	d := dbg["days"].([]any)[0].(obj)
	assert.InDelta(t, 961, d["energy_wh"], 1e-6)
}

func date(t time.Time) string { return t.Format(time.DateOnly) }
