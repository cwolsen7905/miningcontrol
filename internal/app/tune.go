package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"slices"
	"time"

	"miningcontrol/internal/axeos"
)

// Limits for the settings test. They are tighter than the alert limits, since
// the test pushes the miner on purpose.
const (
	tuneTemp     = 66.0
	tuneVR       = 80.0
	tunePowerPct = 0.92 // of the board's rated power
	tuneFan      = 95.0 // above this there is no cooling margin left
)

type TuneTiming struct{ settle, measure, confirm, cool, tick time.Duration }

var realTiming = TuneTiming{time.Minute, time.Minute, 2 * time.Minute, 30 * time.Second, 5 * time.Second}

type TuneResult struct {
	Freq   int       `json:"freq"`
	MV     int       `json:"mv"`
	ErrPct []float64 `json:"errPct"`
	Useful float64   `json:"useful"` // GH/s, errors taken out
	Power  float64   `json:"power"`
	JTH    float64   `json:"jth"`
	Temp   float64   `json:"temp"`
	Fan    float64   `json:"fan"`
	Note   string    `json:"note,omitempty"` // why it was skipped or stopped
}

type TuneRun struct {
	By       string       `json:"by"`
	Started  time.Time    `json:"started"`
	Ended    time.Time    `json:"ended"`
	Running  bool         `json:"running"`
	Step     string       `json:"step"`
	SafeFreq int          `json:"safeFreq"` // where it began, and what a failure returns to
	SafeMV   int          `json:"safeMv"`
	MaxMV    int          `json:"maxMv"`
	LoudFan  bool         `json:"loudFan"`
	Results  []TuneResult `json:"results"`
	BestFreq int          `json:"bestFreq"`
	BestMV   int          `json:"bestMv"`
	Outcome  string       `json:"outcome"`
}

var (
	errMoved = errors.New("someone changed the miner's settings, so the test stopped and left them alone")
)

type hotError string

func (h hotError) Error() string { return string(h) }

type combo struct{ f, mv int }

func (a *App) startTune(w http.ResponseWriter, r *http.Request) {
	var in struct {
		MaxMV   int  `json:"maxMv"`
		LoudFan bool `json:"loudFan"`
	}
	if json.NewDecoder(r.Body).Decode(&in) != nil {
		fail(w, 400, "bad request body")
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	m := a.miners[r.PathValue("id")]
	switch {
	case m == nil:
		fail(w, 404, "no such miner")
	case m.tuneCancel != nil:
		fail(w, 409, "a settings test is already running")
	case !m.seen || m.fails > 0 || m.info.Paused:
		fail(w, 409, "the miner must be online and mining")
	case !slices.Contains(m.opt.Voltages, in.MaxMV):
		fail(w, 400, "pick a voltage from the board's list")
	default:
		run := &TuneRun{By: who(r).Name, Started: time.Now(), Running: true, Step: "Starting", SafeFreq: int(m.info.Frequency),
			SafeMV: m.info.CoreVoltage, MaxMV: in.MaxMV, LoudFan: in.LoudFan, Results: []TuneResult{}}
		a.st.Tunes[m.cfg.ID] = run
		ctx, cancel := context.WithCancel(a.ctx)
		m.tuneCancel = cancel
		a.event(m, "command", fmt.Sprintf("Settings test started, up to %d mV (by %s)", in.MaxMV, run.By), time.Now(), false)
		a.wg.Add(1)
		go func() { defer a.wg.Done(); defer cancel(); a.runTune(ctx, m, run) }()
		reply(w, map[string]string{"ok": "Settings test started"})
	}
}

func (a *App) stopTune(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	m := a.miners[r.PathValue("id")]
	if m == nil || m.tuneCancel == nil {
		fail(w, 409, "no settings test is running")
		return
	}
	m.tuneCancel()
	reply(w, map[string]string{"ok": "Stopping. The miner goes back to its earlier setting."})
}

func applyTuning(ctx context.Context, host string, c combo) error {
	return axeos.Call(ctx, host, "PATCH", "/api/system", map[string]any{"frequency": c.f, "coreVoltage": c.mv}, nil)
}

// restore puts a setting back even when the test's own context is over.
func restore(host string, c combo) error {
	var err error
	for range 3 {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err = applyTuning(ctx, host, c)
		cancel()
		if err == nil {
			return nil
		}
		time.Sleep(time.Second)
	}
	return err
}

type reading struct {
	in axeos.Info
	t  time.Time
}

// hold watches one setting for d and returns every reading, or stops early on a
// limit, a restart, a settings change by someone else, or cancellation.
func (a *App) hold(ctx context.Context, host string, c combo, d time.Duration) ([]reading, error) {
	var out []reading
	misses := 0
	for end := time.Now().Add(d); ; {
		var in axeos.Info
		if err := axeos.Call(ctx, host, "GET", "/api/system/info", nil, &in); err != nil {
			if misses++; ctx.Err() != nil || misses >= 3 {
				return nil, fmt.Errorf("lost contact with the miner: %w", err)
			}
		} else {
			misses = 0
			maxW := in.MaxPower * tunePowerPct
			hot := math.Max(in.Temp, in.Temp2)
			switch {
			case int(in.Frequency) != c.f || in.CoreVoltage != c.mv || in.Paused:
				return nil, errMoved
			case in.OverheatMode != 0:
				return nil, hotError("overheat protection tripped")
			case hot >= tuneTemp:
				return nil, hotError(fmt.Sprintf("reached %.0f °C", hot))
			case in.VRTemp >= tuneVR:
				return nil, hotError(fmt.Sprintf("regulator reached %.0f °C", in.VRTemp))
			case maxW > 0 && in.Power >= maxW:
				return nil, hotError(fmt.Sprintf("reached %.0f W", in.Power))
			case len(out) > 0 && in.Uptime < out[len(out)-1].in.Uptime:
				return nil, hotError("the miner restarted")
			}
			out = append(out, reading{in, time.Now()})
		}
		if !time.Now().Before(end) {
			return out, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(a.timing.tick):
		}
	}
}

func summarize(c combo, rs []reading) (TuneResult, error) {
	res := TuneResult{Freq: c.f, MV: c.mv}
	if len(rs) < 2 {
		return res, errors.New("too few readings")
	}
	first, last := rs[0], rs[len(rs)-1]
	er, ok := chipErrors(first.in.Monitor.Asics, last.in.Monitor.Asics, last.t.Sub(first.t).Seconds())
	if !ok {
		return res, errors.New("the miner's error counters reset")
	}
	chip := make([]float64, len(er))
	n := float64(len(rs))
	for _, r := range rs {
		res.Power += r.in.Power / n
		res.Temp += math.Max(r.in.Temp, r.in.Temp2) / n
		res.Fan += r.in.FanSpeed / n
		for i := range chip {
			chip[i] += r.in.Monitor.Asics[i].Total / n
		}
	}
	for i := range chip {
		res.Useful += chip[i] - er[i]
		res.ErrPct = append(res.ErrPct, pct(er[i], chip[i]))
	}
	if res.Useful > 0 {
		res.JTH = res.Power / (res.Useful / 1000)
	}
	return res, nil
}

// pickBest takes the most useful hashrate, but asks each voltage step above the
// board's default to earn 1%, since voltage costs power and wear.
func pickBest(rs []TuneResult, opt axeos.Options, loudFan bool) (combo, bool) {
	best, score := combo{}, 0.0
	for _, r := range rs {
		if r.Note != "" || r.Fan >= tuneFan && !loudFan {
			continue
		}
		steps := 0
		for _, v := range opt.Voltages {
			if v > opt.DefaultVoltage && v <= r.MV {
				steps++
			}
		}
		if s := r.Useful * (1 - 0.01*float64(steps)); s > score {
			best, score = combo{r.Freq, r.MV}, s
		}
	}
	return best, score > 0
}

func (a *App) runTune(ctx context.Context, m *miner, run *TuneRun) {
	a.mu.Lock()
	host, opt, safe := m.cfg.Host, m.opt, combo{run.SafeFreq, run.SafeMV}
	rated := m.info.MaxPower * tunePowerPct
	a.mu.Unlock()
	step := func(s string) { a.mu.Lock(); run.Step = s; a.mu.Unlock() }
	add := func(r TuneResult) { a.mu.Lock(); run.Results = append(run.Results, r); a.mu.Unlock(); a.save() }

	var plan []combo
	for _, mv := range slices.Sorted(slices.Values(opt.Voltages)) {
		for _, f := range slices.Sorted(slices.Values(opt.Frequencies)) {
			if mv >= opt.DefaultVoltage && mv <= run.MaxMV && f >= opt.DefaultFrequency {
				plan = append(plan, combo{f, mv})
			}
		}
	}
	at := safe
	try := func(c combo, settle, measure time.Duration) (TuneResult, error) {
		at = c // before asking: a timed-out request may still have landed
		if err := applyTuning(ctx, host, c); err != nil {
			return TuneResult{}, err
		}
		if _, err := a.hold(ctx, host, c, settle); err != nil {
			return TuneResult{}, err
		}
		rs, err := a.hold(ctx, host, c, measure)
		if err != nil {
			return TuneResult{}, err
		}
		return summarize(c, rs)
	}
	outcome, final, err := "", safe, error(nil)
	err = func() error {
		var hot []combo
		for i, c := range plan {
			skip := ""
			for _, h := range hot {
				if c.f >= h.f && c.mv >= h.mv {
					skip = "skipped: a milder setting hit a limit"
				}
			}
			// Scale from the hardest setting measured so far. A little over is
			// allowed, because the live limit is what protects the board.
			a.mu.Lock()
			var ref TuneResult
			load := func(f, mv int) float64 { return float64(f) * float64(mv) * float64(mv) }
			for _, r := range run.Results {
				if r.Note == "" && load(r.Freq, r.MV) > load(ref.Freq, ref.MV) {
					ref = r
				}
			}
			a.mu.Unlock()
			if ref.Power > 0 && rated > 0 {
				if est := ref.Power * load(c.f, c.mv) / load(ref.Freq, ref.MV); est > rated*1.03 {
					skip = fmt.Sprintf("skipped: would draw about %.0f W", est)
				}
			}
			if skip != "" {
				add(TuneResult{Freq: c.f, MV: c.mv, ErrPct: []float64{}, Note: skip})
				continue
			}
			step(fmt.Sprintf("%d of %d: %d MHz / %d mV", i+1, len(plan), c.f, c.mv))
			r, err := try(c, a.timing.settle, a.timing.measure)
			var h hotError
			if errors.As(err, &h) {
				hot = append(hot, c)
				add(TuneResult{Freq: c.f, MV: c.mv, ErrPct: []float64{}, Note: "stopped: " + h.Error()})
				if err := restore(host, safe); err != nil {
					return err
				}
				at = safe
				step("Cooling down")
				if _, err := a.hold(ctx, host, safe, a.timing.cool); err != nil && !errors.As(err, &h) {
					return err
				}
				continue
			}
			if err != nil {
				return err
			}
			add(r)
		}
		a.mu.Lock()
		best, ok := pickBest(run.Results, opt, run.LoudFan)
		a.mu.Unlock()
		if !ok {
			return errors.New("no setting passed")
		}
		step(fmt.Sprintf("Double-checking %d MHz / %d mV", best.f, best.mv))
		r, err := try(best, a.timing.settle, a.timing.confirm)
		if err != nil {
			return fmt.Errorf("the best setting failed its final check: %w", err)
		}
		final = best
		outcome = fmt.Sprintf("Best setting: %d MHz / %d mV, %.2f TH/s useful at %.0f W. The miner is running it now.", best.f, best.mv, r.Useful/1000, r.Power)
		return nil
	}()
	switch {
	case errors.Is(err, errMoved):
		outcome = "Stopped: " + errMoved.Error() + "."
		final = combo{}
	case err != nil:
		why := err.Error()
		if ctx.Err() != nil {
			why = "it was cancelled"
		}
		outcome = fmt.Sprintf("Stopped because %s. The miner is back at %d MHz / %d mV.", why, safe.f, safe.mv)
		if at != safe {
			if e := restore(host, safe); e != nil {
				outcome = fmt.Sprintf("Stopped because %s, and putting the miner back to %d MHz / %d mV FAILED: %v. Check it.", why, safe.f, safe.mv, e)
			}
		}
	}
	a.mu.Lock()
	run.Running, run.Step, run.Ended, run.Outcome = false, "", time.Now(), outcome
	run.BestFreq, run.BestMV = 0, 0
	if err == nil {
		run.BestFreq, run.BestMV = final.f, final.mv
	}
	m.tuneCancel = nil
	a.event(m, "info", "Settings test finished. "+outcome, time.Now(), true)
	a.mu.Unlock()
	a.save()
}

// recoverTunes handles a test that a crash or power cut interrupted: the miner
// may be sitting at a setting nobody chose.
func (a *App) recoverTunes() {
	a.mu.Lock()
	type job struct {
		m *miner
		r *TuneRun
	}
	var jobs []job
	for id, r := range a.st.Tunes {
		if r.Running {
			r.Running, r.Step, r.Ended = false, "", time.Now()
			if m := a.miners[id]; m != nil {
				jobs = append(jobs, job{m, r})
			}
		}
	}
	a.mu.Unlock()
	for _, j := range jobs {
		err := restore(j.m.cfg.Host, combo{j.r.SafeFreq, j.r.SafeMV})
		a.mu.Lock()
		j.r.Outcome = fmt.Sprintf("Interrupted when the portal restarted. The miner was put back to %d MHz / %d mV.", j.r.SafeFreq, j.r.SafeMV)
		if err != nil {
			j.r.Outcome = "Interrupted when the portal restarted, and the miner could not be put back. Check its settings."
			log.Printf("recovering a settings test: %v", err)
		}
		a.event(j.m, "alert", "Settings test: "+j.r.Outcome, time.Now(), true)
		a.mu.Unlock()
	}
}
