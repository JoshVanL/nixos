package main

import (
	"net/url"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// What the watcher shows as desktop popups also goes to the user's phone,
// as Web Push to the ws pages on its home screen (push.go).

// phoneConfig is the phone settings of /etc/ws/config.json.
type phoneConfig struct {
	Enable bool   `json:"enable"`
	Listen string `json:"listen"` // where ws serve listens
	Cert   string `json:"cert"`   // a certificate and its key, to serve HTTPS itself; "" for plain HTTP
	Key    string `json:"key"`
	URL    string `json:"url"` // the pages' address from the phone; "" until it has one
	// Minutes without keyboard or mouse input before notifications other
	// than the urgent ones go to the phone too; 0 for always.
	IdleMinutes int `json:"idleMinutes"`
	// The redesign's keys for the phone's pages (try.go), all as today
	// when unset.
	Theme            string `json:"theme"`    // dark (today), beige or black
	TextSize         string `json:"textSize"` // regular (today) or large
	BottomBar        bool   `json:"bottomBar"`
	AllPushesNeedKey bool   `json:"allPushesNeedKey"`
	Animals          bool   `json:"animals"`
	Wide             bool   `json:"wide"`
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
	case !cfg.Enable || cfg.URL == "":
		return false
	case urgency == "critical" || cfg.IdleMinutes <= 0 || !known:
		return true
	}
	return idle >= time.Duration(cfg.IdleMinutes)*time.Minute
}

// phoneNote is a desktop popup as a notification for the phone. A tap on
// it opens the page of the row it is about: the one its title names, or
// for a reminder the one with its text. One about no row (an account's
// limit, sandboxes that stopped) opens the list.
func phoneNote(title, body string, rs []row) pushNote {
	n := pushNote{Title: title, Body: body, URL: "/"}
	for _, r := range rs {
		if r.Name() == title || (title == "Reminder" && r.Kind == "reminder" && r.Move == body) {
			n.URL = "/row?k=" + url.QueryEscape(rowKey(r))
			break
		}
	}
	return n
}
