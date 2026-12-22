package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// look classifies copies of the rows as the list does,
// and gives each by the name it is recorded under.
func look(rs []row, st state, now time.Time) map[string]row {
	st.wakes = true
	out := make([]row, len(rs))
	copy(out, rs)
	for i := range out {
		out[i].Cause = causeOf(out[i], "")
	}
	classify(out, st, now)
	by := map[string]row{}
	for _, r := range out {
		by[handledKey(r)] = r
	}
	return by
}

// The rule of the Inbox, for every kind of row: once its step was carried
// out the row is gone, it stays gone while nothing changes, also when the
// same is only said again, and it is back when something new happens.
func TestHandledRowsLeaveAndReturn(t *testing.T) {
	now := time.Now()
	old := now.Add(-48 * time.Hour)
	for name, c := range map[string]struct {
		row   row
		again func(*row) // the same said again: not new
		news  func(*row) // something new
	}{
		"a review requested": {
			row:  row{Kind: "github", PR: "o/r#1", State: "review", Reason: "Review requested by @ann", Since: old},
			news: func(r *row) { r.Since = now.Add(time.Hour) },
		},
		"new commits to review again": {
			row:  row{Kind: "github", PR: "o/r#2", State: "re-review", Reason: "New commits since your review", Commits: true, Since: old},
			news: func(r *row) { r.Since = now.Add(time.Hour) },
		},
		"a reply on the user's own": {
			row:  row{Kind: "github", PR: "o/r#3", State: "reply", Reason: "@ann replied", Since: old},
			news: func(r *row) { r.Since, r.Reason = now.Add(time.Hour), "@ann requested changes" },
		},
		"CI failing with no session": {
			row:  row{Kind: "github", PR: "o/r#4", State: "ci-fail", Reason: "CI failing", Since: old},
			news: func(r *row) { r.Since = now.Add(time.Hour) },
		},
		"something to post": {
			row:   row{Kind: "session", Workspace: "post", State: "stopped", Eff: "review", Declared: "review", Do: "post", Line: "review staged", DeclaredAt: old},
			again: func(r *row) { r.DeclaredAt = now.Add(time.Hour) },
			news:  func(r *row) { r.DeclaredAt, r.Line = now.Add(time.Hour), "second round staged" },
		},
		"a question": {
			row:   row{Kind: "session", Workspace: "asks", Sandbox: "asks", State: "idle", Eff: "asking", Declared: "asking", Do: "decide", Line: "POST only or GET too?", DeclaredAt: old},
			again: func(r *row) { r.DeclaredAt = now.Add(time.Hour) },
			news:  func(r *row) { r.DeclaredAt, r.Line = now.Add(time.Hour), "and which port?" },
		},
		"something to push": {
			row:   row{Kind: "session", Workspace: "push", State: "stopped", Eff: "blocked", Declared: "blocked", Do: "push", Line: "fix ready", Push: []pushSpec{{Clone: "r", Remote: "origin", Branch: "b"}}, DeclaredAt: old},
			again: func(r *row) { r.DeclaredAt = now.Add(time.Hour) },
			news:  func(r *row) { r.DeclaredAt, r.Line = now.Add(time.Hour), "the review's fixes ready" },
		},
		"a session that said nothing": {
			row:  row{Kind: "session", Workspace: "silent", State: "stopped", Since: old},
			news: func(r *row) { r.Since = now.Add(time.Hour) },
		},
		"a blocked job": {
			row:  row{Kind: "job", JobID: "j1", Workspace: "/tmp/x", State: "blocked", Since: old},
			news: func(r *row) { r.JobID, r.Since = "j2", now.Add(time.Hour) },
		},
	} {
		key := handledKey(c.row)
		st := state{}
		before := look([]row{c.row}, st, now)[key]
		if !needsUser(before.Level) {
			t.Errorf("%s: not in the Inbox to begin with: %s", name, before.Level)
			continue
		}
		// Its step is carried out.
		st.Handled = map[string]handledAt{key: {At: now.UnixMilli(), Key: before.Cause.Key}}
		later := now.Add(2 * time.Hour)
		if r := look([]row{c.row}, st, later)[key]; needsUser(r.Level) || r.HandledAt.IsZero() {
			t.Errorf("%s: still in the Inbox after it was dealt with: %s", name, r.Level)
		}
		if c.again != nil {
			same := c.row
			c.again(&same)
			if r := look([]row{same}, st, later)[handledKey(same)]; needsUser(r.Level) {
				t.Errorf("%s: back for the same said again", name)
			}
		}
		fresh := c.row
		c.news(&fresh)
		if k := handledKey(fresh); k == key {
			if r := look([]row{fresh}, st, later)[k]; !needsUser(r.Level) || !r.Back {
				t.Errorf("%s: not back for something new: %s (%s)", name, r.Level, r.Note)
			}
		}
		if len(returned([]row{look([]row{c.row}, st, later)[key]}, st)) != 0 {
			t.Errorf("%s: listed as returned", name)
		}
	}
}

// A session showing a question of Claude's own stays, dealt with or not:
// it can do nothing until that is answered.
func TestHandledNotAQuestionOnScreen(t *testing.T) {
	now := time.Now()
	r := row{Kind: "session", Workspace: "menu", Sandbox: "menu", State: "waiting", Since: now.Add(-time.Hour)}
	st := state{Handled: map[string]handledAt{"menu": {At: now.UnixMilli(), Key: causeOf(r, "").Key}}}
	if got := look([]row{r}, st, now.Add(time.Minute))["menu"]; !needsUser(got.Level) {
		t.Errorf("a question on its screen: %s", got.Level)
	}
}

// What is not the user's to deal with never enters.
func TestNotTheUsersStaysOut(t *testing.T) {
	now := time.Now()
	old := now.Add(-48 * time.Hour)
	in := func(rs []row, st state, key string) bool {
		t.Helper()
		return needsUser(look(rs, st, now)[key].Level)
	}
	bot := row{Kind: "github", PR: "o/r#1", State: "review", Reason: "Review requested by @dependabot", Bot: true, Since: old}
	if in([]row{bot}, state{}, "o/r#1") {
		t.Error("a review a bot asked for")
	}
	// A reply after an approval, with no new commits and nothing staged.
	reply := row{Kind: "github", PR: "o/r#2", State: "re-review", Reason: "@ann replied since your review", Approved: true, Since: old}
	if in([]row{reply}, state{}, "o/r#2") {
		t.Error("a reply after an approval")
	}
	commits := reply
	commits.Commits, commits.Reason = true, "New commits since your review"
	changes := reply
	changes.Approved = false
	staged := reply
	staged.Staged = true
	for name, r := range map[string]row{"new commits": commits, "changes were requested": changes, "a review newly staged": staged} {
		if !in([]row{r}, state{}, "o/r#2") {
			t.Errorf("%s: left out", name)
		}
	}
	// The user's own pull request with CI failing, which a session has.
	ci := row{Kind: "github", PR: "o/r#3", State: "ci-fail", Reason: "CI failing", Workspace: "fix", Since: old}
	has := row{Kind: "session", Workspace: "fix", Sandbox: "fix", State: "busy", Eff: "working", Declared: "working"}
	if in([]row{ci, has}, state{}, "o/r#3") {
		t.Error("CI failing on a pull request a session has")
	}
	if !in([]row{ci}, state{}, "o/r#3") {
		t.Error("CI failing with no session: left out")
	}
	if !in([]row{ci, has}, state{NoWake: map[string]bool{"fix": true}}, "o/r#3") {
		t.Error("CI failing with a session that is told nothing: left out")
	}
	gone := has
	gone.Sandbox, gone.State = "", "stopped"
	if !in([]row{ci, gone}, state{}, "o/r#3") {
		t.Error("CI failing with a session ws cannot reach: left out")
	}
	// Its session has seen it since, and says there is nothing to do.
	rev := row{Kind: "github", PR: "o/r#10", State: "re-review", Reason: "@ann replied since your review", Workspace: "r-pr-10", Since: old}
	says := row{Kind: "session", Workspace: "r-pr-10", State: "stopped", Eff: "waiting", Declared: "waiting", Line: "approved; nothing to post", DeclaredAt: now.Add(-time.Hour)}
	if in([]row{rev, says}, state{}, "o/r#10") {
		t.Error("its session says there is nothing to do")
	}
	// Said before it happened: no word on it.
	says.DeclaredAt = old.Add(-time.Hour)
	if !in([]row{rev, says}, state{}, "o/r#10") {
		t.Error("its session's older word: left out")
	}
}

// A row whose step cannot be carried out from the row is kept out while
// its session is asked, is still found for the asking, and is shown when
// that did not help.
func TestUnclearKeptOut(t *testing.T) {
	now := time.Now()
	root := t.TempDir()
	st := state{Idled: map[string]idled{"silent": {}}, wakes: true}
	mk := func(since time.Time) []row {
		rs := []row{{Kind: "session", Workspace: "silent", State: "stopped", Since: since}}
		rs[0].Cause = causeOf(rs[0], root)
		classify(rs, state{}, now)
		return rs
	}
	rs := mk(now.Add(-10 * time.Minute))
	if !hideUnclear(rs, root, st, now) || needsUser(rs[0].Level) || rs[0].Unclear == "" {
		t.Fatalf("just ended: %s (%q)", rs[0].Level, rs[0].Unclear)
	}
	found, turns := auditRows(rs, root)
	if len(found) != 1 || !found[0].Held || turns != 0 {
		t.Errorf("for the asking: %+v, %d", found, turns)
	}
	if got := auditToTell(rs, root, st, nil, &prWatch{}, now); len(got) != 1 {
		t.Errorf("not asked: %+v", got)
	}
	// One nobody can ask is shown: stopped for good, told nothing, or
	// with sessions told nothing at all.
	for name, no := range map[string]state{"not reachable": {wakes: true}, "told nothing": {wakes: true, Idled: st.Idled, NoWake: map[string]bool{"silent": true}}, "nobody is told": {Idled: st.Idled}, "stopped by ws stop": {wakes: true, Idled: st.Idled, Paused: 1}} {
		if rs := mk(now.Add(-10 * time.Minute)); hideUnclear(rs, root, no, now) || !needsUser(rs[0].Level) {
			t.Errorf("%s: kept out", name)
		}
	}
	rs = mk(now.Add(-2 * time.Hour))
	if hideUnclear(rs, root, st, now) || !needsUser(rs[0].Level) {
		t.Errorf("still at fault after the asking: %s", rs[0].Level)
	}
}

// The rows dealt with by one step: the pull request and the session that
// reviews it are one piece of work; a project listed for its pull
// requests is dealt with one pull request at a time.
func TestHandledWith(t *testing.T) {
	now := time.Now()
	rs := []row{
		{Kind: "github", PR: "o/r#10", State: "review", Workspace: "r-pr-10", Since: now, Staged: true},
		{Kind: "session", Workspace: "r-pr-10", State: "stopped", Eff: "review", Declared: "review", Do: "post", Line: "staged", DeclaredAt: now},
		{Kind: "workspace", Workspace: "proj", Project: "proj", State: "-"},
		{Kind: "github", PR: "o/r#20", State: "review", Workspace: "proj", Project: "proj", Since: now},
		{Kind: "github", PR: "o/r#21", State: "review", Workspace: "proj", Project: "proj", Since: now},
	}
	classify(rs, state{}, now)
	names := func(with []row) string {
		var out []string
		for _, r := range with {
			out = append(out, handledKey(r))
		}
		return strings.Join(out, " ")
	}
	pr, _ := find(rs, "o/r#10")
	if got := names(handledWith(rs, pr, "o/r#10")); got != "o/r#10 r-pr-10" {
		t.Errorf("a pull request under review: %q", got)
	}
	proj, _ := find(rs, "proj")
	if !proj.Raised {
		t.Fatalf("the project is not listed for its pull requests: %+v", proj.Level)
	}
	if got := names(handledWith(rs, proj, "o/r#21")); got != "o/r#21" {
		t.Errorf("a project's pull request: %q", got)
	}

	// Recorded, with the last for undo.
	path := filepath.Join(t.TempDir(), ".ws", "state.json")
	if err := markHandled(path, now, nil, handledWith(rs, pr, "o/r#10")...); err != nil {
		t.Fatal(err)
	}
	st, _ := loadState(path)
	if len(st.Handled) != 2 || len(st.LastHandled) != 2 || st.Handled["o/r#10"].At != now.UnixMilli() {
		t.Errorf("recorded: %+v, last %v", st.Handled, st.LastHandled)
	}
}

// A review staged before the user reviewed the pull request themselves is
// no cause to post anything: with their approval and only a reply since,
// its row is not in the Inbox.
func TestStaleStagedIsNoCause(t *testing.T) {
	now := time.Now()
	home := t.TempDir()
	root := filepath.Join(home, "sandbox", "workspace")
	dir := filepath.Join(root, "r-pr-10")
	if err := os.MkdirAll(filepath.Join(dir, "pr10-review"), 0o755); err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(dir, "pr10-review", "body.md")
	_ = os.WriteFile(f, []byte("a comment\n"), 0o644)
	stagedOn := now.Add(-96 * time.Hour)
	_ = os.Chtimes(f, stagedOn, stagedOn)
	gh := ghCache{Fetched: now, Items: []ghItem{{PR: "o/r#10", URL: "https://github.com/o/r/pull/10", State: "re-review", Reason: "@ann replied since your review", Since: now.Add(-48 * time.Hour), Approved: true, MineAt: now.Add(-72 * time.Hour), SettledAt: now.Add(-72 * time.Hour)}}}
	get := func() row {
		t.Helper()
		for _, r := range rows(root, loadProjects(root), nil, nil, nil, gh, state{}, now) {
			if r.Kind == "github" {
				return r
			}
		}
		t.Fatal("no row")
		return row{}
	}
	t.Setenv("WS_CONFIG", filepath.Join(t.TempDir(), "none.json"))
	if r := get(); needsUser(r.Level) || r.Staged {
		t.Errorf("staged before their review: %s, staged %v (%s)", r.Level, r.Staged, r.Note)
	}
	// Staged after their review: that is news.
	fresh := now.Add(-time.Hour)
	_ = os.Chtimes(f, fresh, fresh)
	staged, stamps = memo[bool]{}, memo[stagedMark]{}
	if r := get(); !needsUser(r.Level) || !r.Staged {
		t.Errorf("staged after their review: %s, staged %v (%s)", r.Level, r.Staged, r.Note)
	}
}

// What is new is told by what it is, not by its date: commits made before
// the user dealt with the row, and pushed after, are new.
func TestNewByKeyNotByDate(t *testing.T) {
	now := time.Now()
	r := row{Kind: "github", PR: "o/r#2", State: "re-review", Reason: "@ann replied since your review", Since: now.Add(-3 * time.Hour)}
	st := state{Handled: map[string]handledAt{"o/r#2": {At: now.UnixMilli(), Key: causeOf(r, "").Key}}}
	r.Reason, r.Commits, r.Since = "New commits since your review", true, now.Add(-time.Hour) // committed earlier, pushed later
	if got := look([]row{r}, st, now.Add(time.Minute))["o/r#2"]; !needsUser(got.Level) || !got.Back {
		t.Errorf("commits dated before the handling: %s", got.Level)
	}
}

// A push announced in the same words as the last is told from it by its
// brief; and a session that has said it is working or waiting since has
// moved on, so that what it asks next is new even in the same words.
func TestSameWordsSecondRound(t *testing.T) {
	now := time.Now()
	root := t.TempDir()
	dir := filepath.Join(root, "fix")
	_ = os.MkdirAll(dir, 0o755)
	_ = os.WriteFile(filepath.Join(dir, "brief-fix.md"), []byte("## What changed\nround one\n"), 0o644)
	push := row{Kind: "session", Workspace: "fix", State: "stopped", Eff: "blocked", Declared: "blocked", Do: "push", Line: "fix ready", Brief: "brief-fix.md", Push: []pushSpec{{Clone: "r", Remote: "origin", Branch: "b"}}, DeclaredAt: now.Add(-time.Hour)}
	first := causeOf(push, root)
	_ = os.WriteFile(filepath.Join(dir, "brief-fix.md"), []byte("## What changed\nround two\n"), 0o644)
	if second := causeOf(push, root); second.Key == first.Key {
		t.Error("a push with another brief has the same cause")
	}

	// Ready to merge, dealt with; then waiting on CI; then ready again.
	path := filepath.Join(t.TempDir(), ".ws", "state.json")
	merge := row{Kind: "session", Workspace: "pr", State: "stopped", Eff: "blocked", Declared: "blocked", Do: "merge", Line: "ready to merge", SaidPR: "o/r#5", DeclaredAt: now.Add(-time.Hour)}
	merge.Cause = causeOf(merge, root)
	if err := markHandled(path, now, nil, merge); err != nil {
		t.Fatal(err)
	}
	if n := forgetHandled(path, []row{merge}, nil, true); n != 0 {
		t.Fatalf("forgotten with nothing said since: %d", n)
	}
	moved := merge
	moved.Eff, moved.Declared, moved.Line, moved.DeclaredAt = "waiting", "waiting", "CI", now.Add(time.Hour)
	if n := forgetHandled(path, []row{moved}, nil, true); n != 1 {
		t.Fatalf("not forgotten once it moved on: %d", n)
	}
	st, _ := loadState(path)
	merge.DeclaredAt = now.Add(2 * time.Hour)
	if got := look([]row{merge}, st, now.Add(3*time.Hour))["pr"]; !needsUser(got.Level) {
		t.Errorf("ready to merge again, in the same words: %s", got.Level)
	}

	// A job blocked no more is forgotten, so that it shows when it
	// blocks again.
	blocked := row{Kind: "job", JobID: "j1", Workspace: "/tmp/x", State: "blocked", Since: now}
	blocked.Cause = causeOf(blocked, "")
	_ = markHandled(path, now, nil, blocked)
	if n := forgetHandled(path, nil, []job{{ID: "j1"}}, true); n != 0 {
		t.Errorf("a job still blocked: forgotten")
	}
	if n := forgetHandled(path, nil, nil, false); n != 0 {
		t.Errorf("jobs not read: %d forgotten", n)
	}
	if n := forgetHandled(path, nil, []job{}, true); n != 1 {
		t.Errorf("a job blocked no more: %d forgotten", n)
	}
}

// A session that asks something by its status brings its pull request's
// row back, though that was dealt with and nothing changed on GitHub; and
// what a project's manager asked is not dealt with by one of its pull
// requests' rows.
func TestSessionBringsItsPullRequestBack(t *testing.T) {
	now := time.Now()
	pr := row{Kind: "github", PR: "o/r#10", State: "review", Reason: "Review requested by @ann", Workspace: "r-pr-10", Since: now.Add(-48 * time.Hour)}
	sess := row{Kind: "session", Workspace: "r-pr-10", Sandbox: "r-pr-10", State: "idle", Since: now.Add(-time.Hour)}
	st := state{Handled: map[string]handledAt{"o/r#10": {At: now.UnixMilli(), Key: causeOf(pr, "").Key}, "r-pr-10": {At: now.UnixMilli(), Key: causeOf(sess, "").Key}}}
	if got := look([]row{pr, sess}, st, now)["o/r#10"]; needsUser(got.Level) {
		t.Fatalf("dealt with: %s", got.Level)
	}
	sess.Eff, sess.Declared, sess.Line, sess.DeclaredAt = "asking", "asking", "review the generated files too?", now.Add(time.Hour)
	rs := []row{pr, sess}
	for i := range rs {
		rs[i].Cause = causeOf(rs[i], "")
	}
	classify(rs, st, now.Add(2*time.Hour))
	lead, _ := find(rs, "o/r#10")
	if !needsUser(lead.Level) || !lead.Back || stepOf(lead, kidsOf(rs, lead), "") != "decide" {
		t.Errorf("its session asks: %s, back %v, step %s", lead.Level, lead.Back, stepOf(lead, kidsOf(rs, lead), ""))
	}

	// A project with a question of its own, and a pull request under it.
	rows := []row{
		{Kind: "workspace", Workspace: "proj", Project: "proj", State: "stopped", Eff: "blocked", Declared: "blocked", Do: "decide", Line: "merge #20 before the release?", DeclaredAt: now},
		{Kind: "github", PR: "o/r#20", State: "review", Workspace: "proj", Project: "proj", Since: now},
	}
	classify(rows, state{}, now)
	kid, _ := find(rows, "github:o/r#20")
	names := ""
	for _, r := range handledWith(rows, kid, "o/r#20") {
		names += handledKey(r) + " "
	}
	if names != "o/r#20 " {
		t.Errorf("dealt with by a project's pull request: %q", names)
	}
}

// A question looked at and left is not dealt with: the panel says so.
func TestQuestionLeftUnanswered(t *testing.T) {
	root := t.TempDir()
	asks := row{Kind: "session", Workspace: "design", Sandbox: "design", Eff: "asking", Do: "decide", Line: "rename the field?"}
	for name, typed := range map[string]string{"back to the list": "\n", "not sent": "yes\nn\n"} {
		var out strings.Builder
		if got := showStep(&out, bufio.NewReader(strings.NewReader(typed)), root, asks, "decide", nil, func(string) error { return nil }); got != panelLeft {
			t.Errorf("%s: %v", name, got)
		}
	}
}

// A session that says merge for the user's own pull request, which is not
// approved yet, waits on the reviewer: it is not the user's turn.
func TestMergeWaitsOnApproval(t *testing.T) {
	now := time.Now()
	root := filepath.Join(t.TempDir(), "sandbox", "workspace")
	t.Setenv("WS_CONFIG", filepath.Join(t.TempDir(), "none.json"))
	dir := filepath.Join(root, "fix")
	_ = os.MkdirAll(dir, 0o755)
	d := declared{State: "blocked", Line: "ready to merge once ann approves", Do: "merge", PR: "o/r#5", TurnAt: now.Add(-time.Hour).UnixMilli(), At: now.Add(-time.Hour).UnixMilli()}
	if err := d.save(dir); err != nil {
		t.Fatal(err)
	}
	level := func(review string) row {
		t.Helper()
		gh := ghCache{Fetched: now, Mine: []myPR{{PR: "o/r#5", State: "OPEN", Review: review}}}
		for _, r := range rows(root, loadProjects(root), nil, nil, nil, gh, state{}, now) {
			if r.Workspace == "fix" && r.Kind != "github" {
				return r
			}
		}
		t.Fatal("no row")
		return row{}
	}
	if r := level("REVIEW_REQUIRED"); needsUser(r.Level) || r.Level != waiting {
		t.Errorf("not approved yet: %s (%s)", r.Level, r.Note)
	}
	if r := level("APPROVED"); !needsUser(r.Level) {
		t.Errorf("approved: %s (%s)", r.Level, r.Note)
	}
}

// A session that says it waits on CI when the checks already stood as
// they do now knew of them; checks that changed since are news, also when
// they pass again on work that had passed before.
func TestCIKnown(t *testing.T) {
	now := time.Now()
	root := filepath.Join(t.TempDir(), "sandbox", "workspace")
	_ = os.MkdirAll(root, 0o755)
	save := func(checksAt time.Time) {
		t.Helper()
		prw := prWatch{Pulses: map[string]prPulse{"o/r#5": {Checks: "FAILURE", ChecksAt: checksAt.UnixMilli()}}}
		if err := prw.save(root); err != nil {
			t.Fatal(err)
		}
	}
	d := declared{State: "waiting", On: "ci", PR: "o/r#5", At: now.Add(-time.Hour).UnixMilli()}
	save(now.Add(-2 * time.Hour))
	if !ciKnown(root, d) {
		t.Error("failing before it said so: not known")
	}
	save(now.Add(-time.Minute))
	if ciKnown(root, d) {
		t.Error("changed since it said so: known")
	}
	// When checks, and the newest commit, were first seen is kept from
	// read to read, and starts again with a new commit.
	old := map[string]prPulse{"o/r#5": {Head: "a", Checks: "FAILURE", ChecksAt: 5, HeadAt: 4}}
	fresh := map[string]prPulse{"o/r#5": {Head: "a", Checks: "FAILURE"}, "o/r#6": {Head: "x", Checks: "SUCCESS"}}
	carryGreen(old, fresh, now)
	if p := fresh["o/r#5"]; p.ChecksAt != 5 || p.HeadAt != 4 {
		t.Errorf("unchanged: %+v", p)
	}
	if p := fresh["o/r#6"]; p.ChecksAt != now.UnixMilli() || p.HeadAt != now.UnixMilli() {
		t.Errorf("new to ws: %+v", p)
	}
	fresh = map[string]prPulse{"o/r#5": {Head: "b", Checks: "FAILURE"}}
	carryGreen(old, fresh, now)
	if p := fresh["o/r#5"]; p.ChecksAt != now.UnixMilli() || p.HeadAt != now.UnixMilli() {
		t.Errorf("a new commit: %+v", p)
	}
	// A job of the control session's is answered there.
	home, _ := os.UserHomeDir()
	if got := doCommand("look", row{Kind: "job", State: "blocked", Workspace: controlDir(home)}, nil); len(got) != 1 || got[0] != "control" {
		t.Errorf("a job of the control session: %v", got)
	}
}

// A push with nothing named to push is no step: the row is at fault, by
// what its session said, and Enter has ws ask the session by itself.
// Asked, the row is out of the Inbox until it answers, or for an hour.
func TestAskedByItself(t *testing.T) {
	now := time.Now()
	root := t.TempDir()
	path := filepath.Join(t.TempDir(), ".ws", "state.json")
	mk := func(do string) []row {
		rs := []row{{Kind: "session", Workspace: "fix", Sandbox: "fix", State: "idle", Eff: "review", Declared: "review", Do: do, Line: "fix staged", DeclaredAt: now.Add(-5 * time.Hour), Since: now.Add(-5 * time.Hour)}}
		rs[0].Cause = causeOf(rs[0], root)
		classify(rs, state{}, now)
		return rs
	}
	for do, why := range map[string]string{"push": "it says push and names nothing to push", "post": "it says post and nothing is staged to post"} {
		rs := mk(do)
		if got := stepOf(rs[0], nil, root); got != "look" {
			t.Errorf("%s with nothing for it: step %s", do, got)
		}
		f, ok := faultOf(rs, rs[0], root, state{}, now)
		if !ok || f.Why != why {
			t.Errorf("%s: fault %+v, %v", do, f, ok)
		}
	}
	named := mk("push")
	named[0].Push = []pushSpec{{Clone: "r", Remote: "fork", Branch: "b"}}
	if got := stepOf(named[0], nil, root); got != "push" {
		t.Errorf("a push that names its clone: step %s", got)
	}
	if _, ok := faultOf(named, named[0], root, state{}, now); ok {
		t.Error("a push that names its clone is at fault")
	}
	// One open in a window is not typed into.
	open := mk("push")
	open[0].Attached = true
	if _, ok := faultOf(open, open[0], root, state{}, now); ok {
		t.Error("asked though it is open in a window")
	}

	rs := mk("push")
	f, _ := faultOf(rs, rs[0], root, state{}, now)
	var told []string
	if err := askAgain(path, "fix", f, now, func(text string) error { told = append(told, text); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(told) != 1 || !strings.Contains(told[0], "names nothing to push") || !strings.Contains(told[0], "--push clone=") {
		t.Fatalf("told: %q", told)
	}
	st, _ := loadState(path)
	// Its status is hours old, and nobody is told things by the watcher:
	// it is out all the same, for having been asked.
	if !hideUnclear(rs, root, st, now.Add(time.Minute)) || needsUser(rs[0].Level) {
		t.Errorf("asked a minute ago: %s", rs[0].Level)
	}
	if got := auditToTell(mk("push"), root, state{Asked: st.Asked, Idled: map[string]idled{"fix": {}}, wakes: true}, nil, &prWatch{}, now.Add(time.Minute)); len(got) != 0 {
		t.Errorf("asked twice: %+v", got)
	}
	rs = mk("push")
	if hideUnclear(rs, root, st, now.Add(2*time.Hour)) || !needsUser(rs[0].Level) {
		t.Errorf("no answer in two hours: %s", rs[0].Level)
	}
	// A session that could not be told leaves nothing noted.
	other := filepath.Join(t.TempDir(), ".ws", "state.json")
	if err := askAgain(other, "fix", f, now, func(string) error { return os.ErrNotExist }); err == nil {
		t.Error("no error for a session that was not told")
	}
	if st, _ := loadState(other); len(st.Asked) != 0 {
		t.Errorf("noted though not told: %+v", st.Asked)
	}
}

// What a workspace has left to post, by pull request, in the order it is
// drafted in: what ws push goes on to once all is pushed.
func TestLeftToPost(t *testing.T) {
	root := filepath.Join(t.TempDir(), "sandbox", "workspace")
	dir := filepath.Join(root, "fix")
	_ = os.MkdirAll(dir, 0o755)
	if got := leftToPost(dir); len(got) != 0 {
		t.Fatalf("nothing drafted: %v", got)
	}
	text := "https://github.com/o/r/pull/7#discussion_r11\nrenamed\n\nhttps://github.com/o/r/pull/7\nplease look again\n\nhttps://github.com/o/s/pull/9#discussion_r12\ndone\n"
	if err := os.WriteFile(filepath.Join(dir, "replies-r-7.md"), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	got := leftToPost(dir)
	if len(got) != 2 || got[0] != "o/r#7" || got[1] != "o/s#9" {
		t.Fatalf("drafted for two: %v", got)
	}
	// One posted is not gone through again.
	ds, _ := pendingDrafts(dir, "o/s#9")
	if err := markPosted(dir, ds...); err != nil {
		t.Fatal(err)
	}
	if got := leftToPost(dir); len(got) != 1 || got[0] != "o/r#7" {
		t.Errorf("after one was posted: %v", got)
	}
}

// Replies for a pull request are found in whichever workspace drafted
// them: a project's task writes them in its own, and its manager's row
// names the pull request.
func TestToPostLooksEverywhere(t *testing.T) {
	root := filepath.Join(t.TempDir(), "sandbox", "workspace")
	for _, n := range []string{"proj", "task-fix", "other"} {
		_ = os.MkdirAll(filepath.Join(root, n), 0o755)
	}
	if err := os.WriteFile(filepath.Join(root, "task-fix", "replies-r-7.md"), []byte("https://github.com/o/r/pull/7#discussion_r11\nrenamed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A staged review elsewhere, of that number in some repository, is
	// not taken for this pull request's.
	_ = os.MkdirAll(filepath.Join(root, "other", "pr7-review"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "other", "pr7-review", "body.md"), []byte("ok\n"), 0o644)
	name, dir, ds, _, _, staged := toPost(root, "o/r#7", []string{"proj"})
	if name != "task-fix" || dir != filepath.Join(root, "task-fix") || len(ds) != 1 || staged {
		t.Errorf("found in %q (%d drafts, staged %v)", name, len(ds), staged)
	}
	if name, _, ds, _, _, _ := toPost(root, "o/r#8", []string{"proj"}); name != "proj" || len(ds) != 0 {
		t.Errorf("nothing anywhere: %q, %d", name, len(ds))
	}
}

// What the first review of the Inbox found, each with its case.
func TestReviewedInboxRules(t *testing.T) {
	now := time.Now()
	names := func(with []row) string {
		var out []string
		for _, r := range with {
			out = append(out, handledKey(r))
		}
		slices.Sort(out)
		return strings.Join(out, " ")
	}
	// A project's own step deals with the project alone, not with the
	// pull requests under it; a task's step deals with the pull request
	// it reviews, though that is listed under the project.
	rs := []row{
		{Kind: "workspace", Workspace: "proj", Project: "proj", State: "stopped", Eff: "review", Declared: "review", Do: "read", Line: "the plan", NextStep: "plan.md", DeclaredAt: now},
		{Kind: "github", PR: "o/r#20", State: "review", Reason: "Review requested by @ann", Workspace: "proj", Project: "proj", Since: now},
		{Kind: "github", PR: "o/r#10", State: "review", Reason: "Review requested by @ann", Workspace: "proj", Project: "proj", Since: now},
		{Kind: "session", Workspace: "r-pr-10", Sandbox: "r-pr-10", State: "idle", Eff: "review", Declared: "review", Do: "read", Line: "notes", TaskOf: "proj", DeclaredAt: now},
	}
	classify(rs, state{}, now)
	proj, _ := find(rs, "proj")
	if got := names(handledWith(rs, proj, "")); got != "proj" {
		t.Errorf("a project's own step: %q", got)
	}
	task, _ := find(rs, "r-pr-10")
	if got := names(handledWith(rs, task, "")); got != "o/r#10 r-pr-10" {
		t.Errorf("a task's step: %q", got)
	}

	// A session's word wins over what GitHub shows only when it was said
	// after ws saw that happen: a commit is dated before it is pushed.
	pr := row{Kind: "github", PR: "o/r#5", State: "re-review", Reason: "New commits since your review", Commits: true, Since: now.Add(-3 * time.Hour), SeenAt: now.Add(-time.Hour)}
	sess := row{Kind: "session", Workspace: "fix", Sandbox: "fix", State: "idle", Eff: "waiting", Declared: "waiting", Line: "on its reviewer", SaidPR: "o/r#5", DeclaredAt: now.Add(-2 * time.Hour)}
	if got := look([]row{pr, sess}, state{}, now)["o/r#5"]; !needsUser(got.Level) {
		t.Errorf("pushed after its session spoke: %s (%s)", got.Level, got.Note)
	}
	sess.DeclaredAt = now.Add(-30 * time.Minute)
	if got := look([]row{pr, sess}, state{}, now)["o/r#5"]; needsUser(got.Level) {
		t.Errorf("its session spoke after the push: %s", got.Level)
	}

	// A row is kept out as "its session is asked" only when it is: not
	// when the watcher asked about another fault within the day.
	f := auditFinding{Row: "fix", Why: "it names no step"}
	at := row{Workspace: "fix", DeclaredAt: now}
	if !willAsk(nil, f, at, now) || !willAsk(map[string]auditTold{"fix": {Key: auditKey(f, at), At: now.UnixMilli()}}, f, at, now) {
		t.Error("not asked yet, or asked about this: not held")
	}
	if willAsk(map[string]auditTold{"fix": {Key: "another @x", At: now.Add(-time.Hour).UnixMilli()}}, f, at, now) {
		t.Error("asked about another fault an hour ago: held")
	}
	if !willAsk(map[string]auditTold{"fix": {Key: "another @x", At: now.Add(-25 * time.Hour).UnixMilli()}}, f, at, now) {
		t.Error("asked about another fault yesterday: not held")
	}

	// Enter asks a faulty row's session once: back still at fault, it is
	// opened. A blocked job and a row that leads others are never asked.
	root := t.TempDir()
	bad := []row{{Kind: "session", Workspace: "fix", Sandbox: "fix", State: "idle", Eff: "review", Declared: "review", Do: "push", Line: "fix staged", DeclaredAt: now, Since: now}}
	bad[0].Cause = causeOf(bad[0], root)
	classify(bad, state{}, now)
	if _, ok := faultOf(bad, bad[0], root, state{}, now); !ok {
		t.Fatal("a push that names nothing is not asked about")
	}
	if _, ok := faultOf(bad, bad[0], root, state{Asked: map[string]int64{"fix": now.Add(-2 * time.Hour).UnixMilli()}}, now); ok {
		t.Error("asked again two hours after the first asking")
	}
	lead := bad[0]
	lead.Lead = true
	if _, ok := faultOf([]row{lead}, lead, root, state{}, now); ok {
		t.Error("a row that leads others is asked")
	}
	if _, ok := faultOf(bad, row{Kind: "job", Workspace: "fix", State: "blocked"}, root, state{}, now); ok {
		t.Error("a blocked job is asked")
	}
}

// Ctrl+\ at a terminal does not end ws: the key leaves a session, and is
// pressed outside one too.
func TestQuitKeyOff(t *testing.T) {
	if os.Getenv("WS_TEST_QUIT") == "1" {
		quitKeyOff(true)
		_ = syscall.Kill(os.Getpid(), syscall.SIGQUIT)
		time.Sleep(200 * time.Millisecond)
		fmt.Println("still here")
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestQuitKeyOff$")
	cmd.Env = append(os.Environ(), "WS_TEST_QUIT=1")
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "still here") || strings.Contains(string(out), "goroutine ") {
		t.Errorf("SIGQUIT ended it: %v\n%s", err, one(string(out), 300))
	}
	// And what it starts is not ended by the key either.
	cmd = exec.Command(os.Args[0], "-test.run=^TestQuitKeyOffChild$")
	cmd.Env = append(os.Environ(), "WS_TEST_QUIT=2")
	if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "child done") {
		t.Errorf("a child was ended: %v\n%s", err, one(string(out), 300))
	}
}

func TestQuitKeyOffChild(t *testing.T) {
	if os.Getenv("WS_TEST_QUIT") != "2" {
		return
	}
	quitKeyOff(true)
	out, err := exec.Command("sh", "-c", "kill -QUIT $$; echo child done").CombinedOutput()
	fmt.Println(string(out), err)
}

// What the third review found.
func TestReviewedAgain(t *testing.T) {
	now := time.Now()
	// A merge of the base branch moves the head, not the work: the time
	// its newest commits were seen stays. New work moves it. A "not
	// known" written as 1 is not carried on.
	old := map[string]prPulse{
		"o/r#5": {Head: "a", Work: "w1", Checks: "SUCCESS", HeadAt: 100, ChecksAt: 1},
		"o/r#6": {Head: "a", Work: "w1", Checks: "SUCCESS", HeadAt: 100, ChecksAt: 200},
	}
	fresh := map[string]prPulse{
		"o/r#5": {Head: "b", Work: "w1", Checks: "SUCCESS"},
		"o/r#6": {Head: "c", Work: "w2", Checks: "SUCCESS"},
	}
	carryGreen(old, fresh, now)
	if fresh["o/r#5"].HeadAt != 100 {
		t.Errorf("a merge of the base branch moved HeadAt: %d", fresh["o/r#5"].HeadAt)
	}
	if fresh["o/r#6"].HeadAt != now.UnixMilli() {
		t.Errorf("new work did not move HeadAt: %d", fresh["o/r#6"].HeadAt)
	}
	same := map[string]prPulse{"o/r#5": {Head: "a", Work: "w1", Checks: "SUCCESS"}}
	carryGreen(old, same, now)
	if same["o/r#5"].ChecksAt != now.UnixMilli() {
		t.Errorf("the old mark for not known was carried on: %d", same["o/r#5"].ChecksAt)
	}

	// A project's own merge step deals with the pull request it merged,
	// not with the others under it.
	proj := row{Kind: "session", Workspace: "proj", Project: "proj", Sandbox: "proj"}
	rs := []row{proj,
		{Kind: "github", PR: "o/r#20", Parent: "proj"},
		{Kind: "github", PR: "o/r#21", Parent: "proj"},
	}
	var got []string
	for _, r := range handledWith(rs, proj, "o/r#20") {
		got = append(got, r.Name())
	}
	slices.Sort(got)
	if strings.Join(got, " ") != "o/r#20 proj" {
		t.Errorf("a project's merge step: %v", got)
	}

	// Another workspace's notes that name the pull request are not its
	// replies: only a file of replies is taken from elsewhere.
	root := t.TempDir()
	for name, text := range map[string]string{
		"aaa-notes/HANDOVER.md":   "# notes\n\n- see\n\nhttps://github.com/o/r/pull/7\nwatch this one\n",
		"task-fix/replies-r-7.md": "https://github.com/o/r/pull/7\nDone as asked.\n",
	} {
		_ = os.MkdirAll(filepath.Dir(filepath.Join(root, name)), 0o755)
		_ = os.WriteFile(filepath.Join(root, name), []byte(text), 0o644)
	}
	_ = os.MkdirAll(filepath.Join(root, "proj"), 0o755)
	if name, _, ds, _, _, _ := toPost(root, "o/r#7", []string{"proj"}); name != "task-fix" || len(ds) != 1 || !strings.Contains(ds[0].Body, "Done as asked") {
		t.Errorf("replies taken from %q: %+v", name, ds)
	}

	// A status that only speaks of a gh command is not one that hands it over.
	for _, s := range []string{"its description was updated by you with gh pr edit", "review staged (not posted with gh pr review): P posts it"} {
		if ghByHand.MatchString(s) {
			t.Errorf("%q is taken as a command handed over", s)
		}
	}

	// A pull request back for its own news, over a session that ended a
	// turn without a word: the step stays the pull request's.
	if s := backStep([]row{{Kind: "session", Workspace: "w", Level: turn}}, ""); s != "" {
		t.Errorf("a silent session's step taken for its pull request: %q", s)
	}
	if s := backStep([]row{{Kind: "session", Workspace: "w", Level: act, Eff: "asking", Declared: "asking"}}, ""); s != "decide" {
		t.Errorf("an asking session under its pull request: %q", s)
	}
}

// The ci step is carried out from what GitHub says of the pull request:
// failed runs are run again, runs that wait are approved on a yes.
func TestCIStep(t *testing.T) {
	real := ciAPI
	defer func() { ciAPI = real }()
	var posts []string
	runs := ""
	state := "open"
	ciAPI = func(out any, args ...string) error {
		path := args[len(args)-1]
		switch {
		case args[0] == "-X":
			posts = append(posts, path)
			if strings.Contains(path, "/runs/13/") {
				return fmt.Errorf("gh api %s: HTTP 403", path)
			}
			return nil
		case strings.Contains(path, "/pulls/"):
			return json.Unmarshal([]byte(`{"state":"`+state+`","user":{"login":"someone"},"head":{"sha":"`+strings.Repeat("a", 40)+`"}}`), out)
		case strings.Contains(path, "/actions/runs?head_sha="+strings.Repeat("a", 40)):
			return json.Unmarshal([]byte(`{"workflow_runs":[`+runs+`]}`), out)
		}
		return fmt.Errorf("unexpected: %v", args)
	}
	run := func(answer string) (note string, left bool, said string) {
		posts = nil
		var out strings.Builder
		note, left, err := ciStep(&out, func(string) string { return answer }, "o/r#7")
		if err != nil {
			t.Fatal(err)
		}
		return note, left, out.String()
	}
	// Failed runs: their failed jobs are run again with nothing asked.
	// One that passed, one that runs, and a cancelled one that a later
	// run of the same workflow took over are left alone.
	// Nor is a failed run of a workflow that has since passed, or a
	// failed run for a push or a release at the same commit.
	runs = `{"id":11,"workflow_id":1,"event":"pull_request","name":"build","status":"completed","conclusion":"failure","run_attempt":2},
		{"id":12,"workflow_id":2,"event":"pull_request","name":"lint","status":"completed","conclusion":"success"},
		{"id":14,"workflow_id":3,"event":"pull_request","name":"e2e","status":"completed","conclusion":"cancelled"},
		{"id":15,"workflow_id":3,"event":"pull_request","name":"e2e","status":"in_progress"},
		{"id":16,"workflow_id":4,"event":"pull_request_target","name":"docs","status":"completed","conclusion":"timed_out"},
		{"id":17,"workflow_id":5,"event":"pull_request","name":"labels","status":"completed","conclusion":"failure"},
		{"id":18,"workflow_id":5,"event":"pull_request","name":"labels","status":"completed","conclusion":"success"},
		{"id":19,"workflow_id":6,"event":"push","name":"release","status":"completed","conclusion":"failure"}`
	note, left, said := run("n")
	if strings.Join(posts, " ") != "repos/o/r/actions/runs/11/rerun-failed-jobs repos/o/r/actions/runs/16/rerun-failed-jobs" || left || !strings.Contains(note, "build") || !strings.Contains(note, "--on ci") || !strings.Contains(said, "attempt 2") {
		t.Errorf("failed runs: %v, left %v, %q\n%s", posts, left, note, said)
	}
	// Runs that wait for approval: asked for, with the author; a no
	// approves nothing and leaves the step.
	runs = `{"id":21,"workflow_id":1,"event":"pull_request","name":"build","status":"completed","conclusion":"action_required"}`
	if _, left, said := run("n"); len(posts) != 0 || !left || !strings.Contains(said, "someone") {
		t.Errorf("approval, on no: %v, left %v\n%s", posts, left, said)
	}
	if note, left, _ := run("y"); strings.Join(posts, " ") != "repos/o/r/actions/runs/21/approve" || left || !strings.Contains(note, "approved") {
		t.Errorf("approval, on yes: %v, left %v, %q", posts, left, note)
	}
	// One that GitHub refuses: said, and the step is left.
	runs = `{"id":13,"workflow_id":1,"event":"pull_request","name":"build","status":"completed","conclusion":"failure"}`
	if note, left, said := run("y"); !left || note != "" || !strings.Contains(said, "Not run again") {
		t.Errorf("a refusal: left %v, %q\n%s", left, note, said)
	}
	// Nothing to do: nothing is sent, its session is told so, and the
	// row is dealt with.
	runs = `{"id":12,"workflow_id":2,"event":"pull_request","name":"lint","status":"completed","conclusion":"success"}`
	if note, left, _ := run("y"); len(posts) != 0 || left || !strings.Contains(note, "needs the user now") {
		t.Errorf("nothing to do: %v, left %v, %q", posts, left, note)
	}
	// Merged or closed: nothing is run again.
	state, runs = "closed", `{"id":11,"workflow_id":1,"event":"pull_request","name":"build","status":"completed","conclusion":"failure"}`
	if _, left, _ := run("y"); len(posts) != 0 || left {
		t.Errorf("closed: %v, left %v", posts, left)
	}

	// Enter on a row that says ci runs ws ci, not the browser; and a
	// rerun command is not handed to the user.
	r := row{Kind: "session", Workspace: "w", Do: "ci", SaidPR: "o/r#7"}
	if got := strings.Join(doCommand("ci", r, nil), " "); got != "ci o/r#7" {
		t.Errorf("the ci step runs %q", got)
	}
	if !ghRunByHand.MatchString("gh run rerun 51108606516 --failed --repo o/r") || ghRunByHand.MatchString("its run was run again") {
		t.Error("ghRunByHand")
	}
}
