package main

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func mins(ms int64) int { return int(time.Duration(ms) * time.Millisecond / time.Minute) }

// watchFlow looks at one row every five minutes from one time to another,
// as the watcher does every few seconds, and returns the spans that ended.
func watchFlow(t *testing.T, f *flower, r row, from, to time.Time) (out []span) {
	t.Helper()
	for when := from; !when.After(to); when = when.Add(5 * time.Minute) {
		spans, save := f.observe([]row{r}, "", when)
		if save {
			if err := f.save(spans); err != nil {
				t.Fatal(err)
			}
		}
		out = append(out, spans...)
	}
	return out
}

// A row's time is split by what it waited on; a restart of the watcher
// goes on counting what was open; a stretch over midnight is cut there.
func TestFlowSpans(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.json")
	t0 := time.Date(2026, 12, 14, 10, 0, 0, 0, time.Local)
	at := func(min int) time.Time { return t0.Add(time.Duration(min) * time.Minute) }
	busy := row{Kind: "session", Workspace: "a", State: "busy", Level: working, TaskOf: "docs"}
	asks := row{Kind: "session", Workspace: "a", State: "idle", Level: act, Do: "decide", TaskOf: "docs"}
	onCI := row{Kind: "session", Workspace: "a", State: "idle", Level: waiting, On: "ci", TaskOf: "docs"}
	quietRow := row{Kind: "session", Workspace: "a", State: "-", Level: quiet, TaskOf: "docs"}

	f := &flower{statePath: statePath}
	if s := watchFlow(t, f, busy, at(0), at(25)); len(s) != 0 {
		t.Fatalf("nothing changed, yet: %+v", s)
	}
	s := watchFlow(t, f, asks, at(30), at(70))
	if len(s) != 1 || s[0].Phase != "session" || mins(s[0].Ms) != 30 || s[0].Project != "docs" {
		t.Fatalf("after 30 minutes of work: %+v", s)
	}
	// The watcher restarts: what was open is carried on.
	f = &flower{statePath: statePath}
	s = watchFlow(t, f, onCI, at(75), at(75))
	if len(s) != 1 || s[0].Phase != "you:decide" || mins(s[0].Ms) != 45 || s[0].Wait != at(30).UnixMilli() {
		t.Fatalf("after 45 minutes on the user, over a restart: %+v", s)
	}
	// Over midnight: cut there, then ended.
	next := time.Date(2026, 12, 15, 1, 0, 0, 0, time.Local)
	watchFlow(t, f, onCI, at(80), next.Add(-5*time.Minute))
	s = watchFlow(t, f, quietRow, next, next)
	if len(s) != 1 || s[0].Phase != "ci" || mins(s[0].Ms) != 60 {
		t.Fatalf("after midnight: %+v", s)
	}
	if len(f.open) != 0 {
		t.Fatalf("a quiet row is still counted: %+v", f.open)
	}
	spans := loadFlow(flowPath(statePath), time.Time{})
	if len(spans) != 4 || time.UnixMilli(spans[2].At) != dayOf(next) {
		t.Fatalf("the log: %+v", spans)
	}

	tl := tallyFlow(spans, map[string]openSpan{"b": {Phase: "you:post", Since: next.Add(-20 * time.Minute).UnixMilli(), Wait: next.Add(-20 * time.Minute).UnixMilli()}}, next)
	if mins(tl.Days["session"]) != 30 || mins(tl.Days["you:decide"]) != 45 || mins(tl.Days.you()) != 65 || mins(tl.Today["ci"]) != 60 || mins(tl.Today["you:post"]) != 20 {
		t.Fatalf("totals: %+v", tl)
	}
	if mins(tl.Projects["docs"]["session"]) != 30 || mins(tl.Projects[""]["you:post"]) != 20 {
		t.Fatalf("by project: %+v", tl.Projects)
	}
	// The wait still running has no length yet.
	if tl.Waits != 1 || mins(tl.MedianWait) != 45 {
		t.Fatalf("waits: %d, median %d", tl.Waits, mins(tl.MedianWait))
	}
	page := strings.Join(screen{now: next, width: 100}.flowLines(&tl), "\n")
	for _, want := range []string{"waiting on you", "1h 5m", "decide 45m", "with sessions", "on CI", "median"} {
		if !strings.Contains(page, want) {
			t.Errorf("no %q in:\n%s", want, page)
		}
	}
	if line := flowLine(tl.Projects["docs"]); !strings.Contains(line, "on you 45m") || !strings.Contains(line, "with sessions 30m") {
		t.Errorf("the project's line: %q", line)
	}
	t.Log("\n" + page)

	// Old spans are dropped; the rest stay.
	trimFlow(flowPath(statePath), next.Add(flowKeep-30*time.Minute))
	if left := loadFlow(flowPath(statePath), time.Time{}); len(left) != 1 {
		t.Fatalf("after the trim: %+v", left)
	}
}

// One wait on the user is one wait, over midnight and over a change of
// step: the median is of whole waits.
func TestFlowWholeWaits(t *testing.T) {
	f := &flower{statePath: filepath.Join(t.TempDir(), "state.json")}
	start := time.Date(2026, 12, 14, 18, 0, 0, 0, time.Local)
	look := row{Kind: "session", Workspace: "a", State: "idle", Level: act}
	post := row{Kind: "session", Workspace: "a", State: "idle", Level: act, Do: "decide"}
	gone := row{Kind: "session", Workspace: "a", State: "-", Level: quiet}
	watchFlow(t, f, look, start, start.Add(2*time.Hour-5*time.Minute))
	watchFlow(t, f, post, start.Add(2*time.Hour), start.Add(14*time.Hour-5*time.Minute))
	watchFlow(t, f, gone, start.Add(14*time.Hour), start.Add(14*time.Hour))
	spans := loadFlow(flowPath(f.statePath), time.Time{})
	if len(spans) != 3 {
		t.Fatalf("pieces: %+v", spans)
	}
	tl := tallyFlow(spans, nil, start.Add(15*time.Hour))
	if tl.Waits != 1 || mins(tl.MedianWait) != 14*60 {
		t.Fatalf("%d waits, median %d minutes: want one of 14 hours", tl.Waits, mins(tl.MedianWait))
	}
}

// While the machine was off no session worked: a session's stretch ends
// at the last look. What waited on the user went on waiting.
func TestFlowMachineOff(t *testing.T) {
	f := &flower{statePath: filepath.Join(t.TempDir(), "state.json")}
	evening := time.Date(2026, 12, 14, 17, 0, 0, 0, time.Local)
	morning := time.Date(2026, 12, 15, 9, 0, 0, 0, time.Local)
	rs := []row{
		{Kind: "session", Workspace: "works", State: "busy", Level: working},
		{Kind: "session", Workspace: "asks", State: "idle", Level: act, Do: "decide"},
	}
	for when := evening; !when.After(evening.Add(time.Hour)); when = when.Add(5 * time.Minute) {
		if spans, save := f.observe(rs, "", when); save {
			if err := f.save(spans); err != nil {
				t.Fatal(err)
			}
		}
	}
	f = &flower{statePath: f.statePath}
	spans, _ := f.observe([]row{rs[1]}, "", morning)
	var worked, asked int
	for _, s := range spans {
		if s.Phase == "session" {
			worked += mins(s.Ms)
		} else {
			asked += mins(s.Ms)
		}
	}
	if worked != 60 || asked != 7*60 {
		t.Fatalf("worked %dm (want 60), waited on the user until midnight %dm (want 420): %+v", worked, asked, spans)
	}
}

// A session in a turn is what its row waits on, whatever the row's level;
// a project's own row counts for the project.
func TestFlowPhase(t *testing.T) {
	manager := row{Kind: "session", Workspace: "docs", State: "busy", Level: yours, Raised: true, Project: "docs", Lead: true}
	if p := phaseOf(manager, nil, ""); p != "session" {
		t.Errorf("a busy manager raised for its pull request: %q", p)
	}
	lead := row{Kind: "github", PR: "o/r#1", Level: turn, Lead: true}
	kid := row{Kind: "session", Workspace: "r-pr-1", State: "busy", Level: working, Parent: "o/r#1"}
	if p := phaseOf(lead, []row{kid}, ""); p != "session" {
		t.Errorf("a pull request whose session works: %q", p)
	}
	kid.State, kid.Level = "idle", act
	if p := phaseOf(lead, []row{kid}, ""); !strings.HasPrefix(p, "you:") {
		t.Errorf("a pull request whose session is done: %q", p)
	}
	f := &flower{statePath: filepath.Join(t.TempDir(), "state.json")}
	f.observe([]row{manager}, "", time.Now())
	if o := f.open[manager.Name()]; o.Project != "docs" {
		t.Errorf("the project's own row is filed under %q", o.Project)
	}
}

// Where the clocks go forward at midnight that hour does not exist: the
// cut at midnight still ends.
func TestFlowMidnightThatIsNot(t *testing.T) {
	loc, err := time.LoadLocation("America/Santiago")
	if err != nil {
		t.Skip("no time zone data:", err)
	}
	f := &flower{statePath: filepath.Join(t.TempDir(), "state.json")}
	r := row{Kind: "session", Workspace: "a", State: "idle", Level: act}
	done := make(chan []span, 1)
	go func() {
		f.observe([]row{r}, "", time.Date(2026, 9, 5, 20, 0, 0, 0, loc))
		spans, _ := f.observe([]row{r}, "", time.Date(2026, 9, 6, 10, 0, 0, 0, loc))
		done <- spans
	}()
	select {
	case spans := <-done:
		var total int
		for _, s := range spans {
			total += mins(s.Ms)
		}
		if o := f.open["a"]; total+mins(time.Date(2026, 9, 6, 10, 0, 0, 0, loc).UnixMilli()-o.Since) != 13*60 {
			t.Fatalf("the 13 hours do not add up: %+v, open %+v", spans, o)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the cut at midnight never ended")
	}
}

// A wait longer than the days read is counted whole, from when it began.
func TestFlowLongWait(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.Local)
	began := now.Add(-10 * 24 * time.Hour)
	var spans []span
	for from := began; from.Before(now); {
		to := nextDay(from)
		if to.After(now) {
			to = now
		}
		spans = append(spans, span{At: to.UnixMilli(), Ms: to.Sub(from).Milliseconds(), Name: "a", Phase: "you:post", Wait: began.UnixMilli()})
		from = to
	}
	// As flowOf reads them: only the last days.
	var read []span
	for _, s := range spans {
		if s.At >= dayOf(now).AddDate(0, 0, -flowDays).UnixMilli() {
			read = append(read, s)
		}
	}
	if tl := tallyFlow(read, nil, now); tl.Waits != 1 || mins(tl.MedianWait) != 10*24*60 {
		t.Fatalf("%d waits, median %s: want one of 10 days", tl.Waits, spanText(tl.MedianWait))
	}
}
