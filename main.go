// miningcontrol watches and controls AxeOS (Bitaxe) miners on the LAN.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata"
)

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	addr := env("LISTEN_ADDR", "127.0.0.1:8080")
	pass := os.Getenv("ADMIN_PASSWORD")
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	if ip, e := netip.ParseAddr(host); pass == "" && (e != nil || !ip.IsLoopback()) {
		return errors.New("ADMIN_PASSWORD is required unless LISTEN_ADDR is a loopback address: this app can control hardware")
	}
	loc, err := time.LoadLocation(env("TIMEZONE", "America/New_York"))
	if err != nil {
		return err
	}
	store := Store{env("DATA_DIR", "data")}
	if err := os.MkdirAll(store.dir, 0o700); err != nil {
		return err
	}
	st, samples, err := store.load()
	if err != nil {
		return fmt.Errorf("loading %s: %w", store.dir, err)
	}
	if st.Settings.Rates == (Rates{}) {
		st.Settings.Rates = defaultRates
	}
	if st.Settings.Thresholds == (Thresholds{}) {
		st.Settings.Thresholds = Thresholds{ChipErrPct: 5, TempC: 68, VRTempC: 90, HashPct: 85}
	}
	if st.Settings.Guard == nil {
		st.Settings.Guard = &Guard{Enabled: true, TempC: 66}
		st.Settings.DailySummary = true
	}
	if st.Settings.Miners == nil { // first run only; afterwards the UI owns the list
		for _, p := range strings.Split(env("MINERS", "Bitaxe 801=10.50.6.177"), ",") {
			name, h, ok := strings.Cut(strings.TrimSpace(p), "=")
			if !ok || validHost(h) != nil {
				return fmt.Errorf("bad MINERS entry %q, want name=private-ip", p)
			}
			st.Settings.Miners = append(st.Settings.Miners, MinerCfg{ID: minerID(h), Name: name, Host: h})
		}
	}
	if len(samples) > 0 {
		if err := store.rewriteSamples(samples); err != nil {
			return err
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	app := &App{st: st, samples: samples, miners: map[string]*miner{}, store: store, loc: loc, ctx: ctx,
		timing: realTiming, fails: map[string]fails{}, envHook: os.Getenv("ALERT_WEBHOOK_URL")}
	app.notify = func(s string) {
		app.mu.Lock()
		hook := app.hook()
		app.mu.Unlock()
		if hook == "" {
			return
		}
		if err := sendWebhook(hook, s); err != nil {
			log.Printf("alert webhook failed: %v", err)
		}
	}
	if err := app.ensureAdmin(pass, os.Getenv("ADMIN_RESET") == "1"); err != nil {
		return err
	}
	app.save()
	app.mu.Lock()
	for _, m := range st.Settings.Miners {
		app.startMiner(m)
	}
	app.mu.Unlock()
	go app.recoverTunes()
	go func() { // give the first poll a moment, so the payout address is known
		select {
		case <-time.After(3 * time.Second):
			app.marketLoop()
		case <-ctx.Done():
		}
	}()
	go func() {
		for t := time.NewTicker(time.Minute); ; {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if s := app.dailySummary(time.Now()); s != "" {
					app.notify(s)
				}
				app.save()
			}
		}
	}()

	srv := &http.Server{Addr: addr, Handler: app.handler(os.Getenv("BACKUP_TOKEN")), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(c)
	}()
	log.Printf("miningcontrol on http://%s, %d miner(s)", addr, len(st.Settings.Miners))
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	// A settings test puts the miner back before we go.
	done := make(chan struct{})
	go func() { app.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		log.Print("gave up waiting for a miner change to finish")
	}
	app.save()
	return nil
}

func minerID(host string) string {
	return strings.NewReplacer(".", "-", ":", "-", "[", "", "]", "").Replace(host)
}

// sendWebhook posts Discord or Slack JSON when the URL is theirs, else plain
// text, which is what ntfy expects.
func sendWebhook(hook, text string) error {
	u, err := url.Parse(hook)
	if err != nil {
		return errors.New("ALERT_WEBHOOK_URL is not a URL")
	}
	body, ct := []byte(text), "text/plain; charset=utf-8"
	switch h := u.Hostname(); {
	case h == "discord.com" || h == "discordapp.com":
		body, _ = json.Marshal(map[string]string{"content": text})
		ct = "application/json"
	case h == "hooks.slack.com":
		body, _ = json.Marshal(map[string]string{"text": text})
		ct = "application/json"
	}
	resp, err := marketHTTP.Post(hook, ct, bytes.NewReader(body))
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) { // the URL is a secret; keep it out of the log
			return ue.Err
		}
		return err
	}
	resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}
