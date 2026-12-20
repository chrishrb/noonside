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
		want  Counter
	}{
		{"empty", nil, nil, Counter{}},
		{"plain day: the maximum", p(22618), []float64{0, 0, 120, 1800, 3600, 3650, 3650}, Counter{Wh: 3650}},
		{"plain day without yesterday", nil, []float64{0, 500, 3650}, Counter{Wh: 3650}},
		{"data gap in the morning", p(3000), []float64{0, 3500, 9000}, Counter{Wh: 9000}},
		// WR 6 on 22 Jan 2026: yesterday's total (+1 Wh) until it wakes up.
		{"carried over, reset in the morning", p(22618), []float64{22619, 22619, 22619, 0, 40, 1800, 3653}, Counter{Wh: 3654, Carried: true, Reset: true}},
		{"carried over, no production", p(22618), []float64{22619, 22619, 22619}, Counter{Wh: 1, Carried: true}},
		{"carried over, never reset", p(10000), []float64{10000, 10500, 13000}, Counter{Wh: 3000, Carried: true}},
		{"reset in the evening", nil, []float64{0, 2000, 8000, 8000, 0, 0}, Counter{Wh: 8000, Reset: true}},
		{"small dip is noise", p(100), []float64{0, 5000, 4990, 6000}, Counter{Wh: 6000}},
		{"tiny previous total is no carry", p(20), []float64{30, 500}, Counter{Wh: 500}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, CounterEnergy(tc.prev, tc.edays))
		})
	}
}

func TestCounterTrusted(t *testing.T) {
	for _, tc := range []struct {
		name string
		c    counterDay
		want bool
	}{
		{"carried, integral agrees", counterDay{Counter{Wh: 1842, Carried: true}, 1824}, true},
		{"carried, night only", counterDay{Counter{Wh: 1, Carried: true}, 0}, true},
		// WR 7 on 28 Feb 2024: the counter says 1.4 kWh, the power 3.6 kWh.
		{"carried, integral disagrees", counterDay{Counter{Wh: 1427, Carried: true}, 3573}, false},
		{"reset only", counterDay{Counter{Wh: 8000, Reset: true}, 8000}, false},
		{"plain day", counterDay{Counter{Wh: 8000}, 8000}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.c.trusted())
		})
	}
}
