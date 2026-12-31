package app

import (
	"context"
	"fmt"
	"math"
	"slices"
	"time"

	"miningcontrol/internal/axeos"
)

// Guard steps the clock down when the miner stays too hot.
type Guard struct {
	Enabled bool    `json:"enabled"`
	TempC   float64 `json:"tempC"`
}

const (
	guardPolls = 3               // readings in a row
	guardWait  = 3 * time.Minute // let a step take effect before the next one
)

// guardCheck decides on one protective step. Caller holds mu; the request to the
// miner runs in the background.
func (a *App) guardCheck(m *miner, now time.Time) {
	g, in := a.st.Settings.Guard, m.info
	hot := math.Max(in.Temp, in.Temp2)
	if g == nil || !g.Enabled || in.Paused || m.tuneCancel != nil || (hot < g.TempC && in.VRTemp < a.st.Settings.Thresholds.VRTempC) {
		m.hotPolls = 0
		return
	}
	m.hotPolls++
	if m.hotPolls < guardPolls || now.Sub(m.guardAt) < guardWait || len(m.opt.Frequencies) == 0 {
		return
	}
	m.hotPolls, m.guardAt = 0, now
	why := fmt.Sprintf("Heat protection: chips at %.0f °C, regulator at %.0f °C.", hot, in.VRTemp)
	fs := slices.Sorted(slices.Values(m.opt.Frequencies))
	next := 0
	for _, f := range fs {
		if float64(f) < in.Frequency {
			next = f
		}
	}
	host, mv := m.cfg.Host, in.CoreVoltage
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		var err error
		did := ""
		if next > 0 {
			did = fmt.Sprintf("Slowed from %.0f to %d MHz.", in.Frequency, next)
			err = applyTuning(ctx, host, combo{next, mv})
		} else {
			did = "It was already at its slowest, so mining is paused."
			err = axeos.Call(ctx, host, "POST", "/api/system/pause", nil, nil)
		}
		if err != nil {
			did = "Slowing it down FAILED: " + err.Error()
		}
		a.mu.Lock()
		a.event(m, "alert", why+" "+did, time.Now(), true)
		a.mu.Unlock()
	}()
}
