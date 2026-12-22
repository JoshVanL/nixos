package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// A session says itself where it stands, with `ws status`, since only it
// knows what its being idle means: finished and to be read, waiting on CI,
// or nothing left to do. Claude Code hooks keep that current: a prompt marks
// the start of a turn, and a turn may not end without the session having
// said where it stands (statusHook). ws shows what was declared only while
// it agrees with what it can observe (effective).

// declared is what a session says about itself, kept in the workspace.
type declared struct {
	State string `json:"state"`          // one of statusStates
	Line  string `json:"line,omitempty"` // what and why, in a line
	Next  string `json:"next,omitempty"` // the user's exact next step
	On    string `json:"on,omitempty"`   // for waiting: ci, author, reviewer or other
	PR    string `json:"pr,omitempty"`   // the pull request it is about
	At    int64  `json:"at,omitempty"`   // when it was said, Unix milliseconds
	// The user's step as one of statusActions, for the Inbox to list and
	// to carry out (tree.go, gitpush.go); Push is what to commit and push
	// when that is the step.
	Do   string     `json:"do,omitempty"`
	Push []pushSpec `json:"push,omitempty"`
	// For what it staged for the user: how much of their attention it
	// needs (one of risks), and the file at the top of the workspace that
	// says what changed and how it was checked (brief.go).
	Risk  string `json:"risk,omitempty"`
	Brief string `json:"brief,omitempty"`

	// For the hooks: when the session's latest turn started (at its prompt,
	// or for a turn nothing prompted, when the one before ended), when a
	// turn last ended, and when one was last sent back to say where it
	// stands. Session is the Claude session the hooks ran for.
	TurnAt   int64  `json:"turn_at,omitempty"`
	SaidTurn int64  `json:"said_turn,omitempty"` // the start of the turn the state was said in
	StopAt   int64  `json:"stop_at,omitempty"`
	SentBack int64  `json:"sent_back_at,omitempty"`
	Session  string `json:"session,omitempty"`
}

// statusStates are the states a session may declare, with what each means.
var statusStates = [][2]string{
	{"working", "doing the task (ws shows this by itself while a turn runs)"},
	{"asking", "you need the user's answer or OK, here in the chat, to go on"},
	{"blocked", "you cannot go on until the user does something elsewhere: push, log in, merge, decide"},
	{"review", "you finished something for the user to read: a diff, a plan, a drafted review or replies"},
	{"waiting", "you wait on someone or something else and the user has nothing to do; say what with --on"},
	{"done", "the task is complete and nothing is left"},
}

// statusActions are the steps a session may name as the user's, with what
// each means. The Inbox lists them in this order: what other people wait on
// first. "look" is ws's own, for when nothing says.
var statusActions = [][2]string{
	{"post", "a review or replies you staged are ready for the user to post (ws post)"},
	{"merge", "a pull request is ready for the user to merge or approve on GitHub"},
	{"ci", "the user must act on CI on GitHub: run failed jobs again, or approve its workflow runs (ws does either on their Enter; with --pr)"},
	{"push", "work is ready for the user to commit and push; say which with --push"},
	{"decide", "the user must decide or answer something before you can go on"},
	{"read", "there is something for the user to read first; name the file in --next"},
}

func statusPath(dir string) string { return filepath.Join(dir, ".ws", "status.json") }

// loadDeclared reads a workspace's status; ok is false when it has none.
func loadDeclared(dir string) (declared, bool) {
	var d declared
	b, err := os.ReadFile(statusPath(dir))
	if err != nil || json.Unmarshal(b, &d) != nil {
		return declared{}, false
	}
	// The file is the session's to write. Its words are shown in the list
	// and on the screens where the user confirms things: never with a
	// control character, which could redraw what is shown there.
	d.Line, d.Next = strings.Join(strings.Fields(plain(d.Line)), " "), strings.TrimSpace(plain(d.Next))
	if control(d.On, "") || control(d.PR, "") || control(d.State, "") {
		return declared{}, false
	}
	// A step ws does not know is no step, and a push that does not read
	// as one is none.
	if !knownAction(d.Do) {
		d.Do, d.Push = "", nil
	}
	d.Push = slices.DeleteFunc(d.Push, func(p pushSpec) bool { return p.validate() != nil })
	if d.Do != "push" {
		d.Push = nil
	}
	// A tier and a brief are of something staged: with another step they
	// say nothing.
	if d.Do != "post" && d.Do != "push" {
		d.Risk, d.Brief = "", ""
	}
	if !knownRisk(d.Risk) {
		d.Risk = ""
	}
	if !briefName(d.Brief) {
		d.Brief = ""
	}
	return d, true
}

func (d declared) save(dir string) error {
	b, err := json.MarshalIndent(d, "", "  ")
	if err != nil {
		return err
	}
	path := statusPath(dir)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	// Beside it and renamed: ws reads this file every few seconds.
	tmp := fmt.Sprintf("%s.%d.tmp", path, os.Getpid())
	if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// current reports whether the state was declared in the session's latest
// turn, so that it speaks for where the session stands now. Without the
// hooks nothing says when a turn began, so nothing declared can be told
// from something said long ago: it does not count.
func (d declared) current() bool { return d.State != "" && d.TurnAt > 0 && d.At >= d.TurnAt }

// setStatus records what a session declares.
func setStatus(dir, state, line, next, on, pr string, now time.Time) error {
	valid := false
	for _, s := range statusStates {
		valid = valid || s[0] == state
	}
	if !valid {
		var list []string
		for _, s := range statusStates {
			list = append(list, fmt.Sprintf("  %-8s %s", s[0], s[1]))
		}
		return fmt.Errorf("unknown state %q; the states are:\n%s", state, strings.Join(list, "\n"))
	}
	line = strings.Join(strings.Fields(line), " ")
	if line == "" && state != "working" && state != "done" {
		return fmt.Errorf("say in a line what %s is about: ws status %s \"...\"", state, state)
	}
	switch on {
	case "", "ci", "author", "reviewer", "other":
	default:
		return fmt.Errorf("--on is one of ci, author, reviewer, other")
	}
	if pr != "" {
		key, ok := prKey(pr)
		if !ok {
			return fmt.Errorf("--pr %q is not a pull request (owner/repo#number, or its URL)", pr)
		}
		pr = key
	}
	d, _ := loadDeclared(dir)
	d.State, d.Line, d.Next, d.On, d.PR, d.At = state, line, strings.TrimSpace(next), on, pr, now.UnixMilli()
	d.Do, d.Push = "", nil // of the status before; setAction gives this one's
	d.Risk, d.Brief = "", ""
	d.SaidTurn = d.TurnAt
	return d.save(dir)
}

// knownAction reports whether a step is one a session may name.
func knownAction(do string) bool {
	return slices.ContainsFunc(statusActions, func(a [2]string) bool { return a[0] == do })
}

// checkAction reads the user's step as a session gave it: which of
// statusActions it is, and what to commit and push when it is that.
// Nothing is written.
func checkAction(do string, pushes []string) (string, []pushSpec, error) {
	var specs []pushSpec
	for _, p := range pushes {
		spec, err := parsePush(p)
		if err != nil {
			return "", nil, err
		}
		specs = append(specs, spec)
	}
	if do == "" && len(specs) > 0 {
		do = "push"
	}
	switch {
	case do == "":
		return "", nil, nil
	case !knownAction(do):
		var list []string
		for _, a := range statusActions {
			list = append(list, fmt.Sprintf("  %-7s %s", a[0], a[1]))
		}
		return "", nil, fmt.Errorf("unknown --do %q; the steps are:\n%s", do, strings.Join(list, "\n"))
	case do == "push" && len(specs) == 0:
		return "", nil, fmt.Errorf(`--do push needs what to push: --push clone=<directory>,remote=<remote>,branch=<branch>[,message=<file with the commit message>]`)
	case do != "push" && len(specs) > 0:
		return "", nil, fmt.Errorf("--push goes with --do push, not --do %s", do)
	}
	return do, specs, nil
}

// setAction records the user's step for the status just set.
func setAction(dir, do string, pushes []string) error {
	do, specs, err := checkAction(do, pushes)
	if err != nil || do == "" {
		return err
	}
	d, _ := loadDeclared(dir)
	d.Do, d.Push = do, specs
	return d.save(dir)
}

// statusHook is what Claude Code's hooks run. It returns the message for
// the session and whether the turn must go on (the stop hook's way of
// sending it back). Whatever goes wrong, the session is let be: a hook must
// never be what a session is stuck on.
func statusHook(event, dir string, in io.Reader, now time.Time) (msg string, sendBack bool) {
	var input struct {
		StopHookActive bool            `json:"stop_hook_active"`
		SessionID      string          `json:"session_id"`
		Background     json.RawMessage `json:"background_tasks"`
	}
	if b, err := io.ReadAll(io.LimitReader(in, 1<<20)); err == nil {
		_ = json.Unmarshal(b, &input)
	}
	d, _ := loadDeclared(dir)
	switch event {
	case "prompt":
		d.TurnAt, d.Session = now.UnixMilli(), input.SessionID
		_ = d.save(dir)
	case "stop":
		// A turn has ended since this one's start was noted: nothing
		// prompted this one (a background task woke the session), and it
		// began when that one ended.
		if d.StopAt > d.TurnAt || d.TurnAt == 0 {
			d.TurnAt = max(d.StopAt, 1)
		}
		if input.SessionID != "" {
			d.Session = input.SessionID
		}
		// It only pauses for something of its own still running in the
		// background (a test run, a build) and will carry on when that
		// ends: it is working, and need not say so.
		if bg := strings.TrimSpace(string(input.Background)); !d.current() && bg != "" && bg != "null" && bg != "[]" && bg != "{}" {
			d.State, d.Line, d.Next, d.On, d.At = "working", "waiting on its own background task", "", "", now.UnixMilli()
			d.SaidTurn = d.TurnAt
		}
		// It said where it stands, but not which step that leaves the
		// user: the Inbox would have to guess. Asked for once.
		if d.current() && (d.State == "blocked" || d.State == "review") && d.Do == "" && !input.StopHookActive && d.SentBack < d.TurnAt {
			d.SentBack = now.UnixMilli()
			if d.save(dir) != nil {
				return "", false
			}
			var list []string
			for _, a := range statusActions {
				list = append(list, fmt.Sprintf("  %-7s %s", a[0], a[1]))
			}
			return "Say which step this leaves the user, so their list can show it and carry it out. Run your ws status again with --do and one of:\n" +
				strings.Join(list, "\n") + "\n" +
				"For push, name what to push and never commit or push yourself: --push clone=<directory>,remote=<remote>,branch=<branch>,message=<file at the top of the workspace holding the commit message>\n" +
				"With post or push, also " + briefHow + "\n" +
				"Then stop, without repeating your answer.", true
		}
		// Something staged with no tier or no brief: the user would have
		// to open it to learn what it is. Asked for once.
		if d.current() && needsBrief(d) && (d.Risk == "" || d.Brief == "") && !input.StopHookActive && d.SentBack < d.TurnAt {
			d.SentBack = now.UnixMilli()
			if d.save(dir) != nil {
				return "", false
			}
			return briefAsk, true
		}
		// Said where it stands this turn, or already sent back for it once
		// (as Claude Code reports, or as recorded here): let it stop.
		if d.current() || input.StopHookActive || d.SentBack >= d.TurnAt {
			d.StopAt = now.UnixMilli()
			_ = d.save(dir)
			return "", false
		}
		d.SentBack = now.UnixMilli()
		if d.save(dir) != nil {
			return "", false // cannot record it: never risk sending back twice
		}
		list := []string{"  working  you are not finished: something of yours is still running and you will carry on when it ends"}
		for _, s := range statusStates[1:] {
			list = append(list, fmt.Sprintf("  %-8s %s", s[0], s[1]))
		}
		return "Before you stop, say where this stands, so the user's list is right. Run one of:\n" +
			strings.Join(list, "\n") + "\n" +
			`as: ws status <state> "<one line: what and why>" [--do post|merge|ci|push|decide|read] [--next "<the user's exact next step>"] [--on ci|author|reviewer|other] [--pr owner/repo#n]` + "\n" +
			"With blocked or review, --do says which step that leaves the user; with --do post or push, also " + briefHow + "\n" +
			"Then stop, without repeating your answer.", true
	}
	return "", false
}

// The states ws shows for a session, from what it declared and what ws
// sees. Besides the declared ones: stalled, and "" for a session that is at
// its prompt without having said where it stands.
const stalledAfter = 2 * time.Minute

// effective is the state to show for a session, and a note when that is not
// simply what it declared. observed is Claude Code's own status ("busy",
// "waiting" for a question on screen, "idle", "idle+shell"), since when;
// ok is whether the session has declared anything.
func effective(observed string, since time.Time, d declared, ok bool, gh ghCache, now time.Time) (state, note string) {
	switch observed {
	case "busy":
		return "working", ""
	case "waiting":
		return "asking", "" // a question or permission prompt is on screen
	case "idle", "idle+shell":
	default:
		return "", ""
	}
	if !ok || !d.current() {
		return "", "finished without saying what it needs"
	}
	switch d.State {
	case "working":
		// With something of its own running in the background it is at
		// its prompt and working all the same.
		if observed != "idle+shell" && now.Sub(since) > stalledAfter {
			return "stalled", "says it is working, but is at its prompt"
		}
	case "waiting":
		if over := waitOver(d, gh); over != "" {
			return "review", overPrefix + over
		}
	}
	return d.State, ""
}

// waitOver says what a session waiting on a pull request was waiting for,
// when GitHub shows it has happened since; "" while it has not, or when
// what it waits on is not something ws can see.
func waitOver(d declared, gh ghCache) string {
	if d.PR == "" {
		return ""
	}
	// Whatever it waits on: with the pull request merged or closed, the
	// wait is over, and there is nothing left of it for the user to do.
	if saidAfterMerge(d, gh) {
		// It knew, and waits all the same (on a release, say): nothing
		// GitHub says of that pull request ends such a wait.
		return ""
	}
	if how := prOver(d.PR, gh); how != "" {
		return how
	}
	at := time.UnixMilli(d.At)
	switch d.On {
	case "ci":
		// What was read before it said so, or just after, is the run it is
		// not waiting for: a push takes a moment to show as pending.
		if gh.Fetched.Before(at.Add(2 * time.Minute)) {
			return ""
		}
		for _, p := range gh.Mine {
			if !strings.EqualFold(p.PR, d.PR) {
				continue
			}
			switch p.Checks {
			case "SUCCESS":
				return "CI passed"
			case "FAILURE", "ERROR":
				return "CI failed"
			}
		}
	case "author":
		for _, it := range gh.Items {
			if strings.EqualFold(it.PR, d.PR) && it.State == "re-review" && it.Since.After(at) {
				return "the author pushed or replied"
			}
		}
		if s := gh.Closed[d.PR]; s != "" {
			return "the pull request is " + strings.ToLower(s)
		}
	case "reviewer":
		for _, it := range gh.Items {
			if strings.EqualFold(it.PR, d.PR) && it.State == "reply" && it.Since.After(at) {
				return it.Reason
			}
		}
		for _, p := range gh.Mine {
			if !strings.EqualFold(p.PR, d.PR) {
				continue
			}
			switch {
			case p.State == "MERGED":
				return "it merged"
			case p.Review == "APPROVED" && p.UpdatedAt.After(at):
				return "it was approved"
			case p.Review == "CHANGES_REQUESTED" && p.UpdatedAt.After(at):
				return "changes were requested"
			}
		}
	}
	return ""
}

// What waitOver says of a pull request that is over.
const (
	overMerged = "it merged"
	overClosed = "it was closed without merging"
)

// prOver says how a pull request ended, when GitHub says it has:
// overMerged or overClosed, and "" while it is open or not known.
func prOver(pr string, gh ghCache) string {
	state := ""
	for k, s := range gh.Closed {
		if strings.EqualFold(k, pr) {
			state = s
		}
	}
	for _, p := range gh.Mine {
		if strings.EqualFold(p.PR, pr) && p.State != "" && p.State != "OPEN" {
			state = p.State
		}
	}
	switch strings.ToUpper(state) {
	case "MERGED":
		return overMerged
	case "CLOSED":
		return overClosed
	}
	return ""
}

// overTold is the news that the pull request a session waits on is over,
// as the watcher last gave it to that session.
type overTold struct {
	PR  string `json:"pr"`  // lower case
	How string `json:"how"` // overMerged or overClosed
	At  int64  `json:"at"`  // Unix milliseconds
}

// overGrace is how long a session told that its pull request is over has
// to say what is left, before its row is the user's turn after all.
const overGrace = 30 * time.Minute

// overQuiet reports whether a wait that ended with its pull request
// merged or closed is kept out of the user's turn: there is nothing for
// them to do while its session is told (events.go, oversToTell) and says
// what is left. Not when nothing tells it, and not when it was told and
// stayed silent.
func overQuiet(root, ws string, d declared, gh ghCache, st state, reached bool, now time.Time) bool {
	if d.State != "waiting" || prOver(d.PR, gh) == "" || !loadConfig().WakeSessions || st.NoWake[ws] {
		return false
	}
	t, ok := loadPRWatch(root).OverTold[ws]
	if !ok || t.PR != strings.ToLower(d.PR) {
		return reached // told at the watcher's next look, if it can be
	}
	return d.At > t.At || now.Sub(time.UnixMilli(t.At)) < overGrace
}

// overNote is what such a row says.
func overNote(d declared, gh ghCache) string {
	return prOver(d.PR, gh) + ": its session is told, and says what is left"
}

// overPrefix starts the note of a row whose wait is over.
const overPrefix = "its wait is over: "

// saidAfterMerge reports whether a status was said once its pull request
// had merged, as far as GitHub gave the time.
func saidAfterMerge(d declared, gh ghCache) bool {
	for _, p := range gh.Mine {
		if strings.EqualFold(p.PR, d.PR) && !p.MergedAt.IsZero() && time.UnixMilli(d.At).After(p.MergedAt) {
			return true
		}
	}
	return false
}

// ciKnown reports whether a session that waits on CI said so when the
// checks of its pull request already stood as they do now: it knew of the
// failure (a flaky job, a check that is not its own) and waits all the
// same, so the result is no news and no turn of the user's. A new commit
// or a change of the checks since ends that.
func ciKnown(root string, d declared) bool {
	if d.State != "waiting" || d.On != "ci" || d.PR == "" {
		return false
	}
	for pr, p := range loadPRWatch(root).Pulses {
		if strings.EqualFold(pr, d.PR) {
			return p.ChecksAt != 0 && p.ChecksAt < d.At
		}
	}
	return false
}

// labelsByHand matches a next step that has the user add labels to a
// pull request themselves, which ws does for them (openpr.go).
// An instruction, at the start of a clause: not "ws will add the labels",
// nor "adding labels to the histogram".
var labelsByHand = regexp.MustCompile(`(?i)(^|[:;,.]\s*|\bthen\s+|\band\s+)add (the |these |those |its )?(backport )?labels?\b`)

// ghByHand matches a step that hands the user a gh command for something
// ws carries out itself after their yes: opening a pull request, changing
// its title, description or labels, commenting on it or reviewing it.
// The command with something after it (a flag, a number, a link): a
// status that only speaks of one is not it.
var ghByHand = regexp.MustCompile(`(?i)\bgh\s+pr\s+(create|edit|comment|review)\s+(?:-\S|#?\d+\b|https?://)`)

// ghByHandHint says what to do instead.
func ghByHandHint(verb string) string {
	switch strings.ToLower(verb) {
	case "comment", "review":
		return "do not hand the user a gh pr " + verb + " command: draft the comment or the replies in a replies-*.md file, or stage the review, and say --do post. ws posts them after their yes."
	}
	return "do not hand the user a gh pr " + verb + " command: write the pull request's title, description and labels in a file (line 1 \"# <title>\", an optional \"labels: <label>, <label>\" line, then the description) and name it with a push, --do push --push clone=<dir>,remote=<remote>,branch=<branch>,pr=<file>,into=<owner/repo>. ws opens the pull request after their yes; for one that is open already it replaces the title and description where they differ and adds the labels it lacks. It works the same when nothing is left to push."
}

// ghRunByHand matches a command that runs a workflow run again, which ws
// does itself for a ci step (cistep.go).
var ghRunByHand = regexp.MustCompile(`(?i)\bgh\s+run\s+rerun\b`)

// commandsFile matches a next step that sends the user to a file of
// commands to run by hand.
var commandsFile = regexp.MustCompile(`(?i)\b(run|execute|follow|paste)\s+(the\s+)?(\d+\s+)?(commands?|steps|instructions)\s+(in|from)\s+\S+\.(md|sh|txt)\b`)

// hostStep reports whether a next step is a command of ws the user runs
// on the host, written out: a decision that needs no question.
func hostStep(next string) bool {
	return strings.HasPrefix(strings.TrimSpace(next), "ws ")
}

// checkStep refuses a status whose step the user could not carry out
// from its row: each is something they then had to open the session and
// ask about.
func checkStep(dir, state, step, line, next string, manager bool) error {
	// What its own workspace has staged, as far as a sandbox can tell:
	// which of its drafts for Linear will be offered is known on the host
	// alone, so any draft counts.
	own := func() bool { return stagedForGitHub(dir) || len(pendingLinear(dir)) > 0 }
	switch {
	case step == "post" && manager && exists(dir, "PROJECT.md") && !own():
		return fmt.Errorf("--do post is for what your own workspace has staged, and it has nothing: a review or replies a task staged are on that task's row already, with its own step. Say where the project stands instead:\n  ws status waiting \"<what it waits on, and who has it>\" --on other")
	case step == "decide" && !hostStep(next) && !strings.Contains(line+" "+next, "?"):
		return fmt.Errorf("--do decide needs the question: put it in the line, ending in a question mark, with your recommendation and what each answer leads to in --next. The user answers from their list, without opening your session")
	case (state == "blocked" || state == "review") && labelsByHand.MatchString(next):
		return fmt.Errorf("do not ask the user to add labels by hand: name them in the pull request's file, on the line after its title, as \"labels: <label>, <label>\". ws adds them once the pull request is open, and to one that is open already (--push ...,pr=<file>,into=<owner/repo>)")
	case (state == "blocked" || state == "review" || state == "asking") && commandsFile.MatchString(next):
		return fmt.Errorf("do not send the user to a file of commands to run by hand. What is to be pushed goes through ws (--do push --push ...). A step only they can take is one command, written out in --next; when there are several, the first, and the rest once it is done")
	}
	return nil
}
