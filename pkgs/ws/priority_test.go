package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// What comes first: what the user set stands, on a row or through its
// project; else what ws works out from the tracker, from a person kept
// waiting and from work that other work waits on.
func TestPrioritise(t *testing.T) {
	now := time.Now()
	old := now.Add(-48 * time.Hour)
	rs := []row{
		{Kind: "session", Workspace: "pq", Sandbox: "pq", Project: "pq", Lead: true, Level: act, Since: now},
		{Kind: "github", PR: "o/r#1", Project: "pq", Level: turn, Since: now},
		{Kind: "github", PR: "o/r#2", Project: "pq", Level: turn, Since: now},
		{Kind: "github", PR: "o/x#9", Level: turn, Since: old},
		{Kind: "github", PR: "o/x#10", Level: yours, State: "ci-fail", Since: old},
		{Kind: "session", Workspace: "lin", Sandbox: "lin", Level: act, Since: now},
		{Kind: "github", PR: "o/base#1", Level: waiting, Since: now},
		{Kind: "github", PR: "o/top#2", Level: turn, Since: now},
		{Kind: "session", Workspace: "low", Sandbox: "low", Level: act, Since: old},
		{Kind: "session", Workspace: "plain", Sandbox: "plain", Level: act, Since: old},
	}
	st := state{Priority: map[string]string{"pq": priUrgent, "o/r#2": priLow, "low": priLow, "o/top#2": priHigh, "junk": "soon"}}
	f := priFacts{
		linear:  map[string][2]string{"lin": {priHigh, "ENG-1"}, "low": {priUrgent, "ENG-2"}},
		waiting: map[string][]string{"o/base#1": {"o/top#2", "o/other#3"}},
	}
	prioritise(rs, st, f, now)
	want := []struct {
		pri  string
		set  bool
		why  string
		hint string
	}{
		{priUrgent, true, "", ""},                  // the project
		{priUrgent, true, "", ""},                  // through its project
		{priLow, true, "", ""},                     // its own, over the project's
		{priHigh, false, "someone has waited", ""}, // a person waiting two days
		{priNormal, false, "", ""},                 // failing checks are no person
		{priHigh, false, "Linear has ENG-1 as high", ""},
		{priHigh, false, "wait on it", ""}, // what waits on it is high
		{priHigh, true, "", ""},
		{priLow, true, "", "ws would make it urgent"}, // set low, the tracker says urgent
		{priNormal, false, "", ""},
	}
	for i, w := range want {
		r := rs[i]
		if r.Pri != w.pri || r.PriSet != w.set || !strings.Contains(r.PriWhy, w.why) || !strings.Contains(r.PriHint, w.hint) || (w.hint == "" && r.PriHint != "") {
			t.Errorf("%s: %s set=%v why=%q hint=%q, want %+v", r.Name(), r.Pri, r.PriSet, r.PriWhy, r.PriHint, w)
		}
	}
	if rs[6].Unblocks != 2 || rs[1].PriOwn || !rs[2].PriOwn || !rs[0].PriOwn {
		t.Errorf("unblocks %d, own %v %v %v", rs[6].Unblocks, rs[1].PriOwn, rs[2].PriOwn, rs[0].PriOwn)
	}
	if priTag(rs[3]) != "high~" || priTag(rs[7]) != "high" || priTag(rs[9]) != "" || priTag(rs[2]) != "low" {
		t.Errorf("tags: %q %q %q %q", priTag(rs[3]), priTag(rs[7]), priTag(rs[9]), priTag(rs[2]))
	}
	// A project with nothing set is as pressing as the most pressing of its work.
	led := []row{
		{Kind: "session", Workspace: "p", Sandbox: "p", Project: "p", Lead: true, Level: act, Since: now},
		{Kind: "github", PR: "o/p#1", Project: "p", Level: turn, Since: old},
	}
	prioritise(led, state{}, priFacts{}, now)
	if led[0].Pri != priHigh || led[0].PriSet {
		t.Errorf("a project's row: %+v", led[0])
	}

	// The Inbox lists the more pressing first, then what frees the most.
	inbox := []row{
		{Kind: "session", Workspace: "n", Sandbox: "n", Level: act, Since: old, Do: "decide", Pri: priNormal},
		{Kind: "session", Workspace: "h2", Sandbox: "h2", Level: act, Since: old, Do: "decide", Pri: priHigh},
		{Kind: "session", Workspace: "h1", Sandbox: "h1", Level: act, Since: now, Do: "read", Pri: priHigh, Unblocks: 3},
		{Kind: "session", Workspace: "u", Sandbox: "u", Level: act, Since: now, Do: "read", Pri: priUrgent, PriSet: true},
	}
	lines, _ := screen{now: now, width: 160}.inbox(inbox, nil)
	text := strings.Join(lines, "\n")
	at := func(s string) int { return strings.Index(text, " "+s+" ") }
	if !(at("u") < at("h1") && at("h1") < at("h2") && at("h2") < at("n")) || at("u") < 0 || !strings.Contains(text, "urgent") || !strings.Contains(text, "high~") {
		t.Errorf("the order of the Inbox:\n%s", text)
	}

	// Set, listed and handed back.
	path := filepath.Join(t.TempDir(), ".ws", "state.json")
	if err := setPriority(path, "soon", "a"); err == nil {
		t.Error("a level that is none was taken")
	}
	if err := setPriority(path, priHigh, "a", "b"); err != nil {
		t.Fatal(err)
	}
	if err := setPriority(path, "auto", "a"); err != nil {
		t.Fatal(err)
	}
	got, _ := loadState(path)
	if _, a := got.Priority["a"]; a || got.Priority["b"] != priHigh {
		t.Fatalf("%+v", got.Priority)
	}
	var out bytes.Buffer
	_ = printPriorities(&out, rs, false)
	if s := out.String(); !strings.Contains(s, "urgent  pq") || strings.Contains(s, "o/r#1") || !strings.Contains(s, "worked out: Linear has ENG-1 as high") || !strings.Contains(s, "ws would make it urgent") {
		t.Errorf("listed:\n%s", s)
	}

	// The more pressing work is woken and verified first.
	pri := workspacePri(t.TempDir(), state{Priority: map[string]string{"a": priLow}}, nil, priFacts{linear: map[string][2]string{"b": {priUrgent, "ENG-3"}}})
	if pri("a") != priLow || pri("b") != priUrgent || pri("c") != priNormal || pri("a-verify") != priLow {
		t.Errorf("%s %s %s %s", pri("a"), pri("b"), pri("c"), pri("a-verify"))
	}
}

// A project's priority reaches its tasks, a pull request is found whatever
// its capitals, what was set shows the same in the list read from the
// watcher's picture, and work is raised by what waits on it even when
// that has no row.
func TestPriorityReaches(t *testing.T) {
	now := time.Now()
	rows := func() []row {
		return []row{
			{Kind: "session", Workspace: "task", Sandbox: "task", TaskOf: "pq", Level: act, Since: now},
			{Kind: "github", PR: "NixOS/Pkgs#3", Level: turn, Since: now},
			{Kind: "session", Workspace: "pkgs-pr-3", Sandbox: "pkgs-pr-3", ReviewOf: "NixOS/Pkgs#3", Level: act, Since: now},
			{Kind: "github", PR: "o/a#1", Level: turn, Since: now},
		}
	}
	path := filepath.Join(t.TempDir(), ".ws", "state.json")
	if err := setPriority(path, priUrgent, "pq"); err != nil {
		t.Fatal(err)
	}
	if err := setPriority(path, priLow, "NixOS/Pkgs#3"); err != nil {
		t.Fatal(err)
	}
	st, _ := loadState(path)
	f := priFacts{waiting: map[string][]string{"o/a#1": {"o/b#2"}}, project: map[string]string{"o/b#2": "pq"}}
	rs := rows()
	prioritise(rs, st, f, now)
	if rs[0].Pri != priUrgent || !rs[0].PriSet || rs[0].PriOwn || rs[1].Pri != priLow || rs[2].Pri != priLow || !rs[2].PriSet ||
		rs[3].Pri != priUrgent || rs[3].PriSet || rs[3].Unblocks != 1 {
		t.Fatalf("%+v", rs)
	}
	// The same over rows that were read before anything was set.
	got := ownMarks(rows(), st, now)
	if got[0].Pri != priUrgent || got[1].Pri != priLow || got[2].Pri != priLow || !got[2].PriSet {
		t.Fatalf("over the watcher's picture: %+v", got)
	}
	// And handed back.
	if err := setPriority(path, "auto", "nixos/pkgs#3"); err != nil {
		t.Fatal(err)
	}
	st, _ = loadState(path)
	if got = ownMarks(got, st, now); got[2].PriSet || got[2].Pri != priNormal || got[0].Pri != priUrgent {
		t.Fatalf("handed back: %+v", got)
	}
}

// The Projects tab says each project's priority, normal as well.
func TestProjectTagPriority(t *testing.T) {
	for _, c := range []struct {
		r    row
		want string
	}{
		{row{Project: "p", Lead: true, Pri: priUrgent, PriSet: true}, "urgent"},
		{row{Project: "p", Lead: true, Pri: priHigh}, "high~"},
		{row{Project: "p", Lead: true, Pri: priNormal}, "normal"},
		{row{Project: "p", Lead: true}, "normal"},
	} {
		if got := projectTag(c.r, nil); len(got) == 0 || got[0].text != c.want {
			t.Errorf("%+v: %+v, want %s first", c.r, got, c.want)
		}
	}
}
