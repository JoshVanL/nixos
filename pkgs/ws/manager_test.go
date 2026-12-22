package main

import (
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// A project's manager reaches its own tasks and nothing else, and the
// control session reaches a task only through its manager.
func TestManager(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, "sandbox", "workspace")
	for _, d := range []string{"proj", "dapr-pr-1", "research", "other", "dapr-pr-9", "solo"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(ws, s string) {
		if err := os.WriteFile(filepath.Join(root, ws, "PROJECT.md"), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("proj", "# Fairness\n\n## Waves\n- [ ] 1. Core: dapr/dapr#1, dapr/dapr#2\n")
	write("solo", "# No tasks\n\n## Waves\n- [ ] 1. One: dapr/dapr#7\n")
	w := world{root: root, statePath: filepath.Join(home, "sandbox", ".ws", "state.json")}
	// A PROJECT.md alone makes no manager: no tasks, and a door that
	// refuses, until the user says so on the host.
	if st, _ := loadState(w.statePath); len(tasksOf(root, readProjects(root)["proj"], st)) != 0 {
		t.Error("a project nobody made a manager has tasks")
	}
	if ok, _ := projectDoorAllows(w, "proj")([]string{"--json"}); ok {
		t.Error("the door of a project nobody made a manager let a command through")
	}
	if ok, _ := controlDoorAllows(w)(strings.Fields("send dapr-pr-1 hello")); !ok {
		t.Error("control was kept from a workspace by a PROJECT.md alone")
	}
	if err := setManagers(w, []string{"proj"}, true); err != nil {
		t.Fatal(err)
	}
	if setManagers(w, []string{"other"}, true) == nil {
		t.Error("a workspace that is no project was made a manager")
	}
	if err := setTasks(w, "proj", []string{"research"}, true); err != nil {
		t.Fatal(err)
	}
	// Only a project takes tasks, and a project is no task.
	if setTasks(w, "other", []string{"research"}, true) == nil || setTasks(w, "proj", []string{"solo"}, true) == nil || setTasks(w, "proj", []string{"missing"}, true) == nil {
		t.Error("setTasks took what is no project, a project as a task, or a workspace that is not there")
	}

	ps := readProjects(root)
	st, _ := loadState(w.statePath)
	if got := tasksOf(root, ps["proj"], st); !slices.Equal(got, []string{"dapr-pr-1", "research"}) {
		t.Errorf("tasksOf = %v", got)
	}
	for ws, want := range map[string]string{"dapr-pr-1": "proj", "research": "proj", "other": "", "proj": "", "dapr-pr-9": ""} {
		if got := managerOf(root, ws, ps, st); got != want {
			t.Errorf("managerOf(%s) = %q, want %q", ws, got, want)
		}
	}

	allows := projectDoorAllows(w, "proj")
	for cmd, want := range map[string]bool{
		"":                          true,
		"--json":                    true,
		"project proj --json":       true,
		"project":                   false,
		"project solo":              false,
		"project add proj other":    false,
		"send dapr-pr-1 carry on":   true,
		"send research carry on":    true,
		"log research -n 5":         true,
		"log -n 5 research":         false, // the name comes first: a flag's value is not judged
		"start -p fix other":        false,
		"send -- other hello":       false,
		"--json project solo":       false, // would run as ws project --json solo
		"--json account":            false,
		"-1 -a":                     true,
		"project proj new":          false,
		"peek dapr-pr-1":            true,
		"send other hello":          false,
		"send proj hello":           false,
		"send control hello":        false,
		"send dev hello":            false,
		"log dapr-pr-9":             false,
		"review dapr/dapr#2":        true,
		"prep DAPR/dapr#1":          true,
		"view dapr/dapr#9":          false,
		"start new-task -p find it": true,
		"start research -p more":    true,
		"start other -p mine now":   false,
		"start solo":                false,
		"start ../x":                false,
		"kill dapr-pr-1":            false,
		"done dapr-pr-1":            false,
		"post dapr/dapr#1":          false,
		"push research":             false,
		"account use work":          false,
		"resume":                    false,
	} {
		if ok, why := allows(strings.Fields(cmd)); ok != want {
			t.Errorf("projectDoorAllows(%q) = %v (%s), want %v", cmd, ok, why, want)
		}
	}

	control := controlDoorAllows(w)
	for cmd, want := range map[string]bool{
		"send proj pick this up":  true,
		"send other hello":        true,
		"send dapr-pr-1 hello":    false,
		"send -- dapr-pr-1 hello": false,
		"start -p more research":  false,
		"--json account":          false,
		"--json --refresh":        true,
		"next research":           false,
		"start research -p more":  false,
		"review dapr/dapr#2":      false,
		"review dapr/dapr#7":      true, // its project has no tasks: reached as before
		"review dapr/dapr#9":      true,
		"log dapr-pr-1":           true,
		"peek research":           true,
		"project add proj other":  true,
		"send dev hello":          false,
		"post dapr/dapr#1":        false,
		"start proj":              true,
		"start batch docs -p get-#1719-and-#1730-merged":                        false, // a project by hand
		"start batch docs -p look-at-https://github.com/o/r/pull/5-and-/pull/6": false,
		"start batch docs -p fix-#1719":                                         true,
		"start proj -p do-#1-and-#2":                                            true, // its manager
		"prep dapr/dapr#1 -- -x y":                                              false,
	} {
		ok, why := control(strings.Fields(cmd))
		if ok != want {
			t.Errorf("controlDoorAllows(%q) = %v (%s), want %v", cmd, ok, why, want)
		}
		if cmd == "send dapr-pr-1 hello" && !strings.Contains(why, "ws send proj") {
			t.Errorf("the refusal does not name the manager: %s", why)
		}
	}

	// The manager's list is its own rows.
	rs := []row{{Kind: "session", Workspace: "proj", Project: "proj"}, {Kind: "session", Workspace: "research"},
		{Kind: "github", PR: "dapr/dapr#1", Project: "proj"}, {Kind: "session", Workspace: "other"}, {Kind: "github", PR: "dapr/dapr#9"}}
	if got := onlyProject(rs, "proj", tasksOf(root, ps["proj"], st)); len(got) != 3 {
		t.Errorf("onlyProject kept %d rows: %+v", len(got), got)
	}

	// A project's pull request with a workspace of its own is that task's.
	live := func(ws string) bool { return ws == "dapr-pr-1" }
	own := owners(root, ps, ghCache{}, nil, map[string]prPulse{"dapr/dapr#1": {}, "dapr/dapr#2": {}}, live)
	// With no session there, its manager gets the change.
	if idle := owners(root, ps, ghCache{}, nil, map[string]prPulse{"dapr/dapr#1": {}}, nil); idle["dapr/dapr#1"] != "proj" {
		t.Errorf("owners with no task session: %v", idle)
	}
	if own["dapr/dapr#1"] != "dapr-pr-1" || own["dapr/dapr#2"] != "proj" {
		t.Errorf("owners: %v", own)
	}

	// What a task says reaches its manager once, and not what it said
	// before anyone was listening.
	now := time.Now()
	say := func(ws, state string, at int64) {
		if err := (declared{State: state, Line: "review staged", At: at}).save(filepath.Join(root, ws)); err != nil {
			t.Fatal(err)
		}
	}
	say("research", "review", 1)
	said := map[string]int64{}
	if evs := taskEvents(root, ps, st, said, now); len(evs) != 0 {
		t.Errorf("a task seen for the first time was reported: %v", evs)
	}
	say("research", "working", 2)
	if evs := taskEvents(root, ps, st, said, now); len(evs) != 0 {
		t.Errorf("a task that only works was reported: %v", evs)
	}
	say("research", "done", 3)
	evs := taskEvents(root, ps, st, said, now)
	if len(evs["proj"]) != 1 || evs["proj"][0].PR != "research" || !evs["proj"][0].Task {
		t.Fatalf("taskEvents = %v", evs)
	}
	if again := taskEvents(root, ps, st, said, now); len(again) != 0 {
		t.Errorf("told twice: %v", again)
	}
	msg := wakeText(append(evs["proj"], prEvent{PR: "o/r#1", What: "CI failed", URL: "u"}))
	if !strings.Contains(msg, "Changes in your project") || !strings.Contains(msg, `research says done: "review staged"`) || !strings.Contains(msg, "Changes on your pull requests") {
		t.Errorf("wakeText = %s", msg)
	}

	// What a project that is gone left behind is free, and can be dropped.
	if err := os.Remove(filepath.Join(root, "proj", "PROJECT.md")); err != nil {
		t.Fatal(err)
	}
	if err := setTasks(w, "solo", []string{"research"}, true); err != nil {
		t.Errorf("a task of a project that is gone was not free: %s", err)
	}
	write("proj", "# Fairness\n")
	if err := setTasks(w, "proj", []string{"research"}, true); err == nil {
		t.Error("a task of solo was given to proj")
	}
	if err := setTasks(w, "solo", []string{"research"}, false); err != nil {
		t.Fatal(err)
	}
	if err := setTasks(w, "proj", []string{"research"}, true); err != nil {
		t.Fatal(err)
	}
	ps = readProjects(root)
	// A task that became a project is no task.
	write("research", "# Its own\n")
	st, _ = loadState(w.statePath)
	if got := tasksOf(root, ps["proj"], st); slices.Contains(got, "research") {
		t.Errorf("a project is listed as a task: %v", got)
	}
	if err := os.Remove(filepath.Join(root, "research", "PROJECT.md")); err != nil {
		t.Fatal(err)
	}

	// Taken out again, it is no task.
	if err := setTasks(w, "proj", []string{"research"}, false); err != nil {
		t.Fatal(err)
	}
	st, _ = loadState(w.statePath)
	if managerOf(root, "research", ps, st) != "" {
		t.Error("research is still a task after ws project drop")
	}
}

// The Inbox says which project each line's work is part of.
func TestInboxProject(t *testing.T) {
	now := time.Now()
	rs := []row{
		{Kind: "session", Workspace: "dapr-pr-1", State: "idle", Level: act, Since: now, Line: "review staged", TaskOf: "fairness"},
		{Kind: "session", Workspace: "alone", State: "idle", Level: act, Since: now, Line: "a question"},
		{Kind: "github", PR: "dapr/dapr#2", Level: act, Since: now, Project: "fairness", Reason: "review requested"},
	}
	lines, _ := screen{now: now, width: 120}.inbox(rs, nil)
	page := strings.Join(lines, "\n")
	for _, l := range lines {
		named := strings.Contains(l, "fairness")
		switch {
		case strings.Contains(l, "dapr-pr-1"), strings.Contains(l, "dapr/dapr#2"):
			if !named {
				t.Errorf("no project on: %q\n%s", l, page)
			}
		case strings.Contains(l, "alone") && named:
			t.Errorf("a project on a row of none: %q", l)
		}
	}
	if !strings.Contains(page, "dapr-pr-1") || !strings.Contains(page, "dapr/dapr#2") {
		t.Fatalf("rows missing:\n%s", page)
	}
	t.Log("\n" + page)
}

// z takes a row off the Inbox at once, and it stays off when the list is
// read again before ws snooze has recorded it.
func TestSnoozeAtOnce(t *testing.T) {
	now := time.Now()
	rs := []row{{Kind: "session", Workspace: "a", State: "idle", Level: act, Since: now}, {Kind: "session", Workspace: "b", State: "idle", Level: act, Since: now}}
	m := ui{w: world{statePath: filepath.Join(t.TempDir(), "state.json")}, width: 100, height: 30, now: now, loaded: true, view: "inbox", rs: rs}
	m.render()
	m.sel = "a"
	m.render()
	next, _ := m.key("z")
	m = next.(ui)
	if page := strings.Join(m.lines, "\n"); strings.Contains(page, "look  a") || !strings.Contains(page, "look  b") {
		t.Fatalf("after z:\n%s", page)
	}
	// The snapshot read a moment later does not know of it yet.
	next, _ = m.Update(rowsMsg{rs: rs, now: now})
	m = next.(ui)
	if m.rs[0].Level != quiet || m.rs[1].Level != act {
		t.Errorf("read again: %v %v", m.rs[0].Level, m.rs[1].Level)
	}
	// Later the rows are as ws reads them.
	if got := m.snooze(rs, now.Add(time.Minute)); got[0].Level != act {
		t.Error("a snooze from the list outlived its short while")
	}
}

// Back from a command on a row, the cursor keeps its place in the list
// when the row moves down, until a key is pressed.
func TestCursorKeepsItsPlace(t *testing.T) {
	now := time.Now()
	rs := []row{
		{Kind: "session", Workspace: "a", State: "idle", Level: act, Since: now.Add(-time.Hour), Do: "post"},
		{Kind: "session", Workspace: "b", State: "idle", Level: act, Since: now, Do: "decide"},
		{Kind: "session", Workspace: "c", State: "idle", Level: act, Since: now},
	}
	m := ui{w: world{statePath: filepath.Join(t.TempDir(), "state.json")}, width: 100, height: 30, now: now, loaded: true, view: "inbox", rs: rs}
	m.render()
	first := m.order[0]
	m.sel = first
	m.hold = 1 // as Enter on it sets, before its command runs
	next, _ := m.Update(noteMsg(""))
	m = next.(ui)
	// Its step done, the row sorts to the end.
	moved := slices.Clone(rs)
	for i := range moved {
		if rowKey(moved[i]) == first {
			moved[i].Do, moved[i].Since = "", now
		}
	}
	slices.Reverse(moved)
	next, _ = m.Update(rowsMsg{rs: moved, now: now})
	m = next.(ui)
	if m.order[0] == first {
		t.Skipf("the row did not move: %v", m.order)
	}
	if m.sel != m.order[0] {
		t.Errorf("the cursor went with its row: on %q, the list starts %v", m.sel, m.order)
	}
	// A key lets it go: down moves from there.
	next, _ = m.key("j")
	m = next.(ui)
	if m.hold != 0 || m.sel != m.order[1] {
		t.Errorf("after j: hold %d, on %q of %v", m.hold, m.sel, m.order)
	}
}

// The filter finds a task by its project's name, as its line shows it.
func TestFilterByProject(t *testing.T) {
	now := time.Now()
	rs := []row{
		{Kind: "session", Workspace: "dapr-pr-1", State: "idle", Level: act, Since: now, TaskOf: "fairness"},
		{Kind: "session", Workspace: "alone", State: "idle", Level: act, Since: now},
	}
	m := ui{w: world{statePath: filepath.Join(t.TempDir(), "state.json")}, width: 100, height: 30, now: now, loaded: true, view: "inbox", rs: rs, filter: "fairn"}
	m.render()
	if len(m.shown) != 1 || m.shown[0].Workspace != "dapr-pr-1" {
		t.Errorf("filtered by project: %+v", m.shown)
	}
}

// On the Projects tab, Enter goes into a project and lists its manager,
// tasks and pull requests; Esc goes back to the projects.
func TestProjectFromInside(t *testing.T) {
	now := time.Now()
	rs := []row{
		{Kind: "session", Workspace: "fairness", Project: "fairness", State: "idle", Level: quiet, Since: now, Lead: true},
		{Kind: "session", Workspace: "dapr-pr-1", State: "idle", Level: act, Since: now, TaskOf: "fairness"},
		{Kind: "github", PR: "dapr/dapr#2", Level: act, Since: now, Project: "fairness", Parent: "fairness"},
		{Kind: "session", Workspace: "alone", State: "idle", Level: act, Since: now},
	}
	views := []projectView{{Name: "fairness", Goal: "Fair queues"}}
	m := ui{w: world{statePath: filepath.Join(t.TempDir(), "state.json")}, width: 100, height: 30, now: now, loaded: true, view: "projects", rs: rs, views: views}
	m.render()
	next, cmd := m.key("enter")
	m = next.(ui)
	page := strings.Join(m.lines, "\n")
	if cmd != nil || m.inProject != "fairness" {
		t.Fatalf("enter: in %q, ran a command: %v\n%s", m.inProject, cmd != nil, page)
	}
	for _, want := range []string{"Fair queues", "MANAGER", "TASKS", "dapr-pr-1", "PULL REQUESTS", "dapr/dapr#2"} {
		if !strings.Contains(page, want) {
			t.Errorf("missing %q in:\n%s", want, page)
		}
	}
	if strings.Contains(page, "alone") {
		t.Errorf("a row of no project is listed:\n%s", page)
	}
	if len(m.order) != 3 || m.sel != m.order[0] {
		t.Errorf("rows to select: %v, on %q", m.order, m.sel)
	}
	// Enter on a row inside opens it.
	if _, cmd := m.key("enter"); cmd == nil {
		t.Error("enter inside the project did nothing")
	}
	next, _ = m.key("esc")
	m = next.(ui)
	if m.inProject != "" || !strings.Contains(m.sel, "fairness") {
		t.Errorf("esc: in %q, on %q", m.inProject, m.sel)
	}
}

// A project made for a batch of pull requests names them as its first
// wave, so their workspaces are its tasks from the start.
func TestNewProjectWithPulls(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, "sandbox", "workspace")
	for _, d := range []string{"round", "docs-pr-1719"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	w := world{root: root, statePath: filepath.Join(home, "sandbox", ".ws", "state.json")}
	if err := newProject(root, "round", "Review Marc's docs", []string{"diagridio/docs#1719", "diagridio/docs#1730"}, false); err != nil {
		t.Fatal(err)
	}
	if err := setManagers(w, []string{"round"}, true); err != nil {
		t.Fatal(err)
	}
	p := readProjects(root)["round"]
	if len(p.Waves) != 1 || len(p.Waves[0].PRs) != 2 {
		t.Fatalf("waves: %+v", p.Waves)
	}
	st, _ := loadState(w.statePath)
	if got := tasksOf(root, p, st); !slices.Equal(got, []string{"docs-pr-1719"}) {
		t.Errorf("tasks: %v", got)
	}
	// Control is then sent to the manager for them.
	if ok, why := controlDoorAllows(w)(strings.Fields("prep diagridio/docs#1730")); ok || !strings.Contains(why, "ws send round") {
		t.Errorf("control prep of a pull request of the project: %v %s", ok, why)
	}
}

// The phone pages show which project a row's work is part of, a page for
// a project from the inside, and send a review round to its manager.
func TestPhoneProjects(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, "sandbox", "workspace")
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	now := time.Now()
	rs := []row{
		{Kind: "session", SessionID: "m", Workspace: "fairness", Sandbox: "fairness", Project: "fairness", State: "idle", Level: quiet, Since: now, Lead: true},
		{Kind: "session", SessionID: "t", Workspace: "dapr-pr-1", Sandbox: "dapr-pr-1", State: "idle", Level: act, Since: now, Line: "review staged", TaskOf: "fairness"},
		{Kind: "github", PR: "dapr/dapr#2", Level: act, Since: now, Project: "fairness", Parent: "fairness", Reason: "review requested"},
		{Kind: "session", SessionID: "a", Workspace: "alone", Sandbox: "alone", State: "idle", Level: act, Since: now, Line: "a question"},
	}
	writeSnapshot(snapshot{At: now, Rows: rs, Views: []projectView{{Name: "fairness", Goal: "Fair queues"}}})
	var ran [][]string
	s := &server{w: world{root: root, statePath: filepath.Join(home, "state.json")}, token: "tok", run: func(args ...string) (string, error) {
		ran = append(ran, args)
		return "", nil
	}}
	get := func(path string) string {
		rec := httptest.NewRecorder()
		s.list(rec, httptest.NewRequest("GET", path, nil))
		return rec.Body.String()
	}
	card := func(page, name string) string { // the card of a row, to its end
		i := strings.Index(page, `<span class="name">`+name+`</span>`)
		if i < 0 {
			return ""
		}
		rest := page[i:]
		return rest[:strings.Index(rest, "</a>")]
	}

	// The tab bar: where the work is first.
	inbox := get("/")
	if a, b, c := strings.Index(inbox, ">Inbox</a>"), strings.Index(inbox, ">Projects</a>"), strings.Index(inbox, ">Control</a>"); a < 0 || a > b || b > c || c > strings.Index(inbox, ">Progress</a>") {
		t.Errorf("tab order: Inbox %d, Projects %d, Control %d", a, b, c)
	}
	if c := card(inbox, "dapr-pr-1"); !strings.Contains(c, `<span class="pill m">fairness</span>`) {
		t.Errorf("the task's card has no project: %s", c)
	}
	if c := card(inbox, "alone"); c == "" || strings.Contains(c, "fairness") {
		t.Errorf("the card of a row of no project: %q", c)
	}

	// The Projects tab leads into the project, not to its session.
	if page := get("/?v=projects"); !strings.Contains(page, `href="/?v=projects&amp;p=fairness"`) {
		t.Errorf("no link into the project:\n%s", page[strings.Index(page, `id="list"`):])
	}
	in := get("/?v=projects&p=fairness")
	for _, want := range []string{"Fair queues", "MANAGER", "TASKS", `<span class="name">dapr-pr-1</span>`, "PULL REQUESTS", `<span class="name">dapr/dapr#2</span>`, "Message the manager of fairness", "‹ Projects"} {
		if !strings.Contains(in, want) {
			t.Errorf("the project's page lacks %q", want)
		}
	}
	if strings.Contains(in, `<span class="name">alone</span>`) || strings.Contains(in, "esc back") {
		t.Error("the project's page lists a row of no project, or the terminal's hint")
	}
	if page := get("/?v=projects&p=nonesuch"); !strings.Contains(page, `href="/?v=projects&amp;p=fairness"`) {
		t.Error("an unknown project did not fall back to the list of projects")
	}

	// A task's page says whose it is, with the way there; a manager's
	// lists its tasks.
	row := func(k string) string {
		rec := httptest.NewRecorder()
		s.rowPage(rec, httptest.NewRequest("GET", "/row?k="+url.QueryEscape(k), nil))
		return rec.Body.String()
	}
	task := row(rowKey(rs[1]))
	if !strings.Contains(task, `href="/?v=projects&amp;p=fairness"`) || !strings.Contains(task, "A task of fairness") {
		t.Errorf("the task's page:\n%s", task[strings.Index(task, "<main>"):])
	}
	if mgr := row(rowKey(rs[0])); !strings.Contains(mgr, "Its tasks") || !strings.Contains(mgr, `<span class="name">dapr-pr-1</span>`) {
		t.Error("the manager's page does not list its tasks")
	}
	if pr := row(rowKey(rs[2])); !strings.Contains(pr, "Ask its manager for a review round") {
		t.Error("a managed project's pull request offers a plain review round")
	}

	// In the grouped view a task is under its project, and a note about
	// it names the project.
	lines, _ := screen{now: now, width: 100, view: "tree", views: []projectView{{Name: "fairness"}}}.grouped(rs, nil)
	page := strings.Join(lines, "\n")
	if at, other := strings.Index(page, "dapr-pr-1"), strings.Index(page, "OTHER"); at < 0 || (other >= 0 && at > other) {
		t.Errorf("the task is not under its project:\n%s", page)
	}
	if got := withProject("dapr-pr-1", "review staged", rs); got != "fairness · review staged" {
		t.Errorf("withProject = %q", got)
	}
	if got := withProject("alone", "a question", rs); got != "a question" {
		t.Errorf("withProject for a row of no project = %q", got)
	}
}

// A review round the user asks for on a pull request of a project with
// tasks is the manager's to hand out.
func TestManagerOfPR(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, "sandbox", "workspace")
	for _, d := range []string{"round", "docs-pr-1719", "solo"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	w := world{root: root, statePath: filepath.Join(home, "sandbox", ".ws", "state.json")}
	if err := newProject(root, "round", "Docs", []string{"diagridio/docs#1719", "diagridio/docs#1730"}, false); err != nil {
		t.Fatal(err)
	}
	if err := newProject(root, "solo", "Alone", []string{"o/r#7"}, false); err != nil {
		t.Fatal(err)
	}
	if err := setManagers(w, []string{"round", "solo"}, true); err != nil {
		t.Fatal(err)
	}
	ps := readProjects(root)
	st, _ := loadState(w.statePath)
	for pr, want := range map[string]string{"diagridio/docs#1719": "round", "diagridio/docs#1730": "round", "o/r#7": "", "o/r#8": ""} {
		if got := managerOfPR(root, pr, ps, st); got != want {
			t.Errorf("managerOfPR(%s) = %q, want %q", pr, got, want)
		}
	}
}

// A project made a manager while its sandbox runs is restarted for its
// door, once, and not while the door is there.
func TestNeedsDoor(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	root := t.TempDir()
	for _, d := range []string{"proj", "plain"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "proj", "PROJECT.md"), []byte("# Goal\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	h := holder{Name: "proj", Workspace: "proj"}
	if needsDoor(root, h, state{}, now) {
		t.Error("a project nobody made a manager is restarted for a door")
	}
	st := state{Managers: map[string]bool{"proj": true, "plain": true}}
	if !needsDoor(root, h, st, now) {
		t.Error("a manager with no door is left as it is")
	}
	if needsDoor(root, holder{Name: "plain", Workspace: "plain"}, st, now) {
		t.Error("a workspace with no PROJECT.md is restarted for a door")
	}
	st.Reloaded = map[string]reloaded{"proj": {At: now.Add(-time.Minute).UnixMilli()}}
	if needsDoor(root, h, st, now) {
		t.Error("restarted a minute ago, and again")
	}
	st.Reloaded = nil
	sock := projectDoorPath(filepath.Join(root, "proj"))
	if err := os.MkdirAll(filepath.Dir(sock), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if needsDoor(root, h, st, now) {
		t.Error("a manager with its door is restarted")
	}
}

// The list's own options, in any mix, only read: control runs them
// without asking, and the door lets nothing else ride along with them.
func TestListOptionsOnlyRead(t *testing.T) {
	for cmd, want := range map[string]bool{
		"-1 -s":          true,
		"-1 -a -w":       true,
		"-p":             true,
		"--json -a":      true,
		"--refresh -1":   true,
		"-1 send x hi":   false,
		"-s kill x":      false,
		"-a project new": false,
	} {
		if ok, why := doorAllows(strings.Fields(cmd)); ok != want {
			t.Errorf("doorAllows(%q) = %v (%s), want %v", cmd, ok, why, want)
		}
	}
}

// w lays the Working list over any view: only the rows in a turn, the one
// that has worked longest first, whatever "sessions only" hides; w or esc
// goes back to the view it came from.
func TestWorkingList(t *testing.T) {
	now := time.Now()
	rs := []row{
		{Kind: "session", Workspace: "asks", State: "idle", Level: act, Since: now},
		{Kind: "session", Workspace: "new", State: "busy", Level: working, Since: now.Add(-time.Minute)},
		{Kind: "session", Workspace: "long", State: "busy", Level: working, Since: now.Add(-time.Hour), TaskOf: "fairness"},
		{Kind: "session", Workspace: "rests", State: "-", Level: quiet, Since: now},
	}
	m := ui{w: world{statePath: filepath.Join(t.TempDir(), "state.json")}, width: 100, height: 30, now: now, loaded: true, view: "inbox", rs: rs, sessions: true}
	m.render()
	next, _ := m.key("w")
	m = next.(ui)
	page := strings.Join(m.lines, "\n")
	if m.view != "working" || !strings.Contains(page, "2 working") || strings.Contains(page, "asks") || strings.Contains(page, "rests") {
		t.Fatalf("after w (view %q):\n%s", m.view, page)
	}
	if long, short := strings.Index(page, "long"), strings.Index(page, "new"); long < 0 || short < long || !strings.Contains(page, "fairness") {
		t.Fatalf("not longest first, or no project:\n%s", page)
	}
	if !strings.Contains(m.View(), "w Working 2") {
		t.Errorf("the tab bar does not count them:\n%s", m.View())
	}
	for _, k := range []string{"w", "esc"} {
		back, _ := m.key(k)
		if got := back.(ui); got.view != "inbox" {
			t.Errorf("%s left the view at %q", k, got.view)
		}
	}
	t.Log("\n" + page)
}

// A project's session that is in a turn is on the Working list although
// its row was raised for a pull request that needs the user.
func TestWorkingListRaised(t *testing.T) {
	now := time.Now()
	rs := []row{{Kind: "session", Workspace: "proj", State: "busy", Level: yours, Raised: true, RaisedSince: now.Add(-48 * time.Hour), Since: now.Add(-5 * time.Minute), Project: "proj", Lead: true}}
	got := workingOf(rs)
	if len(got) != 1 {
		t.Fatalf("a busy manager is not listed: %+v", got)
	}
	lines, _ := screen{now: now, width: 100, view: "working"}.layoutRows(got, nil)
	if page := strings.Join(lines, "\n"); !strings.Contains(page, "5m") || strings.Contains(page, "2d") {
		t.Fatalf("its age is not its session's:\n%s", page)
	}
}
