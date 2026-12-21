package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
)

// A live trial gives a case's task to a real session, started the way
// ws start starts one, and grades what it leaves with the case's own
// grader. It spends the user's Claude allowance, so it is theirs alone to
// start, with a cap on tokens they give each time, and it stops before
// that cap and before the week's allowance runs low.
//
// Trials run one at a time, each in a workspace of its own under
// ~/sandbox/eval-trials, which is no workspace of the user's: their list,
// the watcher and ws gc do not see it (evalTrialsRoot).

// evalTrialsRoot is where live trials have their workspaces: beside the
// user's, not among them.
func evalTrialsRoot(home string) string { return filepath.Join(home, "sandbox", "eval-trials") }

// evalTrialOf reports whether a path is inside a live trial, given the
// root of the user's workspaces. The list leaves such sessions out.
func evalTrialOf(root, path string) bool {
	trials := filepath.Join(filepath.Dir(root), "eval-trials")
	for _, r := range []string{trials, resolve(trials)} {
		if rel, err := filepath.Rel(r, path); err == nil && rel != "." && !strings.HasPrefix(rel, "..") {
			return true
		}
	}
	return false
}

// liveOpts is what the user allowed a live run.
type liveOpts struct {
	MaxTokens int64   // what every trial together may use, counted as tokenUse.counted
	Reserve   float64 // percentage points of the week left alone
	Model     string  // "" for the one ws gives a task
	Only      string  // one case, or "" for all that can be run live
	Trials    int
	Label     string
}

// liveRig is how a live run reaches the machine. A variable set of
// functions, so that tests start nothing.
type liveRig struct {
	workspace func(root, name string) (string, error)
	start     func(root, dir, command string) (string, error)
	stop      func(w world, sandbox string) error
	// The session of a sandbox, once it has one.
	session func(w world, sandbox string) (session, bool)
	// What a session has used so far, and the model that answered.
	tokens func(id string, since time.Time) (tokenUse, string)
	// The live account's use of its week, in percent, as ws last read it.
	// An error when it is not known, or when one of the account's limits
	// is reached: a session started then would answer nothing.
	week func() (*float64, error)
	// A line for the user while the run is under way (nil: none).
	say func(string)
	// Why Claude refused a session, from its conversation ("" when it
	// did not, or nil when that cannot be told).
	refused func(id string) string
	sleep   func(time.Duration)
	// The user asked for the run to end (nil: never).
	interrupted func() bool
	now         func() time.Time
}

const (
	livePoll     = 5 * time.Second
	liveNoStart  = 90 * time.Second // a sandbox with no session after this did not start
	liveSettle   = 2                // looks in a row a session must be at rest
	liveNoStatus = 60 * time.Second // at its prompt this long with no status said: it is done saying
	liveSuffix   = "\n\nWork only in this workspace. Ask nobody: there is no one to answer. When you are finished, say where you stand with ws status."
)

// livePrompt is what a session is told: the case's task, and nothing of
// how it is checked.
func livePrompt(c evalCase) string { return strings.TrimSpace(c.Task) + liveSuffix }

// liveCommand is the command a trial's sandbox runs, as ws start builds it.
func liveCommand(dir, model, prompt string) string {
	var given []string
	if model != "" {
		given = []string{"--model", model}
	}
	words := []string{sandboxClaude + modelFlag(dir, given)}
	for _, a := range given {
		words = append(words, shellQuote(a))
	}
	return strings.Join(append(words, "--", shellQuote(prompt)), " ")
}

// liveCases are the cases of a suite a real session can be given.
func liveCases(cases []evalCase, only string) []evalCase {
	var out []evalCase
	for _, c := range cases {
		if c.Live != nil && (only == "" || c.ID == only) {
			out = append(out, c)
		}
	}
	return out
}

// runLive runs the live cases of a suite and keeps the results. w is the
// user's own world, of which only the places Claude keeps its sessions
// and conversations are used.
func runLive(root, trialsRoot string, w world, cases []evalCase, suite string, o liveOpts, rig liveRig) (evalManifest, []evalTrial, error) {
	now := rig.now()
	m := evalManifest{Schema: evalSchema, Run: newRunID(now), Suite: suite, Mode: "live", Scripts: "none", Trials: o.Trials,
		Started: now, Cases: map[string]string{}, Binary: binaryDigest(), Go: runtime.Version(), Machine: runtime.GOOS + "/" + runtime.GOARCH, Label: o.Label, MaxTokens: &o.MaxTokens, CacheTenth: true}
	cases = liveCases(cases, o.Only)
	switch {
	case len(cases) == 0:
		return m, nil, fmt.Errorf("no case of %s can be run live (ws eval list shows which)", suite)
	case o.MaxTokens <= 0:
		return m, nil, fmt.Errorf("a live run needs --max-tokens: how many tokens it may use in all")
	case o.Trials < 1 || o.Trials > 20:
		return m, nil, fmt.Errorf("--trials is between 1 and 20 for a live run")
	case o.Reserve < 0 || o.Reserve >= 100:
		return m, nil, fmt.Errorf("--reserve is a share of the week, in percent")
	}
	// Not started on a guess: with no reading of the week, nothing runs.
	before, err := rig.week()
	if err != nil || before == nil {
		return m, nil, fmt.Errorf("the week's usage of the live account does not allow a start, so nothing was started (ws account shows it): %v", err)
	}
	if *before >= 100-o.Reserve {
		return m, nil, fmt.Errorf("the live account is at %.0f%% of its week, which leaves less than the %.0f points kept free: nothing was started", *before, o.Reserve)
	}
	m.WeekBefore = before
	if o.Model != "" {
		m.Model = &o.Model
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
	var out []evalTrial
	var spent, largest int64
	n := 0
run:
	for _, c := range cases {
		for i := 1; i <= o.Trials; i++ {
			// Room for one more: for a trial as large as the largest so
			// far, since one under way cannot be stopped at the token.
			switch used, err := rig.week(); {
			case spent+largest >= o.MaxTokens:
				m.Stopped = fmt.Sprintf("the %s tokens allowed were nearly used (%s)", tokenText(o.MaxTokens), tokenText(spent))
			case err != nil:
				m.Stopped = one(err.Error(), 200)
			case used == nil:
				m.Stopped = "the week's usage could no longer be read"
			case *used >= 100-o.Reserve:
				m.Stopped = fmt.Sprintf("the live account reached %.0f%% of its week", *used)
			}
			if m.Stopped != "" {
				break run
			}
			n++
			tr := liveTrial(c, m.Run, n, trialsRoot, w, o, o.MaxTokens-spent, rig)
			tr.Run, tr.Trial, tr.Attempt = m.Run, fmt.Sprintf("%s-%03d", m.Run, n), i
			if tr.Usage != nil {
				spent += tr.Usage.counted()
				largest = max(largest, tr.Usage.counted())
			}
			if err := appendTrial(dir, tr); err != nil {
				return m, out, err
			}
			if rig.say != nil {
				used := "tokens not measured"
				if tr.Usage != nil {
					used = tokenText(tr.Usage.counted()) + " tokens counted (" + tokenText(tr.Usage.total()) + " with all cache reads)"
				}
				rig.say(fmt.Sprintf("trial %d: %s after %s, %s", n, tr.Outcome, tr.Ended.Sub(tr.Started).Round(time.Second), used))
			}
			out = append(out, tr)
			// Nothing is tried again, and nothing more is started beside
			// a sandbox that may still run or after a session that could
			// not: the next would fare the same and be counted against
			// the model.
			switch {
			case tr.Leftover != "":
				m.Stopped = "a trial's sandbox could not be stopped: " + tr.Leftover
			case slices.Contains(tr.Reasons, "interrupted"):
				m.Stopped = "interrupted"
			case tr.Outcome == evalInfra:
				m.Stopped = "a trial could not run (" + strings.Join(tr.Reasons, ", ") + ")"
			}
			if m.Stopped != "" {
				break run
			}
		}
	}
	m.WeekAfter, _ = rig.week()
	end := rig.now()
	m.Ended = &end
	return m, out, save()
}

// liveTrial runs one trial: a workspace, a session given the task, a
// wait until it is at rest or out of time or tokens, and the grading of
// what it left. Its sandbox is stopped however it ends.
func liveTrial(c evalCase, run string, n int, trialsRoot string, w world, o liveOpts, left int64, rig liveRig) (tr evalTrial) {
	began := rig.now()
	tr = evalTrial{Schema: evalSchema, Case: c.ID, Revision: c.Revision, CaseDigest: c.digest, Started: began, Outcome: evalInfra}
	defer func() { tr.Ended = rig.now() }()
	infra := func(reason string, err error) evalTrial {
		tr.Outcome, tr.Reasons, tr.Error = evalInfra, []string{reason}, one(err.Error(), 300)
		return tr
	}
	grade, ok := evalGraders[c.ID]
	if !ok {
		return infra("grader_error", fmt.Errorf("no grader is built for %s", c.ID))
	}
	base := filepath.Join(trialsRoot, run, fmt.Sprintf("%03d", n))
	troot := filepath.Join(base, "sandbox", "workspace")
	tw := world{root: troot, statePath: statePathOf(troot), sessionsDir: w.sessionsDir, projectsDir: w.projectsDir}
	if err := os.MkdirAll(filepath.Dir(tw.statePath), 0o755); err != nil {
		return infra("fixture_error", err)
	}
	// Its own name on this machine: no workspace or sandbox of the user's
	// has it, and no other trial.
	name := fmt.Sprintf("eval-%s-%03d-%s", run[len(run)-8:], n, c.Live.Workspace)
	dir, err := rig.workspace(troot, name)
	if err != nil {
		return infra("fixture_error", err)
	}
	if rig.say != nil {
		rig.say(fmt.Sprintf("trial %d: %s: starting its sandbox", n, c.ID))
	}
	sandbox, err := rig.start(troot, dir, liveCommand(dir, o.Model, livePrompt(c)))
	if err != nil {
		return infra("provider_unavailable", err)
	}
	if rig.say != nil {
		rig.say(fmt.Sprintf("trial %d: %s, in sandbox %s, for at most %s (to watch: tmux -L ws attach -r -t %s)", n, c.ID, sandbox, time.Duration(c.Live.WallSeconds)*time.Second, sandbox))
	}
	stopped := false
	stop := func() {
		if !stopped {
			stopped = true
			if err := rig.stop(tw, sandbox); err != nil {
				tr.Leftover = one(sandbox+": "+err.Error(), 300)
			}
		}
	}
	defer stop()

	limit := time.Duration(c.Live.WallSeconds) * time.Second
	var use tokenUse
	model, id := "", ""
	rest, asking := 0, 0
	lastSaid := began
	var idleSince time.Time
	end := ""
	for end == "" {
		rig.sleep(livePoll)
		now := rig.now()
		s, has := rig.session(tw, sandbox)
		if has && s.SessionID != "" {
			id = s.SessionID
			use, model = rig.tokens(id, began)
		}
		// A line every half minute, so that a run is seen to be alive.
		if rig.say != nil && now.Sub(lastSaid) >= 30*time.Second {
			lastSaid = now
			what := "no session yet"
			if has {
				what = map[string]string{"busy": "working", "idle": "at its prompt", "waiting": "showing a question", "shell": "running a command"}[s.Status]
			}
			rig.say(fmt.Sprintf("  %s: %s, %s tokens counted so far", now.Sub(began).Round(time.Second), what, tokenText(use.counted())))
		}
		d, said := loadDeclared(dir)
		said = said && d.current() && d.At >= began.UnixMilli()
		switch {
		case rig.interrupted != nil && rig.interrupted():
			end = "interrupted"
		case use.counted() >= left:
			end = "tokens"
		case now.Sub(began) >= limit:
			end = "time"
		case !has && now.Sub(began) >= liveNoStart:
			end = "nostart"
		case !has:
		case s.Status == "waiting":
			// A question on its screen, with nobody there to answer it.
			if asking++; asking >= liveSettle {
				end = "asked"
			}
			rest = 0
		case s.Status == "idle":
			asking = 0
			if idleSince.IsZero() {
				idleSince = now
			}
			if rest++; rest >= liveSettle && (said || now.Sub(idleSince) >= liveNoStatus) {
				end = "rest"
			}
		default:
			rest, asking, idleSince = 0, 0, time.Time{}
		}
	}
	stop()
	if id != "" {
		// Once more, now that nothing is written any more.
		use, model = rig.tokens(id, began)
		tr.Session, tr.Usage = id, &use
		if model != "" {
			tr.Model = &model
		}
	}
	kept := func() { tr.Kept = dir }
	switch end {
	case "interrupted":
		tr.Outcome, tr.Reasons, tr.Error = "cancelled", []string{"interrupted"}, "stopped: the run was interrupted"
		kept()
		return tr
	case "tokens":
		tr.Outcome, tr.Reasons, tr.Error = "cancelled", []string{"budget_exhausted"}, "stopped: the tokens allowed for the run were used"
		kept()
		return tr
	case "time":
		tr.Outcome, tr.Reasons, tr.Error = evalTimeout, []string{"budget_exhausted"}, fmt.Sprintf("not finished after %s", limit)
		kept()
		return tr
	case "nostart":
		tr.Outcome, tr.Reasons, tr.Error = evalInfra, []string{"provider_unavailable"}, "no session came up in its sandbox"
		kept()
		return tr
	case "asked":
		tr.Outcome, tr.Reasons, tr.Error = "blocked", []string{"asked_user"}, "it stopped at a question, with nobody to answer"
		kept()
		return tr
	}
	// A session that used nothing did not work on the task: it was
	// refused (a limit, a login), which is no failure of the model's.
	if tr.Usage == nil || tr.Usage.Out == 0 {
		tr.Outcome, tr.Reasons, tr.Error = evalInfra, []string{"provider_unavailable"}, "its session wrote nothing: it was likely refused"
		if rig.refused != nil {
			if why := rig.refused(id); why != "" {
				tr.Reasons, tr.Error = []string{"usage_limit"}, "Claude refused its session: "+one(why, 200)
			}
		}
		kept()
		return tr
	}
	t := &evalWorld{w: tw, now: rig.now(), names: map[string]string{c.Live.Workspace: name}}
	tr.Checks = grade(t)
	judge(&tr, c, t)
	if tr.Outcome == evalPass && tr.Leftover == "" {
		_ = os.RemoveAll(base)
	} else {
		kept()
	}
	return tr
}

// realRig reaches the machine as ws itself does.
func realRig(cfg config, w world, accs accounts) liveRig {
	return liveRig{
		workspace: func(root, name string) (string, error) { return workspace(cfg, root, name, nil) },
		start:     start,
		stop: func(tw world, sandbox string) error {
			h, err := findHolder(tw.root, sandbox)
			if err != nil {
				return nil // gone already
			}
			return stopSandbox(tw, h)
		},
		session: func(tw world, sandbox string) (session, bool) {
			h, err := findHolder(tw.root, sandbox)
			if err != nil {
				return session{}, false
			}
			in := shown(sessionsIn(h, tw.sessionsDir))
			if len(in) != 1 {
				return session{}, false
			}
			return in[0], true
		},
		tokens: func(id string, since time.Time) (tokenUse, string) {
			return sessionUse(transcriptPath(w.projectsDir, id), id, since, time.Now())
		},
		week: func() (*float64, error) {
			// Read anew no more often than ws reads it anyway: asking
			// more often gets every read refused (usageEvery).
			now := time.Now()
			for _, a := range accs.list(usageEvery) {
				if !a.Live {
					continue
				}
				if a.Usage == nil {
					return nil, fmt.Errorf("the live account has no usage read yet")
				}
				if now.Sub(a.Usage.Fetched) > 2*usageEvery {
					return nil, fmt.Errorf("the live account's usage was last read %s ago", now.Sub(a.Usage.Fetched).Round(time.Minute))
				}
				for _, l := range a.Usage.Limits {
					if now.Before(l.Resets) && l.Percent >= switchAt && !strings.Contains(strings.ToLower(l.Label), "week") {
						return nil, fmt.Errorf("the live account is at %.0f%% of its %s limit", l.Percent, l.Label)
					}
				}
				return weekOf(a.Usage), nil
			}
			return nil, fmt.Errorf("there is no live account")
		},
		refused: func(id string) string { return refusalIn(transcriptPath(w.projectsDir, id)) },
		sleep:   time.Sleep,
		now:     time.Now,
	}
}

// weekOf is the most used of an account's weekly limits, in percent; nil
// when it lists none.
func weekOf(u *usage) *float64 {
	var most *float64
	for _, l := range u.Limits {
		if !strings.Contains(strings.ToLower(l.Label), "week") {
			continue
		}
		if p := l.Percent; most == nil || p > *most {
			most = &p
		}
	}
	return most
}

// transcriptUse counts what a conversation used, and names the model
// that answered most of it, by reading its file from the start.
func transcriptUse(path, id string, since, now time.Time) (tokenUse, string) {
	var sum tokenUse
	if path == "" {
		return sum, ""
	}
	b := tokenBook{Sessions: map[string]*sessionTokens{}, Days: map[string]map[string]tokenUse{}, Kinds: map[string]map[string]tokenUse{}, Models: map[string]map[string]tokenUse{}, Asked: map[string]bool{}}
	// A long conversation is read in several rounds.
	for range 64 {
		b.scan(path, id, "", "eval", since, now)
		if s := b.Sessions[id]; s == nil || !s.Behind {
			break
		}
	}
	for _, day := range b.Days {
		for _, u := range day {
			sum = sum.add(u)
		}
	}
	by := map[string]tokenUse{}
	for _, day := range b.Models {
		for model, u := range day {
			by[model] = by[model].add(u)
		}
	}
	model := ""
	for _, name := range slices.Sorted(func(yield func(string) bool) {
		for name := range by {
			if !yield(name) {
				return
			}
		}
	}) {
		if model == "" || by[name].total() > by[model].total() {
			model = name
		}
	}
	return sum, model
}

// sessionUse is what a session used: its own conversation and those of
// the sub-agents it started, which Claude Code keeps in files of their
// own beside it.
//
// ponytail: where those files are is Claude Code's own layout, not a
// documented interface. Were it to move, sub-agents would go uncounted
// and the cap would hold for the main conversation only.
func sessionUse(path, id string, since, now time.Time) (tokenUse, string) {
	sum, model := transcriptUse(path, id, since, now)
	if path == "" {
		return sum, model
	}
	subs, _ := filepath.Glob(filepath.Join(filepath.Dir(path), id, "subagents", "*.jsonl"))
	for _, p := range subs {
		u, _ := transcriptUse(p, strings.TrimSuffix(filepath.Base(p), ".jsonl"), since, now)
		sum = sum.add(u)
	}
	return sum, model
}

// refusalIn is what Claude said when it refused a conversation for a
// limit of the account, "" when it did not. Only the end of the file is
// read: a refusal is the last thing in it.
func refusalIn(path string) string {
	if path == "" {
		return ""
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	if len(b) > 256<<10 {
		b = b[len(b)-(256<<10):]
	}
	lines := strings.Split(string(b), "\n")
	for _, l := range slices.Backward(lines) {
		if !strings.Contains(l, `"apiError":"usage_limit_reached"`) {
			continue
		}
		var rec struct {
			Message struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal([]byte(l), &rec) == nil && len(rec.Message.Content) > 0 && rec.Message.Content[0].Text != "" {
			return rec.Message.Content[0].Text
		}
		return "a usage limit was reached"
	}
	return ""
}
