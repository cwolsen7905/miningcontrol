package app

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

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
