package economics

import (
	"math"
	"testing"
	"time"
)

func near(t *testing.T, what string, got, want, tol float64) {
	t.Helper()
	if math.Abs(got-want) > tol {
		t.Errorf("%s = %v, want %v ± %v", what, got, want, tol)
	}
}

func TestRates(t *testing.T) {
	ny, _ := time.LoadLocation("America/New_York")
	for _, c := range []struct {
		at   string
		want float64
	}{
		{"2026-12-28 15:00", 46.3}, {"2026-12-28 14:59", 20.4}, {"2026-12-28 19:00", 20.4},
		{"2026-12-27 16:00", 20.4}, {"2026-07-01 16:00", 50.2}, {"2026-07-01 03:00", 23.3},
	} {
		at, _ := time.ParseInLocation("2006-01-02 15:04", c.at, ny)
		got, _ := DefaultRates.At(at)
		near(t, c.at, got, c.want, 1e-9)
	}
	near(t, "blended", DefaultRates.Blended(time.Date(2026, 12, 27, 0, 0, 0, 0, ny)), (20*46.3+148*20.4)/168, 1e-9)
}

func TestEconomics(t *testing.T) {
	e := Compute(time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC), 2550, 47, 126670117964737, 307194681, 49852, DefaultRates)
	near(t, "sats/day", e.SatsDay, 124.4, 0.5)
	near(t, "revenue/day", e.RevenueDay, 0.062, 0.001)
	near(t, "odds", e.OddsYear, 6766, 30)
	near(t, "break-even", e.BreakEvenBTC*e.SatsDay/1e8, e.CostDay, 1e-9)
}
