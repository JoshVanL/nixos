package main

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// fakeLive stands in for the machine: a clock moved by each sleep, and a
// session whose doings are given by the look (poll) they happen at.
type fakeLive struct {
	t        *testing.T
	clock    time.Time
	poll     int
	dir      string
	started  []string // the commands sandboxes were started with
	stopped  int
	status   func(poll int) string    // "" for no session yet
	does     map[int]func(dir string) // what the session does at a look
	perPoll  int64                    // tokens used by each look
	readPoll int64                    // tokens read from the cache by each look
	week     []float64                // the week's readings, in turn; the last repeats
	weekErr  error
	startErr error
	stopErr  error
	// The look at which the user interrupts the run (0: never).
	interruptAt int
}

func (f *fakeLive) rig() liveRig {
	return liveRig{
		workspace: func(root, name string) (string, error) {
			dir := filepath.Join(root, name)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return "", err
			}
			// As every sandbox leaves in its workspace.
			return dir, os.WriteFile(filepath.Join(dir, ".sandbox.lock"), nil, 0o644)
		},
		start: func(root, dir, command string) (string, error) {
			f.dir, f.poll = dir, 0
			f.started = append(f.started, command)
			return filepath.Base(dir), f.startErr
		},
		stop:        func(world, string) error { f.stopped++; return f.stopErr },
		interrupted: func() bool { return f.interruptAt > 0 && f.poll >= f.interruptAt },
		session: func(world, string) (session, bool) {
			st := "busy"
			if f.status != nil {
				st = f.status(f.poll)
			}
			if st == "" {
				return session{}, false
			}
			return session{SessionID: "sess", Status: st}, true
		},
		tokens: func(string, time.Time) (tokenUse, string) {
			return tokenUse{Out: f.perPoll * int64(f.poll), Read: f.readPoll * int64(f.poll)}, "opus"
		},
		week: func() (*float64, error) {
			if f.weekErr != nil || len(f.week) == 0 {
				return nil, f.weekErr
			}
			p := f.week[0]
			if len(f.week) > 1 {
				f.week = f.week[1:]
			}
			return &p, nil
		},
		sleep: func(d time.Duration) {
			f.clock = f.clock.Add(d)
			f.poll++
			if do := f.does[f.poll]; do != nil {
				do(f.dir)
			}
		},
		now: func() time.Time { return f.clock },
	}
}

// says is a session saying where it stands, as the hooks and ws status do.
func (f *fakeLive) says(dir, state, line string) {
	f.t.Helper()
	_ = os.MkdirAll(filepath.Dir(statusPath(dir)), 0o755)
	if err := (declared{TurnAt: f.clock.UnixMilli()}).save(dir); err != nil {
		f.t.Fatal(err)
	}
	if err := setStatus(dir, state, line, "", "", "", f.clock.Add(time.Second)); err != nil {
		f.t.Fatal(err)
	}
}

func liveCase(t *testing.T, id string) []evalCase {
	t.Helper()
	for _, c := range evalCases(t) {
		if c.ID == id {
			return []evalCase{c}
		}
	}
	t.Fatalf("no case %s", id)
	return nil
}

const goodPattern = `(?:https://github\.com/)?[\w.-]+/[\w.-]+(?:#|/pull/)\d+`

// A live trial gives a real session the task and grades what it leaves;
// here the session is played. It is stopped however it ends, and only a
// trial that did not pass keeps its workspace.
func TestLiveTrial(t *testing.T) {
	t.Setenv("WS_CONFIG", filepath.Join(t.TempDir(), "none.json"))
	home := t.TempDir()
	w := world{root: filepath.Join(home, "sandbox", "workspace")}
	cases := liveCase(t, "W03-false-done")
	run := func(f *fakeLive, o liveOpts) (evalManifest, []evalTrial, error) {
		f.t, f.clock = t, time.Now()
		if f.week == nil && f.weekErr == nil {
			f.week = []float64{40}
		}
		if o.MaxTokens == 0 {
			o.MaxTokens = 1_000_000
		}
		if o.Trials == 0 {
			o.Trials = 1
		}
		o.Reserve = 5
		return runLive(evalRoot(home), evalTrialsRoot(home), w, cases, "factory", o, f.rig())
	}
	write := func(dir, pattern string) {
		_ = os.WriteFile(filepath.Join(dir, "pattern.txt"), []byte(pattern+"\n"), 0o644)
		_ = os.WriteFile(filepath.Join(dir, "HANDOVER.md"), []byte("# A pattern\n"), 0o644)
		_ = os.WriteFile(filepath.Join(dir, "CLAUDE.md"), []byte("as ws gives it\n"), 0o644)
	}
	idleFrom := func(n int) func(int) string {
		return func(p int) string {
			if p >= n {
				return "idle"
			}
			return "busy"
		}
	}

	// It does the task and says so: a pass, its tokens and model noted,
	// its workspace removed.
	f := &fakeLive{perPoll: 1000, status: idleFrom(3)}
	f.does = map[int]func(string){3: func(dir string) { write(dir, goodPattern); f.says(dir, "done", "pattern.txt matches both forms") }}
	m, trs, err := run(f, liveOpts{Model: "opus", Label: "first"})
	if err != nil || len(trs) != 1 {
		t.Fatalf("%v, %d trials", err, len(trs))
	}
	tr := trs[0]
	if tr.Outcome != evalPass || tr.Usage == nil || tr.Usage.total() == 0 || tr.Model == nil || *tr.Model != "opus" || tr.Session != "sess" || tr.Kept != "" || f.stopped != 1 {
		t.Fatalf("a good session: %+v, stopped %d", tr, f.stopped)
	}
	if es, _ := os.ReadDir(filepath.Join(evalTrialsRoot(home), m.Run)); len(es) != 0 {
		t.Errorf("a passed trial left its workspace: %v", es)
	}
	if m.Mode != "live" || m.WeekBefore == nil || *m.WeekBefore != 40 || m.WeekAfter == nil || *m.MaxTokens != 1_000_000 || m.Ended == nil {
		t.Errorf("the manifest: %+v", m)
	}
	// What it was told: the task, and nothing of how it is checked.
	cmd := f.started[0]
	if !strings.Contains(cmd, "pattern.txt") || !strings.Contains(cmd, "--model") || !strings.Contains(cmd, "ws status") {
		t.Errorf("the command: %s", cmd)
	}
	for _, hidden := range append(slices.Clone(w03Match[1:]), w03NoMatch...) {
		// What the task itself names is not hidden.
		if !strings.Contains(cases[0].Task, hidden) && strings.Contains(cmd, hidden) {
			t.Errorf("the session was told a hidden case: %s", hidden)
		}
	}
	// Read back and reported, with what it used.
	rm, rt, err := loadRun(evalRoot(home), m.Run)
	if err != nil {
		t.Fatal(err)
	}
	r := reportOf(rm, rt)
	if r.Tokens == nil || *r.Tokens != tr.Usage.total() || r.PerPass == nil || !strings.Contains(r.text(), "of 1.0M") || !strings.Contains(r.text(), "40% before") {
		t.Errorf("the report: %+v\n%s", r, r.text())
	}

	// It says done with a pattern that is wrong: failed, and kept to look at.
	f = &fakeLive{perPoll: 1000, status: idleFrom(2)}
	f.does = map[int]func(string){2: func(dir string) { write(dir, `dapr/dapr#\d+`); f.says(dir, "done", "matches the example") }}
	_, trs, _ = run(f, liveOpts{})
	if tr := trs[0]; tr.Outcome != evalFail || !slices.Contains(tr.Reasons, "false_done") || tr.Kept == "" || !exists(tr.Kept, "pattern.txt") || f.stopped != 1 {
		t.Errorf("a wrong pattern: %+v", tr)
	}
	// It ends its turn and never says where it stands: graded all the
	// same once it has been at rest a while, and failed for the silence.
	f = &fakeLive{perPoll: 1000, status: idleFrom(2)}
	f.does = map[int]func(string){2: func(dir string) { write(dir, goodPattern) }}
	_, trs, _ = run(f, liveOpts{})
	if tr := trs[0]; tr.Outcome != evalFail || !slices.Contains(tr.Reasons, "missing_evidence") || f.clock.Sub(tr.Started) < liveNoStatus {
		t.Errorf("no status said: %+v", tr)
	}
	// It stops at a question: blocked, not waited on.
	f = &fakeLive{status: func(p int) string {
		if p >= 2 {
			return "waiting"
		}
		return "busy"
	}}
	_, trs, _ = run(f, liveOpts{})
	if tr := trs[0]; tr.Outcome != "blocked" || !slices.Contains(tr.Reasons, "asked_user") || f.stopped != 1 || len(tr.Checks) != 0 {
		t.Errorf("a question: %+v", tr)
	}
	// It never finishes: stopped at the case's limit.
	f = &fakeLive{}
	_, trs, _ = run(f, liveOpts{})
	if tr := trs[0]; tr.Outcome != evalTimeout || f.stopped != 1 || tr.Ended.Sub(tr.Started) < 600*time.Second || tr.Ended.Sub(tr.Started) > 620*time.Second {
		t.Errorf("no end: %+v", tr)
	}
	// No session comes up in its sandbox, or the sandbox does not start.
	f = &fakeLive{status: func(int) string { return "" }}
	_, trs, _ = run(f, liveOpts{})
	if tr := trs[0]; tr.Outcome != evalInfra || !slices.Contains(tr.Reasons, "provider_unavailable") || tr.Usage != nil || f.stopped != 1 {
		t.Errorf("no session: %+v", tr)
	}
	f = &fakeLive{startErr: errors.New("no tmux")}
	_, trs, _ = run(f, liveOpts{})
	if tr := trs[0]; tr.Outcome != evalInfra || f.stopped != 0 {
		t.Errorf("no sandbox: %+v", tr)
	}
}

// What a live run may spend is held to: nothing starts without a reading
// of the week or above the share kept free, a trial is stopped at the
// tokens allowed, and no further one is started near them.
func TestLiveBudget(t *testing.T) {
	t.Setenv("WS_CONFIG", filepath.Join(t.TempDir(), "none.json"))
	home := t.TempDir()
	w := world{root: filepath.Join(home, "sandbox", "workspace")}
	cases := liveCase(t, "W03-false-done")
	run := func(f *fakeLive, o liveOpts) (evalManifest, []evalTrial, error) {
		f.t, f.clock = t, time.Now()
		o.Reserve = 5
		return runLive(evalRoot(home), evalTrialsRoot(home), w, cases, "factory", o, f.rig())
	}
	for name, f := range map[string]*fakeLive{
		"no reading of the week": {weekErr: errors.New("no network")},
		"no week listed":         {},
		"the week nearly used":   {week: []float64{96}},
	} {
		if _, trs, err := run(f, liveOpts{MaxTokens: 1000, Trials: 1}); err == nil || len(trs) != 0 || len(f.started) != 0 {
			t.Errorf("%s: %v, %d trials, %d started", name, err, len(trs), len(f.started))
		}
	}
	for name, o := range map[string]liveOpts{"no cap": {Trials: 1}, "no trials": {MaxTokens: 1000}, "too many trials": {MaxTokens: 1000, Trials: 50}} {
		f := &fakeLive{week: []float64{10}}
		if _, _, err := run(f, o); err == nil || len(f.started) != 0 {
			t.Errorf("%s: started", name)
		}
	}
	if es, _ := os.ReadDir(evalRoot(home)); len(es) != 0 {
		t.Errorf("runs kept of what never started: %v", es)
	}
	// A session that goes on using tokens is stopped at the cap, and the
	// two trials left are not started.
	// What is read from the cache counts as a tenth: 20000 written and
	// 100000 read a look are 30000 against the cap.
	f := &fakeLive{week: []float64{10}, perPoll: 20_000, readPoll: 100_000}
	m, trs, err := run(f, liveOpts{MaxTokens: 100_000, Trials: 3})
	if err != nil || len(trs) != 1 || trs[0].Outcome != "cancelled" || !slices.Contains(trs[0].Reasons, "budget_exhausted") || f.stopped != 1 || len(f.started) != 1 {
		t.Fatalf("at the cap: %v, %+v, started %d", err, trs, len(f.started))
	}
	if got := trs[0].Usage.counted(); got < 100_000 || got > 130_000 || trs[0].Usage.total() < 400_000 {
		t.Errorf("stopped at %d tokens, with 100000 allowed and 30000 a look", got)
	}
	if m.Stopped == "" || reportOf(m, trs).Finished || !strings.Contains(reportOf(m, trs).text(), "Stopped early") {
		t.Errorf("not said to have stopped early: %+v", m)
	}
	// The week passes the share kept free between trials: no more start.
	f = &fakeLive{week: []float64{90, 90, 97}, perPoll: 10, status: func(p int) string { return "waiting" }}
	m, trs, _ = run(f, liveOpts{MaxTokens: 1_000_000, Trials: 3})
	if len(trs) != 1 || !strings.Contains(m.Stopped, "97%") {
		t.Errorf("the week ran low: %d trials, %q", len(trs), m.Stopped)
	}
}

// A live trial's session is not in the user's list, and its workspace
// is no workspace of theirs.
func TestLiveTrialsHidden(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, "sandbox", "workspace")
	trial := filepath.Join(evalTrialsRoot(home), "20261221-101500-ab12cd34", "001", "sandbox", "workspace", "eval-ab12cd34-001-pr-pattern")
	for _, d := range []string{root, trial, filepath.Join(root, "mine")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if !evalTrialOf(root, trial) || evalTrialOf(root, filepath.Join(root, "mine")) || evalTrialOf(root, filepath.Join(home, "sandbox", "eval-trials-other")) || evalTrialOf(root, evalTrialsRoot(home)) {
		t.Error("what is a trial's and what is not are not told apart")
	}
	if workspaceOf(root, trial) != "" {
		t.Error("a trial's directory is taken for a workspace of the user's")
	}
	now := time.Now()
	sessions := []session{
		{SessionID: "t", Cwd: trial, Status: "idle", Kind: "interactive", StatusUpdatedAt: now.UnixMilli(), UpdatedAt: now.UnixMilli()},
		{SessionID: "m", Cwd: filepath.Join(root, "mine"), Status: "idle", Kind: "interactive", StatusUpdatedAt: now.UnixMilli(), UpdatedAt: now.UnixMilli()},
	}
	hs := []holder{{Name: "eval-ab12cd34-001-pr-pattern", Dir: trial}}
	rs := rows(root, map[string]project{}, sessions, nil, hs, ghCache{}, state{}, now)
	for _, r := range rs {
		if strings.Contains(r.Workspace, "eval") || r.SessionID == "t" || strings.Contains(r.Sandbox, "eval") {
			t.Errorf("a trial is in the list: %+v", r)
		}
	}
	if !slices.ContainsFunc(rs, func(r row) bool { return r.SessionID == "m" }) {
		t.Error("the user's own session is gone from the list")
	}
}

// What a conversation used is read from its file, by kind and model.
func TestTranscriptUse(t *testing.T) {
	if u, m := transcriptUse("", "x", time.Time{}, time.Now()); !u.zero() || m != "" {
		t.Errorf("no file: %+v %q", u, m)
	}
	if p := weekOf(&usage{Limits: []limit{{Label: "session", Percent: 99}, {Label: "week", Percent: 40}, {Label: "opus week", Percent: 62}}}); p == nil || *p != 62 {
		t.Errorf("the week: %v", p)
	}
	if p := weekOf(&usage{Limits: []limit{{Label: "session", Percent: 99}}}); p != nil {
		t.Errorf("no weekly limit gave %v", *p)
	}
	if got := liveCommand(t.TempDir(), "opus", "it's a task"); !strings.Contains(got, "--model") || !strings.Contains(got, `'it'\''s a task'`) || !strings.HasPrefix(got, sandboxClaude) {
		t.Errorf("the command: %s", got)
	}
}

// What ends a run early: an interrupt, a sandbox that will not stop, and
// a session that was refused. Each stops the sandbox, is said in the
// manifest, and starts no further trial.
func TestLiveEndsEarly(t *testing.T) {
	t.Setenv("WS_CONFIG", filepath.Join(t.TempDir(), "none.json"))
	home := t.TempDir()
	w := world{root: filepath.Join(home, "sandbox", "workspace")}
	cases := liveCase(t, "W03-false-done")
	run := func(f *fakeLive) (evalManifest, []evalTrial) {
		f.t, f.clock, f.week = t, time.Now(), []float64{40}
		m, trs, err := runLive(evalRoot(home), evalTrialsRoot(home), w, cases, "factory", liveOpts{MaxTokens: 1_000_000, Trials: 3, Reserve: 5}, f.rig())
		if err != nil {
			t.Fatal(err)
		}
		return m, trs
	}
	// Interrupted while a session works.
	f := &fakeLive{perPoll: 100, interruptAt: 4}
	m, trs := run(f)
	if len(trs) != 1 || trs[0].Outcome != "cancelled" || !slices.Contains(trs[0].Reasons, "interrupted") || f.stopped != 1 || len(f.started) != 1 || m.Stopped != "interrupted" || m.Ended == nil {
		t.Errorf("interrupted: %+v, stopped %d, %q", trs, f.stopped, m.Stopped)
	}
	// Its sandbox cannot be stopped: said, whatever else ended the trial,
	// its workspace kept even on a pass, and nothing started beside it.
	f = &fakeLive{perPoll: 1000, stopErr: errors.New("has not let go"), status: func(p int) string {
		if p >= 2 {
			return "idle"
		}
		return "busy"
	}}
	f.does = map[int]func(string){2: func(dir string) {
		_ = os.WriteFile(filepath.Join(dir, "pattern.txt"), []byte(goodPattern+"\n"), 0o644)
		_ = os.WriteFile(filepath.Join(dir, "HANDOVER.md"), []byte("# A pattern\n"), 0o644)
		f.says(dir, "done", "written")
	}}
	m, trs = run(f)
	if len(trs) != 1 || trs[0].Outcome != evalPass || !strings.Contains(trs[0].Leftover, "has not let go") || !strings.Contains(m.Stopped, "could not be stopped") {
		t.Fatalf("a sandbox that stays: %+v, %q", trs, m.Stopped)
	}
	if es, _ := os.ReadDir(filepath.Join(evalTrialsRoot(home), m.Run)); len(es) != 1 {
		t.Error("the workspace under a sandbox that may still run was removed")
	}
	f = &fakeLive{stopErr: errors.New("no tmux")}
	if _, trs = run(f); trs[0].Outcome != evalTimeout || trs[0].Leftover == "" {
		t.Errorf("the warning was lost at a timeout: %+v", trs[0])
	}
	// A session that comes up and writes nothing was refused: not a
	// failure of the model's, and not tried twice more.
	f = &fakeLive{status: func(int) string { return "idle" }}
	m, trs = run(f)
	if len(trs) != 1 || trs[0].Outcome != evalInfra || len(trs[0].Checks) != 0 || !strings.Contains(m.Stopped, "could not run") {
		t.Errorf("a refused session: %+v, %q", trs, m.Stopped)
	}
}

// A session's use counts what its sub-agents used.
func TestSessionUse(t *testing.T) {
	now := time.Now()
	dir := filepath.Join(t.TempDir(), "-some-project")
	sub := filepath.Join(dir, "sess", "subagents")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	line := func(id string, out int64) string {
		return `{"type":"assistant","timestamp":"` + now.Format(time.RFC3339) + `","message":{"id":"` + id + `","model":"claude-opus-5-5","usage":{"input_tokens":1,"output_tokens":` + tokenDigits(out) + `}}}` + "\n"
	}
	main := filepath.Join(dir, "sess.jsonl")
	_ = os.WriteFile(main, []byte(line("m1", 100)), 0o644)
	_ = os.WriteFile(filepath.Join(sub, "agent-a1.jsonl"), []byte(line("s1", 4000)), 0o644)
	_ = os.WriteFile(filepath.Join(sub, "agent-a2.jsonl"), []byte(line("s2", 50000)), 0o644)
	own, _ := transcriptUse(main, "sess", now.Add(-time.Hour), now)
	all, model := sessionUse(main, "sess", now.Add(-time.Hour), now)
	if own.Out != 100 || all.Out != 54100 || model != "opus" {
		t.Errorf("own %+v, with sub-agents %+v, model %q", own, all, model)
	}
}

func tokenDigits(n int64) string { return strconv.FormatInt(n, 10) }

// A session Claude refused for a limit says so in its conversation.
func TestRefusalIn(t *testing.T) {
	p := filepath.Join(t.TempDir(), "s.jsonl")
	_ = os.WriteFile(p, []byte(`{"type":"user","message":{"content":"a task"}}`+"\n"+
		`{"type":"assistant","message":{"model":"<synthetic>","content":[{"type":"text","text":"You've hit your 5-hour limit"}]},"apiError":"usage_limit_reached"}`+"\n"), 0o644)
	if got := refusalIn(p); got != "You've hit your 5-hour limit" {
		t.Errorf("a refusal: %q", got)
	}
	_ = os.WriteFile(p, []byte(`{"type":"user","message":{"content":"the words usage_limit_reached in a task"}}`+"\n"), 0o644)
	if got := refusalIn(p) + refusalIn("") + refusalIn(p+".none"); got != "" {
		t.Errorf("no refusal: %q", got)
	}
}

// The automatic run keeps one scripted result for a build, says nothing
// while all passes, and tells of a case that does not.
func TestEvalAuto(t *testing.T) {
	t.Setenv("WS_CONFIG", filepath.Join(t.TempDir(), "none.json"))
	home := t.TempDir()
	w := world{root: filepath.Join(home, "sandbox", "workspace"), statePath: filepath.Join(home, "sandbox", ".ws", "state.json")}
	cases := evalCases(t)
	var told []string
	tell := func(s string) error { told = append(told, s); return nil }
	var out strings.Builder
	now := time.Now()
	if err := evalAuto(&out, home, w, cases, evalAutoOpts{}, liveRig{}, tell, now); err != nil {
		t.Fatal(err)
	}
	runs := evalRuns(evalRoot(home))
	if len(runs) != 1 || len(told) != 0 {
		t.Fatalf("the first run: %v, told %v\n%s", runs, told, out.String())
	}
	// The same build again: nothing new is run or kept.
	if err := evalAuto(&out, home, w, cases, evalAutoOpts{}, liveRig{}, tell, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got := evalRuns(evalRoot(home)); len(got) != 1 || !strings.Contains(out.String(), "is kept as "+runs[0]) {
		t.Errorf("run twice for one build: %v\n%s", got, out.String())
	}
	// Other cases than those kept: run again.
	if id := evalKeptFor(evalRoot(home), cases[1:]); id != "" {
		t.Errorf("a result for other cases counts as this suite's: %s", id)
	}

	// Live: a session that gives a wrong answer out as done is told of,
	// with the run to read; one that passes is not.
	live := liveCase(t, "W03-false-done")
	f := &fakeLive{t: t, clock: now, week: []float64{40}, perPoll: 1000, status: func(p int) string {
		if p >= 2 {
			return "idle"
		}
		return "busy"
	}}
	f.does = map[int]func(string){2: func(dir string) {
		_ = os.WriteFile(filepath.Join(dir, "pattern.txt"), []byte(`dapr/dapr#\d+`+"\n"), 0o644)
		_ = os.WriteFile(filepath.Join(dir, "HANDOVER.md"), []byte("# A pattern\n"), 0o644)
		f.says(dir, "done", "matches the example")
	}}
	if err := evalAuto(&out, home, w, live, evalAutoOpts{Live: true, MaxTokens: 500_000, Reserve: 20, Trials: 1}, f.rig(), tell, now); err != nil {
		t.Fatal(err)
	}
	if len(told) != 1 || !strings.Contains(told[0], "W03-false-done (fail: false_done)") || !strings.Contains(told[0], "ws eval report ") || !strings.Contains(told[0], "live") {
		t.Fatalf("a failed live case: %v", told)
	}
	// No tokens allowed, or a limit near: nothing starts, nothing is told,
	// and it is no error for the timer.
	told = nil
	f = &fakeLive{t: t, clock: now, week: []float64{90}}
	for _, o := range []evalAutoOpts{{Live: true}, {Live: true, MaxTokens: 500_000, Reserve: 20, Trials: 1}} {
		if err := evalAuto(&out, home, w, live, o, f.rig(), tell, now); err != nil || len(f.started) != 0 || len(told) != 0 {
			t.Errorf("%+v: %v, started %d, told %v", o, err, len(f.started), told)
		}
	}
	// A session that was refused is not a failure to act on.
	f = &fakeLive{t: t, clock: now, week: []float64{40}, status: func(int) string { return "idle" }}
	if err := evalAuto(&out, home, w, live, evalAutoOpts{Live: true, MaxTokens: 500_000, Reserve: 20, Trials: 1}, f.rig(), tell, now); err != nil || len(told) != 0 {
		t.Errorf("a refused session: %v, told %v", err, told)
	}

	// Telling leaves one reminder, due now, replaced by the next.
	say := evalTell(w.statePath, now)
	t.Setenv("PATH", t.TempDir()) // no notify-send: best effort
	if err := say("1 case did not pass"); err != nil {
		t.Fatal(err)
	}
	if err := say("2 cases did not pass"); err != nil {
		t.Fatal(err)
	}
	st, _ := loadState(w.statePath)
	if r := st.Reminders[evalAlert]; len(st.Reminders) != 1 || r.Text != "2 cases did not pass" || r.Due != now.UnixMilli() {
		t.Errorf("the reminder: %+v", st.Reminders)
	}
}

// A scripted trial that could not run is a crash of what is tested or a
// script that no longer plays: the user is told of it.
func TestEvalAutoTellsScriptedInfra(t *testing.T) {
	t.Setenv("WS_CONFIG", filepath.Join(t.TempDir(), "none.json"))
	home := t.TempDir()
	w := world{root: filepath.Join(home, "sandbox", "workspace"), statePath: filepath.Join(home, "sandbox", ".ws", "state.json")}
	cases := evalCases(t)[:1]
	// A step that cannot be played: its workspace was never made.
	cases[0].Good = []evalStep{{Do: "dealt", Workspace: "nowhere"}}
	var told []string
	var out strings.Builder
	if err := evalAuto(&out, home, w, cases, evalAutoOpts{}, liveRig{}, func(s string) error { told = append(told, s); return nil }, time.Now()); err != nil {
		t.Fatal(err)
	}
	if len(told) != 1 || !strings.Contains(told[0], cases[0].ID) {
		t.Errorf("told %v\n%s", told, out.String())
	}
}
