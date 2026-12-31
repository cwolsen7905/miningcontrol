package app

import (
	"fmt"
	"time"
)

// dailySummary returns yesterday's message once, after 8 in the morning.
func (a *App) dailySummary(now time.Time) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	local := now.In(a.loc)
	today := local.Format("2006-01-02")
	if local.Hour() < 8 || a.st.SummaryDay == today || a.hook() == "" || !a.st.Settings.DailySummary {
		return ""
	}
	a.st.SummaryDay = today
	y := local.AddDate(0, 0, -1)
	day := a.st.Ledger[y.Format("2006-01-02")]
	if day == nil {
		return ""
	}
	msg := "Daily summary for " + y.Format("Monday, January 2")
	for _, c := range a.st.Settings.Miners {
		d, m := day[c.ID], a.miners[c.ID]
		if d == nil || d.Secs == 0 {
			continue
		}
		msg += fmt.Sprintf("\n%s: watched for %.1f h, %.2f kWh, $%.2f of electricity", c.Name, d.Secs/3600, d.KWh, d.CostUSD)
		if d.UsefulGHs > 0 {
			msg += fmt.Sprintf(", %.2f TH/s useful on average", d.UsefulGHs/d.Secs/1000)
		}
		if m != nil && m.info.BestDiff > 0 && m.info.NetDifficulty > 0 {
			msg += fmt.Sprintf(", best share ever %.0fM (a block needs %.0fT)", m.info.BestDiff/1e6, m.info.NetDifficulty/1e12)
		}
	}
	n := 0
	for _, e := range a.st.Events {
		if e.Kind == "alert" && e.T.In(a.loc).Format("2006-01-02") == y.Format("2006-01-02") {
			n++
		}
	}
	return msg + fmt.Sprintf("\nAlerts: %d", n)
}
