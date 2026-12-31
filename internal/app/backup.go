package app

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"slices"
	"time"
)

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
