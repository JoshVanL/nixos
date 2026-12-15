package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

type fakeSource struct {
	calls atomic.Int32
	fail  atomic.Bool
}

func (*fakeSource) Name() string         { return "fake" }
func (*fakeSource) Every() time.Duration { return time.Minute }
func (f *fakeSource) Intake(context.Context) ([]sourceItem, error) {
	f.calls.Add(1)
	if f.fail.Load() {
		return nil, errors.New("down")
	}
	return []sourceItem{{Key: "fake 1", Text: "one", From: "fake"}}, nil
}

// settled waits until the asker's question has come back.
func settled(t *testing.T, a *sourceAsker) {
	t.Helper()
	for i := 0; i < 400; i++ {
		a.mu.Lock()
		busy := a.busy
		a.mu.Unlock()
		if !busy {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the source never answered")
}

// A source that fails is asked less and less often, up to a limit, and as
// usual again once it answers. What it brings back is taken once.
func TestSourceAsker(t *testing.T) {
	src := &fakeSource{}
	src.fail.Store(true)
	a := &sourceAsker{src: src}
	now := time.Now()
	ask := func(at time.Time) ([]sourceItem, bool) {
		items, ok := a.take(at)
		settled(t, a)
		return items, ok
	}
	ask(now)
	if src.calls.Load() != 1 || a.err != "down" {
		t.Fatalf("after one failure: %d calls, %q", src.calls.Load(), a.err)
	}
	// One failure: twice the usual wait.
	if ask(now.Add(90 * time.Second)); src.calls.Load() != 1 {
		t.Fatal("asked again too soon after a failure")
	}
	if ask(now.Add(2 * time.Minute)); src.calls.Load() != 2 {
		t.Fatal("not asked again after the longer wait")
	}
	// Many failures: never left alone for longer than the limit.
	a.mu.Lock()
	a.fails, a.at = 40, now
	a.mu.Unlock()
	if ask(now.Add(sourceBackoff*time.Minute - time.Second)); src.calls.Load() != 2 {
		t.Fatal("asked before the longest wait was over")
	}
	src.fail.Store(false)
	if ask(now.Add(sourceBackoff * time.Minute)); src.calls.Load() != 3 {
		t.Fatal("left alone for longer than the limit")
	}
	later := now.Add(sourceBackoff * time.Minute)
	if items, ok := a.take(later); !ok || len(items) != 1 || a.err != "" || a.fails != 0 {
		t.Fatalf("the answer: %v %v, err %q, fails %d", items, ok, a.err, a.fails)
	}
	if _, ok := a.take(later.Add(time.Second)); ok {
		t.Fatal("the same answer taken twice")
	}
	settled(t, a)
	// Several sources: what each brought back, together.
	b := &sourceAsker{src: &fakeSource{}}
	c := &sourceAsker{src: &fakeSource{}}
	takeSources([]*sourceAsker{b, c}, now)
	settled(t, b)
	settled(t, c)
	if got := takeSources([]*sourceAsker{b, c}, now); len(got) != 2 {
		t.Fatalf("from two sources: %v", got)
	}
	// An item with no key would come in again at every round: left out.
	var l intakeList
	if l.takeIn([]sourceItem{{Text: "no key"}}, nil, now) || len(l.Items) != 0 {
		t.Fatal("an item with no key came in")
	}
}

// A rebuilt config makes the askers again, and a source that stays keeps
// what was known of it.
func TestSourcesFollowConfig(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.json")
	t.Setenv("WS_CONFIG", cfg)
	write := func(name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(cfg)
		if err := os.Symlink(filepath.Join(dir, name), cfg); err != nil {
			t.Fatal(err)
		}
	}
	sourceSet.as, sourceSet.from = nil, ""
	write("one.json", `{}`)
	as := sources()
	if len(as) != 1 || sources()[0] != as[0] {
		t.Fatalf("made again with no change: %d", len(as))
	}
	at := time.Now().Add(-time.Minute)
	as[0].at, as[0].fails = at, 2
	write("two.json", `{"sources":{"linear":{"enable":true,"readKeyFile":"/nonexistent"}}}`)
	as = sources()
	if len(as) != 2 || as[1].src.Name() != "linear" || !as[0].at.Equal(at) || as[0].fails != 2 {
		t.Fatalf("after Linear was turned on: %d askers, github asked %v", len(as), as[0].at)
	}
	write("one.json", `{}`)
	if as = sources(); len(as) != 1 {
		t.Fatalf("after Linear was turned off: %d", len(as))
	}
	sourceSet.as, sourceSet.from = nil, ""
}
