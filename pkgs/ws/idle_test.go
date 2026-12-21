package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A session that is stopped keeps its place in the list: what it asked
// of the user is still asked, however long ago and whatever its age.
func TestStoppedRows(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, "sandbox", "workspace")
	now := time.Now()
	old := now.Add(-30 * 24 * time.Hour)
	say := func(ws string, d declared, at time.Time) {
		t.Helper()
		d.TurnAt, d.At = at.Add(-time.Minute).UnixMilli(), at.UnixMilli()
		dir := filepath.Join(root, ws)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := d.save(dir); err != nil {
			t.Fatal(err)
		}
		_ = os.Chtimes(dir, at, at)
	}
	say("posts", declared{State: "review", Line: "replies drafted", Do: "post"}, old)
	say("lately", declared{State: "review", Line: "from before the reboot", Do: "post"}, now.Add(-3*24*time.Hour))
	say("asks", declared{State: "asking", Line: "which way?"}, old)
	say("waits", declared{State: "waiting", Line: "on CI", On: "ci"}, old)
	say("over", declared{State: "done", Line: "all merged"}, old)
	say("idled", declared{}, old)
	_ = os.Remove(filepath.Join(root, "idled", ".ws", "status.json"))
	say("idled-done", declared{State: "done", Line: "finished"}, old)
	say("hidden", declared{State: "review", Line: "old news", Do: "post"}, old)
	say("back", declared{State: "review", Line: "said after done", Do: "post"}, now.Add(-time.Hour))
	st := state{
		Idled: map[string]idled{"idled": {At: now.UnixMilli(), Since: now.Add(-5 * time.Hour).UnixMilli()}, "idled-done": {At: now.UnixMilli()},
			"posts": {At: now.UnixMilli(), Since: old.UnixMilli()}},
		Parked: map[string]int64{"hidden": now.UnixMilli(), "back": now.Add(-2 * time.Hour).UnixMilli()},
	}
	got := map[string]row{}
	for _, r := range rows(root, nil, nil, nil, nil, ghCache{}, st, now) {
		got[r.Workspace] = r
	}
	for ws, want := range map[string]string{"posts": turn, "lately": turn, "idled": turn, "idled-done": quiet, "back": turn} {
		r, ok := got[ws]
		if !ok || r.State != "stopped" || r.Kind != "session" || r.Level != want {
			t.Errorf("%s: %+v (listed %v), want a stopped session at %s", ws, map[string]string{"kind": r.Kind, "state": r.State, "level": r.Level}, ok, want)
		}
	}
	if r := got["posts"]; r.Do != "post" || r.Line != "replies drafted" || now.Sub(r.Since) < 29*24*time.Hour {
		t.Errorf("what it asked for: %+v", r)
	}
	if r := got["idled"]; now.Sub(r.Since) < 4*time.Hour || now.Sub(r.Since) > 6*time.Hour {
		t.Errorf("the age it had: %s", now.Sub(r.Since))
	}
	if r, ok := got["over"]; ok && (r.State == "stopped" || needsUser(r.Level)) {
		t.Errorf("one that said done, and was not stopped by ws: %+v", r)
	}
	// Not stopped by ws, and long gone: not brought back.
	for _, ws := range []string{"asks", "waits"} {
		if r, ok := got[ws]; ok && r.State == "stopped" {
			t.Errorf("%s: a session gone for a month was listed again: %+v", ws, r)
		}
	}
	if _, ok := got["hidden"]; ok {
		t.Error("done did not hide what it said before")
	}
}

// What may be stopped, in which order, and what is left alone.
func TestStoppable(t *testing.T) {
	now := time.Now()
	ms := func(d time.Duration) int64 { return now.Add(-d).UnixMilli() }
	in := map[string][]session{
		"long":     {{Status: "idle", StatusUpdatedAt: ms(5 * time.Hour)}},
		"longer":   {{Status: "idle", StatusUpdatedAt: ms(9 * time.Hour)}},
		"short":    {{Status: "idle", StatusUpdatedAt: ms(20 * time.Minute)}},
		"asking":   {{Status: "waiting", StatusUpdatedAt: ms(9 * time.Hour)}},
		"busy":     {{Status: "busy", StatusUpdatedAt: ms(9 * time.Hour)}},
		"shell":    {{Status: "shell", StatusUpdatedAt: ms(9 * time.Hour)}},
		"window":   {{Status: "idle", StatusUpdatedAt: ms(9 * time.Hour)}},
		"fresh":    {{Status: "idle", StatusUpdatedAt: ms(10 * time.Second)}},
		"podman":   {{Status: "idle", StatusUpdatedAt: ms(9 * time.Hour)}},
		"woken":    {{Status: "idle", StatusUpdatedAt: ms(9 * time.Hour)}},
		"two":      {{Status: "idle", StatusUpdatedAt: ms(9 * time.Hour)}, {Status: "idle"}},
		"talkless": {{Status: "idle", StatusUpdatedAt: ms(90 * time.Hour)}},
		"reloaded": {{Status: "idle", StatusUpdatedAt: ms(time.Minute + 30*time.Second)}},
	}
	var hs []holder
	for name := range in {
		hs = append(hs, holder{Name: name, Workspace: name, Attached: name == "window"})
	}
	hs = append(hs, holder{Name: devName, Workspace: "nixos"}, holder{Name: "control"})
	st := state{
		Woken:    map[string]woken{"woken": {At: ms(2 * time.Minute)}},
		Reloaded: map[string]reloaded{"reloaded": {At: ms(2 * time.Minute), Since: ms(40 * time.Hour)}},
	}
	more := func(h holder, _ session) string {
		return map[string]string{"podman": "containers are running in it", "talkless": "it has no conversation on disk to carry on"}[h.Name]
	}
	ready, blocked := stoppable(st, hs, now, func(h holder) []session { return in[h.Name] }, more)
	var names []string
	for _, c := range ready {
		names = append(names, c.h.Name)
	}
	if strings.Join(names, " ") != "reloaded longer long short" {
		t.Fatalf("to stop, longest idle first: %v", names)
	}
	for name, want := range map[string]string{"asking": "waiting", "busy": "busy", "shell": "background shell", "window": "open in a window",
		"fresh": "only just finished", "podman": "containers", "woken": "handed it something", "two": "more than one", "talkless": "no conversation"} {
		if !strings.Contains(blocked[name], want) {
			t.Errorf("%s: kept because %q, want %q", name, blocked[name], want)
		}
	}
	if _, ok := blocked[devName]; ok || len(blocked) != 9 {
		t.Errorf("blocked: %v", blocked)
	}
}

// What ws stopped is not started again with everything else, and one
// started again keeps the age it had.
func TestIdledState(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, "sandbox", "workspace")
	path := filepath.Join(home, "sandbox", ".ws", "state.json")
	for _, ws := range []string{"a", "b"} {
		_ = os.MkdirAll(filepath.Join(root, ws), 0o755)
	}
	since := time.Now().Add(-7 * time.Hour).UnixMilli()
	st := state{Idled: map[string]idled{"a": {At: time.Now().UnixMilli(), Session: "s1", Since: since}}}
	if err := st.save(path); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal([]running{{Dir: filepath.Join(root, "a")}, {Dir: filepath.Join(root, "b")}})
	if err := os.WriteFile(runningPath(path), b, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := stopped(path, nil); len(got) != 1 || filepath.Base(got[0].Dir) != "b" {
		t.Fatalf("to resume: %+v", got)
	}
	w := world{root: root, statePath: path, projectsDir: filepath.Join(home, ".claude", "projects")}
	if err := wakeUp(w, config{}, "b"); err == nil || !strings.Contains(err.Error(), "ws open b") {
		t.Errorf("started one ws did not stop: %v", err)
	}
	if err := wakeUp(w, config{}, "a"); err == nil || !strings.Contains(err.Error(), "no conversation") {
		t.Errorf("started one with no conversation to carry on: %v", err)
	}
	if err := forgetIdled(path, "a", 1); err != nil {
		t.Fatal(err)
	}
	if kept, _ := loadState(path); kept.Idled["a"].Session != "s1" {
		t.Fatal("a record of another stop was taken off")
	}
	if err := forgetIdled(path, "a", 0); err != nil {
		t.Fatal(err)
	}
	after, _ := loadState(path)
	if _, ok := after.Idled["a"]; ok || len(after.Reloaded) != 0 {
		t.Fatalf("%+v %+v", after.Idled, after.Reloaded)
	}
	// The doors: the list for control, never the stopping.
	if ok, _ := doorAllows([]string{"idle"}); !ok {
		t.Error("ws idle refused to control")
	}
	if ok, _ := doorAllows([]string{"idle", "--now"}); ok {
		t.Error("ws idle --now allowed to control")
	}
	if ok, _ := projectDoorAllows(world{root: root}, "proj")([]string{"idle", "--now"}); ok {
		t.Error("ws idle --now allowed to a manager")
	}
}

// A session's row says what the session is doing, and the first line
// counts them.
func TestLiveMark(t *testing.T) {
	rs := []row{
		{Kind: "session", State: "busy"}, {Kind: "session", State: "idle", Eff: "review"}, {Kind: "session", State: "waiting"},
		{Kind: "session", State: "stopped", Eff: "review"}, {Kind: "session", State: "stopped"}, {Kind: "github", State: "review"}, {Kind: "sandbox", State: "no-claude"},
	}
	var marks []string
	for _, r := range rs {
		marks = append(marks, liveMark(r))
	}
	if got := strings.Join(marks, ""); got != "▶●?○○●●" {
		t.Errorf("marks: %s", got)
	}
	if got := (screen{}).liveLine(rs); !strings.Contains(got, "sessions: 4 live (1 working), 2 stopped") {
		t.Errorf("%q", got)
	}
	if got := (screen{}).liveLine([]row{{Kind: "github"}}); got != "" {
		t.Errorf("with no session: %q", got)
	}
	line := screen{now: time.Now(), width: 100}.rowLine(0, row{Kind: "session", State: "stopped", Workspace: "w", Level: turn}, "w", nil, "", 10, 10, 3)
	if !strings.Contains(line, "○ w") {
		t.Errorf("the row: %q", line)
	}
}

// A session that finished something is labelled with the step it leaves
// the user, not with a word for the work.
func TestReviewLabel(t *testing.T) {
	for _, c := range []struct {
		r    row
		want string
	}{
		{row{Kind: "session", Eff: "review", Do: "push"}, "to push"},
		{row{Kind: "session", Eff: "review", Do: "post"}, "to post"},
		{row{Kind: "session", Eff: "review", Do: "decide"}, "to decide"},
		{row{Kind: "session", Eff: "review", Do: "merge"}, "to merge"},
		{row{Kind: "session", Eff: "review", Do: "ci"}, "CI needs you"},
		{row{Kind: "session", Eff: "review", Do: "read"}, "to read"},
		{row{Kind: "session", Eff: "review"}, "to read"},
		{row{Kind: "session", Eff: "review", ReviewOf: "o/r#1"}, "to post"},
		{row{Kind: "session", Eff: "review", ReviewOf: "o/r#1", Do: "push"}, "to push"},
	} {
		got := plainTag(tag(c.r, nil))
		if !strings.Contains(got, c.want) || strings.Contains(got, "your work") {
			t.Errorf("%+v: %q, want %q", c.r.Do, got, c.want)
		}
	}
}

// A session that was running and is not, whatever stopped it, is one ws
// may start for news: also when the record of its stop was lost. Not one
// the user killed, and none at all between ws stop and ws resume.
func TestAsleep(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, "sandbox", "workspace")
	path := filepath.Join(home, "sandbox", ".ws", "state.json")
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	b, _ := json.Marshal([]running{{Dir: filepath.Join(root, "lost"), Session: "s-lost"}, {Dir: filepath.Join(root, "idled"), Session: "s-old"}})
	if err := os.WriteFile(runningPath(path), b, 0o644); err != nil {
		t.Fatal(err)
	}
	st := state{Idled: map[string]idled{"idled": {At: 5, Session: "s-new"}}}
	if rec, ok := asleep(path, st, root, "idled"); !ok || rec.Session != "s-new" {
		t.Errorf("one ws stopped: %+v %v", rec, ok)
	}
	if rec, ok := asleep(path, st, root, "lost"); !ok || rec.Session != "s-lost" {
		t.Errorf("one whose record was lost: %+v %v", rec, ok)
	}
	if _, ok := asleep(path, st, root, "killed"); ok {
		t.Error("one the user killed is started")
	}
	if _, ok := asleep(path, st, root, ""); ok {
		t.Error("no workspace")
	}
	st.Paused = 1
	for _, ws := range []string{"idled", "lost"} {
		if _, ok := asleep(path, st, root, ws); ok {
			t.Errorf("%s is started after ws stop", ws)
		}
	}
}

// A session that waits on a pull request which has merged is not put in
// front of the user while its session is told and says what is left.
// It is their turn when nothing tells it, or it was told and said nothing.
func TestWaitOverMerged(t *testing.T) {
	now := time.Now()
	home := t.TempDir()
	root := filepath.Join(home, "sandbox", "workspace")
	w := world{root: root, statePath: filepath.Join(home, "sandbox", ".ws", "state.json")}
	conf := filepath.Join(t.TempDir(), "config.json")
	t.Setenv("WS_CONFIG", conf)
	wakes := func(on bool) {
		t.Helper()
		if err := os.WriteFile(conf, []byte(fmt.Sprintf(`{"wakeSessions":%v}`, on)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	wakes(true)
	said := now.Add(-3 * 24 * time.Hour)
	say := func(ws string, d declared, at time.Time) {
		t.Helper()
		d.TurnAt, d.At = at.Add(-time.Minute).UnixMilli(), at.UnixMilli()
		dir := filepath.Join(root, ws)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := d.save(dir); err != nil {
			t.Fatal(err)
		}
	}
	say("merged", declared{State: "waiting", Line: "on CI", On: "ci", PR: "o/r#1"}, said)
	say("closed", declared{State: "waiting", Line: "on a review", On: "reviewer", PR: "o/r#2"}, said)
	say("green", declared{State: "waiting", Line: "on CI", On: "ci", PR: "o/r#3"}, said)
	say("open", declared{State: "waiting", Line: "on a review", On: "reviewer", PR: "o/r#4"}, said)
	gh := ghCache{Fetched: now, Closed: map[string]string{"O/R#2": "CLOSED"}, Mine: []myPR{
		{PR: "o/r#1", State: "MERGED", Checks: "SUCCESS"}, {PR: "o/r#3", State: "OPEN", Checks: "SUCCESS"}, {PR: "o/r#4", State: "OPEN"},
	}}
	if got := prOver("O/R#1", gh) + "|" + prOver("o/r#2", gh) + "|" + prOver("o/r#3", gh) + "|" + prOver("o/x#9", gh); got != overMerged+"|"+overClosed+"||" {
		t.Fatalf("how each ended: %q", got)
	}
	st := state{Idled: map[string]idled{"merged": {At: now.UnixMilli()}, "closed": {At: now.UnixMilli()}, "green": {At: now.UnixMilli()}, "open": {At: now.UnixMilli()}}}
	effs := func(st state, at time.Time) string {
		var out []string
		for _, ws := range []string{"merged", "closed", "green", "open"} {
			r, _ := stoppedRow(root, ws, st, gh, at)
			out = append(out, ws+"="+r.Eff)
		}
		return strings.Join(out, " ")
	}
	// Merged or closed stays out of the Inbox; passing checks on an open
	// pull request are the user's turn, as before.
	if got := effs(st, now); got != "merged=waiting closed=waiting green=review open=waiting" {
		t.Fatalf("as rows: %s", got)
	}
	if r, _ := stoppedRow(root, "merged", st, gh, now); !strings.Contains(r.Note, "it merged") || needsUser(levelOf(r, now)) {
		t.Errorf("the merged one: %q, level %s", r.Note, levelOf(r, now))
	}
	// With nothing that tells sessions, or for one taken out of it, the
	// user is shown it, as they always were.
	wakes(false)
	if got := effs(st, now); !strings.HasPrefix(got, "merged=review closed=review") {
		t.Errorf("with no waking: %s", got)
	}
	wakes(true)
	off := st
	off.NoWake = map[string]bool{"merged": true}
	if got := effs(off, now); !strings.HasPrefix(got, "merged=review closed=waiting") {
		t.Errorf("with one taken out: %s", got)
	}
	// Its session is told once, whether it runs or is one ws starts for news.
	prw := &prWatch{Pending: map[string][]prEvent{}, Log: map[string][]prEvent{}}
	hs := []holder{{Name: "closed", Workspace: "closed"}, {Name: "green", Workspace: "green"}, {Name: "open", Workspace: "open"}}
	tell := state{Idled: map[string]idled{"merged": {At: now.UnixMilli()}}}
	got := oversToTell(w, tell, hs, gh, prw, now)
	if len(got) != 2 || got["merged"].What != overMerged || got["merged"].PR != "o/r#1" || got["closed"].What != overClosed || !strings.HasSuffix(got["merged"].URL, "/o/r/pull/1") {
		t.Fatalf("to tell: %+v", got)
	}
	if again := oversToTell(w, tell, hs, gh, prw, now.Add(time.Minute)); len(again) != 0 {
		t.Fatalf("told twice: %+v", again)
	}
	if err := prw.save(root); err != nil {
		t.Fatal(err)
	}
	// Told, and silent past the grace: the user's turn after all.
	if got := effs(st, now.Add(overGrace-time.Minute)); !strings.HasPrefix(got, "merged=waiting") {
		t.Errorf("within the grace: %s", got)
	}
	if got := effs(st, now.Add(overGrace+time.Minute)); !strings.HasPrefix(got, "merged=review") {
		t.Errorf("told and silent: %s", got)
	}
	// It says again that it waits on the same merged pull request (a
	// release, say): its choice, kept out of the Inbox, and not told again.
	say("merged", declared{State: "waiting", Line: "on the release", On: "other", PR: "o/r#1"}, now.Add(time.Minute))
	if got := effs(st, now.Add(2*overGrace)); !strings.HasPrefix(got, "merged=waiting") {
		t.Errorf("after it said so again: %s", got)
	}
	if again := oversToTell(w, tell, hs, gh, prw, now.Add(5*time.Minute)); len(again) != 0 {
		t.Fatalf("told again for the same pull request: %+v", again)
	}
	// Told already by the pull request's own news: not again.
	prw2 := &prWatch{Pending: map[string][]prEvent{"closed": {{PR: "o/r#2", What: "it was closed without merging", At: now}}}, Log: map[string][]prEvent{}}
	if got := oversToTell(w, state{}, hs, gh, prw2, now); len(got) != 0 {
		t.Fatalf("told beside its own news: %+v", got)
	}
	// It waits on another pull request that is over: told of that one.
	say("merged", declared{State: "waiting", Line: "on a review", On: "reviewer", PR: "o/r#2"}, now.Add(2*time.Minute))
	if got := oversToTell(w, tell, nil, gh, prw, now.Add(6*time.Minute)); got["merged"].What != overClosed {
		t.Fatalf("a new wait that is over: %+v", got)
	}
}

// The edges of a wait that ended in a merge: a session nothing can start
// is the user's to see; one that said it waits after the merge chose to;
// and one told by the pull request's own news has answered by what it
// said since.
func TestWaitOverMergedEdges(t *testing.T) {
	now := time.Now()
	home := t.TempDir()
	root := filepath.Join(home, "sandbox", "workspace")
	w := world{root: root, statePath: filepath.Join(home, "sandbox", ".ws", "state.json")}
	conf := filepath.Join(t.TempDir(), "config.json")
	t.Setenv("WS_CONFIG", conf)
	if err := os.WriteFile(conf, []byte(`{"wakeSessions":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	say := func(ws string, d declared, at time.Time) {
		t.Helper()
		d.TurnAt, d.At = at.Add(-time.Minute).UnixMilli(), at.UnixMilli()
		dir := filepath.Join(root, ws)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := d.save(dir); err != nil {
			t.Fatal(err)
		}
	}
	merged := now.Add(-time.Hour)
	gh := ghCache{Fetched: now, Mine: []myPR{{PR: "o/r#1", State: "MERGED", Checks: "SUCCESS", MergedAt: merged}}}
	wait := declared{State: "waiting", Line: "on CI", On: "ci", PR: "o/r#1"}
	// Killed: in no record ws could start it from.
	say("killed", wait, merged.Add(-time.Hour))
	if r, ok := stoppedRow(root, "killed", state{}, gh, now); ok && r.Eff != "review" {
		t.Errorf("a killed session's merged wait: %q (%s)", r.Eff, r.Note)
	}
	// Said after the merge: no wait that GitHub ends.
	say("knew", declared{State: "waiting", Line: "on the release", On: "ci", PR: "o/r#1"}, merged.Add(10*time.Minute))
	d, _ := loadDeclared(filepath.Join(root, "knew"))
	if over := waitOver(d, gh); over != "" {
		t.Errorf("a wait said after the merge is over: %q", over)
	}
	// Told by the merge's own news, then it said it waits: its answer,
	// also once the grace has passed (here GitHub gave no merge time).
	gh2 := ghCache{Fetched: now, Mine: []myPR{{PR: "o/r#1", State: "MERGED"}}}
	told := now.Add(-2 * overGrace)
	say("answered", declared{State: "waiting", Line: "on the release", On: "other", PR: "o/r#1"}, told.Add(time.Minute))
	prw := &prWatch{Pending: map[string][]prEvent{}, Log: map[string][]prEvent{"answered": {{PR: "o/r#1", What: "it merged", At: told}}}}
	st := state{Idled: map[string]idled{"answered": {At: now.UnixMilli()}}}
	if got := oversToTell(w, st, nil, gh2, prw, now); len(got) != 0 || prw.OverTold["answered"].At != told.UnixMilli() {
		t.Fatalf("told by its own news: %+v, %+v", got, prw.OverTold)
	}
	if err := prw.save(root); err != nil {
		t.Fatal(err)
	}
	if r, _ := stoppedRow(root, "answered", st, gh2, now); r.Eff != "waiting" {
		t.Errorf("it answered its news, and is shown: %q (%s)", r.Eff, r.Note)
	}
}

// A session that says it waits on CI while its checks already stand as
// they do now (a job that is not its own is red) keeps waiting: that
// result is no news. A new result since is.
func TestWaitOnKnownCI(t *testing.T) {
	now := time.Now()
	home := t.TempDir()
	root := filepath.Join(home, "sandbox", "workspace")
	t.Setenv("WS_CONFIG", filepath.Join(t.TempDir(), "none.json"))
	said := now.Add(-time.Hour)
	d := declared{State: "waiting", Line: "the red check is not ours", On: "ci", PR: "o/r#1", TurnAt: said.Add(-time.Minute).UnixMilli(), At: said.UnixMilli()}
	if err := os.MkdirAll(filepath.Join(root, "fix"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := d.save(filepath.Join(root, "fix")); err != nil {
		t.Fatal(err)
	}
	gh := ghCache{Fetched: now, Mine: []myPR{{PR: "o/r#1", State: "OPEN", Checks: "FAILURE"}}}
	st := state{Idled: map[string]idled{"fix": {At: now.UnixMilli()}}}
	pulse := func(at time.Time) {
		t.Helper()
		if err := (prWatch{Pulses: map[string]prPulse{"O/r#1": {Checks: "FAILURE", Head: "abc", ChecksAt: at.UnixMilli()}}}).save(root); err != nil {
			t.Fatal(err)
		}
	}
	// Nothing known of when the checks failed: its wait is over, as before.
	if r, _ := stoppedRow(root, "fix", st, gh, now); r.Eff != "review" || !strings.Contains(r.Note, "CI failed") {
		t.Fatalf("no record of the checks: %q (%s)", r.Eff, r.Note)
	}
	pulse(said.Add(-10 * time.Minute))
	if r, _ := stoppedRow(root, "fix", st, gh, now); r.Eff != "waiting" {
		t.Errorf("it knew of the failure and waits: %q (%s)", r.Eff, r.Note)
	}
	pulse(said.Add(10 * time.Minute))
	if r, _ := stoppedRow(root, "fix", st, gh, now); r.Eff != "review" {
		t.Errorf("the checks failed after it spoke: %q (%s)", r.Eff, r.Note)
	}
	// The time is kept while checks and commit stay, and starts anew with either.
	old := map[string]prPulse{"o/r#1": {Checks: "FAILURE", Head: "abc", ChecksAt: 5}}
	for name, c := range map[string]struct {
		p    prPulse
		kept bool
	}{"the same": {prPulse{Checks: "FAILURE", Head: "abc"}, true}, "a new commit": {prPulse{Checks: "FAILURE", Head: "def"}, false}, "passed": {prPulse{Checks: "SUCCESS", Head: "abc"}, false}} {
		fresh := map[string]prPulse{"o/r#1": c.p}
		carryGreen(old, fresh, now)
		if got := fresh["o/r#1"].ChecksAt; (got == 5) != c.kept || got == 0 {
			t.Errorf("%s: checks seen at %d", name, got)
		}
	}
}

// A pull request that a task of the project has in its own workspace does
// not raise the project's row too: the task's row has the step.
func TestProjectLeavesTaskItsPR(t *testing.T) {
	now := time.Now()
	home := t.TempDir()
	root := filepath.Join(home, "sandbox", "workspace")
	t.Setenv("WS_CONFIG", filepath.Join(t.TempDir(), "none.json"))
	for _, ws := range []string{"proj", "r-pr-10"} {
		if err := os.MkdirAll(filepath.Join(root, ws), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "proj", "PROJECT.md"), []byte("# A review\n\n## Waves\n- [ ] 1. Reviews: o/r#10, o/r#11\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	say := func(ws string, d declared) {
		t.Helper()
		d.TurnAt, d.At = now.Add(-time.Hour).UnixMilli(), now.Add(-time.Hour+time.Minute).UnixMilli()
		if err := d.save(filepath.Join(root, ws)); err != nil {
			t.Fatal(err)
		}
	}
	say("proj", declared{State: "waiting", Line: "the reviews are with their tasks", On: "other"})
	gh := ghCache{Fetched: now, Items: []ghItem{{PR: "o/r#10", State: "review", Since: now.Add(-48 * time.Hour)}}}
	st := state{Managers: map[string]bool{"proj": true}}
	find := func(rs []row, name string) row {
		for _, r := range rs {
			if r.Name() == name {
				return r
			}
		}
		t.Fatalf("no row %s in %+v", name, rs)
		return row{}
	}
	// Its task has the review staged: the step is on the task's row only.
	_ = os.MkdirAll(filepath.Join(root, "r-pr-10", "pr10-review"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "r-pr-10", "pr10-review", "body.md"), []byte("A finding.\n"), 0o644)
	say("r-pr-10", declared{State: "review", Line: "review staged", Do: "post"})
	rs := rows(root, loadProjects(root), nil, nil, nil, gh, st, now)
	if p, task, g := find(rs, "proj"), find(rs, "r-pr-10"), find(rs, "o/r#10"); needsUser(p.Level) || p.Raised || !needsUser(task.Level) || task.TaskOf != "proj" || needsUser(g.Level) {
		t.Errorf("a task has it: project %s raised %v, task %s of %q, pull request %s", p.Level, p.Raised, task.Level, task.TaskOf, g.Level)
	}
	// Its task is finished with it, and it needs a review again: the
	// project's row says so, since no other row does.
	say("r-pr-10", declared{State: "done", Line: "review posted"})
	rs = rows(root, loadProjects(root), nil, nil, nil, gh, st, now)
	if p := find(rs, "proj"); !needsUser(p.Level) || !p.Raised {
		t.Errorf("a finished task: project %s raised %v", p.Level, p.Raised)
	}
	// A pull request with no task of its own raises the project as before.
	gh.Items[0].PR = "o/r#11"
	_ = os.MkdirAll(filepath.Join(root, "r-pr-10", "pr10-review"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "r-pr-10", "pr10-review", "body.md"), []byte("A finding.\n"), 0o644)
	say("r-pr-10", declared{State: "review", Line: "review staged", Do: "post"})
	rs = rows(root, loadProjects(root), nil, nil, nil, gh, st, now)
	if p := find(rs, "proj"); !needsUser(p.Level) || !p.Raised {
		t.Errorf("no task for it: project %s raised %v", p.Level, p.Raised)
	}
}

// A manager that names a posting as its step with nothing staged in its
// own workspace is not the user's turn: its tasks' rows have what they
// staged. With something of its own staged, it is.
func TestManagerNamesTasksStep(t *testing.T) {
	now := time.Now()
	home := t.TempDir()
	root := filepath.Join(home, "sandbox", "workspace")
	t.Setenv("WS_CONFIG", filepath.Join(t.TempDir(), "none.json"))
	dir := filepath.Join(root, "proj")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "PROJECT.md"), []byte("# A goal\n\n## Waves\n- [ ] 1. One: o/r#10\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	d := declared{State: "review", Line: "post o/r#10 first (its row)", Do: "post", TurnAt: now.Add(-time.Hour).UnixMilli(), At: now.Add(-time.Minute).UnixMilli()}
	if err := d.save(dir); err != nil {
		t.Fatal(err)
	}
	level := func(st state) row {
		t.Helper()
		stagedIn.forget(dir)
		for _, r := range rows(root, loadProjects(root), nil, nil, nil, ghCache{Fetched: now}, st, now) {
			if r.Workspace == "proj" && r.Kind != "github" {
				return r
			}
		}
		t.Fatal("no row for the project")
		return row{}
	}
	if r := level(state{Managers: map[string]bool{"proj": true}}); needsUser(r.Level) || r.Note == "" {
		t.Errorf("a manager with nothing staged: %s (%s)", r.Level, r.Note)
	}
	// No manager: a session's own word stands.
	if r := level(state{}); !needsUser(r.Level) {
		t.Errorf("no manager: %s", r.Level)
	}
	// Replies of its own to post.
	if err := os.WriteFile(filepath.Join(dir, "replies-o-r-10.md"), []byte("https://github.com/o/r/pull/10\nThanks, done.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if r := level(state{Managers: map[string]bool{"proj": true}}); !needsUser(r.Level) {
		t.Errorf("a manager with replies staged: %s (%s)", r.Level, r.Note)
	}
}

// A status whose step the user could not carry out from its row is
// refused when it is said.
func TestCheckStep(t *testing.T) {
	dir := t.TempDir()
	for name, c := range map[string]struct {
		state, step, line, next string
		manager, bad            bool
	}{
		"a question":           {"blocked", "decide", "merge before or after the release?", "", false, false},
		"a question in next":   {"blocked", "decide", "the backport", "force-push it, yes or no?", false, false},
		"decide with none":     {"blocked", "decide", "backport staged; ready to force-push by hand", "", false, true},
		"a file of commands":   {"blocked", "decide", "push it?", "run the 4 commands in /w/push-later.md (check the proxy first)", false, true},
		"follow the steps":     {"review", "read", "ready", "follow the steps in notes.md", false, true},
		"a file to read":       {"review", "read", "the design", "design-attack.md", false, false},
		"one command":          {"blocked", "ci", "one flaky job", "re-run the failed job on #11350", false, false},
		"a task's posting":     {"review", "post", "post #10 (its row)", "", true, true},
		"its own, not manager": {"review", "post", "review staged", "", false, false},
		"a host command":       {"blocked", "decide", "not this project's manager yet", "ws project manage proj", false, false},
		"a script, done":       {"done", "", "type-checked the script in build.sh", "", false, false},
		"steps, waiting":       {"waiting", "", "CI to run the new steps in release.sh", "run the steps in release.sh", false, false},
		"a doc to read":        {"review", "read", "follow-up instructions in HANDOVER.md", "HANDOVER.md", false, false},
		"no step":              {"waiting", "", "CI running", "", true, false},
	} {
		if c.manager {
			_ = os.WriteFile(filepath.Join(dir, "PROJECT.md"), []byte("# A goal\n"), 0o644)
		}
		if err := checkStep(dir, c.state, c.step, c.line, c.next, c.manager); (err != nil) != c.bad {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A manager with an update of its own staged may say post.
	stagedIn.forget(dir)
	_ = os.WriteFile(filepath.Join(dir, "replies-o-r-1.md"), []byte("https://github.com/o/r/pull/1\nDone.\n"), 0o644)
	if err := checkStep(dir, "review", "post", "replies", "", true); err != nil {
		t.Errorf("its own replies: %v", err)
	}
}

// A session whose staged review the user's own has overtaken is told
// once, and its manager too.
func TestReviewedToTell(t *testing.T) {
	now := time.Now()
	home := t.TempDir()
	root := filepath.Join(home, "sandbox", "workspace")
	w := world{root: root, statePath: filepath.Join(home, "sandbox", ".ws", "state.json")}
	t.Setenv("WS_CONFIG", filepath.Join(t.TempDir(), "none.json"))
	for _, ws := range []string{"proj", "r-pr-10"} {
		if err := os.MkdirAll(filepath.Join(root, ws), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.WriteFile(filepath.Join(root, "proj", "PROJECT.md"), []byte("# A goal\n\n## Waves\n- [ ] 1. One: o/r#10\n"), 0o644)
	staged := now.Add(-48 * time.Hour)
	d := declared{State: "review", Line: "review staged", Do: "post", PR: "o/r#10", TurnAt: staged.Add(-time.Minute).UnixMilli(), At: staged.UnixMilli()}
	if err := d.save(filepath.Join(root, "r-pr-10")); err != nil {
		t.Fatal(err)
	}
	st := state{Managers: map[string]bool{"proj": true}, Idled: map[string]idled{"proj": {}, "r-pr-10": {}}}
	gh := ghCache{Fetched: now, Pulses: map[string]prPulse{"o/r#10": {Reviewed: "APPROVED", ReviewedAt: staged.Add(time.Hour)}}}
	prw := &prWatch{}
	got := reviewedToTell(w, st, nil, gh, prw, now)
	if len(got) != 2 || !strings.Contains(got["r-pr-10"].What, "approved") || !strings.Contains(got["proj"].What, "r-pr-10") || !got["proj"].Note {
		t.Fatalf("told: %+v", got)
	}
	if again := reviewedToTell(w, st, nil, gh, prw, now); len(again) != 0 {
		t.Errorf("told twice: %+v", again)
	}
	// Reviewed before it staged its own: its review is news, not overtaken.
	gh.Pulses["o/r#10"] = prPulse{Reviewed: "APPROVED", ReviewedAt: staged.Add(-time.Hour)}
	if got := reviewedToTell(w, st, nil, gh, &prWatch{}, now); len(got) != 0 {
		t.Errorf("an older review of the user's: %+v", got)
	}
}

// The audit lists the rows whose step cannot be carried out from the
// row, and no other.
func TestInboxAudit(t *testing.T) {
	root := t.TempDir()
	_ = os.MkdirAll(filepath.Join(root, "design"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "design", "attack.md"), []byte("# x\n"), 0o644)
	rs := []row{
		{Kind: "session", Workspace: "silent", Level: turn, State: "stopped"},
		{Kind: "session", Workspace: "nofile", Level: turn, Eff: "review", Do: "read", Line: "notes", NextStep: "gone.md"},
		{Kind: "session", Workspace: "design", Level: turn, Eff: "review", Do: "read", Line: "the attack", NextStep: "attack.md"},
		{Kind: "session", Workspace: "byhand", Sandbox: "byhand", Level: act, Eff: "blocked", Do: "decide", Line: "push it?", NextStep: "run the 4 commands in /w/byhand/push-later.md"},
		{Kind: "session", Workspace: "noq", Sandbox: "noq", Level: act, Eff: "blocked", Do: "decide", Line: "backport staged on the release branch"},
		{Kind: "session", Workspace: "asks", Sandbox: "asks", Level: act, Eff: "asking", Do: "decide", Line: "POST-only or GET too?"},
		{Kind: "session", Workspace: "pushes", Level: turn, Eff: "review", Do: "push", Line: "ready", Push: []pushSpec{{Clone: "r", Remote: "origin", Branch: "b"}}},
		{Kind: "session", Workspace: "nopush", Level: turn, Eff: "review", Do: "push", Line: "ready"},
		{Kind: "github", PR: "o/r#1", Level: turn, State: "review"},
		{Kind: "session", Workspace: "quiet", Level: quiet, State: "stopped"},
		{Kind: "workspace", Workspace: "proj", Level: turn, State: "finished"},
	}
	found, turns := auditRows(rs, root)
	got := map[string]string{}
	for _, f := range found {
		got[f.Row] = f.Why
	}
	if turns != 10 || len(found) != 6 {
		t.Fatalf("%d of %d: %+v", len(found), turns, found)
	}
	for _, bad := range []string{"silent", "nofile", "byhand", "noq", "nopush", "proj"} {
		if got[bad] == "" {
			t.Errorf("%s is not listed", bad)
		}
	}
}

// A session whose row cannot be carried out is asked once to say its
// status again, and not again for the same status.
func TestAuditToTell(t *testing.T) {
	now := time.Now()
	root := t.TempDir()
	said := now.Add(-time.Hour)
	rs := []row{
		{Kind: "session", Workspace: "noq", Level: act, Eff: "blocked", Do: "decide", Line: "a stale comment is up in your name", DeclaredAt: said, State: "stopped"},
		{Kind: "session", Workspace: "killed", Level: act, Eff: "blocked", Do: "decide", Line: "no question here", DeclaredAt: said, State: "stopped"},
		{Kind: "session", Workspace: "typing", Sandbox: "typing", Level: act, Eff: "blocked", Do: "decide", Line: "no question here", DeclaredAt: said, State: "busy"},
		{Kind: "session", Workspace: "fine", Sandbox: "fine", Level: act, Eff: "asking", Do: "decide", Line: "this or that?", DeclaredAt: said},
		{Kind: "job", Workspace: "job", Level: act, State: "blocked"},
	}
	st := state{Idled: map[string]idled{"noq": {}}}
	hs := []holder{{Name: "typing", Workspace: "typing"}, {Name: "fine", Workspace: "fine"}}
	prw := &prWatch{}
	got := auditToTell(rs, root, st, hs, prw, now)
	if len(got) != 1 || !strings.Contains(got["noq"].What, "question mark") || !got["noq"].Note {
		t.Fatalf("asked: %+v", got)
	}
	if again := auditToTell(rs, root, st, hs, prw, now.Add(48*time.Hour)); len(again) != 0 {
		t.Errorf("asked twice for one status: %+v", again)
	}
	// It said its status again and it is still at fault: asked again, but
	// not within the day.
	rs[0].DeclaredAt = now
	if soon := auditToTell(rs, root, st, hs, prw, now.Add(time.Hour)); len(soon) != 0 {
		t.Errorf("asked again within the day: %+v", soon)
	}
	if later := auditToTell(rs, root, st, hs, prw, now.Add(25*time.Hour)); len(later) != 1 {
		t.Errorf("a new status at fault: %+v", later)
	}
}

// A session that says post, whose staged review is on GitHub already, is
// not the user's turn.
func TestPostedIsQuiet(t *testing.T) {
	now := time.Now()
	home := t.TempDir()
	root := filepath.Join(home, "sandbox", "workspace")
	t.Setenv("WS_CONFIG", filepath.Join(t.TempDir(), "none.json"))
	dir := filepath.Join(root, "r-pr-10")
	if err := os.MkdirAll(filepath.Join(dir, "pr10-review"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dir, "pr10-review", "01-x.md"), []byte("a comment\n"), 0o644)
	d := declared{State: "review", Line: "review staged", Do: "post", PR: "o/r#10", TurnAt: now.Add(-time.Hour).UnixMilli(), At: now.Add(-time.Minute).UnixMilli()}
	if err := d.save(dir); err != nil {
		t.Fatal(err)
	}
	level := func() row {
		t.Helper()
		stagedIn.forget(dir)
		for _, r := range rows(root, loadProjects(root), nil, nil, nil, ghCache{Fetched: now}, state{}, now) {
			if r.Workspace == "r-pr-10" && r.Kind != "github" {
				return r
			}
		}
		t.Fatal("no row")
		return row{}
	}
	if r := level(); !needsUser(r.Level) {
		t.Fatalf("a staged review: %s", r.Level)
	}
	mark := filepath.Join(dir, "pr10-review", createdMark)
	_ = os.WriteFile(mark, []byte("review 1\n"), 0o644)
	// While the draft can still be submitted, the row may come back.
	if r := level(); strings.Contains(r.Note, "posted") {
		t.Errorf("a draft just made: %s (%s)", r.Level, r.Note)
	}
	old := now.Add(-draftOpen - time.Hour)
	_ = os.Chtimes(mark, old, old)
	// A mark older than the status is of an earlier round.
	if r := level(); strings.Contains(r.Note, "posted") {
		t.Errorf("a mark older than the status: %s (%s)", r.Level, r.Note)
	}
	d.At = old.Add(-time.Hour).UnixMilli()
	d.TurnAt = d.At
	if err := d.save(dir); err != nil {
		t.Fatal(err)
	}
	if r := level(); needsUser(r.Level) || !strings.Contains(r.Note, "posted") {
		t.Errorf("once it is on GitHub: %s (%s)", r.Level, r.Note)
	}
}

// A session open in a window is not asked, and a fault put right and then
// made again is asked about again.
func TestAuditToTellAgain(t *testing.T) {
	now := time.Now()
	root := t.TempDir()
	silent := row{Kind: "session", Workspace: "quiet", Level: turn, State: "stopped", Since: now.Add(-time.Hour)}
	st := state{Idled: map[string]idled{"quiet": {}, "open": {}}}
	prw := &prWatch{}
	open := row{Kind: "session", Workspace: "open", Sandbox: "open", Attached: true, Level: act, Eff: "blocked", Do: "decide", Line: "no question here", DeclaredAt: now}
	if got := auditToTell([]row{silent, open}, root, st, nil, prw, now); len(got) != 1 || got["quiet"].What == "" {
		t.Fatalf("asked: %+v", got)
	}
	// It said where it stands: no fault, and the asking is forgotten.
	fine := silent
	fine.Eff, fine.Level, fine.Line, fine.DeclaredAt = "waiting", waiting, "CI", now
	if got := auditToTell([]row{fine}, root, st, nil, prw, now.Add(time.Hour)); len(got) != 0 {
		t.Fatalf("put right: %+v, %+v", got, prw.AuditTold)
	}
	// Silent again the next day.
	silent.Since = now.Add(26 * time.Hour)
	if got := auditToTell([]row{silent}, root, st, nil, prw, now.Add(27*time.Hour)); len(got) != 1 {
		t.Errorf("silent again: %+v", got)
	}
}

// A manager is told of each of its tasks whose staged review was
// overtaken, one a round, and none is lost.
func TestReviewedToTellEachTask(t *testing.T) {
	now := time.Now()
	home := t.TempDir()
	root := filepath.Join(home, "sandbox", "workspace")
	w := world{root: root, statePath: filepath.Join(home, "sandbox", ".ws", "state.json")}
	t.Setenv("WS_CONFIG", filepath.Join(t.TempDir(), "none.json"))
	staged := now.Add(-48 * time.Hour)
	for ws, pr := range map[string]string{"proj": "", "r-pr-1": "o/r#1", "r-pr-2": "o/r#2"} {
		if err := os.MkdirAll(filepath.Join(root, ws), 0o755); err != nil {
			t.Fatal(err)
		}
		if pr == "" {
			continue
		}
		d := declared{State: "review", Line: "review staged", Do: "post", PR: pr, TurnAt: staged.Add(-time.Minute).UnixMilli(), At: staged.UnixMilli()}
		if err := d.save(filepath.Join(root, ws)); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.WriteFile(filepath.Join(root, "proj", "PROJECT.md"), []byte("# A goal\n\n## Waves\n- [ ] 1. One: o/r#1, o/r#2\n"), 0o644)
	st := state{Managers: map[string]bool{"proj": true}, Idled: map[string]idled{"proj": {}, "r-pr-1": {}, "r-pr-2": {}}}
	seen := prPulse{Reviewed: "APPROVED", ReviewedAt: staged.Add(time.Hour)}
	gh := ghCache{Fetched: now, Pulses: map[string]prPulse{"o/r#1": seen, "o/r#2": seen}}
	prw := &prWatch{}
	first := reviewedToTell(w, st, nil, gh, prw, now)
	if len(first) != 3 || !strings.Contains(first["proj"].What, "r-pr-1") {
		t.Fatalf("first round: %+v", first)
	}
	second := reviewedToTell(w, st, nil, gh, prw, now)
	if len(second) != 1 || !strings.Contains(second["proj"].What, "r-pr-2") {
		t.Fatalf("second round: %+v", second)
	}
	if third := reviewedToTell(w, st, nil, gh, prw, now); len(third) != 0 {
		t.Errorf("third round: %+v", third)
	}
}

// A staged review marked as overtaken by the user's own is offered no
// more, and is kept.
func TestOvertakenReviewSettled(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "r-pr-10")
	rv := filepath.Join(dir, "pr10-review")
	if err := os.MkdirAll(rv, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(rv, "01-x.md"), []byte("a comment\n"), 0o644)
	when := time.Now().Add(-72 * time.Hour).Truncate(time.Second)
	_ = os.Chtimes(filepath.Join(rv, "01-x.md"), when, when)
	if !stagedForGitHub(dir) || !stagedAt(rv).Equal(when) {
		t.Fatalf("staged: %v, at %s", stagedForGitHub(dir), stagedAt(rv))
	}
	_ = os.WriteFile(filepath.Join(rv, overtakenMark), []byte("x\n"), 0o644)
	stagedIn.forget(dir)
	if stagedForGitHub(dir) {
		t.Error("still offered once overtaken")
	}
	if _, ok := findStagedReview(dir, "10"); ok {
		t.Error("still found once overtaken")
	}
	// The mark is not what was staged, nor when.
	if !stagedAt(rv).Equal(when) || !exists(rv, "01-x.md") {
		t.Errorf("staged at %s", stagedAt(rv))
	}
}

// A row that is only out of the way for a while keeps the record of what
// its session was asked: it is not asked again for the same status.
func TestAuditToTellNotAgainAfterSnooze(t *testing.T) {
	now := time.Now()
	root := t.TempDir()
	noq := row{Kind: "session", Workspace: "noq", Level: act, Eff: "blocked", Do: "decide", Line: "a stale comment is up in your name", DeclaredAt: now.Add(-time.Hour), State: "stopped"}
	st := state{Idled: map[string]idled{"noq": {}}}
	prw := &prWatch{}
	if got := auditToTell([]row{noq}, root, st, nil, prw, now); len(got) != 1 {
		t.Fatalf("asked: %+v", got)
	}
	away := noq
	away.Level = quiet // snoozed, or dealt with
	if got := auditToTell([]row{away}, root, st, nil, prw, now.Add(time.Hour)); len(got) != 0 || len(prw.AuditTold) != 1 {
		t.Fatalf("while away: %+v, %+v", got, prw.AuditTold)
	}
	if got := auditToTell([]row{noq}, root, st, nil, prw, now.Add(48*time.Hour)); len(got) != 0 {
		t.Errorf("asked again for the same status: %+v", got)
	}
	// The step CLAUDE.md gives a session that is no manager yet is right.
	host := row{Kind: "session", Workspace: "proj", Level: act, Eff: "blocked", Do: "decide", Line: "not this project's manager yet", NextStep: "ws project manage proj", DeclaredAt: now, State: "stopped"}
	if found, _ := auditRows([]row{host}, root); len(found) != 0 {
		t.Errorf("a host command as the step: %+v", found)
	}
}

// A mark in a staged review's folder is told by its name, and written
// new: a link a session left under that name is a mark, and is never
// written through.
func TestReviewMarkNoLink(t *testing.T) {
	dir := t.TempDir()
	rv := filepath.Join(dir, "pr10-review")
	_ = os.MkdirAll(rv, 0o755)
	outside := filepath.Join(t.TempDir(), "made-by-ws")
	for _, mark := range []string{createdMark, overtakenMark} {
		link := filepath.Join(rv, mark)
		if err := os.Symlink(outside, link); err != nil {
			t.Fatal(err)
		}
		if !reviewSettled(rv) {
			t.Errorf("%s as a dangling link: not a mark", mark)
		}
		if err := writeMark(link, "x\n"); err == nil {
			t.Errorf("%s: written through a link", mark)
		}
		if exists(filepath.Dir(outside), "made-by-ws") {
			t.Fatalf("%s: a file was made outside the workspace", mark)
		}
		_ = os.Remove(link)
	}
	if err := writeMark(filepath.Join(rv, createdMark), "review 1\n"); err != nil || !reviewSettled(rv) {
		t.Errorf("a new mark: %v", err)
	}
}
