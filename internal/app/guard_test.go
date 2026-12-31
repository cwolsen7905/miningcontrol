package app

import (
	"testing"
	"time"
)

func TestHeatProtection(t *testing.T) {
	f := &fakeMiner{freq: 690, mv: 1200, hotAt: 1}
	a, m := withMiner(t, f)
	hot := func(at time.Time) {
		for i := range guardPolls {
			in := m.info
			in.Uptime++
			a.mu.Lock()
			a.record(m, in, nil, at.Add(time.Duration(i)*pollEvery))
			a.mu.Unlock()
		}
		a.wg.Wait()
	}
	t0 := time.Now()
	hot(t0)
	if f.at() != (combo{625, 1200}) {
		t.Fatalf("first step: %v", f.at())
	}
	a.poll(a.ctx, m)
	hot(t0.Add(time.Minute))
	if f.at() != (combo{625, 1200}) {
		t.Errorf("it must wait before stepping again: %v", f.at())
	}
	m.info.Frequency = 525
	hot(t0.Add(10 * time.Minute))
	if !f.paused {
		t.Error("at the slowest clock it should pause")
	}
	a.st.Settings.Guard.Enabled = false
	n := len(f.calls)
	hot(t0.Add(20 * time.Minute))
	if len(f.calls) != n {
		t.Error("it acted while switched off")
	}
}
