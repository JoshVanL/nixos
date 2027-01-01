package main

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// A task that ws starts on a prompt of the user's is planned first, by a
// session on the model named for planning, and built by another on the
// model named for tasks. The plan is a file in the workspace: the second
// conversation starts from it and from nothing else the first one thought.
// Only where a model is named for planning ("planner" in models). A
// project's task is planned the same way once its project is past its
// design; a planner that finds a task changes no code hands it on at
// once (planNone). Not planned: work
// on a pull request that exists (ws prep, ws review).

const (
	planFile      = "PLAN.md"
	phasePlan     = "plan"
	phaseHandOver = "build"          // its builder is being started
	planWords     = 60               // fewer is no plan yet
	planSettle    = time.Minute      // a plan still being written is left
	planRetry     = 10 * time.Minute // between tries to start the build
	planMax       = 1 << 20
)

// planRec is a task being planned before it is built.
type planRec struct {
	Phase string `json:"phase"`
	At    int64  `json:"at"`
	Task  string `json:"task"`            // what was asked, as it was asked
	Tried int64  `json:"tried,omitempty"` // when the build last failed to start
	// ws itself ended the planner, to start the builder: with no session
	// it is done all the same.
	Stopped bool `json:"stopped,omitempty"`
	// What was sent to the planner after it was started (by the user, or
	// by its project's manager): the builder starts on a conversation of
	// its own, and is given these with the plan.
	Said []string `json:"said,omitempty"`
}

// planning reports whether a workspace's session is the one that plans.
func planning(st state, ws string) bool { return st.Plans[ws].Phase == phasePlan }

// planPrompt is what the session that plans a task is started on.
func planPrompt(task, project string) string {
	ask := `Ask the user only what the task leaves open and the code cannot answer (ws status asking "...").`
	if project != "" {
		ask = `You are a task of the project ` + project + `: its manager gave you this task, and answers what it leaves open and the code cannot answer (ws status asking "..." reaches it). Read what the project handed you ($WS_PROJECT_FILES: its design, its notes, what other tasks handed back) before the code, and plan within it: the design's choices and the project's acceptance tests are not yours to change.`
	}
	return `You plan this task; another session, started after you with a fresh conversation, builds it from your plan. It will know only what you write down. Do not write the change yourself.

The task:

` + task + `

First: if the task asks for no change to any repository (a review, a hunt, research, a measurement, a report: reading only), there is nothing to plan. Then write the single line "` + planNone + ` this task changes no code." to ` + planFile + ` at the top of your workspace ($CDGO_WORKSPACE), say ws status working "no plan needed: reading only", and stop at once without reading anything more: ws starts the session that does the task.

Otherwise read what the task touches until you know how it should be done: the code, its tests, how the repository does such things elsewhere. Then write ` + planFile + ` at the top of your workspace ($CDGO_WORKSPACE), specific enough to build from without repeating your reading:

- The goal, and what is out of scope.
- What is wrong or missing now, with file and line.
- The change, file by file and function by function: what each is to do, and why this way and not the obvious other one.
- The tests to write first, by name and place, and what each must show. For a fix: the test that fails without it.
- What proves it done: the exact commands to run, and what they show.
- What you are not sure of, and how the builder finds out.

` + ask + ` When the plan is written, say ws status working "plan written: <its approach in a few words>" and stop: ws starts the builder by itself.`
}

// buildPrompt is what the session that builds a planned task is started on.
func buildPrompt(task, project string, said []string) string {
	more := ""
	if project != "" {
		more += "\n\nYou are a task of the project " + project + ": its manager gave you this task and answers what the plan and the code leave open (ws status asking \"...\" reaches it). What the project handed its tasks is in $WS_PROJECT_FILES. The design's choices and the project's acceptance tests are not yours to change."
	}
	if len(said) > 0 {
		more += "\n\nWhile it was planned, this was sent to the session that planned it. It may be newer than the plan: where the two differ, what was sent last holds.\n\n- " + strings.Join(said, "\n- ")
	}
	return `Build what ` + planFile + ` at the top of your workspace ($CDGO_WORKSPACE) describes. It was written for you by a session that read the code for this task and wrote nothing else; you start from it.

The task, as it was asked:

` + task + more + `

Read the plan whole, then the code it names, before you change anything. Write the tests it names first. Where the plan is wrong about the code, the code is right: do what the task needs, and note under a heading "Departures" at the end of ` + planFile + ` what you did otherwise and why. Leave the rest of the plan as it is: what you built is checked against it.`
}

// planNote records how a task's planning stands; f returning false leaves
// it as it is.
func planNote(w world, ws string, f func(rec planRec, ok bool) (planRec, bool)) error {
	return verifyLocked(w.statePath, func() error {
		st, err := loadState(w.statePath)
		if err != nil {
			return err
		}
		rec, ok := st.Plans[ws]
		next, keep := f(rec, ok)
		switch {
		case !keep && !ok:
			return nil
		case !keep:
			delete(st.Plans, ws)
		default:
			if st.Plans == nil {
				st.Plans = map[string]planRec{}
			}
			st.Plans[ws] = next
		}
		return st.save(w.statePath)
	})
}

// planFirst reports whether a task started now on a prompt is planned
// first, and why not.
func planFirst(w world, cfg config, st state, dir, prompt string, claudeArgs []string) (bool, string) {
	name := filepath.Base(dir)
	switch {
	case strings.HasPrefix(strings.TrimSpace(prompt), "/"):
		// A command of Claude Code's runs only at the start of a prompt.
		return false, "its prompt is a command"
	case cfg.Models["planner"] == "":
		return false, "no model is named for planning"
	case len(claudeArgs) > 0 || chosenModel(dir) != "":
		return false, "it was started with options of its own"
	case readProjects(w.root)[name].Name != "" || wsMadeName(st, name) || st.Verifies[name].Task != "" || strings.HasSuffix(name, verifySuffix):
		return false, "it is not a task"
	}
	// A project's task is planned once its project is past its design,
	// whose tasks only find things out. Whether it is to change code is
	// not known here (a task clones what it needs itself): its planner
	// says so when it is not (planNone), and it then starts at once.
	if p := planProject(w, st, name); p != "" {
		if st.phaseOf(p) == phaseDesign {
			return false, "its project is in its design phase, where tasks find things out and change nothing"
		}
	}
	if _, running := holderIn(w.root, dir); running {
		return false, "its session is running already"
	}
	if _, sleeps := asleep(w.statePath, st, w.root, workspaceOf(w.root, dir)); sleeps {
		return false, "it has a conversation already"
	}
	// One whose sandbox was ended has its conversation still, and a
	// prompt to it carries that on.
	if hasConversation(w.projectsDir, dir, "") {
		return false, "it has a conversation already"
	}
	// The hand-over to the builder is the watcher's.
	if !watching(w) {
		return false, "ws watch is not running here, which starts the builder"
	}
	if _, err := os.Lstat(filepath.Join(dir, planFile)); err == nil {
		return false, "it has a " + planFile + " already"
	}
	return true, ""
}

// planReady reports whether a planned task's plan is written and its
// planner is done with it.
func planReady(w world, ws string, now time.Time) bool {
	dir := filepath.Join(w.root, ws)
	b, err := readOwn(filepath.Join(dir, planFile), planMax)
	if err != nil || (len(strings.Fields(string(b))) < planWords && !noPlan(b)) {
		return false
	}
	if fi, err := os.Lstat(filepath.Join(dir, planFile)); err != nil || (now.Sub(fi.ModTime()) < planSettle && !noPlan(b)) {
		return false
	}
	// What it put to the user is answered into the conversation that asked.
	if d, ok := loadDeclared(dir); ok && d.current() && (d.State == "asking" || d.State == "blocked" || d.State == "review") {
		return false
	}
	h, running := holderIn(w.root, dir)
	if !running {
		// Stopped by ws for being idle, it was done. Ended any other way
		// (by the user, by a reboot), it may have been in the middle.
		st, err := loadState(w.statePath)
		if err != nil {
			return false
		}
		_, idled := st.Idled[ws]
		idled = idled || st.Plans[ws].Stopped
		return idled
	}
	if h.Attached {
		return false
	}
	in := sessionsIn(h, w.sessionsDir)
	if len(in) == 0 {
		// Claude has ended in it, or is not listed yet in one only just
		// started: done when its last turn is known to have ended.
		d, ok := loadDeclared(dir)
		return ok && d.TurnAt > 0 && d.StopAt >= d.TurnAt
	}
	idle, _ := canReload(h, in, containersIn(h), now)
	return idle
}

// buildPlanned ends a task's planning and starts the session that builds
// it, on a conversation of its own and on the model for tasks.
func buildPlanned(w world, cfg config, ws string, now time.Time) error {
	st, err := loadState(w.statePath)
	if err != nil {
		return err
	}
	if !plainWorkspace(ws) || st.Plans[ws].Phase != phasePlan {
		return fmt.Errorf("%s is not being planned", ws)
	}
	// A project put back into its design phase builds nothing meanwhile.
	project := managerOf(w.root, ws, readProjects(w.root), st)
	if project != "" && st.phaseOf(project) == phaseDesign {
		return fmt.Errorf("%s is in its design phase: %s is built once its design is agreed", project, ws)
	}
	if !planReady(w, ws, now) {
		return fmt.Errorf("%s has no finished %s yet, or its planner is still at work", ws, planFile)
	}
	// Taken by one run alone, and no longer the planner before the
	// builder starts: its model is the task's. The record stays until
	// the builder runs: it has what was asked.
	var rec planRec
	if err := planNote(w, ws, func(r planRec, ok bool) (planRec, bool) {
		if !ok || r.Phase != phasePlan {
			return r, ok
		}
		rec = r
		r.Phase, r.Tried, r.Stopped = phaseHandOver, now.UnixMilli(), true
		rec.Stopped = true
		return r, true
	}); err != nil {
		return err
	}
	if rec.Phase != phasePlan {
		return fmt.Errorf("%s is being handed to its builder already", ws)
	}
	// One its planner found to change no code is started on the task as
	// it was asked: there is no plan to build from, and none is left in
	// its workspace for a verifier to check it against.
	prompt := buildPrompt(rec.Task, project, rec.Said)
	if b, err := readOwn(filepath.Join(w.root, ws, planFile), planMax); err == nil && noPlan(b) {
		prompt = rec.Task
		if len(rec.Said) > 0 {
			prompt += "\n\nSince this was asked, this was also sent to you:\n\n- " + strings.Join(rec.Said, "\n- ")
		}
		if top, err := os.OpenRoot(filepath.Join(w.root, ws)); err == nil {
			_ = top.Remove(planFile)
			top.Close()
		}
	}
	if err := startFresh(w, cfg, filepath.Join(w.root, ws), prompt); err != nil {
		rec.Tried = now.UnixMilli()
		// Only when the planner was ended by this try is it done with
		// no session.
		_, running := holderIn(w.root, filepath.Join(w.root, ws))
		rec.Stopped = !running
		_ = planNote(w, ws, func(planRec, bool) (planRec, bool) { return rec, true })
		return err
	}
	return planNote(w, ws, func(planRec, bool) (planRec, bool) { return planRec{}, false })
}

// planRound is the watcher's: a task whose plan is written is handed to
// its builder, one a round. It says which.
func planRound(w world, now time.Time) (string, error) {
	st, err := loadState(w.statePath)
	if err != nil || st.Paused != 0 || len(st.Plans) == 0 {
		return "", err
	}
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	var failed []error
	for _, ws := range slices.Sorted(maps.Keys(st.Plans)) {
		rec := st.Plans[ws]
		if _, err := os.Lstat(filepath.Join(w.root, ws)); errors.Is(err, fs.ErrNotExist) {
			_ = planNote(w, ws, func(planRec, bool) (planRec, bool) { return planRec{}, false })
			continue
		}
		// A workspace made a project since is its own. A project's task
		// keeps its plan: it is built from it as any other.
		if readProjects(w.root)[ws].Name != "" {
			_ = planNote(w, ws, func(planRec, bool) (planRec, bool) { return planRec{}, false })
			continue
		}
		// A hand-over that was cut off (the machine went down): with its
		// builder running there is nothing left to do, else it is tried again.
		if rec.Phase == phaseHandOver && now.Sub(time.UnixMilli(rec.Tried)) > planRetry {
			_, running := holderIn(w.root, filepath.Join(w.root, ws))
			_ = planNote(w, ws, func(r planRec, ok bool) (planRec, bool) {
				r.Phase = phasePlan
				return r, ok && !running
			})
			continue
		}
		if p := managerOf(w.root, ws, readProjects(w.root), st); p != "" && st.phaseOf(p) == phaseDesign {
			continue // built once its project's design is agreed
		}
		if rec.Phase != phasePlan || now.Sub(time.UnixMilli(rec.Tried)) < planRetry || !planReady(w, ws, now) {
			continue
		}
		// Handed to the user's own service manager: it may start the tmux
		// server that holds every sandbox, which must not be born as part
		// of the watcher.
		out, err := exec.Command("systemd-run", "--user", "--scope", "--collect", "--quiet", self, "build", ws).CombinedOutput()
		if err != nil {
			if _, lookErr := exec.LookPath("systemd-run"); lookErr != nil && len(holders(w.root)) > 0 {
				out, err = exec.Command(self, "build", ws).CombinedOutput()
			}
		}
		if err == nil {
			return ws, errors.Join(failed...)
		}
		failed = append(failed, fmt.Errorf("the builder of %s did not start: %w: %s", ws, err, short(strings.Join(strings.Fields(plain(string(out))), " "), 300)))
		_ = planNote(w, ws, func(rec planRec, ok bool) (planRec, bool) {
			rec.Tried = now.UnixMilli()
			return rec, ok
		})
	}
	return "", errors.Join(failed...)
}

// watching reports whether ws watch is at work here: it keeps what the
// list shows current. A variable so that tests need none.
var watching = func(w world) bool {
	// By when it last wrote it, not by whether it is fresh enough to
	// show: a slow round is still a watcher.
	fi, err := os.Stat(snapshotPath())
	return err == nil && time.Since(fi.ModTime()) < 3*time.Minute
}

// planProject is the project a workspace is a task of, as far as is known
// when it is started: its manager starting it now, or the project it was
// given to. "" for a task of its own.
func planProject(w world, st state, name string) string {
	if p := os.Getenv(fromProjectEnv); p != "" {
		return p
	}
	return managerOf(w.root, name, readProjects(w.root), st)
}

// How much of what a planner was sent is kept for its builder.
const (
	planSaidMost = 4000
	planSaidKept = 12
)

// planNone is how a planner's PLAN.md begins when the task changes no
// code, so that there is nothing to plan.
const planNone = "No plan:"

// noPlan reports whether a plan file says there is nothing to plan.
func noPlan(b []byte) bool {
	return strings.HasPrefix(strings.TrimSpace(string(b)), planNone)
}
