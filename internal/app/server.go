package app

import (
	"embed"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"miningcontrol/internal/axeos"
	"miningcontrol/internal/economics"
	"miningcontrol/internal/notify"
)

//go:embed web/index.html
var web embed.FS

func (a *App) handler(backupToken string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		b, _ := web.ReadFile("web/index.html")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; script-src 'self' 'unsafe-inline'; img-src data:; frame-ancestors 'none'")
		w.Write(b)
	})
	mux.HandleFunc("POST /api/login", a.login)
	for route, x := range map[string]struct {
		role string // "" is anyone signed in
		h    http.HandlerFunc
	}{
		"GET /api/me":                       {"", a.me},
		"POST /api/logout":                  {"", a.logout},
		"POST /api/password":                {"", a.changePassword},
		"GET /api/state":                    {"viewer", a.getState},
		"GET /api/history":                  {"viewer", a.getHistory},
		"POST /api/miners/{id}/action":      {"operator", a.doAction},
		"POST /api/miners/{id}/tune-test":   {"operator", a.startTune},
		"DELETE /api/miners/{id}/tune-test": {"operator", a.stopTune},
		"POST /api/miners":                  {"admin", a.addMiner},
		"DELETE /api/miners/{id}":           {"admin", a.removeMiner},
		"PUT /api/settings":                 {"admin", a.putSettings},
		"PUT /api/webhook":                  {"admin", a.putWebhook},
		"POST /api/webhook/test":            {"admin", a.testWebhook},
		"GET /api/users":                    {"admin", a.listUsers},
		"PUT /api/users/{name}":             {"admin", a.putUser},
		"DELETE /api/users/{name}":          {"admin", a.deleteUser},
	} {
		mux.HandleFunc(route, a.need(x.role, x.h))
	}
	mux.HandleFunc("GET /api/backup", a.backupAuth(backupToken, a.getBackup))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "ok") })

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A custom header can't be sent cross-site without a CORS preflight.
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Header.Get("X-Miningcontrol") != "1" {
			fail(w, 403, "missing X-Miningcontrol header")
			return
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		mux.ServeHTTP(w, r)
	})
}

func reply(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func (a *App) getState(w http.ResponseWriter, r *http.Request) {
	now := time.Now()
	a.mu.Lock()
	defer a.mu.Unlock()
	views := []MinerView{}
	var ghs, watts, diff, rew float64
	height := 0
	for _, c := range a.st.Settings.Miners {
		m := a.miners[c.ID]
		v := a.view(m, now)
		views = append(views, v)
		if m.seen {
			diff, rew = m.info.NetDifficulty, reward(m.info)
			height = max(height, m.info.BlockHeight)
		}
		if v.Online {
			watts += m.info.Power
			if !m.info.Paused {
				ghs += v.Useful
			}
		}
	}
	type dayRow struct {
		Day string `json:"day"`
		DayTotals
	}
	days := []dayRow{}
	keys := slices.Sorted(maps.Keys(a.st.Ledger))
	slices.Reverse(keys)
	for _, k := range keys[:min(len(keys), 31)] {
		row := dayRow{Day: k}
		for _, d := range a.st.Ledger[k] {
			row.KWh += d.KWh
			row.CostUSD += d.CostUSD
			row.Sats += d.Sats
			row.Secs = max(row.Secs, d.Secs)
		}
		days = append(days, row)
	}
	alerts := slices.Collect(maps.Values(a.st.Alerts))
	slices.SortFunc(alerts, func(x, y *Alert) int { return strings.Compare(x.Key, y.Key) })
	events := slices.Clone(a.st.Events[max(0, len(a.st.Events)-40):])
	slices.Reverse(events)
	reply(w, map[string]any{
		"now": now, "miners": views, "market": a.market, "settings": a.st.Settings, "days": days,
		"alerts": orEmpty(alerts), "events": orEmpty(events), "webhook": notify.Kind(a.hook()),
		"halving": economics.NextHalving(now, height, ghs, diff), "limits": map[string]float64{"tempC": tuneTemp, "vrC": tuneVR, "powerPct": tunePowerPct * 100, "fanPct": tuneFan},
		"econ": economics.Compute(now.In(a.loc), ghs, watts, diff, rew, a.market.USD, a.st.Settings.Rates),
	})
}

func orEmpty[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

// getHistory returns at most ~360 buckets, plus the per-setting comparison.
func (a *App) getHistory(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("miner")
	hours, err := strconv.Atoi(r.URL.Query().Get("hours"))
	if err != nil || hours < 1 || hours > 720 {
		fail(w, 400, "hours must be 1–720")
		return
	}
	a.mu.Lock()
	all := slices.Clone(a.samples)
	a.mu.Unlock()
	width := max(int64(60), int64(hours)*10)
	since := time.Now().Add(-time.Duration(hours) * time.Hour).Unix()
	type row struct {
		T      int64     `json:"t"`
		Hash   float64   `json:"hash"`
		Useful float64   `json:"useful"`
		Power  float64   `json:"power"`
		Temp   float64   `json:"temp"`
		Temp2  float64   `json:"temp2"`
		VR     float64   `json:"vr"`
		Err    []float64 `json:"err"`
	}
	rows := []row{}
	var pts []point
	var bucket int64
	emit := func() {
		if len(pts) == 0 {
			return
		}
		p := average(pts)
		x := row{T: bucket * width, Hash: p.hash, Useful: p.useful(), Power: p.power, Temp: p.temp, Temp2: p.temp2, VR: p.vr, Err: []float64{}}
		for i := range p.chipER {
			x.Err = append(x.Err, pct(p.chipER[i], p.chipHR[i]))
		}
		rows = append(rows, x)
		pts = nil
	}
	for _, s := range all {
		if s.Miner != id || s.T < since {
			continue
		}
		if b := s.T / width; b != bucket {
			emit()
			bucket = b
		}
		pts = append(pts, point{hash: s.Hash, power: s.Power, temp: s.Temp, temp2: s.Temp2, vr: s.VR, chipHR: s.ChipHR, chipER: s.ChipER})
	}
	emit()
	reply(w, map[string]any{"width": width, "rows": rows, "tried": tried(all, id)})
}

func (a *App) doAction(w http.ResponseWriter, r *http.Request) {
	var act Action
	if err := json.NewDecoder(r.Body).Decode(&act); err != nil {
		fail(w, 400, "bad request body")
		return
	}
	a.mu.Lock()
	m := a.miners[r.PathValue("id")]
	if m == nil {
		a.mu.Unlock()
		fail(w, 404, "no such miner")
		return
	}
	if m.tuneCancel != nil && act.Action != "identify" {
		a.mu.Unlock()
		fail(w, 409, "A settings test is running. Stop it first.")
		return
	}
	in, opt, host := m.info, m.opt, m.cfg.Host
	a.mu.Unlock()
	method, path, body, desc, err := act.plan(in, opt)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	desc += " (by " + who(r).Name + ")"
	var b any
	if body != nil {
		b = body
	}
	err = axeos.Call(r.Context(), host, method, path, b, nil)
	a.mu.Lock()
	if err == nil {
		a.event(m, "command", desc, time.Now(), false)
		if act.Action == "restart" {
			m.quiet = time.Now().Add(2 * time.Minute)
		}
	} else {
		a.event(m, "command", desc+", but it failed: "+err.Error(), time.Now(), false)
	}
	a.mu.Unlock()
	a.save()
	if err != nil {
		fail(w, 502, "The miner did not accept that: "+err.Error())
		return
	}
	a.poll(a.ctx, m) // so the page shows the miner's own answer, not our hope
	reply(w, map[string]string{"ok": desc})
}

func (a *App) putSettings(w http.ResponseWriter, r *http.Request) {
	var s struct {
		Rates        economics.Rates `json:"rates"`
		Thresholds   Thresholds      `json:"thresholds"`
		Guard        Guard           `json:"guard"`
		DailySummary bool            `json:"dailySummary"`
	}
	if err := json.NewDecoder(r.Body).Decode(&s); err != nil {
		fail(w, 400, "bad request body")
		return
	}
	x, t := s.Rates, s.Thresholds
	for _, c := range []float64{x.WinterPeak, x.WinterOffPeak, x.SummerPeak, x.SummerOffPeak, x.Adder} {
		if c < 0 || c > 200 {
			fail(w, 400, "rates are cents per kWh, 0–200")
			return
		}
	}
	if x.PeakStart < 0 || x.PeakEnd > 24 || x.PeakStart > x.PeakEnd || x.OverheadPct < 0 || x.OverheadPct > 50 {
		fail(w, 400, "peak hours must be 0–24 in order, and power supply loss 0–50%")
		return
	}
	if t.ChipErrPct <= 0 || t.TempC < 40 || t.TempC > 80 || t.VRTempC < 50 || t.VRTempC > 110 || t.HashPct < 10 || t.HashPct > 97 {
		fail(w, 400, "an alert limit is out of range")
		return
	}
	if s.Guard.TempC < 55 || s.Guard.TempC > 75 {
		fail(w, 400, "heat protection must start at 55–75 °C")
		return
	}
	a.mu.Lock()
	a.st.Settings.Rates, a.st.Settings.Thresholds, a.st.Settings.Guard, a.st.Settings.DailySummary = x, t, &s.Guard, s.DailySummary
	a.audit(who(r).Name, "Settings changed")
	a.mu.Unlock()
	a.save()
	reply(w, map[string]string{"ok": "Settings saved"})
}

func (a *App) addMiner(w http.ResponseWriter, r *http.Request) {
	var c MinerCfg
	if err := json.NewDecoder(r.Body).Decode(&c); err != nil {
		fail(w, 400, "bad request body")
		return
	}
	c.Name, c.Host = strings.TrimSpace(c.Name), strings.TrimSpace(c.Host)
	if err := axeos.ValidHost(c.Host); err != nil {
		fail(w, 400, err.Error())
		return
	}
	if c.Name == "" || len(c.Name) > 40 {
		fail(w, 400, "give the miner a name of up to 40 characters")
		return
	}
	c.ID = minerID(c.Host)
	var in axeos.Info
	if err := axeos.Call(r.Context(), c.Host, "GET", "/api/system/info", nil, &in); err != nil || in.Model == "" {
		fail(w, 502, "No AxeOS miner answered at "+c.Host)
		return
	}
	a.mu.Lock()
	if a.miners[c.ID] != nil {
		a.mu.Unlock()
		fail(w, 409, "that miner is already on the list")
		return
	}
	a.st.Settings.Miners = append(a.st.Settings.Miners, c)
	a.startMiner(c)
	a.audit(who(r).Name, c.Name+" added")
	a.mu.Unlock()
	a.save()
	reply(w, map[string]string{"ok": c.Name + " added"})
}

func (a *App) removeMiner(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	a.mu.Lock()
	m := a.miners[id]
	if m == nil {
		a.mu.Unlock()
		fail(w, 404, "no such miner")
		return
	}
	if m.tuneCancel != nil {
		a.mu.Unlock()
		fail(w, 409, "A settings test is running. Stop it first.")
		return
	}
	a.audit(who(r).Name, m.cfg.Name+" removed")
	m.cancel()
	delete(a.miners, id)
	a.st.Settings.Miners = slices.DeleteFunc(a.st.Settings.Miners, func(c MinerCfg) bool { return c.ID == id })
	maps.DeleteFunc(a.st.Alerts, func(_ string, x *Alert) bool { return x.Miner == id })
	a.mu.Unlock()
	a.save()
	reply(w, map[string]string{"ok": m.cfg.Name + " removed; its history is kept"})
}
