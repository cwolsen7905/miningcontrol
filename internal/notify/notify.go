// Package notify sends alert messages to a webhook.
package notify

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"
)

var httpClient = &http.Client{Timeout: 15 * time.Second}

// Kind names the service a webhook address belongs to.
func Kind(hook string) string {
	u, err := url.Parse(hook)
	if hook == "" || err != nil {
		return ""
	}
	switch u.Hostname() {
	case "discord.com", "discordapp.com":
		return "Discord"
	case "hooks.slack.com":
		return "Slack"
	}
	return "webhook"
}

// Send posts Discord or Slack JSON when the URL is theirs, else plain
// text, which is what ntfy expects.
func Send(hook, text string) error {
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
	resp, err := httpClient.Post(hook, ct, bytes.NewReader(body))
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
