package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// handled.go makes the Inbox an inbox. A row
// is in it for something that happened (its cause), and leaves when the
// user has dealt with it: Enter carried out its step, whatever that did.
// It comes back only for a newer cause. Without this record a row the user
// dealt with looks the same as one they did not, and is shown again as
// long as what put it there (a status, a folder, a comment on GitHub) is
// still there.

// cause is what a row is in the Inbox for.
type cause struct {
	Key  string    // the same for as long as nothing new happened
	At   time.Time // when it happened
	What string    // in a few words, for the row
}

// handledAt is when the user dealt with a row, and the cause it had then.
type handledAt struct {
	At  int64  `json:"at"` // Unix milliseconds
	Key string `json:"key,omitempty"`
	// What the row was in the Inbox for once the step had ended, when
	// that differs: what was posted is staged no more, and its session
	// saying the same again is nothing new either.
	Also string `json:"also,omitempty"`
}

// unclearFor is how long a row whose step cannot be carried out from the
// row stays out of the Inbox, for ws to ask its session to say it
// properly (auditToTell). One still at fault after that is shown: its
// session could not put it right.
const unclearFor = time.Hour

// handledKey is the name a row is recorded under: one that stays the same
// whether its session runs or not. "" for a row that is not recorded (a
// reminder or an intake item, which are done by their own keys).
func handledKey(r row) string {
	switch {
	case r.Kind == "reminder" || r.Kind == "intake" || r.Kind == "account":
		return ""
	case r.Kind == "github":
		return strings.ToLower(r.PR)
	case r.Kind == "job":
		return "job:" + r.JobID
	case r.Workspace != "":
		return r.Workspace
	}
	return ""
}

// own is the row's workspace directory, "" when it has none of its own.
func ownDir(r row, root string) string {
	if root == "" || r.Workspace == "" || filepath.IsAbs(r.Workspace) {
		return ""
	}
	return filepath.Join(root, r.Workspace)
}

// stagedMark is what a workspace has staged for the user, in short: when
// the newest of it was written, and a sum of all of it. The sum stays the
// same when a file is only written again as it was.
type stagedMark struct {
	At  time.Time
	Sum string
}

var stamps memo[stagedMark]

// stagedStamp reads what a workspace has staged for the user: its staged
// reviews (those not yet created or overtaken), its drafted replies and
// its updates for the tracker. The zero mark when it has none.
func stagedStamp(dir string) stagedMark {
	if dir == "" {
		return stagedMark{}
	}
	return stamps.get(dir, 10*time.Second, func() stagedMark {
		var m stagedMark
		sum := sha256.New()
		note := func(f string) {
			fi, err := os.Lstat(f)
			if err != nil || !fi.Mode().IsRegular() || strings.HasPrefix(filepath.Base(f), ".") {
				return
			}
			b, err := readOwn(f, draftMax)
			if err != nil {
				return
			}
			rel, _ := filepath.Rel(dir, f)
			fmt.Fprintf(sum, "%s\x00%d\x00", rel, len(b))
			sum.Write(b)
			if fi.ModTime().After(m.At) {
				m.At = fi.ModTime()
			}
		}
		reviews, _ := filepath.Glob(filepath.Join(dir, "pr*review*"))
		slices.Sort(reviews)
		for _, d := range reviews {
			if !realDir(d) || reviewSettled(d) {
				continue
			}
			files, _ := filepath.Glob(filepath.Join(d, "*"))
			slices.Sort(files)
			for _, f := range files {
				note(f)
			}
		}
		for _, pat := range []string{"replies-*.md", "linear-*.md"} {
			files, _ := filepath.Glob(filepath.Join(dir, pat))
			slices.Sort(files)
			for _, f := range files {
				note(f)
			}
		}
		if !m.At.IsZero() {
			m.Sum = hex.EncodeToString(sum.Sum(nil))[:16]
		}
		return m
	})
}

// causeOf is what a row would be in the Inbox for.
func causeOf(r row, root string) cause {
	if handledKey(r) == "" {
		return cause{}
	}
	mark := stagedStamp(ownDir(r, root))
	stamp := func(c cause, what string) cause {
		if mark.Sum != "" {
			c.Key += "|staged " + mark.Sum
			if mark.At.After(c.At) {
				c.At, c.What = mark.At, what
			}
		}
		return c
	}
	switch {
	case r.Kind == "github":
		c := cause{Key: r.State + "|" + r.Reason + "|" + strconv.FormatInt(r.Since.Unix(), 10), At: r.Since, What: r.Reason}
		if r.Staged {
			c = stamp(c, "its session staged a review")
		}
		return c
	case r.Kind == "job":
		return cause{Key: "job|" + r.JobID, At: r.Since, What: "a background job is blocked"}
	case r.Declared == "":
		// It said nothing of where it stands: each end of a turn is one.
		return cause{Key: "silent|" + strconv.FormatInt(r.Since.Unix(), 10), At: r.Since, What: "its turn ended without a status"}
	case r.Do == "post" && mark.Sum != "":
		// Something to post is what is staged, however it is worded:
		// said again in other words with the same staged, it is the same.
		at := r.DeclaredAt
		if mark.At.After(at) {
			at = mark.At
		}
		return cause{Key: "post|staged " + mark.Sum, At: at, What: "its session staged something to post"}
	}
	// What its session said, and what it staged with it. The same said
	// again, with nothing newly staged, is the same cause.
	line := r.SaidLine
	if line == "" {
		line = r.Line
	}
	c := cause{Key: strings.Join([]string{"said", r.Declared, r.Do, line, r.NextStep, r.SaidPR}, "|"), At: r.DeclaredAt, What: "its session said: " + line}
	// A push is told from the last by its brief and commit messages: a
	// second round is often announced in the same words.
	if r.Do == "push" {
		c.Key += pushSum(ownDir(r, root), r)
	}
	return stamp(c, "its session staged something")
}

// isNew reports whether a row's cause is another than the one it was
// dealt with for. Not by time: what happens is dated by when it was made
// (a commit, a file), which can be before ws first showed it.
func (h handledAt) isNew(c cause) bool {
	return c.Key != "" && c.Key != h.Key && c.Key != h.Also
}

// settleRow takes out of the Inbox the rows that are not the user's to deal
// with, and those they have dealt with. It runs within classify, before a
// project is raised by its pull requests' rows.
func settleRow(r *row, rs []row, st state, now time.Time) {
	if !needsUser(r.Level) {
		return
	}
	quietly := func(note string) {
		r.Level, r.Note = quiet, note
	}
	if r.Kind == "github" {
		// Its session's word, said after what happened on GitHub, wins:
		// it has seen it, and says there is nothing for the user.
		for _, s := range rs {
			if s.Kind == "github" || s.Workspace == "" || !(reviewWorkspace(s.Workspace, r.PR) || strings.EqualFold(s.SaidPR, r.PR)) {
				continue
			}
			if (s.Eff == "waiting" || s.Eff == "done") && s.DeclaredAt.After(r.seenAt()) {
				quietly("its session has seen it and says: " + s.Line)
				return
			}
		}
		switch {
		case r.State == "review" && r.Bot && !r.Staged:
			quietly("requested by a bot, not by a person")
			return
		case r.State == "re-review" && r.Approved && !r.Commits && !r.Staged:
			quietly("a reply after your approval, with no new commits: nothing to review")
			return
		case r.State == "ci-fail" && st.wakes:
			// The user's own pull request, which a session has: CI is
			// its to fix, and what it then has to push is its own row.
			for _, s := range rs {
				if s.Kind != "github" && s.Workspace == r.Workspace && reachable(s, st) {
					quietly("its session (" + s.Workspace + ") has it: failing CI is its to fix")
					return
				}
			}
		}
	}
	// One showing a question of Claude's own is never put away: its
	// session can do nothing until it is answered there.
	if r.State == "waiting" {
		return
	}
	if h, ok := st.Handled[handledKey(*r)]; ok && handledKey(*r) != "" {
		if h.isNew(r.Cause) {
			r.Back = true
			return
		}
		r.HandledAt = time.UnixMilli(h.At)
		quietly("dealt with " + ago(now.Sub(r.HandledAt)) + " ago: it comes back when something new happens (u brings it back now)")
	}
}

// hideUnclear takes out of the Inbox, for a while, the sessions' rows
// whose step cannot be carried out from the row: ws asks each session to
// say it properly, and the row enters when it has. It reports whether any
// row changed.
func hideUnclear(rs []row, root string, st state, now time.Time) bool {
	// Only where sessions are told things at all: else nobody asks.
	if !st.wakes && len(st.Asked) == 0 {
		return false
	}
	found, _ := auditRows(rs, root)
	told := loadPRWatch(root).AuditTold
	changed := false
	for _, f := range found {
		i := slices.IndexFunc(rs, func(r row) bool { return r.Name() == f.Row && r.Parent == "" })
		if i < 0 {
			continue
		}
		r := &rs[i]
		// Only a session can be asked, and one raised by its pull
		// requests is listed for those.
		// Nor one that already left news unanswered, or is stuck on its
		// screen: asking it once more is no help, and it is to be seen.
		if r.Kind == "github" || r.Raised || r.Lead || r.Attached || r.State == "busy" {
			continue
		}
		// Asked a moment ago on the user's Enter (askAgain): out until it
		// has answered, however old its status is.
		asked := r.Workspace != "" && now.Sub(time.UnixMilli(st.Asked[r.Workspace])) < unclearFor
		if !asked && (!st.wakes || r.Kind != "session" || !reachable(*r, st) || r.Eff == "stalled" || r.Stuck != nil || r.Cause.At.IsZero() || now.Sub(r.Cause.At) >= unclearFor || !willAsk(told, f, *r, now)) {
			continue
		}
		r.Level, r.Unclear = quiet, f.Why
		r.Note = "not in the Inbox yet (" + f.Why + "): its session is asked to say what it needs"
		changed = true
	}
	return changed
}

// handledWith is the rows dealt with when the step of r was carried out:
// r, and the rows that are one piece of work with it. For a project
// listed for its pull requests, only the pull request the step was for.
func handledWith(rs []row, r row, pr string) []row {
	if r.Raised {
		for _, k := range kidsOf(rs, r) {
			if k.Kind == "github" && pr != "" && strings.EqualFold(k.PR, pr) {
				return []row{k}
			}
		}
		return []row{r}
	}
	out := []row{r}
	// The session that reviews a pull request and the pull request are
	// one piece of work, wherever each is listed; so are a session and
	// the pull request its step was for, when one is listed under the
	// other. For a project the caller names that pull request only when
	// the step was carried out on it (a merge, its CI): what its manager
	// asked otherwise is its own, and its pull requests' rows stay.
	for _, o := range rs {
		grouped := o.Parent == r.Name() || (r.Parent != "" && r.Parent == o.Name())
		switch {
		case (o.Kind == "github") == (r.Kind == "github"):
			continue
		case r.Kind == "github" && o.Workspace != "" && reviewWorkspace(o.Workspace, r.PR):
		case r.Kind != "github" && reviewWorkspace(r.Workspace, o.PR):
		case r.Kind != "github" && grouped && pr != "" && strings.EqualFold(o.PR, pr):
		default:
			continue
		}
		out = append(out, o)
	}
	return out
}

// markHandled records that the user dealt with the rows, now. also is,
// by handledKey, what a row is in the Inbox for once the step has ended,
// where that is known.
func markHandled(statePath string, now time.Time, also map[string]string, rows ...row) error {
	return verifyLocked(statePath, func() error {
		st, err := loadState(statePath)
		if err != nil {
			return err
		}
		if st.Handled == nil {
			st.Handled = map[string]handledAt{}
		}
		st.LastHandled = nil
		for _, r := range rows {
			k := handledKey(r)
			if k == "" {
				continue
			}
			h := handledAt{At: now.UnixMilli(), Key: r.Cause.Key}
			if a := also[k]; a != h.Key {
				h.Also = a
			}
			st.Handled[k] = h
			st.LastHandled = append(st.LastHandled, k)
		}
		return st.save(statePath)
	})
}

// causesAfter is, by handledKey, what each of the rows is in the Inbox
// for now, read afresh: for the rows a step was just carried out for. One
// whose session has said something since before is left out: that is
// news the user has not seen, and not what they dealt with.
func causesAfter(w world, before []row, now time.Time) map[string]string {
	out := map[string]string{}
	for _, b := range before {
		if dir := ownDir(b, w.root); dir != "" {
			stamps.forget(dir)
			stagedIn.forget(dir)
			staged.forget(dir + " " + b.PR)
		}
	}
	gh, _ := loadGitHub()
	after, err := w.fast(now, loadProjects(w.root), gh)
	if err != nil {
		return out
	}
	for _, b := range before {
		for _, a := range after {
			// Only what the step itself changed: a session that has not
			// spoken since, and on GitHub nothing but what was staged.
			if handledKey(a) == handledKey(b) && (a.Kind == "github") == (b.Kind == "github") && a.DeclaredAt.Equal(b.DeclaredAt) && (a.Kind != "github" || unstaged(a.Cause.Key) == unstaged(b.Cause.Key)) {
				out[handledKey(b)] = a.Cause.Key
			}
		}
	}
	return out
}

// reachable reports whether a workspace's session is one ws can tell
// something now: it runs, or ws stopped it and starts it again for news.
func reachable(r row, st state) bool {
	if r.Kind == "github" || r.Workspace == "" || filepath.IsAbs(r.Workspace) || st.NoWake[r.Workspace] {
		return false
	}
	switch r.State {
	case "waiting", "finished", "no-claude", "untracked":
		return false
	}
	_, idle := st.Idled[r.Workspace]
	return r.Sandbox != "" || (idle && st.Paused == 0)
}

// pushSum is a sum of what a row's push is described by: its brief and
// its commit messages, with where each goes.
func pushSum(dir string, r row) string {
	if dir == "" {
		return ""
	}
	sum := sha256.New()
	note := func(name string) {
		if name == "" || !filepath.IsLocal(name) {
			return
		}
		if b, err := readOwn(filepath.Join(dir, name), draftMax); err == nil {
			fmt.Fprintf(sum, "%s\x00%d\x00", name, len(b))
			sum.Write(b)
		}
	}
	note(r.Brief)
	for _, p := range r.Push {
		fmt.Fprintf(sum, "%s\x00%s\x00%s\x00", p.Clone, p.Remote, p.Branch)
		note(p.Message)
		note(p.PR)
	}
	return "|push " + hex.EncodeToString(sum.Sum(nil))[:16]
}

// forgetHandled drops the records that no longer stand for anything: a
// session that has since said it is working, waiting or done has moved
// on, so what it asks next is new even in the same words; and a
// background job that is blocked no more may block again. It reports
// how many were dropped.
func forgetHandled(statePath string, rs []row, jobs []job, jobsRead bool) int {
	gone := func(st state) []string {
		var out []string
		for k, h := range st.Handled {
			if strings.HasPrefix(k, "job:") {
				// By the jobs as read, not by their rows: a job has no
				// row while a sandbox runs where it is.
				if jobsRead && !slices.ContainsFunc(jobs, func(j job) bool { return "job:"+j.ID == k }) {
					out = append(out, k)
				}
				continue
			}
			for _, r := range rs {
				if r.Kind == "github" || handledKey(r) != k || r.Declared == "" {
					continue
				}
				if moved := r.Declared == "working" || r.Declared == "waiting" || r.Declared == "done"; moved && r.DeclaredAt.After(time.UnixMilli(h.At)) {
					out = append(out, k)
				}
			}
		}
		return out
	}
	n := 0
	st, err := loadState(statePath)
	if err != nil || len(gone(st)) == 0 {
		return 0
	}
	_ = verifyLocked(statePath, func() error {
		st, err := loadState(statePath)
		if err != nil {
			return err
		}
		for _, k := range gone(st) {
			delete(st.Handled, k)
			n++
		}
		return st.save(statePath)
	})
	return n
}

// returned lists the rows that are in the Inbox although the user dealt
// with them and nothing new has happened since: by the rule above there
// are none, so each is a fault of ws. One showing a question of Claude's
// own is the exception, and is not listed.
func returned(rs []row, st state) []auditFinding {
	var out []auditFinding
	for _, r := range rs {
		h, ok := st.Handled[handledKey(r)]
		if !ok || handledKey(r) == "" || !needsUser(r.Level) || r.Parent != "" || r.Raised || r.State == "waiting" || r.Stage == "Claude has a question" || r.Cause.Key == "" || h.isNew(r.Cause) {
			continue
		}
		out = append(out, auditFinding{Row: r.Name(), Step: "-", Why: "it is back with nothing new since you dealt with it " + ago(time.Since(time.UnixMilli(h.At))) + " ago"})
	}
	return out
}

// dealtToday counts the rows the user dealt with since midnight that are
// still out of the Inbox for it.
func dealtToday(rs []row, now time.Time) int {
	y, m, d := now.Date()
	from := time.Date(y, m, d, 0, 0, 0, 0, now.Location())
	n := 0
	for _, r := range rs {
		if r.Parent == "" && !r.HandledAt.Before(from) {
			n++
		}
	}
	return n
}

// stepLeftEnv names the file in which ws post and ws push, run for a
// row's step (ws do), say that the step did not go through: something
// failed, or part of it is still to do. Its row is then not dealt with.
const stepLeftEnv = "WS_STEP_LEFT"

// postFromEnv names the workspace whose row ws post was asked from (ws
// do): its drafts are looked for first.
const postFromEnv = "WS_POST_FROM"

// stepLeft says so, when asked to.
func stepLeft(why string) {
	if f := os.Getenv(stepLeftEnv); f != "" {
		_ = os.WriteFile(f, []byte(why+"\n"), 0o600)
	}
}

// unstaged is a pull request row's cause without what is staged for it.
func unstaged(key string) string {
	k, _, _ := strings.Cut(key, "|staged ")
	return k
}

// seenAt is when what a pull request's row is listed for happened, as
// far as ws saw it happen: its checks turning, its newest commit
// arriving. Since alone is the commit's own date, which is before both.
func (r row) seenAt() time.Time {
	if r.SeenAt.After(r.Since) {
		return r.SeenAt
	}
	return r.Since
}

// loadStateOr is the state, empty when it cannot be read.
func loadStateOr(statePath string) state {
	st, _ := loadState(statePath)
	return st
}
