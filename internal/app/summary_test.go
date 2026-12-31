package app

import (
	"strings"
	"testing"
	"time"

	"miningcontrol/internal/economics"
)

func TestHalvingAndSummary(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	h := economics.NextHalving(now, 981894, 2430, 126670117964737)
	if h.Height != 1050000 || h.Blocks != 68106 || h.At.Year() != 2028 || h.At.Month() != time.April {
		t.Errorf("%+v", h)
	}
	near(t, "odds before the halving", h.Odds, 5480, 40)

	a := newApp(t)
	a.st.Settings.Miners = []MinerCfg{{ID: "x", Name: "Bitaxe"}}
	a.st.Webhook = "https://discord.com/api/webhooks/1/x"
	a.st.Ledger["2026-12-26"] = map[string]*DayTotals{"x": {KWh: 1.2, CostUSD: 0.29, Secs: 86400, UsefulGHs: 2500 * 86400}}
	if s := a.dailySummary(now.Add(-6 * time.Hour)); s != "" {
		t.Error("too early:", s)
	}
	if s := a.dailySummary(now); !strings.Contains(s, "Bitaxe: watched for 24.0 h, 1.20 kWh, $0.29 of electricity, 2.50 TH/s") {
		t.Error(s)
	}
	if s := a.dailySummary(now.Add(time.Hour)); s != "" {
		t.Error("sent twice:", s)
	}
}
