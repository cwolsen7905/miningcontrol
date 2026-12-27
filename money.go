package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// Rates are ¢/kWh, delivery plus supply. Defaults: PSEG Long Island Rate 194
// (time of day), December 2026, as relayed by greencalculus.com. The supply part
// moves monthly, so check these against a bill.
type Rates struct {
	WinterPeak    float64 `json:"winterPeak"` // October–May
	WinterOffPeak float64 `json:"winterOffPeak"`
	SummerPeak    float64 `json:"summerPeak"` // June–September
	SummerOffPeak float64 `json:"summerOffPeak"`
	Adder         float64 `json:"adder"`       // small per-kWh charges on top
	PeakStart     int     `json:"peakStart"`   // hour, weekdays
	PeakEnd       int     `json:"peakEnd"`     // hour, exclusive
	OverheadPct   float64 `json:"overheadPct"` // power supply loss: board watts → wall watts
}

var defaultRates = Rates{45.5, 19.6, 49.4, 22.5, 0.8, 15, 19, 10}

// at gives the ¢/kWh at t. Holidays are billed off-peak but treated as weekdays here.
func (r Rates) at(t time.Time) (cents float64, peak bool) {
	wd := t.Weekday()
	peak = wd != time.Saturday && wd != time.Sunday && t.Hour() >= r.PeakStart && t.Hour() < r.PeakEnd
	summer := t.Month() >= time.June && t.Month() <= time.September
	switch {
	case summer && peak:
		cents = r.SummerPeak
	case summer:
		cents = r.SummerOffPeak
	case peak:
		cents = r.WinterPeak
	default:
		cents = r.WinterOffPeak
	}
	return cents + r.Adder, peak
}

// blended is the average ¢/kWh for a load that runs all week.
func (r Rates) blended(t time.Time) float64 {
	sum := 0.0
	start := time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, t.Location())
	for d := range 7 {
		for h := range 24 {
			c, _ := r.at(time.Date(start.Year(), start.Month(), 1+d, h, 0, 0, 0, t.Location()))
			sum += c
		}
	}
	return sum / 168
}

func (r Rates) wall(boardW float64) float64 { return boardW * (1 + r.OverheadPct/100) }

// expectedSats is the statistical average for solo mining over secs seconds.
func expectedSats(ghs, difficulty, rewardSats, secs float64) float64 {
	if difficulty <= 0 {
		return 0
	}
	return ghs * 1e9 * secs / (difficulty * hashesPerCount) * rewardSats
}

type Econ struct {
	HashGHs       float64 `json:"hashGHs"`
	WallW         float64 `json:"wallW"`
	KWhDay        float64 `json:"kwhDay"`
	RateNow       float64 `json:"rateNow"`
	Peak          bool    `json:"peak"`
	Blended       float64 `json:"blended"`
	CostDay       float64 `json:"costDay"`
	SatsDay       float64 `json:"satsDay"`
	RevenueDay    float64 `json:"revenueDay"`
	BreakEvenCts  float64 `json:"breakEvenCents"`
	BreakEvenBTC  float64 `json:"breakEvenBtc"`
	OddsYear      float64 `json:"oddsYear"` // "1 in N" for a block within a year
	RewardSats    float64 `json:"rewardSats"`
	NetDifficulty float64 `json:"netDifficulty"`
}

func economics(now time.Time, ghs, boardW, difficulty, reward, usd float64, r Rates) Econ {
	e := Econ{HashGHs: ghs, WallW: r.wall(boardW), RewardSats: reward, NetDifficulty: difficulty}
	e.RateNow, e.Peak = r.at(now)
	e.Blended = r.blended(now)
	e.KWhDay = e.WallW * 24 / 1000
	e.CostDay = e.KWhDay * e.Blended / 100
	e.SatsDay = expectedSats(ghs, difficulty, reward, 86400)
	e.RevenueDay = e.SatsDay / 1e8 * usd
	if e.KWhDay > 0 {
		e.BreakEvenCts = e.RevenueDay / e.KWhDay * 100
	}
	if e.SatsDay > 0 {
		e.BreakEvenBTC = e.CostDay / (e.SatsDay / 1e8)
	}
	if p := 1 - math.Exp(-expectedSats(ghs, difficulty, 1, 86400*365)); p > 0 {
		e.OddsYear = 1 / p
	}
	return e
}

type Wallet struct {
	Address  string    `json:"address"`
	Sats     float64   `json:"sats"`
	Received float64   `json:"received"`
	TxCount  int       `json:"txCount"`
	At       time.Time `json:"at"`
	Err      string    `json:"err,omitempty"`
}

type Market struct {
	USD     float64   `json:"usd"`
	At      time.Time `json:"at"`
	Err     string    `json:"err,omitempty"`
	Wallets []Wallet  `json:"wallets"`
}

var (
	btcAddr    = regexp.MustCompile(`^(bc1[a-z0-9]{20,80}|[13][a-zA-Z0-9]{25,40})$`)
	marketHTTP = &http.Client{Timeout: 15 * time.Second}
)

func payoutAddress(poolUser string) string {
	a, _, _ := strings.Cut(poolUser, ".")
	if btcAddr.MatchString(a) {
		return a
	}
	return ""
}

func getJSON(ctx context.Context, url string, out any) error {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return err
	}
	resp, err := marketHTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out)
}

func fetchPrice(ctx context.Context) (float64, error) {
	var p struct{ USD float64 }
	if err := getJSON(ctx, "https://mempool.space/api/v1/prices", &p); err != nil {
		return 0, err
	}
	if p.USD <= 0 {
		return 0, fmt.Errorf("no USD price in the answer")
	}
	return p.USD, nil
}

func fetchWallet(ctx context.Context, addr string) Wallet {
	w := Wallet{Address: addr, At: time.Now()}
	var a struct {
		Chain struct {
			Funded float64 `json:"funded_txo_sum"`
			Spent  float64 `json:"spent_txo_sum"`
			Tx     int     `json:"tx_count"`
		} `json:"chain_stats"`
	}
	if err := getJSON(ctx, "https://mempool.space/api/address/"+addr, &a); err != nil {
		w.Err = err.Error()
		return w
	}
	w.Sats, w.Received, w.TxCount = a.Chain.Funded-a.Chain.Spent, a.Chain.Funded, a.Chain.Tx
	return w
}
