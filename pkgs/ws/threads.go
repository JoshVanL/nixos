package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// A session drafts replies to review threads and says they are to be
// posted. The user may settle a thread on GitHub instead, by resolving
// it: the reply is then not wanted, and its row must leave their list.
// The inbox searches only reach pull requests that moved in the last two
// weeks, and resolving a thread moves nothing. So the watcher asks
// GitHub, one by one, about the pull requests that replies are drafted
// for, and keeps which of their threads are resolved.

// prThreads is the resolved review threads of one pull request: every
// comment of each, by its number as links have it (discussion_r...).
type prThreads struct {
	At       int64   `json:"at"` // when GitHub was asked, Unix milliseconds
	Resolved []int64 `json:"resolved,omitempty"`
}

const (
	threadsEvery  = 5 * time.Minute // how often one pull request is asked about
	threadsAtOnce = 15              // pull requests asked about in one round
	threadsKept   = 200             // pull requests remembered
)

func threadsPath(root string) string { return filepath.Join(filepath.Dir(root), ".ws", "threads.json") }

// loadThreads is what was last read, by pull request in lower case.
func loadThreads(root string) map[string]prThreads {
	out := map[string]prThreads{}
	if b, err := os.ReadFile(threadsPath(root)); err == nil {
		_ = json.Unmarshal(b, &out)
	}
	return out
}

func saveThreads(root string, ts map[string]prThreads) error {
	b, err := json.MarshalIndent(ts, "", "  ")
	if err != nil {
		return err
	}
	path := threadsPath(root)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.%d.tmp", path, os.Getpid())
	if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// draftedFor is the pull requests, in lower case, that some workspace has
// an unposted reply to a review thread for.
func draftedFor(root string) []string {
	var out []string
	es, _ := os.ReadDir(root)
	for _, e := range es {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		left, _ := pendingDrafts(filepath.Join(root, e.Name()), "")
		for _, d := range left {
			if pr := strings.ToLower(d.PR); d.Thread != 0 && prRE.MatchString(pr) && !slices.Contains(out, pr) {
				out = append(out, pr)
			}
		}
	}
	slices.Sort(out)
	return out
}

// threadsDue is the pull requests to ask about now: those replies are
// drafted for that were not asked about lately, the longest ago first,
// and no more than a round takes.
func threadsDue(want []string, have map[string]prThreads, now time.Time) []string {
	var due []string
	for _, pr := range want {
		if now.Sub(time.UnixMilli(have[pr].At)) >= threadsEvery {
			due = append(due, pr)
		}
	}
	slices.SortStableFunc(due, func(a, b string) int { return int(min(max(have[a].At-have[b].At, -1), 1)) })
	if len(due) > threadsAtOnce {
		due = due[:threadsAtOnce]
	}
	return due
}

const threadsQuery = `query($owner: String!, $name: String!, $n: Int!) {
  repository(owner: $owner, name: $name) { pullRequest(number: $n) {
    reviewThreads(last: 100) { nodes { isResolved comments(first: 20) { nodes { fullDatabaseId } } } }
  } }
}`

// parseThreads reads GitHub's answer to threadsQuery: the comments of the
// resolved threads.
func parseThreads(b []byte) ([]int64, error) {
	var got struct {
		Data struct {
			Repository struct {
				PullRequest *struct {
					ReviewThreads struct {
						Nodes []struct {
							IsResolved bool `json:"isResolved"`
							Comments   struct {
								Nodes []struct {
									// Too large for a JSON number in GraphQL: a string.
									ID string `json:"fullDatabaseId"`
								} `json:"nodes"`
							} `json:"comments"`
						} `json:"nodes"`
					} `json:"reviewThreads"`
				} `json:"pullRequest"`
			} `json:"repository"`
		} `json:"data"`
	}
	if err := json.Unmarshal(b, &got); err != nil {
		return nil, err
	}
	if got.Data.Repository.PullRequest == nil {
		return nil, fmt.Errorf("GitHub did not give the pull request")
	}
	var out []int64
	for _, t := range got.Data.Repository.PullRequest.ReviewThreads.Nodes {
		for _, c := range t.Comments.Nodes {
			if id, err := strconv.ParseInt(c.ID, 10, 64); err == nil && t.IsResolved {
				out = append(out, id)
			}
		}
	}
	return out, nil
}

// askThreads asks GitHub which review threads of a pull request are
// resolved. It gives up after a while.
func askThreads(pr string) ([]int64, error) {
	m := prRE.FindStringSubmatch(pr)
	if m == nil {
		return nil, fmt.Errorf("%q is not a pull request", pr)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	b, err := exec.CommandContext(ctx, "gh", "api", "graphql", "-f", "query="+threadsQuery,
		"-f", "owner="+m[1], "-f", "name="+m[2], "-F", "n="+m[3]).Output()
	if err != nil {
		return nil, err
	}
	return parseThreads(b)
}

// readThreads is one round: it asks about the pull requests that are due
// and keeps the answers. It runs beside the watcher's loop, which must
// never wait on the network, and is the only writer of its file.
func readThreads(root string, now time.Time, ask func(pr string) ([]int64, error)) {
	// GitHub said to slow down: nothing is asked until the pause is over.
	if st, err := os.Stat(filepath.Join(runDir(), "github-pause")); err == nil && time.Since(st.ModTime()) < ghPause {
		return
	}
	want := draftedFor(root)
	have := loadThreads(root)
	due := threadsDue(want, have, now)
	if len(due) == 0 {
		return
	}
	for _, pr := range due {
		ids, err := ask(pr)
		if err != nil {
			fmt.Fprintf(os.Stderr, "threads: %s not read: %s\n", pr, short(strings.Join(strings.Fields(err.Error()), " "), 200))
			// Marked as asked all the same, with what was known: one that
			// keeps failing is not asked at every round.
			ids = have[pr].Resolved
		}
		have[pr] = prThreads{At: now.UnixMilli(), Resolved: ids}
	}
	// Those nothing is drafted for any more are forgotten, the oldest
	// first, once there are many.
	if len(have) > threadsKept {
		keys := make([]string, 0, len(have))
		for k := range have {
			if !slices.Contains(want, k) {
				keys = append(keys, k)
			}
		}
		slices.SortFunc(keys, func(a, b string) int { return int(min(max(have[a].At-have[b].At, -1), 1)) })
		for _, k := range keys[:min(len(keys), len(have)-threadsKept)] {
			delete(have, k)
		}
	}
	if err := saveThreads(root, have); err != nil {
		fmt.Fprintf(os.Stderr, "threads: %s\n", err)
	}
}
