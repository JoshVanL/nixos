package main

import (
	"encoding/json"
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
