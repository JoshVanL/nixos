package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestAlive(t *testing.T) {
	const own = "pid:[1]"
	nsStart := map[string]int64{"pid:[2]": 3000} // oldest process started at 3000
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
		"sandbox, open":    {session{StartedAt: 3500, PidDomain: "linux::pid:[2]"}, true},
		"sandbox, closed":  {session{StartedAt: 3500, PidDomain: "linux::pid:[3]"}, false},
		// A closed sandbox's session, whose namespace ID a newer sandbox got.
		"sandbox, id reused": {session{StartedAt: 1500, PidDomain: "linux::pid:[2]"}, false},
	} {
		if got := alive(tc.s, own, nsStart, procStart); got != tc.want {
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
		// NEEDS YOU NOW, longest waiting first.
		{Level: act, State: "blocked", Workspace: "/elsewhere", Session: "bg"},
		{Level: act, State: "review", PR: "dapr/dapr#1"},
		{Level: act, State: "blocked", Workspace: "/dismissed", Session: "new"},
		{Level: act, State: "idle", Workspace: "cold-ws"},
		{Level: act, State: "waiting", Workspace: "waiting-ws", Session: "ask"},
		{Level: turn, State: "reply", PR: "dapr/dapr#2"},
		{Level: turn, State: "idle+shell", Workspace: "shell-ws"},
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
		{"idle", 61 * time.Minute, act},
		{"idle+shell", 61 * time.Minute, act},
		{"review", 23 * time.Hour, turn},
		{"reply", 25 * time.Hour, act},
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

	// Going cold: once, when a row moves from YOUR TURN to NEEDS YOU NOW.
	now := time.Now()
	r := row{SessionID: "x", Workspace: "five", Since: now.Add(-61 * time.Minute)}
	r.Level = act
	if notes := w.cold([]row{r}, now); len(notes) != 0 {
		t.Errorf("first look: got %q", notes)
	}
	r.Level = turn
	w.cold([]row{r}, now)
	r.Level = act
	if notes := w.cold([]row{r}, now); len(notes) != 1 || notes[0] != "Going cold: five has waited 1h" {
		t.Errorf("got %q", notes)
	}
	if notes := w.cold([]row{r}, now); len(notes) != 0 {
		t.Errorf("repeat: got %q", notes)
	}

	day := time.Date(2026, 12, 5, 14, 2, 0, 0, time.UTC)
	if got := bar(map[string]int{}, day); got != "Saturday 2026/12/05 14:02" {
		t.Errorf("got %q", got)
	}
	if got := bar(map[string]int{act: 2, turn: 3, working: 4}, day); got != "2 need you, 3 your turn | Saturday 2026/12/05 14:02" {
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
	for _, want := range []string{"1 need you now · 1 your turn · 1 quiet", "NEEDS YOU NOW", "YOUR TURN", "ws1-2", "12m"} {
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
		p.Commits.Nodes = make([]struct {
			Commit struct {
				CommittedDate     time.Time `json:"committedDate"`
				StatusCheckRollup *struct {
					State string `json:"state"`
				} `json:"statusCheckRollup"`
			} `json:"commit"`
		}, 1)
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

	// Quiet while recent, stalled after 3 days, needs you after 7.
	for _, c := range []struct {
		d            time.Duration
		state, level string
	}{
		{2 * 24 * time.Hour, "-", quiet},
		{4 * 24 * time.Hour, "stalled", turn},
		{8 * 24 * time.Hour, "stalled", act},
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
	if len(rs) != 3 || rs[0].Workspace != "proj" || rs[0].Level != act || !rs[0].Raised || rs[1].Parent != "proj" || rs[1].PR != "dapr/dapr#10" || rs[2].Parent != "" {
		t.Fatalf("grouping: %+v", rs)
	}
	// It waits as long as the pull request that raised it.
	if !rs[0].since().Equal(reply.Since) {
		t.Errorf("raised row waits since %v, want %v", rs[0].since(), reply.Since)
	}
	// Someone else's pull request on a branch of the same name stays out.
	others := at(time.Hour, []ghItem{{PR: "dapr/dapr#77", HeadRef: "feat/x", State: "review", Since: base}}, nil)
	if len(others) != 2 || others[0].Parent != "" || others[1].Parent != "" || others[0].Project+others[1].Project != "proj" {
		t.Errorf("another author's pull request was grouped: %+v", others)
	}
	if lines := projectTable(projectViews(loadProjects(root), mine, rs, base.Add(time.Hour)), screen{}); len(lines) != 1 ||
		!strings.Contains(lines[0], "wave 2 of 2") || !strings.Contains(lines[0], "1 pull request needs you") {
		t.Errorf("projects block: %q", lines)
	}
	if c := counts(rs); c[act] != 1 || c[turn] != 1 {
		t.Errorf("counts: %v", c)
	}
	var b strings.Builder
	screen{now: base.Add(time.Hour)}.print(&b, rs, nil)
	lines := strings.Split(b.String(), "\n")
	i := slices.IndexFunc(lines, func(l string) bool { return strings.HasSuffix(l, " proj") })
	if !strings.HasPrefix(lines[0], "1 need you now · 1 your turn") || i < 0 || !strings.HasPrefix(lines[i+1], "└  reply") {
		t.Errorf("screen:\n%s", b.String())
	}

	// A running session keeps its own state.
	busy := session{SessionID: "s", Cwd: dir, Status: "busy", StatusUpdatedAt: base.UnixMilli()}
	if rs := at(8*24*time.Hour, nil, []session{busy}); rs[0].State != "busy" || rs[0].Project != "proj" {
		t.Errorf("busy: %+v", rs)
	}

	// Every wave ticked and nothing open: finished.
	mine[0].State = "MERGED"
	setProject("# Retention\n\n## Waves\n- [x] 1. Core: dapr/dapr#11\n- [x] 2. More\n")
	if rs := at(time.Hour, nil, nil); rs[0].State != "finished" || rs[0].Level != turn {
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
