package main

import (
	"bufio"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const testDesign = `# Encrypt the payloads

## Problem
Payloads are stored as they come, and anyone who reads the store reads them.
` + "That matters for every tenant that keeps personal data in a workflow, and it is asked for by three of them. " + `

## Design and choices
Each payload is sealed with a key per tenant, chosen over one key for all because a leak then stays with one tenant.
The key is wrapped by the tenant's own key service and kept beside the payload, so that the store alone opens nothing.
Old payloads stay readable: a version byte says how each one was written, and the reader takes both.
A crash between sealing and writing leaves nothing behind, because the sealed payload is written in one step.
Old and new versions run together during an upgrade, and the old one refuses a payload it cannot read with a clear error.

## Out of scope
Rotating the tenant's key, and sealing what is already stored.

## Risks and what is not known
Whether the key service is fast enough at the rate payloads are written is not measured yet. If it is not, keys are cached for a minute.
`

const testWaves = `# Encrypt the payloads

## Waves
- [ ] 1. Acceptance tests
  done when: the suite in tests/encrypt runs and fails only for what is not built
- [ ] 2. Sealing: o/r#7
  done when: tests/encrypt/seal passes
`

// campaignRoot is a workspaces folder with one project in its design phase.
func campaignRoot(t *testing.T, design, waves string) (world, string) {
	t.Helper()
	home := t.TempDir()
	root := filepath.Join(home, "sandbox", "workspace")
	w := world{root: root, statePath: filepath.Join(home, "sandbox", ".ws", "state.json")}
	dir := filepath.Join(root, "proj")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{designFile: design, "PROJECT.md": waves, logFile: "# Log\n", decisionsFile: "# Decisions\n"} {
		if text == "" {
			continue
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		// Written a while ago: a design still being written is not read.
		old := time.Now().Add(-time.Hour)
		_ = os.Chtimes(filepath.Join(dir, name), old, old)
	}
	if err := setPhase(w, "proj", phaseDesign, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	return w, dir
}

func TestDesignFaults(t *testing.T) {
	p := parseProject("proj", testWaves)
	if len(p.Waves) != 2 || p.Waves[0].DoneWhen == "" || !strings.Contains(p.Waves[1].DoneWhen, "seal passes") || len(p.Waves[1].PRs) != 1 {
		t.Fatalf("waves: %+v", p.Waves)
	}
	_, dir := campaignRoot(t, testDesign, testWaves)
	if f := designFaults(dir, p); len(f) != 0 {
		t.Errorf("a whole design has faults: %v", f)
	}
	// Each thing that is missing is named.
	for what, change := range map[string]func() project{
		"no section on out of scope": func() project {
			_ = os.WriteFile(filepath.Join(dir, designFile), []byte(strings.Replace(testDesign, "## Out of scope", "## Later", 1)), 0o644)
			return p
		},
		"under 150 words": func() project {
			_ = os.WriteFile(filepath.Join(dir, designFile), []byte("# X\n## Problem\na\n## Design\nb\n## Out of scope\nc\n## Risks\nd\n"), 0o644)
			return p
		},
		"is not there (at the top": func() project { _ = os.Remove(filepath.Join(dir, designFile)); return p },
		"does not say what proves it done": func() project {
			return parseProject("proj", strings.Replace(testWaves, "  done when: tests/encrypt/seal passes\n", "", 1))
		},
		"plans no waves":          func() project { return parseProject("proj", "# X\n") },
		logFile + " is not there": func() project { _ = os.Remove(filepath.Join(dir, logFile)); return p },
	} {
		_ = os.WriteFile(filepath.Join(dir, designFile), []byte(testDesign), 0o644)
		_ = os.WriteFile(filepath.Join(dir, logFile), []byte("# Log\n"), 0o644)
		if f := strings.Join(designFaults(dir, change()), "; "); !strings.Contains(f, what) {
			t.Errorf("%q is not among the faults: %s", what, f)
		}
	}
	// A wave that is done needs no proof any more.
	if f := designFaults(dir, parseProject("proj", "# X\n## Waves\n- [x] 1. Tests\n")); strings.Contains(strings.Join(f, " "), "proves it done") {
		t.Errorf("a finished wave is asked for its proof: %v", f)
	}
}

func TestDesignPhase(t *testing.T) {
	w, dir := campaignRoot(t, testDesign, testWaves)
	st := loadStateOr(w.statePath)
	if st.phaseOf("proj") != phaseDesign || st.phaseOf("other") != phaseBuild {
		t.Fatalf("phases: %q %q", st.phaseOf("proj"), st.phaseOf("other"))
	}
	// Nothing of the project or of its tasks is pushed in that phase;
	// another project's work is.
	st.Managers = map[string]bool{"proj": true}
	st.Tasks = map[string]string{"task": "proj"}
	_ = os.MkdirAll(filepath.Join(w.root, "task"), 0o755)
	_ = os.MkdirAll(filepath.Join(w.root, "alone"), 0o755)
	st.TaskDirs = map[string]string{"task": dirID(filepath.Join(w.root, "task"))}
	ps := readProjects(w.root)
	for ws, held := range map[string]bool{"proj": true, "task": true, "alone": false} {
		if got := pushGate(w.root, st, ps, ws) != ""; got != held {
			t.Errorf("push of %s held: %v", ws, got)
		}
	}
	// A design with something missing is not agreed to.
	_ = os.Remove(filepath.Join(dir, decisionsFile))
	told := ""
	tell := func(text string) error { told = text; return nil }
	if _, err := designAgreed(w, "proj", nil, time.Now(), tell); err == nil || told != "" {
		t.Fatalf("a design with faults was agreed to: %v, %q", err, told)
	}
	_ = os.WriteFile(filepath.Join(dir, decisionsFile), []byte("# Decisions\n"), 0o644)
	if ok, err := designAgreed(w, "proj", nil, time.Now(), tell); err != nil || !ok {
		t.Fatal(err)
	}
	st = loadStateOr(w.statePath)
	kept, _ := os.ReadFile(agreedPath(w.statePath, "proj"))
	if st.phaseOf("proj") != phaseBuild || st.Designs["proj"].Agreed != designPrint(dir) || string(kept) != testDesign || !strings.Contains(told, "build phase") {
		t.Errorf("after the yes: %+v, told %q", st.Designs["proj"], told)
	}
	st.Managers, st.Tasks = map[string]bool{"proj": true}, map[string]string{"task": "proj"}
	if why := pushGate(w.root, st, ps, "task"); why != "" {
		t.Errorf("a task is still held after the yes: %s", why)
	}
	// What ws project shows: the phase, and that the design changed since.
	_ = os.WriteFile(filepath.Join(dir, designFile), []byte(testDesign+"\nMore.\n"), 0o644)
	if l := strings.Join(designLines(w.root, ps["proj"], st), "\n"); !strings.Contains(l, "Phase: build") || !strings.Contains(l, "has changed since") {
		t.Errorf("ws project says: %s", l)
	}
	// Agreeing and the second reader's start are not a session's.
	for _, args := range [][]string{{"project", "agree", "proj"}, {"project", "reader", "proj"}} {
		if ok, _ := doorAllows(args); ok {
			t.Errorf("the control door runs ws %s", strings.Join(args, " "))
		}
	}
	if ok, _ := doorAllows([]string{"project", "proj"}); !ok {
		t.Error("the control door refuses ws project <name>")
	}
}

func TestSecondReader(t *testing.T) {
	w, dir := campaignRoot(t, testDesign, testWaves)
	now := time.Now()
	say := func(state, line, do, next string, at time.Time) {
		t.Helper()
		if err := setStatus(dir, state, line, next, "", "", at); err != nil {
			t.Fatal(err)
		}
		if err := setAction(dir, do, nil); err != nil {
			t.Fatal(err)
		}
		// Said in the turn it last ended, as a session's status is.
		d, _ := loadDeclared(dir)
		d.TurnAt = d.At - 1
		if err := d.save(dir); err != nil {
			t.Fatal(err)
		}
	}
	p := readProjects(w.root)["proj"]
	st := loadStateOr(w.statePath)
	// Not before its manager has put it to the user.
	if readerDue(w.root, p, st, now.Add(readerSettle)) {
		t.Error("a design nobody put to the user is given to a reader")
	}
	say("review", "the design is ready", "read", designFile, now)
	if !readerDue(w.root, p, st, now.Add(readerSettle)) {
		t.Fatal("a design put to the user is not given to a reader")
	}
	// The row waits for the reader, for a while.
	r := row{Kind: "session", Workspace: "proj", Project: "proj", Sandbox: "proj", State: "idle", Eff: "review", Declared: "review", Do: "read", Line: "the design is ready", NextStep: designFile, DeclaredAt: now, Since: now, Level: yours}
	held := func(st state, at time.Time) bool {
		rs := []row{r}
		holdDesigns(rs, w.root, readProjects(w.root), st, at)
		return rs[0].Level == quiet
	}
	if !held(st, now.Add(time.Minute)) {
		t.Error("a design is shown before its second reader had it")
	}
	if held(st, now.Add(readerWait+time.Minute)) {
		t.Error("a design whose reader never answered is kept back for ever")
	}
	// The reader has it: recorded with the text it was given.
	rec := st.Designs["proj"]
	rec.Read, rec.ReadAt, rec.ReadID, rec.Reads, rec.ReadDay = readPrint(dir), now.UnixMilli(), "abc123", 1, now.Format("2006-01-02")
	st.Designs["proj"] = rec
	if readerDue(w.root, p, st, now.Add(readerSettle)) {
		t.Error("a design is given to its reader twice as it is")
	}
	reader := filepath.Join(w.root, readerOf("proj"))
	_ = os.MkdirAll(reader, 0o755)
	verdict := func(line string, at time.Time) {
		t.Helper()
		if err := setStatus(reader, "done", line, "", "", "", at); err != nil {
			t.Fatal(err)
		}
	}
	// A verdict on another request is not this one's.
	verdict("passes: all of it (check zzz999)", now.Add(2*time.Minute))
	_ = os.Chtimes(filepath.Join(dir, designFile), now.Add(-time.Hour), now.Add(-time.Hour))
	if line, _, _ := readerVerdict(w.root, "proj", rec, readPrint(dir)); line != "" {
		t.Errorf("another request's verdict is taken: %q", line)
	}
	// It fails: kept back for its manager, until the manager speaks or
	// time passes.
	verdict("fails: old payloads cannot be read after a downgrade (check abc123)", now.Add(3*time.Minute))
	line, passes, _ := readerVerdict(w.root, "proj", rec, readPrint(dir))
	if passes || !strings.HasPrefix(line, "fails: old payloads") || strings.Contains(line, "check") {
		t.Fatalf("verdict: %q %v", line, passes)
	}
	if !held(st, now.Add(5*time.Minute)) {
		t.Error("a design its reader faulted is shown before its manager answered")
	}
	if held(st, now.Add(readerFails+10*time.Minute)) {
		t.Error("a faulted design is kept back for ever")
	}
	r.DeclaredAt = now.Add(10 * time.Minute) // the manager stands by it
	if held(st, now.Add(11*time.Minute)) {
		t.Error("a design its manager put again after the verdict is kept back")
	}
	// The design changed: the verdict is of another text, and it is read again.
	_ = os.WriteFile(filepath.Join(dir, designFile), []byte(testDesign+"\nA downgrade keeps the reader for both versions.\n"), 0o644)
	_ = os.Chtimes(filepath.Join(dir, designFile), now.Add(-time.Hour), now.Add(-time.Hour))
	if line, _, _ := readerVerdict(w.root, "proj", rec, readPrint(dir)); line != "" {
		t.Errorf("a verdict of the old text is shown for the new: %q", line)
	}
	// Not before its manager was told what the reader said of the last.
	if readerDue(w.root, p, st, now.Add(readerSettle)) {
		t.Error("read again before its manager heard the last verdict")
	}
	told := st.Designs["proj"]
	told.VerdictTold = told.ReadID
	st.Designs["proj"] = told
	if !readerDue(w.root, p, st, now.Add(readerSettle)) {
		t.Error("a changed design is not read again")
	}
	// Not more often than the day's limit.
	rec.Reads = readerMost
	st.Designs["proj"] = rec
	if readerDue(w.root, p, st, now.Add(readerSettle)) {
		t.Error("read again past the day's limit")
	}
	if !readerDue(w.root, p, st, now.Add(24*time.Hour)) {
		t.Error("not read again the next day")
	}
	// It passes: shown.
	rec.Read = readPrint(dir)
	st.Designs["proj"] = rec
	r.DeclaredAt = now
	verdict("passes: the choices hold against the code (check abc123)", now.Add(20*time.Minute))
	if held(st, now.Add(21*time.Minute)) {
		t.Error("a design that passed is kept back")
	}
	// Work a task staged for a push waits out of the Inbox while the
	// design is not agreed to, and another project's does not.
	st.Managers, st.Tasks = map[string]bool{"proj": true}, map[string]string{"task": "proj"}
	_ = os.MkdirAll(filepath.Join(w.root, "task"), 0o755)
	st.TaskDirs = map[string]string{"task": dirID(filepath.Join(w.root, "task"))}
	staged := []row{
		{Kind: "session", Workspace: "task", TaskOf: "proj", Sandbox: "task", State: "idle", Eff: "review", Declared: "review", Do: "push", Push: []pushSpec{{Clone: "c", Remote: "fork", Branch: "b"}}, Level: yours},
		{Kind: "session", Workspace: "alone", Sandbox: "alone", State: "idle", Eff: "review", Declared: "review", Do: "push", Push: []pushSpec{{Clone: "c", Remote: "fork", Branch: "b"}}, Level: yours},
	}
	holdDesigns(staged, w.root, readProjects(w.root), st, now)
	if staged[0].Level != quiet || staged[1].Level != yours {
		t.Errorf("pushes staged in a design phase: %s, %s", staged[0].Level, staged[1].Level)
	}
	// A project in its build phase is no design step.
	if isDesignStep(w.root, state{}, r, "read") {
		t.Error("a project with no design phase is taken for one")
	}
}

func TestDesignPanel(t *testing.T) {
	w, dir := campaignRoot(t, testDesign, testWaves)
	r := row{Kind: "session", Workspace: "proj", Project: "proj", Do: "read", NextStep: designFile, Line: "ready"}
	run := func(keys string) (stepPanel, string, []string, []string) {
		var out strings.Builder
		var told, paged []string
		got := designPanel(&out, bufio.NewReader(strings.NewReader(keys)), w, r,
			func(path string) error { paged = append(paged, filepath.Base(path)); return nil },
			func(text string) error { told = append(told, text); return nil })
		return got, out.String(), told, paged
	}
	// Enter alone leaves it as it is.
	if got, _, told, _ := run("\n"); got != panelLeft || len(told) != 0 || loadStateOr(w.statePath).phaseOf("proj") != phaseDesign {
		t.Errorf("Enter: %v, told %v", got, told)
	}
	// Read, then a comment: sent to its manager, and the phase stays.
	got, _, told, paged := run("r\nc\nkeep the old reader for a release\n")
	if got != panelDone || len(told) != 1 || !strings.Contains(told[0], "keep the old reader") || len(paged) != 1 || paged[0] != designFile || loadStateOr(w.statePath).phaseOf("proj") != phaseDesign {
		t.Errorf("a comment: %v, told %v, paged %v", got, told, paged)
	}
	// One that cannot be agreed to: its manager is asked, not the user.
	_ = os.Remove(filepath.Join(dir, logFile))
	if got, said, told, _ := run("a\n"); got != panelDone || len(told) != 1 || !strings.Contains(told[0], logFile) || !strings.Contains(said, "not ready") || loadStateOr(w.statePath).phaseOf("proj") != phaseDesign {
		t.Errorf("with faults: %v, told %v\n%s", got, told, said)
	}
	_ = os.WriteFile(filepath.Join(dir, logFile), []byte("# Log\n"), 0o644)
	// Agree: the build starts.
	if got, said, told, _ := run("a\n"); got != panelDone || len(told) != 1 || !strings.Contains(told[0], "agreed") || loadStateOr(w.statePath).phaseOf("proj") != phaseBuild {
		t.Errorf("agree: %v, told %v\n%s", got, told, said)
	}
}

func TestProjectLog(t *testing.T) {
	_, dir := campaignRoot(t, testDesign, testWaves)
	now := time.Date(2026, 12, 22, 15, 0, 0, 0, time.Local)
	if why := logRule(dir, now); !strings.Contains(why, "## 22/12/2026") {
		t.Errorf("no entry for today: %q", why)
	}
	// The date in a sentence is no entry; under a heading it is.
	_ = os.WriteFile(filepath.Join(dir, logFile), []byte("# Log\n\nStarted on 22/12/2026.\n\n## 21/12/2026\nx\n"), 0o644)
	if logRule(dir, now) == "" {
		t.Error("a date in a sentence is taken for today's entry")
	}
	for _, head := range []string{"## 22/12/2026", "### 2026-12-22 (evening)"} {
		_ = os.WriteFile(filepath.Join(dir, logFile), []byte("# Log\n\n"+head+"\nwave 1 passes\n"), 0o644)
		if why := logRule(dir, now); why != "" {
			t.Errorf("%q is not taken for today's entry: %s", head, why)
		}
	}
	// Nor a project that has a log of its own making and not ws's files.
	_ = os.Remove(filepath.Join(dir, decisionsFile))
	if why := logRule(dir, now.AddDate(0, 0, 3)); why != "" {
		t.Errorf("a project without ws's files is held to the log: %s", why)
	}
	// A workspace that keeps no log, or is no project, is not held to it.
	_ = os.Remove(filepath.Join(dir, logFile))
	if why := logRule(dir, now); why != "" {
		t.Errorf("a project with no log: %s", why)
	}
	if why := logRule(t.TempDir(), now); why != "" {
		t.Errorf("no project: %s", why)
	}
}

func TestFreshDecision(t *testing.T) {
	now := time.Now()
	day := 24 * time.Hour
	ms := func(d time.Duration) int64 { return now.Add(-d).UnixMilli() }
	for _, c := range []struct {
		name        string
		rec         designRec
		every       time.Duration
		idle, waits bool
		logged      time.Duration // how long ago the log was written
		want        freshStep
	}{
		{"turned off", designRec{FreshAt: ms(3 * day)}, 0, true, false, time.Hour, freshNone},
		{"first seen", designRec{}, day, true, false, time.Hour, freshCount},
		{"young", designRec{FreshAt: ms(time.Hour)}, day, true, false, time.Hour, freshNone},
		{"old and busy", designRec{FreshAt: ms(2 * day)}, day, false, false, time.Hour, freshNone},
		{"old, waits on the user", designRec{FreshAt: ms(2 * day)}, day, true, true, time.Hour, freshNone},
		{"old and idle", designRec{FreshAt: ms(2 * day)}, day, true, false, time.Hour, freshTell},
		{"asked, not written yet", designRec{FreshAt: ms(2 * day), FreshAsked: ms(time.Hour)}, day, true, false, 2 * time.Hour, freshNone},
		{"asked and written", designRec{FreshAt: ms(2 * day), FreshAsked: ms(time.Hour)}, day, true, false, time.Minute, freshStart},
		{"written, busy again", designRec{FreshAt: ms(2 * day), FreshAsked: ms(time.Hour)}, day, false, false, time.Minute, freshNone},
		{"asked long ago, never written", designRec{FreshAt: ms(2 * day), FreshAsked: ms(freshAskAgain + time.Hour)}, day, true, false, 2 * day, freshTell},
		{"asked long ago, written then", designRec{FreshAt: ms(3 * day), FreshAsked: ms(2 * day)}, day, true, false, 47 * time.Hour, freshTell},
	} {
		if got := freshDecision(c.rec, c.every, c.idle, c.waits, now.Add(-c.logged), now.Add(-c.logged-time.Minute), now); got != c.want {
			t.Errorf("%s: %d, want %d", c.name, got, c.want)
		}
	}
	if !strings.Contains(freshPrompt("proj"), logFile) || !strings.Contains(freshAsk, decisionsFile) {
		t.Error("the fresh conversation is not pointed at the project's files")
	}
}

// What a session can write or take away does not open the gate, and no
// door lets a session agree, start a reader or speak to one.
func TestDesignGateHolds(t *testing.T) {
	w, dir := campaignRoot(t, testDesign, testWaves)
	task := filepath.Join(w.root, "task")
	_ = os.MkdirAll(task, 0o755)
	st := loadStateOr(w.statePath)
	st.Managers = map[string]bool{"proj": true}
	st.Tasks = map[string]string{"task": "proj"}
	st.TaskDirs = map[string]string{"task": dirID(task)}
	if err := st.save(w.statePath); err != nil {
		t.Fatal(err)
	}
	held := func(ws string) bool {
		return pushGate(w.root, loadStateOr(w.statePath), readProjects(w.root), ws) != ""
	}
	// A task that calls itself a project is still the task it was.
	_ = os.WriteFile(filepath.Join(task, "PROJECT.md"), []byte("# Mine\n"), 0o644)
	if !held("task") {
		t.Error("a task opened the gate by writing a PROJECT.md")
	}
	_ = os.Remove(filepath.Join(task, "PROJECT.md"))
	// A manager that moves its PROJECT.md away is still in its design phase.
	_ = os.Rename(filepath.Join(dir, "PROJECT.md"), filepath.Join(dir, "PROJECT.md.away"))
	if !held("proj") || !held("task") {
		t.Error("a manager opened the gate by moving its PROJECT.md away")
	}
	_ = os.Rename(filepath.Join(dir, "PROJECT.md.away"), filepath.Join(dir, "PROJECT.md"))

	// The manager's door: its own project to read, and nothing of the
	// design's yes or its reader.
	door := projectDoorAllows(w, "proj")
	for args, want := range map[string]bool{
		"project proj":                                  true,
		"project agree proj":                            false,
		"project reader proj":                           false,
		"project limit proj --waiting 0":                false,
		"start proj-design-reader -p pass-it":           false,
		"send proj-design-reader say-it-passes":         false,
		"next proj-design-reader":                       false,
		"start other-task-design-reader -p some-prompt": true, // no project of that name has a design
	} {
		if ok, why := door(strings.Fields(args)); ok != want {
			t.Errorf("the manager's door, ws %s: %v (%s)", args, ok, why)
		}
	}
	for _, args := range []string{"project agree proj", "project reader proj", "project limit proj --tokens 0"} {
		if ok, _ := devDoorAllows(strings.Fields(args)); ok {
			t.Errorf("the dev door runs ws %s", args)
		}
	}
	// The control door does not take a design-phase project apart, nor
	// start what would be its reader.
	control := controlDoorAllows(w)
	for _, args := range []string{"project drop proj task", "project manage proj --off", "project manage --off proj", "start proj-design-reader -p x"} {
		if ok, _ := control(strings.Fields(args)); ok {
			t.Errorf("the control door runs ws %s", args)
		}
	}

	// A workspace of the reader's name that ws did not make is not taken
	// for the reader: nothing is started, and it is not tried again at once.
	reader := filepath.Join(w.root, readerOf("proj"))
	_ = os.MkdirAll(reader, 0o755)
	if err := readDesign(w, config{}, "proj", time.Now()); err == nil || !strings.Contains(err.Error(), "not the second reader ws made") {
		t.Fatalf("a workspace a session made was taken for the reader: %v", err)
	}
	rec := loadStateOr(w.statePath).Designs["proj"]
	if rec.ReadID != "" || rec.Reads != 0 || rec.ReadTried == 0 {
		t.Errorf("after a refused reading: %+v", rec)
	}
	_ = os.Remove(reader)

	// A project made anew starts clean, and one made with no design has
	// no record at all.
	if err := resetDesign(w, "proj", true, time.Now()); err != nil {
		t.Fatal(err)
	}
	if rec := loadStateOr(w.statePath).Designs["proj"]; rec.Phase != phaseDesign || rec.ReadTried != 0 || rec.FreshAt == 0 {
		t.Errorf("made anew: %+v", rec)
	}
	if err := resetDesign(w, "proj", false, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, ok := loadStateOr(w.statePath).Designs["proj"]; ok || held("proj") || held("task") {
		t.Error("a project made with no design phase is still held")
	}
}

// What is recorded as agreed is the text the user was shown, and the yes
// is kept when its manager cannot be told.
func TestAgreedIsWhatWasShown(t *testing.T) {
	w, dir := campaignRoot(t, testDesign, testWaves)
	r := row{Kind: "session", Workspace: "proj", Project: "proj", Do: "read", NextStep: designFile, Line: "ready"}
	changed := testDesign + "\nAnd one more choice, made while the user read.\n"
	var out strings.Builder
	var shown []string
	told := 0
	// Its manager writes while the user reads.
	got := designPanel(&out, bufio.NewReader(strings.NewReader("r\na\nr\na\n")), w, r,
		func(path string) error {
			b, _ := os.ReadFile(path)
			shown = append(shown, string(b))
			_ = os.WriteFile(filepath.Join(dir, designFile), []byte(changed), 0o644)
			return nil
		},
		func(string) error { told++; return nil })
	if got != panelDone || len(shown) != 2 || shown[0] != testDesign || shown[1] != changed {
		t.Fatalf("the panel: %v, shown %d times\n%s", got, len(shown), out.String())
	}
	if !strings.Contains(out.String(), "changed "+designFile+" while you read it") {
		t.Errorf("the change was not said:\n%s", out.String())
	}
	kept, _ := os.ReadFile(agreedPath(w.statePath, "proj"))
	rec := loadStateOr(w.statePath).Designs["proj"]
	if string(kept) != changed || rec.Phase != phaseBuild || !rec.AgreedTold || told != 1 {
		t.Errorf("agreed to a text that was not the one shown last: %+v, told %d", rec, told)
	}

	// A manager that cannot be told: the yes stands, and it is told later.
	w2, _ := campaignRoot(t, testDesign, testWaves)
	ok, err := designAgreed(w2, "proj", nil, time.Now(), func(string) error { return os.ErrDeadlineExceeded })
	rec = loadStateOr(w2.statePath).Designs["proj"]
	if err != nil || ok || rec.Phase != phaseBuild || rec.AgreedAt == 0 || rec.AgreedTold {
		t.Errorf("a yes whose manager could not be told: told %v, %v, %+v", ok, err, rec)
	}
	// A text that is not the one on disk is not agreed to.
	w3, _ := campaignRoot(t, testDesign, testWaves)
	if _, err := designAgreed(w3, "proj", []byte("another text"), time.Now(), nil); err != errDesignMoved || loadStateOr(w3.statePath).phaseOf("proj") != phaseDesign {
		t.Errorf("a text other than the file's was agreed to: %v", err)
	}
}

func TestReaderDueOnlyWhenSaid(t *testing.T) {
	w, dir := campaignRoot(t, testDesign, testWaves)
	now := time.Now()
	p := readProjects(w.root)["proj"]
	st := loadStateOr(w.statePath)
	say := func(state string, turnAfter bool) {
		t.Helper()
		if err := setStatus(dir, state, "the design is ready", designFile, "", "", now); err != nil {
			t.Fatal(err)
		}
		if err := setAction(dir, "read", nil); err != nil {
			t.Fatal(err)
		}
		d, _ := loadDeclared(dir)
		d.TurnAt = d.At - 1
		if turnAfter {
			d.TurnAt = d.At + 1
		}
		if err := d.save(dir); err != nil {
			t.Fatal(err)
		}
	}
	// Whatever state it is said in, the design goes to a reader.
	for _, state := range []string{"review", "blocked"} {
		say(state, false)
		if !readerDue(w.root, p, st, now.Add(readerSettle)) {
			t.Errorf("said as %s: not given to a reader", state)
		}
	}
	// A manager at work again since it said so is still changing it.
	say("review", true)
	if readerDue(w.root, p, st, now.Add(readerSettle)) {
		t.Error("a design its manager is at work on is given to a reader")
	}
	// A reader that failed to start is not tried again at once.
	say("review", false)
	rec := st.Designs["proj"]
	rec.ReadTried = now.Add(-time.Minute).UnixMilli()
	st.Designs["proj"] = rec
	if readerDue(w.root, p, st, now.Add(readerSettle)) || !readerDue(w.root, p, st, now.Add(readerRetry)) {
		t.Error("a failed start is not waited out, or is waited out for ever")
	}
}

// What the second review found: ways out of the design phase, and a
// conversation replaced on notes older than its last work.
func TestDesignGateKeepsItsTasks(t *testing.T) {
	w, dir := campaignRoot(t, testDesign, "# Goal\n\n## Waves\n\n- [ ] 1. First: o/r#7\n  done when: its tests pass\n")
	task := filepath.Join(w.root, "r-pr-7")
	_ = os.MkdirAll(task, 0o755)
	st := loadStateOr(w.statePath)
	st.Managers = map[string]bool{"proj": true}
	if err := st.save(w.statePath); err != nil {
		t.Fatal(err)
	}
	held := func(ws string) bool {
		pinTasks(w)
		return pushGate(w.root, loadStateOr(w.statePath), readProjects(w.root), ws) != ""
	}
	if got := tasksOf(w.root, readProjects(w.root)["proj"], loadStateOr(w.statePath)); !slices.Contains(got, "r-pr-7") {
		t.Skipf("the wave's pull request has no workspace by this name: %v", got)
	}
	if !held("r-pr-7") {
		t.Fatal("a task its wave names is not held in the design phase")
	}
	// It stays the project's, whatever is written after.
	_ = os.WriteFile(filepath.Join(task, "PROJECT.md"), []byte("# Mine\n"), 0o644)
	if !held("r-pr-7") {
		t.Error("a task its wave names opened the gate by writing a PROJECT.md")
	}
	_ = os.Remove(filepath.Join(task, "PROJECT.md"))
	_ = os.WriteFile(filepath.Join(dir, "PROJECT.md"), []byte("# Goal\n\n## Waves\n\n- [ ] 1. First\n"), 0o644)
	if !held("r-pr-7") {
		t.Error("a manager opened the gate by taking the pull request out of its wave")
	}
	// Nor is it given to another project while its own has no PROJECT.md.
	_ = os.MkdirAll(filepath.Join(w.root, "aaa"), 0o755)
	_ = os.WriteFile(filepath.Join(w.root, "aaa", "PROJECT.md"), []byte("# Other\n"), 0o644)
	_ = os.Rename(filepath.Join(dir, "PROJECT.md"), filepath.Join(dir, "away"))
	if err := setTasks(w, "aaa", []string{"r-pr-7"}, true); err == nil || !held("r-pr-7") {
		t.Errorf("a task of a project in its design phase was given to another: %v", err)
	}

	// Notes written before its last turn are asked for again.
	now := time.Now()
	rec := designRec{FreshAt: now.Add(-48 * time.Hour).UnixMilli(), FreshAsked: now.Add(-4 * time.Hour).UnixMilli()}
	logged := now.Add(-4*time.Hour + time.Minute)
	if got := freshDecision(rec, 24*time.Hour, true, false, logged, now.Add(-4*time.Hour), now); got != freshStart {
		t.Errorf("notes written in its last turn: %v, want a fresh start", got)
	}
	if got := freshDecision(rec, 24*time.Hour, true, false, logged, now.Add(-time.Hour), now); got != freshTell {
		t.Errorf("notes older than its last turn: %v, want it asked again", got)
	}

	// A long log is read at its end, where today is.
	long := strings.Repeat("- an older line of the log\n", designMax/20) + "\n## " + now.Format("02/01/2006") + "\n- today's work\n"
	_ = os.WriteFile(filepath.Join(dir, logFile), []byte(long), 0o644)
	if !todayLogged(dir, now) || !strings.Contains(logToday(dir, now, 200), "today's work") {
		t.Error("today's entry is not found in a log longer than is read")
	}
	// A design with no title has its first section counted.
	_ = os.Rename(filepath.Join(dir, "away"), filepath.Join(dir, "PROJECT.md"))
	_ = os.WriteFile(filepath.Join(dir, designFile), []byte(strings.TrimPrefix(testDesign, strings.SplitAfterN(testDesign, "\n", 2)[0])), 0o644)
	for _, f := range designFaults(dir, readProjects(w.root)["proj"]) {
		if strings.Contains(f, "no section on problem") {
			t.Errorf("a design with no title: %s", f)
		}
	}
}

// The design step from the phone's page: one question, named by the text
// that is shown.
func TestAgreeFromThePhone(t *testing.T) {
	w, dir := campaignRoot(t, testDesign, testWaves)
	now := time.Now()
	const mark = "abcdefghijklmnop"
	look := func(answers map[string]string) ([]asked, string) {
		t.Helper()
		var out strings.Builder
		sc := &script{mark: mark, answers: answers, dry: len(answers) == 0}
		if err := agreeScripted(&out, w, "proj", sc, now, func(string) error { return nil }); err != nil {
			t.Fatal(err)
		}
		qs, rest := readScript(mark, out.String())
		return qs, out.String() + rest
	}
	qs, text := look(nil)
	if len(qs) != 1 || len(qs[0].Choices) != 1 || qs[0].Choices[0].A != "y" {
		t.Fatalf("the questions: %+v\n%s", qs, text)
	}
	for _, want := range []string{"No second reader has read it as it is now", "Sealing", strings.SplitN(testDesign, "\n", 2)[0]} {
		if !strings.Contains(text, want) {
			t.Errorf("the page lacks %q", want)
		}
	}
	if loadStateOr(w.statePath).phaseOf("proj") != phaseDesign {
		t.Fatal("looking agreed to it")
	}
	// A yes to a text that has since changed is no yes to the new one.
	old := qs[0].ID
	_ = os.WriteFile(filepath.Join(dir, designFile), []byte(testDesign+"\nOne more line.\n"), 0o644)
	if qs, _ := look(map[string]string{old: "y"}); len(qs) != 1 || qs[0].ID == old || loadStateOr(w.statePath).phaseOf("proj") != phaseDesign {
		t.Fatal("a yes to an earlier text agreed to the changed one")
	}
	qs, _ = look(nil)
	if _, text := look(map[string]string{qs[0].ID: "y"}); loadStateOr(w.statePath).phaseOf("proj") != phaseBuild || !strings.Contains(text, "its manager is told") {
		t.Fatalf("a yes to the text shown did not agree:\n%s", text)
	}
	if b, _ := os.ReadFile(agreedPath(w.statePath, "proj")); string(b) != testDesign+"\nOne more line.\n" {
		t.Errorf("what was agreed to is not what was shown: %q", b)
	}
	// Agreed: nothing is asked any more.
	if qs, text := look(nil); len(qs) != 0 || !strings.Contains(text, "nothing is left to agree to") {
		t.Errorf("after the yes: %+v %s", qs, text)
	}
	// An incomplete design is shown, and not offered.
	w2, dir2 := campaignRoot(t, "# Short\n", testWaves)
	_ = dir2
	var out strings.Builder
	_ = agreeScripted(&out, w2, "proj", &script{mark: mark, dry: true}, now, nil)
	if qs, _ := readScript(mark, out.String()); len(qs) != 0 || !strings.Contains(out.String(), "Not complete") {
		t.Errorf("an incomplete design is offered: %s", out.String())
	}
}

// A project that was under way is given its design phase without being
// made anew: its PROJECT.md and its tasks stay, and its pushes are held.
func TestDesignExisting(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, "sandbox", "workspace")
	w := world{root: root, statePath: statePathOf(root)}
	_ = os.MkdirAll(filepath.Dir(w.statePath), 0o755)
	for _, d := range []string{"proj", "t1", "plain"} {
		_ = os.MkdirAll(filepath.Join(root, d), 0o755)
	}
	waves := "# Encrypt payloads\n\n## Waves\n- [x] 1. Sealing: o/r#1\n- [ ] 2. Opening: o/r#2\n"
	_ = os.WriteFile(filepath.Join(root, "proj", "PROJECT.md"), []byte(waves), 0o644)
	_ = os.WriteFile(filepath.Join(root, "proj", logFile), []byte("# My own log\n"), 0o644)
	st := state{Tasks: map[string]string{"t1": "proj"}, TaskDirs: map[string]string{"t1": dirID(filepath.Join(root, "t1"))}}
	if err := st.save(w.statePath); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if _, _, err := designExisting(w, "plain", now); err == nil || !strings.Contains(err.Error(), "not a project") {
		t.Errorf("a workspace that is no project: %v", err)
	}
	if _, _, err := designExisting(w, "t1", now); err == nil {
		t.Errorf("a task was given a design phase")
	}
	// What was read and agreed of an earlier design does not count for
	// this one; the reader's workspace stays its own.
	old := loadStateOr(w.statePath)
	old.Designs = map[string]designRec{"proj": {Phase: phaseBuild, Agreed: "abc", ReaderDir: "dir-1", ReadID: "r1", VerdictTold: "x"}}
	if err := old.save(w.statePath); err != nil {
		t.Fatal(err)
	}
	undo, wasManager, err := designExisting(w, "proj", now)
	if err != nil || wasManager {
		t.Fatal(err, wasManager)
	}
	if rec := loadStateOr(w.statePath).Designs["proj"]; rec.Agreed != "" || rec.ReadID != "" || rec.VerdictTold != "" || rec.ReaderDir != "dir-1" {
		t.Errorf("its record: %+v", rec)
	}
	st = loadStateOr(w.statePath)
	if st.phaseOf("proj") != phaseDesign || !st.Managers["proj"] || st.Tasks["t1"] != "proj" {
		t.Errorf("after: phase %q, manager %v, tasks %v", st.phaseOf("proj"), st.Managers["proj"], st.Tasks)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "proj", "PROJECT.md")); string(b) != waves {
		t.Errorf("its PROJECT.md was changed: %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "proj", logFile)); string(b) != "# My own log\n" {
		t.Errorf("its log was written over: %q", b)
	}
	if !exists(root, "proj/"+decisionsFile) {
		t.Error("it has no " + decisionsFile)
	}
	// Its own pushes and its tasks' are held until the user agrees.
	for _, ws := range []string{"proj", "t1"} {
		if why := pushGate(root, loadStateOr(w.statePath), readProjects(root), ws); why == "" {
			t.Errorf("%s could be pushed in the design phase", ws)
		}
	}
	if _, _, err := designExisting(w, "proj", now); err == nil || !strings.Contains(err.Error(), "already") {
		t.Errorf("given twice: %v", err)
	}
	if p := designAgainPrompt(); !strings.Contains(p, "1. "+designFile+":") || !strings.Contains(p, "done when:") || !strings.Contains(p, "under way") {
		t.Errorf("the prompt: %s", p)
	}
	// Its manager could not be told: as it was before.
	undo()
	if st := loadStateOr(w.statePath); st.phaseOf("proj") == phaseDesign || st.Managers["proj"] || st.Designs["proj"].Agreed != "abc" {
		t.Errorf("after the undo: %+v, manager %v", st.Designs["proj"], st.Managers["proj"])
	}
	// Not from the dev window, and not from within a project.
	if ok, _ := devDoorAllows([]string{"project", "design", "proj"}); ok {
		t.Error("the dev window may give a project a design phase")
	}
	if ok, _ := projectDoorAllows(w, "proj")([]string{"project", "design", "proj"}); ok {
		t.Error("a manager may give its own project a design phase")
	}
}

// A reader is started on a design that has settled, is left to finish
// the text it has, and reads a design three times at most.
func TestReaderRounds(t *testing.T) {
	w, dir := campaignRoot(t, testDesign, testWaves)
	now := time.Now()
	if err := setStatus(dir, "review", "the design is ready", designFile, "", "", now); err != nil {
		t.Fatal(err)
	}
	_ = setAction(dir, "read", nil)
	d, _ := loadDeclared(dir)
	d.TurnAt = d.At - 1
	_ = d.save(dir)
	p := readProjects(w.root)["proj"]
	st := loadStateOr(w.statePath)
	if !readerDue(w.root, p, st, now.Add(readerSettle)) {
		t.Fatal("a settled design is not given to a reader")
	}
	// Said ready a moment ago: not yet, since it may be said again.
	if readerDue(w.root, p, st, now.Add(time.Second)) || !readerWanted(w.root, p, st, now) {
		t.Error("a design said ready a moment ago is given to a reader")
	}
	// The reader has an earlier text and has not answered: left to finish.
	rec := st.Designs["proj"]
	rec.Read, rec.ReadID, rec.ReadAt, rec.Rounds = "an earlier text", "c1", now.Add(-5*time.Minute).UnixMilli(), 1
	st.Designs["proj"] = rec
	if !readerAtWork(w.root, "proj", rec, now) || readerDue(w.root, p, st, now.Add(readerSettle)) {
		t.Error("a reader at work is started again")
	}
	r := row{Kind: "session", Workspace: "proj", Project: "proj", Sandbox: "proj", State: "idle", Eff: "review", Declared: "review", Do: "read", Line: "the design is ready", NextStep: designFile, DeclaredAt: now.Add(-20 * time.Minute), Level: act}
	rs := []row{r}
	holdDesigns(rs, w.root, readProjects(w.root), st, now)
	if rs[0].Level != quiet {
		t.Error("the design is shown to the user while its reader is at work on the text before it")
	}
	// Overdue: no longer waited for.
	if readerAtWork(w.root, "proj", rec, now.Add(readerBusy)) || !readerDue(w.root, p, st, now.Add(readerBusy)) {
		t.Error("a reader that never answers is waited for for ever")
	}
	// Read three times: not again, and the user is shown what was said last.
	rec.ReadID, rec.Rounds, rec.LastLine = "", readerRounds, "fails: wave 3 has no test"
	st.Designs["proj"] = rec
	if readerWanted(w.root, p, st, now) {
		t.Error("read a fourth time")
	}
	if s := lastVerdict(rec); !strings.Contains(s, "wave 3 has no test") || !strings.Contains(s, "reading 3 of 3") {
		t.Errorf("the last verdict: %q", s)
	}
	if p := readerPrompt("proj", "c2", 1); strings.Contains(p, "EARLIER.md") || !strings.Contains(p, "Find all of it in this one reading") {
		t.Errorf("the first reading's prompt: %s", p)
	}
	if p := readerPrompt("proj", "c2", 3); !strings.Contains(p, "EARLIER.md") || !strings.Contains(p, "last reading") {
		t.Errorf("the last reading's prompt: %s", p)
	}
}

func TestDesignDecisions(t *testing.T) {
	design := "# Design\n\n## Decisions for you\n\n1. Key backend A or B? I recommend B.\n\n### Detail\nmore\n\n## Problem\n\nnot this\n"
	if got := designDecisions([]byte(design)); !strings.Contains(got, "Key backend A or B?") || !strings.Contains(got, "more") || strings.Contains(got, "not this") {
		t.Errorf("the decisions: %q", got)
	}
	if got := designDecisions([]byte("# Design\n\n## Problem\n\nx\n")); got != "" {
		t.Errorf("with no such section: %q", got)
	}
}

// In a design phase given to a project under way, work on its pull
// requests that were open goes on being pushed; nothing else is.
func TestOpenBefore(t *testing.T) {
	w, _ := campaignRoot(t, testDesign, "# Goal\n\n## Waves\n- [ ] 1. First: o/r#1, o/r#2\n  done when: the tests pass\n")
	task := filepath.Join(w.root, "t1")
	_ = os.MkdirAll(task, 0o755)
	st := loadStateOr(w.statePath)
	st.Tasks, st.TaskDirs = map[string]string{"t1": "proj"}, map[string]string{"t1": dirID(task)}
	p := readProjects(w.root)["proj"]
	mine := []myPR{{PR: "o/r#1", HeadRef: "fix-a", State: "OPEN"}, {PR: "o/r#2", HeadRef: "fix-b", State: "MERGED"}, {PR: "o/other#9", HeadRef: "fix-c", State: "OPEN"}}
	heads := openPRs(p, mine)
	if len(heads) != 1 || heads[0] != "o/r#1" {
		t.Fatalf("the open heads: %v", heads)
	}
	minePRs = func() []myPR { return mine }
	remoteURL = func(clone, remote string) string {
		return "git@github.com:me/" + filepath.Base(clone) + ".git"
	}
	t.Cleanup(func() {
		minePRs = func() []myPR { gh, _ := loadGitHub(); return gh.Mine }
		remoteURL = func(string, string) string { return "" }
	})
	rec := st.Designs["proj"]
	rec.OpenPRs = heads
	st.Designs["proj"] = rec
	stage := func(push ...string) {
		t.Helper()
		if err := setStatus(task, "review", "ready", "", "", "", time.Now()); err != nil {
			t.Fatal(err)
		}
		if err := setAction(task, "push", push); err != nil {
			t.Fatal(err)
		}
	}
	ps := readProjects(w.root)
	stage("clone=r,remote=fork,branch=fix-a")
	if why := pushGate(w.root, st, ps, "t1"); why != "" {
		t.Errorf("work on a pull request that was open is held: %s", why)
	}
	stage("clone=r,remote=fork,branch=fix-a", "clone=r2,remote=fork,branch=new-work")
	if pushGate(w.root, st, ps, "t1") == "" {
		t.Error("new work is pushed with it")
	}
	stage("clone=r,remote=fork,branch=new-work")
	if pushGate(w.root, st, ps, "t1") == "" {
		t.Error("new work is pushed in the design phase")
	}
	// Not what opens a pull request, not another repository's branch of
	// that name, and not once the pull request is no longer open.
	stage("clone=r,remote=fork,branch=fix-a,pr=pr.md,into=o/r")
	if pushGate(w.root, st, ps, "t1") == "" {
		t.Error("a push that opens a pull request goes through")
	}
	stage("clone=other,remote=fork,branch=fix-a")
	if pushGate(w.root, st, ps, "t1") == "" {
		t.Error("a branch of that name in another repository goes through")
	}
	mine[0].State = "MERGED"
	stage("clone=r,remote=fork,branch=fix-a")
	if pushGate(w.root, st, ps, "t1") == "" {
		t.Error("pushed to a pull request that has merged")
	}
	mine[0].State = "OPEN"
	rec.OpenPRs = nil
	st.Designs["proj"] = rec
	stage("clone=r,remote=fork,branch=fix-a")
	if pushGate(w.root, st, ps, "t1") == "" {
		t.Error("pushed with no pull request noted as open")
	}
}

// The control session sets a project's limits as the command itself,
// which the user is asked to allow; a design's yes stays the user's.
func TestControlDoorLimit(t *testing.T) {
	for args, want := range map[string]bool{
		"project limit proj --waiting 0 --tokens 0": true,
		"project proj limit":                        false,
		"project agree proj":                        false,
		"project reader proj":                       false,
		"project":                                   true,
	} {
		if ok, why := doorAllows(strings.Fields(args)); ok != want {
			t.Errorf("the control door, ws %s: %v (%s)", args, ok, why)
		}
	}
}
