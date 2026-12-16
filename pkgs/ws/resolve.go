package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// A fix that answers a review comment settles its thread. The session
// that made the fix says which threads those are, in the file its replies
// are drafted in ("resolve: on push" on the line after a thread's link),
// and ws resolves them on GitHub once the user has pushed the fix: named
// before the push, done after all of it went out. A thread the session
// only answers, without a change that settles it, is not marked and stays
// open for its reviewer.

const openThreadsQuery = `query($owner: String!, $name: String!, $n: Int!) {
  repository(owner: $owner, name: $name) { pullRequest(number: $n) {
    headRefName headRepository { nameWithOwner }
    reviewThreads(last: 100) { nodes { id isResolved comments(first: 50) { nodes { fullDatabaseId } } } }
  } }
}`

const resolveMutation = `mutation($id: ID!) { resolveReviewThread(input: {threadId: $id}) { thread { isResolved } } }`

// reviewThread is one thread of a pull request: its id for GitHub, whether
// it is resolved, and the comments in it as links have them.
type reviewThread struct {
	ID       string
	Resolved bool
	Comments []int64
}

// parseReviewThreads also gives the branch the pull request is made from,
// as "owner/repo:branch" in lower case.
func parseReviewThreads(b []byte) ([]reviewThread, string, error) {
	var got struct {
		Data struct {
			Repository struct {
				PullRequest *struct {
					HeadRefName    string `json:"headRefName"`
					HeadRepository *struct {
						NameWithOwner string `json:"nameWithOwner"`
					} `json:"headRepository"`
					ReviewThreads struct {
						Nodes []struct {
							ID         string `json:"id"`
							IsResolved bool   `json:"isResolved"`
							Comments   struct {
								Nodes []struct {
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
		return nil, "", err
	}
	if got.Data.Repository.PullRequest == nil {
		return nil, "", fmt.Errorf("GitHub did not give the pull request")
	}
	var out []reviewThread
	for _, t := range got.Data.Repository.PullRequest.ReviewThreads.Nodes {
		th := reviewThread{ID: t.ID, Resolved: t.IsResolved}
		for _, c := range t.Comments.Nodes {
			if id, err := strconv.ParseInt(c.ID, 10, 64); err == nil {
				th.Comments = append(th.Comments, id)
			}
		}
		out = append(out, th)
	}
	head := ""
	if r := got.Data.Repository.PullRequest.HeadRepository; r != nil {
		head = strings.ToLower(r.NameWithOwner + ":" + got.Data.Repository.PullRequest.HeadRefName)
	}
	return out, head, nil
}

// askReviewThreads and resolveThread talk to GitHub as the user, with the
// gh of the host: the same that posts their replies.
var askReviewThreads = func(pr string) ([]reviewThread, string, error) {
	m := prRE.FindStringSubmatch(pr)
	if m == nil {
		return nil, "", fmt.Errorf("%q is not a pull request", pr)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	b, err := exec.CommandContext(ctx, "gh", "api", "graphql", "-f", "query="+openThreadsQuery,
		"-f", "owner="+m[1], "-f", "name="+m[2], "-F", "n="+m[3]).Output()
	if err != nil {
		return nil, "", err
	}
	return parseReviewThreads(b)
}

var resolveThread = func(id string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "gh", "api", "graphql", "-f", "query="+resolveMutation, "-f", "id="+id).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s", one(plain(strings.TrimSpace(string(out))), 200))
	}
	return nil
}

// What ws has resolved, or found resolved, is remembered per workspace:
// the reply files stay as the session wrote them, and a thread its
// reviewer opened again must not be closed by the next push.
func resolvedPath(dir string) string { return filepath.Join(dir, ".ws", "resolved.json") }

func (d draft) threadKey() string { return fmt.Sprintf("%s#%d", strings.ToLower(d.PR), d.Thread) }

func loadResolved(dir string) map[string]int64 {
	out := map[string]int64{}
	if b, err := os.ReadFile(resolvedPath(dir)); err == nil {
		_ = json.Unmarshal(b, &out)
	}
	return out
}

func markResolved(dir string, ds ...draft) error {
	if len(ds) == 0 {
		return nil
	}
	have := loadResolved(dir)
	for _, d := range ds {
		have[d.threadKey()] = time.Now().UnixMilli()
	}
	b, err := json.MarshalIndent(have, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(resolvedPath(dir)), 0o755); err != nil {
		return err
	}
	return os.WriteFile(resolvedPath(dir), append(b, '\n'), 0o644)
}

// toResolve is the threads a workspace's drafts mark to be resolved on
// push, once each, without those dealt with before.
func toResolve(dir string) []draft {
	var out []draft
	was := loadResolved(dir)
	for _, d := range findDraftsAll(dir, "", true) {
		if _, done := was[d.threadKey()]; done || !d.Resolve || d.Thread == 0 {
			continue
		}
		if !slices.ContainsFunc(out, func(o draft) bool { return o.threadKey() == d.threadKey() }) {
			out = append(out, d)
		}
	}
	return out
}

// resolveKey names the marked threads, for the question a yes answers.
func resolveKey(ds []draft) string {
	keys := make([]string, 0, len(ds))
	for _, d := range ds {
		keys = append(keys, d.threadKey())
	}
	slices.Sort(keys)
	return strings.Join(keys, " ")
}

func (d draft) threadLink() string {
	owner, rest, _ := strings.Cut(d.PR, "/")
	repo, n, _ := strings.Cut(rest, "#")
	return fmt.Sprintf("https://github.com/%s/%s/pull/%s#discussion_r%d", owner, repo, n, d.Thread)
}

// resolveNotice says, before anything is pushed, which threads the push
// will have resolved.
func resolveNotice(out io.Writer, ds []draft) {
	if len(ds) == 0 {
		return
	}
	fmt.Fprintf(out, "%sOnce all of it is pushed, ws resolves %s that the session says this change settles:%s\n", bold, plural(len(ds), "review thread"), reset)
	for _, d := range ds {
		line := "    " + d.threadLink()
		if d.Label != "" {
			line += "  (" + one(plain(d.Label), 60) + ")"
		}
		fmt.Fprintln(out, line)
	}
	fmt.Fprintln(out)
}

// resolveMarked resolves the marked threads on GitHub and says what it
// did. Only on a pull request made from a branch that is on the remote
// now as the clone has it (heads): a mark on any other pull request is
// said and left. A thread that is resolved already, or that GitHub does
// not have, is said and passed over; one that fails does not stop the
// others, and is tried again at the next ws push.
func resolveMarked(out io.Writer, dir string, ds []draft, heads []string) (done int) {
	byPR := map[string][]draft{}
	var prs []string
	for _, d := range ds {
		k := strings.ToLower(d.PR)
		if _, ok := byPR[k]; !ok {
			prs = append(prs, k)
		}
		byPR[k] = append(byPR[k], d)
	}
	var dealt []draft
	for _, pr := range prs {
		threads, head, err := askReviewThreads(pr)
		if err != nil {
			fmt.Fprintf(out, "%s: its review threads could not be read (%s): none resolved. ws push tries again.\n", pr, one(plain(err.Error()), 120))
			continue
		}
		if !slices.Contains(heads, head) {
			fmt.Fprintf(out, "%s: not resolved, %s. This push was not to its branch.\n", pr, plural(len(byPR[pr]), "marked thread"))
			continue
		}
		seen := map[string]bool{}
		for _, d := range byPR[pr] {
			i := slices.IndexFunc(threads, func(t reviewThread) bool { return slices.Contains(t.Comments, d.Thread) })
			switch {
			case i < 0:
				fmt.Fprintf(out, "Not resolved, GitHub has no such thread among the last hundred: %s\n", d.threadLink())
			case threads[i].Resolved || seen[threads[i].ID]:
				seen[threads[i].ID] = true
				dealt = append(dealt, d)
			default:
				seen[threads[i].ID] = true
				if err := resolveThread(threads[i].ID); err != nil {
					fmt.Fprintf(out, "Not resolved (%s): %s\n", err, d.threadLink())
					continue
				}
				done++
				dealt = append(dealt, d)
				fmt.Fprintf(out, "Resolved: %s\n", d.threadLink())
			}
		}
	}
	if err := markResolved(dir, dealt...); err != nil {
		fmt.Fprintf(out, "%sWhat was resolved could not be noted (%s): the next push may name these threads again.%s\n", dim, err, reset)
	}
	return done
}
