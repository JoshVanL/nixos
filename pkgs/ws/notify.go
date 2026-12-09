package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// What the watcher shows as desktop popups also goes to the user's phone,
// through an ntfy server on this machine that the phone reads over Tailscale
// (modules/networking/ws-phone.nix). The text never leaves their own
// devices.

// phoneConfig is the phone settings of /etc/ws/config.json.
type phoneConfig struct {
	Enable bool   `json:"enable"`
	Listen string `json:"listen"` // where ws serve listens
	Cert   string `json:"cert"`   // a certificate and its key, to serve HTTPS itself; "" for plain HTTP
	Key    string `json:"key"`
	URL    string `json:"url"`  // the page's address from the phone; "" until Tailscale is set up
	Ntfy   string `json:"ntfy"` // where to publish notifications, on this machine
	Topic  string `json:"topic"`
	// A file with the ntfy logins (phoneSecrets): the token ws publishes
	// with, and the phone's user and password, for `ws phone` to show.
	Secrets string `json:"secrets"`
	// Minutes without keyboard or mouse input before notifications other
	// than the urgent ones go to the phone too; 0 for always.
	IdleMinutes int `json:"idleMinutes"`
}

// desktopIdle is how long the desktop has had no keyboard or mouse input,
// and false when that cannot be told (no X session).
func desktopIdle() (time.Duration, bool) {
	out, err := exec.Command("xprintidle").Output()
	if err != nil {
		return 0, false
	}
	ms, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	return time.Duration(ms) * time.Millisecond, err == nil
}

// toPhone reports whether a note of this urgency goes to the phone now:
// urgent ones always, the rest only when the user is not at the desk.
func toPhone(cfg phoneConfig, urgency string, idle time.Duration, known bool) bool {
	switch {
	case !cfg.Enable || cfg.Ntfy == "":
		return false
	case urgency == "critical" || cfg.IdleMinutes <= 0 || !known:
		return true
	}
	return idle >= time.Duration(cfg.IdleMinutes)*time.Minute
}

// ntfyMessage is a notification as ntfy takes it.
type ntfyMessage struct {
	Topic    string       `json:"topic"`
	Title    string       `json:"title"`
	Message  string       `json:"message"`
	Priority int          `json:"priority"`
	Click    string       `json:"click,omitempty"`
	Actions  []ntfyAction `json:"actions,omitempty"`
}

type ntfyAction struct {
	Action  string            `json:"action"` // view or http
	Label   string            `json:"label"`
	URL     string            `json:"url"`
	Method  string            `json:"method,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	Body    string            `json:"body,omitempty"`
	Clear   bool              `json:"clear,omitempty"`
}

// phoneMessage is a desktop popup as a notification for the phone. Tapping
// it opens the row's page; the snooze button acts without opening anything.
func phoneMessage(cfg phoneConfig, token, urgency, title, body string) ntfyMessage {
	m := ntfyMessage{Topic: cfg.Topic, Title: title, Message: body,
		Priority: map[string]int{"critical": 5, "normal": 3, "low": 2}[urgency]}
	if m.Topic == "" {
		m.Topic = "ws"
	}
	if m.Priority == 0 {
		m.Priority = 3
	}
	if cfg.URL == "" {
		return m
	}
	base := strings.TrimRight(cfg.URL, "/")
	m.Click = base + "/row?k=" + url.QueryEscape(title)
	m.Actions = []ntfyAction{
		{Action: "view", Label: "Open", URL: m.Click, Clear: true},
		{Action: "http", Label: "Snooze 1h", URL: base + "/do", Method: "POST", Clear: true,
			Headers: map[string]string{"Content-Type": "application/x-www-form-urlencoded"},
			Body:    url.Values{"token": {token}, "a": {"snooze"}, "k": {title}}.Encode()},
	}
	return m
}

// phoneSecrets are the ntfy logins, made on this machine when ntfy is set
// up (modules/networking/ws-phone.nix) and readable by the user only.
type phoneSecrets struct {
	Token    string `json:"ntfyToken"` // what ws publishes with
	User     string `json:"ntfyUser"`  // what the phone reads with
	Password string `json:"ntfyPassword"`
}

func loadPhoneSecrets(cfg phoneConfig) phoneSecrets {
	var s phoneSecrets
	if b, err := os.ReadFile(cfg.Secrets); err == nil {
		_ = json.Unmarshal(b, &s)
	}
	return s
}

// publish hands a notification to ntfy.
func publish(cfg phoneConfig, m ntfyMessage) error {
	b, _ := json.Marshal(m)
	req, err := http.NewRequest("POST", cfg.Ntfy, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if tok := loadPhoneSecrets(cfg).Token; tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("ntfy: %s", resp.Status)
	}
	return nil
}
