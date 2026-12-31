package app

import (
	"net/http/httptest"
	"strings"
	"testing"
)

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
