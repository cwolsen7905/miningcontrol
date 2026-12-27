package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"time"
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
			err = minerCall(ctx, host, "POST", "/api/system/pause", nil, nil)
		}
		if err != nil {
			did = "Slowing it down FAILED: " + err.Error()
		}
		a.mu.Lock()
		a.event(m, "alert", why+" "+did, time.Now(), true)
		a.mu.Unlock()
	}()
}

// ---- halving ----

const halvingEvery = 210_000

type Halving struct {
	Blocks int       `json:"blocks"`
	Height int       `json:"height"`
	At     time.Time `json:"at"`   // at 10 minutes a block
	Odds   float64   `json:"odds"` // "1 in N" for a block before then
}

func halving(now time.Time, height int, usefulGHs, difficulty float64) *Halving {
	if height <= 0 {
		return nil
	}
	h := &Halving{Height: (height/halvingEvery + 1) * halvingEvery}
	h.Blocks = h.Height - height
	left := time.Duration(h.Blocks) * 10 * time.Minute
	h.At = now.Add(left)
	if p := -math.Expm1(-expectedSats(usefulGHs, difficulty, 1, left.Seconds())); p > 0 {
		h.Odds = 1 / p
	}
	return h
}

// ---- webhook ----

func webhookKind(hook string) string {
	u, err := url.Parse(hook)
	if hook == "" || err != nil {
		return ""
	}
	switch u.Hostname() {
	case "discord.com", "discordapp.com":
		return "Discord"
	case "hooks.slack.com":
		return "Slack"
	}
	return "webhook"
}

func (a *App) hook() string { // caller holds mu
	if a.st.Webhook != "" {
		return a.st.Webhook
	}
	return a.envHook
}

func (a *App) putWebhook(w http.ResponseWriter, r *http.Request) {
	var in struct{ URL string }
	if json.NewDecoder(r.Body).Decode(&in) != nil {
		fail(w, 400, "bad request body")
		return
	}
	if u, err := url.Parse(in.URL); in.URL != "" && (err != nil || u.Scheme != "https" || u.Host == "") {
		fail(w, 400, "That isn't an https:// webhook address.")
		return
	}
	a.mu.Lock()
	a.st.Webhook = in.URL
	msg := "Alert address removed"
	if in.URL != "" {
		msg = "Alerts now go to " + webhookKind(in.URL)
	}
	a.audit(who(r).Name, msg)
	a.mu.Unlock()
	a.save()
	reply(w, map[string]string{"ok": msg})
}

func (a *App) testWebhook(w http.ResponseWriter, _ *http.Request) {
	a.mu.Lock()
	h := a.hook()
	a.mu.Unlock()
	if h == "" {
		fail(w, 400, "Save an alert address first.")
		return
	}
	if err := sendWebhook(h, "Mining Control: this is a test. Alerts will show up here."); err != nil {
		fail(w, 502, "It didn't go through: "+err.Error())
		return
	}
	reply(w, map[string]string{"ok": "Test sent. Check your channel."})
}

// ---- daily summary ----

// dailySummary returns yesterday's message once, after 8 in the morning.
func (a *App) dailySummary(now time.Time) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	local := now.In(a.loc)
	today := local.Format("2006-01-02")
	if local.Hour() < 8 || a.st.SummaryDay == today || a.hook() == "" || !a.st.Settings.DailySummary {
		return ""
	}
	a.st.SummaryDay = today
	y := local.AddDate(0, 0, -1)
	day := a.st.Ledger[y.Format("2006-01-02")]
	if day == nil {
		return ""
	}
	msg := "Daily summary for " + y.Format("Monday, January 2")
	for _, c := range a.st.Settings.Miners {
		d, m := day[c.ID], a.miners[c.ID]
		if d == nil || d.Secs == 0 {
			continue
		}
		msg += fmt.Sprintf("\n%s: watched for %.1f h, %.2f kWh, $%.2f of electricity", c.Name, d.Secs/3600, d.KWh, d.CostUSD)
		if d.UsefulGHs > 0 {
			msg += fmt.Sprintf(", %.2f TH/s useful on average", d.UsefulGHs/d.Secs/1000)
		}
		if m != nil && m.info.BestDiff > 0 && m.info.NetDifficulty > 0 {
			msg += fmt.Sprintf(", best share ever %.0fM (a block needs %.0fT)", m.info.BestDiff/1e6, m.info.NetDifficulty/1e12)
		}
	}
	n := 0
	for _, e := range a.st.Events {
		if e.Kind == "alert" && e.T.In(a.loc).Format("2006-01-02") == y.Format("2006-01-02") {
			n++
		}
	}
	return msg + fmt.Sprintf("\nAlerts: %d", n)
}

// ---- backup ----

// getBackup returns everything needed to restore the history. Passwords,
// sessions and the webhook address are left out on purpose.
func (a *App) getBackup(w http.ResponseWriter, _ *http.Request) {
	a.mu.Lock()
	st := a.st
	st.Users, st.Sessions, st.Webhook = nil, nil, ""
	state, err := json.Marshal(st) // under the lock: maps are shared
	samples := slices.Clone(a.samples)
	a.mu.Unlock()
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	w.Header().Set("Content-Disposition", `attachment; filename="miningcontrol-`+time.Now().In(a.loc).Format("2006-01-02")+`.json"`)
	reply(w, map[string]any{"made": time.Now(), "state": json.RawMessage(state), "samples": samples})
}

// backupAuth also accepts the nightly job's token, which opens nothing else.
func (a *App) backupAuth(token string, next http.HandlerFunc) http.HandlerFunc {
	want := sha256.Sum256([]byte("Bearer " + token))
	admin := a.need("admin", next)
	return func(w http.ResponseWriter, r *http.Request) {
		got := sha256.Sum256([]byte(r.Header.Get("Authorization")))
		if token != "" && subtle.ConstantTimeCompare(got[:], want[:]) == 1 {
			next(w, r)
			return
		}
		admin(w, r)
	}
}
