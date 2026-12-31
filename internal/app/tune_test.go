package app

import (
	"strings"
	"testing"
	"time"
)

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
