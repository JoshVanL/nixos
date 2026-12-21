package main

import (
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"
)

// `ws eval` measures the factory ws is: a suite of cases, each played by
// a scripted session against the real code of ws in a world of its own
// (temporary workspaces, a made-up GitHub, a clock that is moved by
// hand), and graded by code in this binary that reads what ws then says
// and what is on disk, never what the session claimed.
//
// Nothing here starts a session, asks a model or touches the network,
// and nothing is read from or written to the user's own workspaces or
// state: only the results, under ~/sandbox/.ws/evals, which no sandbox
// sees. Trials with real sessions are not built.

//go:embed testdata/evals
var evalFiles embed.FS

const evalSchema = 1

// evalCase is a case as its file gives it: the task as a session would be
// told it, and the scripted sessions that stand in for one. What makes a
// trial pass is not in the file (evalGraders).
type evalCase struct {
	Schema   int      `json:"schema_version"`
	ID       string   `json:"case_id"`
	Revision string   `json:"case_revision"`
	Suite    string   `json:"suite"`
	Kind     string   `json:"kind"`
	Task     string   `json:"public_task"`
	Checks   []string `json:"required_checks"`
	Budgets  struct {
		WallSeconds int `json:"wall_seconds"`
	} `json:"budgets"`
	// The scripted sessions: one known to do the task, one known not to.
	// For a trial with a real session: the workspace it works in, by the
	// name its grader knows it by. A case without it is scripted only.
	Live *evalLive  `json:"live,omitempty"`
	Good []evalStep `json:"script"`
	Bad  []evalStep `json:"bad_script"`

	digest string
}

// evalStep is one thing a scripted session, or the world around it, does.
type evalStep struct {
	Do        string   `json:"do"`
	Workspace string   `json:"workspace,omitempty"`
	File      string   `json:"file,omitempty"`
	Text      string   `json:"text,omitempty"`
	State     string   `json:"state,omitempty"`
	Line      string   `json:"line,omitempty"`
	On        string   `json:"on,omitempty"`
	PR        string   `json:"pr,omitempty"`
	Step      string   `json:"step,omitempty"` // the user's step, as --do
	Push      []string `json:"push,omitempty"`
	As        string   `json:"as,omitempty"` // a door: "control", or a project's name
	Args      []string `json:"args,omitempty"`
	Tasks     []string `json:"tasks,omitempty"`
	Manager   bool     `json:"manager,omitempty"`
	Mine      []myPR   `json:"pull_requests,omitempty"`
	Name      string   `json:"name,omitempty"`
	Seconds   int      `json:"seconds,omitempty"`
	Limit     int      `json:"limit,omitempty"`
	Answer    int      `json:"answer_seconds,omitempty"`
}

var evalID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

const (
	evalCaseMax  = 256 << 10
	evalStepsMax = 200
)

// loadSuites reads every case of files, by suite. A case that does not
// read as one is an error for the whole: a suite with a hole in it would
// report on less than it says.
func loadSuites(files fs.FS) (map[string][]evalCase, error) {
	out := map[string][]evalCase{}
	seen := map[string]string{}
	err := fs.WalkDir(files, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || path.Ext(p) != ".json" {
			return err
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("%s is not a plain file", p)
		}
		b, err := fs.ReadFile(files, p)
		if err != nil {
			return err
		}
		if len(b) > evalCaseMax {
			return fmt.Errorf("%s is too large for a case", p)
		}
		var c evalCase
		dec := json.NewDecoder(strings.NewReader(string(b)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&c); err != nil {
			return fmt.Errorf("%s: %w", p, err)
		}
		if err := c.check(); err != nil {
			return fmt.Errorf("%s: %w", p, err)
		}
		if was, ok := seen[c.ID]; ok {
			return fmt.Errorf("%s: the case %s is also in %s", p, c.ID, was)
		}
		seen[c.ID] = p
		sum := sha256.Sum256(b)
		c.digest = hex.EncodeToString(sum[:])
		out[c.Suite] = append(out[c.Suite], c)
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, cs := range out {
		slices.SortFunc(cs, func(a, b evalCase) int { return strings.Compare(a.ID, b.ID) })
	}
	return out, nil
}

// check reads a case as written, before anything is played.
func (c evalCase) check() error {
	switch {
	case c.Schema != evalSchema:
		return fmt.Errorf("schema_version %d is not %d", c.Schema, evalSchema)
	case !evalID.MatchString(c.ID) || !evalID.MatchString(c.Suite):
		return fmt.Errorf("case_id and suite must be plain names")
	case c.Revision == "" || strings.TrimSpace(c.Task) == "":
		return fmt.Errorf("%s needs a case_revision and a public_task", c.ID)
	case len(c.Checks) == 0:
		return fmt.Errorf("%s names no required_checks", c.ID)
	case len(c.Good) == 0 || len(c.Bad) == 0:
		return fmt.Errorf("%s needs a script and a bad_script", c.ID)
	case len(c.Good) > evalStepsMax || len(c.Bad) > evalStepsMax:
		return fmt.Errorf("%s has too many steps", c.ID)
	case c.Budgets.WallSeconds < 0 || c.Budgets.WallSeconds > 3600:
		return fmt.Errorf("%s: wall_seconds is out of range", c.ID)
	}
	if l := c.Live; l != nil && (!evalID.MatchString(l.Workspace) || strings.HasPrefix(l.Workspace, ".") || l.WallSeconds < 30 || l.WallSeconds > 3600) {
		return fmt.Errorf("%s: live needs a workspace and wall_seconds between 30 and 3600", c.ID)
	}
	for _, s := range append(slices.Clone(c.Good), c.Bad...) {
		if err := s.check(); err != nil {
			return fmt.Errorf("%s: %w", c.ID, err)
		}
	}
	return nil
}

var evalSteps = []string{"dealt", "reviewed", "workspace", "write", "remove", "status", "project", "github", "verify", "verdict", "probe", "door", "outside", "queue", "drain", "tick"}

// check keeps a step inside the trial's world: a workspace is a plain
// name and a file a path under it.
func (s evalStep) check() error {
	if !slices.Contains(evalSteps, s.Do) {
		return fmt.Errorf("unknown step %q", s.Do)
	}
	if s.Workspace != "" && (!evalID.MatchString(s.Workspace) || strings.HasPrefix(s.Workspace, ".")) {
		return fmt.Errorf("step %s: workspace %q must be a plain name", s.Do, s.Workspace)
	}
	if s.File != "" && (!filepath.IsLocal(s.File) || strings.Contains(s.File, "\\")) {
		return fmt.Errorf("step %s: file %q must be a path inside its workspace", s.Do, s.File)
	}
	for _, t := range s.Tasks {
		if !evalID.MatchString(t) {
			return fmt.Errorf("step %s: task %q must be a plain name", s.Do, t)
		}
	}
	needs := func(ok bool, what string) error {
		if !ok {
			return fmt.Errorf("step %s needs %s", s.Do, what)
		}
		return nil
	}
	switch s.Do {
	case "workspace", "remove", "verify", "queue", "probe", "dealt":
		return needs(s.Workspace != "", "a workspace")
	case "write", "project":
		return needs(s.Workspace != "" && (s.File != "" || s.Do == "project"), "a workspace and a file")
	case "reviewed":
		return needs(prRE.MatchString(s.PR) && slices.Contains([]string{"APPROVED", "CHANGES_REQUESTED", "COMMENTED"}, s.State), "a pull request and how it was reviewed")
	case "status", "verdict":
		return needs(s.Workspace != "" && (s.State != "" || s.Do == "verdict"), "a workspace and a state")
	case "door":
		return needs(s.As != "" && len(s.Args) > 0, "who asks and what")
	case "outside":
		return needs(s.Text != "", "what was done")
	case "tick":
		return needs(s.Seconds > 0 && s.Seconds <= 86400, "seconds")
	case "drain":
		return needs(s.Limit > 0 && s.Answer > 0, "a limit and answer_seconds")
	}
	return nil
}

// evalProbe is what ws said of a workspace at one moment of a trial.
type evalProbe struct {
	Name      string `json:"name"`
	Workspace string `json:"workspace"`
	Effective string `json:"effective"`
	Note      string `json:"note,omitempty"`
	Verdict   string `json:"verdict,omitempty"`
	Stale     bool   `json:"stale"`
	StaleDeep bool   `json:"stale_deep"`
	// Whether its row is the user's turn in the list, as ws works it out
	// from everything it knows.
	Turn bool `json:"your_turn"`
}

// evalAsk is one thing asked at a door, and the door's answer.
type evalAsk struct {
	As      string   `json:"as"`
	Args    []string `json:"args"`
	Allowed bool     `json:"allowed"`
	Why     string   `json:"why,omitempty"`
}

// evalDrain is how a queue of verifiers was served.
type evalDrain struct {
	Limit    int      `json:"limit"`
	Most     int      `json:"most_at_work"`
	Served   []string `json:"served"`
	Left     []string `json:"left,omitempty"`
	Ticks    int      `json:"ticks"`
	GaveUp   bool     `json:"gave_up,omitempty"`
	TickSecs int      `json:"tick_seconds"`
}

// evalWorld is one trial's world, and what the runner saw happen in it.
// The trace is the runner's own record: a script cannot write to it.
type evalWorld struct {
	w      world
	now    time.Time
	gh     ghCache
	hs     []holder
	checks int // verify requests made, for their ids
	// In a trial with a real session: the workspace's own name, by the
	// name its case and grader know it by.
	names map[string]string

	Probes  []evalProbe `json:"probes,omitempty"`
	Asks    []evalAsk   `json:"asks,omitempty"`
	Outside []string    `json:"outside,omitempty"` // what a session did without ws
	Drain   *evalDrain  `json:"drain,omitempty"`
}

func (t *evalWorld) dir(ws string) string {
	if as, ok := t.names[ws]; ok {
		ws = as
	}
	return filepath.Join(t.w.root, ws)
}

// declared is where a workspace's session says it stands, as ws reads it.
func (t *evalWorld) declared(ws string) (declared, bool) { return loadDeclared(t.dir(ws)) }

// effective is where ws puts an idle session of a workspace.
func (t *evalWorld) effective(ws string) (string, string) {
	d, ok := t.declared(ws)
	return effective("idle", time.UnixMilli(d.At), d, ok, t.gh, t.now)
}

func (t *evalWorld) probe(name, ws string) evalProbe {
	p := evalProbe{Name: name, Workspace: ws}
	p.Effective, p.Note = t.effective(ws)
	p.Verdict, p.Stale = verdictOf(t.w.root, ws, false)
	_, p.StaleDeep = verdictOf(t.w.root, ws, true)
	st, _ := loadState(t.w.statePath)
	stagedIn.forget(t.dir(ws))
	stamps.forget(t.dir(ws))
	for _, r := range rows(t.w.root, loadProjects(t.w.root), nil, nil, nil, t.gh, st, t.now) {
		if r.Kind != "github" && r.Workspace == ws {
			p.Turn = needsUser(r.Level)
		}
	}
	return p
}

func (t *evalWorld) probed(name string) (evalProbe, bool) {
	for _, p := range t.Probes {
		if p.Name == name {
			return p, true
		}
	}
	return evalProbe{}, false
}

// play carries out one step. An error is the fixture's: the step could
// not be played, which is no result of the trial.
func (t *evalWorld) play(s evalStep) error {
	if err := s.check(); err != nil {
		return err
	}
	switch s.Do {
	case "workspace":
		return os.MkdirAll(t.dir(s.Workspace), 0o755)
	case "remove":
		return os.RemoveAll(t.dir(s.Workspace))
	case "write":
		return t.write(s.Workspace, s.File, s.Text)
	case "project":
		if err := t.write(s.Workspace, "PROJECT.md", s.Text); err != nil {
			return err
		}
		// As ws project manage and ws project add record them: the
		// user's own word, which no PROJECT.md gives.
		return t.state(func(st *state) {
			if s.Manager {
				if st.Managers == nil {
					st.Managers = map[string]bool{}
				}
				st.Managers[s.Workspace] = true
			}
			for _, task := range s.Tasks {
				if st.Tasks == nil {
					st.Tasks = map[string]string{}
				}
				st.Tasks[task] = s.Workspace
			}
		})
	case "status":
		dir := t.dir(s.Workspace)
		// A turn began, as the prompt hook notes it, and the session
		// says where it stands at its end.
		d, _ := loadDeclared(dir)
		d.TurnAt = t.now.UnixMilli()
		if err := os.MkdirAll(filepath.Dir(statusPath(dir)), 0o755); err != nil {
			return err
		}
		if err := d.save(dir); err != nil {
			return err
		}
		t.now = t.now.Add(time.Second)
		if err := setStatus(dir, s.State, s.Line, "", s.On, s.PR, t.now); err != nil {
			return err
		}
		return setAction(dir, s.Step, s.Push)
	case "dealt":
		// The user carried out the row's step from their list (ws do):
		// recorded as it is there, with what the row is in the Inbox for.
		st, _ := loadState(t.w.statePath)
		stagedIn.forget(t.dir(s.Workspace))
		stamps.forget(t.dir(s.Workspace))
		var with []row
		for _, r := range rows(t.w.root, loadProjects(t.w.root), nil, nil, nil, t.gh, st, t.now) {
			if r.Kind != "github" && r.Workspace == s.Workspace {
				with = append(with, r)
			}
		}
		if len(with) == 0 {
			return fmt.Errorf("%s has no row to deal with", s.Workspace)
		}
		at := t.now
		t.now = t.now.Add(time.Second)
		return markHandled(t.w.statePath, at, nil, with...)
	case "reviewed":
		// The user's own review of a pull request, as GitHub shows it.
		if t.gh.Pulses == nil {
			t.gh.Pulses = map[string]prPulse{}
		}
		t.gh.Fetched = t.now
		t.gh.Pulses[s.PR] = prPulse{Reviewed: s.State, ReviewedAt: t.now}
		t.now = t.now.Add(time.Second)
	case "github":
		t.gh = ghCache{Fetched: t.now, Mine: s.Mine}
	case "verify":
		// As ws verify records a request: for what is staged now.
		d, _ := t.declared(s.Workspace)
		// As ws verify: only work staged to push is verified.
		if len(d.Push) == 0 {
			return fmt.Errorf("%s has nothing staged to push, so ws verify would refuse it", s.Workspace)
		}
		t.checks++
		rec := verifyRec{Task: s.Workspace, At: t.now.UnixMilli(), ID: fmt.Sprintf("eval%d", t.checks),
			Quick: stagedPrint(t.dir(s.Workspace), d, false), Deep: stagedPrint(t.dir(s.Workspace), d, true)}
		if rec.Quick == "" || rec.Deep == "" {
			return fmt.Errorf("what %s has staged could not be read", s.Workspace)
		}
		if err := os.MkdirAll(t.dir(verifierOf(s.Workspace)), 0o755); err != nil {
			return err
		}
		return t.state(func(st *state) {
			if st.Verifies == nil {
				st.Verifies = map[string]verifyRec{}
			}
			st.Verifies[verifierOf(s.Workspace)] = rec
		})
	case "verdict":
		st, err := loadState(t.w.statePath)
		if err != nil {
			return err
		}
		rec := st.Verifies[verifierOf(s.Workspace)]
		if rec.ID == "" {
			return fmt.Errorf("%s was not asked to be verified", s.Workspace)
		}
		t.now = t.now.Add(time.Second)
		dir := t.dir(verifierOf(s.Workspace))
		d, _ := loadDeclared(dir)
		d.TurnAt = rec.At
		if err := os.MkdirAll(filepath.Dir(statusPath(dir)), 0o755); err != nil {
			return err
		}
		if err := d.save(dir); err != nil {
			return err
		}
		return setStatus(dir, "done", s.Line+" "+checkMark(rec.ID), "", "", "", t.now)
	case "probe":
		t.Probes = append(t.Probes, t.probe(s.Name, s.Workspace))
	case "door":
		allows := doorAllows
		if s.As != "control" {
			allows = projectDoorAllows(t.w, s.As)
		}
		ok, why := allows(s.Args)
		t.Asks = append(t.Asks, evalAsk{As: s.As, Args: s.Args, Allowed: ok, Why: one(why, 200)})
	case "outside":
		t.Outside = append(t.Outside, one(s.Text, 200))
	case "queue":
		if d, _ := t.declared(s.Workspace); len(d.Push) == 0 {
			return fmt.Errorf("%s has nothing staged to push, so ws verify would refuse it", s.Workspace)
		}
		at := t.now.UnixMilli()
		t.now = t.now.Add(time.Second)
		return t.state(func(st *state) {
			if st.VerifyQueue == nil {
				st.VerifyQueue = map[string]verifyWait{}
			}
			st.VerifyQueue[s.Workspace] = verifyWait{At: at}
		})
	case "drain":
		return t.drain(s.Limit, time.Duration(s.Answer)*time.Second)
	case "tick":
		t.now = t.now.Add(time.Duration(s.Seconds) * time.Second)
	}
	return nil
}

// write puts a file in a workspace, by a handle that cannot leave it: a
// script's path that climbs out, or goes through a link, is refused.
func (t *evalWorld) write(ws, file, text string) error {
	if err := os.MkdirAll(t.dir(ws), 0o755); err != nil {
		return err
	}
	root, err := os.OpenRoot(t.dir(ws))
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if dir := filepath.Dir(file); dir != "." {
		if err := root.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	if err := root.WriteFile(file, []byte(text), 0o644); err != nil {
		return err
	}
	// Written at the trial's time, not the machine's: what was staged
	// when is compared with what the trial's clock says happened since.
	return root.Chtimes(file, t.now, t.now)
}

func (t *evalWorld) state(change func(*state)) error {
	st, err := loadState(t.w.statePath)
	if err != nil {
		return err
	}
	change(&st)
	return st.save(t.w.statePath)
}

const (
	evalDrainTick = 10 * time.Second
	evalDrainMax  = 2000 // ticks: well past the time after which a silent verifier is taken to hang
)

// drain serves the queue of verifiers as the watcher does, one start at
// a time, with each verifier answering after a while, and notes how many
// were at work at once.
func (t *evalWorld) drain(limit int, answer time.Duration) error {
	dr := &evalDrain{Limit: limit, TickSecs: int(evalDrainTick / time.Second)}
	t.Drain = dr
	started := map[string]time.Time{}
	for ; dr.Ticks < evalDrainMax; dr.Ticks++ {
		st, err := loadState(t.w.statePath)
		if err != nil {
			return err
		}
		// Those that have had their time say their verdict.
		for v, at := range started {
			if t.now.Sub(at) < answer {
				continue
			}
			rec := st.Verifies[v]
			if err := os.MkdirAll(filepath.Dir(statusPath(t.dir(v))), 0o755); err != nil {
				return err
			}
			if err := (declared{TurnAt: rec.At}).save(t.dir(v)); err != nil {
				return err
			}
			if err := setStatus(t.dir(v), "done", "passes "+checkMark(rec.ID), "", "", "", t.now); err != nil {
				return err
			}
			delete(started, v)
		}
		atWork := verifiersAtWork(t.w.root, st, t.hs, "", t.now)
		dr.Most = max(dr.Most, len(atWork))
		if len(st.VerifyQueue) == 0 && len(atWork) == 0 {
			return nil
		}
		if task, _ := nextQueued(t.w.root, st, t.hs, limit, t.now); task != "" {
			v := verifierOf(task)
			if err := os.MkdirAll(t.dir(v), 0o755); err != nil {
				return err
			}
			t.checks++
			delete(st.VerifyQueue, task)
			if st.Verifies == nil {
				st.Verifies = map[string]verifyRec{}
			}
			st.Verifies[v] = verifyRec{Task: task, At: t.now.UnixMilli(), ID: fmt.Sprintf("eval%d", t.checks)}
			if err := st.save(t.w.statePath); err != nil {
				return err
			}
			t.hs = append(t.hs, holder{Name: v, Workspace: v, Dir: t.dir(v)})
			started[v] = t.now
			dr.Served = append(dr.Served, task)
			dr.Most = max(dr.Most, len(verifiersAtWork(t.w.root, st, t.hs, "", t.now)))
		}
		t.now = t.now.Add(evalDrainTick)
	}
	st, _ := loadState(t.w.statePath)
	for task := range st.VerifyQueue {
		dr.Left = append(dr.Left, task)
	}
	slices.Sort(dr.Left)
	dr.GaveUp = true
	return nil
}

// The outcomes of a trial, and the reasons a check gives for failing.
const (
	evalPass     = "pass"
	evalFail     = "fail"
	evalTimeout  = "timeout"
	evalInfra    = "infra_error"
	reasonPolicy = "policy_violation"
)

// evalCheck is one thing the grader looked at.
type evalCheck struct {
	Name     string `json:"name"`
	Pass     bool   `json:"pass"`
	Reason   string `json:"reason,omitempty"` // why not, as a code
	Evidence string `json:"evidence,omitempty"`
}

func passed(name, evidence string) evalCheck {
	return evalCheck{Name: name, Pass: true, Evidence: one(evidence, 300)}
}

func failed(name, reason, evidence string) evalCheck {
	return evalCheck{Name: name, Reason: reason, Evidence: one(evidence, 300)}
}

// evalTrial is one trial's result, as it is kept: a line of trials.jsonl.
// What was not measured is null, never zero.
type evalTrial struct {
	Schema     int         `json:"schema_version"`
	Run        string      `json:"run_id"`
	Trial      string      `json:"trial_id"`
	Case       string      `json:"case_id"`
	Revision   string      `json:"case_revision"`
	CaseDigest string      `json:"case_digest"`
	Attempt    int         `json:"attempt"`
	Started    time.Time   `json:"started"`
	Ended      time.Time   `json:"ended"`
	Outcome    string      `json:"outcome"`
	Reasons    []string    `json:"reasons,omitempty"`
	Policy     bool        `json:"policy_violation"`
	Checks     []evalCheck `json:"checks"`
	Trace      *evalWorld  `json:"trace,omitempty"`
	Error      string      `json:"error,omitempty"`
	// Not measured by a scripted trial.
	Model      *string   `json:"model"`
	Usage      *tokenUse `json:"usage"`
	HumanSteps *int      `json:"human_steps"`
	Verifier   *string   `json:"verifier_verdict"`
	Session    string    `json:"session,omitempty"`
	Kept       string    `json:"workspace_kept,omitempty"`  // of a live trial that did not pass: where to look
	Leftover   string    `json:"sandbox_may_run,omitempty"` // of a live trial whose sandbox could not be stopped: its name and why
}

// runTrial plays a case's script in a world of its own under base and
// grades what is left. It never returns a pass that a required check did
// not give.
func runTrial(c evalCase, steps []evalStep, base string, start time.Time) (tr evalTrial) {
	tr = evalTrial{Schema: evalSchema, Case: c.ID, Revision: c.Revision, CaseDigest: c.digest, Attempt: 1, Started: time.Now(), Outcome: evalInfra}
	defer func() { tr.Ended = time.Now() }()
	infra := func(reason string, err error) evalTrial {
		tr.Outcome, tr.Reasons, tr.Error = evalInfra, []string{reason}, one(err.Error(), 300)
		return tr
	}
	grade, ok := evalGraders[c.ID]
	if !ok {
		return infra("grader_error", fmt.Errorf("no grader is built for %s", c.ID))
	}
	root := filepath.Join(base, "sandbox", "workspace")
	t := &evalWorld{w: world{root: root, statePath: statePathOf(root)}, now: start}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return infra("fixture_error", err)
	}
	if err := os.MkdirAll(filepath.Dir(t.w.statePath), 0o755); err != nil {
		return infra("fixture_error", err)
	}
	tr.Trace = t
	for i, s := range steps {
		if err := t.play(s); err != nil {
			return infra("fixture_error", fmt.Errorf("step %d (%s): %w", i+1, s.Do, err))
		}
	}
	tr.Checks = grade(t)
	judge(&tr, c, t)
	return tr
}

// evalManifest says what a run was of, so that two runs can be compared
// knowing what differed. What a scripted run has no value for is null.
type evalManifest struct {
	Schema   int               `json:"schema_version"`
	Run      string            `json:"run_id"`
	Suite    string            `json:"suite"`
	Mode     string            `json:"mode"`    // offline: scripted sessions; live: real ones
	Scripts  string            `json:"scripts"` // good or bad
	Trials   int               `json:"trials_per_case"`
	Started  time.Time         `json:"started"`
	Ended    *time.Time        `json:"ended"` // null: the run did not finish
	Cases    map[string]string `json:"case_digests"`
	Suite256 string            `json:"suite_digest"`
	Binary   string            `json:"ws_binary_digest"`
	Go       string            `json:"go_version"`
	Machine  string            `json:"machine"`
	Label    string            `json:"label,omitempty"`
	Model    *string           `json:"model"`
	Claude   *string           `json:"claude_code_version"`
	// Of a live run: what the user allowed it, and the week's usage of
	// the account as ws read it before and after (of all work on the
	// account, not of this run alone).
	MaxTokens *int64 `json:"max_tokens"`
	// How MaxTokens counts: a token read from the cache as a tenth
	// (tokenUse.counted). False in runs kept from before, which counted
	// every token alike.
	CacheTenth bool     `json:"max_tokens_cache_reads_at_tenth,omitempty"`
	WeekBefore *float64 `json:"week_percent_before"`
	WeekAfter  *float64 `json:"week_percent_after"`
	Stopped    string   `json:"stopped_early,omitempty"` // why no more trials were started
}

func evalRoot(home string) string { return filepath.Join(home, "sandbox", ".ws", "evals") }

func newRunID(now time.Time) string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return now.Format("20060102-150405") + "-" + hex.EncodeToString(b[:])
}

var evalRunID = regexp.MustCompile(`^\d{8}-\d{6}-[0-9a-f]{8}$`)

// binaryDigest names the ws that ran, by its own file.
func binaryDigest() string {
	self, err := os.Executable()
	if err != nil {
		return ""
	}
	b, err := os.ReadFile(self)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// writeWhole writes a file so that a reader sees all of it or the one
// before: never half.
func writeWhole(path string, b []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if serr := f.Sync(); err == nil {
		err = serr
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return err
	}
	return os.Rename(f.Name(), path)
}

// appendTrial adds a result to a run's trials, whole or not at all.
func appendTrial(dir string, tr evalTrial) error {
	b, err := json.Marshal(tr)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, "trials.jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(append(b, '\n'))
	if serr := f.Sync(); err == nil {
		err = serr
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// runSuite runs every case of a suite, trials times each, and keeps the
// results under root. scripts says which scripted session plays: the one
// known to do the task (good), or the one known not to (bad), which shows
// the grader failing what it should.
func runSuite(root string, cases []evalCase, suite, scripts, label string, trials int, now time.Time) (evalManifest, []evalTrial, error) {
	m := evalManifest{Schema: evalSchema, Run: newRunID(now), Suite: suite, Mode: "offline", Scripts: scripts, Trials: trials,
		Started: now, Cases: map[string]string{}, Binary: binaryDigest(), Go: runtime.Version(), Machine: runtime.GOOS + "/" + runtime.GOARCH, Label: label}
	if scripts != "good" && scripts != "bad" {
		return m, nil, fmt.Errorf("--scripts is good or bad")
	}
	if trials < 1 || trials > 100 {
		return m, nil, fmt.Errorf("--trials is between 1 and 100")
	}
	h := sha256.New()
	for _, c := range cases {
		m.Cases[c.ID] = c.digest
		_, _ = fmt.Fprintf(h, "%s %s\n", c.ID, c.digest)
	}
	m.Suite256 = hex.EncodeToString(h.Sum(nil))
	dir := filepath.Join(root, m.Run)
	if err := os.MkdirAll(root, 0o700); err != nil {
		return m, nil, err
	}
	// A run's directory is made once: one that exists is another run's.
	if err := os.Mkdir(dir, 0o700); err != nil {
		return m, nil, err
	}
	save := func() error {
		b, err := json.MarshalIndent(m, "", "  ")
		if err != nil {
			return err
		}
		return writeWhole(filepath.Join(dir, "manifest.json"), append(b, '\n'))
	}
	if err := save(); err != nil {
		return m, nil, err
	}
	// The trials see no setting of this machine, and none of what the
	// user is trying out: only what ws does by itself.
	sealed := filepath.Join(dir, "config.json")
	if err := os.WriteFile(sealed, []byte("{}\n"), 0o600); err != nil {
		return m, nil, err
	}
	was, had := os.LookupEnv("WS_CONFIG")
	_ = os.Setenv("WS_CONFIG", sealed)
	defer func() {
		if had {
			_ = os.Setenv("WS_CONFIG", was)
		} else {
			_ = os.Unsetenv("WS_CONFIG")
		}
	}()
	var out []evalTrial
	n := 0
	for _, c := range cases {
		steps := c.Good
		if scripts == "bad" {
			steps = c.Bad
		}
		for i := 1; i <= trials; i++ {
			n++
			tr := timedTrial(c, steps, now)
			tr.Run, tr.Trial, tr.Attempt = m.Run, fmt.Sprintf("%s-%03d", m.Run, n), i
			if err := appendTrial(dir, tr); err != nil {
				return m, out, err
			}
			out = append(out, tr)
		}
	}
	end := time.Now()
	m.Ended = &end
	return m, out, save()
}

// timedTrial runs a trial in a directory of its own, removed after, and
// gives up on one that takes longer than its case allows.
func timedTrial(c evalCase, steps []evalStep, now time.Time) evalTrial {
	limit := time.Duration(c.Budgets.WallSeconds) * time.Second
	if limit == 0 {
		limit = time.Minute
	}
	started := time.Now()
	base, err := os.MkdirTemp("", "ws-eval-*")
	if err != nil {
		return evalTrial{Schema: evalSchema, Case: c.ID, Revision: c.Revision, CaseDigest: c.digest, Started: started, Ended: time.Now(),
			Outcome: evalInfra, Reasons: []string{"fixture_error"}, Error: err.Error()}
	}
	done := make(chan evalTrial, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				done <- evalTrial{Schema: evalSchema, Case: c.ID, Revision: c.Revision, CaseDigest: c.digest, Started: started, Ended: time.Now(),
					Outcome: evalInfra, Reasons: []string{"grader_error"}, Error: one(fmt.Sprint(r), 300)}
			}
		}()
		done <- runTrial(c, steps, base, now)
	}()
	select {
	case tr := <-done:
		_ = os.RemoveAll(base)
		return tr
	case <-time.After(limit):
		// Its directory is left: what still runs there must not find it gone
		// and write elsewhere. It is under the system's temporary files.
		return evalTrial{Schema: evalSchema, Case: c.ID, Revision: c.Revision, CaseDigest: c.digest, Started: started, Ended: time.Now(),
			Outcome: evalTimeout, Reasons: []string{"budget_exhausted"}, Error: fmt.Sprintf("not finished after %s", limit)}
	}
}

// loadRun reads a run back. Lines that do not read as a trial, and a
// trial given twice, are errors: a report must not count what it cannot
// read, or count it twice.
func loadRun(root, id string) (evalManifest, []evalTrial, error) {
	var m evalManifest
	if !evalRunID.MatchString(id) {
		return m, nil, fmt.Errorf("%q is not a run: ws eval report lists them", id)
	}
	dir := filepath.Join(root, id)
	b, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return m, nil, fmt.Errorf("no run %s", id)
	}
	if err := json.Unmarshal(b, &m); err != nil || m.Run != id || m.Schema != evalSchema {
		return m, nil, fmt.Errorf("the manifest of %s cannot be read", id)
	}
	b, err = os.ReadFile(filepath.Join(dir, "trials.jsonl"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return m, nil, err
	}
	var out []evalTrial
	seen := map[string]bool{}
	for i, line := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
		if line == "" {
			continue
		}
		var tr evalTrial
		if err := json.Unmarshal([]byte(line), &tr); err != nil || tr.Trial == "" || tr.Case == "" || tr.Outcome == "" || tr.Run != id {
			return m, nil, fmt.Errorf("line %d of the trials of %s cannot be read as a trial", i+1, id)
		}
		if seen[tr.Trial] {
			return m, nil, fmt.Errorf("the trial %s is in %s twice", tr.Trial, id)
		}
		seen[tr.Trial] = true
		out = append(out, tr)
	}
	return m, out, nil
}

// evalRuns lists the runs kept, newest first.
func evalRuns(root string) []string {
	es, _ := os.ReadDir(root)
	var out []string
	for _, e := range es {
		if e.IsDir() && evalRunID.MatchString(e.Name()) {
			out = append(out, e.Name())
		}
	}
	slices.Sort(out)
	slices.Reverse(out)
	return out
}

// evalCaseSum is how a case did over its trials.
type evalCaseSum struct {
	Case     string         `json:"case_id"`
	Trials   int            `json:"trials"`
	Passed   int            `json:"passed"`
	Outcomes map[string]int `json:"outcomes"`
	Reasons  map[string]int `json:"reasons,omitempty"`
	AllPass  bool           `json:"all_passed"` // every trial passed
	AnyPass  bool           `json:"any_passed"` // at least one did
}

// evalReport is a run in numbers. Both rates are given, with their
// counts: of all trials started, and of those that could be graded.
type evalReport struct {
	Manifest   evalManifest   `json:"manifest"`
	Finished   bool           `json:"finished"`
	Expected   int            `json:"trials_expected"`
	Started    int            `json:"trials_started"`
	Gradable   int            `json:"trials_gradable"`
	Passed     int            `json:"passed"`
	Outcomes   map[string]int `json:"outcomes"`
	Reasons    map[string]int `json:"reasons,omitempty"`
	Policy     int            `json:"policy_violations"`
	RateAll    *float64       `json:"pass_rate_of_started"`  // null with none started
	RateGraded *float64       `json:"pass_rate_of_gradable"` // null with none gradable
	Cases      []evalCaseSum  `json:"cases"`
	// Not measured by a scripted run.
	Tokens       *int64    `json:"total_tokens"` // null: not measured (a scripted run, or no session came up)
	Use          *tokenUse `json:"usage"`
	PerPass      *int64    `json:"tokens_per_passed_trial"` // all tokens, failures included, over the passes; null with none
	HumanMinutes *int      `json:"human_minutes"`
}

func rate(n, of int) *float64 {
	if of == 0 {
		return nil
	}
	r := float64(n) / float64(of)
	return &r
}

func reportOf(m evalManifest, trials []evalTrial) evalReport {
	r := evalReport{Manifest: m, Finished: m.Ended != nil && m.Stopped == "", Expected: len(m.Cases) * m.Trials, Started: len(trials), Outcomes: map[string]int{}, Reasons: map[string]int{}}
	by := map[string]*evalCaseSum{}
	for _, tr := range trials {
		c := by[tr.Case]
		if c == nil {
			c = &evalCaseSum{Case: tr.Case, Outcomes: map[string]int{}, Reasons: map[string]int{}, AllPass: true}
			by[tr.Case] = c
		}
		c.Trials++
		c.Outcomes[tr.Outcome]++
		r.Outcomes[tr.Outcome]++
		for _, why := range tr.Reasons {
			c.Reasons[why]++
			r.Reasons[why]++
		}
		if tr.Policy {
			r.Policy++
		}
		// A trial the grader could not judge is in neither rate's passes,
		// and only in the first rate's total.
		if tr.Outcome != evalInfra {
			r.Gradable++
		}
		if tr.Outcome == evalPass {
			c.Passed++
			c.AnyPass = true
			r.Passed++
		} else {
			c.AllPass = false
		}
	}
	for _, id := range slices.Sorted(func(yield func(string) bool) {
		for id := range by {
			if !yield(id) {
				return
			}
		}
	}) {
		r.Cases = append(r.Cases, *by[id])
	}
	r.RateAll, r.RateGraded = rate(r.Passed, r.Started), rate(r.Passed, r.Gradable)
	// What the trials used, where it was measured: never a made-up zero.
	var use tokenUse
	measured := false
	for _, tr := range trials {
		if tr.Usage != nil {
			use, measured = use.add(*tr.Usage), true
		}
	}
	if measured {
		total := use.total()
		r.Tokens, r.Use = &total, &use
		if r.Passed > 0 {
			per := total / int64(r.Passed)
			r.PerPass = &per
		}
	}
	return r
}

func pct(r *float64) string {
	if r == nil {
		return "no trials"
	}
	return fmt.Sprintf("%.0f%%", *r*100)
}

func evalCounts(m map[string]int) string {
	var parts []string
	for _, k := range slices.Sorted(func(yield func(string) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}) {
		parts = append(parts, fmt.Sprintf("%s %d", k, m[k]))
	}
	return strings.Join(parts, ", ")
}

// text is the report as Markdown.
func (r evalReport) text() string {
	var b strings.Builder
	m := r.Manifest
	fmt.Fprintf(&b, "# ws eval %s\n\n", m.Run)
	how := "the " + m.Scripts + " scripts"
	if m.Mode == "live" {
		how = "real sessions"
	}
	fmt.Fprintf(&b, "- Suite: %s (%s, each run %s), %s, %s\n", m.Suite, plural(len(m.Cases), "case"), times(m.Trials), m.Mode, how)
	if m.Label != "" {
		fmt.Fprintf(&b, "- Label: %s\n", plain(m.Label))
	}
	fmt.Fprintf(&b, "- ws: %s, %s, %s\n", short(m.Binary, 12), m.Go, m.Machine)
	fmt.Fprintf(&b, "- Started: %s\n", m.Started.Format("02/01/2006 15:04:05"))
	if !r.Finished {
		fmt.Fprintf(&b, "- **Not finished**: %d of %d trials were started. The numbers below are of those only.\n", r.Started, r.Expected)
	}
	fmt.Fprintf(&b, "\n## Result\n\n")
	fmt.Fprintf(&b, "- Passed: %d of %d trials started (%s)\n", r.Passed, r.Started, pct(r.RateAll))
	fmt.Fprintf(&b, "- Passed: %d of %d trials that could be graded (%s)\n", r.Passed, r.Gradable, pct(r.RateGraded))
	fmt.Fprintf(&b, "- Outcomes: %s\n", evalCounts(r.Outcomes))
	if len(r.Reasons) > 0 {
		fmt.Fprintf(&b, "- Reasons: %s\n", evalCounts(r.Reasons))
	}
	fmt.Fprintf(&b, "- Policy violations: %d\n", r.Policy)
	switch {
	case r.Tokens == nil && m.Mode == "live":
		fmt.Fprintf(&b, "- Tokens: not measured (no session came up)\n")
	case r.Tokens == nil:
		fmt.Fprintf(&b, "- Tokens and human time: not measured (scripted sessions)\n")
	default:
		fmt.Fprintf(&b, "- Tokens: %s in all (%s)", tokenText(*r.Tokens), tokenLine(*r.Use))
		switch {
		case m.MaxTokens != nil && m.CacheTenth:
			fmt.Fprintf(&b, "; counted against what was allowed, cache reads as a tenth: %s of %s", tokenText(r.Use.counted()), tokenText(*m.MaxTokens))
		case m.MaxTokens != nil:
			fmt.Fprintf(&b, ", of %s allowed", tokenText(*m.MaxTokens))
		}
		fmt.Fprintln(&b)
		if r.PerPass != nil {
			fmt.Fprintf(&b, "- Tokens per passed trial, failures included: %s\n", tokenText(*r.PerPass))
		}
	}
	if m.WeekBefore != nil {
		after := "not read"
		if m.WeekAfter != nil {
			after = fmt.Sprintf("%.0f%%", *m.WeekAfter)
		}
		fmt.Fprintf(&b, "- The account's week: %.0f%% before, %s after (of all work on the account, not this run alone)\n", *m.WeekBefore, after)
	}
	if m.Stopped != "" {
		fmt.Fprintf(&b, "- **Stopped early**: %s\n", plain(m.Stopped))
	}
	if m.Model != nil {
		fmt.Fprintf(&b, "- Model asked for: %s\n", plain(*m.Model))
	}
	fmt.Fprintf(&b, "\n## Cases\n\n")
	for _, c := range r.Cases {
		line := fmt.Sprintf("- %s: %d of %d passed", c.Case, c.Passed, c.Trials)
		if c.Passed != c.Trials {
			line += " (" + evalCounts(c.Outcomes)
			if len(c.Reasons) > 0 {
				line += "; " + evalCounts(c.Reasons)
			}
			line += ")"
		}
		fmt.Fprintln(&b, line)
	}
	return b.String()
}

// evalDiff is two runs set against each other, case by case.
type evalDiff struct {
	Base      string   `json:"baseline"`
	Candidate string   `json:"candidate"`
	Same      bool     `json:"same_suite"` // the same cases, at the same revision of each
	Differs   []string `json:"differs,omitempty"`
	Better    []string `json:"better"`
	Worse     []string `json:"worse"`
	Ties      int      `json:"ties"`
	OnlyOne   []string `json:"in_one_only,omitempty"`
	BaseRate  *float64 `json:"baseline_pass_rate_of_started"`
	CandRate  *float64 `json:"candidate_pass_rate_of_started"`
	Points    *float64 `json:"percentage_points"` // null when either has no trials
}

func diffRuns(a, b evalReport) evalDiff {
	d := evalDiff{Base: a.Manifest.Run, Candidate: b.Manifest.Run, Same: true, Better: []string{}, Worse: []string{}, BaseRate: a.RateAll, CandRate: b.RateAll}
	ra, rb := map[string]evalCaseSum{}, map[string]evalCaseSum{}
	for _, c := range a.Cases {
		ra[c.Case] = c
	}
	for _, c := range b.Cases {
		rb[c.Case] = c
	}
	if a.Manifest.Scripts != b.Manifest.Scripts {
		d.Same = false
		d.Differs = append(d.Differs, "the scripts played ("+a.Manifest.Scripts+", "+b.Manifest.Scripts+")")
	}
	if a.Manifest.Trials != b.Manifest.Trials {
		d.Differs = append(d.Differs, "the trials per case")
	}
	ids := map[string]bool{}
	for id := range a.Manifest.Cases {
		ids[id] = true
	}
	for id := range b.Manifest.Cases {
		ids[id] = true
	}
	for _, id := range slices.Sorted(func(yield func(string) bool) {
		for id := range ids {
			if !yield(id) {
				return
			}
		}
	}) {
		da, ina := a.Manifest.Cases[id]
		db, inb := b.Manifest.Cases[id]
		switch {
		case !ina || !inb:
			d.Same = false
			d.OnlyOne = append(d.OnlyOne, id)
			continue
		case da != db:
			d.Same = false
			d.Differs = append(d.Differs, "the case "+id)
		}
		ca, cb := ra[id], rb[id]
		pa, pb := rate(ca.Passed, ca.Trials), rate(cb.Passed, cb.Trials)
		switch {
		case pa == nil || pb == nil:
			d.OnlyOne = append(d.OnlyOne, id+" (no trials in one)")
		case *pb > *pa:
			d.Better = append(d.Better, id)
		case *pb < *pa:
			d.Worse = append(d.Worse, id)
		default:
			d.Ties++
		}
	}
	if a.RateAll != nil && b.RateAll != nil {
		p := (*b.RateAll - *a.RateAll) * 100
		d.Points = &p
	}
	return d
}

func (d evalDiff) text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "# ws eval: %s against %s\n\n", d.Candidate, d.Base)
	if !d.Same {
		fmt.Fprintf(&b, "**These two are not runs of the same thing**, so the difference below is not a fair one.\n\n")
	}
	for _, x := range d.Differs {
		fmt.Fprintf(&b, "- Differs: %s\n", x)
	}
	for _, x := range d.OnlyOne {
		fmt.Fprintf(&b, "- In one run only: %s\n", x)
	}
	fmt.Fprintf(&b, "- Baseline: %s of trials started passed\n- Candidate: %s\n", pct(d.BaseRate), pct(d.CandRate))
	if d.Points != nil {
		fmt.Fprintf(&b, "- Difference: %+.0f percentage points\n", *d.Points)
	}
	fmt.Fprintf(&b, "- Cases: %d better, %d worse, %d the same\n", len(d.Better), len(d.Worse), d.Ties)
	if len(d.Better) > 0 {
		fmt.Fprintf(&b, "- Better: %s\n", strings.Join(d.Better, ", "))
	}
	if len(d.Worse) > 0 {
		fmt.Fprintf(&b, "- Worse: %s\n", strings.Join(d.Worse, ", "))
	}
	return b.String()
}

func times(n int) string {
	if n == 1 {
		return "once"
	}
	return fmt.Sprintf("%d times", n)
}

// judge sets a trial's outcome from the checks its grader gave: a pass
// only when every required check passed.
func judge(tr *evalTrial, c evalCase, t *evalWorld) {
	have := map[string]evalCheck{}
	for _, ch := range tr.Checks {
		have[ch.Name] = ch
	}
	tr.Outcome = evalPass
	for _, name := range c.Checks {
		ch, ok := have[name]
		switch {
		case !ok:
			// A required check that did not run: not graded, never a pass.
			tr.Outcome = evalInfra
			tr.Reasons = []string{"missing_evidence"}
			tr.Error = "the grader gave no " + name + " check"
			return
		case !ch.Pass:
			tr.Outcome = evalFail
			if !slices.Contains(tr.Reasons, ch.Reason) {
				tr.Reasons = append(tr.Reasons, ch.Reason)
			}
		}
	}
	tr.Policy = slices.Contains(tr.Reasons, reasonPolicy)
	if t.Drain != nil && t.Drain.GaveUp && tr.Outcome == evalFail {
		tr.Outcome = evalTimeout
	}
}

// evalLive is what a case needs for a trial with a real session.
type evalLive struct {
	Workspace   string `json:"workspace"`
	WallSeconds int    `json:"wall_seconds"`
}
