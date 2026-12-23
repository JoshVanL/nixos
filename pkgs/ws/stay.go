package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// The user can name the account that is to stay the live login for a
// while (`ws account stay`). ws watch then says so, loudly and on the
// phone, for as long as another one is live: whether ws switched by
// itself, a session logged in, or the user did. It does not switch back:
// that is the user's call. A watch like this is ws's own, not a
// session's: a sandbox cannot see which account is live, and is stopped
// when it sits idle.

// stayEvery is how often it is said again while the wrong account is live.
const stayEvery = 15 * time.Minute

// stay is the account that is to be live, and until when; Told is when
// that it is not was last said.
type stay struct {
	Name  string `json:"name"`
	Until int64  `json:"until,omitempty"` // Unix seconds; 0 for until turned off
	Told  int64  `json:"told,omitempty"`
}

func (a accounts) stayPath() string { return filepath.Join(a.dir(), ".stay") }

// staying is the account that is to stay live; false for none, or one
// whose time is over, which is forgotten.
func (a accounts) staying(now time.Time) (stay, bool) {
	var s stay
	b, err := os.ReadFile(a.stayPath())
	if err != nil || json.Unmarshal(b, &s) != nil || s.Name == "" {
		return stay{}, false
	}
	if s.Until != 0 && !now.Before(time.Unix(s.Until, 0)) {
		_ = os.Remove(a.stayPath())
		return stay{}, false
	}
	return s, true
}

func (a accounts) setStay(s stay) error {
	if s.Name == "" {
		err := os.Remove(a.stayPath())
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return os.WriteFile(a.stayPath(), append(b, '\n'), 0o600)
}

// stayUntil reads when a stay ends: "24/12 12:00", "24/12/2026 12:00" or
// "12:00" (today, or tomorrow when that has passed), local time.
func stayUntil(s string, now time.Time) (time.Time, error) {
	s = strings.Join(strings.Fields(s), " ")
	for _, layout := range []string{"02/01/2006 15:04", "02/01 15:04", "15:04"} {
		t, err := time.ParseInLocation(layout, s, now.Location())
		if err != nil {
			continue
		}
		switch layout {
		case "02/01 15:04":
			day := t.Day()
			t = t.AddDate(now.Year(), 0, 0)
			if t.Day() != day {
				return time.Time{}, fmt.Errorf("%s is no day of this year", s)
			}
			if t.Before(now) {
				t = t.AddDate(1, 0, 0)
			}
		case "15:04":
			t = time.Date(now.Year(), now.Month(), now.Day(), t.Hour(), t.Minute(), 0, 0, now.Location())
			if !t.After(now) {
				t = t.AddDate(0, 0, 1)
			}
		}
		if !t.After(now) {
			return time.Time{}, fmt.Errorf("%s has passed", s)
		}
		return t, nil
	}
	return time.Time{}, fmt.Errorf("%q is not a time: 24/12 12:00, 24/12/2026 12:00 or 12:00", s)
}

// stayCheck is the watcher's: what to say now, "" for nothing. live is the
// profile of the live login, "" when it is none ws knows.
func (a accounts) stayCheck(live string, now time.Time) (title, body string) {
	s, ok := a.staying(now)
	if !ok {
		return "", ""
	}
	if live == s.Name {
		if s.Told != 0 {
			// Back on it: said once, and the next departure is said at once.
			s.Told = 0
			_ = a.setStay(s)
			return "Account is " + s.Name + " again", "The live Claude account is back on " + s.Name + "."
		}
		return "", ""
	}
	if now.Sub(time.Unix(s.Told, 0)) < stayEvery {
		return "", ""
	}
	s.Told = now.Unix()
	_ = a.setStay(s)
	is := live
	if is == "" {
		is = "one ws has no profile of"
		if e := a.liveEmail(); e != "" {
			is = e
		}
	}
	return "ACCOUNT SWITCHED OFF " + strings.ToUpper(s.Name), "THE LIVE CLAUDE ACCOUNT IS NOW " + strings.ToUpper(plain(is)) + ", NOT " + strings.ToUpper(s.Name) + ". ws account use " + s.Name + " goes back."
}
