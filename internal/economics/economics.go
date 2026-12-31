// Package economics works out electricity cost and solo-mining odds.
package economics

import (
	"math"
	"time"

	"miningcontrol/internal/axeos"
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

var DefaultRates = Rates{45.5, 19.6, 49.4, 22.5, 0.8, 15, 19, 10}

// at gives the ¢/kWh at t. Holidays are billed off-peak but treated as weekdays here.
func (r Rates) At(t time.Time) (cents float64, peak bool) {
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
func (r Rates) Blended(t time.Time) float64 {
	sum := 0.0
	start := time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, t.Location())
	for d := range 7 {
		for h := range 24 {
			c, _ := r.At(time.Date(start.Year(), start.Month(), 1+d, h, 0, 0, 0, t.Location()))
			sum += c
		}
	}
	return sum / 168
}

func (r Rates) Wall(boardW float64) float64 { return boardW * (1 + r.OverheadPct/100) }

// ExpectedSats is the statistical average for solo mining over secs seconds.
func ExpectedSats(ghs, difficulty, rewardSats, secs float64) float64 {
	if difficulty <= 0 {
		return 0
	}
	return ghs * 1e9 * secs / (difficulty * axeos.HashesPerCount) * rewardSats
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

func Compute(now time.Time, ghs, boardW, difficulty, reward, usd float64, r Rates) Econ {
	e := Econ{HashGHs: ghs, WallW: r.Wall(boardW), RewardSats: reward, NetDifficulty: difficulty}
	e.RateNow, e.Peak = r.At(now)
	e.Blended = r.Blended(now)
	e.KWhDay = e.WallW * 24 / 1000
	e.CostDay = e.KWhDay * e.Blended / 100
	e.SatsDay = ExpectedSats(ghs, difficulty, reward, 86400)
	e.RevenueDay = e.SatsDay / 1e8 * usd
	if e.KWhDay > 0 {
		e.BreakEvenCts = e.RevenueDay / e.KWhDay * 100
	}
	if e.SatsDay > 0 {
		e.BreakEvenBTC = e.CostDay / (e.SatsDay / 1e8)
	}
	if p := 1 - math.Exp(-ExpectedSats(ghs, difficulty, 1, 86400*365)); p > 0 {
		e.OddsYear = 1 / p
	}
	return e
}

const halvingEvery = 210_000

type Halving struct {
	Blocks int       `json:"blocks"`
	Height int       `json:"height"`
	At     time.Time `json:"at"`   // at 10 minutes a block
	Odds   float64   `json:"odds"` // "1 in N" for a block before then
}

func NextHalving(now time.Time, height int, usefulGHs, difficulty float64) *Halving {
	if height <= 0 {
		return nil
	}
	h := &Halving{Height: (height/halvingEvery + 1) * halvingEvery}
	h.Blocks = h.Height - height
	left := time.Duration(h.Blocks) * 10 * time.Minute
	h.At = now.Add(left)
	if p := -math.Expm1(-ExpectedSats(usefulGHs, difficulty, 1, left.Seconds())); p > 0 {
		h.Odds = 1 / p
	}
	return h
}
