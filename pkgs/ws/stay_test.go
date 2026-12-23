package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAccountStay(t *testing.T) {
	home := t.TempDir()
	a := accounts{home: home}
	_ = os.MkdirAll(a.dir(), 0o700)
	now := time.Date(2026, 12, 23, 13, 0, 0, 0, time.Local)

	if title, _ := a.stayCheck("work", now); title != "" {
		t.Errorf("with nothing watched: %q", title)
	}
	until, err := stayUntil("24/12 12:00", now)
	if err != nil || !until.Equal(time.Date(2026, 12, 24, 12, 0, 0, 0, time.Local)) {
		t.Fatalf("until: %v %v", until, err)
	}
	if u, err := stayUntil("12:00", now); err != nil || !u.Equal(until) {
		t.Errorf("a time alone, already passed today: %v %v", u, err)
	}
	if u, err := stayUntil("24/12/2026  12:00", now); err != nil || !u.Equal(until) {
		t.Errorf("with the year: %v %v", u, err)
	}
	for _, bad := range []string{"", "tomorrow", "22/12/2026 12:00", "32/12 12:00"} {
		if _, err := stayUntil(bad, now); err == nil {
			t.Errorf("%q was taken for a time to come", bad)
		}
	}
	if err := a.setStay(stay{Name: "personal", Until: until.Unix()}); err != nil {
		t.Fatal(err)
	}
	// On it: nothing said.
	if title, _ := a.stayCheck("personal", now); title != "" {
		t.Errorf("while it is live: %q", title)
	}
	// Off it: said at once, in capitals, then every 15 minutes.
	title, body := a.stayCheck("work", now)
	if title != "ACCOUNT SWITCHED OFF PERSONAL" || !strings.Contains(body, "NOW WORK") || !strings.Contains(body, "ws account use personal") {
		t.Errorf("off it: %q %q", title, body)
	}
	if title, _ := a.stayCheck("work", now.Add(5*time.Minute)); title != "" {
		t.Errorf("said again after 5 minutes: %q", title)
	}
	if title, _ := a.stayCheck("work", now.Add(16*time.Minute)); title == "" {
		t.Error("not said again after 16 minutes")
	}
	// A login ws has no profile of is the wrong one too.
	if title, body := a.stayCheck("", now.Add(40*time.Minute)); title == "" || !strings.Contains(body, "NO PROFILE") {
		t.Errorf("an unknown login: %q %q", title, body)
	}
	// Back on it: said once, and a new departure is said at once.
	if title, _ := a.stayCheck("personal", now.Add(41*time.Minute)); title != "Account is personal again" {
		t.Errorf("back on it: %q", title)
	}
	if title, _ := a.stayCheck("personal", now.Add(42*time.Minute)); title != "" {
		t.Errorf("said twice: %q", title)
	}
	if title, _ := a.stayCheck("work", now.Add(43*time.Minute)); title == "" {
		t.Error("a second departure waited")
	}
	// Past its time: over, and forgotten.
	if title, _ := a.stayCheck("work", until.Add(time.Minute)); title != "" {
		t.Errorf("after its time: %q", title)
	}
	if _, err := os.Stat(filepath.Join(a.dir(), ".stay")); !os.IsNotExist(err) {
		t.Error("it is still kept after its time")
	}
	// Turned off.
	_ = a.setStay(stay{Name: "personal"})
	if err := a.setStay(stay{}); err != nil {
		t.Fatal(err)
	}
	if _, ok := a.staying(now); ok {
		t.Error("still watched after --off")
	}
}

func TestStayUntilNoSuchDay(t *testing.T) {
	now := time.Date(2027, 1, 10, 9, 0, 0, 0, time.Local)
	if at, err := stayUntil("29/02 10:00", now); err == nil {
		t.Errorf("29/02 in a year without one: %s", at)
	}
	if _, err := stayUntil("28/02 10:00", now); err != nil {
		t.Error(err)
	}
}
