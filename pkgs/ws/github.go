package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// ghItem is a pull request that waits on the user.
type ghItem struct {
	URL     string    `json:"url"`
	PR      string    `json:"pr"` // owner/repo#number
	Title   string    `json:"title"`
	HeadRef string    `json:"headRef"`
	State   string    `json:"state"` // review, reply, ci-fail or re-review
	Reason  string    `json:"reason"`
	Since   time.Time `json:"since"`
}

type ghCache struct {
	Fetched time.Time `json:"fetched"`
	Items   []ghItem  `json:"items"`
}

func ghCachePath() string {
	return filepath.Join(runDir(), "github.json")
}

func loadGitHub() (ghCache, bool) {
	var c ghCache
	b, err := os.ReadFile(ghCachePath())
	if err != nil || json.Unmarshal(b, &c) != nil {
		return c, false
	}
	return c, true
}

// refreshGitHub fetches the inbox and caches it.
func refreshGitHub() (ghCache, error) {
	items, err := fetchGitHub(time.Now())
	if err != nil {
		return ghCache{}, err
	}
	c := ghCache{Fetched: time.Now(), Items: items}
	b, _ := json.Marshal(c)
	if err := os.MkdirAll(filepath.Dir(ghCachePath()), 0o700); err != nil {
		return c, err
	}
	tmp := ghCachePath() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return c, err
	}
	return c, os.Rename(tmp, ghCachePath())
}

const ghQuery = `query($q: String!) {
  viewer { login }
  search(query: $q, type: ISSUE, first: 50) {
    nodes { ... on PullRequest {
      url number title headRefName updatedAt
      repository { nameWithOwner }
      author { login __typename }
      timelineItems(last: 20, itemTypes: [REVIEW_REQUESTED_EVENT]) {
        nodes { ... on ReviewRequestedEvent { createdAt actor { login __typename } requestedReviewer { ... on User { login } } } }
      }
      reviews(last: 20) { nodes { author { login __typename } state submittedAt } }
      comments(last: 20) { nodes { author { login __typename } createdAt } }
      reviewThreads(last: 30) { nodes { comments(last: 1) { nodes { author { login __typename } createdAt } } } }
      commits(last: 1) { nodes { commit { committedDate statusCheckRollup { state } } } }
    } }
  }
}`

type ghActor struct {
	Login    string `json:"login"`
	Typename string `json:"__typename"` // "Bot" for GitHub Apps
}

type ghPR struct {
	URL         string    `json:"url"`
	Number      int       `json:"number"`
	Title       string    `json:"title"`
	HeadRefName string    `json:"headRefName"`
	UpdatedAt   time.Time `json:"updatedAt"`
	Repository  struct {
		NameWithOwner string `json:"nameWithOwner"`
	} `json:"repository"`
	Author        ghActor `json:"author"`
	TimelineItems struct {
		Nodes []struct {
			CreatedAt         time.Time `json:"createdAt"`
			Actor             ghActor   `json:"actor"`
			RequestedReviewer ghActor   `json:"requestedReviewer"`
		} `json:"nodes"`
	} `json:"timelineItems"`
	Reviews struct {
		Nodes []struct {
			Author      ghActor   `json:"author"`
			State       string    `json:"state"`
			SubmittedAt time.Time `json:"submittedAt"`
		} `json:"nodes"`
	} `json:"reviews"`
	Comments struct {
		Nodes []struct {
			Author    ghActor   `json:"author"`
			CreatedAt time.Time `json:"createdAt"`
		} `json:"nodes"`
	} `json:"comments"`
	ReviewThreads struct {
		Nodes []struct {
			Comments struct {
				Nodes []struct {
					Author    ghActor   `json:"author"`
					CreatedAt time.Time `json:"createdAt"`
				} `json:"nodes"`
			} `json:"comments"`
		} `json:"nodes"`
	} `json:"reviewThreads"`
	Commits struct {
		Nodes []struct {
			Commit struct {
				CommittedDate     time.Time `json:"committedDate"`
				StatusCheckRollup *struct {
					State string `json:"state"`
				} `json:"statusCheckRollup"`
			} `json:"commit"`
		} `json:"nodes"`
	} `json:"commits"`
}

type ghResult struct {
	Data struct {
		Viewer ghActor `json:"viewer"`
		Search struct {
			Nodes []ghPR `json:"nodes"`
		} `json:"search"`
	} `json:"data"`
}

// fetchGitHub runs the three inbox searches. It uses the user's own gh login
// and falls back to the read-only token files, which the sandboxes use.
func fetchGitHub(now time.Time) ([]ghItem, error) {
	since := now.Add(-recent).Format("2006-01-02")
	searches := []string{
		"is:pr is:open archived:false user-review-requested:@me updated:>=" + since,
		"is:pr is:open archived:false author:@me updated:>=" + since,
		"is:pr is:open archived:false reviewed-by:@me -author:@me updated:>=" + since,
	}

	var tokens []string // "" is gh's own login
	tokens = append(tokens, "")
	for _, f := range []string{"/persist/etc/github/diagridio-read-only", "/persist/etc/github/read-only"} {
		if b, err := os.ReadFile(f); err == nil {
			tokens = append(tokens, strings.TrimSpace(string(b)))
		}
	}

	var lastErr error
	for _, tok := range tokens {
		var results [3]ghResult
		ok := true
		for i, q := range searches {
			ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "gh", "api", "graphql", "-f", "query="+ghQuery, "-f", "q="+q)
			if tok != "" {
				// The environment, not argv: argv is world-readable in /proc.
				cmd.Env = append(os.Environ(), "GH_TOKEN="+tok)
			}
			out, err := cmd.Output()
			if err == nil {
				err = json.Unmarshal(out, &results[i])
			}
			if err != nil {
				lastErr, ok = fmt.Errorf("github search %q: %w", q, err), false
				break
			}
		}
		if ok {
			return inbox(results[0], results[1], results[2]), nil
		}
	}
	return nil, lastErr
}

// isBot reports whether an account is automation, whose comments never make
// a pull request the user's turn. GitHub marks apps as bots; some bots are
// plain user accounts, named like one.
func isBot(a ghActor) bool {
	l := strings.ToLower(a.Login)
	return a.Typename == "Bot" || l == "" || strings.HasSuffix(l, "[bot]") || strings.HasSuffix(l, "-bot") ||
		strings.HasSuffix(l, "-prow") || strings.HasPrefix(l, "copilot") || l == "codecov" || l == "dependabot"
}

// activity is the newest comment, review or review-thread reply on a pull
// request by someone the match function accepts.
func activity(pr ghPR, match func(ghActor) bool) (at time.Time, who, state string) {
	note := func(t time.Time, a ghActor, s string) {
		if match(a) && t.After(at) {
			at, who, state = t, a.Login, s
		}
	}
	for _, c := range pr.Comments.Nodes {
		note(c.CreatedAt, c.Author, "COMMENTED")
	}
	for _, r := range pr.Reviews.Nodes {
		note(r.SubmittedAt, r.Author, r.State)
	}
	for _, t := range pr.ReviewThreads.Nodes {
		for _, c := range t.Comments.Nodes {
			note(c.CreatedAt, c.Author, "COMMENTED")
		}
	}
	return at, who, state
}

// inbox turns the three searches into the pull requests that are the
// user's turn, one item per pull request.
func inbox(requested, mine, reviewed ghResult) []ghItem {
	var items []ghItem
	seen := map[string]bool{}
	add := func(pr ghPR, state, reason string, since time.Time) {
		if seen[pr.URL] {
			return
		}
		seen[pr.URL] = true
		items = append(items, ghItem{
			URL: pr.URL, PR: fmt.Sprintf("%s#%d", pr.Repository.NameWithOwner, pr.Number),
			Title: pr.Title, HeadRef: pr.HeadRefName, State: state, Reason: reason, Since: since,
		})
	}
	is := func(me string) func(ghActor) bool {
		return func(a ghActor) bool { return strings.EqualFold(a.Login, me) }
	}
	other := func(me string) func(ghActor) bool {
		return func(a ghActor) bool { return !strings.EqualFold(a.Login, me) && !isBot(a) }
	}
	lastCommit := func(pr ghPR) (time.Time, string) {
		if n := pr.Commits.Nodes; len(n) > 0 {
			c := n[0].Commit
			if c.StatusCheckRollup != nil {
				return c.CommittedDate, c.StatusCheckRollup.State
			}
			return c.CommittedDate, ""
		}
		return time.Time{}, ""
	}

	// Review requested from the user personally.
	me := requested.Data.Viewer.Login
	for _, pr := range requested.Data.Search.Nodes {
		since, by := pr.UpdatedAt, pr.Author.Login
		for _, e := range pr.TimelineItems.Nodes {
			if strings.EqualFold(e.RequestedReviewer.Login, me) {
				since, by = e.CreatedAt, e.Actor.Login
			}
		}
		add(pr, "review", "Review requested by @"+by, since)
	}

	// The user's own pull requests: someone else spoke last, or CI fails.
	me = mine.Data.Viewer.Login
	for _, pr := range mine.Data.Search.Nodes {
		committed, checks := lastCommit(pr)
		mineAt, _, _ := activity(pr, is(me))
		if committed.After(mineAt) {
			mineAt = committed
		}
		if at, who, state := activity(pr, other(me)); at.After(mineAt) {
			reason := "@" + who + " replied"
			if state == "CHANGES_REQUESTED" {
				reason = "@" + who + " requested changes"
			}
			add(pr, "reply", reason, at)
			continue
		}
		if checks == "FAILURE" || checks == "ERROR" {
			add(pr, "ci-fail", "CI failing", committed)
		}
	}

	// Pull requests the user reviewed: the author pushed or replied since.
	me = reviewed.Data.Viewer.Login
	for _, pr := range reviewed.Data.Search.Nodes {
		mineAt, _, _ := activity(pr, is(me))
		committed, _ := lastCommit(pr)
		authorAt, _, _ := activity(pr, is(pr.Author.Login))
		switch {
		case committed.After(mineAt) && !committed.Before(authorAt):
			add(pr, "re-review", "New commits since your review", committed)
		case authorAt.After(mineAt):
			add(pr, "re-review", "@"+pr.Author.Login+" replied since your review", authorAt)
		}
	}
	return items
}

var prRE = regexp.MustCompile(`^(?:https://github\.com/)?([\w.-]+)/([\w.-]+)(?:#|/pull/)(\d+)/?$`)

// prKey turns a pull request URL or owner/repo#number into owner/repo#number.
func prKey(s string) (string, bool) {
	m := prRE.FindStringSubmatch(s)
	if m == nil {
		return "", false
	}
	return fmt.Sprintf("%s/%s#%s", m[1], m[2], m[3]), true
}

// prWorkspace finds the workspace for a pull request: cdpr's
// <repo>-pr-<number>, or a clone of the repo on the pull request's branch.
func prWorkspace(root string, it ghItem) string {
	m := prRE.FindStringSubmatch(it.PR)
	if m == nil {
		return ""
	}
	if ws := m[2] + "-pr-" + m[3]; exists(root, ws) {
		return ws
	}
	if it.HeadRef == "" {
		return ""
	}
	heads, _ := filepath.Glob(filepath.Join(root, "*", m[2], ".git", "HEAD"))
	for _, h := range heads {
		if b, err := os.ReadFile(h); err == nil && strings.TrimSpace(string(b)) == "ref: refs/heads/"+it.HeadRef {
			return filepath.Base(filepath.Dir(filepath.Dir(filepath.Dir(h))))
		}
	}
	return ""
}
