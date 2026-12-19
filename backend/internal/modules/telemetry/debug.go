package telemetry

import (
	"context"
	"encoding/json"
	"time"

	"github.com/chrishrb/noonside/internal/platform/db"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// MaxWhPerKWpDay is the plausibility bound for a day's energy per kWp.
const MaxWhPerKWpDay = maxWhPerKWpDay

// DebugDay puts what is stored about one inverter and local day side by
// side, for diagnosing wrong values: the daily energy as imported, its
// manual correction, what the minute data says and what ingest rejected.
type DebugDay struct {
	InverterID uuid.UUID
	Day        time.Time // local date, as midnight UTC
	// HasDaily is false when inverter_daily has no row for the day.
	HasDaily       bool
	EnergyWh       float64
	ManualEnergyWh *float64
	PacMaxW        *float64
	// Minute data (measurement_days), regrouped to the local day.
	MinuteSamples    int
	MinuteEdayMaxWh  *float64
	MinuteIntegralWh *float64 // ∫ pac dt, gaps capped at 15 min
	MinuteFirst      *time.Time
	MinuteLast       *time.Time
	Rejections       []DebugRejection
}

type DebugRejection struct {
	Reason string         `json:"reason"`
	Count  int            `json:"count"`
	Sample map[string]any `json:"sample"`
}

// DebugDays returns a DebugDay for every inverter and local day in
// [from, to) (local midnights) that has daily energy, minute data or
// rejections. Read-only; for the superadmin debug API.
func (m *Module) DebugDays(ctx context.Context, systemID uuid.UUID, loc *time.Location, from, to time.Time) ([]DebugDay, error) {
	ids, err := m.inverterIDs(ctx, systemID)
	if err != nil {
		return nil, err
	}
	rows, err := m.db.Q(ctx).Query(ctx, `
		WITH daily AS (
			SELECT inverter_id, day, energy_wh, manual_energy_wh, pac_max_w
			FROM inverter_daily
			WHERE inverter_id = ANY($1) AND day >= $4 AND day < $5
		), mins AS (
			SELECT inverter_id, day, count(*)::int AS n, max(eday_wh)::float8 AS eday_max,
				min(time) AS first, max(time) AS last,
				(sum(COALESCE(pac_w, 0) * LEAST(COALESCE(extract(epoch FROM next - time), 0), 900)) / 3600)::float8 AS integral
			FROM (
				SELECT d.inverter_id, (m.time AT TIME ZONE $6)::date AS day, m.time, m.pac_w, m.eday_wh,
					lead(m.time) OVER (PARTITION BY d.inverter_id ORDER BY m.time) AS next`+samplesFrom+`
			) s
			GROUP BY inverter_id, day
		), rej AS (
			SELECT inverter_id, day,
				jsonb_agg(jsonb_build_object('reason', reason, 'count', count, 'sample', sample) ORDER BY reason) AS r
			FROM ingest_rejections
			WHERE system_id = $7 AND inverter_id = ANY($1) AND day >= $4 AND day < $5
			GROUP BY inverter_id, day
		), keys AS (
			SELECT inverter_id, day FROM daily
			UNION SELECT inverter_id, day FROM mins
			UNION SELECT inverter_id, day FROM rej
		)
		SELECT k.inverter_id, k.day, daily.day IS NOT NULL, COALESCE(daily.energy_wh, 0),
			daily.manual_energy_wh, daily.pac_max_w,
			COALESCE(mins.n, 0), mins.eday_max, mins.integral, mins.first, mins.last, rej.r
		FROM keys k
		LEFT JOIN daily USING (inverter_id, day)
		LEFT JOIN mins USING (inverter_id, day)
		LEFT JOIN rej USING (inverter_id, day)
		ORDER BY k.day, array_position($1, k.inverter_id)`,
		ids, from, to, pgDate(from), pgDate(to), loc.String(), systemID)
	return db.Collect(rows, err, func(r pgx.Row) (DebugDay, error) {
		var d DebugDay
		var rej []byte
		if err := r.Scan(&d.InverterID, &d.Day, &d.HasDaily, &d.EnergyWh, &d.ManualEnergyWh, &d.PacMaxW,
			&d.MinuteSamples, &d.MinuteEdayMaxWh, &d.MinuteIntegralWh, &d.MinuteFirst, &d.MinuteLast, &rej); err != nil {
			return d, err
		}
		if len(rej) > 0 {
			if err := json.Unmarshal(rej, &d.Rejections); err != nil {
				return d, err
			}
		}
		return d, nil
	})
}

// ListIngestRejectionsIn returns the system's rejections on local days in
// [from, to).
func (m *Module) ListIngestRejectionsIn(ctx context.Context, systemID uuid.UUID, from, to time.Time) ([]IngestRejection, error) {
	rows, err := m.db.Q(ctx).Query(ctx, `
		SELECT system_id, inverter_id, day, reason, count, sample FROM ingest_rejections
		WHERE system_id = $1 AND day >= $2 AND day < $3 ORDER BY day, inverter_id, reason`,
		systemID, pgDate(from), pgDate(to))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (IngestRejection, error) {
		var x IngestRejection
		err := r.Scan(&x.SystemID, &x.InverterID, &x.Day, &x.Reason, &x.Count, &x.Sample)
		return x, err
	})
}
