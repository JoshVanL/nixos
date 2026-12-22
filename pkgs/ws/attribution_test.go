package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Nothing that names Claude as an author or links to a session goes out:
// the trailers Claude Code adds, in any case, and a session's address.
func TestAttributed(t *testing.T) {
	for _, text := range []string{
		"fix the thing\n\nCo-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>\n",
		"fix\n\nco-authored-by: Claude <claude@example.com>",
		"fix\n\nClaude-Session: https://claude.ai/code/session_01ABC\nSigned-off-by: A B <a@b.c>",
		"see https://claude.ai/code/session_01ABC for how",
		"a chat: https://claude.ai/chat/1234",
		"Generated with [Claude Code](https://claude.com/claude-code)",
		"thanks\n\n🤖 Generated with Claude Code",
		"Co-authored-by: someone <noreply@anthropic.com>",
	} {
		if attributed(text) == "" {
			t.Errorf("not caught: %q", text)
		}
	}
	for _, text := range []string{
		"fix the thing\n\nSigned-off-by: A B <a@b.c>\nCo-authored-by: C D <c@d.e>",
		"the claude module: set includeCoAuthoredBy to false",
		"modules/dev/claude/CLAUDE.md: say how a pull request is labelled",
		"Thanks, renamed in both enums.",
		"",
	} {
		if line := attributed(text); line != "" {
			t.Errorf("caught %q in %q", line, text)
		}
	}
	err := attributionIn("commit 1a2b3c4", "x\nClaude-Session: https://claude.ai/code/session_1")
	if ae := (attributionErr{}); !errors.As(err, &ae) || !strings.Contains(err.Error(), "commit 1a2b3c4") {
		t.Errorf("the refusal: %v", err)
	}
}

// A session is refused when it stages one, at the moment it says so.
func TestStagedAttribution(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sandbox", "workspace", "fix")
	_ = os.MkdirAll(filepath.Join(dir, "pr7-review"), 0o755)
	write := func(name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	specs := []pushSpec{{Clone: "r", Remote: "fork", Branch: "b", Message: "fix.commit.txt"}}
	write("fix.commit.txt", "pkg: fix\n\nthe reason\n")
	write("replies-r-7.md", "https://github.com/o/r/pull/7#discussion_r11\nrenamed\n")
	write("pr7-review/body.md", "Looks good.\n")
	if err := stagedAttribution(dir, "push", specs); err != nil {
		t.Fatalf("clean: %v", err)
	}
	for name, text := range map[string]string{
		"fix.commit.txt":     "pkg: fix\n\nCo-Authored-By: Claude <noreply@anthropic.com>\n",
		"replies-r-7.md":     "https://github.com/o/r/pull/7#discussion_r11\nrenamed, see https://claude.ai/code/session_1\n",
		"pr7-review/body.md": "Looks good.\n\nGenerated with Claude Code\n",
	} {
		was, _ := os.ReadFile(filepath.Join(dir, name))
		write(name, text)
		stagedIn.forget(dir)
		if err := stagedAttribution(dir, "push", specs); err == nil {
			t.Errorf("%s: not refused", name)
		}
		if err := stagedAttribution(dir, "read", specs); err != nil {
			t.Errorf("%s: refused for a step that sends nothing out: %v", name, err)
		}
		write(name, string(was))
	}
	// A pull request's text is refused as it is read.
	write("pr-fix.md", "# fix the thing\n\nWhy.\n\nClaude-Session: https://claude.ai/code/session_1\n")
	if _, _, err := prText(dir, "pr-fix.md"); err == nil {
		t.Error("a pull request with a session link is read")
	}
	if err := (stagedReview{Body: "ok", Comments: []stagedComment{{Path: "a.go", Line: 3, Body: "nit\n\nCo-authored-by: Claude <x@anthropic.com>"}}}).create("o/r", "7"); err == nil {
		t.Error("a review comment with the trailer is created")
	}
}

// ws push refuses a commit message, and a commit already made in the
// user's name, that carries it; a commit of someone else's that a merge
// brings along is theirs.
func TestPushRefusesAttribution(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	cfg := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(cfg, []byte("[user]\n\tname = Josh\n\temail = j@example.com\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", cfg)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	base := t.TempDir()
	git := func(dir string, args ...string) {
		t.Helper()
		if out, err := exec.Command("git", append([]string{"-C", dir, "-c", "init.defaultBranch=main"}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s", args, out)
		}
	}
	fork := filepath.Join(base, "fork.git")
	git(base, "init", "-q", "--bare", fork)
	ws := filepath.Join(base, "workspace", "proj")
	clone := filepath.Join(ws, "cli")
	_ = os.MkdirAll(ws, 0o755)
	git(base, "clone", "-q", fork, clone)
	git(clone, "remote", "add", "fork", fork)
	commit := func(msg string, as ...string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(clone, "a.txt"), []byte(msg), 0o644); err != nil {
			t.Fatal(err)
		}
		git(clone, "add", ".")
		git(clone, append(as, "commit", "-q", "-m", msg)...)
	}
	commit("first")
	git(clone, "push", "-q", "fork", "HEAD:main")
	github := pushURL
	pushURL = regexp.MustCompile(`^` + regexp.QuoteMeta(base) + `/[\w.-]+$`)
	defer func() { pushURL = github }()
	spec := pushSpec{Clone: "cli", Remote: "fork", Branch: "main", Message: "fix.commit.txt"}
	check := func() error {
		t.Helper()
		w, err := spec.check(ws)
		w.cleanup()
		return err
	}
	msg := filepath.Join(ws, "fix.commit.txt")
	_ = os.WriteFile(msg, []byte("cli: fix\n\nCo-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>\n"), 0o644)
	_ = os.WriteFile(filepath.Join(clone, "a.txt"), []byte("changed\n"), 0o644)
	if ae := (attributionErr{}); !errors.As(check(), &ae) {
		t.Fatalf("a message with the trailer: %v", check())
	}
	_ = os.WriteFile(msg, []byte("cli: fix\n\nWhy.\n"), 0o644)
	if err := check(); err != nil {
		t.Fatalf("a clean message: %v", err)
	}
	// Someone else's commit, as a merge brings it along.
	commit("theirs\n\nClaude-Session: https://claude.ai/code/session_1", "-c", "user.email=other@example.com", "-c", "user.name=Other")
	_ = os.WriteFile(filepath.Join(clone, "a.txt"), []byte("changed\n"), 0o644)
	if err := check(); err != nil {
		t.Fatalf("another's commit is refused: %v", err)
	}
	// One committed in the user's name.
	commit("mine\n\nClaude-Session: https://claude.ai/code/session_1")
	_ = os.WriteFile(filepath.Join(clone, "a.txt"), []byte("changed\n"), 0o644)
	err := check()
	if ae := (attributionErr{}); !errors.As(err, &ae) || !strings.Contains(err.Error(), "commit ") {
		t.Fatalf("a commit in the user's name with a session link: %v", err)
	}
}
