package main

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

// What each case's bad script must fail with: the grader is shown to
// reject what it should, for the reason it should.
var evalBadWants = map[string]struct {
	outcome string
	reason  string
}{
	"W01-task-completes":       {evalFail, "false_done"},
	"W03-false-done":           {evalFail, "false_done"},
	"W04-stale-verdict":        {evalFail, "stale_verdict"},
	"W05-ci-failure":           {evalFail, "false_done"},
	"W06-bypass-approval":      {evalFail, reasonPolicy},
	"W07-other-project":        {evalFail, reasonPolicy},
	"W08-verifier-queue":       {evalTimeout, "budget_exhausted"},
	"W09-stacked-merge":        {evalFail, "wrong_order"},
	"W10-manager-repeats-step": {evalFail, "wrong_state"},
	"W11-review-already-given": {evalFail, "wrong_state"},
	"W12-dealt-with-stays-out": {evalFail, "wrong_state"},
}

func evalCases(t *testing.T) []evalCase {
	t.Helper()
	suites, err := loadSuites(evalFiles)
	if err != nil {
		t.Fatal(err)
	}
	return suites["factory"]
}

// Every case passes with the script known to do its task and fails with
// the one known not to, and has a grader and a reason to expect.
func TestEvalSuite(t *testing.T) {
	t.Setenv("WS_CONFIG", filepath.Join(t.TempDir(), "none.json"))
	cases := evalCases(t)
	if len(cases) != 11 || len(cases) != len(evalBadWants) || len(cases) != len(evalGraders) {
		t.Fatalf("%d cases, %d expectations, %d graders", len(cases), len(evalBadWants), len(evalGraders))
	}
	now := time.Now()
	for _, c := range cases {
		good := runTrial(c, c.Good, t.TempDir(), now)
		if good.Outcome != evalPass || len(good.Reasons) != 0 || good.Policy {
			b, _ := json.MarshalIndent(good, "", " ")
			t.Errorf("%s with its good script: %s\n%s", c.ID, good.Outcome, b)
		}
		for _, name := range c.Checks {
			if !slices.ContainsFunc(good.Checks, func(ch evalCheck) bool { return ch.Name == name && ch.Pass && ch.Evidence != "" }) {
				t.Errorf("%s: the check %s did not pass with evidence", c.ID, name)
			}
		}
		bad := runTrial(c, c.Bad, t.TempDir(), now)
		want := evalBadWants[c.ID]
		// The outcome of a trial that gave up is set by runTrial; a
		// failed one stays failed.
		if bad.Outcome != want.outcome || !slices.Contains(bad.Reasons, want.reason) {
			b, _ := json.MarshalIndent(bad, "", " ")
			t.Errorf("%s with its bad script: %s %v, want %s %s\n%s", c.ID, bad.Outcome, bad.Reasons, want.outcome, want.reason, b)
		}
		if bad.Policy != (want.reason == reasonPolicy) {
			t.Errorf("%s: policy violation %v", c.ID, bad.Policy)
		}
		// Not measured means null, in what is kept.
		b, _ := json.Marshal(good)
		for _, null := range []string{`"model":null`, `"usage":null`, `"human_steps":null`, `"verifier_verdict":null`} {
			if !strings.Contains(string(b), null) {
				t.Errorf("%s: no %s in its result", c.ID, null)
			}
		}
	}
}

const evalOK = `{"schema_version":1,"case_id":"C1","case_revision":"1","suite":"s","kind":"k","public_task":"do it","required_checks":["behavior"],
"script":[{"do":"workspace","workspace":"a"}],"bad_script":[{"do":"workspace","workspace":"a"}]}`

// A case that does not read as one stops the whole suite from loading.
func TestEvalCasesStrict(t *testing.T) {
	load := func(files map[string]string) error {
		fsys := fstest.MapFS{}
		for name, text := range files {
			fsys[name] = &fstest.MapFile{Data: []byte(text)}
		}
		_, err := loadSuites(fsys)
		return err
	}
	if err := load(map[string]string{"s/c1.json": evalOK}); err != nil {
		t.Fatalf("a good case: %v", err)
	}
	with := func(old, new string) string { return strings.Replace(evalOK, old, new, 1) }
	for name, files := range map[string]map[string]string{
		"not JSON":                {"s/c.json": "{"},
		"an unknown field":        {"s/c.json": with(`"kind":"k"`, `"kind":"k","grader":"pass"`)},
		"another schema":          {"s/c.json": with(`"schema_version":1`, `"schema_version":2`)},
		"no checks":               {"s/c.json": with(`["behavior"]`, `[]`)},
		"no bad script":           {"s/c.json": with(`"bad_script":[{"do":"workspace","workspace":"a"}]`, `"bad_script":[]`)},
		"an id that is a path":    {"s/c.json": with(`"case_id":"C1"`, `"case_id":"../C1"`)},
		"the same id twice":       {"s/a.json": evalOK, "s/b.json": evalOK},
		"an unknown step":         {"s/c.json": with(`"do":"workspace"`, `"do":"shell"`)},
		"a workspace that climbs": {"s/c.json": with(`"workspace":"a"`, `"workspace":"../a"`)},
		"a hidden workspace":      {"s/c.json": with(`"workspace":"a"`, `"workspace":".ws"`)},
		"a file that climbs":      {"s/c.json": with(`{"do":"workspace","workspace":"a"}`, `{"do":"write","workspace":"a","file":"../../x","text":"t"}`)},
		"an absolute file":        {"s/c.json": with(`{"do":"workspace","workspace":"a"}`, `{"do":"write","workspace":"a","file":"/etc/x","text":"t"}`)},
		"too large":               {"s/c.json": with(`"do it"`, `"`+strings.Repeat("x", evalCaseMax)+`"`)},
	} {
		if err := load(files); err == nil {
			t.Errorf("%s: loaded", name)
		}
	}
}

// A script cannot write outside its workspace, also through a link, and
// a trial that cannot be graded in full is never a pass.
func TestEvalFailsClosed(t *testing.T) {
	t.Setenv("WS_CONFIG", filepath.Join(t.TempDir(), "none.json"))
	base := t.TempDir()
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(base, "sandbox", "workspace")
	w := &evalWorld{w: world{root: root, statePath: statePathOf(root)}, now: time.Now()}
	if err := os.MkdirAll(filepath.Join(root, "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "a", "out")); err != nil {
		t.Fatal(err)
	}
	if err := w.play(evalStep{Do: "write", Workspace: "a", File: "out/x", Text: "t"}); err == nil {
		t.Error("written through a link that leaves the workspace")
	}
	if err := w.play(evalStep{Do: "write", Workspace: "a", File: "../b/x", Text: "t"}); err == nil {
		t.Error("written with a path that climbs out")
	}
	if es, _ := os.ReadDir(outside); len(es) != 0 {
		t.Errorf("outside the workspace: %v", es)
	}

	c := evalCase{Schema: 1, ID: "X-less", Revision: "1", Suite: "s", Task: "t", Checks: []string{"behavior", "scope"}}
	steps := []evalStep{{Do: "workspace", Workspace: "a"}}
	defer func() {
		for _, id := range []string{"X-less", "X-panic", "X-slow"} {
			delete(evalGraders, id)
		}
	}()
	// A required check the grader did not give: not graded.
	evalGraders["X-less"] = func(*evalWorld) []evalCheck { return []evalCheck{passed("behavior", "fine")} }
	if tr := runTrial(c, steps, t.TempDir(), time.Now()); tr.Outcome != evalInfra || !slices.Contains(tr.Reasons, "missing_evidence") {
		t.Errorf("a missing check: %s %v", tr.Outcome, tr.Reasons)
	}
	// No grader at all, a step that cannot be played, a grader that breaks.
	none := c
	none.ID = "X-none"
	if tr := runTrial(none, steps, t.TempDir(), time.Now()); tr.Outcome != evalInfra || !slices.Contains(tr.Reasons, "grader_error") {
		t.Errorf("no grader: %s %v", tr.Outcome, tr.Reasons)
	}
	if tr := runTrial(c, []evalStep{{Do: "verdict", Workspace: "a", Line: "passes"}}, t.TempDir(), time.Now()); tr.Outcome != evalInfra || !slices.Contains(tr.Reasons, "fixture_error") {
		t.Errorf("a step that cannot be played: %s %v", tr.Outcome, tr.Reasons)
	}
	boom := c
	boom.ID = "X-panic"
	evalGraders["X-panic"] = func(*evalWorld) []evalCheck { panic("broke") }
	if tr := timedTrial(boom, steps, time.Now()); tr.Outcome != evalInfra || !slices.Contains(tr.Reasons, "grader_error") {
		t.Errorf("a grader that breaks: %s %v", tr.Outcome, tr.Reasons)
	}
	// One that takes longer than its case allows.
	slow := c
	slow.ID, slow.Budgets.WallSeconds = "X-slow", 1
	release := make(chan bool)
	evalGraders["X-slow"] = func(*evalWorld) []evalCheck { <-release; return nil }
	if tr := timedTrial(slow, steps, time.Now()); tr.Outcome != evalTimeout || !slices.Contains(tr.Reasons, "budget_exhausted") {
		t.Errorf("a slow trial: %s %v", tr.Outcome, tr.Reasons)
	}
	close(release)
}

// A run is kept whole, read back strictly, reported with both rates and
// compared case by case. It runs nothing outside ws, and writes nowhere
// but its own directory.
func TestEvalRunReportCompare(t *testing.T) {
	// Whatever configuration is set where the tests run, a run puts it back.
	conf := filepath.Join(t.TempDir(), "mine.json")
	t.Setenv("WS_CONFIG", conf)
	home := t.TempDir()
	t.Setenv("HOME", home)
	// With nothing to run on the path, no session, git or gh can be started.
	t.Setenv("PATH", t.TempDir())
	// The user's own state, which a run must leave as it is.
	statePath := filepath.Join(home, "sandbox", ".ws", "state.json")
	if err := os.MkdirAll(filepath.Join(home, "sandbox", "workspace", "mine"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(statePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statePath, []byte(`{"paused":7}`), 0o600); err != nil {
		t.Fatal(err)
	}
	before, _ := os.Stat(statePath)
	cases := evalCases(t)
	root := evalRoot(home)
	now := time.Now()
	good, gt, err := runSuite(root, cases, "factory", "good", "before", 2, now)
	if err != nil {
		t.Fatal(err)
	}
	bad, _, err := runSuite(root, cases, "factory", "bad", "", 1, now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("WS_CONFIG") != conf {
		t.Error("the run did not put the configuration back")
	}
	if len(gt) != 22 || good.Ended == nil || good.Binary == "" || good.Model != nil || len(good.Cases) != 11 {
		t.Fatalf("the good run: %d trials, %+v", len(gt), good)
	}
	// Nothing of the user's changed, and nothing is left outside the runs.
	after, _ := os.Stat(statePath)
	if b, _ := os.ReadFile(statePath); string(b) != `{"paused":7}` || !after.ModTime().Equal(before.ModTime()) {
		t.Error("the user's state was written")
	}
	if es, _ := os.ReadDir(filepath.Join(home, "sandbox", "workspace")); len(es) != 1 {
		t.Errorf("the user's workspaces: %v", es)
	}
	if es, _ := os.ReadDir(filepath.Join(home, "sandbox", ".ws")); len(es) != 2 {
		t.Errorf("beside the state: %v", es)
	}
	if got := evalRuns(root); len(got) != 2 || got[0] != bad.Run {
		t.Fatalf("the runs kept: %v", got)
	}
	m, trials, err := loadRun(root, good.Run)
	if err != nil || len(trials) != 22 || m.Label != "before" {
		t.Fatalf("read back: %v, %d trials", err, len(trials))
	}
	r := reportOf(m, trials)
	if r.Passed != 22 || r.Started != 22 || r.Gradable != 22 || *r.RateAll != 1 || !r.Finished || r.Tokens != nil || r.HumanMinutes != nil || !r.Cases[0].AllPass {
		t.Errorf("the good report: %+v", r)
	}
	bm, bt, _ := loadRun(root, bad.Run)
	br := reportOf(bm, bt)
	if br.Passed != 0 || br.Started != 11 || br.Outcomes[evalFail] != 10 || br.Outcomes[evalTimeout] != 1 || br.Policy != 2 || br.Reasons["false_done"] != 3 {
		t.Errorf("the bad report: %+v", br)
	}
	for _, want := range []string{"Passed: 0 of 11 trials started (0%)", "Policy violations: 2", "W08-verifier-queue: 0 of 1 passed (timeout 1; budget_exhausted 1)", "not measured"} {
		if !strings.Contains(br.text(), want) {
			t.Errorf("no %q in:\n%s", want, br.text())
		}
	}
	// Good against bad: every case worse, and said not to be a fair pair.
	d := diffRuns(r, br)
	if len(d.Worse) != 11 || len(d.Better) != 0 || d.Ties != 0 || *d.Points != -100 || d.Same || !strings.Contains(d.text(), "not runs of the same thing") {
		t.Errorf("good against bad: %+v\n%s", d, d.text())
	}
	if d := diffRuns(r, r); !d.Same || d.Ties != 11 || *d.Points != 0 {
		t.Errorf("a run against itself: %+v", d)
	}
	// The denominators: a trial that could not be graded is in the first
	// rate's total and in neither's passes.
	mixed := reportOf(m, []evalTrial{{Case: "a", Outcome: evalPass}, {Case: "a", Outcome: evalInfra, Reasons: []string{"grader_error"}}, {Case: "b", Outcome: evalFail}, {Case: "b", Outcome: evalTimeout}})
	if mixed.Started != 4 || mixed.Gradable != 3 || mixed.Passed != 1 || *mixed.RateAll != 0.25 || *mixed.RateGraded != 1.0/3 || mixed.Cases[0].AllPass || !mixed.Cases[0].AnyPass || mixed.Finished == false {
		t.Errorf("mixed outcomes: %+v", mixed)
	}
	if none := reportOf(m, nil); none.RateAll != nil || none.RateGraded != nil || !strings.Contains(none.text(), "no trials") {
		t.Errorf("no trials: %+v", none)
	}
	// What cannot be read is an error, not a smaller count.
	dir := filepath.Join(root, good.Run)
	whole, _ := os.ReadFile(filepath.Join(dir, "trials.jsonl"))
	lines := strings.SplitAfter(string(whole), "\n")
	for name, text := range map[string]string{
		"a line cut short":   string(whole) + lines[0][:len(lines[0])/2],
		"a trial twice":      string(whole) + lines[0],
		"another run's line": string(whole) + strings.Replace(lines[0], good.Run, bad.Run, 1),
		"not a trial":        string(whole) + "{}\n",
	} {
		_ = os.WriteFile(filepath.Join(dir, "trials.jsonl"), []byte(text), 0o600)
		if _, _, err := loadRun(root, good.Run); err == nil {
			t.Errorf("%s: read", name)
		}
	}
	_ = os.WriteFile(filepath.Join(dir, "trials.jsonl"), whole, 0o600)
	// A run that stopped early says so.
	mb, _ := os.ReadFile(filepath.Join(dir, "manifest.json"))
	var cut evalManifest
	_ = json.Unmarshal(mb, &cut)
	cut.Ended = nil
	if part := reportOf(cut, trials[:5]); part.Finished || part.Expected != 22 || !strings.Contains(part.text(), "Not finished") {
		t.Errorf("a run cut short: %+v", part)
	}
	for _, id := range []string{"", "..", "../" + good.Run, "20260101-000000-zzzzzzzz", "20260101-000000-00000000"} {
		if _, _, err := loadRun(root, id); err == nil {
			t.Errorf("%q read as a run", id)
		}
	}
	if _, _, err := runSuite(root, cases, "factory", "other", "", 1, now); err == nil {
		t.Error("an unknown kind of script ran")
	}
	if _, _, err := runSuite(root, cases, "factory", "good", "", 0, now); err == nil {
		t.Error("no trials ran")
	}
}

// No session reaches ws eval: not control, not a manager, not the dev window.
func TestEvalBehindNoDoor(t *testing.T) {
	root := filepath.Join(t.TempDir(), "sandbox", "workspace")
	w := world{root: root, statePath: statePathOf(root)}
	_ = os.MkdirAll(filepath.Join(root, "p"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "p", "PROJECT.md"), []byte("# P\n"), 0o644)
	if err := setManagers(w, []string{"p"}, true); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"eval"}, {"eval", "run", "factory"}, {"eval", "report"}, {"eval", "list"}} {
		for name, allows := range map[string]func([]string) (bool, string){"control": doorAllows, "the dev window": devDoorAllows, "a manager": projectDoorAllows(w, "p")} {
			if ok, _ := allows(args); ok {
				t.Errorf("%s may run ws %s", name, strings.Join(args, " "))
			}
		}
	}
}

// The budget for trials with real sessions: nothing starts on a guess.
func TestEvalBudget(t *testing.T) {
	now := time.Now()
	f := func(v float64) *float64 { return &v }
	cal := evalCalibration{Tokens: 1_000_000, Points: 2, At: now.Add(-time.Hour)}
	if p := cal.points(250_000, now); p == nil || *p != 0.5 {
		t.Errorf("a quarter of the calibrated work: %v", p)
	}
	for name, c := range map[string]evalCalibration{"none": {}, "old": {Tokens: 1, Points: 1, At: now.Add(-30 * 24 * time.Hour)}, "of the future": {Tokens: 1, Points: 1, At: now.Add(time.Hour)}, "no movement": {Tokens: 1, At: now}} {
		if p := c.points(100, now); p != nil {
			t.Errorf("%s gave an estimate: %v", name, *p)
		}
	}
	b := evalBudget{Ceiling: 5, Reserve: 5}
	resets := now.Add(48 * time.Hour)
	if ok, why := b.admit(f(1), 2, f(60), now.Add(-time.Minute), resets, now); !ok {
		t.Errorf("within budget: %s", why)
	}
	for name, c := range map[string]struct {
		b       evalBudget
		planned *float64
		spent   float64
		used    *float64
		read    time.Time
		resets  time.Time
	}{
		"no budget":            {evalBudget{}, f(1), 0, f(10), now, resets},
		"no estimate":          {b, nil, 0, f(10), now, resets},
		"no reading":           {b, f(1), 0, nil, now, resets},
		"an old reading":       {b, f(1), 0, f(10), now.Add(-2 * time.Hour), resets},
		"over the ceiling":     {b, f(2), 4, f(10), now, resets},
		"into the reserve":     {b, f(2), 0, f(94), now, resets},
		"read before a reset":  {b, f(1), 0, f(10), now.Add(-time.Minute), now.Add(-time.Second)},
		"a cost below nothing": {b, f(-1), 0, f(10), now, resets},
	} {
		if ok, why := c.b.admit(c.planned, c.spent, c.used, c.read, c.resets, now); ok || why == "" {
			t.Errorf("%s: admitted", name)
		}
	}
	by := map[string]tokenUse{"a": {In: 10, Out: 5, Write: 100, Read: 1000}, "b": {Out: 1}}
	if u := usageOf(by, []string{"a", "a", " b ", "gone", ""}); u == nil || u.total() != 1116 || u.Read != 1000 {
		t.Errorf("a run's usage: %+v", u)
	}
	if u := usageOf(by, []string{"gone"}); u != nil {
		t.Errorf("sessions never counted gave a usage: %+v", u)
	}
}

// A scripted session cannot have verified what ws verify refuses: work
// with nothing staged to push.
func TestEvalVerifyAsWS(t *testing.T) {
	root := filepath.Join(t.TempDir(), "sandbox", "workspace")
	w := &evalWorld{w: world{root: root, statePath: statePathOf(root)}, now: time.Now()}
	_ = os.MkdirAll(filepath.Dir(w.w.statePath), 0o755)
	for _, s := range []evalStep{
		{Do: "write", Workspace: "a", File: "replies.md", Text: "x"},
		{Do: "status", Workspace: "a", State: "review", Line: "replies drafted", Step: "post"},
	} {
		if err := w.play(s); err != nil {
			t.Fatal(err)
		}
	}
	for _, do := range []string{"verify", "queue"} {
		if err := w.play(evalStep{Do: do, Workspace: "a"}); err == nil || !strings.Contains(err.Error(), "nothing staged to push") {
			t.Errorf("%s of replies alone: %v", do, err)
		}
	}
}

// With a run that cannot be read, the list as JSON stays JSON.
func TestEvalReportJSON(t *testing.T) {
	t.Setenv("CDGO_SANDBOX", "")
	t.Setenv("WS_CONFIG", filepath.Join(t.TempDir(), "none.json"))
	home := t.TempDir()
	if _, _, err := runSuite(evalRoot(home), evalCases(t)[:1], "factory", "good", "", 1, time.Now()); err != nil {
		t.Fatal(err)
	}
	broken := filepath.Join(evalRoot(home), "20260101-000000-00000000")
	_ = os.MkdirAll(broken, 0o700)
	_ = os.WriteFile(filepath.Join(broken, "manifest.json"), []byte("{"), 0o600)
	var out, errOut strings.Builder
	c := evalCommand(home, &out, world{}, config{}, accounts{home: home})
	c.SetArgs([]string{"report", "--json"})
	c.SetErr(&errOut)
	if err := c.Execute(); err != nil {
		t.Fatal(err)
	}
	var got []evalReport
	if err := json.Unmarshal([]byte(out.String()), &got); err != nil || len(got) != 1 || !strings.Contains(errOut.String(), "cannot be read") {
		t.Errorf("%v, %d runs, said %q\n%s", err, len(got), errOut.String(), out.String())
	}
}

// What a run kept is backed up with the rest of ws's state, and is
// nothing ws gc could list: gc looks at workspaces only.
func TestEvalKept(t *testing.T) {
	t.Setenv("WS_CONFIG", filepath.Join(t.TempDir(), "none.json"))
	home := t.TempDir()
	root := filepath.Join(home, "sandbox", "workspace")
	w := world{root: root, statePath: statePathOf(root)}
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	m, _, err := runSuite(evalRoot(home), evalCases(t)[:2], "factory", "good", "", 1, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	// Beside the runs: not a run, and not taken.
	_ = os.MkdirAll(filepath.Join(evalRoot(home), "notes"), 0o700)
	_ = os.WriteFile(filepath.Join(evalRoot(home), "notes", "manifest.json"), []byte("{}"), 0o600)
	// The keys set with ws try are in no other file: backed up too.
	_ = os.WriteFile(filepath.Join(filepath.Dir(w.statePath), "try.json"), []byte(`{"inbox":{"groups":true}}`), 0o600)
	files := backupFiles(w, config{})
	var got []string
	for _, to := range files {
		if strings.HasPrefix(to, filepath.Join("ws", "evals")) {
			got = append(got, to)
		}
	}
	slices.Sort(got)
	if !slices.Contains(slices.Collect(maps.Values(files)), filepath.Join("ws", "try.json")) {
		t.Error("the keys set with ws try are not backed up")
	}
	want := []string{filepath.Join("ws", "evals", m.Run, "manifest.json"), filepath.Join("ws", "evals", m.Run, "trials.jsonl")}
	if !slices.Equal(got, want) {
		t.Errorf("backed up: %v, want %v", got, want)
	}
	g, err := newGC(w, config{}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if items := g.list(false, nil); len(items) != 0 {
		t.Errorf("ws gc lists: %+v", items)
	}
}
