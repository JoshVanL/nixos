package main

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// The watcher asks GitHub about the threads of the pull requests replies
// are drafted for, however long ago they last moved, and a workspace
// whose every reply answers a resolved thread has nothing left to post.
func TestReadThreads(t *testing.T) {
	root := filepath.Join(t.TempDir(), "workspace")
	dir := filepath.Join(root, "docs-pr-9")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	replies := "https://github.com/O/r/pull/9#discussion_r4565631614\nDone.\n\nhttps://github.com/O/r/pull/9#discussion_r4565631700\nAlso done.\n\nhttps://github.com/o/other/pull/3\nA comment on the pull request.\n"
	if err := os.WriteFile(filepath.Join(dir, "replies-9.md"), []byte(replies), 0o644); err != nil {
		t.Fatal(err)
	}
	// Only pull requests with a reply to a thread are asked about.
	if got := draftedFor(root); !slices.Equal(got, []string{"o/r#9"}) {
		t.Fatalf("drafted for: %v", got)
	}
	ids, err := parseThreads([]byte(`{"data":{"repository":{"pullRequest":{"reviewThreads":{"nodes":[
		{"isResolved":true,"comments":{"nodes":[{"fullDatabaseId":"4565631614"},{"fullDatabaseId":"4565631700"}]}},
		{"isResolved":false,"comments":{"nodes":[{"fullDatabaseId":"4565631692"}]}}]}}}}}`))
	if err != nil || !slices.Equal(ids, []int64{4565631614, 4565631700}) {
		t.Fatalf("parsed: %v %v", ids, err)
	}
	if _, err := parseThreads([]byte(`{"data":{"repository":{"pullRequest":null}}}`)); err == nil {
		t.Fatal("no pull request taken for an answer")
	}
	now := time.Now()
	asked := 0
	ask := func(pr string) ([]int64, error) {
		asked++
		if pr != "o/r#9" {
			t.Errorf("asked about %q", pr)
		}
		return ids, nil
	}
	readThreads(root, now, ask)
	if asked != 1 || !slices.Equal(loadThreads(root)["o/r#9"].Resolved, ids) {
		t.Fatalf("asked %d, kept %+v", asked, loadThreads(root))
	}
	// Not asked again before it is due; then asked again, and a failure
	// keeps what was known.
	readThreads(root, now.Add(time.Minute), ask)
	if asked != 1 {
		t.Fatal("asked again too soon")
	}
	readThreads(root, now.Add(threadsEvery), func(string) ([]int64, error) { asked++; return nil, errors.New("down") })
	if got := loadThreads(root)["o/r#9"]; asked != 2 || len(got.Resolved) != 2 || got.At != now.Add(threadsEvery).UnixMilli() {
		t.Fatalf("after a failure: %d %+v", asked, got)
	}
	// Both replies answer a resolved thread; the comment on another pull
	// request is still to post, so the workspace is not done with.
	if !hasStaged(dir) || overtaken(dir) {
		t.Fatalf("with a comment left: staged %v, overtaken %v", hasStaged(dir), overtaken(dir))
	}
	// Many due: the longest not asked first, a round's worth.
	have := map[string]prThreads{"a/b#1": {At: now.Add(-time.Hour).UnixMilli()}, "a/b#2": {At: now.Add(-2 * time.Hour).UnixMilli()}, "a/b#3": {At: now.UnixMilli()}}
	if due := threadsDue([]string{"a/b#1", "a/b#2", "a/b#3", "a/b#4"}, have, now); !slices.Equal(due, []string{"a/b#4", "a/b#2", "a/b#1"}) {
		t.Fatalf("due: %v", due)
	}
	var many []string
	for i := 0; i < threadsAtOnce+5; i++ {
		many = append(many, "a/b#"+string(rune('a'+i)))
	}
	if due := threadsDue(many, nil, now); len(due) != threadsAtOnce {
		t.Fatalf("a round: %d", len(due))
	}
}
