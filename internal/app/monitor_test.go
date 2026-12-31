package app

import (
	"io"
	"sync"
	"testing"
	"time"

	"miningcontrol/internal/axeos"
)

func TestChipErrorsMatchDevice(t *testing.T) {
	cur := []axeos.Chip{{Total: 1219.8, ErrorCount: 2018}, {Total: 1138.2, ErrorCount: 44573}}
	e, ok := chipErrors(make([]axeos.Chip, 2), cur, 777)
	if !ok {
		t.Fatal("not ok")
	}
	near(t, "whole-device error %", pct(e[0]+e[1], 2550), 10.7, 1)
	if _, ok := chipErrors(cur, make([]axeos.Chip, 2), 10); ok {
		t.Error("a counter reset must be skipped")
	}
}

func TestAlertsAndLedger(t *testing.T) {
	a := newApp(t)
	var sent []string
	var mu sync.Mutex
	a.notify = func(s string) { mu.Lock(); sent = append(sent, s); mu.Unlock() }
	m := &miner{cfg: MinerCfg{ID: "x", Name: "x"}}
	t0 := time.Now()
	in := axeos.Info{Power: 50, Temp: 60, FanRPM: 3000, Frequency: 625, HashRate: 2550, ExpectedHashrate: 2550, NetDifficulty: 1e14}
	in.Monitor.Asics = []axeos.Chip{{Total: 1275}, {Total: 1275}}
	step := func(i int, bad float64) {
		in.Uptime = float64(i * 10)
		c := []axeos.Chip{in.Monitor.Asics[0], in.Monitor.Asics[1]}
		c[1].ErrorCount += bad * 1275e9 * 10 / axeos.HashesPerCount
		in.Monitor.Asics = c
		a.record(m, in, nil, t0.Add(time.Duration(i)*pollEvery))
	}
	for i := range 361 {
		step(i, 0.20)
	}
	if a.st.Alerts["x/chip2"] == nil || a.st.Alerts["x/chip1"] != nil || len(a.st.Alerts) != 1 {
		t.Fatalf("alerts: %v", a.st.Alerts)
	}
	var kwh float64
	for _, d := range a.st.Ledger {
		kwh += d["x"].KWh
	}
	near(t, "kWh in an hour at 50 W + 10%", kwh, 0.055, 1e-6)
	tr := tried(a.samples, "x")
	if len(tr) != 1 || tr[0].Minutes < 59 {
		t.Fatalf("tried: %+v", tr)
	}
	near(t, "chip 2 error", tr[0].ErrPct[1], 20, 0.1)
	for i := 361; i < 430; i++ {
		step(i, 0.01)
	}
	if len(a.st.Alerts) != 0 {
		t.Errorf("should have resolved: %v", a.st.Alerts)
	}
	last := t0.Add(430 * pollEvery)
	for range 3 {
		a.record(m, axeos.Info{}, io.EOF, last)
	}
	if a.st.Alerts["x/offline"] == nil {
		t.Error("no offline alert")
	}
	time.Sleep(20 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if len(sent) != 3 {
		t.Errorf("want exactly 3 notifications, got %v", sent)
	}
	if _, s, err := a.store.load(); err != nil || len(s) != len(a.samples) {
		t.Errorf("reload: %v, %d of %d", err, len(s), len(a.samples))
	}
}
