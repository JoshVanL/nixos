package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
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
	// For the Inbox (handled.go): a bot asked for the review; the user's
	// last review approved; the author pushed since it; and when the user
	// last did anything on it.
	Bot      bool      `json:"bot,omitempty"`
	Approved bool      `json:"approved,omitempty"`
	Commits  bool      `json:"commits,omitempty"`
	MineAt   time.Time `json:"mine_at,omitzero"`
	// When the user last approved it or requested changes.
	SettledAt time.Time `json:"settled_at,omitzero"`
}

// myPR is one of the user's own pull requests, open or not, for projects.
type myPR struct {
	PR        string    `json:"pr"` // owner/repo#number
	URL       string    `json:"url,omitempty"`
	Title     string    `json:"title,omitempty"`
	HeadRef   string    `json:"head_ref,omitempty"`
	State     string    `json:"state,omitempty"` // OPEN, MERGED or CLOSED; "" when not fetched
	Draft     bool      `json:"draft,omitempty"`
	Review    string    `json:"review,omitempty"` // APPROVED, CHANGES_REQUESTED or REVIEW_REQUIRED
	Checks    string    `json:"checks,omitempty"` // the last commit's check rollup
	MergedAt  time.Time `json:"merged_at,omitzero"`
	UpdatedAt time.Time `json:"updated_at,omitzero"`
	// Whether it conflicts with its base branch: filled in where the
	// landing is worked out (known), not kept in GitHub's list.
	Conflict bool `json:"conflict,omitempty"`
	Unsure   bool `json:"unsure,omitempty"` // GitHub has not said yet whether it conflicts
}

type ghCache struct {
	Fetched time.Time `json:"fetched"`
	Items   []ghItem  `json:"items"`
	Mine    []myPR    `json:"mine"`
	// Others' pull requests the user had a part in that closed lately, by
	// owner/repo#number: MERGED or CLOSED. They are in no open search, so a
	// workspace reviewing one would otherwise never learn it is over.
	Closed map[string]string `json:"closed,omitempty"`
	// Where each open pull request in the searches stands, by
	// owner/repo#number, for telling sessions what changed (events.go).
	Pulses map[string]prPulse `json:"pulses,omitempty"`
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
	items, mine, pulses, err := fetchGitHub(time.Now())
	if err != nil {
		return ghCache{}, err
	}
	c := ghCache{Fetched: time.Now(), Items: items, Mine: mine, Pulses: pulses}
	var closed myResult
	if err := ghSearch("", myQuery, "is:pr is:closed involves:@me -author:@me closed:>="+time.Now().Add(-recent).Format("2006-01-02"), &closed); err != nil {
		old, _ := loadGitHub() // the inbox must not depend on this search
		c.Closed = old.Closed
	} else {
		c.Closed = map[string]string{}
		for _, p := range closed.prs() {
			c.Closed[p.PR] = p.State
		}
	}
	b, _ := json.Marshal(c)
	if err := os.MkdirAll(filepath.Dir(ghCachePath()), 0o700); err != nil {
		return c, err
	}
	// Its own temporary file: `ws --refresh` and the watcher can fetch at once.
	f, err := os.CreateTemp(filepath.Dir(ghCachePath()), "github-*.tmp")
	if err != nil {
		return c, err
	}
	_, err = f.Write(b)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(f.Name())
		return c, err
	}
	return c, os.Rename(f.Name(), ghCachePath())
}

const ghQuery = `query($q: String!) {
  viewer { login }
  search(query: $q, type: ISSUE, first: 50) {
    nodes { ... on PullRequest {
      url number title headRefName headRefOid mergeable updatedAt
      repository { nameWithOwner }
      author { login __typename }
      timelineItems(last: 20, itemTypes: [REVIEW_REQUESTED_EVENT]) {
        nodes { ... on ReviewRequestedEvent { createdAt actor { login __typename } requestedReviewer { __typename ... on User { login } } } }
      }
      reviews(last: 20) { nodes { author { login __typename } state submittedAt } }
      comments(last: 20) { nodes { author { login __typename } createdAt } }
      reviewThreads(last: 30) { nodes { isResolved first: comments(first: 5) { nodes { fullDatabaseId } } comments(last: 1) { nodes { author { login __typename } createdAt } } } }
      commits(last: 6) { nodes { commit { oid committedDate parents { totalCount } statusCheckRollup { state } } } }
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
	HeadRefOid  string    `json:"headRefOid"`
	Mergeable   string    `json:"mergeable"` // MERGEABLE, CONFLICTING or UNKNOWN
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
			IsResolved bool `json:"isResolved"`
			// Its first comments, by their numbers as links have them
			// (discussion_r...): too large for a JSON number in GraphQL.
			First struct {
				Nodes []struct {
					ID string `json:"fullDatabaseId"`
				} `json:"nodes"`
			} `json:"first"`
			Comments struct {
				Nodes []struct {
					Author    ghActor   `json:"author"`
					CreatedAt time.Time `json:"createdAt"`
				} `json:"nodes"`
			} `json:"comments"`
		} `json:"nodes"`
	} `json:"reviewThreads"`
	Commits struct {
		Nodes []ghCommitNode `json:"nodes"`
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

// myQuery lists the user's own pull requests, merged and closed too, for
// matching them to projects.
//
// ponytail: the newest 100 updated in the last 180 days; page through the
// search if projects ever lose pull requests to this.
const myQuery = `query($q: String!) {
  search(query: $q, type: ISSUE, first: 100) {
    nodes { ... on PullRequest {
      url number title headRefName state isDraft reviewDecision mergedAt updatedAt
      repository { nameWithOwner }
      commits(last: 1) { nodes { commit { statusCheckRollup { state } } } }
    } }
  }
}`

type myResult struct {
	Data struct {
		Search struct {
			Nodes []struct {
				URL            string    `json:"url"`
				Number         int       `json:"number"`
				Title          string    `json:"title"`
				HeadRefName    string    `json:"headRefName"`
				State          string    `json:"state"`
				IsDraft        bool      `json:"isDraft"`
				ReviewDecision string    `json:"reviewDecision"`
				MergedAt       time.Time `json:"mergedAt"`
				UpdatedAt      time.Time `json:"updatedAt"`
				Repository     struct {
					NameWithOwner string `json:"nameWithOwner"`
				} `json:"repository"`
				Commits struct {
					Nodes []struct {
						Commit struct {
							StatusCheckRollup *struct {
								State string `json:"state"`
							} `json:"statusCheckRollup"`
						} `json:"commit"`
					} `json:"nodes"`
				} `json:"commits"`
			} `json:"nodes"`
		} `json:"search"`
	} `json:"data"`
}

func (r myResult) prs() []myPR {
	var out []myPR
	for _, n := range r.Data.Search.Nodes {
		if n.URL == "" {
			continue
		}
		m := myPR{
			PR: fmt.Sprintf("%s#%d", n.Repository.NameWithOwner, n.Number), URL: n.URL, Title: n.Title,
			HeadRef: n.HeadRefName, State: n.State, Draft: n.IsDraft, Review: n.ReviewDecision,
			MergedAt: n.MergedAt, UpdatedAt: n.UpdatedAt,
		}
		if c := n.Commits.Nodes; len(c) > 0 && c[0].Commit.StatusCheckRollup != nil {
			m.Checks = c[0].Commit.StatusCheckRollup.State
		}
		out = append(out, m)
	}
	return out
}

// fetchGitHub runs the three inbox searches and lists the user's own pull
// requests. It uses the user's own gh login and falls back to the read-only
// token files, which the sandboxes use.
func fetchGitHub(now time.Time) ([]ghItem, []myPR, map[string]prPulse, error) {
	since := now.Add(-recent).Format("2006-01-02")
	searches := []string{
		"is:pr is:open archived:false user-review-requested:@me updated:>=" + since,
		"is:pr is:open archived:false author:@me updated:>=" + since,
		"is:pr is:open archived:false reviewed-by:@me -author:@me updated:>=" + since,
	}

	var tokens []string // "" is gh's own login
	tokens = append(tokens, "")
	files := loadConfig().Tokens
	for _, name := range slices.Sorted(maps.Keys(files)) {
		if b, err := os.ReadFile(files[name]); err == nil {
			tokens = append(tokens, strings.TrimSpace(string(b)))
		}
	}

	var lastErr error
	for _, tok := range tokens {
		var results [3]ghResult
		var err error
		for i, q := range searches {
			if err == nil {
				err = ghSearchKept(tok, q, &results[i], now, ghSearch)
			}
		}
		if err != nil {
			lastErr = err
			continue
		}
		// Reviews asked of one of the user's teams, not of them by name,
		// count as theirs when the author is one they named: the people
		// they work with. Every team request would be a hundred pull
		// requests of strangers. The inbox does not depend on this one.
		if q := teamRequests(loadConfig().ReviewAuthors, since); q != "" {
			var team ghResult
			if err := ghSearchKept(tok, q, &team, now, ghSearch); err == nil {
				results[0].Data.Search.Nodes = append(results[0].Data.Search.Nodes, team.Data.Search.Nodes...)
			} else {
				fmt.Fprintf(os.Stderr, "ws: reviews asked of your teams not read: %s\n", err)
			}
		}
		// The inbox must not depend on this larger search: when it fails,
		// the last list of own pull requests is kept.
		var mine myResult
		if err := ghSearch(tok, myQuery, "is:pr author:@me updated:>="+now.Add(-180*24*time.Hour).Format("2006-01-02"), &mine); err != nil {
			// Once more before giving up: this larger search times out now and then.
			if err = ghSearch(tok, myQuery, "is:pr author:@me updated:>="+now.Add(-180*24*time.Hour).Format("2006-01-02"), &mine); err == nil {
				return inbox(results[0], results[1], results[2]), mine.prs(), pulses(results[0], results[1], results[2]), nil
			}
			fmt.Fprintf(os.Stderr, "ws: own pull requests not updated, projects use the last list: %s\n", err)
			old, _ := loadGitHub()
			return inbox(results[0], results[1], results[2]), old.Mine, pulses(results[0], results[1], results[2]), nil
		}
		return inbox(results[0], results[1], results[2]), mine.prs(), pulses(results[0], results[1], results[2]), nil
	}
	return nil, nil, nil, lastErr
}

// teamRequests is the search for open pull requests by these authors that
// ask the user or one of their teams for a review; "" with no authors. A
// name that does not read as a login is left out: it goes into a query.
func teamRequests(authors []string, since string) string {
	q := "is:pr is:open archived:false review-requested:@me -user-review-requested:@me -author:@me updated:>=" + since
	n := 0
	for _, a := range authors {
		if regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})$`).MatchString(a) {
			q += " author:" + a
			n++
		}
	}
	if n == 0 {
		return ""
	}
	return q
}

// ghSearch runs one GraphQL search with gh, as the token's owner ("" for
// gh's own login), into out.
func ghSearch(tok, query, q string, out any) error {
	// GitHub said to slow down: nothing is asked until the pause is over.
	// Asking on regardless keeps the limit in place, for ws and for every
	// session that shares the login.
	pause := filepath.Join(runDir(), "github-pause")
	if st, err := os.Stat(pause); err == nil && time.Since(st.ModTime()) < ghPause {
		return fmt.Errorf("github search %q: GitHub is rate limiting this login; next try %s", q, st.ModTime().Add(ghPause).Local().Format("15:04"))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "gh", "api", "graphql", "-f", "query="+query, "-f", "q="+q)
	if tok != "" {
		// The environment, not argv: argv is world-readable in /proc.
		cmd.Env = append(os.Environ(), "GH_TOKEN="+tok)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	b, err := cmd.Output()
	if err == nil {
		err = json.Unmarshal(b, out)
	}
	if err != nil {
		said := strings.TrimSpace(stderr.String())
		if rateLimited(said) {
			_ = os.MkdirAll(filepath.Dir(pause), 0o700)
			_ = os.WriteFile(pause, nil, 0o600)
		}
		return fmt.Errorf("github search %q: %w: %s", q, err, oneLine(short(said, 200)))
	}
	return nil
}

// ghPause is how long ws leaves GitHub alone after being told to slow down.
const ghPause = 10 * time.Minute

// rateLimited reports whether gh's error is GitHub asking for fewer requests.
func rateLimited(said string) bool {
	s := strings.ToLower(said)
	return strings.Contains(s, "rate limit") || strings.Contains(s, "abuse detection")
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
	lastCommit := func(pr ghPR) (time.Time, string) { return pr.newest() }
	// mark notes, on the item just added for a pull request the user
	// reviewed, how their review stands.
	mark := func(pr ghPR, commits bool, mineAt time.Time) {
		n := len(items)
		if n == 0 || items[n-1].URL != pr.URL {
			return
		}
		// The user's last review that settles something: one that only
		// comments leaves an approval standing.
		var last time.Time
		state := ""
		for _, r := range pr.Reviews.Nodes {
			if strings.EqualFold(r.Author.Login, reviewed.Data.Viewer.Login) && (r.State == "APPROVED" || r.State == "CHANGES_REQUESTED" || r.State == "DISMISSED") && r.SubmittedAt.After(last) {
				last, state = r.SubmittedAt, r.State
			}
		}
		it := &items[n-1]
		it.Commits, it.MineAt = commits, mineAt
		if state == "APPROVED" || state == "CHANGES_REQUESTED" {
			it.SettledAt = last
		}
		// Approved, and that was their last word there: a question they
		// asked afterwards is theirs to see answered.
		it.Approved = state == "APPROVED" && !mineAt.After(last)
	}

	// Review requested from the user personally.
	me := requested.Data.Viewer.Login
	for _, pr := range requested.Data.Search.Nodes {
		// The newest request that is the user's: of them by name, or of a
		// team (see teamRequests). An older one by name was answered by
		// the review they gave then, and must not date a new one of their
		// team; one of another person, or of a bot, is not theirs at all.
		since, reason := pr.UpdatedAt, "Review requested by @"+pr.Author.Login
		bot := isBot(pr.Author)
		// Asked by a person at any time, of the user or of a team: it is
		// a person's request, whatever a bot asked for afterwards.
		person := false
		var newest time.Time
		for _, e := range pr.TimelineItems.Nodes {
			byName, team := strings.EqualFold(e.RequestedReviewer.Login, me), e.RequestedReviewer.Typename == "Team"
			if (byName || team) && !isBot(e.Actor) {
				person = true
			}
			if (!byName && !team) || e.CreatedAt.Before(newest) {
				continue
			}
			newest, since = e.CreatedAt, e.CreatedAt
			bot = isBot(e.Actor)
			reason = "Review requested by @" + e.Actor.Login
			if team {
				reason = "Review requested of your team by @" + e.Actor.Login
			}
		}
		add(pr, "review", reason, since)
		if n := len(items); n > 0 && items[n-1].URL == pr.URL && items[n-1].State == "review" {
			items[n-1].Bot = bot && !person
		}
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
		// A merge of the base branch is no new work to review.
		_, committed := pr.work()
		authorAt, _, _ := activity(pr, is(pr.Author.Login))
		switch {
		case committed.After(mineAt) && !committed.Before(authorAt):
			add(pr, "re-review", "New commits since your review", committed)
			mark(pr, true, mineAt)
		case authorAt.After(mineAt):
			add(pr, "re-review", "@"+pr.Author.Login+" replied since your review", authorAt)
			// Commits pushed before that reply are new to the user too.
			mark(pr, committed.After(mineAt), mineAt)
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

// cloneHeads is, per repo name, the branch each workspace's clone of it is
// on (and its default branch), read once for a whole list of pull requests.
type cloneHeads map[string][]cloneHead

type cloneHead struct{ ws, head, def string }

func (c cloneHeads) of(root, repo string) []cloneHead {
	if hs, ok := c[repo]; ok {
		return hs
	}
	var hs []cloneHead
	heads, _ := filepath.Glob(filepath.Join(root, "*", repo, ".git", "HEAD"))
	for _, h := range heads {
		b, err := os.ReadFile(h)
		if err != nil {
			continue
		}
		def, _ := os.ReadFile(filepath.Join(filepath.Dir(h), "refs", "remotes", "origin", "HEAD"))
		hs = append(hs, cloneHead{
			ws:   filepath.Base(filepath.Dir(filepath.Dir(filepath.Dir(h)))),
			head: strings.TrimPrefix(strings.TrimSpace(string(b)), "ref: refs/heads/"),
			def:  strings.TrimPrefix(strings.TrimSpace(string(def)), "ref: refs/remotes/origin/"),
		})
	}
	if c != nil {
		c[repo] = hs
	}
	return hs
}

// prWorkspace finds the workspace for a pull request: cdpr's
// <repo>-pr-<number>, or a clone of the repo on the pull request's branch.
// heads may be nil; given, it saves reading the clones for every pull request.
func prWorkspace(root string, it ghItem, heads cloneHeads) string {
	m := prRE.FindStringSubmatch(it.PR)
	if m == nil {
		return ""
	}
	if ws := m[2] + "-pr-" + m[3]; exists(root, ws) {
		return ws
	}
	// A default branch says nothing: every fresh clone is on it, and a
	// contributor's fork often sends its pull request from one.
	if it.HeadRef == "" || it.HeadRef == "main" || it.HeadRef == "master" {
		return ""
	}
	for _, c := range heads.of(root, m[2]) {
		if c.head == it.HeadRef && c.def != it.HeadRef {
			return c.ws
		}
	}
	return ""
}

// The full search asks for every pull request's reviews, comments and
// threads, which GitHub counts as 33 of the 5000 points an hour a login
// has for all its sessions: four of them a minute used up the hour's
// allowance by themselves. So each is preceded by a glance that costs one
// point (which pull requests, when each last changed, its newest commit
// and that commit's checks), and the full search is run only when the
// glance differs from the last one, or after ghFullEvery.
const ghGlance = `query($q: String!) {
  search(query: $q, type: ISSUE, first: 50) {
    issueCount
    nodes { ... on PullRequest { url updatedAt headRefOid mergeable commits(last: 1) { nodes { commit { statusCheckRollup { state } } } } } }
  }
}`

// ghFullEvery is how long a full answer stands in for a new one while the
// glance says nothing changed: what a glance does not see (a thread
// resolved, say) is that late at most.
const ghFullEvery = 10 * time.Minute

type ghKept struct {
	glance string
	at     time.Time
	full   []byte
}

var ghKeep = struct {
	sync.Mutex
	m map[string]ghKept
}{m: map[string]ghKept{}}

// ghSearchKept is ghSearch of the full query for the watcher, which asks
// every minute: answered from what the last full search said while a
// glance shows no change. ask is ghSearch.
func ghSearchKept(tok, q string, out *ghResult, now time.Time, ask func(tok, query, q string, out any) error) error {
	key := tok + "\x00" + q
	var glance json.RawMessage
	if err := ask(tok, ghGlance, q, &glance); err != nil {
		return err
	}
	ghKeep.Lock()
	kept, ok := ghKeep.m[key]
	ghKeep.Unlock()
	if ok && kept.glance == string(glance) && now.Sub(kept.at) < ghFullEvery && now.After(kept.at.Add(-time.Minute)) {
		return json.Unmarshal(kept.full, out)
	}
	var full json.RawMessage
	if err := ask(tok, ghQuery, q, &full); err != nil {
		return err
	}
	if err := json.Unmarshal(full, out); err != nil {
		return err
	}
	ghKeep.Lock()
	// Searches of days gone by are not kept.
	for k, v := range ghKeep.m {
		if now.Sub(v.at) > 2*ghFullEvery {
			delete(ghKeep.m, k)
		}
	}
	ghKeep.m[key] = ghKept{glance: string(glance), at: now, full: full}
	ghKeep.Unlock()
	return nil
}

// newest is when a pull request's newest commit was made, and the state
// of its checks. GitHub gives the last few commits, oldest first.
func (pr ghPR) newest() (time.Time, string) {
	n := pr.Commits.Nodes
	if len(n) == 0 {
		return time.Time{}, ""
	}
	c := n[len(n)-1].Commit
	if c.StatusCheckRollup != nil {
		return c.CommittedDate, c.StatusCheckRollup.State
	}
	return c.CommittedDate, ""
}

// work is a pull request's newest commit that is work on it, and when it
// was made: merges of the base branch into it, by a bot or by hand, are
// passed over, as they bring nothing to review. With nothing but merges
// among the last few, it is the oldest of those.
func (pr ghPR) work() (oid string, at time.Time) {
	n := pr.Commits.Nodes
	for i := len(n) - 1; i >= 0; i-- {
		if c := n[i].Commit; c.Parents.TotalCount < 2 || i == 0 {
			return c.OID, c.CommittedDate
		}
	}
	return "", time.Time{}
}

// ghCommitNode is one commit of a pull request, as GitHub gives it.
type ghCommitNode struct {
	Commit struct {
		OID           string    `json:"oid"`
		CommittedDate time.Time `json:"committedDate"`
		// Two for a merge: the base branch brought in, by a bot or by
		// hand, which is not new work.
		Parents struct {
			TotalCount int `json:"totalCount"`
		} `json:"parents"`
		StatusCheckRollup *struct {
			State string `json:"state"`
		} `json:"statusCheckRollup"`
	} `json:"commit"`
}
