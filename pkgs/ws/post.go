package main

import (
	"bufio"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
)

// `ws post <pr>` posts what a session drafted for a pull request: replies to
// review threads, a comment on the pull request, and a pending review. It
// posts as the user, from the user's own gh login, and only what the user
// confirms one by one on a terminal. Sessions cannot post: their tokens are
// read-only, and this command refuses to run without a terminal.

// A draft is one reply a session wrote, in a Markdown file in the workspace:
// a line with the link to the thread (or to the pull request, for a comment
// on the pull request itself), then the text to post.
//
//	https://github.com/dapr/dapr/pull/11146#discussion_r4574618995 (go.mod block)
//	Restored the block verbatim.
//
// The text runs to the next link or heading. A session may instead fence it,
// to allow headings inside: <!-- reply --> ... <!-- end -->.
type draft struct {
	PR      string // owner/repo#number
	Thread  int64  // the review comment replied to; 0 for a comment on the pull request
	Label   string
	Body    string
	File    string
	Context string // filled in when posting: who said what, where
	Skip    string // filled in when posting: why it is not offered
	// Filled in when posting: what the user already said in that place
	// that reads nearly like this (a draft edited after it was posted, or
	// a second reply much like the first). Such a draft is offered with
	// that beside it, by itself and never among "all".
	Like string
	// The thread as the draft names it, when that is a reply within a
	// thread: it is posted to the thread's first comment, and remembered
	// as it was drafted.
	drafted int64
	// The session says its pushed change settles the thread: ws resolves
	// it after the push (resolve.go). Written as "resolve: on push" on
	// the line after the link.
	Resolve bool
}

var draftLink = regexp.MustCompile(`^\s*(?:[-*]\s+|#+\s+)?<?https://github\.com/([\w.-]+)/([\w.-]+)/pull/(\d+)(?:#(discussion_r|issuecomment-)(\d+))?>?\s*(?:\((.*)\))?\s*:?\s*$`)

// draftResolve is the line that asks for a thread to be resolved on push.
var draftResolve = regexp.MustCompile(`(?i)^resolve:\s*on push\.?$`)

var draftLabel = regexp.MustCompile(`(?i)^\**(reply|response|comment)\**:\**$`)

// parseDrafts reads the drafts in one file.
func parseDrafts(file, text string) []draft { return parseDraftsAll(file, text, false) }

// parseDraftsAll also gives, when asked, the drafts with no text: a thread
// to resolve on push that gets no reply.
func parseDraftsAll(file, text string, empty bool) []draft {
	var out []draft
	var cur *draft
	var body []string
	fenced := false
	flush := func() {
		if cur != nil {
			cur.Body = strings.TrimSpace(strings.Join(body, "\n"))
			// A label a session put above the text is not part of the reply.
			if first, rest, ok := strings.Cut(cur.Body, "\n"); ok && draftLabel.MatchString(strings.TrimSpace(first)) {
				cur.Body = strings.TrimSpace(rest)
			}
			if cur.Body != "" || (empty && cur.Resolve && cur.Thread != 0) {
				out = append(out, *cur)
			}
		}
		cur, body, fenced = nil, nil, false
	}
	for _, line := range strings.Split(text, "\n") {
		t := strings.TrimSpace(line)
		if m := draftLink.FindStringSubmatch(line); m != nil && !fenced {
			flush()
			// A link to another comment on the pull request is context, not
			// a place a reply can go: only threads and the pull request are.
			if m[4] == "issuecomment-" {
				continue
			}
			cur = &draft{PR: fmt.Sprintf("%s/%s#%s", m[1], m[2], m[3]), Label: m[6], File: file}
			cur.Thread, _ = strconv.ParseInt(m[5], 10, 64)
			continue
		}
		if cur == nil {
			continue
		}
		switch {
		case !fenced && draftResolve.MatchString(t) && strings.TrimSpace(strings.Join(body, "")) == "":
			cur.Resolve = true
		case strings.HasPrefix(t, "<!-- reply"):
			fenced, body = true, nil
		case t == "<!-- end -->":
			flush()
		case !fenced && strings.HasPrefix(t, "#"):
			flush()
		default:
			body = append(body, line)
		}
	}
	flush()
	return out
}

// findDrafts reads the drafts for a pull request from the Markdown files of
// a workspace: at its top and in the folders a session made beside the
// clones (replies/, a project's pr/replies/), but not inside a clone.
func findDrafts(dir, pr string) []draft { return findDraftsAll(dir, pr, false) }

func findDraftsAll(dir, pr string, empty bool) []draft {
	var out []draft
	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			depth := strings.Count(strings.TrimPrefix(path, dir), string(filepath.Separator))
			if _, err := os.Stat(filepath.Join(path, ".git")); path != dir && (err == nil || strings.HasPrefix(d.Name(), ".") || d.Name() == "node_modules" || depth > 4) {
				return filepath.SkipDir
			}
			return nil
		}
		// Nor is what was drafted for the tracker, which names pull
		// requests in passing (linearpost.go).
		// A brief is for the user to read, not to post, whatever links it
		// holds.
		if !strings.HasSuffix(path, ".md") || isBrief(path) || strings.HasPrefix(filepath.Base(path), "linear-") {
			return nil
		}
		b, err := readOwn(path, draftMax)
		if err != nil {
			return nil
		}
		for _, d := range parseDraftsAll(path, string(b), empty) {
			if pr == "" || strings.EqualFold(d.PR, pr) {
				out = append(out, d)
			}
		}
		return nil
	})
	return out
}

// What has been posted is remembered per workspace, so that a reply is
// offered once: the file it was drafted in stays as the session wrote it,
// and would otherwise have ws post, and the Inbox, ask for it again.

// toPost finds what is drafted for a pull request: in the workspaces it
// belongs to, then in the one made to review it alone. A project that names
// it in a wave is where it belongs, and yet its review is written in the
// other. The first that holds something to post is taken; else the first.
func toPost(root, pr string, places []string) (name, dir string, ds []draft, already int, staged stagedReview, hasStaged bool) {
	num := prRE.FindStringSubmatch(pr)[3]
	for _, n := range append(places, prWorkspace(root, ghItem{PR: pr}, nil)) {
		if n == "" || n == name {
			continue
		}
		at := filepath.Join(root, n)
		// Without what was posted before: asked for once.
		d, was := pendingDrafts(at, pr)
		rv, ok := findStagedReview(at, num)
		if has := len(d) > 0 || ok; has || name == "" {
			name, dir, ds, already, staged, hasStaged = n, at, d, was, rv, ok
			if has {
				break
			}
		}
	}
	if len(ds) > 0 || hasStaged {
		return
	}
	// Nowhere it was looked for: a project's task, or another session,
	// may have drafted its replies in a workspace of its own. Replies
	// name their pull request in full; a staged review's folder names
	// only its number, so that is not looked for there.
	es, _ := os.ReadDir(root)
	for _, e := range es {
		n := e.Name()
		if !e.IsDir() || strings.HasPrefix(n, ".") || n == name {
			continue
		}
		at := filepath.Join(root, n)
		// Only its files of replies: any other note there may name the
		// pull request with a link on a line of its own.
		d, was := pendingDrafts(at, pr)
		d = slices.DeleteFunc(d, func(x draft) bool { return !strings.HasPrefix(filepath.Base(x.File), "replies") })
		if len(d) > 0 {
			return n, at, d, was, stagedReview{}, false
		}
	}
	return
}

func postedPath(dir string) string { return filepath.Join(dir, ".ws", "posted.json") }

// key names a draft by what it says and where it goes.
func (d draft) key() string {
	sum := sha256.Sum256([]byte(strings.ToLower(d.PR) + "\x00" + strconv.FormatInt(cmp.Or(d.drafted, d.Thread), 10) + "\x00" + strings.TrimSpace(d.Body)))
	return hex.EncodeToString(sum[:8])
}

// loadPosted is the drafts of a workspace already posted, by key, with when.
func loadPosted(dir string) map[string]int64 {
	out := map[string]int64{}
	if b, err := os.ReadFile(postedPath(dir)); err == nil {
		_ = json.Unmarshal(b, &out)
	}
	if out == nil { // the file is the session's to write: it may hold "null"
		out = map[string]int64{}
	}
	return out
}

// markPosted records drafts as posted.
func markPosted(dir string, ds ...draft) error {
	keys := make([]string, 0, len(ds))
	for _, d := range ds {
		keys = append(keys, d.key())
	}
	return markPostedKeys(dir, keys...)
}

// markPostedKeys records what was posted by its key.
func markPostedKeys(dir string, keys ...string) error {
	if len(keys) == 0 {
		return nil
	}
	posted := loadPosted(dir)
	for _, k := range keys {
		posted[k] = time.Now().Unix()
	}
	b, _ := json.MarshalIndent(posted, "", "  ")
	if err := os.MkdirAll(filepath.Dir(postedPath(dir)), 0o755); err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.%d.tmp", postedPath(dir), os.Getpid())
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, postedPath(dir))
}

// pendingDrafts is the drafts of a workspace for a pull request ("" for
// any) that have not been posted, and how many have.
func pendingDrafts(dir, pr string) (pending []draft, already int) {
	posted := loadPosted(dir)
	for _, d := range findDrafts(dir, pr) {
		if _, ok := posted[d.key()]; ok {
			already++
			continue
		}
		pending = append(pending, d)
	}
	return pending, already
}

type reviewComment struct {
	ID        int64  `json:"id"`
	InReplyTo int64  `json:"in_reply_to_id"`
	Path      string `json:"path"`
	Line      int    `json:"line"`
	Body      string `json:"body"`
	User      struct {
		Login string `json:"login"`
	} `json:"user"`
}

// ghJSON runs gh api and decodes its output.
func ghJSON(out any, args ...string) error {
	b, err := exec.Command("gh", append([]string{"api"}, args...)...).Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return fmt.Errorf("gh api %s: %s", args[len(args)-1], strings.TrimSpace(string(ee.Stderr)))
		}
		return err
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(b, out)
}

// annotate fills in each draft's thread: where it is, what was said, and
// whether the user already had the last word there.
func annotate(ds []draft, comments []reviewComment, me string) {
	byID := map[int64]reviewComment{}
	last := map[int64]reviewComment{} // per thread root, its newest comment
	for _, c := range comments {
		byID[c.ID] = c
		root := c.ID
		if c.InReplyTo != 0 {
			root = c.InReplyTo
		}
		last[root] = c
	}
	for i := range ds {
		d := &ds[i]
		if d.Thread == 0 {
			d.Context = "a comment on the pull request itself"
			continue
		}
		c, ok := byID[d.Thread]
		if !ok {
			d.Skip = "its thread was not found (deleted, or the link is wrong)"
			continue
		}
		if c.InReplyTo != 0 { // replies attach to the thread's first comment
			d.drafted, d.Thread = d.Thread, c.InReplyTo
			c = byID[d.Thread]
		}
		where := c.Path
		if c.Line > 0 {
			where += ":" + strconv.Itoa(c.Line)
		}
		d.Context = fmt.Sprintf("%s  @%s wrote:\n%s", where, c.User.Login, quote(c.Body, 8))
		// Skipped only when this very reply is already there. A new reply
		// under the user's own comment is a follow-up (a re-review saying
		// a point is still open), and is offered with a note.
		// What the user already said in the thread that reads nearly like
		// this, below the comment it answers: a draft edited after it was
		// posted would be a second reply. Shown, and the user says which.
		for _, said := range comments {
			if root := cmp.Or(said.InReplyTo, said.ID); root == d.Thread && said.ID != c.ID && strings.EqualFold(said.User.Login, me) && sameSaid(said.Body, d.Body) {
				d.Like = said.Body
				break
			}
		}
		if d.Skip != "" {
			continue
		}
		if l := last[d.Thread]; strings.EqualFold(l.User.Login, me) {
			if strings.TrimSpace(l.Body) == strings.TrimSpace(d.Body) {
				d.Skip = "this reply is already posted in the thread"
			} else if l.ID != c.ID {
				d.Context += "\n(You wrote the last reply in this thread: " + oneLine(short(l.Body, 80)) + ")"
			} else {
				d.Context += "\n(Nobody has answered yet; this adds to your own comment.)"
			}
		}
	}
}

// reviewSize says what a staged review holds.
func reviewSize(rv stagedReview) string {
	switch n := len(rv.Comments); {
	case n == 0:
		return "a summary only, no inline comments"
	case n == 1:
		return "1 inline comment"
	default:
		return fmt.Sprintf("%d inline comments", n)
	}
}

// prReview is a review on a pull request, as GitHub lists them.
type prReview struct {
	ID          int64     `json:"id"`
	State       string    `json:"state"` // PENDING, COMMENTED, APPROVED, CHANGES_REQUESTED, DISMISSED
	Body        string    `json:"body"`
	CommitID    string    `json:"commit_id"`
	SubmittedAt time.Time `json:"submitted_at"`
	User        struct {
		Login string `json:"login"`
	} `json:"user"`
}

// reviewedAt is the user's newest submitted review of the commit a pull
// request is at, if they have given one. A draft is none, nor is one that
// was dismissed.
func reviewedAt(reviews []prReview, me, head string) (prReview, bool) {
	var newest prReview
	for _, r := range reviews {
		if head == "" || r.CommitID != head || !strings.EqualFold(r.User.Login, me) || r.State == "PENDING" || r.State == "DISMISSED" {
			continue
		}
		if r.SubmittedAt.After(newest.SubmittedAt) {
			newest = r
		}
	}
	return newest, !newest.SubmittedAt.IsZero()
}

// quote indents text as a quotation, cut to n lines.
func quote(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = append(lines[:n], "...")
	}
	return "    > " + strings.Join(lines, "\n    > ")
}

// post walks the user through what was drafted for a pull request and posts
// what they confirm. from names workspaces to look in first.
func post(w world, name string, sc *script, from ...string) error {
	postQuit = false
	// A workspace, and no pull request: what it drafted for Linear.
	if _, isPR := prKey(name); !isPR {
		if ws := strings.TrimRight(name, "/"); plainWorkspace(ws) && dirID(filepath.Join(w.root, ws)) != "" {
			return postLinear(w, ws, sc)
		}
	}
	pr, ok := prKey(name)
	if !ok {
		return fmt.Errorf("%q is not a pull request (owner/repo#number, or its URL)", name)
	}
	if sc == nil && (!term(os.Stdin) || !term(os.Stdout)) {
		return fmt.Errorf("ws post asks you to confirm each thing it posts, so it runs only on a terminal")
	}
	if err := loggedIn(); err != nil {
		return err
	}
	m := prRE.FindStringSubmatch(pr)
	repo, num := m[1]+"/"+m[2], m[3]

	var me struct {
		Login string `json:"login"`
	}
	if err := ghJSON(&me, "user"); err != nil {
		return err
	}
	in := bufio.NewReader(os.Stdin)
	ask := func(prompt string) string {
		fmt.Print(prompt)
		s, _ := in.ReadString('\n')
		return strings.ToLower(strings.TrimSpace(s))
	}
	// From the phone the questions are answered by the script.
	q := func(prompt, id string, choices ...choice) string {
		if sc != nil {
			return sc.ask(os.Stdout, id, choices...)
		}
		return ask(prompt)
	}
	posted := 0
	// What was refused for naming Claude as an author or linking to a
	// session (attribution.go): its session is told, to put it right.
	var carried []string
	// By reply: one the user put right here and posted is refused no more.
	carriedBy := map[int]string{}

	// Replies and comments a session drafted in the workspace: the one
	// the caller names first (from), then the one the pull request
	// belongs to.
	places := slices.Clone(from)
	if dir, err := pathOf(w, pr); err == nil {
		places = append(places, workspaceOf(w.root, dir))
	}
	wsName, wsDir, ds, already, staged, hasStaged := toPost(w.root, pr, places)
	// What it also drafted for the tracker is said at the end: that is
	// posted by workspace.
	defer func() {
		for _, n := range append([]string{wsName}, places...) {
			if n != "" && offersLinear(filepath.Join(w.root, n)) {
				fmt.Printf("%s also drafted an update for Linear: ws post %s\n", n, n)
				return
			}
		}
	}()
	// Whose text this is, when it is not the pull request's own workspace
	// or the row it was asked from.
	if (len(ds) > 0 || hasStaged) && wsName != "" && !slices.Contains(places, wsName) {
		fmt.Printf("%sDrafted in the workspace %s.%s\n", bold, wsName, reset)
	}
	if already > 0 {
		fmt.Printf("%s%d replies or comments drafted for %s are already posted, and not shown again.%s\n", dim, already, pr, reset)
	}
	// The way across to the session that drafted this: to have it changed,
	// not only refused. What is left is offered again by the next ws post.
	// The user has done their part: nothing more is asked here, and the
	// row waits until something happens on the pull request.
	wait := func() error {
		if err := setWaiting(w.statePath, false, pr, wsName); err != nil {
			return err
		}
		fmt.Println("Left as it is. It waits for GitHub now, and comes back when something happens there (ws wait --off takes that back).")
		return nil
	}
	talk := func() error {
		fmt.Printf("\n%d posted. Opening the session (Ctrl+\\ leaves it); run ws post %s again for what is left.\n", posted, pr)
		if wsName != "" {
			return openName(w, wsName)
		}
		return openName(w, pr)
	}
	// Once something was posted, its session is told, so that it says where
	// things stand now and the row leaves the list.
	defer func() {
		if wsName == "" {
			return
		}
		for _, why := range carriedBy {
			if !slices.Contains(carried, why) {
				carried = append(carried, why)
			}
		}
		slices.Sort(carried)
		if len(carried) > 0 {
			home, _ := os.UserHomeDir()
			_ = send(w.root, w.sessionsDir, home, wsName, fmt.Sprintf("[ws] ws post refused what you drafted for %s: %s. Nothing that goes out in the user's name names Claude as an author or links to a session: take it out, and say with ws status when it is ready again.", pr, strings.Join(carried, "; ")))
		}
		if posted == 0 {
			return
		}
		home, _ := os.UserHomeDir()
		// From the phone each thing is posted by a run of its own: the
		// session is told once, when nothing is left.
		if sc != nil {
			left, _ := pendingDrafts(wsDir, pr)
			if _, staged := findStagedReview(wsDir, num); len(left) > 0 || staged {
				return
			}
		}
		text := fmt.Sprintf("[ws] The user posted %d of what you drafted for %s. Nothing of that is left to post. Say where this stands now with ws status.", posted, pr)
		_ = send(w.root, w.sessionsDir, home, wsName, text)
	}()
	// What the session says of what it staged, before any question.
	if wsDir != "" {
		printBrief(os.Stdout, wsDir, pr)
	}
	// First, what the answers ahead will do: which are public at once, and
	// which only make a draft.
	if len(ds) > 0 || hasStaged {
		fmt.Printf("%sFor %s:%s  %s\n", bold, pr, reset, link("https://github.com/"+repo+"/pull/"+num))
		if len(ds) > 0 {
			fmt.Printf("  %d replies or comments. Each is asked for by itself, and y posts it publicly at once; a shows the rest and posts them all on one more yes.\n", len(ds))
		}
		if hasStaged {
			fmt.Printf("  Then a review (%s). y makes it a private draft on GitHub; you submit it in the browser.\n", reviewSize(staged))
		}
	}
	if len(ds) > 0 {
		var comments []reviewComment
		// --slurp gives one array of pages.
		var pages [][]reviewComment
		if err := ghJSON(&pages, "--paginate", "--slurp", "repos/"+repo+"/pulls/"+num+"/comments?per_page=100"); err != nil {
			return err
		}
		for _, p := range pages {
			comments = append(comments, p...)
		}
		annotate(ds, comments, me.Login)
		// A comment on the pull request itself has no thread to look in:
		// it is already there when the user has said the very same.
		if slices.ContainsFunc(ds, func(d draft) bool { return d.Thread == 0 }) {
			var said [][]reviewComment
			if err := ghJSON(&said, "--paginate", "--slurp", "repos/"+repo+"/issues/"+num+"/comments?per_page=100"); err != nil {
				return err
			}
			for i := range ds {
				for _, page := range said {
					for _, c := range page {
						if ds[i].Thread == 0 && strings.EqualFold(c.User.Login, me.Login) && strings.TrimSpace(c.Body) == strings.TrimSpace(ds[i].Body) {
							ds[i].Skip = "this comment is already on the pull request"
						} else if ds[i].Thread == 0 && ds[i].Like == "" && strings.EqualFold(c.User.Login, me.Login) && sameSaid(c.Body, ds[i].Body) {
							ds[i].Like = c.Body
						}
					}
				}
			}
		}
		// What is found there already is remembered, not shown again.
		var there []draft
		for _, d := range ds {
			if strings.Contains(d.Skip, "already") {
				there = append(there, d)
			}
		}
		if sc == nil || !sc.dry {
			_ = markPosted(wsDir, there...)
		}
	}
	show := func(i int) {
		d := ds[i]
		fmt.Printf("\n%s[%d/%d] %s%s", bold, i+1, len(ds), pr, reset)
		if d.Label != "" {
			fmt.Printf("  (%s)", d.Label)
		}
		fmt.Printf("\n%s\n\n%sYour reply%s (from %s):\n%s\n\n", d.Context, bold, reset, filepath.Base(d.File), indent(d.Body))
	}
	// all: the user has read every one that is left and said yes to them
	// together, so those are posted without a question each.
	all := false
	for i, d := range ds {
		if all && d.Skip == "" && d.Like == "" {
			fmt.Printf("%s[%d/%d]%s %s  ", bold, i+1, len(ds), reset, d.Label)
		} else {
			show(i)
		}
		if d.Skip != "" {
			fmt.Printf("%sSkipped: %s%s\n", dim, d.Skip, reset)
			continue
		}
		// Those after this one that would be posted too.
		var left []int
		for j := i + 1; j < len(ds); j++ {
			if ds[j].Skip == "" && ds[j].Like == "" {
				left = append(left, j)
			}
		}
		// One much like what is there already: said, and asked for by
		// itself whatever was said of the others.
		if d.Like != "" {
			fmt.Printf("%sYou already said nearly this there:%s\n%s\n%sPosted, it is a second comment beside that one. ws does not change a comment: edit it on GitHub if that is what is wanted.%s\n\n", red, reset, indent(quote(d.Like, 12)), dim, reset)
		}
	answer:
		for {
			a := "y"
			if !all || d.Like != "" {
				// Together only at the terminal: from the phone each is
				// answered by itself.
				together := ""
				if len(left) > 0 && sc == nil && d.Like == "" {
					together = fmt.Sprintf("[a]ll %d  ", len(left)+1)
				}
				if d.Like != "" {
					a = q("Post it as a second comment, as @"+me.Login+"? [y]es  [d]one: it is the one already there, do not offer it again  [n]o  [e]dit  [o]pen session  [q]uit: ", "again-"+ds[i].key(), choice{"d", "It is the one already there: do not offer it again"}, choice{"y", "Post it as a second comment, as @" + me.Login})
				} else {
					a = q("Post this publicly now as @"+me.Login+"? [y]es  "+together+"[n]o  [e]dit  [o]pen session  [w]ait for GitHub  [q]uit: ", "reply-"+ds[i].key(), choice{"y", "Post publicly as @" + me.Login})
				}
				if (a == "a" || a == "all") && together != "" {
					// Nothing is posted that was not shown before the yes.
					for _, j := range left {
						show(j)
					}
					if yes := ask(fmt.Sprintf("Post all %d publicly now as @%s: the one before these, and these %d? [y]es  [n]o: ", len(left)+1, me.Login, len(left))); yes != "y" && yes != "yes" {
						fmt.Printf("None posted. One at a time, then: back at [%d/%d].\n", i+1, len(ds))
						continue
					}
					all, a = true, "y"
				}
			}
			switch a {
			case "w", "wait":
				return wait()
			case "o", "open":
				return talk()
			case "y", "yes":
				if err := attributionIn("this reply", d.Body); err != nil {
					fmt.Printf("%sNot posted: %s (e edits it here).%s\n", red, err, reset)
					stepLeft("a reply was not posted")
					carriedBy[i] = err.Error()
					if all {
						all = false
						show(i)
					}
					continue
				}
				var err error
				if d.Thread != 0 {
					err = ghJSON(nil, "-X", "POST", "-f", "body="+d.Body, fmt.Sprintf("repos/%s/pulls/%s/comments/%d/replies", repo, num, d.Thread))
				} else {
					err = ghJSON(nil, "-X", "POST", "-f", "body="+d.Body, "repos/"+repo+"/issues/"+num+"/comments")
				}
				if err != nil {
					fmt.Printf("%sNot posted: %s%s\n", red, err, reset)
					stepLeft("a reply was not posted")
					// The rest are asked for one at a time again.
					if all {
						all = false
						show(i)
					}
					continue
				}
				fmt.Println(green + "Posted." + reset)
				delete(carriedBy, i)
				posted++
				// As it was drafted, whatever it was edited to here: the
				// file still holds that, and must not offer it again.
				if err := markPosted(wsDir, ds[i]); err != nil {
					fmt.Printf("%sNot remembered as posted (%s): ws post may offer it again; answer n.%s\n", dim, err, reset)
				}
				break answer
			case "d", "done":
				if d.Like == "" {
					continue
				}
				if err := markPosted(wsDir, ds[i]); err != nil {
					fmt.Printf("%sNot remembered (%s): ws post may offer it again.%s\n", dim, err, reset)
				} else {
					fmt.Println("Not posted, and not offered again.")
				}
				break answer
			case "n", "no", "":
				break answer
			case "e", "edit":
				if edited, err := edit(d.Body); err != nil {
					fmt.Printf("%s%s%s\n", red, err, reset)
				} else {
					d.Body = edited
					fmt.Printf("\n%s\n\n", indent(d.Body))
				}
			case "q", "quit":
				fmt.Printf("\n%d posted.\n", posted)
				// Left before the end: what remains is still to post.
				postQuit = true
				stepLeft("left before all of it was gone through")
				return nil
			}
		}
	}

	// A review a session staged on GitHub (the draft-pr-review skill), which
	// nobody else sees until it is submitted.
	var reviews []prReview
	if err := ghJSON(&reviews, "repos/"+repo+"/pulls/"+num+"/reviews?per_page=100"); err != nil {
		return err
	}
	pending, declined, second := false, false, false
	for _, r := range reviews {
		pending = pending || (r.State == "PENDING" && strings.EqualFold(r.User.Login, me.Login))
	}
	// A review the user has already given of the very commit the pull
	// request is at: a staged one would only say it again.
	var head struct {
		Head struct {
			SHA string `json:"sha"`
		} `json:"head"`
	}
	if hasStaged && !pending && ghJSON(&head, "repos/"+repo+"/pulls/"+num) == nil {
		if r, ok := reviewedAt(reviews, me.Login, head.Head.SHA); ok {
			fmt.Printf("\n%sYou have already reviewed %s at its newest commit: %s, %s ago.%s\nA review is staged in %s all the same (%s). Its author has pushed nothing since yours.\n",
				yellow, pr, strings.ToLower(strings.ReplaceAll(r.State, "_", " ")), ago(time.Since(r.SubmittedAt)), reset, filepath.Base(staged.Dir), reviewSize(staged))
			// Staged before the user's own review: theirs has overtaken
			// it. It is put aside where it lies, so that no row offers it
			// again, and nothing is asked.
			// Only a review that settles something (an approval, changes
			// requested): the one GitHub records for a reply in a thread,
			// perhaps posted a moment ago, overtakes nothing. And not when
			// its session has said since that its review must still go.
			said, _ := loadDeclared(filepath.Dir(staged.Dir))
			settles := r.State == "APPROVED" || r.State == "CHANGES_REQUESTED"
			if at := stagedAt(staged.Dir); sc == nil && settles && !at.IsZero() && r.SubmittedAt.After(at) && !time.UnixMilli(said.At).After(r.SubmittedAt) {
				if err := writeMark(filepath.Join(staged.Dir, overtakenMark), fmt.Sprintf("you reviewed %s (%s) on %s, after this was staged\n", pr, strings.ToLower(r.State), r.SubmittedAt.Local().Format("02/01/2006 15:04"))); err != nil {
					return err
				}
				stagedIn.forget(filepath.Dir(staged.Dir))
				fmt.Printf("It was staged before your review, so it is put aside: no row offers it again. It is kept in %s.\nFor a second review all the same, remove %s there and run: ws post %s\n", staged.Dir, overtakenMark, pr)
				// The row is dealt with, and its session is told, so
				// that it does not go on saying there is a review to post.
				setAside(w, pr, wsName)
				if wsName != "" {
					if home, err := os.UserHomeDir(); err == nil {
						_ = send(w.root, w.sessionsDir, home, wsName, fmt.Sprintf("[ws] The review you staged for %s was put aside: the user reviewed it themselves (%s) after you staged it. Nothing of it is left to post. Say where you stand with ws status: `done`, or `waiting` with what you wait on.", pr, strings.ToLower(strings.ReplaceAll(r.State, "_", " "))))
					}
				}
				return nil
			}
			// From the phone it is one question, the next: asked there as
			// a second review.
			a := "y"
			if sc != nil {
				second = true
			} else {
				a = ask("Create a second review anyway? [y]es  [N]o  [w]ait for GitHub  [o]pen session: ")
			}
			if a == "o" || a == "open" {
				return talk()
			}
			if a == "w" || a == "wait" {
				return wait()
			}
			if a != "y" && a != "yes" {
				fmt.Println("Left as it is. To drop the staged one: remove " + staged.Dir)
				declined = true
			}
		}
	}

	// A review a session staged in the workspace: created as a draft, then
	// read and submitted by the user in the browser.
	switch {
	case declined: // the user said not to: it stays staged, and is not made
	case hasStaged && pending:
		fmt.Printf("\n%sA review is staged in %s, but you already have a draft review on %s and GitHub allows one.%s\nSubmit or discard that one first (below, or in the browser).\n", yellow, filepath.Base(staged.Dir), pr, reset)
	case hasStaged:
		fmt.Printf("\n%sReview staged for %s%s (%s): %s\n", bold, pr, reset, filepath.Base(staged.Dir), reviewSize(staged))
		if staged.Body != "" {
			fmt.Printf("%s\n", indent(staged.Body))
		}
		for _, c := range staged.Comments {
			where := fmt.Sprintf("%s:%d", c.Path, c.Line)
			if c.StartLine > 0 {
				where = fmt.Sprintf("%s:%d-%d", c.Path, c.StartLine, c.Line)
			}
			fmt.Printf("\n  %s%s%s\n%s\n", bold, where, reset, indent(c.Body))
		}
		a := q("\nCreate this on GitHub as a draft only you can see, and open it in the browser? [y]es  [n]o  [w]ait for GitHub  [o]pen session: ",
			askID("staged", pr, staged.Body, fmt.Sprintf("%+v %v %s", staged.Comments, second, head.Head.SHA)), choice{"y", stagedLabel[second]})
		if a == "o" || a == "open" {
			return talk()
		}
		if a == "w" || a == "wait" {
			return wait()
		}
		if a == "y" || a == "yes" {
			if err := staged.create(repo, num); err != nil {
				fmt.Printf("%sNot created: %s%s\n", red, err, reset)
				if ae := (attributionErr{}); errors.As(err, &ae) {
					carried = append(carried, err.Error())
				}
				stepLeft("the review was not created")
			} else {
				url := "https://github.com/" + repo + "/pull/" + num
				fmt.Printf("%sDraft created.%s Nobody else sees it yet.\nRead it at %s: its comments show there as pending. \"Finish your review\", on the Files changed tab, submits it (or run ws post again to submit it from here).\n", green, reset, url)
				if len(staged.Comments) == 0 {
					fmt.Println("It holds the summary only, so no comments show on the page: the summary is in the \"Finish your review\" box.")
				}
				if sc == nil {
					_ = exec.Command("xdg-open", url).Start()
				}
				// The rest is in the browser: its rows leave the list for
				// a while, and come back if the draft is still not
				// submitted. They are not dealt with yet.
				putBy(w.statePath, pr, wsName)
				stepLeft("the draft is still to submit")
				return nil
			}
		}
	}

	for _, r := range reviews {
		if r.State != "PENDING" || !strings.EqualFold(r.User.Login, me.Login) {
			continue
		}
		var cs []reviewComment
		_ = ghJSON(&cs, fmt.Sprintf("repos/%s/pulls/%s/reviews/%d/comments?per_page=100", repo, num, r.ID))
		fmt.Printf("\n%sPending review on %s%s: %d inline comments\n", bold, pr, reset, len(cs))
		if strings.TrimSpace(r.Body) != "" {
			fmt.Printf("%s\n", indent(r.Body))
		}
		for _, c := range cs {
			where := c.Path
			if c.Line > 0 {
				where += ":" + strconv.Itoa(c.Line)
			}
			fmt.Printf("\n  %s%s%s\n%s\n", bold, where, reset, indent(c.Body))
		}
		a := q("\nSubmit it as @"+me.Login+"? [c]omment  [a]pprove  [r]equest changes  [n]o  [w]ait for GitHub  [o]pen session: ", fmt.Sprintf("pending-%d", r.ID),
			choice{"c", "Submit as a comment"}, choice{"a", "Approve"}, choice{"r", "Request changes"})
		if a == "o" || a == "open" {
			return talk()
		}
		if a == "w" || a == "wait" {
			return wait()
		}
		event := map[string]string{"c": "COMMENT", "a": "APPROVE", "r": "REQUEST_CHANGES"}[a]
		if event == "" {
			continue
		}
		if err := ghJSON(nil, "-X", "POST", "-f", "event="+event, fmt.Sprintf("repos/%s/pulls/%s/reviews/%d/events", repo, num, r.ID)); err != nil {
			fmt.Printf("%sNot submitted: %s%s\n", red, err, reset)
			stepLeft("the review was not submitted")
			continue
		}
		fmt.Println(green + "Submitted." + reset)
		posted++
		pending = false
	}

	// A next round written into the folder of a review that was already
	// created on GitHub is kept back by that folder's mark: said, so that
	// it is neither lost nor an older copy posted in its place.
	if !hasStaged && wsDir != "" {
		if dir := restagedUnder(wsDir, num); dir != "" {
			fmt.Printf("%s%s was created on GitHub before, and comments were written into it since: they are not posted.%s\nA new round goes into a new folder of that name: move the whole old folder away (for example to %s-round1, which ws never posts), then write %s again.\n", red, filepath.Base(dir), reset, filepath.Base(dir), filepath.Base(dir))
			stepLeft("a new round of the review is in a folder already posted")
			if len(ds) == 0 && !pending {
				return nil
			}
		}
	}
	if len(ds) == 0 && !pending && !hasStaged && already > 0 {
		fmt.Printf("Nothing left to post for %s: everything drafted for it is already posted.\n", pr)
		if sc == nil || !sc.dry {
			setAside(w, pr, wsName)
		}
		return nil
	}
	if len(ds) == 0 && !pending && !hasStaged {
		// Said with where it looked and how the pull request stands: "nothing"
		// alone reads as ws not finding what the user knows was written.
		where := "it has no workspace"
		if wsName != "" {
			where = "looked in " + wsDir
		}
		var is struct {
			Merged bool   `json:"merged"`
			State  string `json:"state"`
		}
		_ = ghJSON(&is, "repos/"+repo+"/pulls/"+num)
		fmt.Printf("Nothing drafted for %s: no replies or staged review (a pr%s-review directory) in its workspace, and no draft review on GitHub (%s).\n", pr, num, where)
		for _, r := range reviews {
			if strings.EqualFold(r.User.Login, me.Login) && !r.SubmittedAt.IsZero() {
				fmt.Printf("Your last review of it: %s, %s ago.\n", strings.ToLower(strings.ReplaceAll(r.State, "_", " ")), ago(time.Since(r.SubmittedAt)))
			}
		}
		switch {
		case is.Merged:
			fmt.Println("It has merged: there is nothing left to post.")
		case is.State == "closed":
			fmt.Println("It was closed without merging.")
		default:
			// Its session said there was something to post: ws asks it
			// what, for the user, and its row is out of the Inbox until
			// it has answered. Not one open in a window: what is sent
			// would be typed into the user's line.
			// Only when this is what it spoke of, and it has nothing else
			// to post: a session with replies for another pull request,
			// or an update for the tracker, said nothing wrong.
			said, _ := loadDeclared(wsDir)
			about, _ := prKey(said.PR)
			if wsName != "" && said.Do == "post" && sc == nil && (about == "" || strings.EqualFold(about, pr)) && len(leftToPost(wsDir)) == 0 && !stagedForGitHub(wsDir) && !offersLinear(wsDir) {
				now := time.Now()
				if at := time.UnixMilli(loadStateOr(w.statePath).Asked[wsName]); now.Sub(at) < auditEvery {
					fmt.Printf("%s said it had something to post, was asked what %s ago, and has not staged it yet.\n", wsName, ago(now.Sub(at)))
					stepLeft("nothing was drafted")
					return nil
				}
				h, herr := findHolder(w.root, wsName)
				f := auditFinding{Row: wsName, Step: "post", Why: "it says post and nothing is staged to post for " + pr}
				home, _ := os.UserHomeDir()
				if herr != nil || !h.Attached {
					if err := askAgain(w.statePath, wsName, f, now, func(text string) error { return send(w.root, w.sessionsDir, home, wsName, text) }); err == nil {
						fmt.Printf("%s said it had something to post: it is asked what. Its row is out of the Inbox until it has answered, and comes back by itself.\n", wsName)
						stepLeft("nothing was drafted")
						return nil
					}
				}
			}
			fmt.Println("Nothing waits to be posted for it.")
		}
		return nil
	}
	fmt.Printf("\n%d posted.\n", posted)
	// With nothing left to post, its rows leave the list now, not when the
	// session and GitHub have caught up.
	if left, _ := pendingDrafts(wsDir, pr); wsDir != "" && len(left) == 0 && !hasStaged && !pending {
		if sc == nil || !sc.dry {
			setAside(w, pr, wsName)
		}
	}
	return nil
}

// setAside records that the user dealt with rows, by name, after their
// step was carried out by ws post or ws push (handled.go): they leave the
// Inbox at once, without waiting for the watcher, and come back for
// something new. Recorded with what each is in the Inbox for now, read
// afresh, so that its session saying the same again is nothing new.
func setAside(w world, names ...string) {
	keys := map[string]bool{}
	for _, n := range names {
		if _, isPR := prKey(n); isPR {
			n = strings.ToLower(n)
		}
		if n != "" {
			keys[n] = true
		}
	}
	now := time.Now()
	var with []row
	gh, _ := loadGitHub()
	stamps, stagedIn, staged = memo[stagedMark]{}, memo[bool]{}, memo[bool]{}
	if rs, err := w.fast(now, loadProjects(w.root), gh); err == nil {
		for _, r := range rs {
			if keys[handledKey(r)] {
				with = append(with, r)
				delete(keys, handledKey(r))
			}
		}
	}
	// One with no row now is recorded all the same, by its name alone.
	for k := range keys {
		r := row{Kind: "session", Workspace: k}
		if _, isPR := prKey(k); isPR {
			r = row{Kind: "github", PR: k}
		}
		with = append(with, r)
	}
	_ = markHandled(w.statePath, now, nil, with...)
}

// settleFor is how long a row is put by once a draft review was made for
// it: long enough for the user to submit it in the browser and for
// GitHub to be read again. One not submitted by then comes back.
const settleFor = 2 * time.Minute

// putBy puts rows out of the way for a moment, by name, without their
// being dealt with.
func putBy(statePath string, names ...string) {
	_ = verifyLocked(statePath, func() error {
		st, err := loadState(statePath)
		if err != nil {
			return err
		}
		if st.Snoozed == nil {
			st.Snoozed = map[string]int64{}
		}
		until := time.Now().Add(settleFor).UnixMilli()
		for _, n := range names {
			if n != "" && st.Snoozed[n] < until {
				st.Snoozed[n] = until
			}
		}
		return st.save(statePath)
	})
}

func indent(s string) string {
	return "    " + strings.ReplaceAll(strings.TrimSpace(s), "\n", "\n    ")
}

// edit opens text in the user's editor and returns what they saved.
func edit(text string) (string, error) {
	f, err := os.CreateTemp("", "ws-reply-*.md")
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name())
	_, _ = f.WriteString(text + "\n")
	f.Close()
	editor := os.Getenv("EDITOR")
	if editor == "" {
		editor = "vi"
	}
	cmd := exec.Command("sh", "-c", editor+` "$1"`, "sh", f.Name())
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%s: %w", editor, err)
	}
	b, err := os.ReadFile(f.Name())
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(string(b)) == "" {
		return "", fmt.Errorf("the reply is empty; keeping the earlier text")
	}
	return strings.TrimSpace(string(b)), nil
}

// resolved holds, for a while, the review threads GitHub has as resolved,
// by pull request, as the watcher last read them.
var resolved memo[map[string][]int64]

// resolvedThreads is, by pull request in lower case, the review comments
// that open threads which are resolved on GitHub.
func resolvedThreads(root string) map[string][]int64 {
	return resolved.get(root, 10*time.Second, func() map[string][]int64 {
		gh, _ := loadGitHub()
		return resolvedIn(loadThreads(root), loadPRWatch(root).Pulses, gh.Pulses)
	})
}

// resolvedIn gathers the resolved threads from what the watcher read of
// GitHub: the pull requests it asked about one by one because replies are
// drafted for them (threads.go), and the inbox searches, which only reach
// those that moved lately.
func resolvedIn(asked map[string]prThreads, pulses ...map[string]prPulse) map[string][]int64 {
	out := map[string][]int64{}
	add := func(pr string, ids []int64) {
		for _, id := range ids {
			if k := strings.ToLower(pr); !slices.Contains(out[k], id) {
				out[k] = append(out[k], id)
			}
		}
	}
	for pr, t := range asked {
		add(pr, t.Resolved)
	}
	for _, ps := range pulses {
		for pr, p := range ps {
			add(pr, p.Resolved)
		}
	}
	return out
}

// stillWanted is the drafts whose thread is not resolved: a reply to a
// thread that was resolved on GitHub is no longer something to post, and
// must not keep its row in the user's list. A comment on the pull request
// itself has no thread and stays.
func stillWanted(ds []draft, resolved map[string][]int64) []draft {
	var out []draft
	for _, d := range ds {
		// One the session had resolved by its push is still answered.
		if d.Thread == 0 || d.Resolve || !slices.Contains(resolved[strings.ToLower(d.PR)], d.Thread) {
			out = append(out, d)
		}
	}
	return out
}

// openDrafts is the drafts of a workspace for a pull request ("" for any)
// that are left to post: not posted, and not answering a resolved thread.
func openDrafts(dir, pr string) []draft {
	left, _ := pendingDrafts(dir, pr)
	return stillWanted(left, resolvedThreads(filepath.Dir(dir)))
}

// overtaken reports whether a workspace has drafted replies and every one
// of them answers a thread that has since been resolved.
func overtaken(dir string) bool {
	left, _ := pendingDrafts(dir, "")
	return len(left) > 0 && len(stillWanted(left, resolvedThreads(filepath.Dir(dir)))) == 0
}

// stagedLabel is what the phone's button for a staged review says: a
// second one, of a commit the user has reviewed already, is named so.
var stagedLabel = map[bool]string{false: "Create it as a draft only you see", true: "Create a second review anyway, as a draft only you see"}

// overtakenMark is the file left in a staged review that the user's own
// review of the pull request overtook: it is offered no more, as one that
// was created on GitHub is not.
const overtakenMark = ".overtaken-by-your-review"

// reviewSettled reports whether a staged review's folder is one ws no
// longer offers: created on GitHub, or overtaken.
func reviewSettled(dir string) bool {
	// By the name alone: a link of that name is a mark too, and is never
	// followed.
	for _, mark := range []string{createdMark, overtakenMark} {
		if _, err := os.Lstat(filepath.Join(dir, mark)); err == nil {
			return true
		}
	}
	return false
}

// writeMark leaves a mark in a staged review's folder. The folder is a
// session's to write: the mark is made new, and never through a link the
// session left under its name.
func writeMark(path, text string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(text); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// stagedAt is when a staged review was last written: its newest file.
func stagedAt(dir string) time.Time {
	var newest time.Time
	es, _ := os.ReadDir(dir)
	for _, e := range es {
		if fi, err := e.Info(); err == nil && fi.Mode().IsRegular() && !strings.HasPrefix(e.Name(), ".") && fi.ModTime().After(newest) {
			newest = fi.ModTime()
		}
	}
	return newest
}

// leftToPost is the pull requests a workspace has replies or comments
// left to post for, in the order they are drafted in.
func leftToPost(dir string) []string {
	var out []string
	for _, d := range openDrafts(dir, "") {
		if pr, ok := prKey(d.PR); ok && !slices.ContainsFunc(out, func(o string) bool { return strings.EqualFold(o, pr) }) {
			out = append(out, pr)
		}
	}
	return out
}

// postQuit is set when the user left the last ws post with q: whoever
// goes on to another pull request for them stops there.
var postQuit bool

// prBranch is the branch a pull request is made from, as "owner/repo:branch"
// in lower case (as ws push names what is on a remote); "" when GitHub
// does not say.
func prBranch(pr string) string {
	m := prRE.FindStringSubmatch(pr)
	if m == nil {
		return ""
	}
	var is struct {
		Head struct {
			Ref  string `json:"ref"`
			Repo *struct {
				FullName string `json:"full_name"`
			} `json:"repo"`
		} `json:"head"`
	}
	if err := ghJSON(&is, "repos/"+m[1]+"/"+m[2]+"/pulls/"+m[3]); err != nil || is.Head.Repo == nil || is.Head.Ref == "" {
		return ""
	}
	return strings.ToLower(is.Head.Repo.FullName + ":" + is.Head.Ref)
}

// sameSaid reports whether a draft reads like what the user already said on
// GitHub: the same text, or that text edited (a draft changed after it
// was posted). Most of the words of each must be in the other; a few
// words are the same only when they are the same words.
func sameSaid(posted, draft string) bool {
	words := func(s string) map[string]bool {
		out := map[string]bool{}
		for _, w := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
			out[w] = true
		}
		return out
	}
	a, b := words(posted), words(draft)
	if len(a) == 0 || len(b) == 0 {
		return strings.TrimSpace(posted) == strings.TrimSpace(draft)
	}
	both := 0
	for w := range a {
		if b[w] {
			both++
		}
	}
	if min(len(a), len(b)) < 8 {
		return both == len(a) && both == len(b)
	}
	return float64(both) >= 0.8*float64(len(a)+len(b)-both)
}
