package app

import (
	"fmt"
	"slices"
	"strings"

	"miningcontrol/internal/axeos"
)

// Action is a control request from the dashboard.
type Action struct {
	Action     string `json:"action"`
	Frequency  int    `json:"frequency"`
	Voltage    int    `json:"voltage"`
	AutoFan    bool   `json:"autoFan"`
	FanSpeed   int    `json:"fanSpeed"`
	TempTarget int    `json:"tempTarget"`
}

// plan validates an action and turns it into one AxeOS request plus a log line.
// Clock and voltage must be on the board's own list, so a typo can't cook it.
func (a Action) plan(in axeos.Info, opt axeos.Options) (method, path string, body map[string]any, desc string, err error) {
	switch a.Action {
	case "pause", "resume", "restart", "identify":
		return "POST", "/api/system/" + a.Action, nil, strings.ToUpper(a.Action[:1]) + a.Action[1:] + " requested", nil
	case "tune":
		if !slices.Contains(opt.Frequencies, a.Frequency) {
			return "", "", nil, "", fmt.Errorf("%d MHz is not on this board's list %v", a.Frequency, opt.Frequencies)
		}
		if !slices.Contains(opt.Voltages, a.Voltage) {
			return "", "", nil, "", fmt.Errorf("%d mV is not on this board's list %v", a.Voltage, opt.Voltages)
		}
		return "PATCH", "/api/system", map[string]any{"frequency": a.Frequency, "coreVoltage": a.Voltage},
			fmt.Sprintf("Tuning changed: %.0f MHz / %d mV → %d MHz / %d mV", in.Frequency, in.CoreVoltage, a.Frequency, a.Voltage), nil
	case "fan":
		if a.AutoFan {
			if a.TempTarget < 45 || a.TempTarget > 66 {
				return "", "", nil, "", fmt.Errorf("temperature target must be 45–66 °C")
			}
			return "PATCH", "/api/system", map[string]any{"autofanspeed": 1, "temptarget": a.TempTarget},
				fmt.Sprintf("Fan set to automatic, target %d °C", a.TempTarget), nil
		}
		if a.FanSpeed < 40 || a.FanSpeed > 100 {
			return "", "", nil, "", fmt.Errorf("manual fan speed must be 40–100%%")
		}
		return "PATCH", "/api/system", map[string]any{"autofanspeed": 0, "manualFanSpeed": a.FanSpeed},
			fmt.Sprintf("Fan set to a fixed %d%%", a.FanSpeed), nil
	}
	return "", "", nil, "", fmt.Errorf("unknown action %q", a.Action)
}
