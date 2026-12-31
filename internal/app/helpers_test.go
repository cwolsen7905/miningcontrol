package app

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

	"miningcontrol/internal/axeos"
	"miningcontrol/internal/economics"
)

func near(t *testing.T, what string, got, want, tol float64) {
	t.Helper()
	if math.Abs(got-want) > tol {
		t.Errorf("%s = %v, want %v ± %v", what, got, want, tol)
	}
}

// Real reading from the 801 on 2026-12-27: 777 s of uptime, device said 10.7%.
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
		f.errs += chip * rate * 1e9 * now.Sub(f.last).Seconds() / axeos.HashesPerCount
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
			"miningPaused": f.paused, "hashRate": 2 * chip, "hashrateMonitor": map[string]any{"asics": []axeos.Chip{{Total: chip}, {Total: chip, ErrorCount: f.errs}}}})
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
	st.Settings = Settings{Rates: economics.DefaultRates, Thresholds: Thresholds{5, 68, 90, 85}, Guard: &Guard{true, 66}, DailySummary: true}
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
