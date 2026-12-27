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

// fakeMiner speaks enough AxeOS to exercise control end to end. Its second chip
// needs more voltage than the default, and power rises with clock × voltage².
type fakeMiner struct {
	sync.Mutex
	freq, mv int
	paused   bool
	hotAt    int // at or above this clock it reports 70 °C
	start    time.Time
	errs     float64
	last     time.Time
	calls    []string
}

func (f *fakeMiner) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.Lock()
	defer f.Unlock()
	now := time.Now()
	chip := float64(f.freq) * 2.04
	rate := 0.2
	if f.mv >= 1200 {
		rate = 0.04
	}
	if !f.last.IsZero() {
		f.errs += chip * rate * 1e9 * now.Sub(f.last).Seconds() / hashesPerCount
	}
	f.last = now
	switch {
	case r.Method == "GET" && r.URL.Path == "/api/system/info":
		temp := 60.0
		if f.hotAt > 0 && f.freq >= f.hotAt {
			temp = 70
		}
		json.NewEncoder(w).Encode(map[string]any{"ASICModel": "BM1370", "frequency": f.freq, "coreVoltage": f.mv, "fanrpm": 3000, "fanspeed": 80,
			"temp": temp, "maxPower": 60, "power": 48.9 * float64(f.freq) / 625 * math.Pow(float64(f.mv)/1200, 2), "uptimeSeconds": time.Since(f.start).Seconds(),
			"miningPaused": f.paused, "hashRate": 2 * chip, "hashrateMonitor": map[string]any{"asics": []Chip{{Total: chip}, {Total: chip, ErrorCount: f.errs}}}})
	case r.Method == "GET":
		io.WriteString(w, `{"defaultFrequency":525,"defaultVoltage":1150,"frequencyOptions":[525,600,625,690],"voltageOptions":[1100,1150,1200,1250]}`)
	default:
		b, _ := io.ReadAll(r.Body)
		f.calls = append(f.calls, r.Method+" "+r.URL.Path+" "+string(b))
		f.paused = r.URL.Path == "/api/system/pause"
		var p struct{ Frequency, CoreVoltage int }
		if json.Unmarshal(b, &p) == nil && p.Frequency > 0 {
			f.freq, f.mv = p.Frequency, p.CoreVoltage
		}
	}
}

func (f *fakeMiner) at() combo { f.Lock(); defer f.Unlock(); return combo{f.freq, f.mv} }

func init() { pbkdf2Iter = 1000 }

func newApp(t *testing.T) *App {
	ctx, cancel := context.WithCancel(context.Background())
	st, _, err := Store{t.TempDir()}.load()
	if err != nil {
		t.Fatal(err)
	}
	st.Settings = Settings{Rates: defaultRates, Thresholds: Thresholds{5, 68, 90, 85}, Guard: &Guard{true, 66}, DailySummary: true}
	ms := time.Millisecond
	a := &App{st: st, miners: map[string]*miner{}, store: Store{t.TempDir()}, loc: time.UTC, ctx: ctx, fails: map[string]fails{},
		timing: TuneTiming{10 * ms, 60 * ms, 60 * ms, 10 * ms, 10 * ms}}
	t.Cleanup(func() { cancel(); a.wg.Wait() })
	return a
}

func withMiner(t *testing.T, f *fakeMiner) (*App, *miner) {
	f.start = time.Now()
	srv := httptest.NewServer(f)
	a := newApp(t)
	t.Cleanup(func() { a.wg.Wait(); srv.Close() })
	c := MinerCfg{ID: "x", Name: "x", Host: strings.TrimPrefix(srv.URL, "http://")}
	m := &miner{cfg: c, flushed: time.Now()}
	a.miners["x"] = m
	a.st.Settings.Miners = []MinerCfg{c}
	a.poll(a.ctx, m)
	return a, m
}

// client is one browser: it keeps its cookie.
type client struct {
	h      http.Handler
	cookie *http.Cookie
}

func (c *client) do(method, path, body string) (int, string) {
	r := httptest.NewRequest(method, "https://mc.test"+path, strings.NewReader(body))
	r.Header.Set("X-Miningcontrol", "1")
	if c.cookie != nil {
		r.AddCookie(c.cookie)
	}
	w := httptest.NewRecorder()
	c.h.ServeHTTP(w, r)
	for _, k := range w.Result().Cookies() {
		if !k.Secure && k.MaxAge > 0 || !k.HttpOnly && k.MaxAge > 0 {
			panic("session cookie must be Secure and HttpOnly")
		}
		c.cookie = k
	}
	return w.Code, w.Body.String()
}

func signIn(t *testing.T, h http.Handler, name, pw string) *client {
	t.Helper()
	c := &client{h: h}
	if code, b := c.do("POST", "/api/login", `{"name":"`+name+`","password":"`+pw+`"}`); code != 200 {
		t.Fatalf("sign in as %s: %d %s", name, code, b)
	}
	return c
}

func TestControl(t *testing.T) {
	f := &fakeMiner{freq: 625, mv: 1150}
	a, m := withMiner(t, f)
	if err := a.ensureAdmin("admin-password", false); err != nil {
		t.Fatal(err)
	}
	h := a.handler("")
	good := `{"action":"tune","frequency":600,"voltage":1150}`
	if code, _ := (&client{h: h}).do("POST", "/api/miners/x/action", good); code != 401 {
		t.Errorf("no session: %d", code)
	}
	c := signIn(t, h, "admin", "admin-password")
	r := httptest.NewRequest("POST", "https://mc.test/api/miners/x/action", strings.NewReader(good))
	r.AddCookie(c.cookie)
	w := httptest.NewRecorder()
	if h.ServeHTTP(w, r); w.Code != 403 {
		t.Errorf("no CSRF header: %d", w.Code)
	}
	for _, b := range []string{`{"action":"tune","frequency":900,"voltage":1150}`, `{"action":"tune","frequency":600,"voltage":1400}`, `{"action":"fan","fanSpeed":0}`, `{"action":"OTA"}`} {
		if code, _ := c.do("POST", "/api/miners/x/action", b); code != 400 {
			t.Errorf("%s: %d", b, code)
		}
	}
	if len(f.calls) != 0 {
		t.Fatalf("rejected requests reached the miner: %v", f.calls)
	}
	if code, _ := c.do("POST", "/api/miners/x/action", good); code != 200 || m.info.Frequency != 600 {
		t.Errorf("tune: code %d, freq %v", code, m.info.Frequency)
	}
	if code, _ := c.do("POST", "/api/miners/x/action", `{"action":"pause"}`); code != 200 || !m.info.Paused {
		t.Errorf("pause: %d", code)
	}
}

func TestUsersAndRoles(t *testing.T) {
	f := &fakeMiner{freq: 625, mv: 1150}
	a, _ := withMiner(t, f)
	a.ensureAdmin("admin-password", false)
	h := a.handler("backup-token")
	admin := signIn(t, h, "admin", "admin-password")
	want := func(c *client, code int, method, path, body string) {
		t.Helper()
		if got, b := c.do(method, path, body); got != code {
			t.Errorf("%s %s %s: got %d want %d: %s", method, path, body, got, code, b)
		}
	}
	want(admin, 400, "PUT", "/api/users/pat", `{"role":"viewer","password":"short","create":true}`)
	want(admin, 400, "PUT", "/api/users/pat", `{"role":"root","password":"first-password","create":true}`)
	want(admin, 200, "PUT", "/api/users/pat", `{"role":"viewer","password":"first-password","create":true}`)
	want(admin, 409, "PUT", "/api/users/pat", `{"role":"viewer","password":"first-password","create":true}`)
	pat := signIn(t, h, "Pat", "first-password")
	want(pat, 403, "GET", "/api/state", "") // must choose a password first
	want(pat, 403, "POST", "/api/password", `{"old":"nope","new":"second-password"}`)
	want(pat, 200, "POST", "/api/password", `{"old":"first-password","new":"second-password"}`)
	want(pat, 200, "GET", "/api/state", "")
	pause := `{"action":"pause"}`
	want(pat, 403, "POST", "/api/miners/x/action", pause)
	want(pat, 403, "POST", "/api/miners/x/tune-test", `{"maxMv":1200}`)
	for _, p := range []string{"/api/users", "/api/backup"} {
		want(pat, 403, "GET", p, "")
	}
	want(pat, 403, "PUT", "/api/users/pat", `{"role":"admin"}`)
	want(pat, 403, "PUT", "/api/webhook", `{"url":"https://example.com"}`)
	if len(f.calls) != 0 {
		t.Fatalf("a viewer reached the miner: %v", f.calls)
	}
	want(admin, 200, "PUT", "/api/users/pat", `{"role":"operator"}`)
	want(pat, 200, "POST", "/api/miners/x/action", pause)
	want(pat, 403, "PUT", "/api/settings", `{}`)
	want(admin, 409, "PUT", "/api/users/admin", `{"role":"viewer"}`)
	want(admin, 409, "DELETE", "/api/users/admin", "")
	want(admin, 200, "PUT", "/api/users/pat", `{"role":"operator","password":"third-password"}`)
	want(pat, 401, "GET", "/api/me", "") // a reset signs them out
	want(admin, 200, "DELETE", "/api/users/pat", "")
	want(&client{h: h}, 401, "POST", "/api/login", `{"name":"pat","password":"third-password"}`)

	// Secrets stay out of the state, the backup and the files' plain text.
	want(admin, 200, "PUT", "/api/webhook", `{"url":"https://discord.com/api/webhooks/1/SECRET"}`)
	want(admin, 400, "PUT", "/api/webhook", `{"url":"http://discord.com/x"}`)
	_, st := admin.do("GET", "/api/state", "")
	r := httptest.NewRequest("GET", "https://mc.test/api/backup", nil)
	r.Header.Set("Authorization", "Bearer backup-token")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 || !json.Valid(w.Body.Bytes()) {
		t.Errorf("backup: %d", w.Code)
	}
	for _, s := range []string{st, w.Body.String()} {
		if strings.Contains(s, "SECRET") || strings.Contains(s, `"hash":"`) || strings.Contains(s, "sessions") {
			t.Error("a secret leaked")
		}
	}
	r.Header.Set("Authorization", "Bearer ")
	w = httptest.NewRecorder()
	if h.ServeHTTP(w, r); w.Code != 401 {
		t.Errorf("empty token: %d", w.Code)
	}
	r = httptest.NewRequest("GET", "https://mc.test/api/state", nil)
	r.Header.Set("Authorization", "Bearer backup-token")
	w = httptest.NewRecorder()
	if h.ServeHTTP(w, r); w.Code != 401 {
		t.Errorf("the backup token must not open anything else: %d", w.Code)
	}

	other := signIn(t, h, "admin", "admin-password")
	want(other, 200, "POST", "/api/logout?all=1", "")
	want(admin, 401, "GET", "/api/me", "")

	for range maxFails {
		want(&client{h: h}, 401, "POST", "/api/login", `{"name":"admin","password":"guess-guess"}`)
	}
	want(&client{h: h}, 429, "POST", "/api/login", `{"name":"admin","password":"admin-password"}`)

	// The owner's way back in.
	if err := a.ensureAdmin("another-password", false); err != nil || !a.st.Users["admin"].check("admin-password") {
		t.Error("an existing admin must survive a restart unchanged")
	}
	a.ensureAdmin("another-password", true)
	if !a.st.Users["admin"].check("another-password") {
		t.Error("ADMIN_RESET did not reset")
	}
}

func runTest(t *testing.T, a *App, body string) *TuneRun {
	t.Helper()
	a.ensureAdmin("admin-password", false)
	c := signIn(t, a.handler(""), "admin", "admin-password")
	if code, b := c.do("POST", "/api/miners/x/tune-test", body); code != 200 {
		t.Fatalf("start: %d %s", code, b)
	}
	if code, _ := c.do("POST", "/api/miners/x/action", `{"action":"pause"}`); code != 409 {
		t.Errorf("manual control during a test: %d", code)
	}
	a.wg.Wait()
	return a.st.Tunes["x"]
}

func TestTuneFindsBest(t *testing.T) {
	f := &fakeMiner{freq: 625, mv: 1150}
	a, _ := withMiner(t, f)
	run := runTest(t, a, `{"maxMv":1250}`)
	if f.at() != (combo{690, 1200}) || run.BestFreq != 690 || run.BestMV != 1200 || run.Running {
		t.Fatalf("at %v: %+v", f.at(), run)
	}
	if len(run.Results) != 12 {
		t.Errorf("%d results", len(run.Results))
	}
	for _, r := range run.Results {
		if r.MV == 1250 && r.Freq == 690 && !strings.HasPrefix(r.Note, "skipped") {
			t.Errorf("690/1250 needs about 60 W and should be skipped: %+v", r)
		}
	}
}

func TestTuneBacksOffWhenHot(t *testing.T) {
	f := &fakeMiner{freq: 525, mv: 1150, hotAt: 625}
	a, _ := withMiner(t, f)
	run := runTest(t, a, `{"maxMv":1200}`)
	if f.at() != (combo{600, 1200}) {
		t.Fatalf("at %v: %+v", f.at(), run)
	}
	hot := 0
	for _, r := range run.Results {
		if strings.HasPrefix(r.Note, "stopped") {
			hot++
		}
	}
	if hot != 1 {
		t.Errorf("it should hit the limit once and then skip harder settings: %+v", run.Results)
	}
}

func TestTuneCancelAndRecover(t *testing.T) {
	f := &fakeMiner{freq: 625, mv: 1150}
	a, _ := withMiner(t, f)
	a.timing.measure = time.Minute
	a.ensureAdmin("admin-password", false)
	c := signIn(t, a.handler(""), "admin", "admin-password")
	c.do("POST", "/api/miners/x/tune-test", `{"maxMv":1200}`)
	for f.at() == (combo{625, 1150}) {
		time.Sleep(time.Millisecond)
	}
	c.do("DELETE", "/api/miners/x/tune-test", "")
	a.wg.Wait()
	if f.at() != (combo{625, 1150}) || a.st.Tunes["x"].Running {
		t.Errorf("cancel left it at %v", f.at())
	}
	f.Lock()
	f.freq, f.mv = 690, 1250
	f.Unlock()
	a.st.Tunes["x"].Running = true
	a.recoverTunes()
	if f.at() != (combo{625, 1150}) || a.st.Tunes["x"].Running {
		t.Errorf("recovery left it at %v", f.at())
	}
}

func TestTuneLeavesForeignChangesAlone(t *testing.T) {
	f := &fakeMiner{freq: 625, mv: 1150}
	a, _ := withMiner(t, f)
	a.timing.measure = time.Minute
	a.ensureAdmin("admin-password", false)
	signIn(t, a.handler(""), "admin", "admin-password").do("POST", "/api/miners/x/tune-test", `{"maxMv":1200}`)
	for f.at() == (combo{625, 1150}) {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)
	f.Lock()
	f.freq, f.mv = 600, 1100
	f.Unlock()
	a.wg.Wait()
	if f.at() != (combo{600, 1100}) || !strings.Contains(a.st.Tunes["x"].Outcome, "someone changed") {
		t.Errorf("at %v: %s", f.at(), a.st.Tunes["x"].Outcome)
	}
}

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

func TestHalvingAndSummary(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	h := halving(now, 981894, 2430, 126670117964737)
	if h.Height != 1050000 || h.Blocks != 68106 || h.At.Year() != 2028 || h.At.Month() != time.April {
		t.Errorf("%+v", h)
	}
	near(t, "odds before the halving", h.Odds, 5480, 40)

	a := newApp(t)
	a.st.Settings.Miners = []MinerCfg{{ID: "x", Name: "Bitaxe"}}
	a.st.Webhook = "https://discord.com/api/webhooks/1/x"
	a.st.Ledger["2026-12-26"] = map[string]*DayTotals{"x": {KWh: 1.2, CostUSD: 0.29, Secs: 86400, UsefulGHs: 2500 * 86400}}
	if s := a.dailySummary(now.Add(-6 * time.Hour)); s != "" {
		t.Error("too early:", s)
	}
	if s := a.dailySummary(now); !strings.Contains(s, "Bitaxe: watched for 24.0 h, 1.20 kWh, $0.29 of electricity, 2.50 TH/s") {
		t.Error(s)
	}
	if s := a.dailySummary(now.Add(time.Hour)); s != "" {
		t.Error("sent twice:", s)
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
