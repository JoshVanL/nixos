package main

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"time"
)

// A project's staged items come in wave order, low risk first within a
// wave, each once; what needs no post or push, and other projects' rows,
// are left out. s skips, q stops, and the manager hears which was which.
func TestProjectBatch(t *testing.T) {
	now := time.Now()
	p := project{Name: "docs", Waves: []wave{{PRs: []string{"o/r#1"}}, {PRs: []string{"o/r#2", "o/r#3"}}}}
	rs := []row{
		{Kind: "session", Workspace: "docs", State: "idle", Level: act, Since: now, Project: "docs", Do: "decide"},
		{Kind: "session", Workspace: "pr-3", State: "idle", Level: act, Since: now.Add(-3 * time.Hour), TaskOf: "docs", Do: "post", SaidPR: "o/r#3", Risk: "high"},
		{Kind: "session", Workspace: "pr-2", State: "idle", Level: act, Since: now.Add(-time.Hour), TaskOf: "docs", Do: "post", SaidPR: "o/r#2", Risk: "low"},
		{Kind: "session", Workspace: "pr-1", State: "idle", Level: act, Since: now, TaskOf: "docs", Do: "push", SaidPR: "o/r#1", Push: []pushSpec{{Clone: "r", Remote: "origin", Branch: "b"}}},
		{Kind: "session", Workspace: "asks", State: "idle", Level: act, Since: now, TaskOf: "docs", Do: "decide"},
		{Kind: "session", Workspace: "busy", State: "busy", Level: working, Since: now, TaskOf: "docs", Do: "post", SaidPR: "o/r#9"},
		{Kind: "session", Workspace: "other", State: "idle", Level: act, Since: now, TaskOf: "elsewhere", Do: "post", SaidPR: "o/x#1"},
	}
	items := projectBatch(rs, p, "")
	var got []string
	for _, it := range items {
		got = append(got, it.Step+" "+it.Row.Name())
	}
	if want := "push pr-1, post pr-2, post pr-3"; strings.Join(got, ", ") != want {
		t.Fatalf("the batch is %q, want %q", strings.Join(got, ", "), want)
	}
	var out bytes.Buffer
	var carried []string
	carry := func(it batchItem) error {
		carried = append(carried, it.Row.Name())
		if it.Row.Name() == "pr-1" {
			return fmt.Errorf("the remote moved on")
		}
		return nil
	}
	went, skipped := runBatch("docs", items, strings.NewReader("\n\n"), &out, carry)
	if strings.Join(went, ",") != "pr-2" || strings.Join(skipped, ",") != "pr-1,pr-3" || strings.Join(carried, ",") != "pr-1,pr-2" {
		t.Fatalf("went %v, skipped %v, carried %v\n%s", went, skipped, carried, out.String())
	}
	carried = nil
	went, skipped = runBatch("docs", items, strings.NewReader("s\nq\n"), &out, carry)
	if len(went) != 0 || len(carried) != 0 || strings.Join(skipped, ",") != "pr-1,pr-2,pr-3" {
		t.Fatalf("after s and q: went %v, skipped %v, carried %v", went, skipped, carried)
	}
	if msg := batchReport([]string{"pr-2"}, []string{"pr-1"}); !strings.Contains(msg, "Gone into: pr-2") || !strings.Contains(msg, "Left for later: pr-1") {
		t.Errorf("the manager is told %q", msg)
	}
	t.Log("\n" + out.String())
}
