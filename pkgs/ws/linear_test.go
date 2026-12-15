package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Linear's answer becomes intake items: keyed by Linear's own ids, only
// the teams that count, only links into the user's workspace, and the
// key goes out bare in the header and nowhere else.
func TestLinearIntake(t *testing.T) {
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "read")
	if err := os.WriteFile(keyFile, []byte("lin_api_secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	answer, status, header := "", http.StatusOK, ""
	var asked struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header = r.Header.Get("Authorization")
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &asked)
		w.Header().Set("X-RateLimit-Requests-Remaining", "2487")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, answer)
	}))
	defer srv.Close()
	left := ""
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	wsFile := filepath.Join(dir, "workspace")
	if err := os.WriteFile(wsFile, []byte("acme\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	src := linearSource{cfg: linearConfig{Enable: true, WorkspaceFile: wsFile, ReadKeyFile: keyFile, Projects: true},
		api: srv.URL, now: func() time.Time { return now }, left: func(l string) { left = l }}

	answer = `{"data":{"viewer":{"assignedIssues":{"nodes":[
		{"id":"11111111-aaaa-bbbb-cccc-000000000001","identifier":"ENG-12","title":"Fix the \u001b[31mretry\u001b[0m count","url":"https://linear.app/acme/issue/ENG-12/fix"},
		{"id":"11111111-aaaa-bbbb-cccc-000000000002","identifier":"OPS-3","title":"Another team's","url":"https://linear.app/acme/issue/OPS-3/x"},
		{"id":"11111111-aaaa-bbbb-cccc-000000000003","identifier":"ENG-13","title":"Link elsewhere","url":"https://linear.app/other/issue/ENG-13/x"},
		{"id":"not an id","identifier":"ENG-14","title":"No id","url":"https://linear.app/acme/issue/ENG-14/x"}]}},
		"projects":{"nodes":[{"id":"22222222-aaaa-bbbb-cccc-000000000001","name":"Workflows GA","url":"https://linear.app/acme/project/workflows-ga-272f50ef9250"}]}}}`
	items, err := src.Intake(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if header != "lin_api_secret" {
		t.Errorf("the key as sent: %q", header)
	}
	if left != "2487" {
		t.Errorf("what is left: %q", left)
	}
	if asked.Variables["since"] != "2026-11-15T10:00:00Z" || asked.Variables["projects"] != true || !strings.Contains(asked.Query, "isMe") {
		t.Errorf("asked: %v", asked.Variables)
	}
	if len(items) != 4 {
		t.Fatalf("items: %+v", items)
	}
	if it := items[0]; it.Key != "linear issue 11111111-aaaa-bbbb-cccc-000000000001" || it.URL != "https://linear.app/acme/issue/ENG-12/fix" || !strings.HasPrefix(it.Text, "ENG-12: Fix the ") || it.From != "linear, assigned to you" {
		t.Errorf("the issue: %+v", it)
	}
	if it := items[2]; it.Key != "linear issue 11111111-aaaa-bbbb-cccc-000000000003" || it.URL != "" {
		t.Errorf("a link out of the workspace was kept: %+v", it)
	}
	if it := items[3]; it.Key != "linear project 22222222-aaaa-bbbb-cccc-000000000001" || it.Text != "Project: Workflows GA" || it.From != "linear, a project you lead" {
		t.Errorf("the project: %+v", it)
	}
	// On the list: once each, and no escape sequence of a title survives.
	var l intakeList
	if !l.takeIn(items, nil, now) || len(l.Items) != 4 || strings.ContainsRune(l.Items[0].Text, 0x1b) {
		t.Fatalf("taken in: %+v", l.Items)
	}
	if l.takeIn(items, nil, now) {
		t.Error("taken in twice")
	}
	// Without projects, none are asked for or taken.
	src.cfg.Projects = false
	if items, err = src.Intake(context.Background()); err != nil || len(items) != 3 || asked.Variables["projects"] != false {
		t.Errorf("without projects: %v %v", items, err)
	}

	// What goes wrong is said without the key in it.
	for _, c := range []struct {
		status int
		answer string
		want   string
	}{
		{http.StatusTooManyRequests, `{"errors":[{"message":"slow down","extensions":{"code":"RATELIMITED"}}]}`, "allowance"},
		{http.StatusOK, `{"errors":[{"message":"slow down","extensions":{"code":"RATELIMITED"}}]}`, "allowance"},
		{http.StatusUnauthorized, `{"errors":[{"message":"Authentication required"}]}`, "refused the key"},
		{http.StatusOK, `{"data":null,"errors":[{"message":"Cannot query field \"x\""}]}`, "Cannot query field"},
		{http.StatusBadGateway, `oops`, "HTTP 502"},
		{http.StatusOK, `not json`, "not what was asked for"},
	} {
		status, answer = c.status, c.answer
		_, err := src.Intake(context.Background())
		if err == nil || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), "lin_api_secret") {
			t.Errorf("%d %s: %v", c.status, c.answer, err)
		}
	}
	// A server that is not there, and a key file that holds no key.
	gone := src
	gone.api = "http://127.0.0.1:1/graphql"
	if _, err := gone.Intake(context.Background()); err == nil || strings.Contains(err.Error(), "lin_api_secret") {
		t.Errorf("no server: %v", err)
	}
	for _, bad := range []string{"", "two words", "line\nline"} {
		if err := os.WriteFile(keyFile, []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := src.Intake(context.Background()); err == nil {
			t.Errorf("a key file holding %q was taken", bad)
		}
	}
	// A workspace file that holds no name: nothing is asked, so that
	// links are not taken more widely than was meant. With none set,
	// any link on linear.app counts.
	if err := os.WriteFile(keyFile, []byte("lin_api_secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	status, answer = http.StatusOK, `{"data":{"viewer":{"assignedIssues":{"nodes":[{"id":"11111111-aaaa-bbbb-cccc-000000000009","identifier":"X-1","title":"t","url":"https://linear.app/other/issue/X-1/t"}]}}}}`
	if err := os.WriteFile(wsFile, []byte("two words"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := src.Intake(context.Background()); err == nil {
		t.Error("asked with a workspace file that holds no name")
	}
	src.cfg.WorkspaceFile = ""
	if items, err := src.Intake(context.Background()); err != nil || len(items) != 1 || items[0].URL == "" {
		t.Errorf("with no workspace file: %v %v", items, err)
	}
	src.cfg.ReadKeyFile = ""
	if _, err := src.Intake(context.Background()); err == nil {
		t.Error("asked with no key file")
	}
}

// One source cannot fill the list, and what it could not add is not
// counted as seen: it comes in when there is room.
func TestIntakeSourceCap(t *testing.T) {
	now := time.Now()
	var items []sourceItem
	for i := 0; i < intakeSource+5; i++ {
		items = append(items, sourceItem{Key: "linear issue " + strings.Repeat("a", 8) + string(rune('a'+i%26)) + string(rune('a'+i/26)), Text: "one", From: "linear, assigned to you"})
	}
	var l intakeList
	l.takeIn(items, nil, now)
	if len(l.Items) != intakeSource {
		t.Fatalf("%d on the list", len(l.Items))
	}
	// Another source still has room.
	if !l.takeIn([]sourceItem{{Key: "issue o/r#1", Text: "o/r#1: x", From: "github, assigned to you"}}, nil, now) {
		t.Fatal("a second source had no room")
	}
	l.done(now, l.Items[0].N, l.Items[1].N)
	l.takeIn(items, nil, now)
	n := 0
	for _, it := range l.Items {
		if it.From == "linear, assigned to you" {
			n++
		}
	}
	if n != intakeSource {
		t.Fatalf("after room was made: %d", n)
	}
}

// The config turns Linear on as one more source, and ws source shows how
// each stands.
func TestSourcesFromConfig(t *testing.T) {
	var cfg config
	if as := askers(cfg); len(as) != 1 || as[0].src.Name() != "github" {
		t.Fatalf("with no Linear: %d", len(as))
	}
	cfg.Sources.Linear = linearConfig{Enable: true, PollMinutes: 20}
	as := askers(cfg)
	if len(as) != 2 || as[1].src.Name() != "linear" || as[1].src.Every() != 20*time.Minute {
		t.Fatalf("with Linear: %d", len(as))
	}
	cfg.Sources.Linear.PollMinutes = 0
	if askers(cfg)[1].src.Every() != linearEvery {
		t.Error("the usual interval")
	}
	now := time.Now()
	as[1].at, as[1].err, as[1].left = now.Add(-time.Minute), "Linear refused the key", "2400"
	ns := notes(as)
	if len(ns) != 2 || ns[1].Name != "linear" || ns[1].Err == "" || ns[1].OK != 0 {
		t.Fatalf("notes: %+v", ns)
	}
	if line := ns[1].line(now); !strings.Contains(line, "last answered never") || !strings.Contains(line, "failing: Linear refused the key") || !strings.Contains(line, "2400 requests left") {
		t.Errorf("line: %q", line)
	}
	statePath := filepath.Join(t.TempDir(), "state.json")
	noted = nil
	noteSources(statePath, as)
	if b, err := os.ReadFile(sourcesPath(statePath)); err != nil || !strings.Contains(string(b), `"linear"`) {
		t.Fatalf("written: %s %v", b, err)
	}
}
