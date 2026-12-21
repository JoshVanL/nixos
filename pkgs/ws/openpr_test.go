package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// A push may name a pull request to open: read strictly, as a push is.
func TestParsePushPR(t *testing.T) {
	p, err := parsePush("clone=dapr,remote=fork,branch=fix-x,pr=pr-fix.md,into=o/r,base=release-1.2")
	if err != nil || p.PR != "pr-fix.md" || p.Into != "o/r" || p.Base != "release-1.2" {
		t.Fatalf("%+v %v", p, err)
	}
	if p, err := parsePush("clone=dapr,remote=fork,branch=fix-x"); err != nil || p.PR != "" {
		t.Fatalf("a plain push: %+v %v", p, err)
	}
	for _, bad := range []string{
		"clone=d,remote=f,branch=b,pr=x.md",                  // nowhere to open it
		"clone=d,remote=f,branch=b,into=o/r",                 // nothing to open
		"clone=d,remote=f,branch=b,base=main",                // a base alone
		"clone=d,remote=f,branch=b,pr=../x.md,into=o/r",      // outside the workspace
		"clone=d,remote=f,branch=b,pr=/etc/passwd,into=o/r",  // outside the workspace
		"clone=d,remote=f,branch=b,pr=x.md,into=r",           // not owner/repo
		"clone=d,remote=f,branch=b,pr=x.md,into=o/r/x",       // not owner/repo
		"clone=d,remote=f,branch=b,pr=x.md,into=-o/r",        // read as a flag
		"clone=d,remote=f,branch=b,pr=x.md,into=o/r,base=-x", // read as a flag
		"clone=d,remote=f,branch=b,pr=x.md,into=o/r,base=a:b",
	} {
		if _, err := parsePush(bad); err == nil {
			t.Errorf("%s was taken", bad)
		}
	}
}

func TestOpenPR(t *testing.T) {
	ws := t.TempDir()
	write := func(name, s string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(ws, name), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("pr.md", "# Fix the flaky test\n\nWhat was wrong, and why.\n\n- one\n")
	write("empty.md", "# A title\n")
	write("untitled.md", "\n\n## Summary\n\ntext\n")
	if title, body, err := prText(ws, "pr.md"); err != nil || title != "Fix the flaky test" || !strings.HasSuffix(body, "- one") {
		t.Fatalf("%q %q %v", title, body, err)
	}
	outside := filepath.Join(t.TempDir(), "secret")
	_ = os.WriteFile(outside, []byte("# t\n\nbody\n"), 0o644)
	_ = os.Symlink(outside, filepath.Join(ws, "link.md"))
	for _, bad := range []string{"empty.md", "untitled.md", "gone.md", "link.md"} {
		if _, _, err := prText(ws, bad); err == nil {
			t.Errorf("%s was read as a pull request", bad)
		}
	}
	// From a fork it is owner:branch; within one repository, the branch.
	if owner, head := prHead("git@github.com:Me/r.git", "fix-x", "o/r"); owner != "me" || head != "me:fix-x" {
		t.Errorf("from a fork: %q %q", owner, head)
	}
	if _, head := prHead("https://github.com/o/r", "fix-x", "O/R"); head != "fix-x" {
		t.Errorf("within one repository: %q", head)
	}

	real := ghPull
	defer func() { ghPull = real }()
	spec := pushSpec{Clone: "dapr", Remote: "fork", Branch: "fix-x", PR: "pr.md", Into: "o/r", Base: "release-1.2"}
	url := "git@github.com:me/r.git"
	run := func(sp pushSpec, open, answer string, fail error) (calls [][]string, note string, left bool, said string, body string) {
		ghPull = func(args ...string) (string, error) {
			calls = append(calls, args)
			if args[1] == "list" {
				return open, nil
			}
			for i, a := range args {
				if a == "--body-file" {
					b, _ := os.ReadFile(args[i+1])
					body = string(b)
				}
			}
			return "Creating pull request for me:fix-x into release-1.2 in o/r\n\nhttps://github.com/o/r/pull/12", fail
		}
		var out bytes.Buffer
		var how int
		note, how = sp.openPR(ws, url, func(id, prompt string, cs ...choice) string { return answer }, &out)
		left = how == prFailed || how == prDeclined
		return calls, note, left, out.String(), body
	}
	// Yes: opened, into the repository and branch named, with the file's text.
	calls, note, left, said, body := run(spec, "", "y", nil)
	if len(calls) != 2 || left || !strings.Contains(note, "https://github.com/o/r/pull/12") || !strings.Contains(said, "Fix the flaky test") || !strings.Contains(said, "release-1.2") {
		t.Fatalf("on yes: %v, %q, left %v\n%s", calls, note, left, said)
	}
	if got := strings.Join(calls[1][:8], " "); got != "pr create --repo o/r --head me:fix-x --title Fix the flaky test" || calls[1][len(calls[1])-1] != "release-1.2" || !strings.HasPrefix(body, "What was wrong") {
		t.Errorf("what was run: %v, body %q", calls[1], body)
	}
	if strings.Contains(body, "Fix the flaky test") {
		t.Error("the title is in the description too")
	}
	// No: nothing opened, and it is left.
	if calls, note, left, _, _ := run(spec, "", "n", nil); len(calls) != 1 || note != "" || !left {
		t.Errorf("on no: %v, %q, left %v", calls, note, left)
	}
	// One open already: not opened again, and its link told.
	if calls, note, left, said, _ := run(spec, "https://github.com/o/r/pull/9", "y", nil); len(calls) != 1 || !strings.Contains(note, "pull/9") || left || !strings.Contains(said, "open already") {
		t.Errorf("with one open: %v, %q, left %v", calls, note, left)
	}
	// GitHub refuses: said, and left.
	if _, note, left, said, _ := run(spec, "", "y", errors.New("exit 1")); note != "" || !left || !strings.Contains(said, "could not be opened") {
		t.Errorf("on a refusal: %q, left %v, %s", note, left, said)
	}
	// A file that is no pull request: GitHub is not asked.
	bad := spec
	bad.PR = "empty.md"
	if calls, _, left, _, _ := run(bad, "", "y", nil); len(calls) != 0 || !left {
		t.Errorf("with no description: %v, left %v", calls, left)
	}
	// The yes is to this title, text and target: another has another name.
	if askID("openpr", "a") == askID("openpr", "b") {
		t.Error("answers are not told apart")
	}
}

// ws push opens the pull request a push names once its branch is there,
// also when there was nothing left to push; not when the push is refused.
func TestPushThenOpenPR(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	for k, v := range map[string]string{"GIT_CONFIG_GLOBAL": "/dev/null", "GIT_CONFIG_NOSYSTEM": "1",
		"GIT_AUTHOR_NAME": "Josh", "GIT_AUTHOR_EMAIL": "j@example.com", "GIT_COMMITTER_NAME": "Josh", "GIT_COMMITTER_EMAIL": "j@example.com"} {
		t.Setenv(k, v)
	}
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
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	git(base, "clone", "-q", fork, clone)
	git(clone, "remote", "add", "fork", fork)
	_ = os.WriteFile(filepath.Join(clone, "a.txt"), []byte("one\n"), 0o644)
	git(clone, "add", ".")
	git(clone, "commit", "-q", "-m", "first")
	git(clone, "push", "-q", "fork", "HEAD:main")
	git(clone, "checkout", "-q", "-b", "fix-x")
	_ = os.WriteFile(filepath.Join(clone, "a.txt"), []byte("one\ntwo\n"), 0o644)
	git(clone, "commit", "-q", "-am", "second")
	_ = os.WriteFile(filepath.Join(ws, "pr.md"), []byte("# Fix x\n\nWhy.\n"), 0o644)
	github := pushURL
	pushURL = regexp.MustCompile(`^` + regexp.QuoteMeta(base) + `/[\w.-]+$`)
	defer func() { pushURL = github }()
	real := ghPull
	defer func() { ghPull = real }()
	created := 0
	ghPull = func(args ...string) (string, error) {
		if args[1] == "create" {
			created++
			return "https://github.com/o/r/pull/3", nil
		}
		return "", nil
	}
	specs := []pushSpec{{Clone: "cli", Remote: "fork", Branch: "fix-x", PR: "pr.md", Into: "o/r"}}
	// The push refused: no pull request offered.
	var out bytes.Buffer
	pushed, _, _, _ := pushWorkspaceAll(ws, specs, strings.NewReader("n\ny\n"), &out, nil, "")
	if created != 0 || len(pushed) != 0 || strings.Contains(out.String(), "A pull request to open") {
		t.Fatalf("after a refused push: %d opened, %v\n%s", created, pushed, out.String())
	}
	// Pushed, then opened: one line for its session, with both.
	out.Reset()
	pushed, left, _, err := pushWorkspaceAll(ws, specs, strings.NewReader("y\ny\n"), &out, nil, "")
	if err != nil || created != 1 || left != 0 || len(pushed) != 1 || !strings.Contains(pushed[0], "as commit") || !strings.Contains(pushed[0], "pull/3") {
		t.Fatalf("push and open: %v, %d opened, left %d, %v\n%s", err, created, left, pushed, out.String())
	}
	// The branch is there already (as when the pull request was the only
	// thing left): it is offered all the same, and refusing it leaves it.
	out.Reset()
	pushed, left, _, err = pushWorkspaceAll(ws, specs, strings.NewReader("n\n"), &out, nil, "")
	if created != 1 || left != 1 || err != nil || len(pushed) != 0 || !strings.Contains(out.String(), "Nothing to push") {
		t.Fatalf("refused with nothing to push: %d opened, left %d, %v, %v\n%s", created, left, err, pushed, out.String())
	}
	out.Reset()
	pushed, left, _, err = pushWorkspaceAll(ws, specs, strings.NewReader("y\n"), &out, nil, "")
	if err != nil || created != 2 || left != 0 || len(pushed) != 1 || !strings.Contains(pushed[0], "is open now") {
		t.Fatalf("opened with nothing to push: %v, %d opened, left %d, %v\n%s", err, created, left, pushed, out.String())
	}
}

// A pull request that cannot be opened as written stops the push before
// it; one declined after a push is no failed push, and its session is
// told it is still to open; untracked files do not hide the question.
func TestPushPROutcomes(t *testing.T) {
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
	fork := filepath.Join(base, "fork.git")
	git(base, "init", "-q", "--bare", fork)
	ws := filepath.Join(base, "workspace", "proj")
	clone := filepath.Join(ws, "cli")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	git(base, "clone", "-q", fork, clone)
	git(clone, "remote", "add", "fork", fork)
	_ = os.WriteFile(filepath.Join(clone, "a.txt"), []byte("one\n"), 0o644)
	git(clone, "add", ".")
	git(clone, "commit", "-q", "-m", "first")
	git(clone, "checkout", "-q", "-b", "fix-x")
	github := pushURL
	pushURL = regexp.MustCompile(`^` + regexp.QuoteMeta(base) + `/[\w.-]+$`)
	defer func() { pushURL = github }()
	real := ghPull
	defer func() { ghPull = real }()
	created := 0
	ghPull = func(args ...string) (string, error) {
		if args[1] == "create" {
			created++
			return "https://github.com/o/r/pull/3", nil
		}
		return "", nil
	}
	specs := []pushSpec{{Clone: "cli", Remote: "fork", Branch: "fix-x", PR: "pr.md", Into: "o/r"}}
	// No title in the file: said before anything is pushed.
	_ = os.WriteFile(filepath.Join(ws, "pr.md"), []byte("## Summary\n\ntext\n"), 0o644)
	var out bytes.Buffer
	pushed, _, _, err := pushWorkspaceAll(ws, specs, strings.NewReader("y\ny\n"), &out, nil, "")
	if err == nil || len(pushed) != 0 || !strings.Contains(out.String(), "cannot be opened as written") {
		t.Fatalf("a bad file: %v %v\n%s", err, pushed, out.String())
	}
	if got, _ := exec.Command("git", "-C", fork, "rev-parse", "--verify", "-q", "refs/heads/fix-x").Output(); len(got) != 0 {
		t.Fatal("pushed for a pull request that cannot be opened")
	}
	// Pushed, the pull request declined: a good push, and its session told.
	_ = os.WriteFile(filepath.Join(ws, "pr.md"), []byte("# Fix x\n\nWhy.\n"), 0o644)
	out.Reset()
	pushed, left, _, err := pushWorkspaceAll(ws, specs, strings.NewReader("y\nn\n"), &out, nil, "")
	if err != nil || created != 0 || left != 1 || len(pushed) != 1 || !strings.Contains(pushed[0], "not open yet") {
		t.Fatalf("pushed, not opened: %v, left %d, %v\n%s", err, left, pushed, out.String())
	}
	// A stray new file in the clone: the pull request is offered all the same.
	_ = os.WriteFile(filepath.Join(clone, "scratch.log"), []byte("x\n"), 0o644)
	out.Reset()
	pushed, _, _, _ = pushWorkspaceAll(ws, specs, strings.NewReader("y\n"), &out, nil, "")
	if created != 1 || len(pushed) != 1 || !strings.Contains(pushed[0], "is open now") {
		t.Fatalf("with an untracked file: %d opened, %v\n%s", created, pushed, out.String())
	}
}
