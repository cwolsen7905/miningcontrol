// Package axeos talks to the AxeOS HTTP API of a Bitaxe miner.
package axeos

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"time"
)

// HashesPerCount: one tick of an ASIC counter register is 2^32 hashes.
const HashesPerCount = 4294967296.0

// Chip is one ASIC as AxeOS reports it.
type Chip struct {
	Total      float64   `json:"total"` // GH/s
	ErrorCount float64   `json:"errorCount"`
	Domains    []float64 `json:"domains"`
}

// Info is the part of AxeOS GET /api/system/info that we use.
type Info struct {
	Power             float64 `json:"power"`
	Voltage           float64 `json:"voltage"`
	Temp              float64 `json:"temp"`
	Temp2             float64 `json:"temp2"`
	VRTemp            float64 `json:"vrTemp"`
	CoreVoltage       int     `json:"coreVoltage"`
	CoreVoltageActual float64 `json:"coreVoltageActual"`
	Frequency         float64 `json:"frequency"`
	ExpectedHashrate  float64 `json:"expectedHashrate"`
	FanSpeed          float64 `json:"fanspeed"`
	FanRPM            float64 `json:"fanrpm"`
	AutoFan           int     `json:"autofanspeed"`
	ManualFan         float64 `json:"manualFanSpeed"`
	TempTarget        float64 `json:"temptarget"`
	HashRate          float64 `json:"hashRate"`
	ErrorPct          float64 `json:"errorPercentage"`
	Accepted          float64 `json:"sharesAccepted"`
	Rejected          float64 `json:"sharesRejected"`
	BestDiff          float64 `json:"bestDiff"`
	BestSessionDiff   float64 `json:"bestSessionDiff"`
	BlockFound        int     `json:"blockFound"`
	BlockHeight       int     `json:"blockHeight"`
	NetDifficulty     float64 `json:"networkDifficulty"`
	CoinbaseUserSats  float64 `json:"coinbaseValueUserSatoshis"`
	Uptime            float64 `json:"uptimeSeconds"`
	Paused            bool    `json:"miningPaused"`
	OverheatMode      int     `json:"overheat_mode"`
	WifiRSSI          float64 `json:"wifiRSSI"`
	Version           string  `json:"version"`
	MaxPower          float64 `json:"maxPower"`
	Model             string  `json:"ASICModel"`
	Hostname          string  `json:"hostname"`
	OnFallback        int     `json:"isUsingFallbackStratum"`
	PoolURL           string  `json:"stratumURL"`
	PoolUser          string  `json:"stratumUser"`
	FallbackURL       string  `json:"fallbackStratumURL"`
	Monitor           struct {
		Asics []Chip `json:"asics"`
	} `json:"hashrateMonitor"`
}

// Options is AxeOS GET /api/system/asic: the board's vetted settings.
type Options struct {
	DeviceModel      string `json:"deviceModel"`
	DefaultFrequency int    `json:"defaultFrequency"`
	DefaultVoltage   int    `json:"defaultVoltage"`
	Frequencies      []int  `json:"frequencyOptions"`
	Voltages         []int  `json:"voltageOptions"`
}

// httpClient never follows redirects: a miner has no reason to send us elsewhere.
var httpClient = &http.Client{
	Timeout:       8 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// ValidHost accepts only a literal LAN (or loopback) IP, with an optional port.
func ValidHost(h string) error {
	ip := h
	if host, _, err := net.SplitHostPort(h); err == nil {
		ip = host
	}
	a, err := netip.ParseAddr(ip)
	if err != nil || !(a.IsPrivate() || a.IsLoopback()) {
		return fmt.Errorf("miner address must be a private IP such as 10.50.6.177")
	}
	return nil
}

// Call sends one request to a miner and decodes its JSON answer into out.
func Call(ctx context.Context, host, method, path string, body, out any) error {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://"+host+path, r)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != 200 {
		return fmt.Errorf("miner answered HTTP %d: %.120s", resp.StatusCode, b)
	}
	if out != nil {
		return json.Unmarshal(b, out)
	}
	return nil
}
