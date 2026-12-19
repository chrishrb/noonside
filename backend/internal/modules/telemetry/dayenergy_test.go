package telemetry

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestCounterEnergy(t *testing.T) {
	p := func(v float64) *float64 { return &v }
	for _, tc := range []struct {
		name  string
		prev  *float64
		edays []float64
		want  float64
		odd   bool
	}{
		{"empty", nil, nil, 0, false},
		{"plain day: the maximum", p(22618), []float64{0, 0, 120, 1800, 3600, 3650, 3650}, 3650, false},
		{"plain day without yesterday", nil, []float64{0, 500, 3650}, 3650, false},
		{"data gap in the morning", p(3000), []float64{0, 3500, 9000}, 9000, false},
		// WR 6 on 22 Jan 2026: yesterday's total (+1 Wh) until it wakes up.
		{"carried over, reset in the morning", p(22618), []float64{22619, 22619, 22619, 0, 40, 1800, 3653}, 3654, true},
		{"carried over, no production", p(22618), []float64{22619, 22619, 22619}, 1, true},
		{"carried over, never reset", p(10000), []float64{10000, 10500, 13000}, 3000, true},
		{"reset in the evening", nil, []float64{0, 2000, 8000, 8000, 0, 0}, 8000, true},
		{"small dip is noise", p(100), []float64{0, 5000, 4990, 6000}, 6000, false},
		{"tiny previous total is no carry", p(20), []float64{30, 500}, 500, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wh, odd := CounterEnergy(tc.prev, tc.edays)
			assert.InDelta(t, tc.want, wh, 1e-9)
			assert.Equal(t, tc.odd, odd)
		})
	}
}
