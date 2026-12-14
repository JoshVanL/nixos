package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A status carries the tier and the brief; a new status forgets them; what
// is not a tier, or not a file in the workspace, is refused.
func TestBriefWithStatus(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	if err := os.WriteFile(filepath.Join(dir, "brief-1.md"), []byte("## What changed\nthe docs\x1b[2J\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(outside, []byte("not for the list"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "brief-link.md")); err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][3]string{{"post", "tiny", ""}, {"post", "low", "../brief-x.md"}, {"post", "low", "/etc/brief.md"}, {"post", "low", "brief-missing.md"}, {"post", "low", "brief-link.md"}, {"post", "low", "notes.md"}, {"decide", "low", ""}, {"", "", "brief-1.md"}} {
		if err := checkBrief(dir, bad[0], bad[1], bad[2]); err == nil {
			t.Errorf("do %q risk %q brief %q was taken", bad[0], bad[1], bad[2])
		}
	}
	statusHook("prompt", dir, strings.NewReader("{}"), now)
	if err := setStatus(dir, "review", "docs fix staged", "", "", "", now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := setAction(dir, "post", nil); err != nil {
		t.Fatal(err)
	}
	// Staged with no tier or brief: sent back once, and told how.
	msg, back := statusHook("stop", dir, strings.NewReader("{}"), now.Add(2*time.Second))
	if !back || !strings.Contains(msg, "--brief") || !strings.Contains(msg, "--risk") || !strings.Contains(msg, "Look at first") {
		t.Fatalf("staged with no brief was let stop, or not told how: %v %q", back, msg)
	}
	if _, back := statusHook("stop", dir, strings.NewReader("{}"), now.Add(3*time.Second)); back {
		t.Fatal("asked for the brief twice in one turn")
	}
	if err := setBrief(dir, "low", "brief-1.md"); err != nil {
		t.Fatal(err)
	}
	d, _ := loadDeclared(dir)
	if d.Risk != "low" || d.Brief != "brief-1.md" || d.Do != "post" {
		t.Fatalf("not kept: %+v", d)
	}
	if got := readBrief(dir, d.Brief); !strings.Contains(got, "the docs") || strings.Contains(got, "\x1b") {
		t.Errorf("the brief reads %q", got)
	}
	// A link that was put in place of the brief afterwards is not followed.
	if err := os.Remove(filepath.Join(dir, "brief-1.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "brief-1.md")); err != nil {
		t.Fatal(err)
	}
	if got := readBrief(dir, "brief-1.md"); got != "" {
		t.Errorf("read through a link out of the workspace: %q", got)
	}
	var out bytes.Buffer
	printBrief(&out, dir, "")
	if !strings.Contains(out.String(), "risk: low") || strings.Contains(out.String(), "not for the list") {
		t.Errorf("printed: %q", out.String())
	}
	// A file that names a tier ws does not know has none.
	d.Risk, d.Brief = "trivial", "../../etc/passwd"
	if err := d.save(dir); err != nil {
		t.Fatal(err)
	}
	if d, _ := loadDeclared(dir); d.Risk != "" || d.Brief != "" {
		t.Errorf("an unknown tier or an outside path was read: %+v", d)
	}
	// The next status starts with neither.
	if err := setStatus(dir, "waiting", "CI", "", "ci", "", now.Add(5*time.Second)); err != nil {
		t.Fatal(err)
	}
	if d, _ := loadDeclared(dir); d.Risk != "" || d.Brief != "" {
		t.Errorf("the tier outlived its status: %+v", d)
	}
}

// With a step that stages nothing, no brief is asked for.
func TestNoBriefForADecision(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	statusHook("prompt", dir, strings.NewReader("{}"), now)
	if err := setStatus(dir, "blocked", "which name?", "", "", "", now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := setAction(dir, "decide", nil); err != nil {
		t.Fatal(err)
	}
	if msg, back := statusHook("stop", dir, strings.NewReader("{}"), now.Add(2*time.Second)); back {
		t.Fatalf("a decision was sent back: %q", msg)
	}
}

// The Inbox shows the tier, and within post lists low risk first whatever
// has waited longer; the preview shows the brief.
func TestInboxRisk(t *testing.T) {
	now := time.Now()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "quick"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "quick", "brief.md"), []byte("## What changed\nA typo in the README.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Something is staged there: without it the step would no longer be a post.
	if err := os.WriteFile(filepath.Join(root, "quick", "replies-1.md"), []byte("https://github.com/o/r/pull/1\nThanks, fixed.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rs := []row{
		{Kind: "session", Workspace: "deep", State: "idle", Level: act, Since: now.Add(-3 * time.Hour), Do: "post", Risk: "high", Line: "locking change"},
		{Kind: "session", Workspace: "plain", State: "idle", Level: act, Since: now.Add(-2 * time.Hour), Do: "post", Line: "no tier"},
		{Kind: "session", Workspace: "quick", State: "idle", Level: act, Since: now.Add(-time.Hour), Do: "post", Risk: "low", Brief: "brief.md", Line: "typo"},
		{Kind: "session", Workspace: "ask", State: "idle", Level: act, Since: now, Do: "decide", Risk: "low", Line: "a question"},
	}
	lines, _ := screen{now: now, width: 120}.inbox(rs, nil)
	page := strings.Join(lines, "\n")
	at := func(name string) int { return strings.Index(page, "  "+name+" ") }
	if !(at("quick") < at("plain") && at("plain") < at("deep")) || at("quick") < 0 {
		t.Fatalf("not low, untiered, high:\n%s", page)
	}
	if !strings.Contains(page, "low risk") || !strings.Contains(page, "high risk") {
		t.Fatalf("no tier on the lines:\n%s", page)
	}
	pv := strings.Join(preview(rs[2], rs, nil, nil, root, now, 80, 40), "\n")
	if !strings.Contains(pv, "Brief") || !strings.Contains(pv, "A typo in the README.") || !strings.Contains(pv, "low risk") {
		t.Fatalf("the preview has no brief:\n%s", pv)
	}
	t.Log("\n" + page)
}

// A session that said nothing is told of the brief with the rest, since it
// is sent back only once a turn.
func TestBriefInTheFirstAsk(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	statusHook("prompt", dir, strings.NewReader("{}"), now)
	msg, back := statusHook("stop", dir, strings.NewReader("{}"), now.Add(time.Second))
	if !back || !strings.Contains(msg, "--brief") || !strings.Contains(msg, "--risk") {
		t.Fatalf("not told of the brief: %v %q", back, msg)
	}
}

// A brief is never taken for replies to post, whatever links it holds, and
// is not shown above the questions about another pull request.
func TestBriefIsNoDraft(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	link := "https://github.com/o/r/pull/12#discussion_r99\nnot sure of this lock order\n"
	for name, text := range map[string]string{"brief-12.md": "## Look at first\n" + link, "replies-12.md": link} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ds := findDrafts(dir, "o/r#12")
	if len(ds) != 1 || !strings.HasSuffix(ds[0].File, "replies-12.md") {
		t.Fatalf("drafts: %+v", ds)
	}
	statusHook("prompt", dir, strings.NewReader("{}"), now)
	if err := setStatus(dir, "review", "replies", "", "", "o/r#12", now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := setAction(dir, "post", nil); err != nil {
		t.Fatal(err)
	}
	if err := setBrief(dir, "low", "brief-12.md"); err != nil {
		t.Fatal(err)
	}
	var same, other bytes.Buffer
	printBrief(&same, dir, "o/r#12")
	printBrief(&other, dir, "o/r#15")
	if !strings.Contains(same.String(), "risk: low") || other.Len() != 0 {
		t.Fatalf("for its own: %q, for another: %q", same.String(), other.String())
	}
}

// The tier counts for the step it was given with, and no other.
func TestTierGoesWithItsStep(t *testing.T) {
	r := row{Kind: "session", Workspace: "a", Do: "post", Risk: "low", Brief: "brief.md"}
	if risk, _ := stagedBy(r, nil, "post"); risk != "low" {
		t.Errorf("its own step: %q", risk)
	}
	for _, step := range []string{"push", "decide", "look"} {
		if risk, from := stagedBy(r, nil, step); risk != "" || from.Brief != "" {
			t.Errorf("shown for %s: %q", step, risk)
		}
	}
	dir := t.TempDir()
	d := declared{State: "blocked", Do: "decide", Risk: "low", Brief: "brief.md", At: 2, TurnAt: 1}
	if err := d.save(dir); err != nil {
		t.Fatal(err)
	}
	if got, _ := loadDeclared(dir); got.Risk != "" || got.Brief != "" {
		t.Errorf("a decision kept a tier: %+v", got)
	}
}

// A brief and a tier are added to the standing status, which keeps its
// step, what to push and next step, and counts as said in this turn.
func TestAddBrief(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	if err := addBrief(dir, "low", "brief-1.md", now); err == nil {
		t.Fatal("added to no status")
	}
	statusHook("prompt", dir, strings.NewReader("{}"), now.Add(-time.Hour))
	if err := setStatus(dir, "review", "fixes staged", "then post the replies", "", "o/r#7", now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := setAction(dir, "push", []string{"clone=repo,remote=origin,branch=fix,message=fix.commit.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "brief-1.md"), []byte("## What changed\nthis\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A new turn: what was said before it no longer stands by itself.
	statusHook("prompt", dir, strings.NewReader("{}"), now.Add(-time.Minute))
	if d, _ := loadDeclared(dir); d.current() {
		t.Fatal("the old status still counts as said in the new turn")
	}
	for _, bad := range [][2]string{{"", "brief-1.md"}, {"low", ""}, {"huge", "brief-1.md"}, {"low", "missing.md"}} {
		if err := addBrief(dir, bad[0], bad[1], now); err == nil {
			t.Errorf("taken: risk %q, brief %q", bad[0], bad[1])
		}
	}
	if err := addBrief(dir, "low", "brief-1.md", now); err != nil {
		t.Fatal(err)
	}
	d, ok := loadDeclared(dir)
	if !ok || !d.current() || d.State != "review" || d.Line != "fixes staged" || d.Next != "then post the replies" || d.PR != "o/r#7" || d.Do != "push" || len(d.Push) != 1 || d.Push[0].Branch != "fix" || d.Risk != "low" || d.Brief != "brief-1.md" {
		t.Fatalf("after adding: %+v", d)
	}
	// Nothing staged: nothing for a brief to describe.
	if err := setStatus(dir, "waiting", "on CI", "", "ci", "", now); err != nil {
		t.Fatal(err)
	}
	if err := addBrief(dir, "low", "brief-1.md", now); err == nil {
		t.Fatal("added to a status with nothing staged")
	}
}
