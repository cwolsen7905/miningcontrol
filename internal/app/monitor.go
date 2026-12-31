package app

import (
	"context"
	"fmt"
	"log"
	"math"
	"slices"
	"sort"
	"sync"
	"time"

	"miningcontrol/internal/axeos"
	"miningcontrol/internal/economics"
	"miningcontrol/internal/mempool"
)

const (
	pollEvery = 10 * time.Second
	window    = 10 * time.Minute // what alerts and "now" figures average over
	maxGap    = 60 * time.Second // longer gaps count as unmeasured, not as energy
)

// point is one poll reduced to rates.
type point struct {
	t              time.Time
	hash, power    float64
	temp, temp2    float64
	vr             float64
	chipHR, chipER []float64
}

type miner struct {
	cfg        MinerCfg
	info       axeos.Info
	opt        axeos.Options
	seen       bool // info holds a real answer
	lastOK     time.Time
	fails      int
	lastErr    string
	pts        []point // the rolling window; cleared when settings change
	minute     []point // since the last stored Sample
	flushed    time.Time
	quiet      time.Time // expected restart: hold "restarted" and "offline" until then
	cancel     context.CancelFunc
	tuneCancel context.CancelFunc // set while a settings test runs
	hotPolls   int
	guardAt    time.Time
}

type App struct {
	mu      sync.Mutex
	st      State
	samples []Sample
	miners  map[string]*miner
	market  mempool.Market
	store   Store
	loc     *time.Location
	notify  func(string)
	ctx     context.Context
	wg      sync.WaitGroup // hardware changes in flight
	timing  TuneTiming
	fails   map[string]fails
	envHook string
}

func (a *App) startMiner(cfg MinerCfg) { // caller holds mu
	ctx, cancel := context.WithCancel(a.ctx)
	m := &miner{cfg: cfg, cancel: cancel, flushed: time.Now()}
	a.miners[cfg.ID] = m
	go func() {
		t := time.NewTicker(pollEvery)
		defer t.Stop()
		for {
			a.poll(ctx, m)
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
}

func (a *App) poll(ctx context.Context, m *miner) {
	var in axeos.Info
	err := axeos.Call(ctx, m.cfg.Host, "GET", "/api/system/info", nil, &in)
	a.mu.Lock()
	needOpt := len(m.opt.Frequencies) == 0
	a.mu.Unlock()
	var opt axeos.Options
	if err == nil && needOpt {
		if e := axeos.Call(ctx, m.cfg.Host, "GET", "/api/system/asic", nil, &opt); e != nil {
			log.Printf("%s: reading ASIC options: %v", m.cfg.Name, e)
		}
	}
	if ctx.Err() != nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(opt.Frequencies) > 0 {
		m.opt = opt
	}
	a.record(m, in, err, time.Now())
}

// record folds one poll result into state. Caller holds mu.
func (a *App) record(m *miner, in axeos.Info, err error, now time.Time) {
	if err != nil {
		m.fails++
		m.lastErr = err.Error()
		if m.fails >= 3 && now.After(m.quiet) {
			a.raise(m, "offline", "critical", "Miner is not answering", "Three polls in a row failed: "+m.lastErr, now)
		}
		return
	}
	prev, had, dt := m.info, m.seen, now.Sub(m.lastOK)
	m.info, m.seen, m.lastOK, m.fails, m.lastErr = in, true, now, 0, ""
	a.clear(m, "offline", now)

	restarted := had && in.Uptime < prev.Uptime
	if restarted && now.After(m.quiet) {
		a.event(m, "alert", fmt.Sprintf("Miner restarted by itself (it had been up %s)", time.Duration(prev.Uptime)*time.Second), now, true)
	}
	if had && in.BlockFound > prev.BlockFound {
		a.event(m, "alert", "BLOCK FOUND! Check the payout wallet.", now, true)
	}
	if had && (restarted || in.Frequency != prev.Frequency || in.CoreVoltage != prev.CoreVoltage || in.Paused != prev.Paused) {
		// Never average across two configurations.
		a.flush(m, prev, now)
		m.pts = nil
		if m.tuneCancel == nil && (in.Frequency != prev.Frequency || in.CoreVoltage != prev.CoreVoltage) {
			a.event(m, "info", fmt.Sprintf("Miner now reports %.0f MHz / %d mV", in.Frequency, in.CoreVoltage), now, false)
		}
	} else if had && dt > 0 && dt <= maxGap {
		p := point{t: now, hash: in.HashRate, power: in.Power, temp: in.Temp, temp2: in.Temp2, vr: in.VRTemp}
		if er, ok := chipErrors(prev.Monitor.Asics, in.Monitor.Asics, dt.Seconds()); ok {
			for _, c := range in.Monitor.Asics {
				p.chipHR = append(p.chipHR, c.Total)
			}
			p.chipER = er
		}
		m.pts = append(m.pts, p)
		m.minute = append(m.minute, p)
		for len(m.pts) > 0 && now.Sub(m.pts[0].t) > window {
			m.pts = m.pts[1:]
		}
		a.account(m, in, p.useful(), (prev.Power+in.Power)/2, dt, now)
	}
	if now.Sub(m.flushed) >= time.Minute {
		a.flush(m, in, now)
	}
	a.checkAlerts(m, now)
	a.guardCheck(m, now)
}

// chipErrors turns two counter readings into error GH/s per chip. ok is false
// when a counter went backwards (chip reset).
func chipErrors(prev, cur []axeos.Chip, secs float64) ([]float64, bool) {
	if len(cur) == 0 || len(prev) != len(cur) || secs <= 0 {
		return nil, false
	}
	out := make([]float64, len(cur))
	for i := range cur {
		d := cur[i].ErrorCount - prev[i].ErrorCount
		if d < 0 {
			return nil, false
		}
		out[i] = d * axeos.HashesPerCount / secs / 1e9
	}
	return out, true
}

// useful is hashrate with the error share taken out.
func (p point) useful() float64 {
	u := p.hash
	for _, e := range p.chipER {
		u -= e
	}
	return max(u, 0)
}

func (a *App) account(m *miner, in axeos.Info, useful, boardW float64, dt time.Duration, now time.Time) {
	local := now.In(a.loc)
	day := local.Format("2006-01-02")
	if a.st.Ledger[day] == nil {
		a.st.Ledger[day] = map[string]*DayTotals{}
	}
	d := a.st.Ledger[day][m.cfg.ID]
	if d == nil {
		d = &DayTotals{}
		a.st.Ledger[day][m.cfg.ID] = d
	}
	kwh := a.st.Settings.Rates.Wall(boardW) * dt.Hours() / 1000
	cents, _ := a.st.Settings.Rates.At(local)
	d.KWh += kwh
	d.CostUSD += kwh * cents / 100
	d.Secs += dt.Seconds()
	d.Sats += economics.ExpectedSats(useful, in.NetDifficulty, reward(in), dt.Seconds())
	d.UsefulGHs += useful * dt.Seconds()
}

// reward is what a found block would pay this wallet, after the pool's cut.
func reward(in axeos.Info) float64 {
	if in.CoinbaseUserSats > 0 {
		return in.CoinbaseUserSats
	}
	return 3.125e8
}

func (a *App) flush(m *miner, in axeos.Info, now time.Time) {
	pts := m.minute
	m.minute, m.flushed = nil, now
	if len(pts) == 0 || in.Paused {
		return
	}
	avg := average(pts)
	s := Sample{T: now.Unix(), Miner: m.cfg.ID, Hash: avg.hash, Power: avg.power, Temp: avg.temp, Temp2: avg.temp2,
		VR: avg.vr, Freq: in.Frequency, MV: in.CoreVoltage, ChipHR: avg.chipHR, ChipER: avg.chipER}
	a.samples = append(a.samples, s)
	cut := now.Add(-keepSamples).Unix()
	for len(a.samples) > 0 && a.samples[0].T < cut {
		a.samples = a.samples[1:]
	}
	if err := a.store.appendSample(s); err != nil {
		log.Printf("saving sample: %v", err)
	}
}

func average(pts []point) point {
	var o point
	n, cn := float64(len(pts)), 0.0
	for _, p := range pts {
		o.hash += p.hash / n
		o.power += p.power / n
		o.temp += p.temp / n
		o.temp2 += p.temp2 / n
		o.vr += p.vr / n
		if len(p.chipER) == 0 {
			continue
		}
		if o.chipER == nil {
			o.chipER, o.chipHR = make([]float64, len(p.chipER)), make([]float64, len(p.chipER))
		}
		if len(o.chipER) != len(p.chipER) {
			continue
		}
		cn++
		for i := range p.chipER {
			o.chipER[i] += p.chipER[i]
			o.chipHR[i] += p.chipHR[i]
		}
	}
	for i := range o.chipER {
		o.chipER[i] /= cn
		o.chipHR[i] /= cn
	}
	return o
}

func pct(part, whole float64) float64 {
	if whole <= 0 {
		return 0
	}
	return part / whole * 100
}

// ---- alerts ----

func (a *App) checkAlerts(m *miner, now time.Time) {
	th, in := a.st.Settings.Thresholds, m.info
	// set raises on bad, and clears only once good, so a value hovering at the
	// limit does not flap.
	set := func(key, sev string, bad, good bool, title, detail string) {
		if bad {
			a.raise(m, key, sev, title, detail, now)
		} else if good {
			a.clear(m, key, now)
		}
	}
	hot := math.Max(in.Temp, in.Temp2)
	set("temp", "critical", hot >= th.TempC, hot < th.TempC-3, "ASIC is too hot", fmt.Sprintf("%.1f °C, limit %.0f °C", hot, th.TempC))
	set("vr", "critical", in.VRTemp >= th.VRTempC, in.VRTemp < th.VRTempC-5, "Voltage regulator is too hot", fmt.Sprintf("%.0f °C, limit %.0f °C", in.VRTemp, th.VRTempC))
	set("overheat", "critical", in.OverheatMode != 0, in.OverheatMode == 0, "Overheat protection tripped", "The miner shut its chips down to protect itself.")
	set("fan", "critical", in.FanRPM == 0 && in.FanSpeed > 0, in.FanRPM > 0, "Fan is not spinning", "The fan is being driven but reports 0 RPM.")
	set("fallback", "warning", in.OnFallback != 0, in.OnFallback == 0, "Mining on the fallback pool", "The primary pool "+in.PoolURL+" is not being used.")

	if in.Paused {
		a.clear(m, "hash", now)
		for i := range in.Monitor.Asics {
			a.clear(m, fmt.Sprintf("chip%d", i+1), now)
		}
		return
	}
	if len(m.pts) < 2 {
		return
	}
	span, avg := now.Sub(m.pts[0].t), average(m.pts)
	if span >= 5*time.Minute && in.ExpectedHashrate > 0 {
		p := pct(avg.hash, in.ExpectedHashrate)
		set("hash", "warning", p < th.HashPct, p >= th.HashPct+3, "Hashrate is low", fmt.Sprintf("%.0f GH/s, %.0f%% of the expected %.0f", avg.hash, p, in.ExpectedHashrate))
	}
	if span >= 2*time.Minute {
		for i := range avg.chipER {
			p := pct(avg.chipER[i], avg.chipHR[i])
			set(fmt.Sprintf("chip%d", i+1), "warning", p >= th.ChipErrPct, p < th.ChipErrPct*0.8,
				fmt.Sprintf("ASIC %d has a high error rate", i+1), fmt.Sprintf("%.1f%% of its hashes are errors, limit %.0f%%", p, th.ChipErrPct))
		}
	}
}

func (a *App) raise(m *miner, key, sev, title, detail string, now time.Time) {
	k := m.cfg.ID + "/" + key
	if cur := a.st.Alerts[k]; cur != nil {
		cur.Detail = detail
		return
	}
	a.st.Alerts[k] = &Alert{Key: k, Miner: m.cfg.ID, Severity: sev, Title: title, Detail: detail, Since: now}
	a.event(m, "alert", title+": "+detail, now, true)
}

func (a *App) clear(m *miner, key string, now time.Time) {
	k := m.cfg.ID + "/" + key
	if cur := a.st.Alerts[k]; cur != nil {
		delete(a.st.Alerts, k)
		a.event(m, "resolved", "Resolved: "+cur.Title, now, true)
	}
}

func (a *App) event(m *miner, kind, text string, now time.Time, push bool) {
	a.st.Events = append(a.st.Events, Event{T: now, Miner: m.cfg.Name, Kind: kind, Text: text})
	if n := len(a.st.Events); n > 300 {
		a.st.Events = slices.Clone(a.st.Events[n-300:])
	}
	log.Printf("[%s] %s: %s", kind, m.cfg.Name, text)
	if push && a.notify != nil {
		go a.notify(m.cfg.Name + ": " + text)
	}
}

// ---- views ----

type ChipView struct {
	Hash    float64   `json:"hash"`
	ErrPct  float64   `json:"errPct"`
	Known   bool      `json:"known"` // ErrPct comes from measured polls
	Errors  float64   `json:"errors"`
	Domains []float64 `json:"domains"`
}

type Advice struct {
	Text string `json:"text"`
}

type MinerView struct {
	MinerCfg
	Online  bool          `json:"online"`
	Seen    bool          `json:"seen"`
	LastOK  time.Time     `json:"lastOk"`
	LastErr string        `json:"lastErr"`
	Info    axeos.Info    `json:"info"`
	Options axeos.Options `json:"options"`
	Chips   []ChipView    `json:"chips"`
	AvgSecs float64       `json:"avgSecs"`
	Advice  *Advice       `json:"advice"`
	Payout  string        `json:"payout"`
	Useful  float64       `json:"useful"`
	Tune    *TuneRun      `json:"tune"`
}

func (a *App) view(m *miner, now time.Time) MinerView {
	v := MinerView{MinerCfg: m.cfg, Online: m.seen && m.fails < 3, Seen: m.seen, LastOK: m.lastOK, LastErr: m.lastErr,
		Info: m.info, Options: m.opt, Payout: mempool.PayoutAddress(m.info.PoolUser), Useful: m.info.HashRate, Tune: a.st.Tunes[m.cfg.ID]}
	var avg point
	if len(m.pts) > 0 {
		avg = average(m.pts)
		v.Useful = avg.useful()
		v.AvgSecs = now.Sub(m.pts[0].t).Seconds() + pollEvery.Seconds()
	}
	for i, c := range m.info.Monitor.Asics {
		cv := ChipView{Hash: c.Total, Errors: c.ErrorCount, Domains: c.Domains}
		if i < len(avg.chipER) {
			cv.Known, cv.ErrPct = true, pct(avg.chipER[i], avg.chipHR[i])
		}
		v.Chips = append(v.Chips, cv)
	}
	if v.Online && !m.info.Paused && m.tuneCancel == nil {
		v.Advice = advise(v, a.st.Settings.Thresholds.ChipErrPct)
	}
	return v
}

// advise explains a bad chip and what to do next.
func advise(v MinerView, limit float64) *Advice {
	var bad, good []int
	for i, c := range v.Chips {
		if !c.Known {
			return nil
		}
		if c.ErrPct >= limit {
			bad = append(bad, i+1)
		} else {
			good = append(good, i+1)
		}
	}
	if len(bad) == 0 {
		return nil
	}
	ad := &Advice{}
	if len(good) > 0 {
		ad.Text = fmt.Sprintf("Both chips get the same clock and voltage setting, but only ASIC %d is struggling. That points to that chip, its cooling contact or its power, not the pool or network.", bad[0])
	} else {
		ad.Text = "Every chip is struggling, which points to the clock, voltage, cooling or power supply."
	}
	// Low voltage and a fast clock look the same from here, so a test decides.
	ad.Text += " It may be short of voltage. Run “Find best settings” on the Tuning tab: it tries clock and voltage pairs within safe limits and keeps the most productive one."
	return ad
}

// Tried summarizes every clock/voltage pair the miner has run at.
type Tried struct {
	Freq    float64   `json:"freq"`
	MV      int       `json:"mv"`
	Minutes int       `json:"minutes"`
	Hash    float64   `json:"hash"`
	Power   float64   `json:"power"`
	JTH     float64   `json:"jth"` // per useful TH
	Useful  float64   `json:"useful"`
	Temp    float64   `json:"temp"`
	ErrPct  []float64 `json:"errPct"`
}

func tried(samples []Sample, id string) []Tried {
	type key struct {
		f  float64
		mv int
	}
	groups := map[key][]point{}
	for _, s := range samples {
		if s.Miner == id {
			k := key{s.Freq, s.MV}
			groups[k] = append(groups[k], point{hash: s.Hash, power: s.Power, temp: math.Max(s.Temp, s.Temp2), chipHR: s.ChipHR, chipER: s.ChipER})
		}
	}
	out := []Tried{}
	for k, g := range groups {
		p := average(g)
		t := Tried{Freq: k.f, MV: k.mv, Minutes: len(g), Hash: p.hash, Useful: p.useful(), Power: p.power, Temp: p.temp}
		if t.Useful > 0 {
			t.JTH = p.power / (t.Useful / 1000)
		}
		for i := range p.chipER {
			t.ErrPct = append(t.ErrPct, pct(p.chipER[i], p.chipHR[i]))
		}
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Freq > out[j].Freq || out[i].Freq == out[j].Freq && out[i].MV > out[j].MV
	})
	return out
}

func (a *App) marketLoop() {
	t := time.NewTicker(5 * time.Minute)
	defer t.Stop()
	var walletsAt time.Time
	for {
		usd, err := mempool.FetchPrice(a.ctx)
		a.mu.Lock()
		if err != nil {
			a.market.Err = err.Error() // keep the last price; At shows its age
		} else {
			a.market.USD, a.market.At, a.market.Err = usd, time.Now(), ""
		}
		var addrs []string
		for _, m := range a.miners {
			if p := mempool.PayoutAddress(m.info.PoolUser); p != "" && !slices.Contains(addrs, p) {
				addrs = append(addrs, p)
			}
		}
		a.mu.Unlock()
		if len(addrs) > 0 && time.Since(walletsAt) > 14*time.Minute {
			var ws []mempool.Wallet
			for _, x := range addrs {
				ws = append(ws, mempool.FetchWallet(a.ctx, x))
			}
			a.mu.Lock()
			a.market.Wallets = ws
			a.mu.Unlock()
			walletsAt = time.Now()
		}
		select {
		case <-a.ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (a *App) save() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.store.saveState(a.st); err != nil {
		log.Printf("saving state: %v", err)
	}
}
