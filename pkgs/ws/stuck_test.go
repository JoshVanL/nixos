package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const resumeMenu = `
╭──────────────────────────────────────────────────────────╮
│ This conversation is long. How do you want to go on?     │
│                                                          │
│ ❯ 1. Resume from summary (recommended)                   │
│   2. Resume full session as-is                           │
│   3. Don't ask me again                                  │
╰──────────────────────────────────────────────────────────╯
   Enter to select · Esc to cancel
`

const jsonError = `
Claude configuration file at /home/u/.claude.json is corrupted: it isn't valid JSON.
The file has been backed up. Press Enter to continue.
`

// Which rows are stuck: the screen contradicts what the session said,
// and something waits behind it. Never by time, and never a question the
// session asked on purpose.
func TestStuck(t *testing.T) {
	now := time.Now()
	old := now.Add(-30 * time.Minute)
	screens := map[string]string{}
	reads := map[string]int{}
	staged := map[string]bool{}
	dir := t.TempDir()
	sw := newStuckWatch(filepath.Join(dir, "workspace"), filepath.Join(dir, ".ws", "state.json"))
	sw.read = func(sandbox string) (string, error) {
		reads[sandbox]++
		return screens[sandbox], nil
	}
	sw.staged = func(ws string) bool { return staged[ws] }
	sess := func(name, state, declared string) row {
		return row{Kind: "session", Workspace: name, Sandbox: name, State: state, Declared: declared, Since: old, Level: act, Move: menuText, Asks: "menu"}
	}
	total := func() (n int) {
		for _, c := range reads {
			n += c
		}
		return n
	}

	// 1. A review workspace: the pull request's row is what the user
	// sees, its session a kid of it, showing a menu with a review staged.
	pr := row{Kind: "github", PR: "o/r#7", Workspace: "r-pr-7", State: "review", Level: act, Staged: true, Lead: true, Since: old}
	kid := sess("r-pr-7", "waiting", "review")
	kid.Parent, kid.SaidLine = "o/r#7", "review drafted: 2 blocking"
	// 2. A declared question: a decide row, not stuck.
	asking := sess("asks", "waiting", "asking")
	// 3. A menu with nothing behind it.
	bare := sess("bare", "waiting", "review")
	// 4. Busy for hours: stalled as today, and its screen is not read.
	busy := sess("busy", "busy", "working")
	busy.Since, busy.Eff = now.Add(-5*time.Hour), "stalled"
	// 5. The configuration error, with staged work. Claude Code reports
	// nothing of it: a sandbox that never became a session.
	broken := row{Kind: "sandbox", Workspace: "broken", Sandbox: "broken", State: "untracked", Since: old, Level: turn}
	// 6. A project the user set aside.
	snoozed := sess("snoozed", "waiting", "review")
	snoozed.SnoozedUntil = now.Add(time.Hour)
	waits := sess("waits", "waiting", "review")
	waits.Waits = true
	// A menu nobody asked for, before anything was said, at high priority.
	silent := sess("silent", "waiting", "")
	silent.Pri = priHigh
	// A question on purpose, by its transcript, with a menu to pick from.
	chosen := sess("chosen", "waiting", "")
	chosen.Move, chosen.Asks, chosen.Pri = "[wave 2 of 5] Answer: which branch?", "question", priUrgent
	// Work declared for pushing; and work other pull requests wait on.
	pushing := sess("pushing", "waiting", "review")
	pushing.SaidPush, pushing.SaidLine = []pushSpec{{Clone: "dapr"}}, "fix ready"
	blocks := sess("blocks", "waiting", "waiting")
	blocks.Unblocks = 2
	// Someone has waited two days on a pull request of its workspace.
	owed := sess("owed", "waiting", "review")
	// (Its row is at another level while a session of its workspace waits.)
	waiting := row{Kind: "github", PR: "o/x#3", Workspace: "owed", State: "reply", Level: act, Since: now.Add(-48 * time.Hour)}
	// At its prompt: never read, whatever its screen.
	idle := sess("idle", "idle", "review")

	for _, n := range []string{"r-pr-7", "asks", "bare", "busy", "snoozed", "waits", "silent", "chosen", "pushing", "blocks", "owed", "idle"} {
		screens[n] = resumeMenu
	}
	screens["broken"] = jsonError
	staged["broken"], staged["snoozed"], staged["waits"], staged["asks"] = true, true, true, true
	rs := []row{pr, kid, asking, bare, busy, broken, snoozed, waits, silent, chosen, pushing, blocks, owed, waiting, idle}
	levels := func() string {
		var b strings.Builder
		for _, r := range rs {
			b.WriteString(r.Name() + "=" + r.Level + r.State + " ")
		}
		return b.String()
	}
	before := levels()

	// With the key off: no screen is read, and nothing is marked or logged.
	sw.mark(rs, false, now)
	if total() != 0 {
		t.Fatalf("screens read with the key off: %v", reads)
	}
	for _, r := range rs {
		if r.Stuck != nil {
			t.Fatalf("%s marked with the key off", r.Name())
		}
	}
	if _, err := os.Stat(sw.logPath); err == nil {
		t.Fatal("a log written with the key off")
	}

	sw.mark(rs, true, now)
	got := map[string]*stuck{}
	for _, r := range rs {
		if r.Stuck != nil {
			got[r.Kind+" "+r.Name()] = r.Stuck
		}
	}
	for name, behind := range map[string]string{
		"github o/r#7": "its review is staged", "session r-pr-7": "its review is staged", "sandbox broken": "something staged in its workspace",
		"session silent": "work at high priority", "session pushing": "work it staged to push", "session blocks": "2 pull requests that wait on it",
		"session owed": "someone who has waited 2d",
	} {
		s := got[name]
		if s == nil || !strings.Contains(s.Behind, behind) {
			t.Errorf("%s: %+v, want stuck with %q behind it", name, s, behind)
		}
		delete(got, name)
	}
	for name := range got {
		t.Errorf("%s is marked stuck, and should not be", name)
	}
	if s := rs[0].Stuck; s == nil || s.Screen != "This conversation is long. How do you want to go on?" || s.Says != "review: review drafted: 2 blocking" {
		t.Errorf("the evidence: %+v", s)
	}
	if s := rs[5].Stuck; s == nil || !strings.Contains(s.Screen, "isn't valid JSON") || !strings.Contains(s.Says, "had not said") {
		t.Errorf("the configuration error: %+v", s)
	}
	// Nothing moves: every row is where it was, at the level it had.
	if levels() != before {
		t.Errorf("rows changed:\n%s\n%s", before, levels())
	}
	// Only rows that wait are read: not the busy one, not the idle one.
	if reads["busy"] != 0 || reads["idle"] != 0 || reads["r-pr-7"] != 1 || reads["broken"] != 1 {
		t.Errorf("screens read: %v", reads)
	}
	// An unchanged session is not read again within the minute, and is
	// after it, or at once when its status changes.
	n := total()
	sw.mark(rs, true, now.Add(20*time.Second))
	if total() != n {
		t.Errorf("read again with nothing changed: %d, was %d", total(), n)
	}
	sw.mark(rs, true, now.Add(70*time.Second))
	if total() <= n || reads["r-pr-7"] != 2 {
		t.Errorf("not read again after a minute: %v", reads)
	}
	rs[1].Since = now.Add(80 * time.Second)
	sw.mark(rs, true, now.Add(81*time.Second))
	if reads["r-pr-7"] != 3 {
		t.Errorf("not read again when its status changed: %v", reads)
	}

	// ws --json carries the evidence on stuck rows only, in lower case.
	var out bytes.Buffer
	if err := writeJSON(&out, rs, now); err != nil {
		t.Fatal(err)
	}
	var js []map[string]any
	if err := json.Unmarshal(out.Bytes(), &js); err != nil {
		t.Fatal(err)
	}
	with := 0
	for _, j := range js {
		s, ok := j["stuck"].(map[string]any)
		if !ok {
			continue
		}
		with++
		for _, k := range []string{"screen", "says", "behind"} {
			if v, _ := s[k].(string); v == "" {
				t.Errorf("%v: no %s in %v", j["name"], k, s)
			}
		}
	}
	if with != 7 {
		t.Errorf("%d rows carry stuck in the JSON, want 7", with)
	}
	// The preview says it in three lines.
	lines := stuckLines(rs[0].Stuck)
	if len(lines) != 4 || lines[0][0] != stuckWord || lines[1][0] != "It says" || lines[2][0] != "Its screen" || lines[3][0] != "Waiting behind it" {
		t.Errorf("the preview: %v", lines)
	}
	if stuckLines(nil) != nil {
		t.Error("a preview for a row that is not stuck")
	}

	// The log: one line for each spell that began, with the evidence, and
	// none repeated while it lasts.
	events := func() (evs []stuckEvent) {
		b, _ := os.ReadFile(sw.logPath)
		for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
			var e stuckEvent
			if json.Unmarshal([]byte(l), &e) == nil && e.Row != "" {
				evs = append(evs, e)
			}
		}
		return evs
	}
	evs := events()
	if len(evs) != 6 {
		t.Fatalf("%d lines in the log, want 6 spells: %+v", len(evs), evs)
	}
	for _, e := range evs {
		if e.Event != "stuck" || e.Evidence == "" || e.Impact == "" || len(e.Screen) == 0 || e.At == "" {
			t.Errorf("a spell's line: %+v", e)
		}
		if e.Row == "o/r#7" && (!strings.Contains(e.Evidence, "it said review") || len(e.Screen) != 4 || e.Session != "r-pr-7") {
			t.Errorf("the review's spell: %+v", e)
		}
	}
	// It ends, and the log says how: its session moved on, the row left,
	// nothing waits behind it any more, the user set it aside, or its
	// screen no longer shows it. A review's spell is its session's, so
	// what ends it is read from the session, not from the pull request.
	later := now.Add(10 * time.Minute)
	rs[10].State = "busy"            // pushing: its session moved on
	rs = append(rs[:11], rs[12:]...) // blocks: gone
	staged["broken"] = false         // broken: nothing behind it now
	rs[0].SnoozedUntil = later.Add(time.Hour)
	screens["silent"] = "> \n  ? for shortcuts"
	rs[8].Since, rs[8].Asks = later, "" // its status changed: read anew, and no menu is reported
	sw.mark(rs, true, later)
	ended := map[string]string{}
	for _, e := range events()[6:] {
		if e.Event == "ended" && e.For != "" {
			ended[e.Session] = e.How
		}
	}
	for session, how := range map[string]string{"pushing": "answered: its session moved on (busy)", "blocks": "gone", "broken": "nothing waits behind it",
		"r-pr-7": "you set it aside", "silent": "answered: its screen no longer shows it"} {
		if !strings.Contains(ended[session], how) {
			t.Errorf("%s ended as %q, want %q", session, ended[session], how)
		}
	}
	if len(ended) != 5 {
		t.Errorf("ended: %v", ended)
	}
	// A screen that cannot be read is not an empty one: the spell stays.
	failing := sw.read
	sw.read = func(string) (string, error) { return "", os.ErrDeadlineExceeded }
	n = len(events())
	sw.mark(rs, true, later.Add(2*time.Minute))
	if len(events()) != n || len(sw.open) != 1 {
		t.Errorf("a failed read ended or began a spell: %d lines (were %d), %d open", len(events()), n, len(sw.open))
	}
	sw.read = failing
	// A watcher started again knows the spells that are open, and logs
	// none of them anew.
	again := newStuckWatch(sw.root, filepath.Join(dir, ".ws", "state.json"))
	again.read, again.staged = sw.read, sw.staged
	n = len(events())
	again.mark(rs, true, later.Add(3*time.Minute))
	if len(events()) != n || len(again.open) != 1 {
		t.Errorf("after a restart: %d lines (were %d), %d open", len(events()), n, len(again.open))
	}
}

// The screens ws knows as blocking, and the ones it does not.
func TestStuckScreens(t *testing.T) {
	q, lines, ok := menuOn(resumeMenu)
	if !ok || q != "This conversation is long. How do you want to go on?" || len(lines) != 4 || lines[1] != "❯ 1. Resume from summary (recommended)" {
		t.Errorf("the menu: %q %v %v", q, lines, ok)
	}
	for _, s := range []string{"", "❯ ", "> type here\n  ? for shortcuts", "Enter to select", "1. one\n2. two"} {
		if _, _, ok := menuOn(s); ok {
			t.Errorf("a menu found in %q", s)
		}
	}
	if l, ok := configErrorOn(jsonError); !ok || !strings.Contains(l, ".claude.json") {
		t.Errorf("the configuration error: %q %v", l, ok)
	}
	if _, ok := configErrorOn("edited ~/.claude.json to add a server"); ok {
		t.Error("any mention of the file is taken for the error")
	}
	// A declared question, or one in its transcript, is never evidence.
	for _, r := range []row{{State: "waiting", Declared: "asking"}, {State: "waiting", Declared: "blocked"}, {State: "waiting", Move: "[wave 1 of 2] Answer: which?", Asks: "question"}} {
		if why, _, _ := evidenceOf(r, resumeMenu); why != "" {
			t.Errorf("%+v: %q", r.Declared+r.Move, why)
		}
	}
	// At its prompt with nothing on its screen: none.
	if why, _, _ := evidenceOf(row{State: "untracked"}, "$ "); why != "" {
		t.Errorf("a plain prompt: %q", why)
	}
}

// With the key switched off, the spells that were open are closed, and a
// row stuck again later begins a new one.
func TestStuckOff(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	sw := newStuckWatch(filepath.Join(dir, "workspace"), filepath.Join(dir, ".ws", "state.json"))
	reads := 0
	sw.read = func(string) (string, error) { reads++; return resumeMenu, nil }
	sw.staged = func(string) bool { return true }
	rs := []row{{Kind: "session", Workspace: "a", Sandbox: "a", State: "waiting", Declared: "review", Since: now, Asks: "menu"}}
	lines := func() []string {
		b, _ := os.ReadFile(sw.logPath)
		return strings.Split(strings.TrimSpace(string(b)), "\n")
	}
	sw.mark(rs, true, now)
	rs[0].Stuck = nil
	sw.mark(rs, false, now.Add(time.Hour))
	if got := lines(); len(got) != 2 || !strings.Contains(got[1], "detection was switched off") || len(sw.open) != 0 || rs[0].Stuck != nil || reads != 1 {
		t.Fatalf("switched off: %v, %d reads", got, reads)
	}
	sw.mark(rs, true, now.Add(50*time.Hour))
	if got := lines(); len(got) != 3 || !strings.Contains(got[2], `"event":"stuck"`) {
		t.Fatalf("stuck again after it was off: %v", got)
	}
	// Trimmed, the log still holds the line of a spell that is open.
	big := strings.Repeat(`{"at":"2026-01-01T00:00:00Z","row":"x","session":"x","event":"ended","how":"gone"}`+"\n", stuckLogMax/60)
	old, _ := os.ReadFile(sw.logPath)
	if err := os.WriteFile(sw.logPath, append(old, big...), 0o644); err != nil {
		t.Fatal(err)
	}
	sw.log(stuckEvent{At: now.Format(time.RFC3339), Row: "y", Session: "y", Event: "ended", How: "gone"})
	fi, _ := os.Stat(sw.logPath)
	if fi.Size() > stuckLogMax || len(openSpells(sw.logPath)) != 1 || openSpells(sw.logPath)["a"].Evidence == "" {
		t.Fatalf("after trimming: %d bytes, open %v", fi.Size(), openSpells(sw.logPath))
	}
}

// A menu is what stands right above its hint, not a list further up; and
// the configuration error is Claude Code's own message, not any mention
// of the file.
func TestStuckScreensNarrow(t *testing.T) {
	plan := "Here is the plan:\n  1. Read the code\n  2. Change it\n  3. Test it\n\n" +
		"╭────────────────────────────╮\n│ Do you want to proceed?    │\n│ ❯ 1. Yes                   │\n│   2. No, and tell Claude   │\n│      what to do instead    │\n╰────────────────────────────╯\n  Enter to select\n"
	q, lines, ok := menuOn(plan)
	if !ok || q != "Do you want to proceed?" || len(lines) != 3 || strings.Contains(strings.Join(lines, " "), "Read the code") {
		t.Errorf("a list above the menu: %q %v %v", q, lines, ok)
	}
	// Options with no cursor among them are no menu to answer.
	if _, _, ok := menuOn("Pick:\n  1. One\n  2. Two\n  Enter to select\n"); ok {
		t.Error("a menu with no cursor")
	}
	for _, s := range []string{
		"❯ 1. Yes\n  2. No\n Enter to select\n Bash(jq . ~/.claude.json || echo invalid json in the config)",
		"$ jq . ~/.claude.json || echo the config is corrupted\n$ ",
	} {
		if l, ok := configErrorOn(s); ok && strings.Contains(s, "❯") {
			t.Errorf("a command that names the file, beside a menu: %q", l)
		}
	}
	if _, ok := configErrorOn("edited ~/.claude.json: it was not valid before"); ok {
		t.Error("a mention of the file with no word of its configuration")
	}
}
