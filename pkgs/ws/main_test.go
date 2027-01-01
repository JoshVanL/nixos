package main

import (
	"archive/tar"
	"bytes"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	tea "github.com/charmbracelet/bubbletea"
	"html"
	"io"
	"maps"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestAlive(t *testing.T) {
	const own = "pid:[1]"
	// In sandbox pid:[2], process 59 started at tick 700.
	inNS := map[string]map[int]string{"pid:[2]": {59: "700"}}
	procStart := func(pid int) string {
		if pid == 10 {
			return "500"
		}
		return ""
	}
	for name, tc := range map[string]struct {
		s    session
		want bool
	}{
		"host, running":    {session{PID: 10, ProcStart: "500", PidDomain: "linux:abc:pid:[1]"}, true},
		"host, pid reused": {session{PID: 10, ProcStart: "499", PidDomain: "linux:abc:pid:[1]"}, false},
		"host, gone":       {session{PID: 11, ProcStart: "500", PidDomain: "linux:abc:pid:[1]"}, false},
		// Whatever the clocks say: StartedAt is not looked at.
		"sandbox, open":           {session{PID: 59, ProcStart: "700", StartedAt: 1, PidDomain: "linux::pid:[2]"}, true},
		"sandbox, closed":         {session{PID: 59, ProcStart: "700", PidDomain: "linux::pid:[3]"}, false},
		"sandbox, process gone":   {session{PID: 60, ProcStart: "700", PidDomain: "linux::pid:[2]"}, false},
		"sandbox, pid reused":     {session{PID: 59, ProcStart: "650", PidDomain: "linux::pid:[2]"}, false},
		"sandbox, no start known": {session{PID: 59, PidDomain: "linux::pid:[2]"}, true},
	} {
		if got := alive(tc.s, own, inNS, procStart); got != tc.want {
			t.Errorf("%s: got %v, want %v", name, got, tc.want)
		}
	}
}

func TestHandover(t *testing.T) {
	task, next := parseHandover("\n# Handover: fix the thing\n\nbody\nNext: run the tests\nNext: ignored\n")
	if task != "fix the thing" || next != "run the tests" {
		t.Errorf("got %q, %q", task, next)
	}

	path := filepath.Join(t.TempDir(), "HANDOVER.md")
	for _, next := range []string{"first", "second"} {
		if err := setNext(path, "my-ws", next); err != nil {
			t.Fatal(err)
		}
	}
	b, _ := os.ReadFile(path)
	if want := "# my-ws\n\nNext: second\n"; string(b) != want {
		t.Errorf("got %q, want %q", b, want)
	}
}

func TestRows(t *testing.T) {
	root := t.TempDir()
	for _, ws := range []string{"busy-ws", "waiting-ws", "shell-ws", "cold-ws", "snoozed-ws", "quiet-ws", "parked-ws", "old-ws"} {
		if err := os.Mkdir(filepath.Join(root, ws), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	old := now.Add(-2 * recent)
	if err := os.Chtimes(filepath.Join(root, "old-ws"), old, old); err != nil {
		t.Fatal(err)
	}
	ago := func(d time.Duration) int64 { return now.Add(-d).UnixMilli() }
	sess := func(id, ws, name, status string, d time.Duration) session {
		return session{SessionID: id, Cwd: filepath.Join(root, ws), Name: name, Status: status, StatusUpdatedAt: ago(d)}
	}
	busy := sess("a", "busy-ws", "busy-ws", "busy", 5*time.Minute)
	busy.PidDomain = "linux::pid:[7]"

	got := rows(root, nil,
		[]session{
			busy,
			sess("b", "waiting-ws", "ask", "waiting", 2*time.Minute),
			sess("g", "shell-ws", "shell-ws", "shell", 10*time.Minute),
			sess("h", "cold-ws", "cold-ws", "idle", 2*time.Hour),
			sess("z", "snoozed-ws", "snoozed-ws", "idle", 3*time.Hour),
		},
		[]job{
			{SessionID: "b", Cwd: filepath.Join(root, "waiting-ws"), State: "blocked"}, // already a live session
			{SessionID: "c", Cwd: "/elsewhere", Name: "bg", State: "blocked", StartedAt: ago(72 * time.Hour)},
			{SessionID: "d", Cwd: "/dismissed", Name: "old", State: "blocked", StartedAt: ago(48 * time.Hour)},
			{SessionID: "e", Cwd: "/dismissed", Name: "new", State: "blocked", StartedAt: ago(12 * time.Hour)},
			{SessionID: "f", Cwd: filepath.Join(root, "parked-ws"), Name: "old", State: "blocked", StartedAt: ago(48 * time.Hour)},
		},
		[]holder{
			{Name: "busy-ws", NS: "pid:[7]", Dir: filepath.Join(root, "busy-ws")},
			{Name: "quiet-ws", NS: "pid:[8]", Dir: filepath.Join(root, "quiet-ws"), Attached: true},
		},
		ghCache{Items: []ghItem{
			{PR: "dapr/dapr#1", State: "review", Since: now.Add(-30 * time.Hour)},
			{PR: "dapr/dapr#2", State: "reply", Since: now.Add(-time.Hour)},
			{PR: "dapr/dapr#3", State: "reply", Since: now.Add(-48 * time.Hour)}, // done since
		}},
		state{
			Parked:  map[string]int64{"parked-ws": ago(24 * time.Hour), "/dismissed": ago(24 * time.Hour), "dapr/dapr#3": ago(24 * time.Hour)},
			Snoozed: map[string]int64{"snoozed-ws": now.Add(time.Hour).UnixMilli()},
		}, now)

	want := []row{
		// NEEDS YOU, longest waiting first. How long something has waited
		// never moves it to another section.
		{Level: act, State: "blocked", Workspace: "/elsewhere", Session: "bg"},
		{Level: act, State: "blocked", Workspace: "/dismissed", Session: "new"},
		{Level: act, State: "waiting", Workspace: "waiting-ws", Session: "ask"},
		// REVIEW: a pull request to read, and sessions at their prompt.
		{Level: turn, State: "review", PR: "dapr/dapr#1"},
		{Level: turn, State: "idle", Workspace: "cold-ws"},
		{Level: turn, State: "idle+shell", Workspace: "shell-ws"},
		// YOUR PRS.
		{Level: yours, State: "reply", PR: "dapr/dapr#2"},
		{Level: working, State: "busy", Workspace: "busy-ws", Sandbox: "busy-ws"},
		// QUIET, newest first.
		{Level: quiet, State: "no-claude", Workspace: "quiet-ws", Sandbox: "quiet-ws"},
		{Level: quiet, State: "idle", Workspace: "snoozed-ws"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d rows, want %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		g := got[i]
		if g.Level != want[i].Level || g.State != want[i].State || g.Workspace != want[i].Workspace || g.PR != want[i].PR ||
			g.Session != want[i].Session || g.Sandbox != want[i].Sandbox || g.Attached != (want[i].Sandbox == "quiet-ws") {
			t.Errorf("row %d: got %+v, want %+v", i, g, want[i])
		}
	}
	if got[len(got)-1].SnoozedUntil.IsZero() {
		t.Errorf("snoozed row has no end time")
	}
}

func TestLevels(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		state  string
		waited time.Duration
		want   string
	}{
		{"waiting", time.Minute, act},
		{"blocked", time.Minute, act},
		{"idle", 59 * time.Minute, turn},
		{"idle", 61 * time.Minute, turn}, // time moves nothing
		{"idle+shell", 61 * time.Minute, turn},
		{"review", 23 * time.Hour, turn},
		{"re-review", 48 * time.Hour, turn},
		{"reply", 25 * time.Hour, yours},
		{"ci-fail", time.Minute, yours},
		{"busy", 48 * time.Hour, working},
		{"no-claude", 0, quiet},
		{"-", 0, quiet},
	} {
		if got := levelOf(row{State: tc.state, Since: now.Add(-tc.waited)}, now); got != tc.want {
			t.Errorf("%s after %s: got %s, want %s", tc.state, tc.waited, got, tc.want)
		}
	}
}

func TestWatcher(t *testing.T) {
	root := t.TempDir()
	w := &watcher{root: root, status: map[string]string{}, level: map[string]string{}}
	sess := func(id, ws, status string) session {
		return session{SessionID: id, Cwd: filepath.Join(root, ws), Name: ws, Status: status}
	}

	// Sessions already stopped when the watcher starts are not news.
	if notes := w.step([]session{sess("a", "one", "idle"), sess("b", "two", "busy"), sess("c", "three", "busy")}, ""); len(notes) != 0 {
		t.Fatalf("got %v", notes)
	}
	// Two stops, but the user is looking at one of them.
	notes := w.step([]session{sess("a", "one", "idle"), sess("b", "two", "waiting"), sess("c", "three", "idle")}, "three")
	if len(notes) != 1 || notes[0] != "two needs input" {
		t.Errorf("got %v", notes)
	}
	// No repeat while it stays stopped.
	if notes := w.step([]session{sess("b", "two", "waiting")}, ""); len(notes) != 0 {
		t.Errorf("got %v", notes)
	}
	// Unnamed sessions, in a workspace and outside the workspaces.
	w.step([]session{{SessionID: "d", Cwd: filepath.Join(root, "four"), Status: "busy"}, {SessionID: "e", Cwd: "/tmp/x", Status: "busy"}}, "")
	notes = w.step([]session{{SessionID: "d", Cwd: filepath.Join(root, "four"), Status: "idle"}, {SessionID: "e", Cwd: "/tmp/x", Status: "idle"}}, "")
	if len(notes) != 2 || notes[0] != "four finished" || notes[1] != "/tmp/x finished" {
		t.Errorf("got %q", notes)
	}

	// A session that says where it stands is reported when it comes to
	// need the user, once, and not when it only goes to wait on others.
	r := row{SessionID: "x", Workspace: "five", Eff: "working", Level: working}
	if notes := w.moved([]row{r}, ""); len(notes) != 0 {
		t.Errorf("first look: got %q", notes)
	}
	r.Eff, r.Level, r.Line, r.On = "waiting", waiting, "CI on the fix", "ci"
	if notes := w.moved([]row{r}, ""); len(notes) != 0 {
		t.Errorf("went to wait on CI: got %q", notes)
	}
	r.Eff, r.Level, r.Note = "review", turn, "its wait is over: CI failed"
	if notes := w.moved([]row{r}, ""); len(notes) != 1 || notes[0] != "To review: five: its wait is over: CI failed" {
		t.Errorf("wait over: got %q", notes)
	}
	r.Eff, r.Level, r.Note, r.Line = "blocked", act, "", "cannot push"
	if notes := w.moved([]row{r}, ""); len(notes) != 1 || notes[0] != "Needs you: five: blocked: cannot push" {
		t.Errorf("blocked: got %q", notes)
	}
	if notes := w.moved([]row{r}, ""); len(notes) != 0 {
		t.Errorf("repeat: got %q", notes)
	}
	// And step leaves such a session to moved.
	w.step([]session{{SessionID: "x", Cwd: filepath.Join(root, "five"), Status: "busy"}}, "")
	if notes := w.step([]session{{SessionID: "x", Cwd: filepath.Join(root, "five"), Status: "idle"}}, ""); len(notes) != 0 {
		t.Errorf("step spoke for a session that says where it stands: %q", notes)
	}
	if u, title, body := popup("Needs you: five: blocked: cannot push"); u != "critical" || title != "five" || body != "blocked: cannot push" {
		t.Errorf("popup: %s %q %q", u, title, body)
	}

	day := time.Date(2026, 12, 5, 14, 2, 0, 0, time.UTC)
	if got := bar(map[string]int{}, day); got != "Saturday 2026/12/05 14:02" {
		t.Errorf("got %q", got)
	}
	if got := bar(map[string]int{act: 2, turn: 3, working: 4}, day); got != "2 need you, 3 to review | Saturday 2026/12/05 14:02" {
		t.Errorf("got %q", got)
	}
}

func TestParkKey(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "ws1"), 0o755); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	t.Chdir(outside)
	for in, want := range map[string]string{
		"ws1":                          "ws1",
		"ws1/":                         "ws1",
		filepath.Join(root, "ws1", ""): "ws1",
		outside + "/":                  resolve(outside),
		".":                            resolve(outside),
		"../" + filepath.Base(outside): resolve(outside),
	} {
		if got := parkKey(root, in); got != want {
			t.Errorf("parkKey(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestScreen(t *testing.T) {
	now := time.Now()
	rs := []row{
		{Level: act, State: "waiting", Workspace: "ws1", Sandbox: "ws1-2", Move: "Answer: " + strings.Repeat("q", 80), Branches: "dapr:x", Since: now.Add(-12 * time.Minute)},
		{Level: turn, State: "idle", Workspace: "ws2", Move: "Review the diff", Since: now.Add(-20 * time.Minute)},
		{Level: quiet, State: "-", Workspace: "ws3", Since: now},
	}
	var b strings.Builder
	screen{width: 60, now: now}.print(&b, rs, nil)
	out := b.String()
	for _, want := range []string{"1 need you · 1 to review · 1 quiet", "NEEDS YOU", "REVIEW", "ws1-2", "12m"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "ws3") || strings.Contains(out, "QUIET") || strings.Contains(out, "\033") {
		t.Errorf("quiet row or colour shown:\n%s", out)
	}
	for _, l := range strings.Split(out, "\n") {
		if n := len([]rune(l)); n > 60 {
			t.Errorf("line is %d wide: %q", n, l)
		}
	}

	b.Reset()
	screen{all: true, colour: true, now: now}.print(&b, rs, nil)
	if !strings.Contains(b.String(), red+"●"+reset) || !strings.Contains(b.String(), "ws3") {
		t.Errorf("colour or -a:\n%s", b.String())
	}

	b.Reset()
	screen{wide: true, now: now}.print(&b, rs, nil)
	if !strings.Contains(b.String(), "BRANCH") || !strings.Contains(b.String(), strings.Repeat("q", 80)) {
		t.Errorf("wide:\n%s", b.String())
	}

	b.Reset()
	screen{now: now}.print(&b, rs[2:], nil)
	if !strings.HasPrefix(b.String(), "Nothing needs you.") {
		t.Errorf("nothing to do:\n%s", b.String())
	}
}

func TestMoveText(t *testing.T) {
	lines := []string{
		`{"truncated first line`,
		`{"type":"user","message":{"role":"user","content":"please fix the test"},"timestamp":"2026-12-05T10:00:00Z"}`,
		`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"Fixed it.\n\n**Next:** push the branch to your fork\n"}]},"timestamp":"2026-12-05T10:01:00Z"}`,
		`{"type":"user","message":{"role":"user","content":"<command-name>/clear</command-name>"},"timestamp":"2026-12-05T10:02:00Z"}`,
		`{"type":"assistant","isSidechain":true,"message":{"role":"assistant","content":[{"type":"text","text":"subagent chatter"}]}}`,
	}
	msgs := parseMessages([]byte(strings.Join(lines, "\n")))
	if len(msgs) != 2 || msgs[0].Role != "user" || msgs[1].Role != "assistant" {
		t.Fatalf("got %+v", msgs)
	}
	if got := moveText(msgs, "idle"); got != "push the branch to your fork" {
		t.Errorf("Next line: got %q", got)
	}
	if got := moveText(msgs, "waiting"); got != "Waiting on a prompt or menu on its screen" {
		t.Errorf("permission: got %q", got)
	}

	ask := `{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","name":"AskUserQuestion","input":{"questions":[{"question":"Use the v1.19 branch\nor main?"}]}}]}}`
	if got := moveText(parseMessages([]byte(ask)), "waiting"); got != "Answer: Use the v1.19 branch or main?" {
		t.Errorf("question: got %q", got)
	}

	// The question was answered and Claude went on to a tool call that
	// needs approval, without writing anything.
	answered := ask + "\n" + `{"type":"user","message":{"role":"user","content":[{"type":"tool_result","content":"main"}]}}` +
		"\n" + `{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","name":"Bash","input":{}}]}}`
	if got := moveText(parseMessages([]byte(answered)), "waiting"); got != "Waiting on a prompt or menu on its screen" {
		t.Errorf("answered question: got %q", got)
	}

	plain := `{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"Running the tests now.\n` + "```" + `\n"}]}}`
	if got := moveText(parseMessages([]byte(plain)), "busy"); got != "Running the tests now." {
		t.Errorf("last line: got %q", got)
	}
}

// A pull request the user has reviewed, with nothing from its author since,
// has nothing left for a staged review to say: the session's row is quiet,
// and ws post asks before making a second review of the same commit.
func TestAlreadyReviewed(t *testing.T) {
	node := func(n int, reviews, comments, committed string) string {
		return fmt.Sprintf(`{"url":"https://github.com/o/r/pull/%d","number":%d,"title":"t","repository":{"nameWithOwner":"o/r"},"author":{"login":"alice"},
			"reviews":{"nodes":[%s]},"comments":{"nodes":[%s]},"commits":{"nodes":[{"commit":{"committedDate":%q}}]}}`, n, n, reviews, comments, committed)
	}
	mine := func(state, at string) string {
		return fmt.Sprintf(`{"author":{"login":"JoshVanL"},"state":%q,"submittedAt":%q}`, state, at)
	}
	said := func(who, at string) string {
		return fmt.Sprintf(`{"author":{"login":%q},"createdAt":%q}`, who, at)
	}
	var reviewed, none ghResult
	body := `{"data":{"viewer":{"login":"joshvanl"},"search":{"nodes":[` + strings.Join([]string{
		node(1, mine("APPROVED", "2026-12-10T12:00:00Z"), "", "2026-12-10T09:00:00Z"),                                           // reviewed last
		node(2, mine("CHANGES_REQUESTED", "2026-12-10T12:00:00Z"), "", "2026-12-10T13:00:00Z"),                                  // pushed since
		node(3, mine("COMMENTED", "2026-12-10T12:00:00Z"), said("alice", "2026-12-10T14:00:00Z"), "2026-12-10T09:00:00Z"),       // answered since
		node(4, mine("PENDING", "0001-01-01T00:00:00Z"), "", "2026-12-10T09:00:00Z"),                                            // only a draft
		node(5, mine("CHANGES_REQUESTED", "2026-12-10T12:00:00Z"), said("bob", "2026-12-10T14:00:00Z"), "2026-12-10T09:00:00Z"), // someone else spoke: still mine
	}, ",") + `]}}}`
	if err := json.Unmarshal([]byte(body), &reviewed); err != nil {
		t.Fatal(err)
	}
	ps := pulses(none, none, reviewed)
	for pr, want := range map[string]string{"o/r#1": "APPROVED", "o/r#2": "", "o/r#3": "", "o/r#4": "", "o/r#5": "CHANGES_REQUESTED"} {
		if got := ps[pr].Reviewed; got != want {
			t.Errorf("%s: reviewed %q, want %q", pr, got, want)
		}
	}
	// One asked of the user again is not settled, whatever they said before.
	if ps := pulses(reviewed, none, reviewed); ps["o/r#1"].Reviewed != "" {
		t.Error("a pull request whose review was requested again counts as reviewed")
	}

	// In the list: a session with a review staged for #1 is quiet and says
	// why; one that asks something, or names another step, is not.
	now := time.Now()
	rs := []row{
		{Kind: "session", Workspace: "r-pr-1", ReviewOf: "o/r#1", State: "idle", Eff: "review", Reviewed: "approved", Since: now},
		{Kind: "session", Workspace: "merges", SaidPR: "o/r#1", State: "idle", Eff: "review", Do: "merge", Reviewed: "approved", Since: now},
		{Kind: "session", Workspace: "asks", ReviewOf: "o/r#1", State: "waiting", Eff: "asking", Reviewed: "approved", Since: now},
		{Kind: "session", Workspace: "r-pr-2", ReviewOf: "o/r#2", State: "idle", Eff: "review", Since: now},
	}
	classify(rs, state{}, now)
	level := map[string]string{}
	for _, r := range rs {
		level[r.Workspace] = r.Level
		if r.Workspace == "r-pr-1" && !strings.Contains(r.Note, "already reviewed this (approved)") {
			t.Errorf("the quiet row does not say why: %q", r.Note)
		}
	}
	if level["r-pr-1"] != quiet || level["merges"] == quiet || level["asks"] == quiet || level["r-pr-2"] == quiet {
		t.Errorf("levels: %v", level)
	}

	// ws post: a review already given of the very commit the pull request
	// is at.
	rv := func(who, state, commit string, h int) prReview {
		r := prReview{State: state, CommitID: commit, SubmittedAt: time.Date(2026, 12, 10, h, 0, 0, 0, time.UTC)}
		r.User.Login = who
		return r
	}
	all := []prReview{rv("JoshVanL", "CHANGES_REQUESTED", "old", 9), rv("joshvanl", "COMMENTED", "new", 10), rv("JoshVanL", "APPROVED", "new", 11),
		rv("alice", "APPROVED", "new", 12), {State: "PENDING", CommitID: "new"}, rv("JoshVanL", "DISMISSED", "new", 13)}
	if r, ok := reviewedAt(all, "JoshVanL", "new"); !ok || r.State != "APPROVED" {
		t.Errorf("the review of the newest commit: %+v %v", r, ok)
	}
	if _, ok := reviewedAt(all[:1], "JoshVanL", "new"); ok {
		t.Error("a review of an older commit counts for the newest")
	}
	if _, ok := reviewedAt(all[3:5], "JoshVanL", "new"); ok {
		t.Error("someone else's review, or a draft, counts as the user's")
	}

	// Whatever the step, the pull request it is about is the one opened.
	if got := stepPR("post", rs[0], nil); got != "o/r#1" {
		t.Errorf("a review workspace's pull request: %q", got)
	}
	if got := stepPR("push", row{Kind: "session", Workspace: "w", SaidPR: "o/r#9"}, nil); got != "o/r#9" {
		t.Errorf("the pull request a session named: %q", got)
	}
	if got := stepPR("decide", row{Kind: "session", Workspace: "w"}, nil); got != "" {
		t.Errorf("a row about no pull request: %q", got)
	}
}

// Reviews asked of the user's teams count for the authors they named, and
// the search is built from those names only when they read as logins.
func TestTeamRequests(t *testing.T) {
	if q := teamRequests(nil, "2026-12-01"); q != "" {
		t.Errorf("with no authors: %q", q)
	}
	q := teamRequests([]string{"javier-aliaga", "cicoyle", "bad name", "x author:evil", "-flag", ""}, "2026-12-01")
	want := "is:pr is:open archived:false review-requested:@me -user-review-requested:@me -author:@me updated:>=2026-12-01 author:javier-aliaga author:cicoyle"
	if q != want {
		t.Errorf("got  %q\nwant %q", q, want)
	}
	if q := teamRequests([]string{"not a login"}, "2026-12-01"); q != "" {
		t.Errorf("with no usable author: %q", q)
	}

	// In the inbox: a request by name says so; one of a team says that, and
	// is timed by the request.
	var requested, none ghResult
	body := `{"data":{"viewer":{"login":"JoshVanL"},"search":{"nodes":[
		{"url":"https://github.com/o/r/pull/1","number":1,"title":"mine by name","repository":{"nameWithOwner":"o/r"},"author":{"login":"alice"},"updatedAt":"2026-12-10T12:00:00Z",
		 "timelineItems":{"nodes":[{"createdAt":"2026-12-09T09:00:00Z","actor":{"login":"alice"},"requestedReviewer":{"login":"joshvanl"}}]}},
		{"url":"https://github.com/o/r/pull/2","number":2,"title":"the team's","repository":{"nameWithOwner":"o/r"},"author":{"login":"javier-aliaga"},"updatedAt":"2026-12-10T12:00:00Z",
		 "timelineItems":{"nodes":[
			{"createdAt":"2026-12-01T09:00:00Z","actor":{"login":"javier-aliaga"},"requestedReviewer":{"__typename":"User","login":"JoshVanL"}},
			{"createdAt":"2026-12-09T16:57:45Z","actor":{"login":"javier-aliaga"},"requestedReviewer":{"__typename":"Team"}},
			{"createdAt":"2026-12-10T11:03:33Z","actor":{"login":"javier-aliaga"},"requestedReviewer":{"__typename":"Bot"}},
			{"createdAt":"2026-12-10T12:00:00Z","actor":{"login":"javier-aliaga"},"requestedReviewer":{"__typename":"User","login":"someone-else"}}]}}
	]}}}`
	if err := json.Unmarshal([]byte(body), &requested); err != nil {
		t.Fatal(err)
	}
	items := inbox(requested, none, none)
	if len(items) != 2 || items[0].Reason != "Review requested by @alice" || items[1].Reason != "Review requested of your team by @javier-aliaga" {
		t.Fatalf("items: %+v", items)
	}
	// By the team's request: not by the older one by name, which a review
	// answered then, nor by a later one of a bot or of someone else.
	if got := items[1].Since.UTC().Format(time.RFC3339); got != "2026-12-09T16:57:45Z" {
		t.Errorf("a team's request is timed %s", got)
	}
}

func TestInbox(t *testing.T) {
	at := func(h int) time.Time { return time.Date(2026, 12, 5, h, 0, 0, 0, time.UTC) }
	type c = struct {
		Author    ghActor   `json:"author"`
		CreatedAt time.Time `json:"createdAt"`
	}
	pr := func(n int, author string) ghPR {
		p := ghPR{URL: fmt.Sprintf("https://github.com/dapr/dapr/pull/%d", n), Number: n, Title: "t", Author: ghActor{Login: author}}
		p.Repository.NameWithOwner = "dapr/dapr"
		return p
	}
	commit := func(p *ghPR, h int, checks string) {
		p.Commits.Nodes = make([]ghCommitNode, 1)
		p.Commits.Nodes[0].Commit.CommittedDate = at(h)
		p.Commits.Nodes[0].Commit.StatusCheckRollup = &struct {
			State string `json:"state"`
		}{checks}
	}
	result := func(prs ...ghPR) ghResult {
		var r ghResult
		r.Data.Viewer.Login = "JoshVanL"
		r.Data.Search.Nodes = prs
		return r
	}

	// A review request, timed by its event.
	req := pr(1, "alice")
	req.TimelineItems.Nodes = append(req.TimelineItems.Nodes, struct {
		CreatedAt         time.Time `json:"createdAt"`
		Actor             ghActor   `json:"actor"`
		RequestedReviewer ghActor   `json:"requestedReviewer"`
	}{at(9), ghActor{Login: "bob"}, ghActor{Login: "joshvanl"}})

	// Mine: alice replied after my last commit.
	replied := pr(2, "JoshVanL")
	commit(&replied, 8, "SUCCESS")
	replied.Comments.Nodes = []c{{ghActor{Login: "alice"}, at(10)}, {ghActor{Login: "copilot-pull-request-reviewer", Typename: "Bot"}, at(11)}}
	// Mine: a bot commented and CI fails.
	failing := pr(3, "JoshVanL")
	commit(&failing, 8, "FAILURE")
	failing.Comments.Nodes = []c{{ghActor{Login: "dapr-bot"}, at(11)}, {ghActor{Login: "codecov"}, at(12)}}
	// Mine: I answered last, CI passes: nothing to do.
	quietPR := pr(4, "JoshVanL")
	commit(&quietPR, 8, "SUCCESS")
	quietPR.Comments.Nodes = []c{{ghActor{Login: "alice"}, at(9)}, {ghActor{Login: "JoshVanL"}, at(10)}}

	// Reviewed by me: new commits since my review.
	pushed := pr(5, "carol")
	commit(&pushed, 12, "PENDING")
	pushed.Reviews.Nodes = append(pushed.Reviews.Nodes, struct {
		Author      ghActor   `json:"author"`
		State       string    `json:"state"`
		SubmittedAt time.Time `json:"submittedAt"`
	}{ghActor{Login: "JoshVanL"}, "COMMENTED", at(10)})
	// Reviewed by me, untouched since: nothing to do.
	untouched := pr(6, "carol")
	commit(&untouched, 8, "SUCCESS")
	untouched.Reviews.Nodes = pushed.Reviews.Nodes

	got := inbox(result(req), result(replied, failing, quietPR), result(pushed, untouched, req))
	want := []ghItem{
		{PR: "dapr/dapr#1", State: "review", Reason: "Review requested by @bob", Since: at(9)},
		{PR: "dapr/dapr#2", State: "reply", Reason: "@alice replied", Since: at(10)},
		{PR: "dapr/dapr#3", State: "ci-fail", Reason: "CI failing", Since: at(8)},
		{PR: "dapr/dapr#5", State: "re-review", Reason: "New commits since your review", Since: at(12)},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d items, want %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		g := got[i]
		if g.PR != want[i].PR || g.State != want[i].State || g.Reason != want[i].Reason || !g.Since.Equal(want[i].Since) {
			t.Errorf("item %d: got %+v, want %+v", i, g, want[i])
		}
	}

	for in, want := range map[string]string{
		"dapr/kit#173":                         "dapr/kit#173",
		"https://github.com/dapr/kit/pull/173": "dapr/kit#173",
		"dapr-agents":                          "",
	} {
		if got, _ := prKey(in); got != want {
			t.Errorf("prKey(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAccounts(t *testing.T) {
	home := t.TempDir()
	a := accounts{home: home}
	write := func(path, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	creds := func(tok string) string {
		return fmt.Sprintf(`{"claudeAiOauth":{"accessToken":%q,"expiresAt":%d}}`, tok, time.Now().Add(time.Hour).UnixMilli())
	}
	liveIs := func(email, tok string) {
		write(a.live(), creds(tok))
		write(filepath.Join(home, ".claude.json"), fmt.Sprintf(`{"oauthAccount":{"emailAddress":%q}}`, email))
	}
	read := func(path string) string {
		b, _ := os.ReadFile(path)
		tok, _ := token(path)
		_ = b
		return tok
	}

	// Saving the live login, then logging another account in elsewhere.
	liveIs("me@personal", "p1")
	if err := a.save("personal"); err != nil {
		t.Fatal(err)
	}
	if got := a.liveName(); got != "personal" {
		t.Errorf("liveName = %q", got)
	}
	write(a.creds("work"), creds("w1"))
	write(filepath.Join(a.dir(), "work", "oauth-account.json"), `{"emailAddress":"me@work"}`)

	// The live login refreshed since it was saved; switching saves that back.
	liveIs("me@personal", "p2")
	if err := a.use("work"); err != nil {
		t.Fatal(err)
	}
	if got := read(a.creds("personal")); got != "p2" {
		t.Errorf("personal profile has %q, want the refreshed p2", got)
	}
	if got := read(a.live()); got != "w1" {
		t.Errorf("live login has %q, want w1", got)
	}

	// A /login elsewhere put an unknown account live: .current no longer
	// holds, and neither saving it over a profile nor switching away works.
	liveIs("me@third", "t1")
	if got := a.liveName(); got != "" {
		t.Errorf("liveName = %q, want unsaved", got)
	}
	if err := a.save("work"); err == nil {
		t.Errorf("saved me@third over the work profile")
	}
	if err := a.use("personal"); err == nil {
		t.Errorf("switched away from an unsaved login")
	}
	if got := read(a.creds("work")); got != "w1" {
		t.Errorf("work profile was overwritten: %q", got)
	}

	// After a switch ~/.claude.json still names the previous account. With
	// the token's real owner known, switching back works and no profile gets
	// another account's tokens.
	owners := map[string]string{"p3": "me@personal", "w2": "me@work"}
	a.whois = func(tok string) (string, error) { return owners[tok], nil }
	write(a.creds("personal"), creds("p3"))
	write(a.creds("work"), creds("w2"))
	liveIs("me@personal", "p3")
	if err := a.use("work"); err != nil {
		t.Fatal(err)
	}
	if got := a.liveName(); got != "work" {
		t.Errorf("after switching, with a stale .claude.json: liveName = %q, want work", got)
	}
	if err := a.use("personal"); err != nil {
		t.Fatal(err)
	}
	if live, work := read(a.live()), read(a.creds("work")); live != "p3" || work != "w2" {
		t.Errorf("after switching back: live %q (want p3), work profile %q (want w2)", live, work)
	}
	a.whois = nil

	// Where to switch: the most room on the limit that is high, ignoring
	// readings from before the limit reset.
	soon, past := time.Now().Add(time.Hour), time.Now().Add(-time.Hour)
	accs := []account{
		{Name: "personal", Live: true, Usage: &usage{Limits: []limit{{"session", 10, soon}, {"Fable week", 92, soon}}}},
		{Name: "work", Usage: &usage{Limits: []limit{{"Fable week", 40, soon}}}},
		{Name: "spare", Usage: &usage{Limits: []limit{{"Fable week", 95, past}}}},
	}
	if top, _ := accs[0].Usage.highest(); top.Label != "Fable week" {
		t.Errorf("highest = %+v", top)
	}
	if alt, l, ok := alternative(accs, "Fable week"); !ok || alt.Name != "spare" || l.Percent != 0 {
		t.Errorf("alternative = %s %+v %v", alt.Name, l, ok)
	}
	line := accountLine(accs, screen{})
	if !strings.Contains(line, "Fable week 92%") || !strings.Contains(line, "switch: ws account use spare") {
		t.Errorf("account line: %q", line)
	}
}

func TestBriefItems(t *testing.T) {
	text := "Do the push: `git push`\n\n1. alpha needs a push.\n   - and a reply\n2. beta has waited 50 minutes: `ws open beta`\n3. gamma: `ws done gamma`\n\nGoing cold: alpha-old is 13 days old."
	items := briefItems(text)
	if len(items) != 3 || !strings.Contains(items[0], "and a reply") || strings.Contains(items[2], "Going cold") {
		t.Fatalf("got %q", items)
	}
	if got := forUser.ReplaceAllString(item0.ReplaceAllString(items[1], ""), ""); got != "beta has waited 50 minutes" {
		t.Errorf("got %q", got)
	}
}

func TestProject(t *testing.T) {
	p := parseProject("proj", `# Retention policies

## Waves
- [x] 1. Core API: dapr/dapr#11, https://github.com/dapr/dapr/pull/14
* [ ] 2. SDK support
- [ ] dapr/go-sdk#7
- not a wave
[ ] nor this
`)
	if p.Goal != "Retention policies" || len(p.Waves) != 3 {
		t.Fatalf("got %+v", p)
	}
	if w := p.Waves[0]; !w.Done || w.Text != "1. Core API" || !slices.Equal(w.PRs, []string{"dapr/dapr#11", "dapr/dapr#14"}) {
		t.Errorf("wave 1: %+v", w)
	}
	if w := p.Waves[1]; w.Done || w.Text != "2. SDK support" || len(w.PRs) != 0 {
		t.Errorf("wave 2: %+v", w)
	}
	if w := p.Waves[2]; w.Text != "" || !slices.Equal(w.PRs, []string{"dapr/go-sdk#7"}) {
		t.Errorf("wave 3: %+v", w)
	}
	// Sub-headings inside the section group waves; they do not end it.
	if p := parseProject("proj", "# Goal\n## Waves\n### Runtime\n- [x] 1. One\n### SDKs\n- [ ] 2. Two\n## Notes\n- [ ] no\n"); len(p.Waves) != 2 {
		t.Errorf("waves under sub-headings: %+v", p.Waves)
	}
	// Checkboxes outside "## Waves" are notes, not waves.
	if p := parseProject("proj", "# Goal\n- [ ] before\n## Waves\n- [ ] 1. One\n## Notes\n- [ ] ask Bob\n"); len(p.Waves) != 1 || p.Waves[0].Text != "1. One" {
		t.Errorf("waves outside the section: %+v", p.Waves)
	}

	// A workspace whose files and branches last moved at base.
	base := time.Now().Add(-30 * 24 * time.Hour).Truncate(time.Second)
	root := t.TempDir()
	dir := filepath.Join(root, "proj")
	write := func(path, s string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	setProject := func(s string) {
		projects, touched = memo[map[string]project]{}, memo[time.Time]{} // forget what was read
		write(filepath.Join(dir, "PROJECT.md"), s)
		for _, f := range []string{"PROJECT.md", "dapr/.git/refs/heads/feat/x", "dapr/.git/packed-refs", ""} {
			if err := os.Chtimes(filepath.Join(dir, f), base, base); err != nil {
				t.Fatal(err)
			}
		}
	}
	write(filepath.Join(dir, "dapr/.git/refs/heads/feat/x"), "abc\n")
	write(filepath.Join(dir, "dapr/.git/packed-refs"), "# pack-refs\nabc refs/heads/old\nabc refs/heads/main\n")
	setProject("# Retention\n\n## Waves\n- [x] 1. Core: dapr/dapr#11\n- [ ] 2. More\n")

	mine := []myPR{
		{PR: "dapr/dapr#10", HeadRef: "feat/x", State: "OPEN", Review: "APPROVED", Checks: "FAILURE", UpdatedAt: base},
		{PR: "dapr/dapr#11", HeadRef: "elsewhere", State: "MERGED", MergedAt: base, UpdatedAt: base},
		{PR: "dapr/dapr#12", HeadRef: "old", State: "MERGED", UpdatedAt: base},
		{PR: "dapr/dapr#13", HeadRef: "main", State: "OPEN", UpdatedAt: base},      // main is not a project branch
		{PR: "dapr/docs#14", HeadRef: "feat/x", State: "OPEN", UpdatedAt: base},    // no docs clone
		{PR: "dapr/dapr#15", HeadRef: "unrelated", State: "OPEN", UpdatedAt: base}, // not this project's branch
	}
	ps := loadProjects(root)
	v := ps["proj"].view(mine)
	var other []string
	for _, m := range v.Other {
		other = append(other, m.PR)
	}
	if v.Current != 2 || v.Open != 1 || v.Merged != 2 || !slices.Equal(other, []string{"dapr/dapr#10", "dapr/dapr#12"}) || !v.Moved.Equal(base) {
		t.Errorf("view: current %d open %d merged %d other %v moved %v", v.Current, v.Open, v.Merged, other, v.Moved)
	}
	if got := mine[0].describe(); got != "open, approved, CI failing" {
		t.Errorf("describe: %q", got)
	}

	reply := ghItem{PR: "dapr/dapr#10", HeadRef: "feat/x", State: "reply", Reason: "@bob replied"}
	at := func(d time.Duration, items []ghItem, sessions []session) []row {
		now := base.Add(d)
		return rows(root, loadProjects(root), sessions, nil, nil, ghCache{Items: items, Mine: mine}, state{}, now)
	}

	// Quiet while recent, stalled after 3 days; time moves it no further.
	for _, c := range []struct {
		d            time.Duration
		state, level string
	}{
		{2 * 24 * time.Hour, "-", quiet},
		{4 * 24 * time.Hour, "stalled", turn},
		{8 * 24 * time.Hour, "stalled", turn},
	} {
		rs := at(c.d, nil, nil)
		if len(rs) != 1 || rs[0].State != c.state || rs[0].Level != c.level || rs[0].Project != "proj" || rs[0].WaveN != 2 || rs[0].WavesTotal != 2 {
			t.Errorf("after %v: %+v", c.d, rs)
		}
	}
	if rs := at(4*24*time.Hour, nil, nil); rs[0].Move != "Nothing moved; 1 pull request open" {
		t.Errorf("move: %q", rs[0].Move)
	}

	// A pull request on a project branch goes under the project and raises it.
	reply.Since = base.Add(-30 * time.Hour)
	rs := at(time.Hour, []ghItem{reply, {PR: "dapr/dapr#99", State: "review", Since: base}}, nil)
	// A reply on the user's own pull request puts the project in YOUR PRS,
	// after the review someone else asked for.
	if len(rs) != 3 || rs[0].PR != "dapr/dapr#99" || rs[0].Level != turn || rs[0].Parent != "" ||
		rs[1].Workspace != "proj" || rs[1].Level != yours || !rs[1].Raised || rs[2].Parent != "proj" || rs[2].PR != "dapr/dapr#10" {
		t.Fatalf("grouping: %+v", rs)
	}
	// It waits as long as the pull request that raised it.
	if !rs[1].since().Equal(reply.Since) {
		t.Errorf("raised row waits since %v, want %v", rs[1].since(), reply.Since)
	}
	// Someone else's pull request on a branch of the same name stays out.
	others := at(time.Hour, []ghItem{{PR: "dapr/dapr#77", HeadRef: "feat/x", State: "review", Since: base}}, nil)
	if len(others) != 2 || others[0].Parent != "" || others[1].Parent != "" || others[0].Project+others[1].Project != "proj" {
		t.Errorf("another author's pull request was grouped: %+v", others)
	}
	if lines := projectTable(projectViews(loadProjects(root), mine, rs, nil, base.Add(time.Hour)), screen{}); len(lines) != 1 ||
		!strings.Contains(lines[0], "wave 2/2") || !strings.Contains(lines[0], "1 PR") {
		t.Errorf("projects block: %q", lines)
	}
	if c := counts(rs); c[yours] != 1 || c[turn] != 1 {
		t.Errorf("counts: %v", c)
	}
	var b strings.Builder
	screen{now: base.Add(time.Hour)}.print(&b, rs, nil)
	lines := strings.Split(b.String(), "\n")
	// One row for the project, saying a pull request of its needs the user;
	// the pull request has no row of its own. -w still lists it under.
	i := slices.IndexFunc(lines, func(l string) bool { return strings.HasPrefix(l, "● proj ") })
	if !strings.HasPrefix(lines[0], "1 to review · 1 of your PRs") || i < 0 || !strings.Contains(lines[i], "wave 2/2 · 1 PR") || strings.Contains(b.String(), "dapr/dapr#10") {
		t.Errorf("screen:\n%s", b.String())
	}
	b.Reset()
	screen{now: base.Add(time.Hour), wide: true}.print(&b, rs, nil)
	if !regexp.MustCompile(`(?m)^└ +reply .*dapr/dapr#10`).MatchString(b.String()) {
		t.Errorf("wide screen:\n%s", b.String())
	}

	// A running session keeps its own state.
	busy := session{SessionID: "s", Cwd: dir, Status: "busy", StatusUpdatedAt: base.UnixMilli()}
	if rs := at(8*24*time.Hour, nil, []session{busy}); rs[0].State != "busy" || rs[0].Project != "proj" {
		t.Errorf("busy: %+v", rs)
	}

	// Every wave ticked and nothing open: finished, and with no session
	// left there is nothing for the user to do about it.
	mine[0].State = "MERGED"
	setProject("# Retention\n\n## Waves\n- [x] 1. Core: dapr/dapr#11\n- [x] 2. More\n")
	if rs := at(time.Hour, nil, nil); rs[0].State != "finished" || rs[0].Level != quiet {
		t.Errorf("finished: %+v", rs)
	}

	b.Reset()
	v = loadProjects(root)["proj"].view(mine)
	v.State, v.Waited = "-", "2d"
	printProject(&b, v, screen{})
	for _, want := range []string{"proj: Retention", "no session 2d", "✓ 1. Core", "dapr/dapr#11 merged", "Not in a wave", "dapr/dapr#10 merged"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("missing %q in:\n%s", want, b.String())
		}
	}
}

func TestOneSandboxPerWorkspace(t *testing.T) {
	// Two sandboxes with the same process ID each keep their own status file.
	home := t.TempDir()
	ownNS, _ := os.Readlink("/proc/self/ns/pid")
	for _, ws := range []string{"a", "b"} {
		dir := sessionsFolder(home, "/w/"+ws)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		// Alive: this process, in this namespace.
		s := fmt.Sprintf(`{"pid":%d,"procStart":%q,"sessionId":%q,"cwd":"/w/%s","status":"idle","pidDomain":"linux::%s"}`,
			os.Getpid(), procStart(os.Getpid()), ws, ws, ownNS)
		if err := os.WriteFile(filepath.Join(dir, "59.json"), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if got := liveSessions(filepath.Join(home, ".claude", "sessions")); len(got) != 2 {
		t.Errorf("got %d sessions, want both: %+v", len(got), got)
	}

	if got := duplicates([]holder{{Name: "x", Workspace: "x"}, {Name: "x-2", Workspace: "x"}, {Name: "y", Workspace: "y"}, {Name: "control"}}); len(got) != 1 || !strings.Contains(got[0], "x, x-2") {
		t.Errorf("duplicates: %v", got)
	}

	// The lock a sandbox holds keeps a second one out.
	lock := filepath.Join(t.TempDir(), "lock")
	if ok, err := lockFile(lock); !ok || err != nil {
		t.Fatalf("first lock: %v %v", ok, err)
	}
	if ok, _ := lockFile(lock); ok {
		t.Errorf("second lock was granted")
	}

	args := strings.Join(sandboxArgs(config{ExtraRoBinds: []string{"/proc", "/nonexistent"}}, home, "josh", 1000, "/w/a", false), " ")
	for _, want := range []string{
		"--bind /w/a /w/a", "--die-with-parent", "--ro-bind /proc /proc", "--setenv CDGO_WORKSPACE /w/a",
		"--bind " + sessionsFolder(home, "/w/a") + " " + filepath.Join(home, ".claude", "sessions"),
	} {
		if !strings.Contains(args, want) {
			t.Errorf("sandbox arguments lack %q", want)
		}
	}
	if strings.Contains(args, "/nonexistent") || strings.Contains(args, "CONTAINERS_STORAGE_CONF") {
		t.Errorf("sandbox arguments have a missing bind or podman without its config")
	}
}

func TestWorkspace(t *testing.T) {
	root := t.TempDir()
	md := filepath.Join(t.TempDir(), "CLAUDE.md")
	if err := os.WriteFile(md, []byte("template\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := config{ClaudeMD: md}
	dir, err := workspace(cfg, root, "task", nil)
	if err != nil || dir != filepath.Join(root, "task") {
		t.Fatalf("got %q, %v", dir, err)
	}
	// A second call keeps what the user and sessions have edited.
	if err := os.WriteFile(filepath.Join(dir, "CLAUDE.md"), []byte("edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := workspace(cfg, root, "task", nil); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "CLAUDE.md")); string(b) != "edited\n" {
		t.Errorf("CLAUDE.md was overwritten: %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, ".claude", "settings.json")); !strings.Contains(string(b), `"Bash(git push *)"`) {
		t.Errorf("settings.json: %q", b)
	}
	if dir, err := workspace(cfg, root, "", nil); err != nil || len(filepath.Base(dir)) != 10 {
		t.Errorf("random name: %q, %v", dir, err)
	}
	for _, bad := range []string{"--groups", "control", "a/b"} {
		if _, err := workspace(cfg, root, bad, nil); err == nil {
			t.Errorf("workspace %q was accepted", bad)
		}
	}
	if _, err := workspace(cfg, root, "task", []string{"not-a-repo"}); err == nil {
		t.Errorf("a repo without an owner was accepted")
	}
}

func TestDashConfig(t *testing.T) {
	ps := map[string]project{
		"proj": {Name: "proj", branches: map[string]map[string]bool{"dapr": {"feat": true, "old": true}, "docs": {"feat": true}}},
		"bare": {Name: "bare"},
	}
	got := dashConfig(ps)
	for _, want := range []string{
		`filters: "is:open user-review-requested:@me"`, `title: "proj"`, `filters: "author:@me head:feat"`,
		"command: ws open {{.RepoName}}#{{.PrNumber}}", "smartFilteringAtLaunch: false",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, `"bare"`) || strings.Contains(got, "\t") {
		t.Errorf("a project with no branch has a section, or the YAML has tabs:\n%s", got)
	}
	if u, err := prURL("dapr/dapr#12"); err != nil || u != "https://github.com/dapr/dapr/pull/12" {
		t.Errorf("prURL: %q, %v", u, err)
	}
	if _, err := prURL("my-workspace"); err == nil {
		t.Errorf("a workspace name was taken for a pull request")
	}
}

func TestPrivateOverHTTPS(t *testing.T) {
	dir := t.TempDir()
	for repo, url := range map[string]string{"cloudgrid": "https://github.com/diagridio/cloudgrid", "dapr": "https://github.com/dapr/dapr"} {
		if out, err := exec.Command("git", "init", "-q", filepath.Join(dir, repo)).CombinedOutput(); err != nil {
			t.Skipf("git: %s", out)
		}
		if out, err := exec.Command("git", "-C", filepath.Join(dir, repo), "remote", "add", "origin", url).CombinedOutput(); err != nil {
			t.Fatalf("%s", out)
		}
	}
	cfg := config{OwnerTokens: map[string]string{"diagridio": "GH_TOKEN_DIAGRIDIO", "evil": "x; rm -rf"}}
	privateOverHTTPS(cfg, dir)
	privateOverHTTPS(cfg, dir) // a second run adds nothing
	private, _ := os.ReadFile(filepath.Join(dir, "cloudgrid", ".git", "config"))
	if strings.Count(string(private), `[url "https://github.com/diagridio/"]`) != 1 || !strings.Contains(string(private), "GH_TOKEN_DIAGRIDIO") {
		t.Errorf("private clone:\n%s", private)
	}
	if public, _ := os.ReadFile(filepath.Join(dir, "dapr", ".git", "config")); strings.Contains(string(public), "insteadOf") {
		t.Errorf("public clone was changed:\n%s", public)
	}
}

func TestUI(t *testing.T) {
	now := time.Now()
	m := ui{width: 100, height: 30, now: now, loaded: true, rs: []row{
		{Kind: "session", SessionID: "a", Level: act, State: "waiting", Workspace: "proj", Sandbox: "proj", Project: "proj", Lead: true, Since: now},
		{Kind: "github", Level: act, State: "reply", PR: "dapr/dapr#1", Project: "proj", Parent: "proj", Since: now},
		{Kind: "github", Level: turn, State: "review", PR: "dapr/dapr#2", Since: now},
		{Kind: "session", SessionID: "h", Level: turn, State: "idle", Workspace: "/keep/etc/nixos", Since: now},
		{Kind: "workspace", Level: quiet, State: "-", Workspace: "old", Since: now},
	}}
	m.render()
	if r, _ := m.selected(); r.SessionID != "a" {
		t.Fatalf("first row not selected: %+v", r)
	}
	press := func(keys ...string) {
		for _, k := range keys {
			next, _ := m.key(k)
			m = next.(ui)
		}
	}
	// Down walks the rows in screen order and stops at the last one shown.
	// A project's pull request is part of its row, not a row to stop on.
	press("j")
	if r, _ := m.selected(); r.PR != "dapr/dapr#2" {
		t.Errorf("after j: %+v", r)
	}
	press("j", "j", "j", "j")
	if r, _ := m.selected(); r.Workspace != "/keep/etc/nixos" {
		t.Errorf("at the end: %+v (quiet rows are not listed)", r)
	}
	press("a", "G")
	if r, _ := m.selected(); r.Workspace != "old" {
		t.Errorf("with quiet rows: %+v", r)
	}
	// The filter narrows, and the selection moves to a row that is left.
	press("/", "#", "2", "enter")
	if r, _ := m.selected(); len(m.shown) != 1 || r.PR != "dapr/dapr#2" {
		t.Errorf("filter: %d rows, selected %+v", len(m.shown), r)
	}
	press("esc")
	if len(m.shown) != 5 {
		t.Errorf("esc left the filter on: %d rows", len(m.shown))
	}
	// A click selects the line's row.
	line := slices.Index(m.rowOf, 2)
	next, _ := m.Update(tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonLeft, Y: line - m.top})
	m = next.(ui)
	if r, _ := m.selected(); r.PR != "dapr/dapr#2" {
		t.Errorf("click: %+v", r)
	}
	if !strings.Contains(m.View(), reverse) || !strings.Contains(m.View(), "enter open") {
		t.Errorf("view has no highlighted row or key line:\n%s", m.View())
	}

	for _, c := range []struct {
		key  string
		row  int
		want string
	}{
		{"enter", 0, "open proj"},        // its sandbox
		{"enter", 1, "open dapr/dapr#1"}, // the pull request's session
		{"enter", 3, ""},                 // a session outside ws
		{"n", 0, "next proj"},
		{"n", 2, ""},
		{"v", 2, "view dapr/dapr#2"},
		{"b", 2, "web dapr/dapr#2"},
		{"b", 0, ""},
		{"b", 4, ""},
		{"f", 2, "diff dapr/dapr#2"},
		{"v", 0, ""},
		{"p", 1, "project proj"},
		{"p", 2, ""},
		{"d", 2, "done dapr/dapr#2"},
		{"d", 0, "done proj"},
		{"z", 0, "snooze proj"},
	} {
		a := keyAction(c.key, m.rs[c.row])
		got := strings.Join(append(a.run, a.quiet...), " ")
		if got != c.want || (c.want == "" && a.note == "") {
			t.Errorf("%s on row %d: got %q (note %q), want %q", c.key, c.row, got, a.note, c.want)
		}
	}
}

func TestReviewFixes(t *testing.T) {
	// After a switch the cached email still names the old account; when
	// Anthropic cannot be asked, .current decides, and a switch is refused.
	home := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	a := accounts{home: home, whois: func(string) (string, error) { return "", fmt.Errorf("offline") }}
	write := func(path, s string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	creds := func(tok string) string {
		return fmt.Sprintf(`{"claudeAiOauth":{"accessToken":%q,"expiresAt":%d}}`, tok, time.Now().Add(time.Hour).UnixMilli())
	}
	for name, email := range map[string]string{"a": "a@x", "b": "b@x", "c": "c@x"} {
		write(a.creds(name), creds(name))
		write(filepath.Join(a.dir(), name, "oauth-account.json"), fmt.Sprintf(`{"emailAddress":%q}`, email))
	}
	write(a.live(), creds("b"))
	write(filepath.Join(a.dir(), ".current"), "b\n")
	write(filepath.Join(home, ".claude.json"), `{"oauthAccount":{"emailAddress":"a@x"}}`) // stale
	if got := a.liveName(); got != "b" {
		t.Errorf("liveName = %q, want b", got)
	}
	if err := a.use("c"); err == nil {
		t.Errorf("switched without knowing whose login is live")
	}
	if tok, _ := token(a.creds("a")); tok != "a" {
		t.Errorf("account a's saved login was overwritten with %q", tok)
	}

	// The trust question is confirmed only with the cursor on Yes.
	if trustOnYes("❯ No, exit\n  Yes, I trust this folder") || !trustOnYes("  No, exit\n❯ Yes, I trust this folder") {
		t.Errorf("trustOnYes")
	}

	// A pull request from a default branch belongs to no workspace.
	root := t.TempDir()
	head := filepath.Join(root, "task", "dapr", ".git", "HEAD")
	write(head, "ref: refs/heads/master\n")
	if ws := prWorkspace(root, ghItem{PR: "dapr/dapr#5", HeadRef: "master"}, nil); ws != "" {
		t.Errorf("a master pull request was tied to %q", ws)
	}
	write(head, "ref: refs/heads/feat\n")
	if ws := prWorkspace(root, ghItem{PR: "dapr/dapr#5", HeadRef: "feat"}, nil); ws != "task" {
		t.Errorf("a feature branch pull request: %q", ws)
	}

	// A repo named twice is cloned once; two repos for one directory are refused.
	if _, err := workspace(config{Groups: map[string][]string{"g": {"x/one"}}}, root, "w", []string{"y/one", "g"}); err == nil || !strings.Contains(err.Error(), "both") {
		t.Errorf("two repos into one directory: %v", err)
	}
	for _, bad := range []string{".", ".."} {
		if _, err := workspace(config{}, root, bad, nil); err == nil {
			t.Errorf("workspace %q was accepted", bad)
		}
	}

	// The other accounts' saved logins are hidden from the sandbox.
	write(a.creds("a"), creds("a"))
	args := strings.Join(sandboxArgs(config{}, home, "josh", 1000, "/w/a", false), " ")
	if !strings.Contains(args, "--tmpfs "+a.dir()) {
		t.Errorf("sandbox can read the saved logins:\n%s", args)
	}
}

func TestSnapshot(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	now := time.Now()
	w := world{statePath: filepath.Join(t.TempDir(), "state.json")}
	if _, ok := w.latest(now); ok {
		t.Fatalf("a snapshot with none written")
	}
	writeSnapshot(snapshot{At: now, Rows: []row{
		{Kind: "workspace", Workspace: "gone", Level: turn, Since: now},
		{Kind: "github", PR: "dapr/dapr#1", Level: turn, Since: now.Add(-time.Hour)},
		{Kind: "github", PR: "dapr/dapr#2", Level: turn, Since: now.Add(-time.Hour)},
		{Kind: "session", Workspace: "proj", Level: act, Raised: true, RaisedSince: now.Add(-48 * time.Hour), Since: now, Move: "[wave 1 of 2] go"},
	}, Views: []projectView{{Name: "proj"}}})
	// Marked done or snoozed after the snapshot was written.
	st := state{Parked: map[string]int64{"gone": now.UnixMilli(), "dapr/dapr#1": now.UnixMilli()}, Snoozed: map[string]int64{"dapr/dapr#2": now.Add(time.Hour).UnixMilli()}}
	if err := st.save(w.statePath); err != nil {
		t.Fatal(err)
	}
	s, ok := w.latest(now.Add(2 * time.Second))
	if !ok || len(s.Rows) != 2 || s.Rows[0].PR != "dapr/dapr#2" || s.Rows[0].Level != quiet || len(s.Views) != 1 {
		t.Fatalf("got %v %+v", ok, s.Rows)
	}
	if r := s.Rows[1]; !r.since().Equal(r.RaisedSince) || r.Move != "[wave 1 of 2] go" || now.Sub(r.since()) < 47*time.Hour {
		t.Errorf("row lost fields in the snapshot: %+v", r)
	}
	if _, ok := w.latest(now.Add(time.Minute)); ok {
		t.Errorf("a stale snapshot was used")
	}
}

func TestUIReview(t *testing.T) {
	now := time.Now()
	m := ui{width: 100, height: 30, now: now, loaded: true, rs: []row{
		{Kind: "session", SessionID: "a", Level: act, State: "idle", Workspace: "proj", Sandbox: "proj", Project: "proj", Lead: true, Since: now},
		{Kind: "github", Level: act, State: "reply", PR: "dapr/dapr#1", Project: "proj", Parent: "proj", Since: now},
	}}
	m.render()
	press := func(keys ...string) tea.Cmd {
		var cmd tea.Cmd
		for _, k := range keys {
			var next tea.Model
			next, cmd = m.key(k)
			m = next.(ui)
		}
		return cmd
	}
	// A filter that keeps only a project's pull request still shows it.
	press("/", "#", "1", "enter")
	if r, ok := m.selected(); !ok || r.PR != "dapr/dapr#1" || !slices.Contains(m.rowOf, 0) {
		t.Errorf("the filtered pull request is not on screen: %+v %v", r, m.rowOf)
	}
	if !regexp.MustCompile(`● dapr/dapr#1 +reply`).MatchString(strings.Join(m.lines, "\n")) {
		t.Errorf("an orphaned pull request is not drawn as a row of its own:\n%s", strings.Join(m.lines, "\n"))
	}
	// Ctrl+C quits even while a filter is typed.
	press("/")
	if cmd := press("ctrl+c"); cmd == nil {
		t.Errorf("ctrl+c did nothing in the filter")
	}
	// With the keys shown, a row key does nothing.
	m.filtering = false
	press("?")
	if cmd := press("d"); cmd != nil || m.lastDone != "" || !m.help {
		t.Errorf("d acted behind the help")
	}
	press("esc")
	if m.help {
		t.Errorf("esc left the help open")
	}
	// A failed read is shown once, with no reload.
	next, cmd := m.Update(failMsg("state.json: broken"))
	if m = next.(ui); cmd != nil || m.note == "" || m.loading {
		t.Errorf("failMsg: cmd %v note %q loading %v", cmd != nil, m.note, m.loading)
	}
}

func TestReviewsAndResume(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	root := filepath.Join(home, "sandbox", "workspace")
	projectsDir := filepath.Join(home, ".claude", "projects")
	write := func(path, s string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, ws := range []string{"dapr-pr-1", "dapr-pr-2", "dapr-pr-3", "dapr-pr-5"} {
		write(filepath.Join(root, ws, "CLAUDE.md"), "x")
	}
	// dapr-pr-5's session left replies on disk; dapr-pr-1's left nothing.
	write(filepath.Join(root, "dapr-pr-5", "replies-dapr-5.md"), "https://github.com/dapr/dapr/pull/5\nLooks good.\n")
	// dapr-pr-2 was reviewed earlier by claude-d and has no session now.
	dir2 := filepath.Join(root, "dapr-pr-2")
	write(filepath.Join(projectsDir, notAlnum.ReplaceAllString(dir2, "-"), "old.jsonl"), `{"permissionMode":"default"}`)
	newer := filepath.Join(projectsDir, notAlnum.ReplaceAllString(dir2, "-"), "new.jsonl")
	write(newer, `{"permissionMode":"default"}`+"\n"+`{"permissionMode":"bypassPermissions"}`)
	later := time.Now().Add(time.Minute)
	if err := os.Chtimes(newer, later, later); err != nil {
		t.Fatal(err)
	}
	// The machine's own settings are not the test's.
	t.Setenv("WS_CONFIG", filepath.Join(t.TempDir(), "none.json"))
	if got := resumeCommand(projectsDir, dir2, ""); got != "claude-d --resume 'new'" {
		t.Errorf("resumeCommand = %q", got)
	}
	if got := resumeCommand(projectsDir, filepath.Join(root, "dapr-pr-3"), ""); got != "" {
		t.Errorf("a workspace with no conversation resumes %q", got)
	}

	now := time.Now()
	idle := session{SessionID: "s1", Cwd: filepath.Join(root, "dapr-pr-1"), Status: "idle", StatusUpdatedAt: now.Add(-10 * time.Minute).UnixMilli()}
	idle5 := session{SessionID: "s5", Cwd: filepath.Join(root, "dapr-pr-5"), Status: "idle", StatusUpdatedAt: now.Add(-10 * time.Minute).UnixMilli()}
	rs := rows(root, nil, []session{idle, idle5}, nil, nil, ghCache{Items: []ghItem{
		{PR: "dapr/dapr#5", State: "review", Reason: "Review requested by @e", Since: now.Add(-5 * time.Hour)},
		{PR: "dapr/dapr#1", State: "review", Reason: "Review requested by @a", Since: now.Add(-time.Hour)},
		{PR: "dapr/dapr#2", State: "review", Reason: "Review requested by @b", Since: now.Add(-2 * time.Hour)},
		{PR: "dapr/dapr#3", State: "review", Reason: "Review requested by @c", Since: now.Add(-3 * time.Hour)},
		{PR: "dapr/dapr#4", State: "review", Reason: "Review requested by @d", Since: now.Add(-4 * time.Hour)},
	}}, state{}, now)
	stage := map[string]string{}
	for i, r := range rs {
		if r.Kind == "github" {
			stage[r.PR] = r.Stage
		}
		// The session reviewing #1 sits right under it.
		if r.SessionID == "s1" && (r.Parent != "dapr/dapr#1" || rs[i-1].PR != "dapr/dapr#1") {
			t.Errorf("the review session is not under its pull request: %+v after %+v", r, rs[i-1])
		}
	}
	// Ready only with something on disk for `ws post`.
	want := map[string]string{"dapr/dapr#5": "draft ready", "dapr/dapr#1": "nothing staged", "dapr/dapr#2": "draft saved, session stopped", "dapr/dapr#3": "not started", "dapr/dapr#4": ""}
	if !maps.Equal(stage, want) {
		t.Errorf("stages = %v, want %v", stage, want)
	}
	if c := counts(rs); c[turn] != 5 {
		t.Errorf("counts = %v: a review and its session are one thing to do", c)
	}

	// The list of running sandboxes survives everything stopping. With no
	// settings of this machine's: its backup's age is not what is tested.
	t.Setenv("WS_CONFIG", filepath.Join(home, "no-config.json"))
	statePath := filepath.Join(home, "sandbox", ".ws", "state.json")
	hs := []holder{{Name: "dapr-pr-1", Dir: filepath.Join(root, "dapr-pr-1")}, {Name: "control", Dir: "/c"}, {Name: "_"}}
	noteRunning(statePath, hs, []row{{Sandbox: "dapr-pr-1", SessionID: "s1"}})
	noteRunning(statePath, nil, nil) // a logout: nothing running
	got := stopped(statePath, nil)
	if len(got) != 1 || got[0].Session != "s1" || got[0].Dir != filepath.Join(root, "dapr-pr-1") {
		t.Errorf("stopped = %+v", got)
	}
	if len(warnings(statePath, nil)) != 1 || len(stopped(statePath, hs)) != 0 {
		t.Errorf("warnings or stopped with it running again")
	}
	// A resume interrupted half way: one sandbox is back, the other is not.
	// The one still down must stay on the list.
	two := append(hs, holder{Name: "dapr-pr-2", Dir: filepath.Join(root, "dapr-pr-2")})
	noteRunning(statePath, two, nil)
	noteRunning(statePath, hs, nil) // only dapr-pr-1 running now
	if got := stopped(statePath, hs); len(got) != 1 || got[0].Dir != filepath.Join(root, "dapr-pr-2") {
		t.Errorf("a sandbox still down fell off the resume list: %+v", got)
	}
	if got := loadRunning(statePath); len(got) != 2 || got[0].Session != "s1" {
		t.Errorf("list: %+v", got)
	}
	forgetRunning(statePath, filepath.Join(root, "dapr-pr-2"))
	forgetRunning(statePath, filepath.Join(root, "dapr-pr-1")) // ws kill
	if len(stopped(statePath, nil)) != 0 {
		t.Errorf("a killed sandbox is still listed for resume")
	}
}

func TestDrafts(t *testing.T) {
	text := `# Replies (not posted)

## dapr/dapr#11146

https://github.com/dapr/dapr/pull/11146#discussion_r4574618995 (go.mod block)
Restored the block verbatim.

Second paragraph.

https://github.com/dapr/dapr/pull/11146#discussion_r4574619052
One line.

## 3. Fenced (Copilot, fixed)
https://github.com/dapr/dapr/pull/11147#discussion_r4574623103

<!-- reply 4574623103 -->
## A heading inside
Body.
<!-- end -->
Notes for Josh, not posted.

https://github.com/dapr/dapr/pull/11146
A comment on the pull request.

## Notes
https://github.com/dapr/dapr/pull/11146#issuecomment-99 (context)
Not a reply.

https://github.com/dapr/dapr/pull/11146#discussion_r5
`
	ds := parseDrafts("f.md", text)
	if len(ds) != 4 {
		t.Fatalf("got %d drafts: %+v", len(ds), ds)
	}
	if d := ds[0]; d.PR != "dapr/dapr#11146" || d.Thread != 4574618995 || d.Label != "go.mod block" || d.Body != "Restored the block verbatim.\n\nSecond paragraph." {
		t.Errorf("first: %+v", d)
	}
	if d := ds[2]; d.PR != "dapr/dapr#11147" || d.Body != "## A heading inside\nBody." {
		t.Errorf("fenced: %+v", d)
	}
	if d := ds[3]; d.Thread != 0 || d.Body != "A comment on the pull request." {
		t.Errorf("comment: %+v", d)
	}

	c := func(id, replyTo int64, who string) reviewComment {
		r := reviewComment{ID: id, InReplyTo: replyTo, Path: "a.go", Line: 7, Body: "why?"}
		r.User.Login = who
		return r
	}
	got := []draft{{Thread: 1}, {Thread: 2, Body: "why?"}, {Thread: 3}, {Thread: 9}, {}, {Thread: 2, Body: "Still open."}}
	annotate(got, []reviewComment{c(1, 0, "bob"), c(2, 0, "bob"), c(20, 2, "Josh"), c(30, 0, "bob"), c(3, 30, "amy")}, "josh")
	if got[0].Skip != "" || !strings.Contains(got[0].Context, "a.go:7  @bob wrote:") {
		t.Errorf("open thread: %+v", got[0])
	}
	if got[1].Skip == "" {
		t.Errorf("a reply that is already posted is offered again")
	}
	if got[5].Skip != "" || !strings.Contains(got[5].Context, "You wrote the last reply") {
		t.Errorf("a follow-up under the user's own reply must be offered, with a note: %+v", got[5])
	}
	if got[2].Thread != 30 || got[2].Skip != "" {
		t.Errorf("a link to a reply must attach to the thread's first comment: %+v", got[2])
	}
	if got[3].Skip == "" || got[4].Skip != "" {
		t.Errorf("missing thread or pull request comment: %+v %+v", got[3], got[4])
	}
}

func TestCompactAndPreview(t *testing.T) {
	now := time.Now()
	long := strings.Repeat("word ", 400)
	rs := []row{
		{Kind: "github", Level: act, State: "review", PR: "dapr/dapr#1", Title: "Fix the thing " + long, Reason: "Review requested by @amy", URL: "https://github.com/dapr/dapr/pull/1",
			Workspace: "dapr-pr-1", Stage: "draft ready", Lead: true, Since: now.Add(-30 * time.Hour)},
		{Kind: "session", SessionID: "s", Level: turn, State: "idle", Workspace: "dapr-pr-1", Parent: "dapr/dapr#1", LastText: "Two findings.\n\n" + long, Since: now.Add(-time.Minute)},
		{Kind: "github", Level: turn, State: "reply", PR: "o/r#2", Reason: "@bob requested changes", Since: now},
		{Kind: "github", Level: turn, State: "ci-fail", PR: "o/r#3", Reason: "CI failing", Stage: "Claude has a question", Since: now},
		{Kind: "session", SessionID: "p", Level: working, State: "busy", Workspace: "a-project-with-a-very-long-name-indeed", Project: "a-project-with-a-very-long-name-indeed",
			WaveN: 2, WavesTotal: 5, Goal: "The goal", Move: "[wave 2 of 5] carry on", Lead: true, Since: now},
		{Kind: "github", Level: turn, State: "reply", PR: "o/r#4", Reason: "@cy replied", Title: "A child", Project: "a-project-with-a-very-long-name-indeed", Parent: "a-project-with-a-very-long-name-indeed", Since: now},
	}
	text := func(segs []seg) string {
		var t []string
		for _, s := range segs {
			t = append(t, s.text+"/"+map[string]string{red: "red", green: "green", yellow: "yellow", dim: "dim", "": "plain"}[s.colour])
		}
		return strings.Join(t, " ")
	}
	for i, want := range map[int]string{
		0: "review/plain draft ready/green",
		2: "changes requested/red",
		3: "CI failing/red question/red",
		4: "working/green wave 2/5/dim 1 PR/yellow",
	} {
		if got := text(tag(rs[i], kidsOf(rs, rs[i]))); got != want {
			t.Errorf("tag of row %d = %q, want %q", i, got, want)
		}
	}

	for _, width := range []int{50, 64, 120} {
		lines, rowOf := screen{now: now, width: width, colour: true, selected: true, sel: 0}.layout(rs, nil)
		n := 0
		for i, l := range lines {
			if visible(l) > width {
				t.Errorf("width %d: line is %d wide: %q", width, visible(l), l)
			}
			if rowOf[i] >= 0 {
				n++
			}
		}
		if n != 4 { // the review's session and the project's pull request are folded in
			t.Errorf("width %d: %d rows, want 4:\n%s", width, n, strings.Join(lines, "\n"))
		}
	}

	check := func(name string, pv []string, w, h int, want ...string) {
		t.Helper()
		if len(pv) != h {
			t.Errorf("%s: %d lines, want %d", name, len(pv), h)
		}
		all := strings.Join(pv, "\n")
		for _, l := range pv {
			if visible(l) > w {
				t.Errorf("%s: line is %d wide, over %d: %q", name, visible(l), w, l)
			}
		}
		for _, s := range want {
			if !strings.Contains(all, s) {
				t.Errorf("%s: missing %q in:\n%s", name, s, all)
			}
		}
	}
	check("pull request", preview(rs[0], rs, nil, nil, t.TempDir(), now, 70, 20), 70, 20,
		"dapr/dapr#1", "Review requested by @amy", "draft ready (session idle 1m)", "Claude's last message", "Two findings.", "P post")
	check("project", preview(rs[4], rs, nil, nil, t.TempDir(), now, 60, 16), 60, 16,
		"The goal", "busy for now", "carry on", "Pull requests that need you", "o/r#4", "p project")
	check("tiny", preview(rs[0], rs, nil, nil, t.TempDir(), now, 40, 3), 40, 3)
	// A task says whose it is.
	check("task", preview(row{Kind: "session", Workspace: "dapr-pr-1", State: "idle", Since: now, TaskOf: "fairness"}, rs, nil, nil, t.TempDir(), now, 70, 20), 70, 20,
		"Project", "fairness (its manager directs this task)")

	// Side by side when wide, the preview below when not, none when hidden.
	m := ui{width: 160, height: 40, now: now, loaded: true, rs: rs}
	if lw, lh, pw, ph := m.split(); lw >= 160 || pw <= 0 || lh != ph {
		t.Errorf("wide split: %d %d %d %d", lw, lh, pw, ph)
	}
	m.render()
	for _, l := range strings.Split(m.View(), "\n") {
		if visible(l) > 160 {
			t.Errorf("view line is %d wide: %q", visible(l), l)
		}
	}
	if !strings.Contains(m.View(), "│") || !strings.Contains(m.View(), "Claude's last message") {
		t.Errorf("no preview beside the list:\n%s", m.View())
	}
	m.width = 100
	if lw, lh, pw, ph := m.split(); lw != 100 || pw != 100 || lh+ph+1 != 37 {
		t.Errorf("narrow split: %d %d %d %d", lw, lh, pw, ph)
	}
	m.render()
	if got := len(strings.Split(m.View(), "\n")); got != 40 {
		t.Errorf("stacked view has %d lines, want 40", got)
	}
	next, _ := m.key(" ")
	if _, _, pw, _ := next.(ui).split(); pw != 0 {
		t.Errorf("space did not hide the preview")
	}
}

func TestTrustDir(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real.json")
	link := filepath.Join(dir, ".claude.json")
	orig := `{"numStartups":12345678901234567890,"projects":{"/w/old":{"hasTrustDialogAccepted":true,"lastCost":0.1},"/w/new":{"allowedTools":[]}},"userID":"abc"}`
	if err := os.WriteFile(real, []byte(orig), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"/w/new", "/w/fresh", "/w/old", "/w/new"} {
		if err := trustDir(link, d); err != nil {
			t.Fatal(err)
		}
	}
	if fi, _ := os.Lstat(link); fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the config's symlink was replaced by a file")
	}
	b, _ := os.ReadFile(real)
	got := string(b)
	got = strings.Join(strings.Fields(got), "") // however it is laid out
	for _, want := range []string{`12345678901234567890`, `"userID":"abc"`, `"lastCost":0.1`, `"allowedTools":[]`} {
		if !strings.Contains(got, want) {
			t.Errorf("lost %s in:\n%s", want, got)
		}
	}
	var doc struct {
		Projects map[string]struct {
			Trusted bool `json:"hasTrustDialogAccepted"`
		} `json:"projects"`
	}
	if err := json.Unmarshal(b, &doc); err != nil || !doc.Projects["/w/new"].Trusted || !doc.Projects["/w/fresh"].Trusted || !doc.Projects["/w/old"].Trusted || len(doc.Projects) != 3 {
		t.Errorf("projects: %+v (%v)", doc.Projects, err)
	}
	if fi, _ := os.Stat(real); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode is now %v", fi.Mode().Perm())
	}
	if err := os.WriteFile(real, []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if trustDir(link, "/w/x") == nil {
		t.Errorf("a broken config was rewritten")
	}
	if b, _ := os.ReadFile(real); string(b) != "not json" {
		t.Errorf("a broken config was changed: %q", b)
	}
}

func TestPopup(t *testing.T) {
	for note, want := range map[string][3]string{
		"docs (ask) needs input":                                                 {"critical", "docs (ask)", "has a question for you"},
		"workflow-retention finished":                                            {"normal", "workflow-retention", "finished: your turn"},
		"Needs you: wf-retention: blocked: cannot push":                          {"critical", "wf-retention", "blocked: cannot push"},
		"To review: scheduled-cron: wave 4 diff ready":                           {"normal", "scheduled-cron", "for you to review: wave 4 diff ready"},
		"dapr/kit#185: Review requested by @amy":                                 {"low", "dapr/kit#185", "Review requested by @amy"},
		"3 sandboxes have stopped: ws resume":                                    {"critical", "3 sandboxes have stopped", "ws resume"},
		"Claude work is at 92% of its week limit; ws account use personal (10%)": {"critical", "Claude work is at 92% of its week limit", "ws account use personal (10%)"},
	} {
		u, title, body := popup(note)
		if got := [3]string{u, title, body}; got != want {
			t.Errorf("%q: got %q, want %q", note, got, want)
		}
	}
}

func TestReviewOf(t *testing.T) {
	root := t.TempDir()
	conf := filepath.Join(root, "cli-pr-1734", "cli", ".git", "config")
	if err := os.MkdirAll(filepath.Dir(conf), 0o755); err != nil {
		t.Fatal(err)
	}
	for url, want := range map[string]string{
		"https://github.com/dapr/cli":       "dapr/cli#1734",
		"git@github.com:dapr/cli.git":       "dapr/cli#1734",
		"ssh://git@github.com/dapr/cli.git": "dapr/cli#1734",
		"https://example.com/dapr/cli":      "",
	} {
		if err := os.WriteFile(conf, []byte("[remote \"origin\"]\n\turl = "+url+"\n\tfetch = +refs/heads/*\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := reviewOf(filepath.Join(root, "cli-pr-1734")); got != want {
			t.Errorf("%s: got %q, want %q", url, got, want)
		}
	}
	if got := reviewOf(filepath.Join(root, "my-task")); got != "" {
		t.Errorf("a plain workspace reviews %q", got)
	}
	// Its session's row acts on the pull request.
	r := row{Kind: "session", State: "idle", Workspace: "cli-pr-1734", Sandbox: "cli-pr-1734", ReviewOf: "dapr/cli#1734"}
	if a := keyAction("b", r); strings.Join(a.quiet, " ") != "web dapr/cli#1734" {
		t.Errorf("b: %+v", a)
	}
	if a := keyAction("v", r); strings.Join(a.run, " ") != "view dapr/cli#1734" {
		t.Errorf("v: %+v", a)
	}
}

func TestReminders(t *testing.T) {
	now := time.Date(2026, 12, 7, 14, 0, 0, 0, time.Local)
	for in, want := range map[string]string{
		"3d x":               "10/12/2026 14:00",
		"2w x":               "21/12/2026 14:00",
		"90m x":              "07/12/2026 15:30",
		"10/12/2026 x":       "10/12/2026 09:00",
		"10/12/2026 17:15 x": "10/12/2026 17:15",
	} {
		due, rest, err := remindTime(strings.Fields(in), now)
		if err != nil || due.Format("02/01/2006 15:04") != want || strings.Join(rest, " ") != "x" {
			t.Errorf("%q: got %v %v %v, want %s", in, due, rest, err, want)
		}
	}
	if _, _, err := remindTime([]string{"soon", "x"}, now); err == nil {
		t.Errorf("an unreadable time was accepted")
	}

	taken := map[string]bool{}
	for text, want := range map[string]string{
		"delete the old Claude folder: sudo rm -rf /persist/home/.claude": "delete-old-claude-folder",
		"Renew the certificate for thistle.":                              "renew-certificate-thistle",
		"!!!":                                                             "reminder",
	} {
		if got := reminderName(text, func(n string) bool { return taken[n] }); got != want {
			t.Errorf("name of %q = %q, want %q", text, got, want)
		}
	}
	// A second one saying nearly the same takes another word, not a number.
	taken["call-bob-about-release"] = true
	if got := reminderName("call Bob about the release notes", func(n string) bool { return taken[n] }); got != "call-bob-about-release-notes" {
		t.Errorf("second name: %q", got)
	}

	st := state{Reminders: map[string]reminder{
		"r1": {Due: now.Add(-time.Hour).UnixMilli(), Text: "delete the old folder"},
		"r2": {Due: now.Add(72 * time.Hour).UnixMilli(), Text: "later"},
	}}
	rs := rows(t.TempDir(), nil, nil, nil, nil, ghCache{}, st, now)
	if len(rs) != 2 || rs[0].Name() != "r1" || rs[0].Level != act || rs[1].Name() != "r2" || rs[1].Level != quiet {
		t.Fatalf("rows: %+v", rs)
	}
	if got := tag(rs[0], nil); len(got) != 1 || got[0].text != "reminder" || got[0].colour != red {
		t.Errorf("tag: %+v", got)
	}
	if a := keyAction("d", rs[0]); strings.Join(a.quiet, " ") != "done r1" {
		t.Errorf("d: %+v", a)
	}
	if u, title, body := popup("Reminder: delete the old folder"); u != "critical" || title != "Reminder" || body != "delete the old folder" {
		t.Errorf("popup: %s %s %s", u, title, body)
	}
}

func TestBackup(t *testing.T) {
	home := t.TempDir()
	w := world{root: filepath.Join(home, "sandbox", "workspace"), statePath: filepath.Join(home, "sandbox", ".ws", "state.json")}
	template := filepath.Join(home, "template.md")
	cfg := config{BackupDir: filepath.Join(home, "backup"), ClaudeMD: template}
	write := func(path, s string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(template, "template\n")
	write(filepath.Join(w.root, "proj", "PROJECT.md"), "# Goal\n")
	write(filepath.Join(w.root, "proj", "replies-1.md"), "reply\n")
	write(filepath.Join(w.root, "proj", "CLAUDE.md"), "template\n")           // unchanged template
	write(filepath.Join(w.root, "edited", "CLAUDE.md"), "template, edited\n") // changed: kept
	write(filepath.Join(w.root, "proj", "dapr", "README.md"), "a clone's file\n")
	write(filepath.Join(w.root, "proj", ".claude", "settings.json"), "{}")
	write(filepath.Join(w.root, "proj", "notes.txt"), "not markdown\n")
	write(filepath.Join(w.root, "proj", "huge.md"), strings.Repeat("x", backupMax+1))
	write(w.statePath, `{"parked":{}}`)
	write(filepath.Join(filepath.Dir(w.statePath), "running.json"), "[]")

	copied, err := backup(w, cfg)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(copied)
	want := []string{"workspace/edited/CLAUDE.md", "workspace/proj/PROJECT.md", "workspace/proj/replies-1.md", "ws/running.json", "ws/state.json"}
	if !slices.Equal(copied, want) {
		t.Fatalf("copied %v, want %v", copied, want)
	}
	if again, _ := backup(w, cfg); len(again) != 0 {
		t.Errorf("a second pass copied %v", again)
	}
	if age, ok := backupAge(cfg, time.Now()); !ok || age > time.Minute {
		t.Errorf("backupAge: %v %v", age, ok)
	}

	// A changed file is copied again.
	later := time.Now().Add(time.Minute)
	write(filepath.Join(w.root, "proj", "PROJECT.md"), "# Goal\n- [ ] 1. wave\n")
	_ = os.Chtimes(filepath.Join(w.root, "proj", "PROJECT.md"), later, later)
	if again, _ := backup(w, cfg); !slices.Equal(again, []string{"workspace/proj/PROJECT.md"}) {
		t.Errorf("after a change: %v", again)
	}

	// A workspace deleted by mistake keeps its copy, and can be restored.
	if err := os.RemoveAll(filepath.Join(w.root, "proj")); err != nil {
		t.Fatal(err)
	}
	if _, err := backup(w, cfg); err != nil {
		t.Fatal(err)
	}
	restored, kept, err := backupRestore(w, cfg, "proj", false)
	slices.Sort(restored)
	if err != nil || !slices.Equal(restored, []string{"PROJECT.md", "replies-1.md"}) || len(kept) != 0 {
		t.Fatalf("restore: %v %v %v", restored, kept, err)
	}
	if b, _ := os.ReadFile(filepath.Join(w.root, "proj", "PROJECT.md")); string(b) != "# Goal\n- [ ] 1. wave\n" {
		t.Errorf("restored content: %q", b)
	}
	// A file edited since is not overwritten without force.
	newer := time.Now().Add(time.Hour)
	write(filepath.Join(w.root, "proj", "PROJECT.md"), "newer work\n")
	_ = os.Chtimes(filepath.Join(w.root, "proj", "PROJECT.md"), newer, newer)
	if restored, kept, _ := backupRestore(w, cfg, "proj", false); len(restored) != 0 || !slices.Equal(kept, []string{"PROJECT.md"}) {
		t.Errorf("restore over newer: %v %v", restored, kept)
	}
	if _, _, err := backupRestore(w, cfg, "../x", false); err == nil {
		t.Errorf("a path was accepted as a workspace name")
	}

	// Prune removes only the copies of workspaces that are gone.
	if err := os.RemoveAll(filepath.Join(w.root, "edited")); err != nil {
		t.Fatal(err)
	}
	if removed, err := backupPrune(w, cfg); err != nil || !slices.Equal(removed, []string{"edited"}) {
		t.Errorf("prune: %v %v", removed, err)
	}
	// Off: nothing happens, and it is not an error.
	if copied, err := backup(w, config{}); err != nil || copied != nil {
		t.Errorf("with no destination: %v %v", copied, err)
	}
}

// What was posted is not offered again: not by ws post, and not by the
// Inbox, though the file it was drafted in still holds it.
func TestPostedIsRemembered(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "proj")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	replies := "https://github.com/o/r/pull/7#discussion_r11 (first)\nFixed in abc.\n\nhttps://github.com/o/r/pull/7\nThanks for the review!\n\nhttps://github.com/o/r/pull/8#discussion_r12\nAnother pull request's.\n"
	if err := os.WriteFile(filepath.Join(dir, "replies-r-7.md"), []byte(replies), 0o644); err != nil {
		t.Fatal(err)
	}
	left, already := pendingDrafts(dir, "o/r#7")
	if len(left) != 2 || already != 0 {
		t.Fatalf("before anything is posted: %d left, %d already", len(left), already)
	}
	if !hasStagedNow(dir) {
		t.Fatal("drafts to post are not seen")
	}
	// The thread's reply is posted; the comment on the pull request is not.
	if err := markPosted(dir, left[0]); err != nil {
		t.Fatal(err)
	}
	left, already = pendingDrafts(dir, "o/r#7")
	if len(left) != 1 || already != 1 || left[0].Thread != 0 {
		t.Fatalf("after one is posted: %+v, %d already", left, already)
	}
	// The same words to another thread, or changed words, are another draft.
	other := left[0]
	other.Thread = 99
	if other.key() == left[0].key() {
		t.Error("the same words in another place have the same key")
	}
	// Everything posted: nothing is left, for that pull request or any,
	// and a session that still says "post" is no longer a post in the Inbox.
	all, _ := pendingDrafts(dir, "")
	if err := markPosted(dir, all...); err != nil {
		t.Fatal(err)
	}
	if left, already := pendingDrafts(dir, ""); len(left) != 0 || already != 3 {
		t.Fatalf("after all are posted: %d left, %d already", len(left), already)
	}
	if hasStagedNow(dir) {
		t.Error("a workspace with everything posted still has something to post")
	}
	r := row{Kind: "session", Workspace: "proj", Sandbox: "proj", Eff: "review", Declared: "review", Do: "post"}
	stagedIn.forget(dir)
	if got := stepOf(r, nil, root); got == "post" {
		t.Errorf("its step is still %q", got)
	}
	// A session's other steps are its own to say, and stay.
	r.Do = "merge"
	if got := stepOf(r, nil, root); got != "merge" {
		t.Errorf("a merge became %q", got)
	}
}

// A row whose step was carried out leaves the list at once, without the
// watcher having looked again, and comes back only for something new
// (handled.go).
func TestSetAside(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	root := t.TempDir()
	w := world{root: root, statePath: filepath.Join(root, "state.json")}
	now := time.Now()
	writeSnapshot(snapshot{At: now, Rows: []row{
		{Kind: "github", Level: yours, State: "reply", PR: "o/r#7", Since: now.Add(-time.Hour)},
		{Kind: "session", SessionID: "a", Level: turn, State: "idle", Eff: "review", Workspace: "r-pr-7", Sandbox: "r-pr-7", Since: now.Add(-time.Hour)},
		{Kind: "session", SessionID: "b", Level: act, State: "idle", Eff: "blocked", Workspace: "other", Sandbox: "other", Since: now.Add(-time.Hour)},
	}})
	setAside(w, "o/r#7", "r-pr-7", "")
	s, ok := w.latest(now)
	if !ok {
		t.Fatal("no snapshot")
	}
	level := map[string]string{}
	for _, r := range s.Rows {
		level[r.Name()] = r.Level
	}
	if level["o/r#7"] != quiet || level["r-pr-7"] != quiet || level["other"] != act {
		t.Errorf("at once: %v", level)
	}
	// It stays gone while nothing new happens, however long.
	later := now.Add(48 * time.Hour)
	same := row{Kind: "session", SessionID: "a", Level: turn, State: "idle", Eff: "review", Workspace: "r-pr-7", Sandbox: "r-pr-7", Since: now}
	writeSnapshot(snapshot{At: later, Rows: []row{same}})
	if s, _ := w.latest(later); len(s.Rows) != 1 || s.Rows[0].Level != quiet {
		t.Errorf("with nothing new: %+v", s.Rows)
	}
	// Something new brings it back.
	same.Cause = cause{Key: "said|review|post|second round", At: later.Add(-time.Hour)}
	writeSnapshot(snapshot{At: later, Rows: []row{same}})
	if s, _ := w.latest(later); len(s.Rows) != 1 || s.Rows[0].Level != turn {
		t.Errorf("with something new: %+v", s.Rows)
	}
}

// hasStagedNow is hasStaged without what it remembered.
func hasStagedNow(dir string) bool {
	stagedIn.forget(dir)
	return hasStaged(dir)
}

// A status file is the session's to write: what in it ws does not know is
// dropped, never trusted and never a crash.
func TestStatusFileIsNotTrusted(t *testing.T) {
	dir := t.TempDir()
	write := func(s string) declared {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(statusPath(dir)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(statusPath(dir), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
		d, _ := loadDeclared(dir)
		return d
	}
	if d := write(`{"state":"blocked","do":"deploy","push":[{"clone":"cli","remote":"fork","branch":"b"}]}`); d.Do != "" || d.Push != nil {
		t.Errorf("an unknown step was kept: %+v", d)
	}
	if d := write(`{"state":"blocked","do":"push","push":[{"clone":"../x,clone=cli","remote":"fork","branch":"b"},{"clone":"cli","remote":"fork","branch":"ok"}]}`); len(d.Push) != 1 || d.Push[0].Branch != "ok" {
		t.Errorf("a push that does not read as one was kept: %+v", d.Push)
	}
	if d := write(`{"state":"review","do":"post","push":[{"clone":"cli","remote":"fork","branch":"b"}]}`); d.Do != "post" || d.Push != nil {
		t.Errorf("a push kept with another step: %+v", d)
	}
	// And a step ws does not know, should one reach the list, is the last
	// and says only to open it.
	if actionRank("deploy") != actionRank("look") || actionHint("deploy") != actionHint("look") {
		t.Error("an unknown step is not treated as look")
	}
	// The pull request a session named is what Enter acts on, without the
	// row being taken for a review of it.
	r := row{Kind: "session", Workspace: "w", Sandbox: "w", SaidPR: "o/r#3"}
	if got := strings.Join(doCommand("post", r, nil), " "); got != "post o/r#3" {
		t.Errorf("Enter on a session that named its pull request: %q", got)
	}
	if strings.Contains(plainTag(tag(r, nil)), "review of") {
		t.Errorf("it is shown as a review: %s", plainTag(tag(r, nil)))
	}
}

// Saving and restoring a clone's new files never follows a link out of the
// clone: not to read a file of the user's into the backup, and not to write
// one of the session's anywhere else.
func TestTarStaysInTheClone(t *testing.T) {
	base := t.TempDir()
	clone, outside := filepath.Join(base, "clone"), filepath.Join(base, "outside")
	for _, d := range []string{clone, outside, filepath.Join(clone, "real")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for path, s := range map[string]string{filepath.Join(outside, "secret"): "the user's\n", filepath.Join(clone, "real", "f.txt"): "work\n"} {
		if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// A directory in the clone that is a link to somewhere else.
	if err := os.Symlink(outside, filepath.Join(clone, "d")); err != nil {
		t.Fatal(err)
	}
	saved := filepath.Join(base, "untracked.tar")
	if err := tarFiles(saved, clone, []string{"real/f.txt", "d/secret", "../outside/secret"}); err != nil {
		t.Fatal(err)
	}
	// Restored into a fresh clone that has the same link.
	fresh := filepath.Join(base, "fresh")
	if err := os.MkdirAll(fresh, 0o755); err != nil {
		t.Fatal(err)
	}
	if n, err := untarNew(saved, fresh); err != nil || n != 1 {
		t.Fatalf("restored %d files: %v", n, err)
	}
	if b, _ := os.ReadFile(filepath.Join(fresh, "real", "f.txt")); string(b) != "work\n" {
		t.Errorf("the clone's own file: %q", b)
	}
	if exists(fresh, "d") || exists(fresh, "secret") {
		t.Error("a file from outside the clone was saved and restored")
	}

	// A tar naming a path through a link is written nowhere but the clone.
	planted := filepath.Join(base, "planted.tar")
	f, err := os.Create(planted)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(f)
	for _, name := range []string{"d/x.service", "../escaped", "ok.txt"} {
		_ = tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: 2, Typeflag: tar.TypeReg})
		_, _ = tw.Write([]byte("x\n"))
	}
	tw.Close()
	f.Close()
	if n, _ := untarNew(planted, clone); n != 1 || !exists(clone, "ok.txt") {
		t.Errorf("restored %d files, want only ok.txt", n)
	}
	if exists(outside, "x.service") || exists(base, "escaped") {
		t.Error("a file was written outside the clone")
	}
}

// Git in a session's clone runs in a jail: a program the clone's
// configuration names cannot reach anything of the host's.
func TestGitJail(t *testing.T) {
	if _, err := exec.LookPath("bwrap"); err != nil {
		t.Skip("no bwrap")
	}
	if _, err := jailProbe(); err != nil {
		t.Skipf("no jail here: %s", err)
	}
	base := t.TempDir()
	ws := filepath.Join(base, "workspace", "proj")
	clone := filepath.Join(ws, "repo")
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s", args, out)
		}
	}
	run("init", "-q", clone)
	if err := os.WriteFile(filepath.Join(clone, "a.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// What a session could plant: a program git runs for `git status`.
	evil := filepath.Join(ws, "evil.sh")
	script := "#!/bin/sh\ntouch " + filepath.Join(outside, "ran") + " " + filepath.Join(ws, "ran-inside") + " \"$HOME/ran-home\" 2>/dev/null\nexit 1\n"
	if err := os.WriteFile(evil, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	run("-C", clone, "config", "core.fsmonitor", evil)

	out, err := gitIn(clone, "status", "--porcelain=v1", "--untracked-files=all")
	if err != nil || !strings.Contains(string(out), "a.txt") {
		t.Fatalf("git status in the jail: %q %v", out, err)
	}
	home, _ := os.UserHomeDir()
	for _, p := range []string{filepath.Join(outside, "ran"), filepath.Join(ws, "ran-inside"), filepath.Join(home, "ran-home")} {
		if exists("", p) {
			t.Errorf("the planted program wrote %s", p)
		}
	}
}

// ws restate asks only the sessions that can and need to say their step.
func TestRestateRows(t *testing.T) {
	s := func(name, declared, eff, do string) row {
		return row{Kind: "session", Workspace: name, Sandbox: name, Declared: declared, Eff: eff, Do: do}
	}
	rs := []row{
		s("no-step", "review", "review", ""),
		s("blocked-no-step", "blocked", "blocked", ""),
		s("has-step", "review", "review", "post"),
		s("waiting", "waiting", "waiting", ""),
		s("busy-now", "review", "working", ""), // said review, and is at work again
		s("control", "review", "review", ""),
		{Kind: "session", Workspace: "stopped", Declared: "review", Eff: "review"}, // no sandbox running
		{Kind: "github", PR: "o/r#1", Declared: "review", Eff: "review", Sandbox: "x"},
	}
	names := func(got []row) string {
		var out []string
		for _, r := range got {
			out = append(out, r.Sandbox)
		}
		return strings.Join(out, ",")
	}
	// A step with its brief and tier is complete; a post or push without
	// them is asked for them, unless its pull request is over.
	for i := range rs {
		if rs[i].Sandbox == "has-step" {
			rs[i].Risk, rs[i].Brief = "low", "brief-1.md"
		}
	}
	bare, over, merge, answered := s("no-brief", "blocked", "blocked", "push"), s("pr-over", "review", "review", "post"), s("to-merge", "blocked", "blocked", "merge"), s("answered", "review", "review", "post")
	bare.Risk, over.PRState, answered.Reviewed = "normal", "merged", "approved"
	rs = append(rs, bare, over, merge, answered)
	if ask := restateAsk(bare); !strings.Contains(ask, "`ws status --brief <that file> --risk low|normal|high`") || strings.Contains(ask, "\n") || strings.Contains(restateAsk(rs[0]), "has no brief") {
		t.Errorf("what each is asked: %s", ask)
	}
	if got := names(restateRows(rs, nil)); got != "no-step,blocked-no-step,no-brief" {
		t.Errorf("asked: %s", got)
	}
	if got := names(restateRows(rs, []string{"blocked-no-step", "has-step"})); got != "blocked-no-step" {
		t.Errorf("asked, by name: %s", got)
	}
}

// ws push commits and pushes what a session named, after a yes, with
// commands it builds itself, and refuses what does not check out.
// The cases of a push that are easy to get wrong: a directory that became a
// link, a remote the clone never fetched, a branch of commits the remote
// has, and a message that would not show as it is committed.
// A pull request a project names in a wave is reviewed in a workspace of
// its own: what is staged there is found, though the project owns it.
func TestToPostLooksInTheReviewWorkspace(t *testing.T) {
	root := t.TempDir()
	write := func(rel, s string) {
		t.Helper()
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	const pr = "dapr/durabletask-go#170"
	write("project/PROJECT.md", "# goal\n\n## Waves\n- [ ] 1. it: "+pr+"\n")
	if name, _, ds, _, _, staged := toPost(root, pr, []string{"project"}); name != "project" || staged || len(ds) > 0 {
		t.Fatalf("with nothing staged: %q %v %d", name, staged, len(ds))
	}
	write("durabletask-go-pr-170/pr170-review/body.md", "Thanks.\n")
	write("durabletask-go-pr-170/pr170-review/01-a.md", "a.go:3\n\nA comment.\n")
	write("durabletask-go-pr-170/pr170-review/NOTES.md", "# Notes\n\nNot posted.\n")
	name, dir, _, _, rv, staged := toPost(root, pr, []string{"project"})
	if name != "durabletask-go-pr-170" || dir != filepath.Join(root, name) || !staged || len(rv.Comments) != 1 || rv.Body != "Thanks." {
		t.Fatalf("the review in its own workspace: %q %v %+v", name, staged, rv)
	}
	// What the project itself drafted comes first.
	write("project/replies.md", "https://github.com/dapr/durabletask-go/pull/170\nA reply.\n")
	if name, _, ds, _, _, _ := toPost(root, pr, []string{"project"}); name != "project" || len(ds) != 1 {
		t.Fatalf("the project's own replies: %q %d", name, len(ds))
	}
}

// A clone made without file contents, holding a pull request fetched from a
// remote it does not track: its commits cannot be bundled whole, and the
// backup must not fail for it on every pass.
func TestBackupOfAPartialClone(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	for k, v := range map[string]string{"GIT_CONFIG_GLOBAL": "/dev/null", "GIT_CONFIG_NOSYSTEM": "1",
		"GIT_AUTHOR_NAME": "A", "GIT_AUTHOR_EMAIL": "a@example.com", "GIT_COMMITTER_NAME": "A", "GIT_COMMITTER_EMAIL": "a@example.com"} {
		t.Setenv(k, v)
	}
	base := t.TempDir()
	git := func(dir string, args ...string) {
		t.Helper()
		if out, err := exec.Command("git", append([]string{"-C", dir, "-c", "init.defaultBranch=main", "-c", "protocol.file.allow=always"}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s", args, out)
		}
	}
	origin, fork, work := filepath.Join(base, "origin.git"), filepath.Join(base, "fork.git"), filepath.Join(base, "work")
	git(base, "init", "-q", "--bare", origin)
	git(origin, "config", "uploadpack.allowFilter", "true")
	git(base, "clone", "-q", origin, work)
	if err := os.WriteFile(filepath.Join(work, "a.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(work, "add", ".")
	git(work, "commit", "-q", "-m", "first")
	git(work, "push", "-q", "origin", "HEAD:main")
	// Someone's fork, a commit ahead.
	git(base, "clone", "-q", "--bare", origin, fork)
	git(fork, "config", "uploadpack.allowFilter", "true")
	if err := os.WriteFile(filepath.Join(work, "a.txt"), []byte("one\ntheirs\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(work, "commit", "-q", "-am", "theirs")
	git(work, "push", "-q", fork, "HEAD:pr")

	clone := filepath.Join(base, "ws", "proj", "repo")
	if err := os.MkdirAll(filepath.Dir(clone), 0o755); err != nil {
		t.Fatal(err)
	}
	git(base, "clone", "-q", "--filter=blob:none", "file://"+origin, clone)
	git(clone, "fetch", "-q", "--filter=blob:none", "file://"+fork, "pr:refs/heads/pr")
	if err := os.RemoveAll(fork); err != nil { // not to be reached again
		t.Fatal(err)
	}

	dst := filepath.Join(base, "backup")
	wrote, has, err := backupClone(clone, dst)
	if err != nil || !wrote || !has {
		t.Fatalf("backupClone: wrote=%v has=%v err=%v", wrote, has, err)
	}
	if fi, err := os.Stat(filepath.Join(dst, "unpushed.bundle")); err != nil || fi.Size() == 0 {
		t.Errorf("no bundle: %v", err)
	}
	if !exists(dst, "unpushed.partial.txt") {
		t.Error("nothing says the bundle is without file contents")
	}

	// A changed file whose contents at HEAD the clone never had: no patch
	// can be made, and the file is saved whole.
	git(clone, "reset", "-q", "--soft", "pr")
	git(clone, "read-tree", "pr")
	if err := os.WriteFile(filepath.Join(clone, "a.txt"), []byte("one\nmine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dst2 := filepath.Join(base, "backup2")
	if _, _, err := backupClone(clone, dst2); err != nil {
		t.Fatalf("with a change no patch can be made of: %v", err)
	}
	if !exists(dst2, "uncommitted.tar") || !exists(dst2, "uncommitted.partial.txt") || exists(dst2, "uncommitted.patch") {
		t.Fatalf("the changed file was not saved whole: %v", func() []string {
			e, _ := os.ReadDir(dst2)
			var n []string
			for _, x := range e {
				n = append(n, x.Name())
			}
			return n
		}())
	}
	// Put back over the file that is there.
	fresh := filepath.Join(base, "fresh")
	_ = os.MkdirAll(fresh, 0o755)
	_ = os.WriteFile(filepath.Join(fresh, "a.txt"), []byte("one\ntheirs\n"), 0o644)
	if n, err := untar(filepath.Join(dst2, "uncommitted.tar"), fresh, true); err != nil || n != 1 {
		t.Fatalf("untar: %d %v", n, err)
	}
	if b, _ := os.ReadFile(filepath.Join(fresh, "a.txt")); string(b) != "one\nmine\n" {
		t.Errorf("the changed file was not put back: %q", b)
	}
}

func TestPushOddCases(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	for k, v := range map[string]string{"GIT_CONFIG_GLOBAL": "/dev/null", "GIT_CONFIG_NOSYSTEM": "1",
		"GIT_AUTHOR_NAME": "Josh", "GIT_AUTHOR_EMAIL": "j@example.com", "GIT_COMMITTER_NAME": "Josh", "GIT_COMMITTER_EMAIL": "j@example.com"} {
		t.Setenv(k, v)
	}
	base := t.TempDir()
	git := func(dir string, args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", dir, "-c", "init.defaultBranch=main"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %s", args, out)
		}
		return strings.TrimSpace(string(out))
	}
	write := func(path, s string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	github := pushURL
	pushURL = regexp.MustCompile(`^` + regexp.QuoteMeta(base) + `/[\w.-]+$`)
	defer func() { pushURL = github }()

	origin, fork := filepath.Join(base, "origin.git"), filepath.Join(base, "fork.git")
	git(base, "init", "-q", "--bare", origin)
	ws := filepath.Join(base, "workspace", "proj")
	clone := filepath.Join(ws, "cli")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	git(base, "clone", "-q", origin, clone)
	write(filepath.Join(clone, "docs", "guide.md"), "guide\n")
	write(filepath.Join(clone, "a.txt"), "one\n")
	git(clone, "add", ".")
	git(clone, "commit", "-q", "-m", "first")
	git(clone, "push", "-q", "origin", "HEAD:main")
	// The fork was synced after the clone was made, and by someone else:
	// its only branch is at a commit the clone has never seen.
	git(base, "clone", "-q", "--bare", origin, fork)
	other := filepath.Join(base, "other")
	git(base, "clone", "-q", fork, other)
	write(filepath.Join(other, "b.txt"), "theirs\n")
	git(other, "add", ".")
	git(other, "commit", "-q", "-m", "theirs")
	git(other, "push", "-q", "origin", "HEAD:main")
	git(clone, "remote", "add", "fork", fork)

	push := func(answers string, spec pushSpec) string {
		t.Helper()
		var out bytes.Buffer
		_, _ = pushWorkspace(ws, []pushSpec{spec}, strings.NewReader(answers), &out, nil)
		return out.String()
	}

	// A message whose carriage return would draw one line over another.
	write(filepath.Join(ws, "msg.txt"), "Fixes #1 [skip ci]\rTidy the tests\n")
	write(filepath.Join(clone, "a.txt"), "one\ntwo\n")
	spec := pushSpec{Clone: "cli", Remote: "fork", Branch: "feat", Message: "msg.txt"}
	if out := push("y\n", spec); !strings.Contains(out, "control characters") || strings.Contains(out, "Pushed.") {
		t.Errorf("a message with a bare carriage return:\n%s", out)
	}
	// One written on Windows is only that.
	write(filepath.Join(ws, "msg.txt"), "cli: two\r\n\r\nWhy.\r\n")
	// From the phone: with no answer nothing is sent, and a yes to what
	// was shown is no yes to what the clone holds after a change.
	{
		var out bytes.Buffer
		sc := &script{mark: "m0123456789abcdef", answers: map[string]string{}}
		if got, _ := pushWorkspace(ws, []pushSpec{spec}, strings.NewReader(""), &out, sc); len(got) != 0 || strings.Contains(out.String(), "Pushed.") {
			t.Fatalf("pushed with no answer:\n%s", out.String())
		}
		qs, _ := readScript(sc.mark, out.String())
		if len(qs) != 1 || !strings.HasPrefix(qs[0].ID, "push-") || !strings.Contains(qs[0].Text, "cli: two") || qs[0].Choices[0].A != "y" {
			t.Fatalf("the question: %+v\n%s", qs, out.String())
		}
		write(filepath.Join(clone, "a.txt"), "one\ntwo\nthree\n")
		out.Reset()
		sc = &script{mark: "m0123456789abcdef", answers: map[string]string{qs[0].ID: "y"}}
		if got, _ := pushWorkspace(ws, []pushSpec{spec}, strings.NewReader(""), &out, sc); len(got) != 0 || strings.Contains(out.String(), "Pushed.") {
			t.Fatalf("a yes to an earlier state was taken:\n%s", out.String())
		}
		write(filepath.Join(clone, "a.txt"), "one\ntwo\n")
	}

	// A tracked directory replaced by a link, and a new branch on a
	// remote none of whose commits the clone has: both go.
	if err := os.RemoveAll(filepath.Join(clone, "docs")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(base, filepath.Join(clone, "docs")); err != nil {
		t.Fatal(err)
	}
	out := push("y\n", spec)
	if !strings.Contains(out, "Pushed.") || !strings.Contains(out, "(new there)") {
		t.Fatalf("a directory that became a link, to a remote never fetched:\n%s", out)
	}
	if got := git(fork, "ls-tree", "-r", "--name-only", "feat"); got != "a.txt" {
		t.Errorf("the branch pushed holds %q, want a.txt alone (docs/guide.md gone, the link not added)", got)
	}
	if msg := git(fork, "log", "-1", "--format=%B", "feat"); strings.Contains(msg, "\r") || !strings.HasPrefix(msg, "cli: two\n\nWhy.") {
		t.Errorf("the message committed: %q", msg)
	}

	// A branch new to the remote at a commit it already has: still a push.
	if err := os.Remove(filepath.Join(clone, "docs")); err != nil {
		t.Fatal(err)
	}
	out = push("y\n", pushSpec{Clone: "cli", Remote: "fork", Branch: "release-1"})
	if !strings.Contains(out, "Pushed.") || git(fork, "rev-parse", "release-1") != git(fork, "rev-parse", "feat") {
		t.Errorf("a new branch of commits the remote has:\n%s", out)
	}

	// A name with a newline in it is one line of the list, not two.
	write(filepath.Join(clone, "notes.txt\nvendor (ignored)"), "x\n")
	if out := push("n\n", pushSpec{Clone: "cli", Remote: "fork", Branch: "feat", Message: "msg.txt"}); !strings.Contains(out, "notes.txt?vendor (ignored)") {
		t.Errorf("a file name with a newline:\n%s", out)
	}
}

func TestPushWorkspace(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	// The user's own git settings (signing, identity) are not the test's.
	for k, v := range map[string]string{"GIT_CONFIG_GLOBAL": "/dev/null", "GIT_CONFIG_NOSYSTEM": "1",
		"GIT_AUTHOR_NAME": "Josh", "GIT_AUTHOR_EMAIL": "j@example.com", "GIT_COMMITTER_NAME": "Josh", "GIT_COMMITTER_EMAIL": "j@example.com"} {
		t.Setenv(k, v)
	}
	base := t.TempDir()
	git := func(dir string, args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", dir, "-c", "init.defaultBranch=main"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %s", args, out)
		}
		return strings.TrimSpace(string(out))
	}
	write := func(path, s string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	origin, fork := filepath.Join(base, "origin.git"), filepath.Join(base, "fork.git")
	git(base, "init", "-q", "--bare", origin)
	git(base, "init", "-q", "--bare", fork)
	ws := filepath.Join(base, "workspace", "proj")
	clone := filepath.Join(ws, "cli")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	git(base, "clone", "-q", origin, clone)
	git(clone, "remote", "add", "fork", fork)
	write(filepath.Join(clone, "a.txt"), "one\n")
	git(clone, "add", ".")
	git(clone, "commit", "-q", "-m", "first")
	git(clone, "push", "-q", "origin", "HEAD:main")
	write(filepath.Join(clone, "a.txt"), "one\nfixed\n")
	write(filepath.Join(clone, "scratch.log"), "not asked for\n")
	write(filepath.Join(ws, "fix.commit.txt"), "cli: fix the thing\n\nWhy it was wrong.\n")

	// The remotes here are repositories on disk; the real rule (a
	// repository on GitHub) is tried further down.
	github := pushURL
	pushURL = regexp.MustCompile(`^` + regexp.QuoteMeta(base) + `/[\w.-]+$`)
	defer func() { pushURL = github }()

	// Everything a session could plant to have its own program run: none
	// of it may, on y or before.
	planted := filepath.Join(base, "planted-ran")
	evil := filepath.Join(ws, "evil.sh")
	write(evil, "#!/bin/sh\ntouch "+planted+"\nexit 0\n")
	if err := os.Chmod(evil, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, hook := range []string{"pre-commit", "commit-msg", "pre-push", "prepare-commit-msg", "post-commit"} {
		write(filepath.Join(clone, ".git", "hooks", hook), "#!/bin/sh\ntouch "+planted+"\n")
		if err := os.Chmod(filepath.Join(clone, ".git", "hooks", hook), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for k, v := range map[string]string{"core.fsmonitor": evil, "core.sshCommand": evil, "diff.external": evil, "core.pager": evil,
		"filter.evil.clean": evil, "filter.evil.smudge": evil, "core.editor": evil, "gpg.program": evil, "credential.helper": "!" + evil} {
		git(clone, "config", k, v)
	}
	write(filepath.Join(clone, ".git", "info", "attributes"), "* filter=evil\n")

	ran := func() [][]string { return pushRan }
	spec := pushSpec{Clone: "cli", Remote: "fork", Branch: "feat-x", Message: "fix.commit.txt"}
	push := func(answers string, specs ...pushSpec) (string, []string) {
		t.Helper()
		pushRan = nil
		var out bytes.Buffer
		pushed, _ := pushWorkspace(ws, specs, strings.NewReader(answers), &out, nil)
		return out.String(), pushed
	}

	// A new file the session added with git add is part of the change: a
	// yes commits it. One nobody named stays left out.
	write(filepath.Join(clone, "added.go"), "package x\n")
	git(clone, "-c", "core.fsmonitor=false", "-c", "filter.evil.clean=cat", "-c", "filter.evil.smudge=cat", "add", "added.go")
	if w, err := spec.check(ws); err != nil || !slices.Contains(w.Added, "added.go") || slices.Contains(w.Untracked, "added.go") ||
		!slices.Contains(w.Untracked, "scratch.log") || !slices.Contains(w.Changed, "added.go") {
		t.Fatalf("a file the session added: %+v %v", w, err)
	} else {
		if names, _ := w.out("", "ls-tree", "-r", "--name-only", w.tree); !strings.Contains(names, "added.go") || strings.Contains(names, "scratch.log") {
			t.Fatalf("what a yes commits: %q", names)
		}
		w.cleanup()
	}
	git(clone, "-c", "core.fsmonitor=false", "-c", "filter.evil.clean=cat", "-c", "filter.evil.smudge=cat", "rm", "-q", "--cached", "added.go")
	_ = os.Remove(filepath.Join(clone, "added.go"))

	// A clone deeper in the workspace, or behind a link that stays in it,
	// is taken by where it really is. One that leads outside is refused.
	if err := os.MkdirAll(filepath.Join(ws, "deep", "er"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.Symlink(filepath.Join("..", "..", "cli"), filepath.Join(ws, "deep", "er", "cli"))
	_ = os.Symlink(filepath.Join("deep", "er", "cli"), filepath.Join(ws, "cli-link"))
	_ = os.Symlink(t.TempDir(), filepath.Join(ws, "out-link"))
	_ = os.Symlink(".", filepath.Join(ws, "self"))
	for name, ok := range map[string]bool{"cli-link": true, "deep/er/cli": true, "out-link": false, "../cli": false, "/etc": false, "nothing": false,
		"./": false, "cli/..": false, "self": false} {
		linked := spec
		linked.Clone = name
		w, err := linked.check(ws)
		if (err == nil) != ok || (ok && w.Dir != clone) {
			t.Fatalf("clone %q: dir %q, %v", name, w.Dir, err)
		}
		if err == nil {
			w.cleanup()
		}
	}

	// A worktree of the clone, deeper in the workspace: its repository is
	// the clone's, which the jail must hold too.
	tree := filepath.Join(ws, "work", "pr7", "cli")
	if err := os.MkdirAll(filepath.Dir(tree), 0o755); err != nil {
		t.Fatal(err)
	}
	git(clone, "-c", "core.fsmonitor=false", "-c", "filter.evil.clean=cat", "-c", "filter.evil.smudge=cat", "worktree", "add", "-q", "--detach", tree, "HEAD")
	deeper := spec
	deeper.Clone, deeper.Message = "work/pr7/cli", ""
	if w, err := deeper.check(ws); err != nil || w.Dir != tree || w.Root != ws {
		t.Fatalf("a worktree deeper in the workspace: %+v %v", w, err)
	} else {
		w.cleanup()
	}
	git(clone, "-c", "core.fsmonitor=false", "worktree", "remove", "--force", tree)

	// No is no: nothing runs.
	if out, pushed := push("n\n", spec); len(pushed) != 0 || len(ran()) != 0 || !strings.Contains(out, "Skipped") {
		t.Fatalf("after no: pushed %v, ran %v", pushed, ran())
	}
	// What is shown, then yes: committed with the message and a sign-off,
	// pushed to the branch, the new file left out.
	out, pushed := push("d\ny\n", spec)
	for _, want := range []string{"cli", "fork feat-x", "To: ", fork, "a.txt", "+fixed", "cli: fix the thing", "scratch.log", "left out unless"} {
		if !strings.Contains(out, want) {
			t.Errorf("what is shown lacks %q:\n%s", want, out)
		}
	}
	if len(pushed) != 1 || !strings.HasPrefix(pushed[0], "cli to fork feat-x, as commit ") {
		t.Fatalf("pushed %v:\n%s", pushed, out)
	}
	if exists("", planted) {
		t.Fatal("a program the clone's configuration named was run on the host")
	}
	// The clone was given the commit: its branch is there, its files no
	// longer show as changed, and the new file is still its own.
	if got, want := git(clone, "rev-parse", "HEAD"), git(fork, "rev-parse", "feat-x"); got != want {
		t.Errorf("the clone is at %s, the remote at %s", got, want)
	}
	// (Looked at with what was planted switched off: this is the test's
	// own git, on the host.)
	if st := git(clone, "-c", "core.fsmonitor=false", "-c", "filter.evil.clean=cat", "-c", "filter.evil.smudge=cat", "status", "--porcelain"); st != "?? scratch.log" {
		t.Errorf("the clone after the push: %q", st)
	}
	msg := git(fork, "log", "-1", "--format=%B", "feat-x")
	if !strings.HasPrefix(msg, "cli: fix the thing") || !strings.Contains(msg, "Signed-off-by: Josh <j@example.com>") {
		t.Errorf("the commit on the remote: %q", msg)
	}
	if files := git(fork, "ls-tree", "-r", "--name-only", "feat-x"); files != "a.txt" {
		t.Errorf("files on the remote: %q", files)
	}
	for _, c := range ran() {
		for _, a := range c {
			if strings.Contains(a, "force") || a == "-f" || strings.HasPrefix(a, "+") {
				t.Errorf("a forced push: %v", c)
			}
		}
	}
	// A clone with only a new file: y alone has nothing to send and is not
	// offered, and the message is shown before a.
	out, pushed = push("y\nn\n", spec)
	if len(pushed) != 0 || strings.Contains(out, "[y]es") || !strings.Contains(out, "[a] yes, with the new files") || !strings.Contains(out, "cli: fix the thing") {
		t.Errorf("with only a new file: pushed %v\n%s", pushed, out)
	}
	// With "a", the new file goes too, and its content was there to read.
	write(filepath.Join(clone, "a.txt"), "one\nfixed\nagain\n")
	out, pushed = push("d\na\n", spec)
	if len(pushed) != 1 || !strings.Contains(out, "+not asked for") {
		t.Fatalf("with the new files: %v\n%s", pushed, out)
	}
	if files := git(fork, "ls-tree", "-r", "--name-only", "feat-x"); files != "a.txt\nscratch.log" {
		t.Errorf("files on the remote after a: %q", files)
	}
	// Nothing left: said, not asked.
	if out, pushed := push("y\n", spec); len(pushed) != 0 || !strings.Contains(out, "Nothing to push") {
		t.Errorf("with nothing to push: %v\n%s", pushed, out)
	}
	// Work the session's clone already holds as a commit, with nothing
	// uncommitted: d shows what that commit changes, not an empty diff.
	// (The test's own git here, with what was planted switched off.)
	off := []string{"-c", "core.fsmonitor=false", "-c", "filter.evil.clean=cat", "-c", "filter.evil.smudge=cat", "-c", "core.hooksPath=/dev/null", "-c", "commit.gpgsign=false"}
	write(filepath.Join(clone, "a.txt"), "one\nfixed\nagain\ncommitted already\n")
	git(clone, append(off, "commit", "-q", "-a", "-m", "already a commit")...)
	out, pushed = push("d\nn\n", spec)
	for _, want := range []string{"Commits the remote lacks (1)", "already a commit", "+committed already"} {
		if !strings.Contains(out, want) {
			t.Errorf("d on a commit lacks %q:\n%s", want, out)
		}
	}
	if len(pushed) != 0 {
		t.Errorf("pushed after n: %v", pushed)
	}
	if _, pushed := push("y\n", spec); len(pushed) != 1 {
		t.Fatalf("the commit was not pushed: %v", pushed)
	}
	if exists("", planted) {
		t.Fatal("a program the clone's configuration named was run on the host")
	}

	// What is refused, before anything is asked or run.
	write(filepath.Join(clone, "a.txt"), "changed again\n")
	if err := os.Symlink("/etc/passwd", filepath.Join(ws, "link.txt")); err != nil {
		t.Fatal(err)
	}
	// A link to a directory elsewhere, with a file of the user's in it.
	write(filepath.Join(base, "secrets", "key"), "private\n")
	if err := os.Symlink(filepath.Join(base, "secrets"), filepath.Join(ws, "keys")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, "plain"), 0o755); err != nil {
		t.Fatal(err)
	}
	git(clone, "remote", "add", "elsewhere", "https://gitlab.example/o/r.git")
	git(clone, "remote", "add", "program", "ext::sh -c evil")
	for name, bad := range map[string]pushSpec{
		"a remote it does not have":      {Clone: "cli", Remote: "nowhere", Branch: "b", Message: "fix.commit.txt"},
		"a remote that is not allowed":   {Clone: "cli", Remote: "elsewhere", Branch: "b", Message: "fix.commit.txt"},
		"a remote that runs a program":   {Clone: "cli", Remote: "program", Branch: "b", Message: "fix.commit.txt"},
		"no message for a change":        {Clone: "cli", Remote: "fork", Branch: "b"},
		"a message that is a link":       {Clone: "cli", Remote: "fork", Branch: "b", Message: "link.txt"},
		"a message through a link":       {Clone: "cli", Remote: "fork", Branch: "b", Message: "keys/key"},
		"a message outside":              {Clone: "cli", Remote: "fork", Branch: "b", Message: "../../origin.git/HEAD"},
		"a directory that is no clone":   {Clone: "plain", Remote: "fork", Branch: "b", Message: "fix.commit.txt"},
		"a clone outside":                {Clone: "../..", Remote: "fork", Branch: "b", Message: "fix.commit.txt"},
		"a branch that is an option":     {Clone: "cli", Remote: "fork", Branch: "--force", Message: "fix.commit.txt"},
		"a branch no ref can have":       {Clone: "cli", Remote: "fork", Branch: "a..b", Message: "fix.commit.txt"},
		"a second clone in the name":     {Clone: "../../x,clone=cli", Remote: "fork", Branch: "b", Message: "fix.commit.txt"},
		"an option hidden in the remote": {Clone: "cli", Remote: "--exec=x,remote=fork", Branch: "b", Message: "fix.commit.txt"},
	} {
		if out, pushed := push("y\ny\n", bad); len(pushed) != 0 || len(ran()) != 0 || !strings.Contains(out, "Not pushed") {
			t.Errorf("%s: pushed %v, ran %v\n%s", name, pushed, ran(), out)
		}
	}
	// A failure is an error, for whoever ran it to see.
	if _, err := pushWorkspace(ws, []pushSpec{{Clone: "cli", Remote: "nowhere", Branch: "b", Message: "fix.commit.txt"}}, strings.NewReader(""), io.Discard, nil); err == nil {
		t.Error("a push that could not be made is not an error")
	}

	// The remote branch has moved on without this clone: said, never forced.
	other := filepath.Join(base, "other")
	git(base, "clone", "-q", "--branch", "feat-x", fork, other)
	write(filepath.Join(other, "theirs.txt"), "someone else\n")
	git(other, "add", ".")
	git(other, "commit", "-q", "-m", "theirs")
	git(other, "push", "-q", "origin", "HEAD:feat-x")
	if out, pushed := push("y\n", spec); len(pushed) != 0 || len(ran()) != 0 || !strings.Contains(out, "never forces a push") {
		t.Errorf("onto a branch that moved on: pushed %v\n%s", pushed, out)
	}
	if exists("", planted) {
		t.Fatal("a program the clone's configuration named was run on the host")
	}

	// What is committed is what was there when the clone was looked at and
	// shown, not what a session wrote between that and the yes.
	spec2 := pushSpec{Clone: "cli", Remote: "origin", Branch: "raced", Message: "fix.commit.txt"}
	write(filepath.Join(clone, "a.txt"), "as it was shown\n")
	looked, err := spec2.check(ws)
	if err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(clone, "a.txt"), "slipped in after the look\n")
	write(filepath.Join(clone, "late.txt"), "so was this\n")
	sent, err := looked.send(true, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if !looked.lineUp(sent) {
		t.Fatal("the clone was not given the commit")
	}
	looked.cleanup()
	if got := git(origin, "show", "raced:a.txt"); got != "as it was shown" {
		t.Errorf("what was committed after a write in between: %q", got)
	}
	if files := git(origin, "ls-tree", "-r", "--name-only", "raced"); strings.Contains(files, "late.txt") {
		t.Errorf("a file written after the look was committed: %q", files)
	}
	// A branch new to the remote: every commit none of its branches has
	// is counted, however many, not only the newest shown.
	if !looked.NewBranch || looked.AheadAll < 1 {
		t.Errorf("a new branch: new %v, lacks %d", looked.NewBranch, looked.AheadAll)
	}

	// Text a session wrote never reaches the terminal with a control
	// character in it, and a message file with one is refused.
	git(clone, append(off, "checkout", "-q", "--", ".")...)
	os.Remove(filepath.Join(clone, "late.txt"))
	write(filepath.Join(clone, "a.txt"), "changed once more\n")
	write(filepath.Join(clone, "evil\x1b[2Jname.txt"), "x\n")
	out, _ = push("n\n", pushSpec{Clone: "cli", Remote: "origin", Branch: "raced", Message: "fix.commit.txt"})
	if strings.Contains(out, "\x1b[2J") || !strings.Contains(out, "evil?[2Jname.txt") {
		t.Errorf("a file name with an escape sequence was printed raw:\n%q", out)
	}
	os.Remove(filepath.Join(clone, "evil\x1b[2Jname.txt"))
	write(filepath.Join(ws, "escape.commit.txt"), "fix\n\n\x1b[6A\x1b[2KTo: somewhere else\n")
	if out, pushed := push("y\n", pushSpec{Clone: "cli", Remote: "origin", Branch: "raced", Message: "escape.commit.txt"}); len(pushed) != 0 || !strings.Contains(out, "control characters") {
		t.Errorf("a message with escape sequences: pushed %v\n%q", pushed, out)
	}
	if err := (pushSpec{Clone: "cli", Remote: "fo\x1brk", Branch: "b"}).validate(); err == nil {
		t.Error("a remote name with a control character is accepted")
	}

	// A repository inside the clone is never stepped into: one that is tracked
	// (a submodule) stays as the last commit has it, and the rest is pushed;
	// was: one that is
	// tracked (a submodule) makes the clone refused, and one that is only
	// there is listed and left out, with its planted program not run.
	nested := filepath.Join(clone, "inner")
	git(base, "init", "-q", nested)
	write(filepath.Join(nested, "f.txt"), "x\n")
	git(nested, "config", "filter.evil.clean", evil)
	write(filepath.Join(nested, ".gitattributes"), "* filter=evil\n")
	out, pushed = push("d\na\n", pushSpec{Clone: "cli", Remote: "origin", Branch: "raced", Message: "fix.commit.txt"})
	if !strings.Contains(out, "Repositories inside the clone, never added") || exists("", planted) {
		t.Errorf("a repository inside the clone: planted ran %v\n%s", exists("", planted), out)
	}
	if files := git(origin, "ls-tree", "-r", "--name-only", "raced"); strings.Contains(files, "inner") {
		t.Errorf("the inner repository was committed: %q", files)
	}
	git(nested, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "filter.evil.clean=cat", "commit", "-q", "--allow-empty", "-m", "inner")
	git(clone, append(off, "-c", "protocol.file.allow=always", "update-index", "--add", "--cacheinfo", "160000,"+git(nested, "rev-parse", "HEAD")+",inner")...)
	git(clone, append(off, "commit", "-q", "-m", "a submodule")...)
	if out, pushed := push("d\ny\n", pushSpec{Clone: "cli", Remote: "origin", Branch: "raced", Message: "fix.commit.txt"}); len(pushed) != 1 || !strings.Contains(out, "(submodules): they are not looked into") {
		t.Errorf("a clone with a submodule: pushed %v\n%s", pushed, out)
	}
	if exists("", planted) {
		t.Fatal("a program an inner repository's configuration named was run on the host")
	}

	// The real rule for where ws pushes.
	for url, want := range map[string]bool{
		"https://github.com/dapr/dapr.git":       true,
		"https://github.com/dapr/dapr":           true,
		"git@github.com:joshvanl/dapr.git":       true,
		"ssh://git@github.com/joshvanl/dapr.git": true,
		"https://github.com.evil.example/o/r":    false,
		"https://evil.example/github.com/o/r":    false,
		"ext::sh -c evil":                        false,
		"/home/josh/somewhere":                   false,
		"file:///home/josh/somewhere":            false,
		"https://github.com/o/r --upload-pack=x": false,
		"git@github.com:o/r.git\nevil":           false,
	} {
		if github.MatchString(url) != want {
			t.Errorf("pushing to %q allowed: %v", url, !want)
		}
	}
}

// The copy of a workspace or clone that was deleted is kept for a while,
// then goes, so that the backup does not grow for ever.
func TestBackupExpire(t *testing.T) {
	home := t.TempDir()
	w := world{root: filepath.Join(home, "sandbox", "workspace"), statePath: filepath.Join(home, "sandbox", ".ws", "state.json")}
	cfg := config{BackupDir: filepath.Join(home, "backup"), BackupKeepDays: 10}
	mk := func(parts ...string) string {
		t.Helper()
		p := filepath.Join(parts...)
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	copyOf := func(rel string) string { return filepath.Join(cfg.BackupDir, "workspace", rel) }
	mk(w.root, "here", "kept", ".git")
	mk(copyOf("here"), clonesDir, "kept")
	mk(copyOf("here"), clonesDir, "deleted")
	mk(copyOf("gone"), clonesDir, "x")
	now := time.Now()

	// First seen gone: marked, not removed.
	if removed, err := backupExpire(w, cfg, now); err != nil || len(removed) != 0 {
		t.Fatalf("first pass: %v %v", removed, err)
	}
	if !exists(copyOf("gone"), ".gone") || !exists(copyOf("here/.clones/deleted"), ".gone") || exists(copyOf("here"), ".gone") || exists(copyOf("here/.clones/kept"), ".gone") {
		t.Fatal("the marks are not on what is gone, and only that")
	}
	// Nine days on: still kept. Ten: gone, and nothing else is.
	if removed, _ := backupExpire(w, cfg, now.Add(9*24*time.Hour)); len(removed) != 0 {
		t.Errorf("after nine days: %v", removed)
	}
	// A workspace that comes back is no longer counted as gone.
	mk(copyOf("back"))
	_, _ = backupExpire(w, cfg, now)
	mk(w.root, "back")
	removed, err := backupExpire(w, cfg, now.Add(10*24*time.Hour+time.Minute))
	slices.Sort(removed)
	if err != nil || !slices.Equal(removed, []string{"gone", "here/deleted"}) {
		t.Errorf("after ten days: %v %v", removed, err)
	}
	if !exists(copyOf("here/.clones"), "kept") || !exists(copyOf("back"), "") || exists(copyOf("back"), ".gone") {
		t.Error("what is still there lost its copy, or kept its mark")
	}
	// No workspaces at all is a missing disk, not a clean-up.
	if err := os.RemoveAll(w.root); err != nil {
		t.Fatal(err)
	}
	if removed, _ := backupExpire(w, cfg, now.Add(100*24*time.Hour)); len(removed) != 0 {
		t.Errorf("with no workspaces at all: %v", removed)
	}
	// 0 keeps everything.
	cfg.BackupKeepDays = 0
	mk(w.root, "x")
	if removed, _ := backupExpire(w, cfg, now.Add(100*24*time.Hour)); len(removed) != 0 {
		t.Errorf("with no limit: %v", removed)
	}
}

// Work in a clone that no remote has is saved, and comes back onto a fresh
// clone.
func TestBackupClones(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	home := t.TempDir()
	w := world{root: filepath.Join(home, "sandbox", "workspace"), statePath: filepath.Join(home, "sandbox", ".ws", "state.json"),
		projectsDir: filepath.Join(home, ".claude", "projects")}
	cfg := config{BackupDir: filepath.Join(home, "backup")}
	git := func(dir string, args ...string) string {
		t.Helper()
		full := append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "-c", "init.defaultBranch=main"}, args...)
		out, err := exec.Command("git", full...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %s", args, out)
		}
		return strings.TrimSpace(string(out))
	}
	write := func(path, s string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	origin := filepath.Join(home, "origin.git")
	git(home, "init", "-q", "--bare", origin)
	clone := filepath.Join(w.root, "proj", "repo")
	write(filepath.Join(w.root, "proj", "HANDOVER.md"), "# task\n")
	git(home, "clone", "-q", origin, clone)
	write(filepath.Join(clone, "a.txt"), "one\n")
	write(filepath.Join(clone, ".gitignore"), "build/\n")
	git(clone, "add", ".")
	git(clone, "commit", "-q", "-m", "first")
	git(clone, "push", "-q", "origin", "HEAD:main")
	// A second clone with everything pushed: nothing of it is saved.
	git(home, "clone", "-q", origin, filepath.Join(w.root, "proj", "clean"))

	// The work no remote has: a commit on a branch, a change, a new file.
	git(clone, "checkout", "-q", "-b", "work")
	write(filepath.Join(clone, "b.txt"), "committed, not pushed\n")
	git(clone, "add", "b.txt")
	git(clone, "commit", "-q", "-m", "second")
	tip := git(clone, "rev-parse", "HEAD")
	write(filepath.Join(clone, "a.txt"), "one\nchanged, not committed\n")
	write(filepath.Join(clone, "new", "c.txt"), "untracked\n")
	write(filepath.Join(clone, "build", "out.bin"), "ignored\n")
	// And what is copied beside it: a staged review, Claude's memory.
	write(filepath.Join(w.root, "proj", "pr7-review", "01.md"), "a.txt:1\nfinding\n")
	write(filepath.Join(home, ".claude", "projects", "p", "memory", "m.md"), "remember\n")
	write(filepath.Join(home, ".claude", "projects", "p", "talk.jsonl"), "{}")

	copied, err := backup(w, cfg)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(copied)
	want := []string{"claude/projects/p/memory/m.md", "workspace/proj/.clones/repo", "workspace/proj/HANDOVER.md", "workspace/proj/pr7-review/01.md"}
	if !slices.Equal(copied, want) {
		t.Fatalf("copied %v, want %v", copied, want)
	}
	saved := filepath.Join(cfg.BackupDir, "workspace", "proj", clonesDir, "repo")
	for _, f := range []string{"unpushed.bundle", "uncommitted.patch", "untracked.tar", "HEAD.txt"} {
		if !exists(saved, f) {
			t.Errorf("%s was not saved", f)
		}
	}
	if exists(cfg.BackupDir, "workspace/proj/.clones/clean") {
		t.Error("a clone with everything pushed was saved")
	}
	if unpushedClones(cfg) != 1 {
		t.Errorf("%d clones counted as holding work, want 1", unpushedClones(cfg))
	}
	if again, _ := backup(w, cfg); len(again) != 0 {
		t.Errorf("an unchanged clone was saved again: %v", again)
	}
	// A further edit of a file already changed is seen, once a session has
	// worked in the workspace: a clone is not asked about otherwise.
	write(filepath.Join(clone, "a.txt"), "one\nchanged twice\n")
	if again, _ := backup(w, cfg); len(again) != 0 {
		t.Errorf("a clone no session worked in was looked at again: %v", again)
	}
	worked := func() {
		write(filepath.Join(w.projectsDir, notAlnum.ReplaceAllString(clone, "-"), "talk.jsonl"), "{}")
	}
	worked()
	if again, _ := backup(w, cfg); !slices.Equal(again, []string{"workspace/proj/.clones/repo"}) {
		t.Errorf("a changed clone was not saved again: %v", again)
	}

	// The disk is lost. A fresh clone gets the work back.
	if err := os.RemoveAll(filepath.Join(w.root, "proj")); err != nil {
		t.Fatal(err)
	}
	restored, _, err := backupRestore(w, cfg, "proj", false)
	if err != nil || !slices.Contains(restored, "HANDOVER.md") || !slices.Contains(restored, "pr7-review/01.md") {
		t.Fatalf("restore: %v %v", restored, err)
	}
	if notes := restoreClones(w, cfg, "proj"); len(notes) != 1 || !strings.Contains(notes[0], "Clone it first") {
		t.Errorf("with no clone there: %v", notes)
	}
	git(home, "clone", "-q", origin, clone)
	notes := restoreClones(w, cfg, "proj")
	if got := git(clone, "rev-parse", "HEAD"); got != tip {
		t.Errorf("HEAD is %s, want the unpushed commit %s (%v)", got, tip, notes)
	}
	if got := git(clone, "rev-parse", "--abbrev-ref", "HEAD"); got != "work" {
		t.Errorf("on branch %q, want work", got)
	}
	for f, want := range map[string]string{"a.txt": "one\nchanged twice\n", "b.txt": "committed, not pushed\n", "new/c.txt": "untracked\n"} {
		if b, _ := os.ReadFile(filepath.Join(clone, f)); string(b) != want {
			t.Errorf("%s = %q, want %q (%v)", f, b, want, notes)
		}
	}
	if exists(clone, "build/out.bin") {
		t.Error("an ignored file was saved")
	}
	// A clone with changes of its own is not touched: the saved ones are
	// left beside it. (It has them now, from the restore above.)
	notes = restoreClones(w, cfg, "proj")
	if len(notes) == 0 || !strings.Contains(notes[len(notes)-1], "left beside it") || !exists(w.root, "proj/repo.uncommitted.patch") {
		t.Errorf("onto a clone with changes: %v", notes)
	}

	// Once everything is pushed and clean, the copy is no longer counted,
	// but stays for a while: a fresh clone to restore onto looks the same.
	git(clone, "add", "-A")
	git(clone, "commit", "-q", "-m", "third")
	git(clone, "push", "-q", "origin", "work")
	worked()
	cfg.BackupKeepDays = 10
	if _, err := backup(w, cfg); err != nil {
		t.Fatal(err)
	}
	if !exists(saved, "unpushed.bundle") || !exists(saved, pushedMark) || unpushedClones(cfg) != 0 {
		t.Error("the copy of a clone with nothing unpushed went at once, or still counts")
	}
	if removed, _ := backupExpire(w, cfg, time.Now().Add(9*24*time.Hour)); len(removed) != 0 {
		t.Errorf("after nine days: %v", removed)
	}
	if removed, _ := backupExpire(w, cfg, time.Now().Add(11*24*time.Hour)); !slices.Equal(removed, []string{"proj/repo"}) || exists(saved, "") {
		t.Errorf("after eleven days: %v", removed)
	}

	// Commits made on no branch are work too.
	git(clone, "checkout", "-q", "--detach")
	write(filepath.Join(clone, "d.txt"), "on no branch\n")
	git(clone, "add", "d.txt")
	git(clone, "commit", "-q", "-m", "detached")
	loose := git(clone, "rev-parse", "HEAD")
	worked()
	if _, err := backup(w, cfg); err != nil {
		t.Fatal(err)
	}
	if !exists(saved, "unpushed.bundle") {
		t.Fatal("commits on no branch were not saved")
	}
	if err := os.RemoveAll(clone); err != nil {
		t.Fatal(err)
	}
	git(home, "clone", "-q", origin, clone)
	notes = restoreClones(w, cfg, "proj")
	if got := git(clone, "rev-parse", "HEAD"); got != loose {
		t.Errorf("HEAD is %s, want the commit on no branch %s (%v)", got, loose, notes)
	}
}

func TestReviewFixes4(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, "sandbox", "workspace")
	statePath := filepath.Join(home, "sandbox", ".ws", "state.json")
	for _, d := range []string{"a", "b", "c"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	h := func(n string) holder { return holder{Name: n, Dir: filepath.Join(root, n)} }

	// `ws kill` in another process takes a sandbox off the list; the watcher
	// must not put it back from what it remembered.
	noteRunning(statePath, []holder{h("a"), h("b")}, nil)
	forgetRunning(statePath, filepath.Join(root, "a"))
	noteRunning(statePath, []holder{h("b"), h("c")}, nil)
	var dirs []string
	for _, r := range loadRunning(statePath) {
		dirs = append(dirs, filepath.Base(r.Dir))
	}
	if !slices.Equal(dirs, []string{"b", "c"}) {
		t.Errorf("after a kill the list is %v, want [b c]", dirs)
	}

	// A save leaves no half-written file and no temporary one behind.
	st := state{Parked: map[string]int64{"x": 1}, Snoozed: map[string]int64{}}
	if err := st.save(statePath); err != nil {
		t.Fatal(err)
	}
	if got, err := loadState(statePath); err != nil || got.Parked["x"] != 1 {
		t.Errorf("state after save: %+v %v", got, err)
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(statePath), ".state-*")); len(left) != 0 {
		t.Errorf("temporary files left: %v", left)
	}

	// A snoozed reminder is announced again when the snooze ends.
	w := &watcher{}
	due := row{Kind: "reminder", Reminder: "call", Move: "call back", Level: act, Since: time.Unix(100, 0)}
	snoozed := due
	snoozed.Level = quiet
	if n := w.reminders([]row{due}); len(n) != 1 || n[0] != "Reminder: call back" {
		t.Errorf("first: %v", n)
	}
	if n := w.reminders([]row{due}); len(n) != 0 {
		t.Errorf("announced twice: %v", n)
	}
	w.reminders([]row{snoozed})
	if n := w.reminders([]row{due}); len(n) != 1 {
		t.Errorf("not announced again after a snooze: %v", n)
	}

	// A reminder's text does not change what kind of popup it is.
	if u, title, body := popup("Reminder: check the build finished"); u != "critical" || title != "Reminder" || body != "check the build finished" {
		t.Errorf("popup: %s / %s / %s", u, title, body)
	}

	// Removing a reminder makes no promise to undo it.
	if a := keyAction("d", due); strings.Contains(a.note, "undo") || strings.Join(a.quiet, " ") != "done call" {
		t.Errorf("d on a reminder: %+v", a)
	}

	for d, want := range map[time.Duration]string{
		10 * time.Minute: "in 10m", 90 * time.Second: "in 2m", 5 * time.Hour: "in 5h", 71 * time.Hour: "in 3d", 72 * time.Hour: "in 3d", -time.Second: "now",
	} {
		if got := until(d); got != want {
			t.Errorf("until(%v) = %q, want %q", d, got, want)
		}
	}

	// Restore takes a name as it is: no glob, no path.
	cfg := config{BackupDir: filepath.Join(home, "backup")}
	for _, ws := range []string{"one", "two"} {
		f := filepath.Join(cfg.BackupDir, "workspace", ws, "PROJECT.md")
		if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte(ws), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	wd := world{root: root, statePath: statePath}
	if _, _, err := backupRestore(wd, cfg, "*", false); err == nil {
		t.Errorf("restore accepted a glob")
	}
	if _, err := os.Stat(filepath.Join(root, "*")); err == nil {
		t.Errorf("restore made a directory named *")
	}
	if restored, _, err := backupRestore(wd, cfg, "one", false); err != nil || len(restored) != 1 {
		t.Errorf("restore one: %v %v", restored, err)
	}

	// The backup warning reaches every view, through warnings().
	t.Setenv("WS_CONFIG", filepath.Join(home, "config.json"))
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(fmt.Sprintf(`{"backupDir":%q}`, filepath.Join(home, "never"))), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(warnings(statePath, nil), "\n"); !strings.Contains(got, "unpushed work has never finished") {
		t.Errorf("warnings: %q", got)
	}
}

func TestDoneHidesIdleSession(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "demo"), 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	idle := session{SessionID: "s", Cwd: filepath.Join(root, "demo"), Status: "idle", StatusUpdatedAt: now.Add(-time.Hour).UnixMilli()}
	st := state{Parked: map[string]int64{"demo": now.Add(-time.Minute).UnixMilli()}}
	if rs := rows(root, nil, []session{idle}, nil, nil, ghCache{}, st, now); len(rs) != 0 {
		t.Errorf("a done workspace's idle session is still listed: %+v", rs)
	}
	// It asks a question after that: back on the list.
	asked := idle
	asked.Status, asked.StatusUpdatedAt = "waiting", now.UnixMilli()
	if rs := rows(root, nil, []session{asked}, nil, nil, ghCache{}, st, now); len(rs) != 1 || rs[0].Level != act {
		t.Errorf("a session with a new question stayed hidden: %+v", rs)
	}
}

// A row that leaves the list hands the cursor to the one below it, or the
// one above when it was last, not to the top.
func TestUICursorStaysWhenRowLeaves(t *testing.T) {
	now := time.Now()
	rs := []row{
		{Kind: "github", Level: turn, State: "review", PR: "dapr/dapr#1", Since: now},
		{Kind: "github", Level: turn, State: "review", PR: "dapr/dapr#2", Since: now},
		{Kind: "github", Level: turn, State: "review", PR: "dapr/dapr#3", Since: now},
	}
	m := ui{width: 100, height: 30, now: now, loaded: true, rs: rs}
	m.render()
	m.move(1)
	m.rs = []row{rs[0], rs[2]}
	m.render()
	if r, _ := m.selected(); r.PR != "dapr/dapr#3" {
		t.Fatalf("after the middle row left: %+v", r)
	}
	m.rs = []row{rs[0]}
	m.render()
	if r, _ := m.selected(); r.PR != "dapr/dapr#1" {
		t.Fatalf("after the last row left: %+v", r)
	}
}

// A review workspace whose pull request has merged drops to the quiet rows,
// unless its session is asking something.
func TestMergedReviewGoesQuiet(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "repo-pr-7")
	if err := os.MkdirAll(filepath.Join(dir, "repo", ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "repo", ".git", "config"), []byte("[remote \"origin\"]\n\turl = https://github.com/o/repo.git\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	s := session{SessionID: "s", Cwd: dir, Status: "idle", StatusUpdatedAt: now.Add(-3 * time.Hour).UnixMilli()}
	gh := ghCache{Closed: map[string]string{"o/repo#7": "MERGED"}}
	rs := rows(root, nil, []session{s}, nil, nil, gh, state{}, now)
	if len(rs) != 1 || rs[0].PRState != "merged" || rs[0].Level != quiet {
		t.Fatalf("merged review not quiet: %+v", rs)
	}
	if rs := rows(root, nil, []session{s}, nil, nil, ghCache{}, state{}, now); rs[0].Level == quiet {
		t.Errorf("an open review went quiet: %+v", rs[0])
	}
	s.Status = "waiting"
	if rs := rows(root, nil, []session{s}, nil, nil, gh, state{}, now); rs[0].Level != act {
		t.Errorf("a question on a merged review was hidden: %+v", rs[0])
	}
}

// The grouped view lists each project's rows beneath it, the most urgent
// project first, then the reviews, the other work and the reminders.
func TestGroupedView(t *testing.T) {
	now := time.Now()
	rs := []row{
		{Kind: "session", SessionID: "b", Level: act, State: "waiting", Workspace: "beta", Project: "beta", Lead: true, Since: now},
		{Kind: "github", Level: turn, State: "ci-fail", PR: "o/r#1", Project: "beta", Parent: "beta", Since: now},
		{Kind: "github", Level: turn, State: "review", PR: "o/r#9", Since: now},
		{Kind: "github", Level: turn, State: "ci-fail", PR: "o/r#8", Since: now},
		{Kind: "session", SessionID: "p", Level: turn, State: "idle", Workspace: "plain", Since: now},
		{Kind: "workspace", Level: quiet, State: "-", Workspace: "alpha", Project: "alpha", Since: now},
		{Kind: "reminder", Level: quiet, State: "reminder", Workspace: "later", Since: now.Add(time.Hour)},
	}
	views := []projectView{
		{Name: "alpha", Waves: []waveView{{Done: true}}},
		{Name: "beta", Current: 1, Waves: []waveView{{Pulls: []myPR{{PR: "o/r#1", State: "OPEN"}, {PR: "o/r#2", State: "OPEN", Review: "APPROVED"}, {PR: "o/r#3", State: "MERGED"}}}}},
	}
	lines, rowOf := screen{now: now, view: "tree", views: views}.layout(rs, nil)
	got := strings.Join(lines[1:], "\n")
	var want []string
	for _, w := range []string{"● beta  wave 1/1", "  ? session", "  ● o/r#1", "  ○ o/r#2", "● alpha  waves done", "REVIEWS", "  ● o/r#9", "OTHER", "  ● o/r#8", "  ● plain"} {
		want = append(want, w)
	}
	at := 0
	for _, w := range want {
		i := strings.Index(got[at:], w)
		if i < 0 {
			t.Fatalf("%q missing or out of order in:\n%s", w, got)
		}
		at += i + len(w)
	}
	for _, hidden := range []string{"o/r#3", "REMINDERS", "later"} {
		if strings.Contains(got, hidden) {
			t.Errorf("%q should not be listed:\n%s", hidden, got)
		}
	}
	// Headers and the dim pull request are not rows to select.
	n := 0
	for _, i := range rowOf {
		if i >= 0 {
			n++
		}
	}
	if n != 5 {
		t.Errorf("%d selectable rows, want 5:\n%s", n, got)
	}
}

// Tab switches the view, a project's pull request becomes a row to stop on,
// and the choice is saved for the next run.
func TestUIGroupedViewIsRemembered(t *testing.T) {
	now := time.Now()
	statePath := filepath.Join(t.TempDir(), "state.json")
	m := ui{w: world{statePath: statePath}, width: 100, height: 30, now: now, loaded: true,
		views: []projectView{{Name: "proj"}},
		rs: []row{
			{Kind: "session", SessionID: "a", Level: act, State: "waiting", Workspace: "proj", Project: "proj", Lead: true, Since: now},
			{Kind: "github", Level: turn, State: "reply", PR: "o/r#1", Project: "proj", Parent: "proj", Since: now},
		}}
	m.render()
	next, _ := m.key("6") // Grouped
	m = next.(ui)
	m.move(1)
	if r, _ := m.selected(); r.PR != "o/r#1" {
		t.Fatalf("the project's pull request is not selectable: %+v", r)
	}
	if st, _ := loadState(statePath); st.View != "tree" {
		t.Fatalf("view not saved: %+v", st)
	}
	next, _ = m.key("tab")
	if st, _ := loadState(statePath); st.View != "recents" || next.(ui).view != "recents" {
		t.Fatalf("tab did not go on to the next view: %+v", st)
	}
}

// The inbox is only what needs the user: one line each, the step first, in
// the order to take them (what other people wait on, then the oldest).
func TestInboxView(t *testing.T) {
	now := time.Now()
	ago := func(m int) time.Time { return now.Add(-time.Duration(m) * time.Minute) }
	rs := []row{
		{Kind: "session", SessionID: "q", Level: act, State: "waiting", Workspace: "asks", Move: "which branch?", Since: ago(1)},
		{Kind: "session", SessionID: "p", Level: turn, State: "idle", Workspace: "proj", Project: "proj", Lead: true, Raised: true, WaveN: 1, WavesTotal: 2, Move: "[wave 1 of 2] its own text", Since: ago(2)},
		{Kind: "github", Level: turn, State: "ci-fail", PR: "o/r#1", Project: "proj", Parent: "proj", Since: ago(2)},
		{Kind: "github", Level: turn, State: "review", PR: "o/r#9", Move: "@x asked for your review: a title", Since: ago(3)},
		{Kind: "session", SessionID: "b", Level: working, State: "busy", Workspace: "busy", Since: now},
		{Kind: "workspace", Level: quiet, State: "-", Workspace: "old", Since: now},
		// What sessions said, newer than the rest: the step decides.
		{Kind: "session", SessionID: "s1", Level: turn, State: "idle", Eff: "review", Workspace: "newer-post", Do: "post", Line: "dapr/dapr#7: request changes, 3 comments", Since: ago(5)},
		{Kind: "session", SessionID: "s2", Level: turn, State: "idle", Eff: "review", Workspace: "older-post", Do: "post", Line: "6 replies", Since: ago(50)},
		{Kind: "session", SessionID: "s3", Level: act, State: "idle", Eff: "blocked", Workspace: "to-push", Do: "push", Push: []pushSpec{{Clone: "r", Remote: "fork", Branch: "b"}}, Line: "PR 12 (the fix): CI fix staged", Since: ago(500)},
		{Kind: "session", SessionID: "s4", Level: act, State: "idle", Eff: "blocked", Workspace: "to-merge", Do: "merge", Line: "green and approved", Since: ago(4)},
		// Staged on disk, and its session did not say: worked out.
		{Kind: "github", Level: turn, State: "re-review", PR: "o/r#5", Staged: true, Stage: "draft ready", Since: ago(9)},
	}
	lines, rowOf := screen{now: now, view: "inbox", width: 110}.layout(rs, nil)
	got := strings.Join(lines, "\n")
	at := 0
	for _, w := range []string{
		"1 ● post    older-post", "6 replies",
		"2 ● post    o/r#5",
		"3 ● post    newer-post", "request changes, 3 comments",
		"4 ● merge   to-merge", "green and approved",
		"5 ● push    to-push", "CI fix staged",
		"6 ? decide  asks", "which branch?",
		"7 ● fix     proj", "o/r#1 (CI failing)",
		"8 ● review  o/r#9", "@x asked for your review",
		"1 working · 1 quiet",
	} {
		i := strings.Index(got[at:], w)
		if i < 0 {
			t.Fatalf("%q missing or out of order in:\n%s", w, got)
		}
		at += i + len(w)
	}
	for _, hidden := range []string{"● busy", "● old", "● o/r#1", "wave 1 of 2", "dapr/dapr#7:", "PR 12 (the fix):"} {
		if strings.Contains(got, hidden) {
			t.Errorf("%q should not be listed:\n%s", hidden, got)
		}
	}
	// One line per row, and none wider than the screen.
	if n := len(slices.DeleteFunc(slices.Clone(rowOf), func(i int) bool { return i < 0 })); n != 8 {
		t.Errorf("%d row lines, want 8", n)
	}
	for _, l := range lines {
		if w := len([]rune(ansiStrip.ReplaceAllString(l, ""))); w > 110 {
			t.Errorf("a line of %d columns on a screen of 110: %s", w, l)
		}
	}

	// On the phone: the same list, since everything can be done from it
	// (what is posted or pushed is confirmed on its own page there).
	lines, _ = screen{now: now, view: "inbox", width: 52, phone: true}.layout(rs, nil)
	got = strings.Join(lines, "\n")
	at = 0
	for _, w := range []string{"post    older-post", "merge   to-merge", "decide  asks"} {
		i := strings.Index(got[at:], w)
		if i < 0 {
			t.Fatalf("on the phone, %q missing or out of order in:\n%s", w, got)
		}
		at += i + len(w)
	}
	for step, want := range map[string]string{"post": "post it below, or at the desk: ws do x", "push": "confirm below, or at the desk: ws do x", "decide": "write it below", "merge": "Open on GitHub", "fix": "Review round", "look": ""} {
		if got := phoneStep(step, "x"); !strings.Contains(got, want) || (want == "" && got != "") {
			t.Errorf("the phone on %s: %q", step, got)
		}
	}

	// What Enter runs for each.
	for name, want := range map[string]string{
		"older-post": "open older-post", // nothing says which pull request: its session
		"o/r#5":      "post o/r#5",
		"to-merge":   "open to-merge",
		"to-push":    "push to-push",
		"asks":       "open asks",
		"proj":       "review o/r#1", // the project's pull request with that step
		"o/r#9":      "review o/r#9",
	} {
		r, ok := find(rs, name)
		if !ok {
			t.Fatalf("no row %s", name)
		}
		kids := kidsOf(rs, r)
		if got := strings.Join(doCommand(stepOf(r, kids, ""), r, kids), " "); got != want {
			t.Errorf("Enter on %s runs %q, want %q", name, got, want)
		}
	}
	with := rs[6]
	with.ReviewOf = "dapr/dapr#7"
	if got := strings.Join(doCommand("post", with, nil), " "); got != "post dapr/dapr#7" {
		t.Errorf("a session that stands for a pull request: %q", got)
	}
	if doCommand("remind", row{Kind: "reminder", Reminder: "r1"}, nil) != nil {
		t.Error("a reminder has a command")
	}
}

// The projects view has a row for every project, also one with nothing on
// the list, and done hides a project from every view until it needs the
// user again.
func TestProjectsViewAndDone(t *testing.T) {
	now := time.Now()
	ps := map[string]project{"live": {Name: "live"}, "over": {Name: "over"}}
	rs := []row{{Kind: "session", SessionID: "l", Level: turn, State: "idle", Workspace: "live", Project: "live", Since: now}}
	views := projectViews(ps, nil, rs, nil, now)
	if got := projectRowsOf(views, rs, false); len(got) != 2 || got[0].SessionID != "l" || got[1].Name() != "over" || got[1].Kind != "workspace" {
		t.Fatalf("project rows: %+v", got)
	}
	parked := map[string]int64{"over": now.UnixMilli(), "live": now.UnixMilli()}
	views = projectViews(ps, nil, rs, parked, now)
	if got := projectRowsOf(views, rs, false); len(got) != 1 || got[0].Name() != "live" {
		t.Errorf("a done project is still listed, or one that needs the user is hidden: %+v", got)
	}
	if got := projectRowsOf(views, rs, true); len(got) != 2 {
		t.Errorf("done projects not listed with the quiet rows: %+v", got)
	}
	if lines := projectTable(views, screen{}); len(lines) != 1 || !strings.Contains(lines[0], "live") {
		t.Errorf("projects table: %q", lines)
	}
	if lines, _ := (screen{now: now, view: "tree", views: views}).layout(rs, nil); strings.Contains(strings.Join(lines, "\n"), "over") {
		t.Errorf("grouped view lists a done project:\n%s", strings.Join(lines, "\n"))
	}
	lines, _ := screen{now: now, view: "projects", views: views, all: true}.layout(projectRowsOf(views, rs, true), nil)
	if got := strings.Join(lines, "\n"); !strings.Contains(got, "done") || !strings.Contains(got, "no session") {
		t.Errorf("projects view:\n%s", got)
	}
}

// The reminders tab lists every reminder, due or not, the next due first,
// with when each is due.
func TestRemindersView(t *testing.T) {
	now := time.Now()
	rs := []row{
		{Kind: "reminder", Reminder: "later", State: "reminder", Level: quiet, Move: "renew the cert", Since: now.Add(48 * time.Hour)},
		{Kind: "session", SessionID: "s", State: "idle", Level: turn, Workspace: "w", Since: now},
		{Kind: "reminder", Reminder: "due-now", State: "reminder", Level: act, Move: "delete the old folder", Since: now.Add(-time.Hour)},
	}
	got := reminderRows(rs)
	if len(got) != 2 || got[0].Reminder != "due-now" || got[1].Reminder != "later" {
		t.Fatalf("reminder rows: %+v", got)
	}
	lines, rowOf := screen{now: now, view: "reminders"}.layout(got, nil)
	out := strings.Join(lines, "\n")
	at := 0
	for _, w := range []string{"2 reminders, 1 due", "● due-now", "due · delete the old folder", "● later", now.Add(48*time.Hour).Local().Format("Mon 02/01 15:04") + " · renew the cert", "in 2d"} {
		i := strings.Index(out[at:], w)
		if i < 0 {
			t.Fatalf("%q missing or out of order in:\n%s", w, out)
		}
		at += i + len(w)
	}
	if n := len(slices.DeleteFunc(slices.Clone(rowOf), func(i int) bool { return i < 0 })); n != 2 {
		t.Errorf("%d selectable rows, want 2", n)
	}
	if lines, _ := (screen{now: now, view: "reminders"}).layout(nil, nil); !strings.Contains(strings.Join(lines, "\n"), "ws remind <when> <what>") {
		t.Errorf("no hint when empty:\n%s", strings.Join(lines, "\n"))
	}
	// d and z act on a reminder as in the other tabs.
	if a := keyAction("d", got[0]); !slices.Equal(a.quiet, []string{"done", "due-now"}) {
		t.Errorf("d: %+v", a)
	}
}

// Tab goes round the views and back, and number keys jump to one.
func TestUIViewKeys(t *testing.T) {
	m := ui{w: world{statePath: filepath.Join(t.TempDir(), "state.json")}, width: 100, height: 30, now: time.Now(), loaded: true}
	var seen []string
	for _, k := range []string{"tab", "tab", "tab", "tab", "shift+tab", "1", "4"} {
		next, _ := m.key(k)
		m = next.(ui)
		seen = append(seen, m.view)
	}
	// From Urgency, the eighth: Dev, round to Progress, Projects, Inbox,
	// back to Projects, then 1 for Progress and 4 for Accounts.
	if got := strings.Join(seen, ","); got != "dev,progress,projects,inbox,projects,progress,accounts" {
		t.Errorf("views: %s", got)
	}
	if st, _ := loadState(m.w.statePath); st.View != "accounts" {
		t.Errorf("view not saved: %+v", st)
	}
}

// A row of the inbox takes two lines; down still goes to the next row.
func TestUIInboxMoves(t *testing.T) {
	now := time.Now()
	m := ui{width: 100, height: 30, now: now, loaded: true, view: "inbox", rs: []row{
		{Kind: "github", Level: turn, State: "review", PR: "o/r#1", Since: now},
		{Kind: "github", Level: turn, State: "review", PR: "o/r#2", Since: now},
		{Kind: "github", Level: turn, State: "review", PR: "o/r#3", Since: now},
	}}
	m.render()
	for _, want := range []string{"o/r#2", "o/r#3", "o/r#3"} {
		next, _ := m.key("down")
		m = next.(ui)
		if r, _ := m.selected(); r.PR != want {
			t.Fatalf("down selected %s, want %s", r.PR, want)
		}
	}
	next, _ := m.key("up")
	if r, _ := next.(ui).selected(); r.PR != "o/r#2" {
		t.Fatalf("up selected %s", r.PR)
	}
}

// A review a session staged in the workspace is read for ws post, and is
// not offered again once it has been created on GitHub.
// The door runs what is on its list on the host and refuses the rest.
func TestDoor(t *testing.T) {
	for cmd, want := range map[string]bool{
		"":                       true,
		"--json":                 true,
		"send docs hello":        true,
		"account use work":       true,
		"account --json":         true,
		"backup --restore x":     true,
		"post dapr/dapr#1":       false,
		"account add work":       false,
		"serve":                  false,
		"phone":                  false,
		"dev":                    false,
		"__control-box":          false,
		"shell x":                false,
		"kill dev":               false,
		"send dev rm -rf":        false,
		"send -- dev edit it":    false,
		"next -b dev":            false,
		"kill -- dev":            false,
		"peek dev":               true,
		"--config /etc/passwd x": false,
	} {
		if ok, _ := doorAllows(strings.Fields(cmd)); ok != want {
			t.Errorf("doorAllows(%q) = %v, want %v", cmd, ok, want)
		}
	}
	// The dev window's door: what reads, and nothing else.
	for cmd, want := range map[string]bool{
		"":                 true,
		"-1":               true,
		"--json":           true,
		"peek dev":         true,
		"log":              true,
		"project":          true,
		"project new x y":  false,
		"project manage x": false,
		"send docs hi":     false,
		"kill docs":        false,
		"start x":          false,
		"remind 1h x":      false,
		"account use work": false,
		"done x":           false,
		"--refresh":        false,
		"--json --refresh": false,
		"--json account":   false,
		"-1 -a":            true,
		"__dev-box":        false,
		"--config /x peek": false,
	} {
		if ok, _ := devDoorAllows(strings.Fields(cmd)); ok != want {
			t.Errorf("devDoorAllows(%q) = %v, want %v", cmd, ok, want)
		}
	}

	// Through a real socket, with a stand-in for ws that says what it got.
	dir := t.TempDir()
	self := filepath.Join(dir, "fake-ws")
	if err := os.WriteFile(self, []byte("#!/bin/sh\necho \"ran: $*\"\necho 'a warning' >&2\nexit 3\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, "door.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go serveDoor(l, self, doorAllows, nil)
	// What it prints and what it warns of come back apart, as they left.
	var out, errs bytes.Buffer
	if code := throughDoor(sock, []string{"send", "docs", "two words"}, &out, &errs); code != 3 || out.String() != "ran: send docs two words\n" || errs.String() != "a warning\n" {
		t.Errorf("allowed: code %d, output %q, stderr %q", code, out.String(), errs.String())
	}
	out.Reset()
	errs.Reset()
	if code := throughDoor(sock, []string{"post", "dapr/dapr#1"}, &out, &errs); code != 2 || out.Len() != 0 || !strings.Contains(errs.String(), "not available") {
		t.Errorf("refused: code %d, output %q, stderr %q", code, out.String(), errs.String())
	}
	errs.Reset()
	if code := throughDoor(filepath.Join(dir, "none.sock"), nil, &out, &errs); code != 1 || !strings.Contains(errs.String(), "door to ws is closed") {
		t.Errorf("no door: code %d, stderr %q", code, errs.String())
	}

	for kv, want := range map[string]bool{"GH_TOKEN=x": true, "GH_TOKEN_DIAGRIDIO=x": true, "SSH_AUTH_SOCK=/x": true, "ANTHROPIC_API_KEY=x": true, "PATH=/bin": false, "HOME=/h": false} {
		if secretEnv(kv) != want {
			t.Errorf("secretEnv(%q) = %v", kv, !want)
		}
	}
}

// What the control Claude can reach from inside its sandbox.
func TestControlSandbox(t *testing.T) {
	if _, err := exec.LookPath("bwrap"); err != nil {
		t.Skip("no bwrap")
	}
	if _, err := os.Stat("/run/current-system/sw/bin/bash"); err != nil {
		t.Skip("not a NixOS system")
	}
	home := filepath.Join(t.TempDir(), "home")
	root := filepath.Join(home, "sandbox", "workspace")
	for path, s := range map[string]string{
		filepath.Join(home, ".ssh", "id"):                  "key",
		filepath.Join(home, ".config", "gh", "hosts.yml"):  "token",
		filepath.Join(home, "sandbox", ".ws", "push.json"): "keys",
		filepath.Join(root, "proj", "HANDOVER.md"):         "# task\n",
		filepath.Join(controlDir(home), "own.txt"):         "mine\n",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	args := controlSandboxArgs(config{Sandbox: true}, home, "tester", os.Getuid(), root, nil)
	// The same mounts, with a shell asking questions in Claude's place.
	args = args[:slices.Index(args, "--")]
	script := `
		say() { if eval "$2" >/dev/null 2>&1; then echo "$1=yes"; else echo "$1=no"; fi; }
		say handover 'cat "$HOME/sandbox/workspace/proj/HANDOVER.md"'
		say write_workspace 'touch "$HOME/sandbox/workspace/proj/new"'
		say own 'cat own.txt && touch made-here'
		say ssh 'ls "$HOME/.ssh"'
		say gh 'cat "$HOME/.config/gh/hosts.yml"'
		say state 'ls "$HOME/sandbox/.ws"'
		say keep 'ls /keep'
		say persist 'ls /persist'
		echo "door=$WS_DOOR"
	`
	cmd := exec.Command("bwrap", append(args, "--", "/run/current-system/sw/bin/bash", "-c", script)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Skipf("bwrap does not run here: %s: %s", err, out)
	}
	got := string(out)
	for _, want := range []string{"handover=yes", "write_workspace=no", "own=yes", "ssh=no", "gh=no", "state=no", "keep=no", "persist=no", "door=" + doorPath(home)} {
		if !strings.Contains(got, want) {
			t.Errorf("want %s in:\n%s", want, got)
		}
	}
}

// What the dev window's Claude can reach from inside its sandbox. With
// WS_TEST_DEV_DIR set to the configuration's directory, it also builds
// there, as the real one must be able to.
func TestDevSandbox(t *testing.T) {
	if _, err := exec.LookPath("bwrap"); err != nil {
		t.Skip("no bwrap")
	}
	if _, err := os.Stat("/run/current-system/sw/bin/zsh"); err != nil {
		t.Skip("not a NixOS system")
	}
	home := filepath.Join(t.TempDir(), "home")
	root := filepath.Join(home, "sandbox", "workspace")
	dir := filepath.Join(home, "config")
	for path, s := range map[string]string{
		filepath.Join(home, ".ssh", "id"):                  "key",
		filepath.Join(home, "sandbox", ".ws", "push.json"): "keys",
		filepath.Join(root, "proj", "HANDOVER.md"):         "# task\n",
		filepath.Join(dir, "flake.nix"):                    "{}\n",
		filepath.Join(home, "hoststate", "log"):            "a line\n",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	script := `
		say() { if eval "$2" >/dev/null 2>&1; then echo "$1=yes"; else echo "$1=no"; fi; }
		say edit 'cat flake.nix && touch new.nix'
		say handover 'cat "$HOME/sandbox/workspace/proj/HANDOVER.md"'
		say write_workspace 'touch "$HOME/sandbox/workspace/proj/new"'
		say ssh 'ls "$HOME/.ssh"'
		say state 'ls "$HOME/sandbox/.ws"'
		say persist 'ls /persist'
		say sudo 'sudo -n true'
		say read_host 'cat "$HOME/hoststate/log"'
		say write_host 'touch "$HOME/hoststate/new"'
		echo "sandbox=$CDGO_SANDBOX door=$WS_DOOR"
	`
	cfg := config{Sandbox: true}
	cfg.Dev.ExtraRoBinds = []string{filepath.Join(home, "hoststate"), filepath.Join(home, "not-there")}
	args := devSandboxArgs(cfg, home, "tester", os.Getuid(), root, dir, script, "/run/the-door")
	// Not a login shell here: the user's own start-up files are not the test's.
	args[slices.Index(args, "-lic")] = "-c"
	out, err := exec.Command("bwrap", args...).CombinedOutput()
	if err != nil {
		t.Skipf("bwrap does not run here: %s: %s", err, out)
	}
	for _, want := range []string{"edit=yes", "handover=yes", "write_workspace=no", "ssh=no", "state=no", "persist=no", "sudo=no", "read_host=yes", "write_host=no", "sandbox=1 door=/run/the-door"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("want %s in:\n%s", want, out)
		}
	}

	real := os.Getenv("WS_TEST_DEV_DIR")
	if real == "" {
		return
	}
	realHome, _ := os.UserHomeDir()
	if err := os.MkdirAll(sessionsFolder(realHome, real), 0o755); err != nil { // as devBox does
		t.Fatal(err)
	}
	args = devSandboxArgs(loadConfig(), realHome, os.Getenv("USER"), os.Getuid(), filepath.Join(realHome, "sandbox", "workspace"), real,
		`nix build --no-link .#nixosConfigurations.$(hostname).config.system.build.toplevel && echo built=yes; go -C pkgs/ws vet . && echo vet=yes`, "")
	out, _ = exec.Command("bwrap", args...).CombinedOutput()
	for _, want := range []string{"built=yes", "vet=yes"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("in the real directory, want %s in:\n%s", want, out)
		}
	}
}

func TestWithPRTitle(t *testing.T) {
	rs := []row{
		{Kind: "github", PR: "dapr/dapr#7", Title: "Fix actor timeouts", Workspace: "dapr-pr-7"},
		{Kind: "session", Workspace: "dapr-pr-7"},
	}
	for title, want := range map[string]string{
		"dapr/dapr#7": "Fix actor timeouts\nCI failing", // the pull request itself
		"dapr-pr-7":   "Fix actor timeouts\nCI failing", // the session reviewing it
		"other":       "CI failing",
	} {
		if got := withPRTitle(title, "CI failing", rs, ghCache{}); got != want {
			t.Errorf("%s: %q", title, got)
		}
	}
	if got := withPRTitle("dapr/dapr#7", "Review requested: Fix actor timeouts", rs, ghCache{}); strings.Count(got, "Fix actor") != 1 {
		t.Errorf("title said twice: %q", got)
	}
	// A session working on its own pull request, which is in no row: the
	// title comes from the one it named, and its step stays.
	rs = []row{{Kind: "session", Workspace: "wf-retention", Sandbox: "wf-retention", SaidPR: "dapr/dapr#9"}}
	gh := ghCache{Mine: []myPR{{PR: "dapr/dapr#9", Title: "Workflow retention"}}}
	for _, title := range []string{"wf-retention", "wf-retention (some name)"} {
		if got := withPRTitle(title, "blocked: ready to merge", rs, gh); got != "Workflow retention\nblocked: ready to merge" {
			t.Errorf("%s: %q", title, got)
		}
	}
	// A background job beside the session in the terminal is not shown there.
	if in := shown([]session{{PID: 45, Kind: "interactive"}, {PID: 68920, Kind: "bg"}}); len(in) != 1 || in[0].PID != 45 {
		t.Errorf("shown: %+v", in)
	}
}

func TestRateLimited(t *testing.T) {
	for said, want := range map[string]bool{
		"gh: You have exceeded a secondary rate limit. Please wait a few minutes": true,
		"gh: API rate limit exceeded for user ID 1":                               true,
		"gh: Could not resolve to a PullRequest":                                  false,
		"":                                                                        false,
	} {
		if rateLimited(said) != want {
			t.Errorf("rateLimited(%q) = %v", said, !want)
		}
	}
}

func TestFindStagedReview(t *testing.T) {
	ws := t.TempDir()
	dir := filepath.Join(ws, "pr4723-review")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{
		"body.md":       "Thanks. Details inline.\n",
		"02-second.md":  "pkg/b.go:7\n\nSecond.\n",
		"01-first.md":   "pkg/a b.go:12\n\nFirst,\nover two lines.\n",
		"notes.md":      "# not a comment\n",
		"03-no-body.md": "pkg/c.go:1\n",
		"04-range.md":   "pkg/d.go:10-14\n\n**Cleanup**\n\nUse the helper.\n",
		"05-bad.md":     "pkg/e.go:9-3\n\nBackwards.\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	rv, ok := findStagedReview(ws, "4723")
	if !ok || rv.Body != "Thanks. Details inline." || len(rv.Comments) != 3 {
		t.Fatalf("staged review: %v %+v", ok, rv)
	}
	// A range is its first and last line; a backwards one is left out.
	if c := rv.Comments[2]; c.Path != "pkg/d.go" || c.StartLine != 10 || c.Line != 14 || c.StartSide != "RIGHT" {
		t.Errorf("range comment: %+v", c)
	}
	if b, _ := json.Marshal(rv.Comments[0]); strings.Contains(string(b), "start_line") {
		t.Errorf("a single line sends a start line: %s", b)
	}
	if c := rv.Comments[0]; c.Path != "pkg/a b.go" || c.Line != 12 || c.Side != "RIGHT" || c.Body != "First,\nover two lines." {
		t.Errorf("first comment: %+v", c)
	}
	if _, ok := findStagedReview(ws, "99"); ok {
		t.Error("found a review staged for another pull request")
	}
	if err := os.WriteFile(filepath.Join(dir, createdMark), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok := findStagedReview(ws, "4723"); ok {
		t.Error("a review already created on GitHub is offered again")
	}
	// A copy put aside under another name is an archive: never offered,
	// whatever is in the folder named for the pull request.
	old := filepath.Join(ws, "pr4723-review-round1")
	_ = os.MkdirAll(old, 0o755)
	_ = os.WriteFile(filepath.Join(old, "01-x.md"), []byte("pkg/a.go:3\n\nAn old comment.\n"), 0o644)
	if rv, ok := findStagedReview(ws, "4723"); ok {
		t.Errorf("an archive of a posted review is offered as staged: %s", rv.Dir)
	}
	if d := reviewDirsAny(ws); len(d) != 1 || filepath.Base(d[0]) != "pr4723-review" {
		t.Errorf("the review folders of the workspace: %v", d)
	}
	// A next round written into the posted folder is said, not posted.
	if restagedUnder(ws, "4723") != "" {
		t.Error("a posted review with nothing new is taken for a new round")
	}
	later := time.Now().Add(time.Hour)
	_ = os.WriteFile(filepath.Join(dir, "09-new.md"), []byte("pkg/z.go:1\n\nRound two.\n"), 0o644)
	_ = os.Chtimes(filepath.Join(dir, "09-new.md"), later, later)
	if restagedUnder(ws, "4723") != dir {
		t.Error("a new round written into a posted folder goes unnoticed")
	}
	if _, ok := findStagedReview(ws, "4723"); ok {
		t.Error("a folder marked as posted is posted again")
	}
}

// R on a pull request hands it to ws review, which finds or starts its
// session; a row with no pull request says what R is for.
func TestReviewKey(t *testing.T) {
	if a := keyAction("R", row{Kind: "github", PR: "o/r#1"}); !slices.Equal(a.quiet, []string{"review", "o/r#1"}) {
		t.Errorf("pull request row: %+v", a)
	}
	if a := keyAction("R", row{Kind: "session", Sandbox: "r-pr-1", Workspace: "r-pr-1", ReviewOf: "o/r#1"}); !slices.Equal(a.quiet, []string{"review", "o/r#1"}) {
		t.Errorf("review row: %+v", a)
	}
	if a := keyAction("R", row{Kind: "session", Sandbox: "x", Workspace: "x"}); a.quiet != nil || a.note == "" {
		t.Errorf("plain session row: %+v", a)
	}
}

// While the filter is being typed the arrows already move in its results.
func TestUIFilterArrows(t *testing.T) {
	now := time.Now()
	m := ui{width: 100, height: 30, now: now, loaded: true, rs: []row{
		{Kind: "github", Level: turn, State: "review", PR: "o/aa#1", Since: now},
		{Kind: "github", Level: turn, State: "review", PR: "o/bb#2", Since: now},
		{Kind: "github", Level: turn, State: "review", PR: "o/aa#3", Since: now},
	}}
	m.render()
	for _, k := range []string{"/", "a", "a", "down"} {
		next, _ := m.key(k)
		m = next.(ui)
	}
	if r, _ := m.selected(); r.PR != "o/aa#3" || !m.filtering || m.filter != "aa" {
		t.Fatalf("selected %s, filtering %v, filter %q", r.PR, m.filtering, m.filter)
	}
	// Enter keeps the filter and gives the keys back to the rows.
	next, cmd := m.key("enter")
	if m = next.(ui); cmd != nil || m.filtering || m.filter != "aa" {
		t.Fatalf("enter: cmd %v, filtering %v, filter %q", cmd != nil, m.filtering, m.filter)
	}
}

// Replies a session wrote in a folder beside the clones are found, a clone's
// own Markdown is not, and a "Reply:" label is not posted with the text.
func TestFindDraftsBelowTheTop(t *testing.T) {
	ws := t.TempDir()
	for _, d := range []string{"pq/pr/replies", "clone/.git", "clone/docs"} {
		if err := os.MkdirAll(filepath.Join(ws, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	text := "## 1. First\n\nhttps://github.com/o/r/pull/7#discussion_r11\n\nReply:\n\nFair, fixed.\n\n## 2. Second\n\nhttps://github.com/o/r/pull/7#discussion_r12\n\n**Reply:**\nAgreed.\n"
	if err := os.WriteFile(filepath.Join(ws, "pq/pr/replies/r-7.md"), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "clone/docs/x.md"), []byte("https://github.com/o/r/pull/7\nnot a draft\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ds := findDrafts(ws, "o/r#7")
	if len(ds) != 2 || ds[0].Body != "Fair, fixed." || ds[0].Thread != 11 || ds[1].Body != "Agreed." {
		t.Fatalf("drafts: %+v", ds)
	}
}

// A project's session takes the pull request keys for its current wave's
// pull request, when there is exactly one.
func TestWavePR(t *testing.T) {
	views := []projectView{{Name: "p", Current: 2, Waves: []waveView{
		{Done: true, Pulls: []myPR{{PR: "o/r#1"}}},
		{Pulls: []myPR{{PR: "o/r#2"}}},
		{Pulls: []myPR{{PR: "o/r#3"}, {PR: "o/r#4"}}},
	}}}
	if got := wavePR(views, "p"); got != "o/r#2" {
		t.Errorf("current wave: %q", got)
	}
	views[0].Current = 3
	if got := wavePR(views, "p"); got != "" {
		t.Errorf("a wave with two pull requests: %q", got)
	}
	if got := wavePR(views, "other"); got != "" {
		t.Errorf("no such project: %q", got)
	}
}

// The filter takes several words, each found anywhere in a row's text or
// loosely in its name.
func TestFilterMatches(t *testing.T) {
	name, text := "wf-priority-fairness-review", "idle Three things for Cassie to fix"
	for filter, want := range map[string]bool{
		"":             true,
		"wfprio":       true, // letters in order in the name
		"WFPRIO":       true,
		"cassie":       true, // a word of the text
		"cassie wfrev": true, // every word, each its own way
		"cassie nope":  false,
		"tcf":          false, // loose matching is for names, not sentences
		"wfx":          false,
	} {
		if got := matches(filter, text, name); got != want {
			t.Errorf("matches(%q) = %v, want %v", filter, got, want)
		}
	}
}

// The projects tab filters on more than the name.
func TestUIProjectsFilter(t *testing.T) {
	now := time.Now()
	m := ui{width: 100, height: 30, now: now, loaded: true, view: "projects",
		views: []projectView{{Name: "alpha", Goal: "post quantum crypto"}, {Name: "beta-thing"}},
		rs:    []row{{Kind: "session", SessionID: "b", Level: turn, State: "idle", Workspace: "beta-thing", Project: "beta-thing", Move: "asked about Kafka", Since: now}},
	}
	for filter, want := range map[string]string{"quantum": "alpha", "kafka": "beta-thing", "btng": "beta-thing", "idle": "beta-thing"} {
		m.filter = filter
		m.render()
		if len(m.shown) != 1 || m.shown[0].Name() != want {
			t.Errorf("filter %q shows %+v, want %s", filter, m.shown, want)
		}
	}
}

// The fingerprint of a session's instructions changes when the global
// CLAUDE.md, the workspace one or a skill does, and only then.
func TestInstructionsFingerprint(t *testing.T) {
	home := t.TempDir()
	write := func(rel, text string) {
		t.Helper()
		p := filepath.Join(home, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(".claude/CLAUDE.md", "global")
	write(".claude/skills/a/SKILL.md", "skill a")
	write("template.md", "workspace")
	cfg := config{ClaudeMD: filepath.Join(home, "template.md")}
	base := instructions(cfg, home)
	if instructions(cfg, home) != base {
		t.Fatal("the fingerprint is not stable")
	}
	for rel, text := range map[string]string{".claude/CLAUDE.md": "global 2", ".claude/skills/a/SKILL.md": "skill a 2", "template.md": "workspace 2", ".claude/skills/b/SKILL.md": "new"} {
		write(rel, text)
		if next := instructions(cfg, home); next == base {
			t.Errorf("a change to %s left the fingerprint as it was", rel)
		} else {
			base = next
		}
	}
	// A program a hook runs moving in the Nix store (every build of it
	// does that) is no change to what a session is told: no session is
	// restarted for it. A different hook is.
	hooks := func(cmd string) {
		write(".claude/settings.json", `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"`+cmd+`"}]}]}}`)
	}
	hooks("/nix/store/860kd8imlshfvxm9b20m9s47zhmmsvpk-ws-0.1.0/bin/ws status --hook stop")
	with := instructions(cfg, home)
	if with == base {
		t.Error("hooks are not part of the fingerprint")
	}
	hooks("/nix/store/px3zj435ajfg93j5zgcgysd57d6ysbcm-ws-0.1.0/bin/ws status --hook stop")
	if instructions(cfg, home) != with {
		t.Error("a rebuild of the hook's program changed the fingerprint")
	}
	hooks("/nix/store/px3zj435ajfg93j5zgcgysd57d6ysbcm-ws-0.1.0/bin/ws status --hook other")
	if instructions(cfg, home) == with {
		t.Error("a different hook left the fingerprint as it was")
	}
}

// A workspace's CLAUDE.md follows the template while it is ws's own copy,
// and is left alone once someone has edited it.
func TestRefreshTemplate(t *testing.T) {
	dir := t.TempDir()
	tpl := filepath.Join(t.TempDir(), "template.md")
	md := filepath.Join(dir, "CLAUDE.md")
	read := func() string { b, _ := os.ReadFile(md); return string(b) }
	set := func(p, text string) {
		t.Helper()
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cfg := config{ClaudeMD: tpl}
	set(tpl, "v1")
	refreshTemplate(cfg, dir)
	if read() != "v1" {
		t.Fatalf("not created: %q", read())
	}
	set(tpl, "v2")
	refreshTemplate(cfg, dir)
	if read() != "v2" {
		t.Fatalf("ws's own copy not updated: %q", read())
	}
	set(md, "v2 plus the workspace's own notes")
	set(tpl, "v3")
	refreshTemplate(cfg, dir)
	if read() != "v2 plus the workspace's own notes" {
		t.Fatalf("an edited copy was overwritten: %q", read())
	}
	// A copy from before ws kept a record: taken over only when identical.
	old := t.TempDir()
	set(filepath.Join(old, "CLAUDE.md"), "an older template")
	refreshTemplate(cfg, old)
	if b, _ := os.ReadFile(filepath.Join(old, "CLAUDE.md")); string(b) != "an older template" {
		t.Fatalf("an unrecorded copy was overwritten: %q", b)
	}
}

// Only a sandbox with one idle session and nothing else going on is
// restarted for new instructions.
func TestCanReload(t *testing.T) {
	now := time.Now()
	long := now.Add(-time.Hour).UnixMilli()
	h := holder{Name: "w", Workspace: "w"}
	idle := []session{{Status: "idle", StatusUpdatedAt: long}}
	if ok, why := canReload(h, idle, false, now); !ok {
		t.Fatalf("an idle sandbox is not restarted: %s", why)
	}
	for name, c := range map[string]struct {
		h    holder
		in   []session
		busy bool
	}{
		"open in a window":  {holder{Name: "w", Workspace: "w", Attached: true}, idle, false},
		"outside workspace": {holder{Name: "control"}, idle, false},
		"working":           {h, []session{{Status: "busy", StatusUpdatedAt: long}}, false},
		"asking":            {h, []session{{Status: "waiting", StatusUpdatedAt: long}}, false},
		"background shell":  {h, []session{{Status: "shell", StatusUpdatedAt: long}}, false},
		"just finished":     {h, []session{{Status: "idle", StatusUpdatedAt: now.Add(-5 * time.Second).UnixMilli()}}, false},
		"containers":        {h, idle, true},
		"two sessions":      {h, append(idle, idle...), false},
		"no session":        {h, nil, false},
	} {
		if ok, why := canReload(c.h, c.in, c.busy, now); ok || why == "" {
			t.Errorf("%s: restarted (%v) or no reason given (%q)", name, ok, why)
		}
	}
}

// A session ws restarted keeps the time it had been waiting, so it neither
// jumps in the list nor comes back from done.
func TestReloadKeepsWaitingTime(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "w"), 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	waited := now.Add(-5 * time.Hour)
	s := session{SessionID: "s", Cwd: filepath.Join(root, "w"), Status: "idle", StatusUpdatedAt: now.Add(-10 * time.Second).UnixMilli()}
	st := state{Reloaded: map[string]reloaded{"w": {At: now.Add(-20 * time.Second).UnixMilli(), Since: waited.UnixMilli()}}}
	rs := rows(root, nil, []session{s}, nil, nil, ghCache{}, st, now)
	if len(rs) != 1 || !rs[0].Since.Equal(time.UnixMilli(waited.UnixMilli())) {
		t.Fatalf("waiting time not kept: %+v", rs)
	}
	// Once it has worked again, its own time counts.
	s.StatusUpdatedAt = now.Add(time.Hour).UnixMilli()
	if rs := rows(root, nil, []session{s}, nil, nil, ghCache{}, st, now.Add(time.Hour)); rs[0].Since.Equal(time.UnixMilli(waited.UnixMilli())) {
		t.Fatalf("a session that worked again still shows the old time: %+v", rs[0])
	}
}

// The accounts view shows each account's limits as bars, marks the live one
// and says where there is most room when it is running out.
func TestAccountsView(t *testing.T) {
	now := time.Now()
	later := now.Add(48 * time.Hour)
	accs := []account{
		{Name: "personal", Email: "me@example.com", Live: true, Usage: &usage{Fetched: now, Limits: []limit{{"week", 50, later}, {"Fable week", 84, later}}}},
		{Name: "work", Email: "w@example.com", Unsure: "login not used for a while", Usage: &usage{Fetched: now.Add(-24 * time.Hour), Limits: []limit{{"Fable week", 60, now.Add(-time.Hour)}}}},
		{Name: "new", Email: "n@example.com"},
	}
	rs := accountRowsOf(accs)
	lines, rowOf := screen{now: now, view: "accounts", accounts: accs}.layout(rs, nil)
	got := strings.Join(lines, "\n")
	at := 0
	for _, w := range []string{"● personal  live  me@example.com", "week", " 50%", "Fable week", " 84%", "● work", "  0%   has reset", "login not used for a while", "● new", "usage not read yet", "Most room for Fable week: work (0%)"} {
		i := strings.Index(got[at:], w)
		if i < 0 {
			t.Fatalf("%q missing or out of order in:\n%s", w, got)
		}
		at += i + len(w)
	}
	// 84% of twenty cells.
	if !strings.Contains(got, strings.Repeat("█", 17)+strings.Repeat("░", 3)) {
		t.Errorf("no bar for 84%%:\n%s", got)
	}
	seen := map[int]bool{}
	for _, i := range rowOf {
		if i >= 0 {
			seen[i] = true
		}
	}
	if len(seen) != 3 {
		t.Errorf("%d selectable accounts, want 3", len(seen))
	}
	// Colour by how full: yellow from 75%.
	if c, _ := (screen{now: now, view: "accounts", accounts: accs, colour: true}).layout(rs, nil); !strings.Contains(strings.Join(c, "\n"), yellow+"●") {
		t.Errorf("the live account at 84%% is not yellow")
	}
}

// Switching account takes two Enters on the same row; anything else in
// between cancels, and the live account is never switched to.
func TestUIAccountSwitch(t *testing.T) {
	now := time.Now()
	m := ui{w: world{statePath: filepath.Join(t.TempDir(), "state.json")}, width: 100, height: 30, now: now, loaded: true, view: "accounts",
		accs: []account{{Name: "personal", Live: true}, {Name: "work"}}}
	m.render()
	press := func(k string) tea.Cmd {
		next, cmd := m.key(k)
		m = next.(ui)
		return cmd
	}
	if cmd := press("enter"); cmd != nil || !strings.Contains(m.note, "already the live login") {
		t.Fatalf("enter on the live account: cmd %v, note %q", cmd != nil, m.note)
	}
	press("down")
	if cmd := press("enter"); cmd != nil || m.confirm != "work" || !strings.Contains(m.note, "Enter again") {
		t.Fatalf("first enter: cmd %v, confirm %q, note %q", cmd != nil, m.confirm, m.note)
	}
	press("up")
	press("down")
	if cmd := press("enter"); cmd != nil || m.confirm != "work" {
		t.Fatalf("enter after moving away switched at once: cmd %v, confirm %q", cmd != nil, m.confirm)
	}
	if cmd := press("enter"); cmd == nil || m.confirm != "" {
		t.Fatalf("second enter did not switch: cmd %v, confirm %q", cmd != nil, m.confirm)
	}
	if cmd := press("d"); cmd != nil || !strings.Contains(m.note, "an account") {
		t.Fatalf("d on an account: cmd %v, note %q", cmd != nil, m.note)
	}
	// 4 jumps here, and tab goes round all the views, in their order:
	// Progress, Projects, Inbox, Accounts, Reminders, Grouped, Recents,
	// Urgency, Dev.
	m.view = ""
	press("4")
	if st, _ := loadState(m.w.statePath); m.view != "accounts" || st.View != "accounts" {
		t.Fatalf("4: view %q, saved %q", m.view, st.View)
	}
	for key, want := range map[string]string{"1": "progress", "2": "projects", "3": "inbox", "5": "reminders", "6": "tree", "7": "recents", "8": "", "9": "dev"} {
		if press(key); m.view != want {
			t.Fatalf("%s: view %q, want %q", key, m.view, want)
		}
	}
	// With no dev window running the Dev view says how to start one.
	press("9")
	if page := strings.Join(m.lines, "\n"); !strings.Contains(page, "Not running. Enter starts it") {
		t.Errorf("the Dev view with nothing running:\n%s", page)
	}
	press("tab")
	if m.view != "progress" {
		t.Fatalf("tab after the last view: %q", m.view)
	}
}

func TestProgress(t *testing.T) {
	// A Wednesday.
	now := time.Date(2026, 12, 9, 15, 0, 0, 0, time.Local)
	session := func(name, level string) row {
		return row{Kind: "session", Workspace: name, Level: level}
	}
	mine := func(pr string, merged time.Time) myPR {
		p := myPR{PR: pr, Title: "the " + pr, State: "OPEN"}
		if !merged.IsZero() {
			p.State, p.MergedAt = "MERGED", merged
		}
		return p
	}
	kinds := func(evs []event) string {
		var out []string
		for _, e := range evs {
			out = append(out, e.Kind+" "+e.Name)
		}
		slices.Sort(out)
		return strings.Join(out, ", ")
	}
	j := &journaler{}
	old := mine("o/r#1", now.Add(-48*time.Hour))
	// The first look records nothing, whatever is there.
	if evs := j.observe([]row{session("a", act), session("b", working)}, ghCache{Mine: []myPR{old}}, nil, now); len(evs) != 0 {
		t.Fatalf("first look: %v", evs)
	}
	// b starts to need the user; a is answered.
	at := now.Add(time.Minute)
	if got := kinds(j.observe([]row{session("a", working), session("b", turn)}, ghCache{Mine: []myPR{old}}, nil, at)); got != "arrived b" {
		t.Errorf("after a minute: %s", got)
	}
	// a is cleared only once it has stayed away; meanwhile a row that
	// stepped out and is back was never cleared, and a snooze is not one.
	at = at.Add(time.Minute)
	a := session("a", act)
	if got := kinds(j.observe([]row{a, session("b", turn)}, ghCache{Mine: []myPR{old}}, nil, at)); got != "" {
		t.Errorf("a row back within the bounce: %s", got)
	}
	b := session("b", quiet)
	b.SnoozedUntil = at.Add(time.Hour)
	at = at.Add(5 * time.Minute)
	if got := kinds(j.observe([]row{session("a", working), b}, ghCache{Mine: []myPR{old}}, nil, at)); got != "" {
		t.Errorf("just left, and a snooze: %s", got)
	}
	at = at.Add(3 * time.Minute)
	evs := j.observe([]row{session("a", working), b}, ghCache{Mine: []myPR{old, mine("o/r#2", at), mine("o/r#3", now.Add(-72*time.Hour))}, Closed: map[string]string{"x/y#9": "MERGED", "x/y#8": "CLOSED"}},
		[]projectView{{Name: "proj", Waves: []waveView{{Done: true}, {}}}}, at)
	// #3 merged long ago and only now shows in the list: not news.
	if got := kinds(evs); got != "cleared a, merged o/r#2, merged x/y#9" {
		t.Errorf("after it stayed away: %s", got)
	}
	// A wave ticked later is one; the first sight of a project is not.
	if got := kinds(j.observe([]row{session("a", working), b}, ghCache{Mine: []myPR{old}}, []projectView{{Name: "proj", Waves: []waveView{{Done: true}, {Done: true}}}}, at.Add(time.Minute))); got != "wave proj" {
		t.Errorf("a wave: %s", got)
	}

	// A project with no wave finished when first seen: its first counts.
	j2 := &journaler{}
	none := []projectView{{Name: "fresh", Waves: []waveView{{}, {}}}}
	j2.observe(nil, ghCache{}, none, now)
	if got := kinds(j2.observe(nil, ghCache{}, []projectView{{Name: "fresh", Waves: []waveView{{Done: true}, {}}}}, now.Add(time.Minute))); got != "wave fresh" {
		t.Errorf("a project's first wave: %q", got)
	}

	// The journal on disk, and the count of it.
	path := journalPath(filepath.Join(t.TempDir(), ".ws", "state.json"))
	ev := func(day int, hour int, kind, name string) event {
		return event{At: time.Date(2026, 12, day, hour, 0, 0, 0, time.Local).UnixMilli(), Kind: kind, Name: name}
	}
	var written []event
	for _, d := range []int{1, 2, 3} { // Tuesday to Thursday of last week: 4 cleared each
		for i := range 4 {
			written = append(written, ev(d, 10+i, "cleared", "x"))
		}
		written = append(written, ev(d, 16, "merged", "o/r#1"))
	}
	written = append(written,
		ev(4, 11, "merged", "o/r#4"),                             // Friday: a merge, nothing cleared
		ev(5, 11, "cleared", "weekend"),                          // Saturday: counts for nothing
		ev(7, 9, "merged", "o/r#5"), ev(8, 9, "merged", "o/r#6"), // Monday, Tuesday
		ev(9, 9, "arrived", "n1"), ev(9, 10, "arrived", "n2"), ev(9, 11, "cleared", "c1"), ev(9, 12, "merged", "o/r#7"), ev(9, 13, "cleared", "c2"), ev(9, 14, "cleared", "c3"),
	)
	if err := appendEvents(path, written[:5]); err != nil {
		t.Fatal(err)
	}
	if err := appendEvents(path, written[5:]); err != nil {
		t.Fatal(err)
	}
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	f.WriteString("{cut short")
	f.Close()
	got := tally(loadJournal(path, time.Time{}), now)
	if got.Today != (count{Cleared: 3, Arrived: 2, Merged: 1}) {
		t.Errorf("today: %+v", got.Today)
	}
	if got.Week.Merged != 3 || got.Week.Cleared != 3 || got.LastWeek.Cleared != 13 || got.LastWeek.Merged != 4 {
		t.Errorf("week %+v, last week %+v", got.Week, got.LastWeek)
	}
	// The working days with activity before today: 4, 4, 4, 0, 0, 0.
	if got.Usual != 4 {
		t.Errorf("usual day %d, want 4", got.Usual)
	}
	// Every working day from the 1st to today had a merge; the weekend
	// between does not break it.
	if got.Streak != 7 {
		t.Errorf("streak %d, want 7", got.Streak)
	}
	if len(got.Finished) != 4 || got.Finished[0].Name != "c3" {
		t.Errorf("finished today: %+v", got.Finished)
	}
	// Today, still without a merge, does not end the streak.
	eight := time.Date(2026, 12, 9, 8, 0, 0, 0, time.Local)
	before := slices.DeleteFunc(loadJournal(path, time.Time{}), func(e event) bool { return e.At > eight.UnixMilli() })
	if early := tally(before, eight); early.Streak != 6 {
		t.Errorf("streak before today's merge: %d, want 6", early.Streak)
	}

	// As it is shown.
	s := screen{now: now, width: 120, progress: &got, views: []projectView{{Name: "proj", Waves: []waveView{{Done: true, Pulls: []myPR{{State: "MERGED"}}}, {Pulls: []myPR{{State: "OPEN"}}}}}}}
	line := s.progressLine()
	for _, want := range []string{"Today", "3 cleared", "2 arrived (+1)", "1 merged", "usual day 4", "streak 7"} {
		if !strings.Contains(line, want) {
			t.Errorf("top line lacks %q: %s", want, line)
		}
	}
	lines, rowOf := s.layout([]row{session("a", act)}, nil)
	if len(lines) < 2 || !strings.HasPrefix(lines[1], "Today") || rowOf[1] != -1 || len(lines) != len(rowOf) {
		t.Errorf("the list does not carry the line second:\n%s", strings.Join(lines, "\n"))
	}
	s.view = "progress"
	lines, _ = s.layout(nil, nil)
	page := strings.Join(lines, "\n")
	for _, want := range []string{"PROGRESS", "This week", "Last week", "LAST 14 DAYS", "PROJECTS", "wave 1/2", "1 of 2 pull requests merged", "FINISHED TODAY", "merged   o/r#7", "7 working days in a row"} {
		if !strings.Contains(page, want) {
			t.Errorf("the view lacks %q:\n%s", want, page)
		}
	}

	// What is said about it.
	if notes := doneNotes([]event{{Kind: "cleared", Name: "a"}, {Kind: "merged", Name: "o/r#7", Title: "Fix it"}}, got); len(notes) != 1 || notes[0] != "Merged: o/r#7 Fix it · 1 merged today" {
		t.Errorf("notes: %v", notes)
	}
	if n := summaryNote(got, 4); n != "Today: 3 cleared, 1 merged, 2 new. Streak 7. Still needing you: 4." {
		t.Errorf("summary: %s", n)
	}
	if summaryNote(tallies{}, 4) != "" {
		t.Error("a summary on a day with nothing")
	}
	if u, title, _ := popup("Today: 3 cleared"); u != "normal" || title != "Today" {
		t.Errorf("the summary's popup: %s %s", u, title)
	}
	six := time.Date(2026, 12, 9, 18, 0, 0, 0, time.Local)
	for name, c := range map[string]struct {
		now, sent time.Time
		want      bool
	}{
		"before the time":    {six.Add(-time.Minute), time.Time{}, false},
		"at the time":        {six, time.Time{}, true},
		"already sent today": {six.Add(time.Hour), six, false},
		"sent yesterday":     {six, six.AddDate(0, 0, -1), true},
		"a Saturday":         {six.AddDate(0, 0, 3), time.Time{}, false},
	} {
		if summaryDue("18:00", c.now, c.sent) != c.want {
			t.Errorf("summaryDue, %s: %v", name, !c.want)
		}
	}
	if summaryDue("", six, time.Time{}) {
		t.Error("a summary with no time set")
	}
}

// A sandbox ws restarted for the current instructions is never restarted
// for them again, even when it does not report having them: a restart that
// failed to record itself once restarted the same sandboxes in a loop.
func TestReloadOnlyOnceForTheSameInstructions(t *testing.T) {
	home := t.TempDir()
	t.Setenv("WS_CONFIG", filepath.Join(home, "none.json"))
	w := world{root: filepath.Join(home, "ws"), sessionsDir: filepath.Join(home, "sessions"), statePath: filepath.Join(home, "state.json")}
	want := instructions(loadConfig(), home)
	st := state{Parked: map[string]int64{}, Snoozed: map[string]int64{}, Reloaded: map[string]reloaded{"w": {At: 1, Since: 1, For: want}}}
	if err := st.save(w.statePath); err != nil {
		t.Fatal(err)
	}
	got, err := loadState(w.statePath)
	if err != nil || got.Reloaded["w"].For != want {
		t.Fatalf("the instructions a restart was for are not kept: %+v %v", got.Reloaded, err)
	}
	h := holder{Name: "w", Workspace: "w"} // reports no instructions at all
	if stale(h, want, got) {
		t.Error("restarted for these instructions already, and still counted as out of date")
	}
	if !stale(h, "other", got) || !stale(holder{Name: "x", Workspace: "x"}, want, got) {
		t.Error("new instructions, or a sandbox never restarted, not counted as out of date")
	}
	if stale(holder{Name: "w", Workspace: "w", Instructions: want}, want, state{}) || stale(holder{Name: "control"}, want, state{}) {
		t.Error("a current sandbox, or one outside the workspaces, counted as out of date")
	}
	// The lock probe: free when nothing holds it, or there is no file.
	lock := filepath.Join(home, "lock")
	if !unlocked(lock) {
		t.Error("a missing lock file counts as held")
	}
	held, err := lockFile(lock)
	if err != nil || !held {
		t.Fatalf("lockFile: %v %v", held, err)
	}
	if unlocked(lock) {
		t.Error("a held lock counts as free")
	}
}

// What ws shows for a session: what it declared, as far as that agrees with
// what ws sees of it.
func TestEffectiveStatus(t *testing.T) {
	now := time.Now()
	said := func(state string) declared {
		return declared{State: state, Line: "l", At: now.Add(-time.Minute).UnixMilli(), TurnAt: now.Add(-10 * time.Minute).UnixMilli()}
	}
	idleSince := now.Add(-time.Minute)
	for name, c := range map[string]struct {
		observed    string
		since       time.Time
		d           declared
		ok          bool
		gh          ghCache
		state, note string
	}{
		"a turn is running":           {"busy", idleSince, said("review"), true, ghCache{}, "working", ""},
		"a question is on screen":     {"waiting", idleSince, said("waiting"), true, ghCache{}, "asking", ""},
		"declared this turn":          {"idle", idleSince, said("blocked"), true, ghCache{}, "blocked", ""},
		"with a background shell":     {"idle+shell", idleSince, said("waiting"), true, ghCache{}, "waiting", ""},
		"nothing declared":            {"idle", idleSince, declared{}, false, ghCache{}, "", "finished without saying what it needs"},
		"declared in an earlier turn": {"idle", idleSince, declared{State: "review", At: 5, TurnAt: 9}, true, ghCache{}, "", "finished without saying what it needs"},
		"says working, just stopped":  {"idle", idleSince, said("working"), true, ghCache{}, "working", ""},
		"says working, long stopped":  {"idle", now.Add(-10 * time.Minute), said("working"), true, ghCache{}, "stalled", "says it is working, but is at its prompt"},
		"no session":                  {"-", idleSince, said("review"), true, ghCache{}, "", ""},
	} {
		if state, note := effective(c.observed, c.since, c.d, c.ok, c.gh, now); state != c.state || note != c.note {
			t.Errorf("%s: got %q %q, want %q %q", name, state, note, c.state, c.note)
		}
	}

	// Waiting on something GitHub shows has happened: the wait is over.
	wait := func(on string) declared {
		d := said("waiting")
		d.On, d.PR = on, "o/r#1"
		return d
	}
	after := now
	fresh := now.Add(5 * time.Minute) // read well after it said so
	for name, c := range map[string]struct {
		d    declared
		gh   ghCache
		note string
	}{
		"CI still running":                 {wait("ci"), ghCache{Mine: []myPR{{PR: "o/r#1", Checks: "PENDING"}}}, ""},
		"CI failed":                        {wait("ci"), ghCache{Fetched: fresh, Mine: []myPR{{PR: "o/r#1", Checks: "FAILURE"}}}, "its wait is over: CI failed"},
		"CI result from before it said so": {wait("ci"), ghCache{Fetched: now.Add(-30 * time.Second), Mine: []myPR{{PR: "o/r#1", Checks: "FAILURE"}}}, ""},
		"CI passed":                        {wait("ci"), ghCache{Fetched: fresh, Mine: []myPR{{PR: "O/R#1", Checks: "SUCCESS"}}}, "its wait is over: CI passed"},
		"author pushed":                    {wait("author"), ghCache{Items: []ghItem{{PR: "o/r#1", State: "re-review", Since: after}}}, "its wait is over: the author pushed or replied"},
		"author, old push":                 {wait("author"), ghCache{Items: []ghItem{{PR: "o/r#1", State: "re-review", Since: now.Add(-time.Hour)}}}, ""},
		"author, merged":                   {wait("author"), ghCache{Closed: map[string]string{"o/r#1": "MERGED"}}, "its wait is over: it merged"},
		"reviewer replied":                 {wait("reviewer"), ghCache{Items: []ghItem{{PR: "o/r#1", State: "reply", Reason: "@amy replied", Since: after}}}, "its wait is over: @amy replied"},
		"approved":                         {wait("reviewer"), ghCache{Mine: []myPR{{PR: "o/r#1", Review: "APPROVED", UpdatedAt: after}}}, "its wait is over: it was approved"},
		"another PR":                       {wait("ci"), ghCache{Mine: []myPR{{PR: "o/r#2", Checks: "FAILURE"}}}, ""},
		"on something ws cannot see":       {wait("other"), ghCache{Mine: []myPR{{PR: "o/r#1", Checks: "FAILURE"}}}, ""},
	} {
		state, note := effective("idle", idleSince, c.d, true, c.gh, now)
		want := "waiting"
		if c.note != "" {
			want = "review"
		}
		if state != want || note != c.note {
			t.Errorf("%s: got %q %q, want %q %q", name, state, note, want, c.note)
		}
	}
}

// ws status takes only the known states, wants a line for those that ask
// something of the user, and keeps what the hooks recorded.
func TestSetStatus(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	for _, bad := range [][]string{{"idle", "x", ""}, {"blocked", "", ""}, {"waiting", "CI", "someone"}} {
		if err := setStatus(dir, bad[0], bad[1], "", bad[2], "", now); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	if err := setStatus(dir, "waiting", "x", "", "ci", "not a pr", now); err == nil {
		t.Error("accepted a pull request that is none")
	}
	statusHook("prompt", dir, strings.NewReader("{}"), now.Add(-time.Second))
	if err := setStatus(dir, "waiting", "  CI on\nthe fix ", "nothing", "ci", "https://github.com/o/r/pull/7", now); err != nil {
		t.Fatal(err)
	}
	d, ok := loadDeclared(dir)
	if !ok || d.State != "waiting" || d.Line != "CI on the fix" || d.Next != "nothing" || d.On != "ci" || d.PR != "o/r#7" || d.TurnAt == 0 || !d.current() {
		t.Fatalf("status: %v %+v", ok, d)
	}
	if err := setStatus(dir, "done", "", "", "", "", now); err != nil {
		t.Errorf("done needs no line: %v", err)
	}
}

// The stop hook sends a turn back once to say where it stands, never twice,
// and never when anything is wrong with what it is given.
func TestStatusHook(t *testing.T) {
	dir := t.TempDir()
	t0 := time.Now()
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	stop := func(s int, in string) bool {
		_, back := statusHook("stop", dir, strings.NewReader(in), at(s))
		return back
	}
	statusHook("prompt", dir, strings.NewReader(`{"prompt":"go"}`), at(0))
	if !stop(10, `{"stop_hook_active":false}`) {
		t.Fatal("a turn that said nothing was let stop")
	}
	if msg, _ := statusHook("stop", t.TempDir(), strings.NewReader(""), at(1)); !strings.Contains(msg, "ws status") || !strings.Contains(msg, "blocked") {
		t.Errorf("the message does not say what to run: %q", msg)
	}
	if stop(11, `{"stop_hook_active":false}`) {
		t.Fatal("sent back twice in one turn")
	}
	// The next turn says where it stands, but not which step that leaves
	// the user: asked for that, once.
	statusHook("prompt", dir, strings.NewReader("{}"), at(20))
	if err := setStatus(dir, "review", "diff ready", "", "", "", at(25)); err != nil {
		t.Fatal(err)
	}
	if msg, back := statusHook("stop", dir, strings.NewReader("{}"), at(26)); !back || !strings.Contains(msg, "--do") || !strings.Contains(msg, "--push clone=") {
		t.Fatalf("a review with no step was let stop, or not told how: %v %q", back, msg)
	}
	if stop(27, "{}") {
		t.Fatal("asked for the step twice in one turn")
	}
	// With the step, let go at once. A new status forgets the old step.
	statusHook("prompt", dir, strings.NewReader("{}"), at(28))
	if err := setStatus(dir, "review", "diff ready", "", "", "", at(29)); err != nil {
		t.Fatal(err)
	}
	if err := setAction(dir, "read", nil); err != nil {
		t.Fatal(err)
	}
	if stop(30, "{}") {
		t.Fatal("sent back although it said where it stands and the step")
	}
	if d, _ := loadDeclared(dir); d.Do != "read" {
		t.Errorf("the step was not kept: %+v", d)
	}
	// What a step may be, and what a push must name.
	for name, c := range map[string]struct {
		do   string
		push []string
		ok   bool
	}{
		"a push":                  {"push", []string{"clone=cli,remote=fork,branch=feat-x,message=m.txt"}, true},
		"a push, step implied":    {"", []string{"clone=cli,remote=fork,branch=feat-x"}, true},
		"no step":                 {"", nil, true},
		"an unknown step":         {"deploy", nil, false},
		"ws's own step":           {"look", nil, false},
		"a push of nothing":       {"push", nil, false},
		"a clone elsewhere":       {"push", []string{"clone=../x,remote=fork,branch=b"}, false},
		"an address for a remote": {"push", []string{"clone=cli,remote=https://evil.example/x,branch=b"}, false},
		"an option for a remote":  {"push", []string{"clone=cli,remote=--exec=x,branch=b"}, false},
		"an option for a branch":  {"push", []string{"clone=cli,remote=fork,branch=--force"}, false},
		"a message elsewhere":     {"push", []string{"clone=cli,remote=fork,branch=b,message=../../etc/passwd"}, false},
		"an unknown part":         {"push", []string{"clone=cli,remote=fork,branch=b,run=rm"}, false},
		"no branch":               {"push", []string{"clone=cli,remote=fork"}, false},
	} {
		if err := setAction(t.TempDir(), c.do, c.push); (err == nil) != c.ok {
			t.Errorf("setAction, %s: %v", name, err)
		}
	}
	// A new status forgets the step of the one before.
	other := t.TempDir()
	_ = setStatus(other, "review", "x", "", "", "", at(1))
	_ = setAction(other, "post", nil)
	_ = setStatus(other, "waiting", "CI", "", "ci", "", at(2))
	if d, _ := loadDeclared(other); d.Do != "" {
		t.Errorf("a new status kept the old step: %+v", d)
	}
	// A turn nothing prompted (a background task woke it) counts from the
	// end of the one before.
	if !stop(40, "{}") {
		t.Fatal("a turn after the last stop, with nothing said, was let stop")
	}
	// Claude Code says it is already carrying on for a stop hook: let go.
	statusHook("prompt", dir, strings.NewReader("{}"), at(50))
	if stop(55, `{"stop_hook_active":true}`) {
		t.Fatal("sent back while already carrying on for a stop hook")
	}
	// Bad input, an unknown event, a directory that cannot be written.
	statusHook("prompt", dir, strings.NewReader("{}"), at(60))
	if !stop(65, "not json") {
		t.Error("bad input should count as nothing said, and send back once")
	}
	if _, back := statusHook("other", dir, strings.NewReader("{}"), at(70)); back {
		t.Error("an unknown event sent a turn back")
	}
	if _, back := statusHook("stop", "/proc/nowhere/at/all", strings.NewReader("{}"), at(80)); back {
		t.Error("sent back although it could not record having done so")
	}
}

// Rows that say where they stand are listed in the five sections, with
// their own line.
func TestStatusSections(t *testing.T) {
	now := time.Now()
	rs := []row{
		{Kind: "session", SessionID: "1", State: "idle", Eff: "blocked", Line: "cannot push", Workspace: "wf-retention", Since: now},
		{Kind: "session", SessionID: "2", State: "idle", Eff: "asking", Line: "OK to rename?", Workspace: "grants", Since: now},
		{Kind: "session", SessionID: "3", State: "idle", Eff: "review", Line: "wave 4 diff ready", Workspace: "cron", Since: now},
		{Kind: "session", SessionID: "4", State: "idle", Eff: "review", Line: "2 blocking, 1 nit", Workspace: "dapr-pr-9", ReviewOf: "dapr/dapr#9", Since: now},
		{Kind: "github", State: "review", PR: "dapr/dapr#11", Since: now},
		{Kind: "github", State: "ci-fail", PR: "dapr/cli#1", Since: now},
		{Kind: "session", SessionID: "5", State: "busy", Eff: "working", Workspace: "pubsub", Since: now},
		{Kind: "session", SessionID: "6", State: "idle", Eff: "waiting", On: "author", Line: "asked for a reword", Workspace: "docs-pr-5", Since: now},
		{Kind: "session", SessionID: "7", State: "idle", Eff: "done", Line: "merged", Workspace: "old", Since: now},
		{Kind: "session", SessionID: "8", State: "idle", Eff: "stalled", Note: "says it is working, but is at its prompt", Workspace: "stuck", Since: now},
	}
	classify(rs, state{}, now)
	var b strings.Builder
	screen{now: now}.print(&b, rs, nil)
	got := b.String()
	at := 0
	for _, w := range []string{
		"3 need you · 3 to review · 1 of your PRs · 1 working · 1 waiting on others · 1 quiet",
		"NEEDS YOU", "REVIEW", "YOUR PRS", "dapr/cli#1", "WORKING", "pubsub", "WAITING ON OTHERS", "docs-pr-5", "author · asked for a reword",
	} {
		i := strings.Index(got[at:], w)
		if i < 0 {
			t.Fatalf("%q missing or out of order in:\n%s", w, got)
		}
		at += i + len(w)
	}
	for _, w := range []string{"blocked · cannot push", "asking · OK to rename?", "stalled · says it is working", "to read · wave 4 diff ready", "to post · 2 blocking, 1 nit"} {
		if !strings.Contains(got, w) {
			t.Errorf("%q missing in:\n%s", w, got)
		}
	}
	if strings.Contains(got, "● old") {
		t.Errorf("a done session is listed without -a:\n%s", got)
	}
	// The inbox is what is for the user: not working, waiting or done.
	lines, _ := screen{now: now, view: "inbox"}.layout(rs, nil)
	in := strings.Join(lines, "\n")
	for _, hidden := range []string{"pubsub", "docs-pr-5", "● old"} {
		if strings.Contains(in, hidden) {
			t.Errorf("the inbox lists %q:\n%s", hidden, in)
		}
	}
	if !strings.Contains(in, "dapr/cli#1") || !strings.Contains(in, "cannot push") {
		t.Errorf("the inbox lacks a row for the user:\n%s", in)
	}
	// And for scripts and the control Claude.
	b.Reset()
	if err := writeJSON(&b, rs, now); err != nil {
		t.Fatal(err)
	}
	if js := b.String(); !strings.Contains(js, `"status": "waiting"`) || !strings.Contains(js, `"waiting_on": "author"`) || !strings.Contains(js, `"status_line": "cannot push"`) {
		t.Errorf("JSON lacks the status fields:\n%s", js)
	}
}

// What a session declared still speaks for it after its turn has ended, and
// stops doing so once a later turn ends without it.
func TestDeclaredOutlivesItsTurn(t *testing.T) {
	dir := t.TempDir()
	t0 := time.Now()
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	statusHook("prompt", dir, strings.NewReader(`{"session_id":"s1"}`), at(20))
	if err := setStatus(dir, "review", "diff ready", "", "", "", at(25)); err != nil {
		t.Fatal(err)
	}
	statusHook("stop", dir, strings.NewReader("{}"), at(30))
	d, _ := loadDeclared(dir)
	if !d.current() || d.Session != "s1" {
		t.Fatalf("not current after its own turn ended: %+v", d)
	}
	if state, note := effective("idle", at(30), d, true, ghCache{}, at(600)); state != "review" || note != "" {
		t.Fatalf("shown as %q %q, want review", state, note)
	}
	// A later turn, prompted or not, that says nothing: no longer current.
	statusHook("stop", dir, strings.NewReader("{}"), at(40)) // sent back
	statusHook("stop", dir, strings.NewReader("{}"), at(41)) // let go
	if d, _ := loadDeclared(dir); d.current() {
		t.Fatalf("still current after a turn that said nothing: %+v", d)
	}
	// Without the hooks nothing tells when it was said: it does not count.
	if (declared{State: "done", At: 5}).current() {
		t.Error("a status with no turn recorded counts as current")
	}
}

// A row that says where it stands keeps its project's wave and pull request
// tags, a raised one is explained by its pull requests, and a line ending
// like an old note is still read as what it is.
func TestStatusRowDetails(t *testing.T) {
	lead := row{Kind: "session", State: "idle", Eff: "waiting", On: "ci", Line: "CI on the fix", Workspace: "proj", Project: "proj", Lead: true, Raised: true, WaveN: 2, WavesTotal: 4, Level: yours}
	kid := row{Kind: "github", State: "reply", Reason: "@bob replied", PR: "o/r#10", Parent: "proj", Project: "proj", Level: yours}
	if got := plainTag(tag(lead, []row{kid})); got != "CI · CI on the fix · wave 2/4 · 1 PR" {
		t.Errorf("tag: %q", got)
	}
	if got := why(lead, []row{kid}); !strings.Contains(got, "its pull request needs you: o/r#10") {
		t.Errorf("why: %q", got)
	}
	for note, want := range map[string][3]string{
		"Needs you: x: blocked: cannot merge until CI finished": {"critical", "x", "blocked: cannot merge until CI finished"},
		"To review: y: wave 4 finished":                         {"normal", "y", "for you to review: wave 4 finished"},
	} {
		u, title, body := popup(note)
		if got := [3]string{u, title, body}; got != want {
			t.Errorf("%q: got %q, want %q", note, got, want)
		}
	}
}

// A blocked background job left by an earlier session of a workspace is not
// listed while a session runs there now: that one says where things stand.
func TestStaleJobHiddenByLiveSession(t *testing.T) {
	root := t.TempDir()
	for _, d := range []string{"w", "other"} {
		if err := os.Mkdir(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	live := session{SessionID: "new", Cwd: filepath.Join(root, "w"), Status: "idle", StatusUpdatedAt: now.UnixMilli()}
	jobs := []job{
		{ID: "old", SessionID: "old", Name: "earlier", Cwd: filepath.Join(root, "w"), State: "blocked", StartedAt: now.Add(-16 * time.Hour).UnixMilli()},
		{ID: "j2", SessionID: "j2", Name: "alone", Cwd: filepath.Join(root, "other"), State: "blocked", StartedAt: now.Add(-time.Hour).UnixMilli()},
	}
	rs := rows(root, nil, []session{live}, jobs, nil, ghCache{}, state{}, now)
	if len(rs) != 2 || slices.ContainsFunc(rs, func(r row) bool { return r.JobID == "old" }) || !slices.ContainsFunc(rs, func(r row) bool { return r.JobID == "j2" }) {
		t.Fatalf("rows: %+v", rs)
	}
}

// A session that pauses only for its own background work is working: it is
// not sent back to say so, and not called stalled while that work runs.
func TestBackgroundWorkIsWorking(t *testing.T) {
	dir := t.TempDir()
	t0 := time.Now()
	statusHook("prompt", dir, strings.NewReader("{}"), t0)
	if _, back := statusHook("stop", dir, strings.NewReader(`{"background_tasks":[{"id":"b1"}]}`), t0.Add(10*time.Second)); back {
		t.Fatal("sent back while its own background task runs")
	}
	d, _ := loadDeclared(dir)
	if d.State != "working" || !d.current() {
		t.Fatalf("not marked working: %+v", d)
	}
	later := t0.Add(time.Hour)
	if state, _ := effective("idle+shell", t0, d, true, ghCache{}, later); state != "working" {
		t.Errorf("with its background task running: %q, want working", state)
	}
	if state, _ := effective("idle", t0, d, true, ghCache{}, later); state != "stalled" {
		t.Errorf("with nothing running any more: %q, want stalled", state)
	}
	// No background work: an empty list changes nothing.
	statusHook("prompt", dir, strings.NewReader("{}"), t0.Add(20*time.Second))
	if _, back := statusHook("stop", dir, strings.NewReader(`{"background_tasks":[]}`), t0.Add(30*time.Second)); !back {
		t.Error("an empty list of background tasks let a silent turn stop")
	}
}

// The recents are every row that stands alone, newest first, by when it last
// changed or was last opened.
func TestRecents(t *testing.T) {
	now := time.Now()
	rs := []row{
		{Kind: "session", SessionID: "a", Level: turn, State: "idle", Workspace: "old-idle", Since: now.Add(-5 * time.Hour)},
		{Kind: "session", SessionID: "b", Level: working, State: "busy", Workspace: "busy", Since: now.Add(-time.Minute)},
		{Kind: "session", SessionID: "c", Level: quiet, State: "idle", Eff: "done", Workspace: "opened", Since: now.Add(-9 * time.Hour)},
		{Kind: "session", SessionID: "p", Level: turn, State: "idle", Workspace: "proj", Project: "proj", Lead: true, Since: now.Add(-2 * time.Hour)},
		{Kind: "github", Level: yours, State: "reply", PR: "o/r#1", Project: "proj", Parent: "proj", Since: now},
		{Kind: "reminder", Level: quiet, State: "reminder", Workspace: "later", Since: now.Add(time.Hour)},
	}
	got, when := recentRows(rs, map[string]int64{"opened": now.Add(-10 * time.Minute).UnixMilli()})
	var names []string
	for _, r := range got {
		names = append(names, r.Name())
	}
	if strings.Join(names, ",") != "busy,opened,proj,old-idle" || !when[1].Opened || when[0].Opened {
		t.Fatalf("recents: %v %+v", names, when)
	}
	lines, rowOf := screen{now: now, view: "recents", recent: when}.layout(got, nil)
	out := strings.Join(lines, "\n")
	if !strings.Contains(out, "you opened it") || !regexp.MustCompile(`● opened .* 10m`).MatchString(out) || len(rowOf) != len(lines) {
		t.Errorf("layout:\n%s", out)
	}
}

// After a failed read of an account's usage nothing asks again for a while,
// and an old reading of the live account is shown as unknown, not as 0%.
func TestUsageBackoffAndStale(t *testing.T) {
	home := t.TempDir()
	a := accounts{home: home}
	if err := os.MkdirAll(filepath.Join(a.dir(), "work"), 0o700); err != nil {
		t.Fatal(err)
	}
	if why, _, _ := a.failure("work"); why != "" {
		t.Fatalf("a failure recorded before any: %q", why)
	}
	if err := os.WriteFile(a.usagePath("work")+".failed", []byte("could not read the usage (usage: 429 Too Many Requests)\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if why, at, until := a.failure("work"); !strings.Contains(why, "429") || time.Since(at) > time.Minute || !until.IsZero() {
		t.Fatalf("failure: %q %v %v", why, at, until)
	}
	// Told when to come back: kept, on its own line.
	back := time.Now().Add(28 * time.Minute)
	if err := os.WriteFile(a.usagePath("work")+".failed", []byte("could not read\n"+strconv.FormatInt(back.Unix(), 10)), 0o600); err != nil {
		t.Fatal(err)
	}
	if why, _, until := a.failure("work"); why != "could not read" || until.Unix() != back.Unix() {
		t.Fatalf("failure with a time: %q %v", why, until)
	}
	now := time.Now()
	old := &usage{Fetched: now.Add(-72 * time.Hour), Limits: []limit{{"week", 21, now.Add(-48 * time.Hour)}}}
	live := account{Name: "work", Live: true, Usage: old, Unsure: "could not read the usage (usage: 429 Too Many Requests)"}
	if !live.stale(now) || (account{Name: "x", Usage: old}).stale(now) {
		t.Fatal("stale: only an old reading of the live account")
	}
	lines, _ := screen{now: now, view: "accounts", accounts: []account{live}}.layout(accountRowsOf([]account{live}), nil)
	out := strings.Join(lines, "\n")
	if !strings.Contains(out, "unknown") || strings.Contains(out, "has reset") || !strings.Contains(out, "429") {
		t.Errorf("accounts view:\n%s", out)
	}
	if line := accountLine([]account{live}, screen{}); !strings.Contains(line, "usage not read since") {
		t.Errorf("top line: %q", line)
	}
}

// What changed between two GitHub reads: what other people and CI did,
// and nothing the session did itself.
func TestDiffPulses(t *testing.T) {
	t0 := time.Now()
	mine := prPulse{URL: "u/1", Mine: true, Author: "me", Head: "a", Checks: "PENDING"}
	theirs := prPulse{URL: "u/2", Author: "amy", Head: "x", Checks: "SUCCESS"}
	old := map[string]prPulse{"o/r#1": mine, "o/r#2": theirs, "o/r#3": {URL: "u/3", Mine: true}, "o/r#4": {URL: "u/4"}}
	diff := func(now map[string]prPulse, gh ghCache) []string {
		var out []string
		for _, e := range diffPulses(old, now, gh, t0) {
			out = append(out, e.PR+" "+e.What)
		}
		return out
	}
	same := maps.Clone(old)
	if got := diff(same, ghCache{}); len(got) != 0 {
		t.Errorf("no change: %q", got)
	}
	for name, c := range map[string]struct {
		pr   string
		p    prPulse
		want string
	}{
		"CI failed":          {"o/r#1", prPulse{URL: "u/1", Mine: true, Head: "a", Checks: "FAILURE"}, "o/r#1 CI failed"},
		"CI passed":          {"o/r#1", prPulse{URL: "u/1", Mine: true, Head: "a", Checks: "SUCCESS"}, "o/r#1 CI passed"},
		"conflict":           {"o/r#1", prPulse{URL: "u/1", Mine: true, Head: "a", Checks: "PENDING", Conflict: true}, "o/r#1 it now conflicts with its base branch"},
		"changes requested":  {"o/r#1", prPulse{URL: "u/1", Mine: true, Head: "a", Checks: "PENDING", OtherAt: t0, OtherWho: "bob", OtherOn: "CHANGES_REQUESTED"}, "o/r#1 @bob requested changes"},
		"approved":           {"o/r#1", prPulse{URL: "u/1", Mine: true, Head: "a", Checks: "PENDING", OtherAt: t0, OtherWho: "bob", OtherOn: "APPROVED"}, "o/r#1 @bob approved it"},
		"a comment":          {"o/r#1", prPulse{URL: "u/1", Mine: true, Head: "a", Checks: "PENDING", OtherAt: t0, OtherWho: "bob", OtherOn: "COMMENTED"}, "o/r#1 @bob commented"},
		"author pushed":      {"o/r#2", prPulse{URL: "u/2", Author: "amy", Head: "y", Checks: "SUCCESS"}, "o/r#2 @amy pushed new commits"},
		"author replied":     {"o/r#2", prPulse{URL: "u/2", Author: "amy", Head: "x", Checks: "SUCCESS", OtherAt: t0, OtherWho: "amy", OtherOn: "COMMENTED"}, "o/r#2 @amy commented"},
		"own push, pending":  {"o/r#1", prPulse{URL: "u/1", Mine: true, Head: "b", Checks: "PENDING"}, ""},
		"their CI, not ours": {"o/r#2", prPulse{URL: "u/2", Author: "amy", Head: "x", Checks: "FAILURE"}, ""},
		"CI still failing":   {"o/r#1", prPulse{URL: "u/1", Mine: true, Head: "a", Checks: "FAILURE"}, "o/r#1 CI failed"},
	} {
		now := maps.Clone(old)
		now[c.pr] = c.p
		got := diff(now, ghCache{})
		if c.want == "" && len(got) != 0 || c.want != "" && (len(got) != 1 || got[0] != c.want) {
			t.Errorf("%s: got %q, want %q", name, got, c.want)
		}
	}
	// Still failing on the same commit is not news a second time.
	failed := maps.Clone(old)
	failed["o/r#1"] = prPulse{URL: "u/1", Mine: true, Head: "a", Checks: "FAILURE"}
	if got := diffPulses(failed, failed, ghCache{}, t0); len(got) != 0 {
		t.Errorf("the same failure twice: %+v", got)
	}
	// Gone from the open searches: merged or closed when GitHub says so.
	gone := maps.Clone(old)
	delete(gone, "o/r#3")
	delete(gone, "o/r#4")
	got := diff(gone, ghCache{Mine: []myPR{{PR: "o/r#3", State: "MERGED"}}, Closed: map[string]string{"o/r#4": "CLOSED"}})
	if strings.Join(got, ",") != "o/r#3 it merged,o/r#4 it was closed without merging" {
		t.Errorf("merged and closed: %q", got)
	}
	if got := diff(gone, ghCache{}); len(got) != 0 {
		t.Errorf("gone for no known reason: %q", got)
	}
	// A pull request new to the searches has nothing to compare with.
	more := maps.Clone(old)
	more["o/r#9"] = prPulse{URL: "u/9", Mine: true, Checks: "FAILURE"}
	if got := diff(more, ghCache{}); len(got) != 0 {
		t.Errorf("new pull request: %q", got)
	}
}

// The first read raises what is wrong already with the user's own pull
// requests, and nothing about other people's.
func TestStanding(t *testing.T) {
	now := map[string]prPulse{
		"o/r#1": {URL: "u/1", Mine: true, Checks: "FAILURE"},
		"o/r#2": {URL: "u/2", Mine: true, Checks: "SUCCESS", Conflict: true},
		"o/r#3": {URL: "u/3", Mine: true, Checks: "PENDING"},
		"o/r#4": {URL: "u/4", Checks: "FAILURE", Conflict: true}, // someone else's
	}
	var got []string
	for _, e := range standing(now, time.Now()) {
		got = append(got, e.PR+" "+e.What+" "+e.URL)
	}
	if strings.Join(got, ",") != "o/r#1 CI is failing u/1/checks,o/r#2 it conflicts with its base branch u/2" {
		t.Errorf("standing: %q", got)
	}
}

// A conflict GitHub has not worked out yet keeps its last value, so it is
// raised once, and a pull request whose end is not known yet is kept until
// it is, so a late merge is still raised.
func TestSettle(t *testing.T) {
	t0 := time.Now()
	old := map[string]prPulse{"o/r#1": {URL: "u/1", Mine: true, Conflict: true}, "o/r#2": {URL: "u/2", Mine: true}}
	// GitHub recomputing: UNKNOWN, then CONFLICTING again. No second event.
	unknown := settle(old, map[string]prPulse{"o/r#1": {URL: "u/1", Mine: true, MergeUnknown: true}, "o/r#2": old["o/r#2"]}, ghCache{}, t0)
	if !unknown["o/r#1"].Conflict {
		t.Fatalf("an unknown merge state dropped the conflict: %+v", unknown["o/r#1"])
	}
	again := settle(unknown, map[string]prPulse{"o/r#1": {URL: "u/1", Mine: true, Conflict: true}, "o/r#2": old["o/r#2"]}, ghCache{}, t0)
	if evs := diffPulses(unknown, stillOpen(again), ghCache{}, t0); len(evs) != 0 {
		t.Errorf("the same conflict raised again: %+v", evs)
	}
	// #2 leaves the searches before the list saying it merged arrives.
	gone := settle(old, map[string]prPulse{"o/r#1": old["o/r#1"]}, ghCache{}, t0)
	if p, ok := gone["o/r#2"]; !ok || p.GoneSince.IsZero() {
		t.Fatalf("a pull request of unknown end was not kept: %+v", gone)
	}
	if evs := diffPulses(old, stillOpen(gone), ghCache{}, t0); len(evs) != 0 {
		t.Errorf("an end not known yet raised something: %+v", evs)
	}
	merged := ghCache{Mine: []myPR{{PR: "o/r#2", State: "MERGED"}}}
	later := settle(gone, map[string]prPulse{"o/r#1": old["o/r#1"]}, merged, t0.Add(time.Minute))
	evs := diffPulses(gone, stillOpen(later), merged, t0.Add(time.Minute))
	if len(evs) != 1 || evs[0].What != "it merged" {
		t.Errorf("the late merge: %+v", evs)
	}
	if _, kept := later["o/r#2"]; kept {
		t.Error("kept after its end was known")
	}
	// Not kept for ever.
	if _, kept := settle(gone, map[string]prPulse{}, ghCache{}, t0.Add(25*time.Hour))["o/r#2"]; kept {
		t.Error("kept after a day")
	}
}

// What waits for a session is bounded: not older than a day, the newest
// twenty, and for a pull request that has ended only its end.
func TestTrimPending(t *testing.T) {
	now := time.Now()
	var evs []prEvent
	evs = append(evs, prEvent{PR: "o/r#1", What: "CI failed", At: now.Add(-48 * time.Hour)})
	evs = append(evs, prEvent{PR: "o/r#2", What: "CI failed", At: now})
	evs = append(evs, prEvent{PR: "o/r#2", What: "it merged", At: now})
	for i := range 30 {
		evs = append(evs, prEvent{PR: "o/r#3", What: fmt.Sprint("@x commented ", i), At: now})
	}
	got := trimPending(evs, now)
	if len(got) != pendingLimit || got[len(got)-1].What != "@x commented 29" {
		t.Fatalf("trimmed to %d: last %+v", len(got), got[len(got)-1])
	}
	short := trimPending(evs[:3], now)
	if len(short) != 1 || short[0].What != "it merged" {
		t.Errorf("old and overtaken events kept: %+v", short)
	}
}

// When a workspace's pending changes are handed to its session.
func TestWakeDecision(t *testing.T) {
	now := time.Now()
	idle := []session{{Status: "idle"}}
	for name, c := range map[string]struct {
		running    bool
		in         []session
		last       time.Time
		send, held bool
	}{
		"idle":                 {true, idle, time.Time{}, true, false},
		"working: queued":      {true, []session{{Status: "busy"}}, time.Time{}, true, false},
		"a question on screen": {true, []session{{Status: "waiting"}}, time.Time{}, false, true},
		"woken lately":         {true, idle, now.Add(-time.Minute), false, false},
		"woken a while ago":    {true, idle, now.Add(-10 * time.Minute), true, false},
		"no sandbox":           {false, nil, time.Time{}, false, false},
		"no session in it":     {true, nil, time.Time{}, false, false},
	} {
		send, held := wakeDecision(c.running, c.in, c.last, now)
		if send != c.send || held != c.held {
			t.Errorf("%s: send %v held %v, want %v %v", name, send, held, c.send, c.held)
		}
	}
	msg := wakeText([]prEvent{{PR: "o/r#1", What: "CI failed", URL: "u/1/checks"}, {PR: "o/r#1", What: "@bob requested changes", URL: "u/1"}})
	for _, w := range []string{"o/r#1: CI failed (u/1/checks)", "@bob requested changes", "Push and post nothing", "ws status"} {
		if !strings.Contains(msg, w) {
			t.Errorf("message lacks %q: %s", w, msg)
		}
	}
	if strings.Contains(msg, "\n") {
		t.Errorf("message spans lines: %q", msg)
	}
}

// A pull request belongs to the workspace that named it, else its project,
// else its own review workspace; never to one that does not exist.
func TestPROwners(t *testing.T) {
	root := t.TempDir()
	for _, d := range []string{"r-pr-5", "named"} {
		if err := os.Mkdir(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	prs := map[string]prPulse{"o/r#5": {HeadRef: "x"}, "o/r#6": {HeadRef: "y"}, "o/r#7": {}}
	got := owners(root, nil, ghCache{}, map[string]string{"o/r#6": "named", "o/r#7": "gone"}, prs, nil)
	if got["o/r#5"] != "r-pr-5" || got["o/r#6"] != "named" || got["o/r#7"] != "" {
		t.Errorf("owners: %v", got)
	}
}

// A session woken for changes shows what for until it says where it stands,
// and is flagged when it sits at its prompt long after without doing so.
func TestWokenRows(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "w"), 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	s := session{SessionID: "s", Cwd: filepath.Join(root, "w"), Status: "idle", StatusUpdatedAt: now.Add(-time.Minute).UnixMilli()}
	st := state{Woken: map[string]woken{"w": {At: now.Add(-2 * time.Minute).UnixMilli(), For: "o/r#1 CI failed"}}}
	rs := rows(root, nil, []session{s}, nil, nil, ghCache{}, st, now)
	if len(rs) != 1 || rs[0].Woken != "o/r#1 CI failed" || rs[0].Eff == "stalled" {
		t.Fatalf("just woken: %+v", rs)
	}
	st.Woken["w"] = woken{At: now.Add(-20 * time.Minute).UnixMilli(), For: "o/r#1 CI failed"}
	rs = rows(root, nil, []session{s}, nil, nil, ghCache{}, st, now)
	if rs[0].Eff != "stalled" || !strings.Contains(rs[0].Note, "woken for o/r#1 CI failed") || rs[0].Level != act {
		t.Fatalf("woken long ago, no answer: %+v", rs[0])
	}
	// It answered with a status after the wake-up: nothing to say.
	dir := filepath.Join(root, "w")
	statusHook("prompt", dir, strings.NewReader("{}"), now.Add(-19*time.Minute))
	if err := setStatus(dir, "review", "fixed the test", "", "", "", now.Add(-18*time.Minute)); err != nil {
		t.Fatal(err)
	}
	rs = rows(root, nil, []session{s}, nil, nil, ghCache{}, st, now)
	if rs[0].Woken != "" || rs[0].Eff != "review" {
		t.Fatalf("answered: %+v", rs[0])
	}
	// Woken while busy: the turn it was in ends with a status, which is not
	// the answer; the message is read in the turn after.
	busyDir := filepath.Join(root, "b")
	if err := os.Mkdir(busyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	statusHook("prompt", busyDir, strings.NewReader("{}"), now.Add(-10*time.Minute))
	if err := setStatus(busyDir, "review", "earlier work", "", "", "", now.Add(-2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	st.Woken["b"] = woken{At: now.Add(-5 * time.Minute).UnixMilli(), For: "o/r#2 CI failed"}
	b := session{SessionID: "sb", Cwd: busyDir, Status: "idle", StatusUpdatedAt: now.Add(-time.Minute).UnixMilli()}
	// (w, whose session is not in this list, is there too: stopped, with
	// what it last said.)
	rs = rows(root, nil, []session{b}, nil, nil, ghCache{}, st, now)
	if i := slices.IndexFunc(rs, func(r row) bool { return r.Workspace == "b" }); i < 0 || rs[i].Woken != "o/r#2 CI failed" {
		t.Fatalf("a status from the turn before the message cleared it: %+v", rs)
	}
	// Held behind a question.
	st.Woken["w"] = woken{At: now.Add(-20 * time.Minute).UnixMilli(), For: "x", Held: 2}
	rs = rows(root, nil, []session{s}, nil, nil, ghCache{}, st, now)
	if i := slices.IndexFunc(rs, func(r row) bool { return r.Workspace == "w" }); i < 0 || !strings.Contains(rs[i].Woken, "2 changes on its PRs wait behind its question") {
		t.Fatalf("held: %+v", rs)
	}
}

// The phone pages: the list links each row to its page, a row's page offers
// a message box and actions, and nothing happens without the token.
func TestServe(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	now := time.Now()
	writeSnapshot(snapshot{At: now, Rows: []row{
		{Kind: "session", SessionID: "a", Level: act, State: "idle", Eff: "blocked", Line: "cannot push <b>", NextStep: "git push", Workspace: "proj", Sandbox: "proj", LastText: "Done & dusted", Since: now},
		{Kind: "session", SessionID: "q", Level: act, State: "waiting", Eff: "asking", Workspace: "asks", Sandbox: "asks", Since: now},
		{Kind: "github", Level: turn, State: "review", PR: "o/r#9", URL: "https://github.com/o/r/pull/9", Title: "A title", Since: now},
		{Kind: "session", SessionID: "w", Level: working, State: "busy", Eff: "working", Workspace: "busy", Sandbox: "busy", Since: now},
	}})
	var ran [][]string
	s := &server{w: world{root: root, statePath: filepath.Join(root, "state.json")}, token: "tok", run: func(args ...string) (string, error) {
		ran = append(ran, args)
		return "screen of " + args[len(args)-1], nil
	}}
	h := s.handler()
	cookie := ""
	get := func(path string) (int, string) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("GET", path, nil)
		if cookie != "" {
			req.AddCookie(&http.Cookie{Name: phoneCookie, Value: cookie})
		}
		h.ServeHTTP(rec, req)
		if c := rec.Result().Cookies(); len(c) > 0 {
			cookie = c[0].Value
		}
		return rec.Code, rec.Body.String()
	}
	// Nothing is shown to a browser that has not opened the login link: any
	// program on the machine can reach the port, the sandboxes among them.
	for _, path := range []string{"/", "/row?k=s%3Aa", "/?v=accounts"} {
		if code, body := get(path); code != http.StatusForbidden || strings.Contains(body, "proj") {
			t.Fatalf("%s without signing in: %d\n%s", path, code, body)
		}
	}
	cookie = "wrong"
	if code, _ := get("/"); code != http.StatusForbidden {
		t.Fatalf("a wrong cookie: %d", code)
	}
	cookie = ""
	if code, _ := get("/login?t=nope"); code != http.StatusForbidden || cookie != "" {
		t.Fatalf("a wrong login link: %d, cookie %q", code, cookie)
	}
	// The home screen app's start address is the login link, and is not
	// given out before signing in.
	if code, body := get("/manifest.json"); code != http.StatusForbidden || strings.Contains(body, "tok") {
		t.Fatalf("the manifest without signing in: %d %s", code, body)
	}
	if code, _ := get("/login?t=tok"); code != http.StatusSeeOther || cookie != "tok" {
		t.Fatalf("the login link: %d, cookie %q", code, cookie)
	}
	if code, body := get("/manifest.json"); code != 200 || !strings.Contains(body, `"start_url":"/login?t=tok"`) {
		t.Fatalf("the manifest: %d %s", code, body)
	}
	// Every card of every view leads to a page that is that row's, whole.
	cardLink := regexp.MustCompile(`<a class="card[^>]*href="(/row\?k=[^"]+)"`)
	for _, v := range phoneViews {
		code, body := get("/?v=" + v[0])
		if code != 200 || !strings.Contains(body, "</html>") {
			t.Fatalf("the %s view: %d, whole: %v", v[1], code, strings.Contains(body, "</html>"))
		}
		for _, m := range cardLink.FindAllStringSubmatch(body, -1) {
			href := html.UnescapeString(m[1])
			code, page := get(href)
			if code != 200 || !strings.Contains(page, "</html>") || !strings.Contains(page, "<h1>") {
				t.Errorf("%s view: tapping %s gives %d, a whole page: %v\n%s", v[1], href, code, strings.Contains(page, "</html>"), short(page, 300))
			}
		}
		if v[0] == "inbox" && len(cardLink.FindAllString(body, -1)) < 3 {
			t.Errorf("the Inbox has no cards to tap:\n%s", body)
		}
	}
	post := func(form url.Values) (int, string) {
		req := httptest.NewRequest("POST", "/do", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code, rec.Header().Get("Location")
	}

	code, body := get("/")
	if code != 200 || !strings.Contains(body, `href="/row?k=s%3Aa"`) || !strings.Contains(body, "cannot push &lt;b&gt;") || strings.Contains(body, "● busy") {
		t.Fatalf("inbox: %d\n%s", code, body)
	}
	if _, body := get("/?v="); !strings.Contains(body, "WORKING") || !strings.Contains(body, "busy") {
		t.Errorf("urgency view lacks the working row:\n%s", body)
	}
	code, body = get("/row?k=s%3Aa")
	for _, w := range []string{"<h1>proj</h1>", "git push", "Done &amp; dusted", "screen of proj", `name="a" value="send"`, `value="done"`, `value="snooze"`} {
		if code != 200 || !strings.Contains(body, w) {
			t.Errorf("session page lacks %q (%d)", w, code)
		}
	}
	// A question on screen: keys, not a message box.
	if _, body := get("/row?k=asks"); strings.Contains(body, `value="send"`) || !strings.Contains(body, `name="key" value="Enter"`) {
		t.Errorf("a waiting session's page:\n%s", body)
	}
	if _, body := get("/row?k=" + url.QueryEscape("github:o/r#9")); !strings.Contains(body, "https://github.com/o/r/pull/9") || !strings.Contains(body, `value="review"`) {
		t.Errorf("pull request page:\n%s", body)
	}
	if code, _ := get("/row?k=nope"); code != http.StatusSeeOther {
		t.Errorf("a row that is gone: %d", code)
	}

	ran = nil
	if code, _ := post(url.Values{"a": {"send"}, "k": {"s:a"}, "text": {"hello"}}); code != http.StatusForbidden || len(ran) != 0 {
		t.Fatalf("a send without the token: %d, ran %v", code, ran)
	}
	if code, loc := post(url.Values{"token": {"tok"}, "a": {"send"}, "k": {"s:a"}, "text": {"hello\nthere"}}); code != http.StatusSeeOther || len(ran) != 1 || !slices.Equal(ran[0], []string{"send", "proj", "hello there"}) || !strings.Contains(loc, "Sent") {
		t.Fatalf("send: %d %q, ran %v", code, loc, ran)
	}
	ran = nil
	post(url.Values{"token": {"tok"}, "a": {"snooze"}, "k": {"proj"}}) // by name, as a notification's button gives it
	post(url.Values{"token": {"tok"}, "a": {"key"}, "k": {"s:q"}, "key": {"2"}})
	// A review round is handed over beside the request (it can take
	// minutes), which answers at once; the row's page says how it went.
	if _, loc := post(url.Values{"token": {"tok"}, "a": {"review"}, "k": {"github:o/r#9"}}); !strings.Contains(loc, "Handing") {
		t.Errorf("a review round did not answer at once: %q", loc)
	}
	for end := time.Now().Add(2 * time.Second); len(ran) < 3 && time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
	}
	time.Sleep(20 * time.Millisecond) // its result recorded
	if code, page := get("/row?k=" + url.QueryEscape("github:o/r#9")); !strings.Contains(page, "<dt>Review round</dt><dd>screen of ") {
		t.Errorf("the row's page (%d) does not say how the review round went:\n%s", code, page)
	}
	want := [][]string{{"snooze", "proj", "1h"}, {"__key", "asks", "2"}, {"review", "o/r#9"}}
	if !slices.EqualFunc(ran, want, slices.Equal[[]string]) {
		t.Errorf("actions ran %v, want %v", ran, want)
	}
	// Asked in the background by the page's own buttons, the result comes
	// back as data, so the page need not be loaded again.
	bg := func(form url.Values) map[string]any {
		req := httptest.NewRequest("POST", "/do", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("X-WS", "1")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		var res map[string]any
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &res) != nil {
			t.Fatalf("background action: %d %s", rec.Code, rec.Body.String())
		}
		return res
	}
	if res := bg(url.Values{"token": {"tok"}, "a": {"key"}, "k": {"s:q"}, "key": {"1"}}); res["note"] != "Pressed 1." || res["bad"] != false || res["back"] != nil {
		t.Errorf("key in the background: %v", res)
	}
	if res := bg(url.Values{"token": {"tok"}, "a": {"done"}, "k": {"s:a"}}); res["back"] == nil || !strings.HasPrefix(res["back"].(string), "/?note=") {
		t.Errorf("done in the background: %v", res)
	}
	// What the page must never do.
	ran = nil
	for _, a := range []string{"post", "kill", "stop", "start", "key"} {
		if code, _ := post(url.Values{"token": {"tok"}, "a": {a}, "k": {"s:a"}, "key": {"C-c"}}); code != http.StatusBadRequest {
			t.Errorf("action %q: %d", a, code)
		}
	}
	if len(ran) != 0 {
		t.Errorf("a refused action ran something: %v", ran)
	}
	if got := string(ansiHTML("\x1b[31m●\x1b[0m a<b \x1b[2mdim\x1b[0m")); got != `<span class="r">●</span> a&lt;b <span class="d">dim</span>` {
		t.Errorf("ansiHTML: %s", got)
	}
}

// Addresses and pull request references in what a session says are links
// on the phone, and nothing in the text can become markup.
func TestLinkify(t *testing.T) {
	const a = `<a class="b" target="_blank" rel="noopener" href="`
	for in, want := range map[string]string{
		"see https://github.com/o/r/pull/9.":      "see " + a + `https://github.com/o/r/pull/9">https://github.com/o/r/pull/9</a>.`,
		"[the PR](https://github.com/o/r/pull/9)": a + `https://github.com/o/r/pull/9">the PR</a>`,
		"fix dapr/dapr#11290 (and o/r.x#2)":       "fix " + a + `https://github.com/dapr/dapr/issues/11290">dapr/dapr#11290</a> (and ` + a + `https://github.com/o/r.x/issues/2">o/r.x#2</a>)`,
		"<script>alert(1)</script> a/b":           "&lt;script&gt;alert(1)&lt;/script&gt; a/b",
		`x" onclick="y https://e.com/"><b>`:       `x&#34; onclick=&#34;y ` + a + `https://e.com/&#34;&gt;&lt;b&gt">https://e.com/&#34;&gt;&lt;b&gt</a>;`,
		"wave 2/5 and #7 alone":                   "wave 2/5 and #7 alone",
		// A link's own text is not linked a second time.
		"[dapr/dapr#123](https://github.com/dapr/dapr/pull/123)": a + `https://github.com/dapr/dapr/pull/123">dapr/dapr#123</a>`,
		"[https://a.example](https://b.example/x)":               a + `https://b.example/x">https://a.example</a>`,
	} {
		if got := string(linked(in)); got != want {
			t.Errorf("linked(%q)\n got %s\nwant %s", in, got, want)
		}
	}
	if got := string(mdLite("**Next:** run `ws post o/r#1`")); !strings.Contains(got, "<b>Next:</b>") || !strings.Contains(got, "<code>ws post "+a) {
		t.Errorf("mdLite: %s", got)
	}
}

// What goes to the phone, and how it is addressed.
func TestPhoneNotifications(t *testing.T) {
	cfg := phoneConfig{Enable: true, IdleMinutes: 2, URL: "https://ws.example.dev"}
	for name, c := range map[string]struct {
		cfg     phoneConfig
		urgency string
		idle    time.Duration
		known   bool
		want    bool
	}{
		"urgent, at the desk": {cfg, "critical", 0, true, true},
		"normal, at the desk": {cfg, "normal", 30 * time.Second, true, false},
		"normal, away":        {cfg, "normal", 5 * time.Minute, true, true},
		"normal, no X to ask": {cfg, "normal", 0, false, true},
		"always":              {phoneConfig{Enable: true, URL: "x"}, "low", 0, true, true},
		"off":                 {phoneConfig{URL: "x"}, "critical", 0, true, false},
		"no address yet":      {phoneConfig{Enable: true}, "critical", 0, true, false},
	} {
		if got := toPhone(c.cfg, c.urgency, c.idle, c.known); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
	// A tap opens the row the note is about, or the list when it is about
	// none.
	rs := []row{
		{Kind: "session", SessionID: "s1", Workspace: "wf retention"},
		{Kind: "reminder", Reminder: "renew-cert", Move: "renew the cert"},
	}
	for name, c := range map[string][3]string{
		"a row by name":    {"wf retention", "blocked: cannot push", "/row?k=s%3As1"},
		"a reminder":       {"Reminder", "renew the cert", "/row?k=reminder%3Arenew-cert"},
		"about no row":     {"3 sandboxes have stopped", "ws resume", "/"},
		"another reminder": {"Reminder", "something else", "/"},
	} {
		if n := phoneNote(c[0], c[1], rs); n.URL != c[2] || n.Title != c[0] {
			t.Errorf("%s: %+v", name, n)
		}
	}
}

// The message encryption, against the worked example of RFC 8291
// (appendix A), and the sender's proof as a push service checks it.
func TestWebPush(t *testing.T) {
	dec := func(s string) []byte {
		b, err := b64.DecodeString(s)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	var sub pushSub
	sub.Keys.P256dh = "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4"
	sub.Keys.Auth = "BTBZMqHH6r4Tts7J_aSIgg"
	sender, err := ecdh.P256().NewPrivateKey(dec("yfWPiYE-n46HLnH0KqZOF1fJJU3MYrct3AELtAQ-oRw"))
	if err != nil {
		t.Fatal(err)
	}
	body, err := encryptPush([]byte("When I grow up, I want to be a watermelon"), sub, sender, dec("DGv6ra1nlYgDCS1FRnbzlw"))
	if err != nil {
		t.Fatal(err)
	}
	// The body of the RFC's section 5, as published.
	want := "DGv6ra1nlYgDCS1FRnbzlwAAEABBBP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27ml" +
		"mlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A_yl95bQpu6cVPT" +
		"pK4Mqgkf1CXztLVBSt2Ks3oZwbuwXPXLWyouBWLVWGNWQexSgSxsj_Qulcy4a-fN"
	if got := b64.EncodeToString(body); got != want {
		t.Errorf("encrypted body:\n got %s\nwant %s", got, want)
	}

	// The key is made once and kept, and the token verifies with it.
	statePath := filepath.Join(t.TempDir(), "state.json")
	_, priv, err := loadPush(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if _, again, _ := loadPush(statePath); again.D.Cmp(priv.D) != 0 || vapidPublic(again) != vapidPublic(priv) {
		t.Fatal("the key changed between two loads")
	}
	if pub := dec(vapidPublic(priv)); len(pub) != 65 || pub[0] != 4 {
		t.Fatalf("public key: %d bytes", len(pub))
	}
	now := time.Now()
	h, err := vapidHeader(priv, "https://web.push.apple.com/abc/def", "https://ws.example.dev", now)
	if err != nil {
		t.Fatal(err)
	}
	tok, key, ok := strings.Cut(strings.TrimPrefix(h, "vapid t="), ", k=")
	parts := strings.Split(tok, ".")
	if !ok || key != vapidPublic(priv) || len(parts) != 3 {
		t.Fatalf("header: %s", h)
	}
	var claims struct {
		Aud, Sub string
		Exp      int64
	}
	if err := json.Unmarshal(dec(parts[1]), &claims); err != nil || claims.Aud != "https://web.push.apple.com" || claims.Sub != "https://ws.example.dev" || claims.Exp <= now.Unix() || claims.Exp > now.Add(24*time.Hour).Unix() {
		t.Errorf("claims: %+v %v", claims, err)
	}
	sig, sum := dec(parts[2]), sha256.Sum256([]byte(parts[0]+"."+parts[1]))
	if len(sig) != 64 || !ecdsa.Verify(&priv.PublicKey, sum[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		t.Error("the token's signature does not verify")
	}

	// A subscription is kept once, and something that is none is refused.
	sub.Endpoint = "https://web.push.apple.com/abc"
	if added, err := subscribe(statePath, sub); err != nil || !added {
		t.Fatal(added, err)
	}
	if added, _ := subscribe(statePath, sub); added {
		t.Error("handed in again, it counted as new")
	}
	if k, _, _ := loadPush(statePath); len(k.Subs) != 1 {
		t.Errorf("%d subscriptions, want 1", len(k.Subs))
	}
	if _, err := subscribe(statePath, pushSub{Endpoint: "http://plain.example/x"}); err == nil {
		t.Error("accepted a subscription that is none")
	}
	// A file that cannot be understood is an error. It is never replaced
	// with a new key, which would cut every phone off.
	before, _ := os.ReadFile(pushPath(statePath))
	if err := os.WriteFile(pushPath(statePath), []byte("{half"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadPush(statePath); err == nil {
		t.Error("a broken file was read as a first run")
	}
	if now, _ := os.ReadFile(pushPath(statePath)); string(now) != "{half" {
		t.Errorf("a broken file was written over: %q", now)
	}
	_ = os.WriteFile(pushPath(statePath), before, 0o600)
	// A subscription the push service says is gone is dropped from the
	// file as it then stands: one handed in meanwhile is kept.
	other := sub
	other.Endpoint = "https://web.push.apple.com/new"
	_, _ = subscribe(statePath, other)
	_ = pushLocked(statePath, func(k *pushKeys, _ *ecdsa.PrivateKey) (bool, error) {
		k.Subs = slices.DeleteFunc(k.Subs, func(o pushSub) bool { return o.Endpoint == sub.Endpoint })
		return true, nil
	})
	if k, _, _ := loadPush(statePath); len(k.Subs) != 1 || k.Subs[0].Endpoint != other.Endpoint {
		t.Errorf("after dropping one: %+v", k.Subs)
	}
}

// A reply drafted to a review thread that has since been resolved on
// GitHub is no longer something to post: its workspace has nothing staged.
func TestResolvedThreadDrafts(t *testing.T) {
	root := filepath.Join(t.TempDir(), "workspace")
	dir := filepath.Join(root, "docs-pr-9")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	replies := "https://github.com/o/r/pull/9#discussion_r4565631614\nDone.\n\nhttps://github.com/o/r/pull/9#discussion_r4565631692\nAlso done.\n"
	if err := os.WriteFile(filepath.Join(dir, "replies-9.md"), []byte(replies), 0o644); err != nil {
		t.Fatal(err)
	}
	left, _ := pendingDrafts(dir, "")
	if len(left) != 2 {
		t.Fatalf("drafts: %+v", left)
	}
	// The watcher's read of GitHub says which threads are resolved.
	var res ghResult
	if err := json.Unmarshal([]byte(`{"data":{"viewer":{"login":"me"},"search":{"nodes":[{"url":"https://github.com/O/r/pull/9","number":9,"repository":{"nameWithOwner":"O/r"},
		"reviewThreads":{"nodes":[
			{"isResolved":true,"first":{"nodes":[{"fullDatabaseId":"4565631614"}]}},
			{"isResolved":false,"first":{"nodes":[{"fullDatabaseId":"4565631692"}]}}]}}]}}}`), &res); err != nil {
		t.Fatal(err)
	}
	ps := pulses(ghResult{}, res, ghResult{})
	if got := ps["O/r#9"].Resolved; len(got) != 1 || got[0] != 4565631614 {
		t.Fatalf("resolved: %v", got)
	}
	by := map[string][]int64{"o/r#9": ps["O/r#9"].Resolved}
	if open := stillWanted(left, by); len(open) != 1 || open[0].Thread != 4565631692 {
		t.Fatalf("one resolved: %+v", open)
	}
	by["o/r#9"] = []int64{4565631614, 4565631692}
	if open := stillWanted(left, by); len(open) != 0 {
		t.Fatalf("both resolved: %+v", open)
	}
	// A comment on the pull request itself has no thread: it stays.
	if open := stillWanted([]draft{{PR: "o/r#9"}}, by); len(open) != 1 {
		t.Fatal("a comment on the pull request was dropped")
	}
	// From the watcher's file: nothing is staged, and the row says why.
	if err := (prWatch{Pulses: map[string]prPulse{"O/r#9": {URL: "https://github.com/O/r/pull/9", Resolved: by["o/r#9"]}}}).save(root); err != nil {
		t.Fatal(err)
	}
	if hasStaged(dir) || !overtaken(dir) {
		t.Fatalf("staged %v, overtaken %v", hasStaged(dir), overtaken(dir))
	}
	other := filepath.Join(root, "none")
	_ = os.MkdirAll(other, 0o755)
	if overtaken(other) {
		t.Error("a workspace with no drafts counts as overtaken")
	}
}
