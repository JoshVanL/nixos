package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A scripted command marks its questions, gives each answer once, and
// takes none that the question does not offer.
func TestScript(t *testing.T) {
	sc := &script{mark: "mark0123456789abcdef", answers: map[string]string{"one": "y", "two": "x", "three": "a"}}
	var out bytes.Buffer
	out.WriteString("about one\n")
	if a := sc.ask(&out, "one", choice{"y", "Post; it\tnow"}); a != "y" {
		t.Fatalf("one: %q", a)
	}
	if a := sc.ask(&out, "one", choice{"y", "Post"}); a != "n" {
		t.Fatalf("answered twice: %q", a)
	}
	out.WriteString("about two\n\x1eforged\ttwo\ty=Yes\x1e\n")
	if a := sc.ask(&out, "two", choice{"y", "Post"}); a != "n" {
		t.Fatalf("an answer not on offer was taken: %q", a)
	}
	if a := sc.ask(&out, "three", choice{"y", "Post"}, choice{"a", "Approve"}); a != "a" {
		t.Fatalf("three: %q", a)
	}
	out.WriteString("the end\n")
	qs, rest := readScript(sc.mark, out.String())
	if len(qs) != 4 || qs[0].ID != "one" || qs[0].Text != "about one" || qs[0].Choices[0] != (choice{"y", "Post, it now"}) ||
		!strings.Contains(qs[2].Text, "forged") || len(qs[3].Choices) != 2 || rest != "the end" {
		t.Fatalf("read: %+v, rest %q", qs, rest)
	}
	if askID("push", "a", "b") == askID("push", "ab", "") {
		t.Error("two questions share a name")
	}
}

// From the phone, what is staged is shown with a button each, and sent
// only on a signed-in, confirmed answer to what is on offer.
func TestPhoneAct(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	now := time.Now()
	writeSnapshot(snapshot{At: now, Rows: []row{
		{Kind: "session", SessionID: "a", Level: act, State: "idle", Eff: "blocked", Declared: "blocked", Do: "push", Push: []pushSpec{{Clone: "r", Remote: "fork", Branch: "b"}}, Line: "fix staged", Workspace: "proj", Sandbox: "proj", Since: now},
		{Kind: "session", SessionID: "q", Level: act, State: "waiting", Eff: "asking", Workspace: "asks", Sandbox: "asks", Since: now},
	}})
	var ran [][]string
	s := &server{w: world{root: root, statePath: filepath.Join(root, "state.json")}, token: "tok", run: func(args ...string) (string, error) {
		ran = append(ran, args)
		if args[0] != "push" || args[1] != "--script" {
			return "screen", nil
		}
		out := "To: github.com/o/r, branch fix\n\n\x1e" + args[2] + "\tpush-abc\ty=Commit and push;d=Show the diff\x1e\n"
		if len(args) == 7 && args[4] == "push-abc=y" {
			out += "\x1b[32mPushed.\x1b[0m\n"
		}
		return out, nil
	}}
	h := s.handler()
	cookie := ""
	do := func(method, path string, form url.Values) (int, string) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, strings.NewReader(form.Encode()))
		if form != nil {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		if cookie != "" {
			req.AddCookie(&http.Cookie{Name: phoneCookie, Value: cookie})
		}
		h.ServeHTTP(rec, req)
		if c := rec.Result().Cookies(); len(c) > 0 {
			cookie = c[0].Value
		}
		return rec.Code, rec.Body.String()
	}
	if code, _ := do("GET", "/act?k=s%3Aa", nil); code != http.StatusForbidden || len(ran) != 0 {
		t.Fatalf("without signing in: %d, ran %v", code, ran)
	}
	if code, _ := do("POST", "/act", url.Values{"k": {"s:a"}, "token": {"tok"}, "id": {"push-abc"}, "ans": {"y"}}); code != http.StatusForbidden || len(ran) != 0 {
		t.Fatalf("a post without signing in: %d, ran %v", code, ran)
	}
	if code, _ := do("GET", "/login?t=tok", nil); code >= 400 || cookie == "" {
		t.Fatalf("signing in: %d", code)
	}
	code, body := do("GET", "/row?k=s%3Aa", nil)
	if code != http.StatusOK || !strings.Contains(body, `href="/act?k=s%3Aa"`) || !strings.Contains(body, "See it, commit and push") {
		t.Fatalf("the row's page has no way there: %d\n%s", code, body)
	}
	ran = nil
	code, body = do("GET", "/act?k=s%3Aa", nil)
	if code != http.StatusOK || !strings.Contains(body, "branch fix") || !strings.Contains(body, `value="push-abc"`) || !strings.Contains(body, ">Commit and push<") || strings.Contains(body, "\x1e") {
		t.Fatalf("the page: %d\n%s", code, body)
	}
	if len(ran) != 1 || len(ran[0]) != 5 || ran[0][4] != "proj" {
		t.Fatalf("showing it ran %v", ran)
	}
	// Not from the page, an answer not on offer, a row with nothing staged.
	ran = nil
	if code, _ := do("POST", "/act", url.Values{"k": {"s:a"}, "token": {"nope"}, "id": {"push-abc"}, "ans": {"y"}}); code != http.StatusForbidden || len(ran) != 0 {
		t.Fatalf("a post with no token: %d, ran %v", code, ran)
	}
	for _, form := range []url.Values{
		{"k": {"s:a"}, "token": {"tok"}, "id": {"push-old"}, "ans": {"y"}},
		{"k": {"s:a"}, "token": {"tok"}, "id": {"push-abc"}, "ans": {"a"}},
	} {
		ran = nil
		_, body := do("POST", "/act", form)
		if !strings.Contains(body, "no longer what is on offer") || slices0(ran, "--answer") {
			t.Fatalf("%v: sent, or not said\n%s", form, body)
		}
	}
	ran = nil
	if code, _ := do("POST", "/act", url.Values{"k": {"s:q"}, "token": {"tok"}, "id": {"push-abc"}, "ans": {"y"}}); code != http.StatusSeeOther || len(ran) != 0 {
		t.Fatalf("a row with nothing staged: %d, ran %v", code, ran)
	}
	ran = nil
	_, body = do("POST", "/act", url.Values{"k": {"s:a"}, "token": {"tok"}, "id": {"push-abc"}, "ans": {"y"}})
	if !slices0(ran, "push-abc=y") || !strings.Contains(body, "Pushed.") || !strings.Contains(body, "What that did") {
		t.Fatalf("a confirmed answer: ran %v\n%s", ran, body)
	}
	// The list pulled down asks GitHub at once, for the page's own token only.
	ran = nil
	if code, _ := do("POST", "/do", url.Values{"token": {"nope"}, "a": {"refresh"}}); code != http.StatusForbidden || len(ran) != 0 {
		t.Fatalf("a refresh with no token: %d, ran %v", code, ran)
	}
	if code, _ := do("POST", "/do", url.Values{"token": {"tok"}, "a": {"refresh"}}); code != http.StatusSeeOther || !slices0(ran, "--refresh") {
		t.Fatalf("a refresh: %d, ran %v", code, ran)
	}
	if _, body := do("GET", "/", nil); !strings.Contains(body, `id="pull" data-token="tok"`) || !strings.Contains(body, "Pull to refresh") {
		t.Fatal("the list has nothing to pull")
	}
}

// slices0 reports whether any command run had the argument.
func slices0(ran [][]string, arg string) bool {
	for _, r := range ran {
		for _, a := range r {
			if a == arg {
				return true
			}
		}
	}
	return false
}

// A staged review and drafted replies are read as the session's own
// files: what a link points to is neither shown nor posted.
func TestStagedThroughLinks(t *testing.T) {
	ws, outside := t.TempDir(), t.TempDir()
	secret := filepath.Join(outside, "secret.md")
	if err := os.WriteFile(secret, []byte("https://github.com/o/r/pull/5\nnot the session's to show\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(ws, "pr5-review")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dir, "01.md"), []byte("a.go:3\nits own comment\n"), 0o644)
	_ = os.Symlink(secret, filepath.Join(dir, "body.md"))
	rv, ok := findStagedReview(ws, "5")
	if !ok || rv.Body != "" || len(rv.Comments) != 1 {
		t.Fatalf("read through a link: %+v %v", rv, ok)
	}
	// The folder itself a link: not a staged review.
	real := filepath.Join(outside, "pr6-review")
	_ = os.Mkdir(real, 0o755)
	_ = os.WriteFile(filepath.Join(real, "body.md"), []byte("theirs"), 0o644)
	_ = os.Symlink(real, filepath.Join(ws, "pr6-review"))
	if rv, ok := findStagedReview(ws, "6"); ok {
		t.Fatalf("a linked folder taken as staged: %+v", rv)
	}
	_ = os.Symlink(secret, filepath.Join(ws, "replies.md"))
	if ds := findDrafts(ws, ""); len(ds) != 0 {
		t.Fatalf("replies read through a link: %+v", ds)
	}
}

// Another site cannot have the page run a command, and a review made a
// draft from the phone stays offered for submitting.
func TestPhoneActGuards(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	now := time.Now()
	writeSnapshot(snapshot{At: now, Rows: []row{
		{Kind: "session", SessionID: "a", Level: act, State: "idle", Eff: "review", Declared: "review", ReviewOf: "o/r#7", Workspace: "r-pr-7", Sandbox: "r-pr-7", Since: now},
		{Kind: "session", SessionID: "b", Level: act, State: "idle", Eff: "blocked", Declared: "blocked", Do: "post", SaidPR: "other", Workspace: "sly", Sandbox: "sly", Since: now},
	}})
	n := 0
	s := &server{w: world{root: root, statePath: filepath.Join(root, "state.json")}, token: "tok", run: func(args ...string) (string, error) {
		n++
		return "", nil
	}}
	rs, _, _ := s.rows(now)
	a, _ := find(rs, "s:a")
	if cmd := s.actCommand(rs, a); cmd != nil {
		t.Fatalf("nothing staged, and offered: %v", cmd)
	}
	dir := filepath.Join(root, "r-pr-7", "pr7-review")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dir, createdMark), nil, 0o644)
	if cmd := s.actCommand(rs, a); len(cmd) != 2 || cmd[0] != "post" || cmd[1] != "o/r#7" {
		t.Fatalf("a draft made here is not offered for submitting: %v", cmd)
	}
	// What a session names as its pull request is no way to another workspace.
	_ = os.MkdirAll(filepath.Join(root, "sly"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "sly", "replies.md"), []byte("https://github.com/o/r/pull/9\nhi\n"), 0o644)
	b, _ := find(rs, "s:b")
	if cmd := s.actCommand(rs, b); cmd != nil && cmd[1] == "other" {
		t.Fatalf("posts for another workspace: %v", cmd)
	}
	h := s.handler()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/login?t=tok", nil))
	req := httptest.NewRequest("GET", "/act?k=s%3Aa", nil)
	req.AddCookie(rec.Result().Cookies()[0])
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	n = 0
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || n != 0 {
		t.Fatalf("opened from another site: %d, ran %d", rec.Code, n)
	}
}

// The lines of a patch an inline comment can be placed on.
func TestRightLines(t *testing.T) {
	got := rightLines("@@ -10,4 +10,5 @@ func x() {\n ctx\n-old\n+new\n+more\n ctx2\n\\ No newline at end of file\n@@ -40,2 +41,2 @@\n-a\n+b\n c")
	for _, n := range []int{10, 11, 12, 13, 41, 42} {
		if !got[n] {
			t.Errorf("line %d not taken: %v", n, got)
		}
	}
	if got[9] || got[14] || got[40] || got[43] || len(got) != 6 {
		t.Errorf("lines outside the patch taken: %v", got)
	}
}

// The watcher's searches: a cheap glance each time, and the full search
// only when the glance changed or the last full answer is old.
func TestGitHubGlance(t *testing.T) {
	var asked []string
	state := "A"
	ask := func(_, query, _ string, out any) error {
		if query == ghGlance {
			asked = append(asked, "glance")
			return json.Unmarshal([]byte(`{"data":{"search":{"issueCount":1,"nodes":[{"updatedAt":"`+state+`"}]}}}`), out)
		}
		asked = append(asked, "full")
		return json.Unmarshal([]byte(`{"data":{"viewer":{"login":"me"},"search":{"nodes":[{"url":"https://github.com/o/r/pull/1","title":"`+state+`"}]}}}`), out)
	}
	now := time.Now()
	get := func(at time.Time) string {
		t.Helper()
		var r ghResult
		if err := ghSearchKept("tok", "is:pr test-"+t.Name(), &r, at, ask); err != nil || len(r.Data.Search.Nodes) != 1 {
			t.Fatalf("%+v %v", r, err)
		}
		return r.Data.Search.Nodes[0].Title
	}
	if get(now) != "A" || get(now.Add(time.Minute)) != "A" || get(now.Add(2*time.Minute)) != "A" {
		t.Fatal("wrong answer")
	}
	if got := strings.Join(asked, " "); got != "glance full glance glance" {
		t.Fatalf("unchanged: %s", got)
	}
	state, asked = "B", nil
	if get(now.Add(3*time.Minute)) != "B" || strings.Join(asked, " ") != "glance full" {
		t.Fatalf("after a change: %v", asked)
	}
	asked = nil
	if get(now.Add(3*time.Minute+ghFullEvery)) != "B" || strings.Join(asked, " ") != "glance full" {
		t.Fatalf("once the full answer is old: %v", asked)
	}
}

// The workspaces are reached through a link (~/sandbox is one), and a
// worktree names its repository by the path it was made under: the linked
// one. ws reads such a clone all the same, in its jail.
func TestPushWorktreeThroughLink(t *testing.T) {
	if bwrap, err := jailProbe(); err != nil || bwrap == "" {
		t.Skip("no jail here")
	}
	real := filepath.Join(t.TempDir(), "keep")
	link := filepath.Join(t.TempDir(), "home-sandbox")
	ws := filepath.Join(link, "workspace", "proj")
	if err := os.MkdirAll(filepath.Join(real, "workspace", "proj"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	git := func(dir string, args ...string) {
		t.Helper()
		c := exec.Command(gitPath(), append([]string{"-C", dir, "-c", "user.name=x", "-c", "user.email=x@x.invalid", "-c", "init.defaultBranch=main"}, args...)...)
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s", args, out)
		}
	}
	clone := filepath.Join(ws, "dapr")
	if err := os.MkdirAll(clone, 0o755); err != nil {
		t.Fatal(err)
	}
	git(clone, "init", "-q")
	git(clone, "commit", "-q", "--allow-empty", "-m", "first")
	git(clone, "remote", "add", "fork", "https://github.com/someone/dapr")
	if err := os.MkdirAll(filepath.Join(ws, "pq", "pr"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Made under the linked path, as a session in its sandbox makes one.
	tree := filepath.Join(ws, "pq", "pr", "dapr")
	git(clone, "worktree", "add", "-q", "-b", "feat", tree, "HEAD")
	// In its sandbox the linked path is the only one there is, so that is
	// what git wrote down. Here git saw through the link: put it back.
	if err := os.WriteFile(filepath.Join(tree, ".git"), []byte("gitdir: "+filepath.Join(clone, ".git", "worktrees", "dapr")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(clone, ".git", "worktrees", "dapr", "gitdir"), []byte(filepath.Join(tree, ".git")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	w := pushWork{pushSpec: pushSpec{Clone: "pq/pr/dapr", Remote: "fork", Branch: "feat"}}
	w.Dir, _ = filepath.EvalSymlinks(tree)
	w.Root, _ = filepath.EvalSymlinks(ws)
	w.As = ws
	common, err := w.in("rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil || !strings.HasSuffix(strings.TrimSpace(string(common)), "/dapr/.git") {
		t.Fatalf("the worktree's repository was not reached: %q %v", common, err)
	}
	if url, err := w.in("config", "--get", "remote.fork.url"); err != nil || strings.TrimSpace(string(url)) != "https://github.com/someone/dapr" {
		t.Fatalf("its remote: %q %v", url, err)
	}
	// Without the linked name in the jail, this is what failed.
	w.As = ""
	if _, err := w.in("rev-parse", "--git-common-dir"); err == nil {
		t.Error("the test does not show the fault it is for")
	}
}

// A row the user set to wait for GitHub leaves the Inbox, and comes back
// when something happens on its pull request or its session has news.
func TestWaitsOn(t *testing.T) {
	now := time.Now()
	at := now.Add(-time.Hour)
	st := state{Waiting: map[string]int64{"o/r#7": at.UnixMilli(), "wf": at.UnixMilli()}, Woken: map[string]woken{}}
	pr := row{Kind: "github", PR: "o/r#7", Since: at.Add(-time.Minute)}
	if _, ok := waitsOn(st, pr); !ok {
		t.Error("a pull request with nothing new does not wait")
	}
	pr.Since = at.Add(time.Minute)
	if _, ok := waitsOn(st, pr); ok {
		t.Error("a pull request with something new still waits")
	}
	s := row{Kind: "session", Workspace: "wf", Sandbox: "wf", State: "idle", Since: at.Add(-time.Minute), DeclaredAt: at.Add(time.Minute)}
	if _, ok := waitsOn(st, s); !ok {
		t.Error("a status said again right after does not count as news, but ended the wait")
	}
	s.DeclaredAt = at.Add(10 * time.Minute)
	if _, ok := waitsOn(st, s); ok {
		t.Error("a session that said where it stands anew still waits")
	}
	s.DeclaredAt = at.Add(-time.Hour)
	st.Woken["wf"] = woken{At: at.Add(time.Minute).UnixMilli()}
	if _, ok := waitsOn(st, s); ok {
		t.Error("a session handed a change on its pull request still waits")
	}
	st.Woken = map[string]woken{}
	s.State, s.Since = "waiting", at.Add(time.Minute)
	if _, ok := waitsOn(st, s); ok {
		t.Error("a session with a question on its screen still waits")
	}
	if _, ok := waitsOn(st, row{Kind: "session", Workspace: "other"}); ok {
		t.Error("a row nobody set to wait waits")
	}
	// Set, and taken back.
	path := filepath.Join(t.TempDir(), ".ws", "state.json")
	if err := setWaiting(path, false, "a", "b"); err != nil {
		t.Fatal(err)
	}
	if err := setWaiting(path, true, "a"); err != nil {
		t.Fatal(err)
	}
	got, _ := loadState(path)
	if _, a := got.Waiting["a"]; a || got.Waiting["b"] == 0 {
		t.Fatalf("%+v", got.Waiting)
	}
}

// What a key did to a row shows in the list at once, before ws has read
// everything again.
func TestKeysShowAtOnce(t *testing.T) {
	now := time.Now()
	rs := []row{
		{Kind: "session", Workspace: "a", Sandbox: "a", Level: act},
		{Kind: "github", PR: "o/r#7", Level: turn},
		{Kind: "session", Workspace: "c", Sandbox: "c", Level: waiting, Waits: true},
		{Kind: "session", Workspace: "d", Sandbox: "d", Level: act},
	}
	m := ui{rs: rs}
	m.mark("a", "wait")
	m.mark("o/r#7", "done")
	m.mark("c", "unwait")
	if len(m.rs) != 3 || m.rs[0].Level != waiting || !m.rs[0].Waits || m.rs[1].Workspace != "c" || m.rs[1].Waits || m.rs[1].Level != act || m.rs[2].Level != act {
		t.Fatalf("%+v", m.rs)
	}
	// It holds over the next read of the list, and not for ever.
	if got := m.snooze(rs, now); len(got) != 3 || got[0].Level != waiting {
		t.Fatalf("after a read: %+v", got)
	}
	if got := m.snooze(rs, now.Add(time.Minute)); len(got) != 4 || got[0].Level != act {
		t.Fatalf("later: %+v", got)
	}
}

// What the user did since the watcher last drew the list shows when the
// list is read from that drawing.
func TestOwnMarks(t *testing.T) {
	now := time.Now()
	old := now.Add(-time.Hour)
	rs := []row{
		{Kind: "session", Workspace: "gone", Sandbox: "gone", Level: act, Since: old},
		{Kind: "github", PR: "o/r#7", Level: turn, Since: old},
		{Kind: "session", Workspace: "nap", Sandbox: "nap", Level: act, Since: old},
		{Kind: "session", Workspace: "back", Sandbox: "back", Level: waiting, Waits: true, Since: old},
		{Kind: "session", Workspace: "same", Sandbox: "same", Level: act, Since: old},
		{Kind: "session", Workspace: "woke", Sandbox: "woke", Level: act, Since: now},
	}
	st := state{
		Parked:  map[string]int64{"gone": now.UnixMilli(), "woke": now.Add(-time.Minute).UnixMilli()},
		Snoozed: map[string]int64{"nap": now.Add(time.Hour).UnixMilli()},
		Waiting: map[string]int64{"o/r#7": now.UnixMilli()},
	}
	got := ownMarks(rs, st, now)
	if len(got) != 5 || got[0].PR != "o/r#7" || got[0].Level != waiting || !got[0].Waits || got[1].Level != quiet ||
		got[2].Waits || got[2].Level != act || got[3].Level != act || got[4].Workspace != "woke" {
		t.Fatalf("%+v", got)
	}
	if same := ownMarks(rs, state{}, now); len(same) != len(rs) {
		t.Fatal("rows lost with nothing marked")
	}
}

// A push to GitHub goes over SSH, whatever the remote is named for.
func TestPushOver(t *testing.T) {
	for in, want := range map[string]string{
		"https://github.com/dapr/docs":      "git@github.com:dapr/docs.git",
		"https://github.com/dapr/docs.git/": "git@github.com:dapr/docs.git",
		"git@github.com:dapr/docs.git":      "git@github.com:dapr/docs.git",
		"ssh://git@github.com/dapr/docs":    "ssh://git@github.com/dapr/docs",
		"/tmp/bare.git":                     "/tmp/bare.git",
	} {
		if got := pushOver(in); got != want {
			t.Errorf("%s: %s, want %s", in, got, want)
		}
	}
}

// A diff is coloured by ws, by what each line is, and only after what a
// file could have put in it is made visible.
func TestColourDiff(t *testing.T) {
	in := plain("commit abc\n    a message\n\ndiff --git a/f b/f\n--- a/f\n+++ b/f\n@@ -1 +1 @@\n-old \x1b[2K\n+new\n same\n")
	if strings.Contains(in, "\x1b") {
		t.Fatal("a control character got through")
	}
	if got := colourDiff(in, false); got != in {
		t.Fatalf("changed without colour: %q", got)
	}
	got := colourDiff(in, true)
	for _, want := range []string{bold + yellow + "commit abc" + reset, bold + "--- a/f" + reset, bold + "+++ b/f" + reset,
		"\033[36m@@ -1 +1 @@" + reset, red + "-old ?[2K" + reset, green + "+new" + reset, "\n same\n", "\n    a message\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in %q", want, got)
		}
	}
}

// A session marks the threads its pushed change settles; ws resolves
// those, once each, and a reply to one is still posted.
func TestResolveOnPush(t *testing.T) {
	dir := t.TempDir()
	text := "Notes for the user.\n\n" +
		"https://github.com/o/r/pull/7#discussion_r101 (the nil check)\nresolve: on push\nAdded the check.\n\n" +
		"https://github.com/o/r/pull/7#discussion_r102\nresolve: on push\n\n" +
		"https://github.com/o/r/pull/7#discussion_r103\nNot changing this: resolve: on push is for fixes.\n\n" +
		"https://github.com/o/r/pull/7#discussion_r104 (same thread as 101)\nResolve: on push.\nAnd here.\n\n" +
		"https://github.com/o/r/pull/7\nresolve: on push\nAll done.\n"
	if err := os.WriteFile(filepath.Join(dir, "replies-r-7.md"), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	ds := findDrafts(dir, "")
	if len(ds) != 4 || ds[0].Body != "Added the check." || !ds[0].Resolve || ds[1].Thread != 103 || ds[1].Resolve || ds[3].Thread != 0 {
		t.Fatalf("drafts to post: %+v", ds)
	}
	// Resolved on GitHub since, and its reply is still wanted.
	if got := stillWanted(ds, map[string][]int64{"o/r#7": {101, 103}}); len(got) != 3 || got[0].Thread != 101 {
		t.Fatalf("still wanted: %+v", got)
	}
	marked := toResolve(dir)
	if len(marked) != 3 || marked[0].Thread != 101 || marked[1].Thread != 102 || marked[2].Thread != 104 {
		t.Fatalf("to resolve: %+v", marked)
	}
	var notice bytes.Buffer
	resolveNotice(&notice, marked)
	if s := notice.String(); !strings.Contains(s, "3 review threads") || !strings.Contains(s, "pull/7#discussion_r101  (the nil check)") {
		t.Fatalf("notice: %s", s)
	}

	ask, do := askReviewThreads, resolveThread
	defer func() { askReviewThreads, resolveThread = ask, do }()
	heads := []string{pushHead("https://github.com/Fork/r", "Fix-7")}
	askReviewThreads = func(pr string) ([]reviewThread, string, error) {
		return []reviewThread{{ID: "T1", Comments: []int64{101}}, {ID: "T2", Comments: []int64{102}}}, "fork/r:fix-7", nil
	}
	var resolved []string
	resolveThread = func(id string) error {
		if id == "T1" {
			return fmt.Errorf("no")
		}
		resolved = append(resolved, id)
		return nil
	}
	// A push to another branch resolves nothing.
	var out bytes.Buffer
	if n := resolveMarked(&out, dir, marked, []string{"fork/r:other"}); n != 0 || len(resolved) != 0 || !strings.Contains(out.String(), "not to its branch") {
		t.Fatalf("another branch: %d %v %s", n, resolved, out.String())
	}
	// One GitHub does not have is said, and one that fails does not stop the rest.
	out.Reset()
	if n := resolveMarked(&out, dir, marked, heads); n != 1 || resolved[0] != "T2" || !strings.Contains(out.String(), "Not resolved (no)") || !strings.Contains(out.String(), "no such thread") {
		t.Fatalf("resolved %d %v: %s", n, resolved, out.String())
	}
	// What was resolved is not named again; what failed is, and is tried again.
	left := toResolve(dir)
	if len(left) != 2 || left[0].Thread != 101 || left[1].Thread != 104 || resolveKey(left) == resolveKey(marked) {
		t.Fatalf("left: %+v", left)
	}
	askReviewThreads = func(pr string) ([]reviewThread, string, error) {
		return []reviewThread{{ID: "T1", Comments: []int64{101, 104}}}, "fork/r:fix-7", nil
	}
	resolveThread = func(id string) error { resolved = append(resolved, id); return nil }
	if n := resolveMarked(&out, dir, left, heads); n != 1 || len(resolved) != 2 || resolved[1] != "T1" || len(toResolve(dir)) != 0 {
		t.Fatalf("second run: %d %v %+v", n, resolved, toResolve(dir))
	}

	got, head, err := parseReviewThreads([]byte(`{"data":{"repository":{"pullRequest":{"headRefName":"Fix-7","headRepository":{"nameWithOwner":"Fork/r"},"reviewThreads":{"nodes":[{"id":"T9","isResolved":true,"comments":{"nodes":[{"fullDatabaseId":"4574618995"}]}}]}}}}}`))
	if err != nil || len(got) != 1 || got[0].ID != "T9" || !got[0].Resolved || got[0].Comments[0] != 4574618995 || head != heads[0] {
		t.Fatalf("%+v %q %v", got, head, err)
	}
}

// The bar shows the live account's fullest limit from 75%, with its age
// when the reading is old, and nothing for one too old to mean anything.
func TestBarUsage(t *testing.T) {
	now := time.Now()
	acc := func(pct float64, age time.Duration) account {
		return account{Live: true, Usage: &usage{Fetched: now.Add(-age), Limits: []limit{{Label: "week", Percent: pct}, {Label: "session", Percent: 10}}}}
	}
	if got := barUsage(acc(86, time.Minute), now); got != "week 86%" {
		t.Errorf("%q", got)
	}
	if got := barUsage(acc(86, 2*time.Hour), now); !strings.HasPrefix(got, "week 86% (as of ") || strings.Count(got, "as of") != 1 {
		t.Errorf("%q", got)
	}
	if got := barUsage(acc(86, 7*time.Hour), now) + barUsage(acc(40, time.Minute), now) + barUsage(account{Live: true}, now); got != "" {
		t.Errorf("%q", got)
	}
	// A change of login is seen by the files it writes.
	home := t.TempDir()
	a := accounts{home: home}
	if !a.changed().IsZero() {
		t.Error("a login where there is none")
	}
	_ = os.MkdirAll(a.dir(), 0o700)
	_ = os.WriteFile(filepath.Join(a.dir(), ".current"), []byte("x\n"), 0o600)
	if a.changed().IsZero() {
		t.Error("a switch was not seen")
	}
}

// The empty Inbox's animals: each crosses the field and leaves it, they
// never draw outside it, and the list below does not move.
func TestAnimals(t *testing.T) {
	const width = 60
	seen := map[string]bool{}
	for step := 0; step < 2000; step++ {
		ls := animalLines(step, width, 7)
		if len(ls) != animalHeight {
			t.Fatalf("step %d: %d lines", step, len(ls))
		}
		for _, l := range ls {
			if len(l) > width || strings.ContainsAny(l, "`\t") {
				t.Fatalf("step %d: %q", step, l)
			}
			for _, r := range l {
				if r < 0x20 || r > 0x7e {
					t.Fatalf("step %d: not ASCII: %q", step, l)
				}
			}
		}
		seen[strings.Join(ls, "\n")] = true
	}
	if !seen[strings.Repeat("\n", animalHeight-1)] || len(seen) < 200 {
		t.Fatalf("%d pictures, and none empty: %v", len(seen), seen[strings.Repeat("\n", animalHeight-1)])
	}
	if got := animalLines(5, 10, 7); strings.Join(got, "") != "" {
		t.Fatalf("drawn in a field too narrow: %q", got)
	}
	// Which comes is by chance: another first with another seed, each of
	// them in time, and never the same twice running.
	first, all := map[int]bool{}, map[int]bool{}
	for seed := uint64(1); seed < 60; seed++ {
		first[animalAt(0, seed)] = true
	}
	for n := 0; n < 300; n++ {
		all[animalAt(n, 7)] = true
		if animalAt(n, 7) == animalAt(n+1, 7) {
			t.Fatalf("the same animal twice running, at %d", n)
		}
	}
	if len(first) != len(animals) || len(all) != len(animals) {
		t.Fatalf("first: %d of them, in all: %d", len(first), len(all))
	}
	// Only in the interactive list's empty Inbox.
	plain, _ := screen{now: time.Now(), width: 80, view: "inbox"}.inbox(nil, nil)
	moving, _ := screen{now: time.Now(), width: 80, view: "inbox", animate: true, frame: 40}.inbox(nil, nil)
	if len(moving) != len(plain)+1+animalHeight || strings.TrimSpace(strings.Join(moving[len(plain):], "")) == "" {
		t.Fatalf("%d lines against %d:\n%s", len(moving), len(plain), strings.Join(moving, "\n"))
	}
}

// A merge of the base branch into a pull request, by a bot or by hand, is
// not new work: it asks for no new review, and its checks passing again
// is no news.
func TestBaseMergeIsNoNews(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	node := func(oid string, h, parents int) ghCommitNode {
		var n ghCommitNode
		n.Commit.OID, n.Commit.CommittedDate = oid, t0.Add(time.Duration(h)*time.Hour)
		n.Commit.Parents.TotalCount = parents
		return n
	}
	var pr ghPR
	pr.Commits.Nodes = []ghCommitNode{node("a", 1, 1), node("b", 2, 1), node("m1", 5, 2), node("m2", 6, 2)}
	if oid, at := pr.work(); oid != "b" || !at.Equal(t0.Add(2*time.Hour)) {
		t.Fatalf("work: %s %s", oid, at)
	}
	if at, _ := pr.newest(); !at.Equal(t0.Add(6 * time.Hour)) {
		t.Fatalf("newest: %s", at)
	}
	pr.Commits.Nodes = []ghCommitNode{node("m0", 1, 2), node("m1", 5, 2)}
	if oid, _ := pr.work(); oid != "m0" {
		t.Fatalf("nothing but merges: %s", oid)
	}
	if oid, at := (ghPR{}).work(); oid != "" || !at.IsZero() {
		t.Fatal("work where there are no commits")
	}

	what := func(old, now map[string]prPulse) string {
		carryGreen(old, now, time.Now())
		var out []string
		for _, e := range diffPulses(old, now, ghCache{}, t0) {
			out = append(out, e.What)
		}
		return strings.Join(out, "; ")
	}
	theirs := func(head, work string) map[string]prPulse {
		return map[string]prPulse{"o/r#1": {URL: "u", Author: "ann", Head: head, Work: work}}
	}
	if got := what(theirs("b", "b"), theirs("m1", "b")); got != "" {
		t.Errorf("the base merged into someone's pull request: %q", got)
	}
	if got := what(theirs("b", "b"), theirs("m1", "c")); !strings.Contains(got, "pushed new commits") {
		t.Errorf("new work under a merge: %q", got)
	}
	if got := what(theirs("b", ""), theirs("c", "c")); !strings.Contains(got, "pushed new commits") {
		t.Errorf("a read from before work was known: %q", got)
	}
	mine := func(head, work, checks, green string) map[string]prPulse {
		return map[string]prPulse{"o/r#2": {URL: "u", Mine: true, Head: head, Work: work, Checks: checks, Green: green}}
	}
	// Green, then the base merged in: pending, then green again.
	pending := mine("m1", "b", "PENDING", "")
	if got := what(mine("b", "b", "SUCCESS", "b"), pending); got != "" || pending["o/r#2"].Green != "b" {
		t.Errorf("while its checks run again: %q %+v", got, pending)
	}
	if got := what(pending, mine("m1", "b", "SUCCESS", "")); got != "" {
		t.Errorf("passing again after a merge of the base: %q", got)
	}
	if got := what(pending, mine("m1", "b", "FAILURE", "")); got != "CI failed" {
		t.Errorf("failing after a merge of the base: %q", got)
	}
	// New work that passes is news.
	if got := what(mine("c", "c", "PENDING", "b"), mine("c", "c", "SUCCESS", "")); got != "CI passed" {
		t.Errorf("new work passing: %q", got)
	}
}

// Which account to be on: the first in the order that has room; a later
// one only when the live one is full; back the minute an earlier one's
// limit has reset; and never one there is no reading of.
func TestPickAccount(t *testing.T) {
	now := time.Now()
	u := func(session, week float64, resets time.Duration) *usage {
		return &usage{Fetched: now.Add(-time.Minute), Limits: []limit{
			{Label: "session", Percent: session, Resets: now.Add(resets)}, {Label: "week", Percent: week, Resets: now.Add(72 * time.Hour)}}}
	}
	order := []string{"a", "b", "home"}
	accs := func(live string, a, b, home *usage) []account {
		out := []account{{Name: "a", Usage: a}, {Name: "b", Usage: b}, {Name: "home", Usage: home}}
		for i := range out {
			out[i].Live = out[i].Name == live
		}
		return out
	}
	for _, c := range []struct {
		name     string
		accs     []account
		to, note string
	}{
		{"room where it is", accs("a", u(50, 20, time.Hour), u(0, 0, time.Hour), u(0, 0, time.Hour)), "", ""},
		{"full: on to the next", accs("a", u(96, 20, time.Hour), u(10, 30, time.Hour), u(0, 0, time.Hour)), "b", ""},
		{"both full: the last resort", accs("b", u(100, 20, time.Hour), u(100, 30, 2*time.Hour), u(5, 5, time.Hour)), "home", ""},
		{"the first has reset: back to it", accs("home", u(100, 20, -time.Minute), u(100, 30, 2*time.Hour), u(5, 5, time.Hour)), "a", ""},
		{"its week is full: not back to it", accs("home", u(0, 99, -time.Minute), u(100, 30, 2*time.Hour), u(5, 5, time.Hour)), "", ""},
		{"the second has reset, the first not", accs("home", u(100, 20, time.Hour), u(100, 30, -time.Minute), u(5, 5, time.Hour)), "b", ""},
		{"no reading of the last resort: not switched blind", accs("b", u(100, 20, time.Hour), u(100, 30, 2*time.Hour), nil), "", "no other account is known to have room"},
		{"on the last resort with no reading of it, nothing ahead free", accs("home", u(100, 20, time.Hour), u(100, 30, time.Hour), nil), "", ""},
		{"everything full", accs("a", u(100, 20, time.Hour), u(100, 30, time.Hour), u(99, 5, time.Hour)), "", "no other account is known to have room"},
	} {
		to, why, note, _ := pickAccount(c.accs, order, "", now)
		if to != c.to || !strings.Contains(note, c.note) || (c.note == "") != (note == "") || (to != "") != (why != "") {
			t.Errorf("%s: to %q (%s), note %q; want %q, %q", c.name, to, why, note, c.to, c.note)
		}
	}
	// A live account's old reading says nothing of now.
	old := accs("a", u(100, 20, time.Hour), u(0, 0, time.Hour), u(0, 0, time.Hour))
	old[0].Usage.Fetched = now.Add(-3 * time.Hour)
	if to, _, _, _ := pickAccount(old, order, "", now); to != "" {
		t.Errorf("left the live account on a reading hours old: %q", to)
	}
	// No order, or a login that is not saved: never.
	if to, _, _, _ := pickAccount(accs("a", u(100, 0, time.Hour), u(0, 0, 0), u(0, 0, 0)), nil, "", now); to != "" {
		t.Errorf("switched with no order set: %q", to)
	}
	// Chosen by hand: kept while it has room, left when it is full.
	chosen := accs("b", u(50, 20, time.Hour), u(60, 30, time.Hour), u(0, 0, time.Hour))
	if to, _, _, _ := pickAccount(chosen, order, "b", now); to != "" {
		t.Errorf("a switch made by hand was undone: %q", to)
	}
	if to, _, _, _ := pickAccount(chosen, order, "", now); to != "a" {
		t.Errorf("with no hold: %q", to)
	}
	chosen[1].Usage = u(99, 30, time.Hour)
	if to, _, _, full := pickAccount(chosen, order, "b", now); to != "a" || !full {
		t.Errorf("held and full: %q %v", to, full)
	}
	// An account left out of the order is the user's to leave.
	out := append(accs("", u(0, 0, time.Hour), u(0, 0, time.Hour), u(0, 0, time.Hour)), account{Name: "other", Live: true, Usage: u(100, 0, time.Hour)})
	if to, _, _, _ := pickAccount(out, order, "", now); to != "" {
		t.Errorf("left an account that is not in the order: %q", to)
	}
	// A reading that lists no limit is one with nothing used.
	empty := accs("b", &usage{Fetched: now.Add(-50 * time.Hour)}, u(99, 0, time.Hour), nil)
	if to, why, _, _ := pickAccount(empty, order, "", now); to != "a" || !strings.Contains(why, "until ") {
		t.Errorf("an account with nothing used: %q (%s)", to, why)
	}
	// The order is kept, and only of accounts there are.
	a := accounts{home: t.TempDir()}
	for _, n := range []string{"a", "b"} {
		_ = os.MkdirAll(filepath.Join(a.dir(), n), 0o700)
		_ = os.WriteFile(a.creds(n), []byte("{}"), 0o600)
	}
	if err := a.setOrder([]string{"b", "nope"}); err == nil {
		t.Error("an account that is not there was taken")
	}
	if err := a.setOrder([]string{"b", "b"}); err == nil {
		t.Error("an account named twice was taken")
	}
	if err := a.setOrder([]string{"b", "a"}); err != nil || strings.Join(a.order(), " ") != "b a" {
		t.Errorf("order: %v %v", a.order(), err)
	}
	if err := a.setOrder(nil); err != nil || len(a.order()) != 0 {
		t.Errorf("off: %v %v", a.order(), err)
	}
}

// A switch ws makes is no alarm, and is told every time.
func TestSwitchPopup(t *testing.T) {
	if level, _, _ := popup("Account switched to a: a has room again, and comes before b"); level == "critical" {
		t.Error("a switch is shown as critical")
	}
	if level, _, _ := popup("Claude a is at its session limit until 20:40, and no other account is known to have room"); level != "critical" {
		t.Errorf("nothing has room: %s", level)
	}
}
