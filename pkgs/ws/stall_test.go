package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A turn that runs long without a word is stalled; one that said where it
// stands lately, or that is not running, is not.
func TestLongTurn(t *testing.T) {
	now := time.Now()
	said := func(ago time.Duration) declared { return declared{State: "working", At: now.Add(-ago).UnixMilli()} }
	for _, c := range []struct {
		observed string
		since    time.Duration
		d        declared
		ok       bool
		limit    time.Duration
		want     bool
	}{
		{"busy", 50 * time.Minute, declared{}, false, 45 * time.Minute, true},
		{"busy", 50 * time.Minute, said(2 * time.Hour), true, 45 * time.Minute, true},
		{"busy", 50 * time.Minute, said(10 * time.Minute), true, 45 * time.Minute, false},
		{"busy", 30 * time.Minute, declared{}, false, 45 * time.Minute, false},
		{"idle", 50 * time.Minute, declared{}, false, 45 * time.Minute, false},
		{"busy", 50 * time.Minute, declared{}, false, 0, false},
	} {
		got := longTurn(c.observed, now.Add(-c.since), c.d, c.ok, now, c.limit)
		if (got != "") != c.want {
			t.Errorf("%+v: %q", c, got)
		}
	}
	if (stallConfig{}).longTurn() != longTurnDefault || (stallConfig{LongTurnMinutes: -1}).longTurn() != 0 || (stallConfig{LongTurnMinutes: 10}).longTurn() != 10*time.Minute {
		t.Error("the limit from the configuration")
	}
	if (stallConfig{}).context() != contextDefault || (stallConfig{ContextTokens: -1}).context() != 0 {
		t.Error("the fill from the configuration")
	}
}

// A transcript is read as it grows: each message counted once, on its day
// and for its project; a line still being written waits for the next look.
func TestTokenScan(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "s1.jsonl")
	now := time.Date(2026, 12, 14, 15, 0, 0, 0, time.Local)
	line := func(id string, at time.Time, in, write, read, out int, side bool) string {
		return fmt.Sprintf(`{"type":"assistant","isSidechain":%v,"timestamp":%q,"message":{"id":%q,"usage":{"input_tokens":%d,"cache_creation_input_tokens":%d,"cache_read_input_tokens":%d,"output_tokens":%d}}}`+"\n",
			side, at.UTC().Format(time.RFC3339), id, in, write, read, out)
	}
	yesterday := now.AddDate(0, 0, -1)
	text := `{"type":"user","message":{"content":"the word \"usage\" and assistant in a user line"}}` + "\n" +
		line("m1", yesterday, 10, 100, 1000, 50, false) +
		line("m1", yesterday, 10, 100, 1000, 50, false) + // the same message, in a second line
		line("m2", now.Add(-time.Hour), 5, 0, 150000, 70, false) +
		line("m3", now.Add(-time.Minute), 1, 1, 1, 1, true) // a sub-agent's: counted, not its fill
	half := line("m4", now, 2, 0, 170000, 30, false)
	if err := os.WriteFile(path, []byte(text+half[:40]), 0o644); err != nil {
		t.Fatal(err)
	}
	b := tokenBook{Sessions: map[string]*sessionTokens{}, Days: map[string]map[string]tokenUse{}}
	if !b.scan(path, "s1", "proj", time.Time{}, now) {
		t.Fatal("nothing read")
	}
	today, before := now.Format("2006-01-02"), yesterday.Format("2006-01-02")
	if got := b.Days[before]["proj"]; got != (tokenUse{Out: 50, In: 10, Write: 100, Read: 1000}) {
		t.Fatalf("yesterday: %+v", got)
	}
	if got := b.Days[today]["proj"]; got != (tokenUse{Out: 71, In: 6, Write: 1, Read: 150001}) {
		t.Fatalf("today: %+v", got)
	}
	if b.Sessions["s1"].Ctx != 150005 {
		t.Fatalf("its fill: %d", b.Sessions["s1"].Ctx)
	}
	if b.scan(path, "s1", "proj", time.Time{}, now) {
		t.Fatal("read again with nothing new")
	}
	// The line is finished: counted now, and to the project it is in now.
	if err := os.WriteFile(path, []byte(text+half), 0o644); err != nil {
		t.Fatal(err)
	}
	if !b.scan(path, "s1", "other", time.Time{}, now) || b.Days[today]["other"].Out != 30 || b.Sessions["s1"].Ctx != 170002 {
		t.Fatalf("after the line was finished: %+v, fill %d", b.Days[today], b.Sessions["s1"].Ctx)
	}
	tl := b.tally(now)
	if tl.Today.Out != 101 || tl.Days.Out != 151 || tl.Projects["proj"].Out != 121 {
		t.Fatalf("the sums: %+v", tl)
	}
	if got := tokenLine(tl.Days); got != "151 written · 119 sent fresh · 321k from cache" {
		t.Errorf("the line: %q", got)
	}
	// Written anew and shorter: read from its start.
	if err := os.WriteFile(path, []byte(line("m9", now, 1, 0, 0, 5, false)), 0o644); err != nil {
		t.Fatal(err)
	}
	if !b.scan(path, "s1", "proj", time.Time{}, now) || b.Sessions["s1"].Ctx != 1 {
		t.Fatalf("after it was written anew: fill %d", b.Sessions["s1"].Ctx)
	}
	// Saved and read back; old days and sessions long gone are dropped.
	statePath := filepath.Join(dir, ".ws", "state.json")
	b.Days["2020-01-01"] = map[string]tokenUse{"": {Out: 1}}
	b.Sessions["old"] = &sessionTokens{Seen: now.Add(-30 * 24 * time.Hour).UnixMilli()}
	if err := b.save(statePath, now); err != nil {
		t.Fatal(err)
	}
	back := loadTokens(statePath)
	if back.Days["2020-01-01"] != nil || back.Sessions["old"] != nil || back.Sessions["s1"] == nil || back.Days[today]["other"].Out != 30 {
		t.Fatalf("read back: %+v", back)
	}
}

// A session is asked for its hand-over once when its conversation is
// nearly full, only at its prompt with nothing staged, and again only
// after the conversation has shrunk and filled anew.
func TestHandoverAsk(t *testing.T) {
	dir := t.TempDir()
	w := world{root: filepath.Join(dir, "workspace"), projectsDir: filepath.Join(dir, "projects"), statePath: filepath.Join(dir, ".ws", "state.json")}
	now := time.Now()
	write := func(id string, ctx int) {
		t.Helper()
		p := filepath.Join(w.projectsDir, "x", id+".jsonl")
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		fmt.Fprintf(f, `{"type":"assistant","timestamp":%q,"message":{"id":"m%d","usage":{"input_tokens":1,"cache_read_input_tokens":%d,"output_tokens":9}}}`+"\n", now.UTC().Format(time.RFC3339), ctx, ctx)
	}
	rs := []row{
		{Kind: "session", SessionID: "full", Sandbox: "full", Workspace: "full", State: "idle", Eff: "waiting", Declared: "waiting", Line: "on Marc's review", On: "reviewer", SaidPR: "o/r#7", TaskOf: "proj"},
		{Kind: "session", SessionID: "woken", Sandbox: "woken", Workspace: "woken", State: "idle", Eff: "waiting", Declared: "waiting", Woken: "CI failed"},
		{Kind: "session", SessionID: "staged", Sandbox: "staged", Workspace: "staged", State: "idle", Eff: "blocked"},
		{Kind: "session", SessionID: "busy", Sandbox: "busy", Workspace: "busy", State: "busy", Eff: "working"},
		{Kind: "session", SessionID: "quiet", Sandbox: "quiet", Workspace: "quiet", State: "idle", Eff: "done", Declared: "done"},
		{Kind: "session", SessionID: "small", Sandbox: "small", Workspace: "small", State: "idle", Eff: "done", Declared: "done"},
		{Kind: "session", SessionID: "ctl", Sandbox: controlName, Workspace: "", State: "idle", Eff: "done"},
	}
	for _, r := range rs {
		write(r.SessionID, 170000)
	}
	write("small", 1000)
	// A wake long answered is no reason to leave a session out.
	st := state{NoWake: map[string]bool{"quiet": true}, Woken: map[string]woken{"full": {For: "CI passed", At: 1}}}
	var told []string
	tell := func(sandbox, text string) error {
		told = append(told, sandbox+": "+text)
		return nil
	}
	for i := 0; i < 3; i++ {
		watchTokens(w, rs, nil, st, stallConfig{}, now, tell)
	}
	if len(told) != 1 || !strings.HasPrefix(told[0], "full: [ws] Your conversation is long (about 170k tokens)") || !strings.Contains(told[0], "HANDOVER.md") || !strings.HasSuffix(told[0], `ws status waiting 'on Marc'\''s review' --on reviewer --pr o/r#7`) {
		t.Fatalf("told: %q", told)
	}
	if got := tokensOf(w.statePath).tally(now).Projects["proj"].Out; got != 9 {
		t.Errorf("the project's tokens: %d", got)
	}
	// Summarised, then full again: asked once more. Never with it off.
	write("full", 20000)
	watchTokens(w, rs, nil, st, stallConfig{}, now, tell)
	write("full", 180000)
	watchTokens(w, rs, nil, st, stallConfig{ContextTokens: -1}, now, tell)
	if len(told) != 1 {
		t.Fatalf("asked with it turned off: %q", told)
	}
	watchTokens(w, rs, nil, st, stallConfig{}, now, tell)
	watchTokens(w, rs, nil, st, stallConfig{}, now, tell)
	if len(told) != 2 {
		t.Fatalf("after it filled again: %q", told)
	}
	// The row says so.
	if got := plainTag(tag(row{Kind: "session", State: "idle", Eff: "waiting", Context: 170000}, nil)); !strings.Contains(got, "context 170k") {
		t.Errorf("the row's pills: %q", got)
	}
	if contextPill(100, 160000) != "" || contextPill(170000, 0) != "" {
		t.Error("a pill for a session that is not full, or with it off")
	}
}

// A conversation carried on under a new session ID is not counted twice,
// keeps its "asked" mark, and a transcript still being caught up on is
// not taken for full.
func TestTokensAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 14, 15, 0, 0, 0, time.Local)
	line := func(id string, at time.Time, read, out int) string {
		return fmt.Sprintf(`{"type":"assistant","timestamp":%q,"message":{"id":%q,"usage":{"input_tokens":0,"cache_read_input_tokens":%d,"output_tokens":%d}}}`+"\n", at.UTC().Format(time.RFC3339), id, read, out)
	}
	old := line("m1", now.Add(-3*time.Hour), 100, 10) + line("m2", now.Add(-2*time.Hour), 200, 20)
	first, second := filepath.Join(dir, "a.jsonl"), filepath.Join(dir, "b.jsonl")
	if err := os.WriteFile(first, []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	// The new transcript: a copy of the old messages, then a new one.
	restarted := now.Add(-time.Hour)
	if err := os.WriteFile(second, []byte(old+line("m3", now.Add(-time.Minute), 300, 30)), 0o644); err != nil {
		t.Fatal(err)
	}
	b := tokenBook{Sessions: map[string]*sessionTokens{}, Days: map[string]map[string]tokenUse{}, Asked: map[string]bool{}}
	b.scan(first, "a", "", now.Add(-4*time.Hour), now)
	b.scan(second, "b", "", restarted, now)
	if got := b.tally(now).Today.Out; got != 60 {
		t.Fatalf("counted %d tokens written, want 60", got)
	}
	// Asked under the old ID: not asked again under the new one.
	b.Sessions["b"].Ctx = 170000
	b.Asked["ws"] = true
	r := row{Kind: "session", SessionID: "b", Sandbox: "ws", Workspace: "ws", State: "idle", Eff: "done", Declared: "done"}
	if ask := b.handoverFor([]row{r}, state{}, contextDefault); len(ask) != 0 {
		t.Fatal("asked again after a restart")
	}
	delete(b.Asked, "ws")
	b.Sessions["b"].Behind = true
	if ask := b.handoverFor([]row{r}, state{}, contextDefault); len(ask) != 0 {
		t.Fatal("asked on a fill from a transcript not read to its end")
	}
	b.Sessions["b"].Behind = false
	if ask := b.handoverFor([]row{r}, state{}, contextDefault); len(ask) != 1 {
		t.Fatal("not asked when full")
	}
}

// A small second session in a workspace does not take the mark of having
// asked its full one away.
func TestHandoverAskedStays(t *testing.T) {
	b := tokenBook{Sessions: map[string]*sessionTokens{"main": {Ctx: 170000}, "bg": {Ctx: 5000}}, Asked: map[string]bool{"w": true}}
	rs := []row{
		{Kind: "session", SessionID: "main", Sandbox: "w", Workspace: "w", State: "idle", Eff: "done", Declared: "done"},
		{Kind: "job", SessionID: "bg", Workspace: "w"},
	}
	if ask := b.handoverFor(rs, state{}, contextDefault); len(ask) != 0 || !b.Asked["w"] {
		t.Fatalf("asked again beside a small session: %v", ask)
	}
	b.Sessions["main"].Ctx = 20000
	if b.handoverFor(rs, state{}, contextDefault); b.Asked["w"] {
		t.Fatal("the mark stays after the conversation shrank")
	}
}
