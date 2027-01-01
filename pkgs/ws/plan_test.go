package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPlanFirst(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, "sandbox", "workspace")
	w := world{root: root, statePath: statePathOf(root)}
	_ = os.MkdirAll(filepath.Dir(w.statePath), 0o755)
	for _, d := range []string{"task", "proj", "ptask", "pcode/repo/.git", "task-verify", "planned"} {
		_ = os.MkdirAll(filepath.Join(root, d), 0o755)
	}
	_ = os.WriteFile(filepath.Join(root, "proj", "PROJECT.md"), []byte("# Goal\n"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "planned", planFile), []byte("# Plan\n"), 0o644)
	st := state{Managers: map[string]bool{"proj": true}, Tasks: map[string]string{"ptask": "proj", "pcode": "proj"}}
	if err := st.save(w.statePath); err != nil {
		t.Fatal(err)
	}
	cfg := config{Models: map[string]string{"planner": "fable", "task": "opus"}}
	seen := watching
	defer func() { watching = seen }()
	watching = func(world) bool { return true }
	for _, c := range []struct {
		ws   string
		cfg  config
		args []string
		want bool
	}{
		{"task", cfg, nil, true},
		{"task", config{Models: map[string]string{"task": "opus"}}, nil, false}, // no model for planning
		{"task", cfg, []string{"--model", "sonnet"}, false},                     // the user's own choice
		{"proj", cfg, nil, false},                                               // a manager plans for itself
		{"ptask", cfg, nil, true},                                               // a project's task clones what it needs itself: planned, with or without a repository yet
		{"pcode", cfg, nil, true},                                               // a project's task with a repository is planned first
		{"task-verify", cfg, nil, false},
		{"planned", cfg, nil, false}, // planned before
	} {
		if got, why := planFirst(w, c.cfg, st, filepath.Join(root, c.ws), "fix the thing", c.args); got != c.want {
			t.Errorf("%s %v: planned first %v (%s), want %v", c.ws, c.args, got, why, c.want)
		}
	}

	// In its project's design phase a task finds things out: not planned.
	design := st
	design.Designs = map[string]designRec{"proj": {Phase: phaseDesign}}
	if got, why := planFirst(w, cfg, design, filepath.Join(root, "pcode"), "fix the thing", nil); got || !strings.Contains(why, "design phase") {
		t.Errorf("a task of a project in its design phase is planned (%s)", why)
	}
	if p := planPrompt("fix the thing", "proj"); !strings.Contains(p, "task of the project proj") || strings.Contains(p, "Ask the user only") {
		t.Errorf("a project's planner is not told whose task it is: %s", p)
	}
	// A command of Claude Code's is not wrapped in a plan's prompt.
	if got, _ := planFirst(w, cfg, st, filepath.Join(root, "task"), " /check-pr https://example.com/1", nil); got {
		t.Error("a prompt that is a command is planned")
	}
	// With no watcher nothing would start the builder.
	watching = func(world) bool { return false }
	if got, _ := planFirst(w, cfg, st, filepath.Join(root, "task"), "fix the thing", nil); got {
		t.Error("planned with no watcher to hand it over")
	}
	watching = func(world) bool { return true }

	// The planner runs on the model for planning, the builder on the task's.
	conf := filepath.Join(home, "ws.json")
	_ = os.WriteFile(conf, []byte(`{"models":{"planner":"fable","task":"opus","manager":"sonnet"}}`), 0o644)
	t.Setenv("WS_CONFIG", conf)
	dir := filepath.Join(root, "task")
	if got := modelFlag(dir, nil); got != " --model 'opus'" && got != " --model opus" {
		t.Fatalf("a task's model: %q", got)
	}
	if err := planNote(w, "task", func(planRec, bool) (planRec, bool) {
		return planRec{Phase: phasePlan, At: time.Now().UnixMilli(), Task: "fix the thing"}, true
	}); err != nil {
		t.Fatal(err)
	}
	if got := modelFlag(dir, nil); !strings.Contains(got, "fable") {
		t.Errorf("a planner's model: %q", got)
	}

	// Ready only with a plan of some length that has settled, and not
	// while its planner waits on the user's answer.
	now := time.Now()
	if planReady(w, "task", now) {
		t.Error("ready with no plan")
	}
	plan := filepath.Join(dir, planFile)
	_ = os.WriteFile(plan, []byte("# Plan\ntodo\n"), 0o644)
	old := now.Add(-5 * time.Minute)
	_ = os.Chtimes(plan, old, old)
	if planReady(w, "task", now) {
		t.Error("ready with a stub of a plan")
	}
	_ = os.WriteFile(plan, []byte("# Plan\n"+strings.Repeat("a step of the plan\n", 30)), 0o644)
	if planReady(w, "task", now) {
		t.Error("ready while the plan is being written")
	}
	_ = os.Chtimes(plan, old, old)
	// Its session ended by the user or a reboot may have been in the
	// middle; stopped by ws for being idle, it was done.
	if planReady(w, "task", now) {
		t.Error("ready with its planner ended, not known to be done")
	}
	idle := loadStateOr(w.statePath)
	idle.Idled = map[string]idled{"task": {At: now.UnixMilli()}}
	if err := idle.save(w.statePath); err != nil {
		t.Fatal(err)
	}
	if !planReady(w, "task", now) {
		t.Error("not ready with a settled plan and a planner stopped for being idle")
	}
	// Nor while it puts something to the user to read or decide.
	if err := setStatus(dir, "review", "two ways, which one?", "", "", "", now); err != nil {
		t.Fatal(err)
	}
	if d, _ := loadDeclared(dir); true {
		d.TurnAt = d.At - 1
		_ = d.save(dir)
	}
	if planReady(w, "task", now) {
		t.Error("ready while its planner waits for the user's decision")
	}
	if err := setStatus(dir, "asking", "which of the two?", "", "", "", now); err != nil {
		t.Fatal(err)
	}
	d, _ := loadDeclared(dir)
	d.TurnAt = d.At - 1
	_ = d.save(dir)
	if planReady(w, "task", now) {
		t.Error("ready while its planner asks the user something")
	}
	// A link in the plan's place is no plan.
	_ = os.Remove(plan)
	_ = os.Symlink("/etc/passwd", plan)
	if planReady(w, "task", now) {
		t.Error("a link was taken for the plan")
	}

	// Each prompt names the plan, and the builder is given the task as asked.
	if p := buildPrompt("fix the thing", "", nil); !strings.Contains(p, planFile) || !strings.Contains(p, "fix the thing") || !strings.Contains(p, "Departures") {
		t.Errorf("the builder's prompt: %s", p)
	}
	if p := planPrompt("fix the thing", ""); !strings.Contains(p, "Do not write the change yourself") || !strings.Contains(p, "fix the thing") {
		t.Errorf("the planner's prompt: %s", p)
	}
	// A hand-over is one run's: a task that is not being planned, or is
	// being handed over, is not taken.
	if err := buildPlanned(w, cfg, "ptask", now); err == nil {
		t.Error("a task that was never planned was built")
	}
	_ = planNote(w, "task", func(r planRec, ok bool) (planRec, bool) { r.Phase = phaseHandOver; return r, ok })
	if err := buildPlanned(w, cfg, "task", now); err == nil {
		t.Error("handed over twice")
	}
	// A workspace made a project since is its manager's, on its model.
	_ = planNote(w, "proj", func(planRec, bool) (planRec, bool) { return planRec{Phase: phasePlan, Task: "x"}, true })
	if got := modelFlag(filepath.Join(root, "proj"), nil); !strings.Contains(got, "sonnet") {
		t.Errorf("a manager's model: %q", got)
	}
	if _, err := planRound(w, now); err != nil {
		t.Fatal(err)
	}
	if _, ok := loadStateOr(w.statePath).Plans["proj"]; ok {
		t.Error("a project is still being planned")
	}
	// A workspace that is gone is forgotten.
	_ = os.RemoveAll(dir)
	if _, err := planRound(w, now); err != nil {
		t.Fatal(err)
	}
	if _, ok := loadStateOr(w.statePath).Plans["task"]; ok {
		t.Error("a removed workspace is still being planned")
	}
}

// A project's task keeps its plan through the watcher's round, so that
// its builder follows; it is held while its project is in its design
// phase; and its builder is told whose task it is and what was sent to
// the planner meanwhile.
func TestPlanProjectTask(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, "sandbox", "workspace")
	w := world{root: root, statePath: statePathOf(root)}
	_ = os.MkdirAll(filepath.Dir(w.statePath), 0o755)
	for _, d := range []string{"proj", "pcode/repo/.git"} {
		_ = os.MkdirAll(filepath.Join(root, d), 0o755)
	}
	_ = os.WriteFile(filepath.Join(root, "proj", "PROJECT.md"), []byte("# Goal\n"), 0o644)
	st := state{Managers: map[string]bool{"proj": true}, Tasks: map[string]string{"pcode": "proj"},
		TaskDirs: map[string]string{"pcode": dirID(filepath.Join(root, "pcode"))},
		Plans:    map[string]planRec{"pcode": {Phase: phasePlan, At: time.Now().UnixMilli(), Task: "fix the thing"}}}
	if err := st.save(w.statePath); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	// No plan written yet: nothing is started, and the record stays.
	if _, err := planRound(w, now); err != nil {
		t.Fatal(err)
	}
	if got := loadStateOr(w.statePath).Plans["pcode"]; got.Phase != phasePlan || got.Task != "fix the thing" {
		t.Fatalf("the watcher dropped a project task's plan: %+v", got)
	}
	// Held while its project is in its design phase.
	st = loadStateOr(w.statePath)
	st.Designs = map[string]designRec{"proj": {Phase: phaseDesign}}
	_ = st.save(w.statePath)
	if err := buildPlanned(w, config{}, "pcode", now); err == nil || !strings.Contains(err.Error(), "design phase") {
		t.Errorf("built in its project's design phase: %v", err)
	}
	if got := loadStateOr(w.statePath).Plans["pcode"]; got.Phase != phasePlan {
		t.Errorf("its plan is gone after the refusal: %+v", got)
	}
	p := buildPrompt("fix the thing", "proj", []string{"use the new flag, not the old one"})
	for _, want := range []string{"task of the project proj", "use the new flag, not the old one", "what was sent last holds", planFile} {
		if !strings.Contains(p, want) {
			t.Errorf("the builder's prompt lacks %q", want)
		}
	}
	if p := buildPrompt("fix the thing", "", nil); strings.Contains(p, "task of the project") || strings.Contains(p, "was sent to the session") {
		t.Errorf("a task of its own is told of a project: %s", p)
	}
}

// A planner that finds nothing to plan says so in one line: that is a
// finished plan at once, and the task is then started as it was asked.
func TestNoPlanNeeded(t *testing.T) {
	if !noPlan([]byte("\n"+planNone+" this task changes no code.\n")) || noPlan([]byte("# Plan\n\nNo plan: was considered.\n")) {
		t.Error("the line that says there is nothing to plan is not told from a plan")
	}
	home := t.TempDir()
	root := filepath.Join(home, "sandbox", "workspace")
	w := world{root: root, statePath: statePathOf(root)}
	_ = os.MkdirAll(filepath.Join(root, "hunt"), 0o755)
	_ = os.MkdirAll(filepath.Dir(w.statePath), 0o755)
	st := state{Plans: map[string]planRec{"hunt": {Phase: phasePlan, Task: "read the code and report", Stopped: true}}}
	if err := st.save(w.statePath); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(root, "hunt", planFile), []byte("short\n"), 0o644)
	if planReady(w, "hunt", time.Now()) {
		t.Error("a few words are taken for a finished plan")
	}
	// Just written, and far under a plan's length: ready all the same.
	_ = os.WriteFile(filepath.Join(root, "hunt", planFile), []byte(planNone+" this task changes no code.\n"), 0o644)
	if !planReady(w, "hunt", time.Now()) {
		t.Error("a task with nothing to plan waits as if its plan were being written")
	}
	if p := planPrompt("read the code and report", ""); !strings.Contains(p, planNone) || !strings.Contains(p, "no plan needed") {
		t.Errorf("the planner is not told what to do with a task that changes no code: %s", p)
	}
}
