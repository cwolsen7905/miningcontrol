package main

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func near(t *testing.T, what string, got, want, tol float64) {
	t.Helper()
	if math.Abs(got-want) > tol {
		t.Errorf("%s = %v, want %v ± %v", what, got, want, tol)
	}
}

// Real reading from the 801 on 2026-12-27: 777 s of uptime, device said 10.7%.
func TestChipErrorsMatchDevice(t *testing.T) {
	cur := []Chip{{Total: 1219.8, ErrorCount: 2018}, {Total: 1138.2, ErrorCount: 44573}}
	e, ok := chipErrors(make([]Chip, 2), cur, 777)
	if !ok {
		t.Fatal("not ok")
	}
	near(t, "whole-device error %", pct(e[0]+e[1], 2550), 10.7, 1)
	if _, ok := chipErrors(cur, make([]Chip, 2), 10); ok {
		t.Error("a counter reset must be skipped")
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
		got, _ := defaultRates.at(at)
		near(t, c.at, got, c.want, 1e-9)
	}
	near(t, "blended", defaultRates.blended(time.Date(2026, 12, 27, 0, 0, 0, 0, ny)), (20*46.3+148*20.4)/168, 1e-9)
}

func TestEconomics(t *testing.T) {
	e := economics(time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC), 2550, 47, 126670117964737, 307194681, 49852, defaultRates)
	near(t, "sats/day", e.SatsDay, 124.4, 0.5)
	near(t, "revenue/day", e.RevenueDay, 0.062, 0.001)
	near(t, "odds", e.OddsYear, 6766, 30)
	near(t, "break-even", e.BreakEvenBTC*e.SatsDay/1e8, e.CostDay, 1e-9)
}

func TestValidHost(t *testing.T) {
	for h, ok := range map[string]bool{"10.50.6.177": true, "192.168.1.5:80": true, "8.8.8.8": false, "evil.com": false, "169.254.169.254": false, "10.0.0.1/x": false, "": false} {
		if (validHost(h) == nil) != ok {
			t.Errorf("validHost(%q) ok != %v", h, ok)
		}
	}
}

// fakeMiner speaks enough AxeOS to exercise control end to end.
type fakeMiner struct {
	sync.Mutex
	freq, mv int
	calls    []string
}

func (f *fakeMiner) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.Lock()
	defer f.Unlock()
	switch {
	case r.Method == "GET" && r.URL.Path == "/api/system/info":
		json.NewEncoder(w).Encode(map[string]any{"ASICModel": "BM1370", "frequency": f.freq, "coreVoltage": f.mv, "fanrpm": 3000})
	case r.Method == "GET":
		io.WriteString(w, `{"defaultFrequency":525,"frequencyOptions":[525,600,625],"voltageOptions":[1100,1150]}`)
	default:
		b, _ := io.ReadAll(r.Body)
		f.calls = append(f.calls, r.Method+" "+r.URL.Path+" "+string(b))
		var p struct{ Frequency, CoreVoltage int }
		if json.Unmarshal(b, &p) == nil && p.Frequency > 0 {
			f.freq, f.mv = p.Frequency, p.CoreVoltage
		}
	}
}

func newApp(t *testing.T) *App {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return &App{st: State{Ledger: map[string]map[string]*DayTotals{}, Alerts: map[string]*Alert{},
		Settings: Settings{Rates: defaultRates, Thresholds: Thresholds{5, 68, 90, 85}}},
		miners: map[string]*miner{}, store: Store{t.TempDir()}, loc: time.UTC, ctx: ctx}
}

func TestControl(t *testing.T) {
	f := &fakeMiner{freq: 625, mv: 1150}
	srv := httptest.NewServer(f)
	defer srv.Close()
	a := newApp(t)
	m := &miner{cfg: MinerCfg{ID: "x", Name: "x", Host: strings.TrimPrefix(srv.URL, "http://")}, flushed: time.Now()}
	a.miners["x"] = m
	a.poll(a.ctx, m)
	h := a.handler("pw")
	do := func(body, pw, header string) int {
		r := httptest.NewRequest("POST", "/api/miners/x/action", strings.NewReader(body))
		r.SetBasicAuth("admin", pw)
		r.Header.Set("X-Miningcontrol", header)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	good := `{"action":"tune","frequency":600,"voltage":1150}`
	for _, c := range []struct {
		body, pw, hdr string
		want          int
	}{
		{good, "wrong", "1", 401}, {good, "pw", "", 403},
		{`{"action":"tune","frequency":900,"voltage":1150}`, "pw", "1", 400},
		{`{"action":"tune","frequency":600,"voltage":1400}`, "pw", "1", 400},
		{`{"action":"fan","fanSpeed":0}`, "pw", "1", 400}, {`{"action":"OTA"}`, "pw", "1", 400},
	} {
		if got := do(c.body, c.pw, c.hdr); got != c.want {
			t.Errorf("%s: got %d want %d", c.body, got, c.want)
		}
	}
	if len(f.calls) != 0 {
		t.Fatalf("rejected requests reached the miner: %v", f.calls)
	}
	if got := do(good, "pw", "1"); got != 200 || m.info.Frequency != 600 {
		t.Errorf("tune: code %d, freq %v", got, m.info.Frequency)
	}
	if got := do(`{"action":"pause"}`, "pw", "1"); got != 200 || len(f.calls) != 2 || f.calls[1] != "POST /api/system/pause " {
		t.Errorf("pause: %d %v", got, f.calls)
	}
}

func TestAlertsAndLedger(t *testing.T) {
	a := newApp(t)
	var sent []string
	var mu sync.Mutex
	a.notify = func(s string) { mu.Lock(); sent = append(sent, s); mu.Unlock() }
	m := &miner{cfg: MinerCfg{ID: "x", Name: "x"}}
	t0 := time.Now()
	in := Info{Power: 50, Temp: 60, FanRPM: 3000, Frequency: 625, HashRate: 2550, ExpectedHashrate: 2550, NetDifficulty: 1e14}
	in.Monitor.Asics = []Chip{{Total: 1275}, {Total: 1275}}
	step := func(i int, bad float64) {
		in.Uptime = float64(i * 10)
		c := []Chip{in.Monitor.Asics[0], in.Monitor.Asics[1]}
		c[1].ErrorCount += bad * 1275e9 * 10 / hashesPerCount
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
		a.record(m, Info{}, io.EOF, last)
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
