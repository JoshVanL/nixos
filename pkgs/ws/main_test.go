package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAlive(t *testing.T) {
	const own = "pid:[1]"
	nsStart := map[string]int64{"pid:[2]": 3000} // oldest process started at 3000
	procStart := func(pid int) string {
		if pid == 10 {
			return "500"
		}
		return ""
	}
	for name, tc := range map[string]struct {
		s    session
		want bool
	}{
		"host, running":    {session{PID: 10, ProcStart: "500", PidDomain: "linux:abc:pid:[1]"}, true},
		"host, pid reused": {session{PID: 10, ProcStart: "499", PidDomain: "linux:abc:pid:[1]"}, false},
		"host, gone":       {session{PID: 11, ProcStart: "500", PidDomain: "linux:abc:pid:[1]"}, false},
		"sandbox, open":    {session{StartedAt: 3500, PidDomain: "linux::pid:[2]"}, true},
		"sandbox, closed":  {session{StartedAt: 3500, PidDomain: "linux::pid:[3]"}, false},
		// A closed sandbox's session, whose namespace ID a newer sandbox got.
		"sandbox, id reused": {session{StartedAt: 1500, PidDomain: "linux::pid:[2]"}, false},
	} {
		if got := alive(tc.s, own, nsStart, procStart); got != tc.want {
			t.Errorf("%s: got %v, want %v", name, got, tc.want)
		}
	}
}

func TestHandover(t *testing.T) {
	task, next := parseHandover("\n# Handover: fix the thing\n\nbody\nNext: run the tests\nNext: ignored\n")
	if task != "fix the thing" || next != "run the tests" {
		t.Errorf("got %q, %q", task, next)
	}

	path := filepath.Join(t.TempDir(), "HANDOVER.md")
	for _, next := range []string{"first", "second"} {
		if err := setNext(path, "my-ws", next); err != nil {
			t.Fatal(err)
		}
	}
	b, _ := os.ReadFile(path)
	if want := "# my-ws\n\nNext: second\n"; string(b) != want {
		t.Errorf("got %q, want %q", b, want)
	}
}

func TestRows(t *testing.T) {
	root := t.TempDir()
	for _, ws := range []string{"busy-ws", "waiting-ws", "shell-ws", "quiet-ws", "parked-ws", "old-ws"} {
		if err := os.Mkdir(filepath.Join(root, ws), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	old := now.Add(-2 * recent)
	if err := os.Chtimes(filepath.Join(root, "old-ws"), old, old); err != nil {
		t.Fatal(err)
	}

	got := rows(root,
		[]session{
			{SessionID: "a", Cwd: filepath.Join(root, "busy-ws", "repo"), Name: "busy-ws", Status: "busy", PidDomain: "linux::pid:[7]"},
			{SessionID: "b", Cwd: filepath.Join(root, "waiting-ws"), Name: "ask", Status: "waiting"},
			{SessionID: "g", Cwd: filepath.Join(root, "shell-ws"), Name: "shell-ws", Status: "shell"},
		},
		[]job{
			{SessionID: "b", Cwd: filepath.Join(root, "waiting-ws"), State: "blocked"}, // already a live session
			{SessionID: "c", Cwd: "/elsewhere", Name: "bg", State: "blocked"},
			{SessionID: "d", Cwd: "/dismissed", Name: "old", State: "blocked", StartedAt: 100},
			{SessionID: "e", Cwd: "/dismissed", Name: "new", State: "blocked", StartedAt: 300},
			{SessionID: "f", Cwd: filepath.Join(root, "parked-ws"), Name: "old", State: "blocked", StartedAt: 100},
		},
		[]holder{
			{Name: "busy-ws", NS: "pid:[7]", Dir: filepath.Join(root, "busy-ws")},
			{Name: "quiet-ws", NS: "pid:[8]", Dir: filepath.Join(root, "quiet-ws"), Attached: true},
		},
		state{Parked: map[string]int64{"parked-ws": 200, "/dismissed": 200}}, now)

	want := []row{
		{State: "waiting", Workspace: "waiting-ws", Session: "ask"},
		{State: "blocked", Workspace: "/dismissed", Session: "new"},
		{State: "blocked", Workspace: "/elsewhere", Session: "bg"},
		{State: "idle+shell", Workspace: "shell-ws"},
		{State: "busy", Workspace: "busy-ws", Sandbox: "busy-ws"},
		{State: "no-claude", Workspace: "quiet-ws", Sandbox: "quiet-ws"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d rows, want %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		if got[i].State != want[i].State || got[i].Workspace != want[i].Workspace || got[i].Session != want[i].Session || got[i].Sandbox != want[i].Sandbox ||
			got[i].Attached != (want[i].Sandbox == "quiet-ws") {
			t.Errorf("row %d: got %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestWatcher(t *testing.T) {
	root := t.TempDir()
	w := &watcher{root: root, status: map[string]string{}, unseen: map[string]bool{}}
	now := time.Date(2026, 12, 5, 14, 2, 0, 0, time.UTC)
	sess := func(id, ws, status string) session {
		return session{SessionID: id, Cwd: filepath.Join(root, ws), Name: ws, Status: status}
	}

	// Sessions already stopped when the watcher starts are not news.
	if notes := w.step([]session{sess("a", "one", "idle"), sess("b", "two", "busy"), sess("c", "three", "busy")}, ""); len(notes) != 0 {
		t.Fatalf("got %v", notes)
	}
	if got := w.bar(now); got != "Saturday 2026/12/05 14:02" {
		t.Errorf("got %q", got)
	}

	// Two stops, but the user is looking at one of them.
	notes := w.step([]session{sess("a", "one", "idle"), sess("b", "two", "waiting"), sess("c", "three", "idle")}, "three")
	if len(notes) != 1 || notes[0] != "two needs input" {
		t.Errorf("got %v", notes)
	}
	if got := w.bar(now); got != "1 waiting | Saturday 2026/12/05 14:02" {
		t.Errorf("got %q", got)
	}

	// No repeat while it stays stopped; focusing its window clears it.
	if notes := w.step([]session{sess("b", "two", "waiting")}, ""); len(notes) != 0 {
		t.Errorf("got %v", notes)
	}
	w.step([]session{sess("b", "two", "waiting")}, "two")
	if got := w.bar(now); got != "Saturday 2026/12/05 14:02" {
		t.Errorf("got %q", got)
	}

	// Unnamed sessions, in a workspace and outside the workspaces.
	w.step([]session{{SessionID: "d", Cwd: filepath.Join(root, "four"), Status: "busy"}, {SessionID: "e", Cwd: "/tmp/x", Status: "busy"}}, "")
	notes = w.step([]session{{SessionID: "d", Cwd: filepath.Join(root, "four"), Status: "idle"}, {SessionID: "e", Cwd: "/tmp/x", Status: "idle"}}, "")
	if len(notes) != 2 || notes[0] != "four finished" || notes[1] != "/tmp/x finished" {
		t.Errorf("got %q", notes)
	}
}

func TestParkKey(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "ws1"), 0o755); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	t.Chdir(outside)
	for in, want := range map[string]string{
		"ws1":                          "ws1",
		"ws1/":                         "ws1",
		filepath.Join(root, "ws1", ""): "ws1",
		outside + "/":                  resolve(outside),
		".":                            resolve(outside),
		"../" + filepath.Base(outside): resolve(outside),
	} {
		if got := parkKey(root, in); got != want {
			t.Errorf("parkKey(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestPrintTable(t *testing.T) {
	now := time.Now()
	rs := []row{
		{State: "idle", Workspace: "ws1", Sandbox: "ws1-2", Task: strings.Repeat("t", 80), Branches: "dapr:x", Last: now},
		{State: "-", Workspace: "ws2", Session: "named", Last: now},
	}
	var b strings.Builder
	printTable(&b, rs, false, 50, now)
	lines := strings.Split(strings.TrimSpace(b.String()), "\n")
	if !strings.HasPrefix(lines[0], "STATE") || strings.Contains(lines[0], "NEXT") || strings.Contains(lines[0], "BRANCH") {
		t.Errorf("header: %q", lines[0])
	}
	for _, l := range lines {
		if n := len([]rune(l)); n > 50 {
			t.Errorf("line is %d wide: %q", n, l)
		}
	}
	// The sandbox's name, since the commands take that; the session name
	// stands in for a missing task.
	if !strings.Contains(lines[1], "ws1-2") || !strings.Contains(lines[2], "named") {
		t.Errorf("rows: %q", lines[1:])
	}

	b.Reset()
	printTable(&b, rs, true, 50, now)
	if !strings.Contains(b.String(), "BRANCH") || !strings.Contains(b.String(), strings.Repeat("t", 80)) {
		t.Errorf("wide: %q", b.String())
	}
}
