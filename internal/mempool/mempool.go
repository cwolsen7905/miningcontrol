// Package mempool reads the Bitcoin price and wallet balances from mempool.space.
package mempool

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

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
	httpClient = &http.Client{Timeout: 15 * time.Second}
)

func PayoutAddress(poolUser string) string {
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
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out)
}

func FetchPrice(ctx context.Context) (float64, error) {
	var p struct{ USD float64 }
	if err := getJSON(ctx, "https://mempool.space/api/v1/prices", &p); err != nil {
		return 0, err
	}
	if p.USD <= 0 {
		return 0, fmt.Errorf("no USD price in the answer")
	}
	return p.USD, nil
}

func FetchWallet(ctx context.Context, addr string) Wallet {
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
