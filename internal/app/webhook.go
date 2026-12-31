package app

import (
	"encoding/json"
	"net/http"
	"net/url"

	"miningcontrol/internal/notify"
)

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
		msg = "Alerts now go to " + notify.Kind(in.URL)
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
	if err := notify.Send(h, "Mining Control: this is a test. Alerts will show up here."); err != nil {
		fail(w, 502, "It didn't go through: "+err.Error())
		return
	}
	reply(w, map[string]string{"ok": "Test sent. Check your channel."})
}
