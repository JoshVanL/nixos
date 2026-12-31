package main

import (
	"testing"
	"time"
)

// A snoozed project quiets its tasks with it, until the time is up.
func TestSnoozedWithProject(t *testing.T) {
	now := time.Now()
	st := state{Snoozed: map[string]int64{"proj": now.Add(time.Hour).UnixMilli(), "old": now.Add(-time.Hour).UnixMilli()}}
	if _, ok := snoozedTill(st, row{Kind: "session", Workspace: "task", TaskOf: "proj"}, now); !ok {
		t.Error("a task of a snoozed project is not snoozed")
	}
	if _, ok := snoozedTill(st, row{Kind: "session", Workspace: "task", TaskOf: "proj"}, now.Add(2*time.Hour)); ok {
		t.Error("still snoozed after the time is up")
	}
	if _, ok := snoozedTill(st, row{Kind: "session", Workspace: "other", TaskOf: "old"}, now); ok {
		t.Error("snoozed by a snooze that ended")
	}
	if _, ok := snoozedTill(st, row{Kind: "session", Workspace: "alone"}, now); ok {
		t.Error("a row of no project is snoozed")
	}
}
