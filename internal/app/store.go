package app

import (
	"bufio"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"miningcontrol/internal/economics"
)

const keepSamples = 30 * 24 * time.Hour

// Sample is one minute of one miner, averaged.
type Sample struct {
	T      int64     `json:"t"` // unix seconds
	Miner  string    `json:"m"`
	Hash   float64   `json:"hr"` // GH/s
	Power  float64   `json:"w"`  // board watts
	Temp   float64   `json:"tc"`
	Temp2  float64   `json:"tc2"`
	VR     float64   `json:"vr"`
	Freq   float64   `json:"mhz"`
	MV     int       `json:"mv"`
	ChipHR []float64 `json:"ch"`
	ChipER []float64 `json:"ce"` // error GH/s per chip
}

type MinerCfg struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Host string `json:"host"`
}

type Thresholds struct {
	ChipErrPct float64 `json:"chipErrPct"`
	TempC      float64 `json:"tempC"`
	VRTempC    float64 `json:"vrTempC"`
	HashPct    float64 `json:"hashPct"` // alert below this % of expected
}

type Settings struct {
	Miners       []MinerCfg      `json:"miners"`
	Rates        economics.Rates `json:"rates"`
	Thresholds   Thresholds      `json:"thresholds"`
	Guard        *Guard          `json:"guard"`
	DailySummary bool            `json:"dailySummary"`
}

// DayTotals is one local day of one miner's running totals.
type DayTotals struct {
	KWh       float64 `json:"kwh"`
	CostUSD   float64 `json:"cost"`
	Sats      float64 `json:"sats"`      // statistical expectation, not a payout
	Secs      float64 `json:"secs"`      // seconds actually measured
	UsefulGHs float64 `json:"usefulGhs"` // useful GH/s × seconds; divide by Secs
}

type Event struct {
	T     time.Time `json:"t"`
	Miner string    `json:"miner"`
	Kind  string    `json:"kind"` // alert | resolved | command | info
	Text  string    `json:"text"`
}

type Alert struct {
	Key      string    `json:"key"`
	Miner    string    `json:"miner"`
	Severity string    `json:"severity"` // warning | critical
	Title    string    `json:"title"`
	Detail   string    `json:"detail"`
	Since    time.Time `json:"since"`
}

type State struct {
	Settings   Settings                         `json:"settings"`
	Ledger     map[string]map[string]*DayTotals `json:"ledger"` // day → miner ID → totals
	Events     []Event                          `json:"events"`
	Alerts     map[string]*Alert                `json:"alerts"`
	Tunes      map[string]*TuneRun              `json:"tunes"` // latest settings test per miner
	Users      map[string]*User                 `json:"users,omitempty"`
	Sessions   map[string]Session               `json:"sessions,omitempty"`
	Webhook    string                           `json:"webhook,omitempty"`
	SummaryDay string                           `json:"summaryDay"`
}

type Store struct{ dir string }

func (s Store) load() (State, []Sample, error) {
	st := State{Ledger: map[string]map[string]*DayTotals{}, Alerts: map[string]*Alert{}, Tunes: map[string]*TuneRun{}, Users: map[string]*User{}, Sessions: map[string]Session{}}
	b, err := os.ReadFile(filepath.Join(s.dir, "state.json"))
	if err == nil {
		if err = json.Unmarshal(b, &st); err != nil {
			return st, nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return st, nil, err
	}
	f, err := os.Open(filepath.Join(s.dir, "samples.jsonl"))
	if errors.Is(err, os.ErrNotExist) {
		return st, nil, nil
	} else if err != nil {
		return st, nil, err
	}
	defer f.Close()
	var out []Sample
	cut := time.Now().Add(-keepSamples).Unix()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var x Sample
		// A torn last line after a crash is skipped, not fatal.
		if json.Unmarshal(sc.Bytes(), &x) == nil && x.T >= cut {
			out = append(out, x)
		}
	}
	return st, out, sc.Err()
}

func (s Store) saveState(st State) error {
	b, err := json.MarshalIndent(st, "", " ")
	if err != nil {
		return err
	}
	return s.replace("state.json", b)
}

func (s Store) replace(name string, b []byte) error {
	tmp := filepath.Join(s.dir, name+".tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(s.dir, name))
}

// rewriteSamples drops expired rows from disk; called once at startup.
func (s Store) rewriteSamples(all []Sample) error {
	var b []byte
	for _, x := range all {
		l, err := json.Marshal(x)
		if err != nil {
			return err
		}
		b = append(append(b, l...), '\n')
	}
	return s.replace("samples.jsonl", b)
}

func (s Store) appendSample(x Sample) error {
	b, err := json.Marshal(x)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(s.dir, "samples.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(append(b, '\n'))
	return errors.Join(err, f.Close())
}
