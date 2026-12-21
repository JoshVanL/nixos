package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A token that was rotated counts as changed instructions, so that
// running sessions are restarted onto it; and one GitHub rejects, one
// about to expire, or one whose file cannot be read is said in the list.
func TestTokens(t *testing.T) {
	dir := t.TempDir()
	home := t.TempDir()
	file := func(name, tok string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(tok+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	cfg := config{}
	cfg.Tokens = map[string]string{"GH_TOKEN": file("read-only", "old-token"), "GH_TOKEN_ORG": file("org", "org-token")}
	before := instructions(cfg, home)
	if again := instructions(cfg, home); again != before {
		t.Fatal("the fingerprint changes with nothing changed")
	}
	seen := tokenDigests(cfg)
	file("read-only", "new-token")
	after := instructions(cfg, home)
	if after == before || tokenDigests(cfg) == seen {
		t.Fatal("a rotated token does not make a running session out of date")
	}
	if strings.Contains(after, "new-token") || strings.Contains(tokenDigests(cfg), "new-token") {
		t.Fatal("a token is in the fingerprint")
	}
	if instructions(config{}, home) == before {
		t.Fatal("tokens do not count")
	}
	// A file that is missing or empty: nothing is to be restarted, since
	// a sandbox could not start again without it.
	if ok, _ := tokensReadable(cfg); !ok {
		t.Fatal("readable tokens read as missing")
	}
	file("org", "")
	if ok, name := tokensReadable(cfg); ok || name != "GH_TOKEN_ORG" {
		t.Fatalf("an empty token file: %v %q", ok, name)
	}
	file("org", "org-token")

	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	old := askToken
	defer func() { askToken = old }()
	answers := map[string]int{"new-token": 401, "org-token": 200}
	asked := map[string]int{}
	askToken = func(_ context.Context, tok string) (int, string, bool) {
		asked[tok]++
		if answers[tok] == 0 {
			return 0, "", false
		}
		return answers[tok], map[string]string{"org-token": "2026-12-24 09:00:00 UTC"}[tok], true
	}
	// Another service's secret is not sent to GitHub.
	cfg.Tokens["NPM_TOKEN"] = file("npm", "npm_secret")
	cfg.Tokens["GONE"] = filepath.Join(dir, "missing")
	states, unsure := checkTokens(cfg, nil)
	if unsure || asked["npm_secret"] != 0 || len(states) != 3 {
		t.Fatalf("%+v unsure=%v asked=%v", states, unsure, asked)
	}
	by := map[string]tokenState{}
	for _, s := range states {
		by[s.name] = s
	}
	if !by["GH_TOKEN"].rejected || by["GH_TOKEN_ORG"].rejected || by["GH_TOKEN_ORG"].expires.IsZero() || !by["GONE"].unreadable {
		t.Fatalf("%+v", states)
	}
	warn := strings.Join(tokenWarnings(states, now), "\n")
	on := by["GH_TOKEN_ORG"].expires.Local().Format("02/01/2006")
	for _, want := range []string{"rejects the token GH_TOKEN ", filepath.Join(dir, "read-only"), "GH_TOKEN_ORG that sandboxes are given expires on " + on, "The token GONE that sandboxes are given cannot be read"} {
		if !strings.Contains(warn, want) {
			t.Errorf("no %q in:\n%s", want, warn)
		}
	}
	// Past its date and not asked about since: said as expired.
	if w := strings.Join(tokenWarnings(states, now.Add(5*24*time.Hour)), "\n"); !strings.Contains(w, "GH_TOKEN_ORG that sandboxes are given expired on "+on) {
		t.Errorf("an expired token:\n%s", w)
	}
	// An answer that says nothing of the token (a fault at GitHub, no
	// network) keeps what was known, and asks again soon.
	answers["new-token"] = 502
	kept, unsure := checkTokens(cfg, states)
	if !unsure || len(kept) != 3 {
		t.Fatalf("after a 502: %+v unsure=%v", kept, unsure)
	}
	for _, s := range kept {
		if s.name == "GH_TOKEN" && !s.rejected {
			t.Error("a 502 took the token for working")
		}
	}
	answers["new-token"] = 0
	if kept, unsure = checkTokens(cfg, states); !unsure || len(kept) != 3 {
		t.Fatalf("with GitHub out of reach: %+v unsure=%v", kept, unsure)
	}
	// What was known is of that token: of another one, nothing is.
	file("read-only", "newer-token")
	if kept, _ = checkTokens(cfg, states); len(kept) != 2 {
		t.Fatalf("a new token with no answer yet: %+v", kept)
	}

	// Notified once for each time it is bad, in words the notification
	// cuts in the right place, and again only after it had worked.
	told := map[string]bool{}
	note := tokenNote(states, told)
	level, title, body := popup(note)
	if level != "critical" || title != "GitHub token rejected: GH_TOKEN, GONE" || !strings.HasPrefix(body, "sessions cannot read GitHub") || strings.ContainsAny(title+body, "()") {
		t.Errorf("the notification: %s %q %q", level, title, body)
	}
	if n := tokenNote(states, told); n != "" {
		t.Errorf("said twice: %q", n)
	}
	if n := tokenNote(kept, told); n != "" { // GH_TOKEN is not in it: nothing known, nothing forgotten
		t.Errorf("said again with nothing known: %q", n)
	}
	fine := []tokenState{{name: "GH_TOKEN"}}
	_ = tokenNote(fine, told)
	if n := tokenNote(states, told); !strings.Contains(n, "GH_TOKEN") {
		t.Error("not said again after it had worked")
	}
	// One that is fine and far from expiring: nothing is said.
	if w := tokenWarnings([]tokenState{{name: "GH_TOKEN", expires: now.Add(90 * 24 * time.Hour)}, {name: "X"}}, now); len(w) != 0 {
		t.Errorf("%v", w)
	}
}
