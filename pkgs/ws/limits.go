package main

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// What keeps one project from taking more than its share, of the user's
// attention and of tokens, and what the user is told of it once a day.
//
// A project's manager starts no new task while more of the project waits
// on the user than they can get through, or once the project has used its
// tokens for the day. Tasks that exist carry on: the limit is on taking
// more on, not on finishing.

// limits is what one project may take.
type limits struct {
	// Rows of the project that may wait on the user before its manager
	// starts no new task; 0 for no limit.
	Waiting int
	// Tokens a day, in millions and weighed as ws weighs them
	// (tokenUse.weight); 0 for no limit.
	Tokens float64
}

// limitsOf is a project's limits: its own where the user set them, else
// the machine's.
func limitsOf(cfg config, rec designRec) limits {
	l := limits{Waiting: cfg.ProjectWaitCap, Tokens: cfg.ProjectTokensPerDay}
	if rec.WaitCap != nil {
		l.Waiting = *rec.WaitCap
	}
	if rec.DayTokens != nil {
		l.Tokens = *rec.DayTokens
	}
	return l
}

// waitingOn is how many things a project's sessions have put to the user
// that still wait: its own row and its tasks'. Not its pull requests'
// rows, nor a row listed only for them: those wait on the user whether or
// not a session has done anything, and a review round would start at its
// limit. Nor a sandbox whose session could not be read: it has put
// nothing to anyone.
func waitingOn(rs []row, project string) int {
	n := 0
	for _, r := range rs {
		if project != "" && r.Kind != "github" && r.State != "untracked" && !r.Raised && (r.Workspace == project || r.TaskOf == project) && needsUser(r.Level) {
			n++
		}
	}
	return n
}

// spentOn is what a project has used today, in millions of weighed tokens.
func spentOn(b tokenBook, project string, now time.Time) float64 {
	return b.Days[now.Format("2006-01-02")][project].weight() / 1e6
}

// startGate is why a project's manager starts no new task now; "" when it
// may.
func startGate(l limits, waiting int, spent float64) string {
	switch {
	case l.Waiting > 0 && waiting >= l.Waiting:
		return fmt.Sprintf("%d things of this project wait on the user already (its limit is %d), so no new task is started until they have dealt with some. Work on what is nearest done instead: have tasks finish and fix what is staged, check it (ws verify), and see that the row that unblocks the most says so plainly. ws send to a task that exists still works. Do not ask the user to raise the limit", waiting, l.Waiting)
	case l.Tokens > 0 && spent >= l.Tokens:
		return fmt.Sprintf("this project has used %.0fM of its %.0fM tokens for today, so no new task is started before tomorrow. Tasks that run carry on: have them finish what they are on, and note in %s what is to be started next", spent, l.Tokens, logFile)
	}
	return ""
}

// logToday is the first lines of today's entry in a project's log, as one
// line: what its manager wrote of the day. "" with no entry.
func logToday(dir string, now time.Time, most int) string {
	b, err := readTail(filepath.Join(dir, logFile), designMax)
	if err != nil {
		return ""
	}
	var said []string
	in := false
	for _, l := range strings.Split(string(b), "\n") {
		t := strings.TrimSpace(l)
		if strings.HasPrefix(t, "#") {
			if in {
				break
			}
			in = strings.Contains(t, now.Format("02/01/2006")) || strings.Contains(t, now.Format("2006-01-02"))
			continue
		}
		if in && t != "" {
			said = append(said, strings.TrimLeft(t, "-* "))
		}
	}
	return short(plain(strings.Join(said, " ")), most)
}

// digestLine is one project's line of the day: where it is, what of it
// waits on the user, what it used and what its manager wrote.
func digestLine(root string, p project, rec designRec, rs []row, b tokenBook, now time.Time) string {
	parts := []string{}
	done := 0
	for _, w := range p.Waves {
		if w.Done {
			done++
		}
	}
	switch {
	case rec.Phase == phaseDesign:
		parts = append(parts, "design not agreed yet")
	case len(p.Waves) > 0 && done == len(p.Waves):
		parts = append(parts, "all waves done")
	case len(p.Waves) > 0:
		parts = append(parts, fmt.Sprintf("wave %d of %d", done+1, len(p.Waves)))
	}
	if n := waitingOn(rs, p.Name); n > 0 {
		parts = append(parts, fmt.Sprintf("%d wait on you", n))
	}
	if spent := spentOn(b, p.Name, now); spent >= 0.5 {
		parts = append(parts, fmt.Sprintf("%.0fM tokens", spent))
	}
	line := p.Name + ": " + strings.Join(parts, ", ")
	if said := logToday(filepath.Join(root, p.Name), now, 160); said != "" {
		line += ". " + said
	}
	return line
}

// digest is the day's lines for the projects that keep a log: those the
// user is away from for days. Nothing when there is none.
func digest(root string, ps map[string]project, st state, rs []row, b tokenBook, now time.Time) []string {
	var out []string
	for _, name := range slices.Sorted(maps.Keys(st.Designs)) {
		p, ok := ps[name]
		if !ok || !st.Managers[name] {
			continue
		}
		if fi, err := os.Lstat(filepath.Join(root, name, logFile)); err != nil || !fi.Mode().IsRegular() {
			continue
		}
		out = append(out, digestLine(root, p, st.Designs[name], rs, b, now))
	}
	return out
}

// digestDue reports whether the day's digest is to be sent now: every
// day, from the set time on, once. Unlike the summary of the user's own
// day it is sent on days off too: that is when these projects run alone.
func digestDue(at string, now, sent time.Time) bool {
	set, err := time.ParseInLocation("15:04", at, now.Location())
	if err != nil || dayOf(sent).Equal(dayOf(now)) {
		return false
	}
	return !now.Before(dayOf(now).Add(time.Duration(set.Hour())*time.Hour + time.Duration(set.Minute())*time.Minute))
}

// retroFile is where a project's manager writes what the project taught.
const retroFile = "RETRO.md"

// retroDue reports whether a project is finished and its manager not yet
// asked what it taught.
func retroDue(p project, rec designRec) bool {
	if rec.Phase != phaseBuild || rec.AgreedAt == 0 || rec.RetroAsked != 0 || len(p.Waves) == 0 {
		return false
	}
	return !slices.ContainsFunc(p.Waves, func(w wave) bool { return !w.Done })
}

// retroAsk is what the manager of a finished project is asked.
const retroAsk = "[ws] Every wave of this project is done. Before it is closed, write " + retroFile + " at the top of your workspace, from " + logFile + ", " + decisionsFile + ", what your tasks said (ws log <task>) and what reviewers and verifiers found: what the project set out to do and what landed; where the time went, and what had to be done twice and why; and at most three changes to the instructions or to ws that would have saved the most, each with what happened that shows it (a date, a task, a pull request) and the exact rule or behaviour you propose. Fewer than three is fine: propose none that the record does not support. Then ws status review \"what the project taught: <the first proposal, in a few words>\" --do read --next " + retroFile + "."

// limitLines is what ws project shows of a project's limits and use.
func limitLines(cfg config, p project, rec designRec, rs []row, b tokenBook, now time.Time) []string {
	l := limitsOf(cfg, rec)
	var parts []string
	if l.Waiting > 0 {
		parts = append(parts, fmt.Sprintf("%d of at most %d wait on the user", waitingOn(rs, p.Name), l.Waiting))
	}
	if spent := spentOn(b, p.Name, now); l.Tokens > 0 {
		parts = append(parts, fmt.Sprintf("%.0fM of %.0fM tokens used today", spent, l.Tokens))
	} else if spent >= 0.5 {
		parts = append(parts, fmt.Sprintf("%.0fM tokens used today", spent))
	}
	if len(parts) == 0 {
		return nil
	}
	out := []string{"Limits: " + strings.Join(parts, ", ") + "."}
	if why := startGate(l, waitingOn(rs, p.Name), spentOn(b, p.Name, now)); why != "" {
		out = append(out, "  No new task is started now.")
	}
	return out
}

// newTaskGate is why a project's manager starts no new task now, from
// the list as it stands and what the project used today; "" when it may.
func newTaskGate(w world, project string, st state) string {
	l := limitsOf(loadConfig(), st.Designs[project])
	if l == (limits{}) {
		return ""
	}
	now := time.Now()
	waiting := 0
	if l.Waiting > 0 {
		// The list as the watcher last saw it; one that cannot be read
		// holds nothing back.
		if snap, ok := w.latest(now); ok {
			waiting = waitingOn(snap.Rows, project)
		} else if rs, err := w.collectFast(now); err == nil {
			waiting = waitingOn(rs, project)
		}
	}
	return startGate(l, waiting, spentOn(tokensOf(w.statePath), project, now))
}

// setLimits records a project's own limits and models, as the user gave
// them: a nil one is left as it is. A model is set by kind=model, and
// taken away by kind= alone.
func setLimits(w world, project string, waiting *int, tokens *float64, models []string, now time.Time) error {
	if _, ok := readProjects(w.root)[project]; !ok {
		return fmt.Errorf("%s is not a project", project)
	}
	set := map[string]string{}
	for _, m := range models {
		kind, model, ok := strings.Cut(m, "=")
		if !ok || !slices.Contains([]string{"manager", "planner", "task", "verifier"}, kind) {
			return fmt.Errorf("%q: a model is given as manager=<model>, planner=<model>, task=<model> or verifier=<model>", m)
		}
		if model != "" && !modelRE.MatchString(model) {
			return fmt.Errorf("%q is not a model's name", model)
		}
		set[kind] = model
	}
	if waiting != nil && *waiting < 0 || tokens != nil && *tokens < 0 {
		return fmt.Errorf("a limit is 0 for none, or more")
	}
	return verifyLocked(w.statePath, func() error {
		st, err := loadState(w.statePath)
		if err != nil {
			return err
		}
		if st.Designs == nil {
			st.Designs = map[string]designRec{}
		}
		rec := st.Designs[project]
		if rec.Phase == "" {
			rec.Phase, rec.Since = phaseBuild, now.UnixMilli()
		}
		if waiting != nil {
			rec.WaitCap = waiting
		}
		if tokens != nil {
			rec.DayTokens = tokens
		}
		for kind, model := range set {
			if model == "" {
				delete(rec.Models, kind)
				continue
			}
			if rec.Models == nil {
				rec.Models = map[string]string{}
			}
			rec.Models[kind] = model
		}
		st.Designs[project] = rec
		return st.save(w.statePath)
	})
}

// projectModel is the model the user set for one kind of session of the
// project a workspace is, or is a task of; "" when they set none.
func projectModel(root, name, kind string, st state) string {
	ps := loadProjects(root)
	project := name
	if _, ok := ps[name]; !ok {
		project = managerOf(root, name, ps, st)
	}
	if project == "" {
		return ""
	}
	return st.Designs[project].Models[kind]
}

// retroTried is when a manager could last not be asked: it is left alone
// for a while. The watcher's alone, one round at a time.
var retroTried = map[string]time.Time{}

// retroRound is the watcher's: the manager of a project whose waves are
// all done is asked, once, what the project taught. It says whose. Not
// one open in a window: what is sent would be typed into the user's line.
func retroRound(w world, home string, now time.Time) (string, error) {
	st, err := loadState(w.statePath)
	if err != nil || len(st.Designs) == 0 || st.Paused != 0 {
		return "", err
	}
	ps := readProjects(w.root)
	var failed []error
	for _, name := range slices.Sorted(maps.Keys(st.Designs)) {
		p, ok := ps[name]
		if !ok || !st.Managers[name] || !retroDue(p, st.Designs[name]) || now.Sub(retroTried[name]) < readerRetry {
			continue
		}
		if h, ok := holderIn(w.root, filepath.Join(w.root, name)); ok && h.Attached {
			continue
		}
		if err := send(w.root, w.sessionsDir, home, name, retroAsk); err != nil {
			retroTried[name] = now
			failed = append(failed, fmt.Errorf("%s was not asked what the project taught: %w", name, err))
			continue
		}
		return name, errors.Join(append(failed, verifyLocked(w.statePath, func() error {
			st, err := loadState(w.statePath)
			if err != nil {
				return err
			}
			rec, ok := st.Designs[name]
			if !ok {
				return nil
			}
			rec.RetroAsked = now.UnixMilli()
			st.Designs[name] = rec
			return st.save(w.statePath)
		}))...)
	}
	return "", errors.Join(failed...)
}
