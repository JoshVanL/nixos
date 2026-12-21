package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// groupRows is one row for each group and reason, with ties in a group.
func groupRows(now time.Time) []row {
	old := now.Add(-3 * time.Hour)
	days := now.Add(-50 * time.Hour)
	return []row{
		// More: needs the user, for none of the three reasons.
		{Kind: "session", Workspace: "plain", Sandbox: "plain", Level: act, Since: old, Eff: "asking", Line: "which way?", Do: "decide", Pri: priNormal},
		{Kind: "session", Workspace: "reads", Sandbox: "reads", Level: turn, Since: now.Add(-time.Hour), Eff: "review", Line: "a plan to read", Do: "read", Pri: priNormal},
		// Priority: high by Linear, and urgent set by the user.
		{Kind: "session", Workspace: "linear", Sandbox: "linear", Level: act, Since: old, Eff: "asking", Line: "name?", Do: "decide", Pri: priHigh, PriWhy: "Linear has ENG-7 as high"},
		{Kind: "session", Workspace: "mine", Sandbox: "mine", Level: act, Since: old, Eff: "asking", Line: "ship?", Do: "decide", Pri: priUrgent, PriSet: true},
		// Work waits: something to push, and other pull requests on it.
		{Kind: "session", Workspace: "pushes", Sandbox: "pushes", Level: turn, Since: old, Eff: "review", Line: "fix ready", Do: "push", Push: []pushSpec{{Clone: "c"}}, Pri: priNormal},
		{Kind: "github", PR: "o/base#1", Level: turn, State: "review", Since: now.Add(-2 * time.Hour), Unblocks: 2, Pri: priNormal, Reason: "Review requested by @sam"},
		// Someone waits: two days, on someone else's pull request, which
		// is also at high priority: the first reason is the one shown.
		{Kind: "github", PR: "o/r#9", Level: turn, State: "review", Since: days, Pri: priHigh, PriWhy: "someone has waited 2d for you", Reason: "Review requested by @nadia-k"},
		// Working: not in the Inbox at all.
		{Kind: "session", Workspace: "busy", Sandbox: "busy", Level: working, State: "busy", Since: now},
	}
}

func TestInboxGroups(t *testing.T) {
	now := time.Now()
	rs := groupRows(now)
	for _, c := range []struct {
		name        string
		step        string
		group       int
		why, detail string
	}{
		{"plain", "decide", groupMore, "", ""},
		{"linear", "decide", groupWaiting, whyPriority, "Linear has ENG-7 as high"},
		{"mine", "decide", groupWaiting, whyPriority, "set by you"},
		{"pushes", "push", groupWaiting, whyWork, "staged to push"},
		{"o/base#1", "review", groupWaiting, whyWork, "2 pull requests wait on it"},
		{"reads", "read", groupMore, "", ""},
		{"o/r#9", "review", groupWaiting, whySomeone, "@nadia-k has waited 2d"},
	} {
		for _, r := range rs {
			if r.Name() != c.name {
				continue
			}
			g, why, detail := inboxGroup(r, nil, c.step, false, now)
			if g != c.group || why != c.why || detail != c.detail {
				t.Errorf("%s: group %d, %q, %q; want %d, %q, %q", c.name, g, why, detail, c.group, c.why, c.detail)
			}
		}
	}
	// A project's row, with a pull request under it that someone waits on.
	lead := row{Kind: "session", Workspace: "proj", Sandbox: "proj", Project: "proj", Lead: true, Level: turn, Pri: priNormal}
	kid := row{Kind: "github", PR: "o/r#4", Parent: "proj", State: "reply", Level: yours, Since: now.Add(-30 * time.Hour), Reason: "@li replied"}
	if g, why, detail := inboxGroup(lead, []row{kid}, "reply", false, now); g != groupWaiting || why != whySomeone || detail != "o/r#4: @li has waited 1d" {
		t.Errorf("under a project: %d %q %q", g, why, detail)
	}
	// Not for one the user set aside: snoozed, waiting for GitHub, or
	// not needing them.
	for _, aside := range []func(*row){func(k *row) { k.Level = quiet }, func(k *row) { k.SnoozedUntil = now.Add(time.Hour) }, func(k *row) { k.Waits = true }} {
		k := kid
		k.Unblocks = 3
		aside(&k)
		if g, why, _ := inboxGroup(lead, []row{k}, "decide", false, now); g != groupMore {
			t.Errorf("a pull request set aside puts its project in group %d (%s)", g, why)
		}
	}
	// One pull request waits; two wait.
	one := row{Kind: "github", PR: "o/b#2", Level: turn, State: "review", Since: now, Unblocks: 1}
	if _, _, detail := inboxGroup(one, nil, "review", false, now); detail != "1 pull request waits on it" {
		t.Errorf("one waiting: %q", detail)
	}
	// A login with an underscore is named whole.
	under := row{Kind: "github", PR: "o/u#3", Level: turn, State: "review", Since: now.Add(-30 * time.Hour), Reason: "Review requested by @nadia_acme"}
	if _, _, detail := inboxGroup(under, nil, "review", false, now); detail != "@nadia_acme has waited 1d" {
		t.Errorf("a login with an underscore: %q", detail)
	}
	// A long detail is cut in the row, so that what the row says of
	// itself keeps its place.
	if segs := groupSegs(whyPriority, strings.Repeat("long ", 30)); len([]rune(segs[1].text)) > groupDetail {
		t.Errorf("a detail %d long", len([]rune(segs[1].text)))
	}
	// Stuck rows are a group of their own only once they are moved.
	st := row{Kind: "session", Workspace: "s", Sandbox: "s", Level: act, Stuck: &stuck{Screen: "Resume?"}, Pri: priNormal}
	if g, _, _ := inboxGroup(st, nil, "decide", false, now); g != groupMore {
		t.Errorf("a stuck row before stuck rows move: group %d", g)
	}
	if g, why, detail := inboxGroup(st, nil, "decide", true, now); g != groupStuck || why != stuckWord || detail != "Resume?" {
		t.Errorf("a stuck row once they move: %d %q %q", g, why, detail)
	}

	// The list: what waits on the user first, in today's order inside
	// each group, each with its reason; then the rest as it was.
	on, _ := screen{now: now, width: 120, view: "inbox", groups: true}.inbox(rs, nil)
	text := strings.Join(on, "\n")
	order := []string{"mine", "linear", "o/r#9", "o/base#1", "pushes", "plain", "reads"}
	at := 0
	for _, name := range order {
		i := strings.Index(text[at:], " "+name+" ")
		if i < 0 {
			t.Fatalf("%s missing or out of order in:\n%s", name, text)
		}
		at += i
	}
	for _, want := range []string{"Someone waits · @nadia-k has waited 2d", "Work waits · 2 pull requests wait on it", "Work waits · staged to push", "Priority · Linear has ENG-7 as high", "Priority · set by you"} {
		if !strings.Contains(text, want) {
			t.Errorf("no %q in:\n%s", want, text)
		}
	}
	if !strings.HasPrefix(on[0], "5 waiting on you · 2 more") {
		t.Errorf("the header: %q", on[0])
	}
	if strings.Contains(text, "busy") && strings.Contains(text, " busy ") {
		t.Errorf("a working row in the Inbox:\n%s", text)
	}
	// The header's counts add up to the rows listed.
	rows := 0
	for _, l := range on {
		if strings.Contains(l, " ● ") || strings.Contains(l, " ? ") {
			rows++
		}
	}
	if rows != 7 {
		t.Errorf("%d rows listed, want 7:\n%s", rows, text)
	}

	// With the key off, the Inbox is what it was: no reason, no new
	// header, and today's order.
	off, _ := screen{now: now, width: 120, view: "inbox"}.inbox(rs, nil)
	offText := strings.Join(off, "\n")
	for _, no := range []string{whySomeone, whyWork, "Priority ·", "waiting on you"} {
		if strings.Contains(offText, no) {
			t.Errorf("%q with the key off:\n%s", no, offText)
		}
	}
	if off[0] != (screen{now: now, width: 120, view: "inbox"}).summary(counts(rs)) {
		t.Errorf("the header with the key off: %q", off[0])
	}
	// Inside a group the order is today's: the same rows in the same
	// order as with the key off, for each group taken alone.
	pos := func(text, name string) int { return strings.Index(text, " "+name+" ") }
	for _, pair := range [][2]string{{"mine", "linear"}, {"o/r#9", "o/base#1"}, {"o/base#1", "pushes"}, {"plain", "reads"}} {
		if (pos(text, pair[0]) < pos(text, pair[1])) != (pos(offText, pair[0]) < pos(offText, pair[1])) {
			t.Errorf("%s and %s change places inside their group", pair[0], pair[1])
		}
	}
	// An empty Inbox says so once.
	empty, _ := screen{now: now, width: 120, view: "inbox", groups: true}.inbox(rs[7:], nil)
	if n := strings.Count(strings.Join(empty, "\n"), "Nothing needs you"); n != 2 {
		// Today's summary says it, and the list says it: as with the key off.
		was, _ := screen{now: now, width: 120, view: "inbox"}.inbox(rs[7:], nil)
		if strings.Join(empty, "\n") != strings.Join(was, "\n") {
			t.Errorf("an empty Inbox differs with the key on:\n%s", strings.Join(empty, "\n"))
		}
	}
	// At 80 columns no row is wider than the terminal.
	narrow, _ := screen{now: now, width: 80, view: "inbox", groups: true}.inbox(rs, nil)
	for _, l := range narrow {
		if visible(l) > 80 {
			t.Errorf("%d wide at 80 columns: %q", visible(l), l)
		}
	}

	// ws --json says the group and why, with the key on only.
	conf := filepath.Join(t.TempDir(), "config.json")
	t.Setenv("WS_CONFIG", conf)
	groupsOf := func() map[string]any {
		var out bytes.Buffer
		if err := writeJSON(&out, rs, now); err != nil {
			t.Fatal(err)
		}
		var js []map[string]any
		_ = json.Unmarshal(out.Bytes(), &js)
		got := map[string]any{}
		for _, j := range js {
			if g, ok := j["group"]; ok {
				got[j["name"].(string)] = []any{g, j["group_why"]}
			}
		}
		return got
	}
	_ = os.WriteFile(conf, []byte(`{}`), 0o644)
	if got := groupsOf(); len(got) != 0 {
		t.Errorf("groups in the JSON with the key off: %v", got)
	}
	_ = os.WriteFile(conf, []byte(`{"inbox":{"groups":true}}`), 0o644)
	got := groupsOf()
	if len(got) != 7 || got["o/r#9"].([]any)[0] != float64(groupWaiting) || got["o/r#9"].([]any)[1] != "Someone waits · @nadia-k has waited 2d" || got["plain"].([]any)[0] != float64(groupMore) {
		t.Errorf("groups in the JSON: %v", got)
	}
}

// The phone's Inbox lists the same rows in the same order as the
// terminal's, each card saying why it is there; with the key off it is
// the page it was.
func TestServeGroups(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	conf := filepath.Join(t.TempDir(), "config.json")
	t.Setenv("WS_CONFIG", conf)
	now := time.Now()
	rs := groupRows(now)
	writeSnapshot(snapshot{At: now, Rows: rs})
	s := &server{w: world{root: root, statePath: filepath.Join(root, "state.json")}, token: "tok", run: func(args ...string) (string, error) { return "", nil }}
	h := s.handler()
	page := func() string {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/?v=inbox", nil)
		req.AddCookie(&http.Cookie{Name: phoneCookie, Value: "tok"})
		h.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("the Inbox page: %d", rec.Code)
		}
		return rec.Body.String()
	}
	_ = os.WriteFile(conf, []byte(`{}`), 0o644)
	off := page()
	for _, no := range []string{whySomeone, whyWork, "waiting on you"} {
		if strings.Contains(off, no) {
			t.Errorf("%q on the phone with the key off", no)
		}
	}
	_ = os.WriteFile(conf, []byte(`{"inbox":{"groups":true}}`), 0o644)
	on := page()
	for _, want := range []string{"5 waiting on you", "2 more", "Someone waits · @nadia-k has waited 2d", "Work waits · staged to push · fix ready", "Priority · set by you"} {
		if !strings.Contains(on, want) {
			t.Errorf("no %q on the phone's Inbox", want)
		}
	}
	// The same order as the terminal's.
	term, _ := screen{now: now, width: 120, view: "inbox", groups: true}.inbox(rs, nil)
	text := strings.Join(term, "\n")
	at, was := 0, 0
	for _, name := range []string{"mine", "linear", "o/r#9", "o/base#1", "pushes", "plain", "reads"} {
		i, j := strings.Index(on[at:], ">"+name+"<"), strings.Index(text[was:], " "+name+" ")
		if i < 0 || j < 0 {
			t.Fatalf("%s out of order on the phone (%d) or the terminal (%d)", name, i, j)
		}
		at, was = at+i, was+j
	}
}

// ws --json gives the group the Inbox gives: by the step worked out with
// the workspace looked into, only for rows the Inbox lists, and for a
// reminder that is due as for the rest.
func TestGroupJSONMatchesInbox(t *testing.T) {
	now := time.Now()
	root := t.TempDir()
	conf := filepath.Join(t.TempDir(), "config.json")
	t.Setenv("WS_CONFIG", conf)
	_ = os.WriteFile(conf, []byte(`{"inbox":{"groups":true}}`), 0o644)
	// A session that named no step, with a review staged in its workspace.
	_ = os.MkdirAll(filepath.Join(root, "staged", "pr7-review"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "staged", "pr7-review", "review.md"), []byte("a review\n"), 0o644)
	rs := []row{
		{Kind: "session", Workspace: "staged", Sandbox: "staged", Level: turn, Eff: "review", Line: "review written", Since: now, Pri: priNormal},
		{Kind: "session", Workspace: "proj", Sandbox: "proj", Project: "proj", Lead: true, Level: act, Eff: "asking", Since: now, Pri: priNormal},
		{Kind: "github", PR: "o/r#4", Parent: "proj", Project: "proj", State: "reply", Level: yours, Since: now, Pri: priNormal},
		{Kind: "reminder", Reminder: "r1", State: "reminder", Level: act, Since: now.Add(-time.Minute), Move: "send the abstract"},
	}
	step := stepOf(rs[0], nil, root)
	var out bytes.Buffer
	if err := writeJSON(&out, rs, now, root); err != nil {
		t.Fatal(err)
	}
	var js []map[string]any
	_ = json.Unmarshal(out.Bytes(), &js)
	by := map[string]map[string]any{}
	for _, j := range js {
		by[j["name"].(string)] = j
	}
	wantGroup, wantWhy, wantDetail := inboxGroup(rs[0], nil, step, false, now)
	if got := by["staged"]; got["group"] != float64(wantGroup) || got["group_why"] != groupWhy(wantWhy, wantDetail) && !(wantWhy == "" && got["group_why"] == nil) {
		t.Errorf("staged: %v %v, the Inbox has %d %q (step %s)", got["group"], got["group_why"], wantGroup, groupWhy(wantWhy, wantDetail), step)
	}
	if _, has := by["o/r#4"]["group"]; has {
		t.Error("a row listed under its project has a group of its own")
	}
	if by["r1"]["group"] != float64(groupMore) {
		t.Errorf("a reminder that is due: %v", by["r1"]["group"])
	}
}
