package telemetry

import (
	"context"
	"sort"
	"time"

	"github.com/chrishrb/noonside/internal/platform/db"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// A day's energy comes from the inverter's daily counter (eday). Counters
// normally restart at 0 every day, but not all of them at midnight: some
// keep the previous day's total until they wake up in the morning (seen on
// a PAC7 behind a Solar-Log). Taking the day's maximum then books a dull day
// with the previous day's total. So the counter readings of a local day are
// read as segments split at resets, and a first segment that continues the
// previous day's counter only counts what it adds.

// counterCarryTolerance: a day whose first reading is at least this share of
// the previous day's last reading continues that counter.
const counterCarryTolerance = 0.99

// counterResetShare: a reading below this share of the one before is a reset
// (counters restart near 0; small dips are noise, not resets).
const counterResetShare = 0.5

// carryStartBeforeHour: a carried-over counter is only recognised when the
// day's readings start before this local hour (loggers record all night).
const carryStartBeforeHour = 3

// minCarryWh: below this a previous total is too small to tell a carried
// counter from a new day's first readings.
const minCarryWh = 50

// Counter is a day's energy from its eday counter.
type Counter struct {
	Wh float64
	// Carried: the day started with the previous day's counter.
	Carried bool
	// Reset: the counter restarted during the day.
	Reset bool
}

// CounterEnergy returns the energy of a local day from its eday readings in
// time order, given the previous local day's last reading (nil: unknown).
// Without a carry-over or reset the result is the day's maximum.
func CounterEnergy(prevLast *float64, edays []float64) Counter {
	var c Counter
	if len(edays) == 0 {
		return c
	}
	base := 0.0
	if prevLast != nil && *prevLast >= minCarryWh && edays[0] >= *prevLast*counterCarryTolerance {
		base, c.Carried = *prevLast, true
	}
	segMax := edays[0]
	for i := 1; i < len(edays); i++ {
		v := edays[i]
		if v < edays[i-1]*counterResetShare {
			c.Wh += max(segMax-base, 0)
			base, segMax, c.Reset = 0, v, true
			continue
		}
		segMax = max(segMax, v)
	}
	c.Wh += max(segMax-base, 0)
	return c
}

// integralTolerance: a counter result agrees with the power integral within
// this share (or integralToleranceWh).
const (
	integralTolerance   = 0.15
	integralToleranceWh = 200
)

// counterKey is an inverter and local day.
type counterKey struct {
	inv uuid.UUID
	day time.Time // local date as midnight UTC
}

// counterDay is CounterEnergy over a day's stored readings, with the power
// integral as independent evidence.
type counterDay struct {
	Counter
	integralWh float64
}

// trusted reports a carried-over counter whose result the power integral
// confirms: then the minute data knows the day's energy better than the
// device's own daily total (which is booked with the carried counter too).
func (c counterDay) trusted() bool {
	if !c.Carried {
		return false
	}
	diff := c.Wh - c.integralWh
	if diff < 0 {
		diff = -diff
	}
	return diff <= max(integralToleranceWh, integralTolerance*max(c.Wh, c.integralWh))
}

// storedCounterEnergy computes CounterEnergy and the power integral from the
// stored minute data for every inverter and local day in [from, to) (local
// midnights) with eday readings, using the day before from for the
// carry-over.
func (m *Module) storedCounterEnergy(ctx context.Context, ids []uuid.UUID, loc *time.Location, from, to time.Time) (map[counterKey]counterDay, error) {
	rows, err := m.db.Q(ctx).Query(ctx, `
		SELECT d.inverter_id, m.time, m.eday_wh::float8, m.pac_w::float8`+samplesFrom+`
		ORDER BY d.inverter_id, m.time`, ids, from.AddDate(0, 0, -1), to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	readings := map[counterKey][]float64{}
	firstAt := map[counterKey]time.Time{}
	integral := map[counterKey]float64{}
	type last struct {
		k   counterKey
		t   time.Time
		pac float64
	}
	prev := map[uuid.UUID]last{}
	for rows.Next() {
		var id uuid.UUID
		var t time.Time
		var eday, pac *float64
		if err := rows.Scan(&id, &t, &eday, &pac); err != nil {
			return nil, err
		}
		l := t.In(loc)
		k := counterKey{id, time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, time.UTC)}
		// Left Riemann sum like the debug view: each sample's power until
		// the next one, gaps capped at 15 minutes.
		if p, ok := prev[id]; ok {
			integral[p.k] += p.pac * min(t.Sub(p.t), 15*time.Minute).Hours()
		}
		pw := 0.0
		if pac != nil {
			pw = *pac
		}
		prev[id] = last{k, t, pw}
		if eday == nil {
			continue
		}
		if _, ok := firstAt[k]; !ok {
			firstAt[k] = l
		}
		readings[k] = append(readings[k], *eday)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	first := time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, time.UTC)
	out := map[counterKey]counterDay{}
	for k, rs := range readings {
		if k.day.Before(first) {
			continue
		}
		// Only a day whose readings start at night can continue yesterday's
		// counter; one starting later (a gap in the morning) may simply
		// have caught up with yesterday's total already.
		var prevLast *float64
		if p := readings[counterKey{k.inv, k.day.AddDate(0, 0, -1)}]; len(p) > 0 && firstAt[k].Hour() < carryStartBeforeHour {
			prevLast = &p[len(p)-1]
		}
		out[k] = counterDay{Counter: CounterEnergy(prevLast, rs), integralWh: integral[k]}
	}
	return out, nil
}

// DailyRepair is one day whose stored energy the minute data contradicts.
type DailyRepair struct {
	InverterID uuid.UUID
	Day        time.Time // local date as midnight UTC
	StoredWh   float64
	CounterWh  float64
}

// RepairDailyEnergy lowers the stored daily energy of the system's days in
// [from, to) (local midnights) to what the minute data's counter gives, where
// the counter was carried over, the power integral confirms the result (see
// counterDay.trusted) and the stored value is higher: days booked with the
// previous day's total. Manual
// corrections are left alone (they sit beside the device value). With apply
// false it only reports the days.
func (m *Module) RepairDailyEnergy(ctx context.Context, systemID uuid.UUID, loc *time.Location, from, to time.Time, apply bool) ([]DailyRepair, error) {
	ids, err := m.inverterIDs(ctx, systemID)
	if err != nil {
		return nil, err
	}
	var out []DailyRepair
	err = m.db.InTx(ctx, func(ctx context.Context) error {
		computed, err := m.storedCounterEnergy(ctx, ids, loc, from, to)
		if err != nil {
			return err
		}
		rows, err := m.db.Q(ctx).Query(ctx, `
			SELECT inverter_id, day, energy_wh FROM inverter_daily
			WHERE inverter_id = ANY($1) AND day >= $2 AND day < $3`, ids, pgDate(from), pgDate(to))
		stored, err := db.Collect(rows, err, func(r pgx.Row) (DailyRepair, error) {
			var d DailyRepair
			return d, r.Scan(&d.InverterID, &d.Day, &d.StoredWh)
		})
		if err != nil {
			return err
		}
		for _, d := range stored {
			c, ok := computed[counterKey{d.InverterID, d.Day}]
			// Only trusted days: a plain day's counter maximum is what
			// ingest stored, and a counter the power integral contradicts
			// is no better than the stored value.
			if !ok || !c.trusted() || c.Wh >= d.StoredWh-1 {
				continue
			}
			d.CounterWh = c.Wh
			out = append(out, d)
		}
		sort.Slice(out, func(i, j int) bool {
			if !out[i].Day.Equal(out[j].Day) {
				return out[i].Day.Before(out[j].Day)
			}
			return out[i].InverterID.String() < out[j].InverterID.String()
		})
		if !apply || len(out) == 0 {
			return nil
		}
		b := &pgx.Batch{}
		for _, d := range out {
			b.Queue(`UPDATE inverter_daily SET energy_wh = $3 WHERE inverter_id = $1 AND day = $2`,
				d.InverterID, pgDate(d.Day), d.CounterWh)
		}
		return db.MapErr(m.db.Q(ctx).SendBatch(ctx, b).Close())
	})
	return out, err
}

type timedEday struct {
	t  time.Time
	wh float64
}

// counterDailyEnergy sets the energy of the ingested days from their eday
// counter: from all stored readings of the day (so a batch that only holds
// the night's carried-over readings counts nothing), or from the batch's
// readings for days before the minute data retention, which are not stored.
func (m *Module) counterDailyEnergy(ctx context.Context, loc *time.Location, days map[counterKey]*DailyEnergy, batch map[counterKey][]timedEday) error {
	if len(batch) == 0 {
		return nil
	}
	var ids []uuid.UUID
	seen := map[uuid.UUID]bool{}
	var first, last time.Time
	for k := range batch {
		if !seen[k.inv] {
			seen[k.inv] = true
			ids = append(ids, k.inv)
		}
		if first.IsZero() || k.day.Before(first) {
			first = k.day
		}
		if k.day.After(last) {
			last = k.day
		}
	}
	local := func(d time.Time) time.Time { return time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, loc) }
	stored, err := m.storedCounterEnergy(ctx, ids, loc, local(first), local(last).AddDate(0, 0, 1))
	if err != nil {
		return err
	}
	for k, rs := range batch {
		d := days[k]
		if c, ok := stored[k]; ok {
			// A trusted carry-over replaces the stored value: it may hold
			// the carried total from before or from the device's own
			// daily file.
			d.EnergyWh, d.Exact = c.Wh, c.trusted()
			continue
		}
		sort.Slice(rs, func(i, j int) bool { return rs[i].t.Before(rs[j].t) })
		vals := make([]float64, len(rs))
		for i, r := range rs {
			vals[i] = r.wh
		}
		d.EnergyWh = CounterEnergy(nil, vals).Wh
	}
	return nil
}

// capDailyByCounter lowers device daily totals (e.g. Solar-Log's days.js)
// to the minute data's counter on trusted carry-over days: the device books
// those with the carried total as well.
func (m *Module) capDailyByCounter(ctx context.Context, loc *time.Location, cutoff *time.Time, days []DailyEnergy) error {
	var ids []uuid.UUID
	seen := map[uuid.UUID]bool{}
	var first, last time.Time
	for _, d := range days {
		// Days before the minute data retention have no readings.
		if cutoff != nil && d.Day.Before(time.Date(cutoff.Year(), cutoff.Month(), cutoff.Day(), 0, 0, 0, 0, time.UTC)) {
			continue
		}
		if !seen[d.InverterID] {
			seen[d.InverterID] = true
			ids = append(ids, d.InverterID)
		}
		if first.IsZero() || d.Day.Before(first) {
			first = d.Day
		}
		if d.Day.After(last) {
			last = d.Day
		}
	}
	if len(ids) == 0 {
		return nil
	}
	local := func(d time.Time) time.Time { return time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, loc) }
	stored, err := m.storedCounterEnergy(ctx, ids, loc, local(first), local(last).AddDate(0, 0, 1))
	if err != nil {
		return err
	}
	for i := range days {
		if c, ok := stored[counterKey{days[i].InverterID, days[i].Day}]; ok && c.trusted() && days[i].EnergyWh > c.Wh {
			days[i].EnergyWh = c.Wh
		}
	}
	return nil
}
