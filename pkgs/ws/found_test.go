package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// What a task found goes to its manager once, tidied; what a session of no
// project found is kept for the list; a file ws cannot trust is read with
// care.
func TestFound(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, "sandbox", "workspace")
	statePath := filepath.Join(home, "sandbox", ".ws", "state.json")
	for _, d := range []string{"proj", "task", "alone", "tricky"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "proj", "PROJECT.md"), []byte("# Goal\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	st := state{Managers: map[string]bool{"proj": true}, Tasks: map[string]string{"task": "proj"}}
	ps := readProjects(root)
	now := time.Now()

	if err := addFinding(filepath.Join(root, "task"), "", "", now); err == nil {
		t.Error("an empty finding was taken")
	}
	if err := addFinding(filepath.Join(root, "task"), "x", "not a pr", now); err == nil {
		t.Error("a pull request that is none was taken")
	}
	if err := addFinding(filepath.Join(root, "task"), "the retry test is flaky:\n 2 of 10 runs\x1b[2J fail", "https://github.com/o/r/pull/7", now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := addFinding(filepath.Join(root, "alone"), strings.Repeat("long ", 200), "", now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	// A file written by hand: a link out of the workspace, a time in the
	// future, a line that is no JSON.
	outside := filepath.Join(home, "secret.jsonl")
	if err := os.WriteFile(outside, []byte(`{"at":1,"what":"not for the list"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "tricky", ".ws"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, foundFile(filepath.Join(root, "tricky"))); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(foundFile(filepath.Join(root, "alone")), os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("not json\n" + `{"at":99999999999999,"what":"from the future"}` + "\n")
	f.Close()

	seen := map[string]int64{}
	// While the manager does not run, the task's finding is the user's.
	if early, eevs := gatherFound(root, ps, st, map[string]int64{}, now, func(string) string { return reachLater }); len(early) != 2 || len(eevs) != 0 {
		t.Fatalf("with the manager not running: %+v %+v", early, eevs)
	}
	// A manager that is not to be woken: its task's finding is the user's.
	never, nevs := gatherFound(root, ps, st, map[string]int64{}, now, func(string) string { return reachNever })
	if len(never) != 2 || len(nevs) != 0 {
		t.Fatalf("with the manager not to be woken: %+v %+v", never, nevs)
	}
	var in intakeList
	if !in.takeIn(nil, never, now) || len(in.Items) != 2 {
		t.Fatalf("both belong on the intake list: %+v", in.Items)
	}
	// A pipe where the file should be is passed over, not waited on.
	if err := os.MkdirAll(filepath.Join(root, "pipe", ".ws"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(foundFile(filepath.Join(root, "pipe")), 0o644); err != nil {
		t.Fatal(err)
	}
	found, evs := gatherFound(root, ps, st, seen, now, nil)
	if len(found) != 2 {
		t.Fatalf("found: %+v", found)
	}
	for _, fd := range found {
		switch fd.Workspace {
		case "task":
			if fd.Project != "proj" || fd.PR != "o/r#7" || strings.ContainsAny(fd.What, "\n\x1b") || !strings.Contains(fd.What, "flaky: 2 of 10") {
				t.Errorf("the task's: %+v", fd)
			}
		case "alone":
			if fd.Project != "" || len([]rune(fd.What)) > foundMax {
				t.Errorf("the lone one: project %q, %d characters", fd.Project, len([]rune(fd.What)))
			}
		default:
			t.Errorf("taken from %s: %+v", fd.Workspace, fd)
		}
	}
	if len(evs) != 1 || len(evs["proj"]) != 1 || evs["proj"][0].PR != "task" || !strings.Contains(evs["proj"][0].What, "flaky") || !strings.Contains(evs["proj"][0].What, "Backlog") {
		t.Fatalf("the manager is told: %+v", evs)
	}
	// Once only.
	if again, evs := gatherFound(root, ps, st, seen, now.Add(time.Minute), nil); len(again) != 0 || len(evs) != 0 {
		t.Fatalf("taken twice: %+v", again)
	}
	if err := saveFound(foundPath(statePath), found); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	printFound(&out, loadFound(foundPath(statePath), time.Time{}), now)
	if page := out.String(); !strings.Contains(page, "task (proj)") || !strings.Contains(page, "o/r#7") || strings.Contains(page, "not for the list") {
		t.Fatalf("the list:\n%s", page)
	}
	trimFound(foundPath(statePath), now.Add(foundKeep+time.Hour))
	if left := loadFound(foundPath(statePath), time.Time{}); len(left) != 0 {
		t.Fatalf("after the trim: %+v", left)
	}
}

// A project's backlog is counted from its PROJECT.md; the doors only list.
func TestFoundBacklogAndDoors(t *testing.T) {
	p := parseProject("docs", "# Goal\n\n## Waves\n\n- [ ] 1. A: o/r#1\n\n## Backlog\n\n- [ ] the README says v1 (found by pr-1)\n- [x] flaky test, given to pr-2\n- a plain item\n\n## Notes\n\n- not a backlog item\n")
	if p.Backlog != 2 || len(p.Waves) != 1 {
		t.Fatalf("backlog %d, waves %d", p.Backlog, len(p.Waves))
	}
	var b bytes.Buffer
	printProject(&b, p.view(nil), screen{})
	if !strings.Contains(b.String(), "Backlog: 2 things") {
		t.Errorf("the project page:\n%s", b.String())
	}
	for _, allows := range []func([]string) (bool, string){doorAllows, devDoorAllows} {
		for _, args := range [][]string{{"found"}, {"found", "--json"}} {
			if ok, why := allows(args); !ok {
				t.Errorf("%v refused: %s", args, why)
			}
		}
		for _, args := range [][]string{{"found", "a thing"}, {"found", "--pr", "o/r#1", "x"}} {
			if ok, _ := allows(args); ok {
				t.Errorf("%v let through", args)
			}
		}
	}
}

// A long file is read from its end, an overlong line is passed over, and a
// workspace's findings of one look are told to its manager together.
func TestFoundLongFile(t *testing.T) {
	root := filepath.Join(t.TempDir(), "workspace")
	dir := filepath.Join(root, "task")
	if err := os.MkdirAll(filepath.Join(dir, ".ws"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "proj"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "proj", "PROJECT.md"), []byte("# Goal\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	var b strings.Builder
	for i := 0; b.Len() < foundRead+50000; i++ {
		fmt.Fprintf(&b, `{"at":%d,"what":"old %d"}`+"\n", now.Add(-time.Hour).UnixMilli()+int64(i), i)
	}
	fmt.Fprintf(&b, `{"at":%d,"what":"%s"}`+"\n", now.UnixMilli()-3, strings.Repeat("x", 70<<10))
	fmt.Fprintf(&b, `{"at":%d,"what":"new one","pr":"%s/r#1"}`+"\n", now.UnixMilli()-2, strings.Repeat("o", 300))
	fmt.Fprintf(&b, `{"at":%d,"what":"new two"}`+"\n", now.UnixMilli()-1)
	if err := os.WriteFile(foundFile(dir), []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	got := readFindings(dir, now.Add(-time.Minute).UnixMilli(), now)
	if len(got) != 2 || got[0].What != "new one" || got[0].PR != "" || got[1].What != "new two" {
		t.Fatalf("from a long file: %+v", got)
	}
	st := state{Managers: map[string]bool{"proj": true}, Tasks: map[string]string{"task": "proj"}}
	_, evs := gatherFound(root, readProjects(root), st, map[string]int64{"task": now.Add(-time.Minute).UnixMilli()}, now, nil)
	if len(evs["proj"]) != 1 || !strings.Contains(evs["proj"][0].What, `"new one"; "new two"`) {
		t.Fatalf("told together: %+v", evs)
	}
}

// Filing is let through inside a sandbox; listing is not.
func TestFoundInSandbox(t *testing.T) {
	for _, c := range []struct {
		name  string
		nargs int
		want  bool
	}{{"found", 1, true}, {"found", 0, false}, {"status", 2, true}, {"note", 1, true}, {"intake", 1, false}, {"send", 2, false}, {"help", 0, true}} {
		if got := inSandbox(c.name, c.nargs); got != c.want {
			t.Errorf("ws %s with %d arguments in a sandbox: %v", c.name, c.nargs, got)
		}
	}
}
