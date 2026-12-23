package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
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
	openView := ""
	run := func(sp pushSpec, open, answer string, fail error) (calls [][]string, note string, left bool, said string, body string) {
		ghPull = func(args ...string) (string, error) {
			calls = append(calls, args)
			if args[1] == "list" {
				return open, nil
			}
			if args[1] == "view" {
				return openView, nil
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
	if len(calls) != 3 || left || !strings.Contains(note, "https://github.com/o/r/pull/12") || !strings.Contains(said, "Fix the flaky test") || !strings.Contains(said, "release-1.2") {
		t.Fatalf("on yes: %v, %q, left %v\n%s", calls, note, left, said)
	}
	if got := strings.Join(calls[2][:8], " "); got != "pr create --repo o/r --head me:fix-x --title Fix the flaky test" || calls[2][len(calls[2])-1] != "release-1.2" || !strings.HasPrefix(body, "What was wrong") {
		t.Errorf("what was run: %v, body %q", calls[2], body)
	}
	if strings.Contains(body, "Fix the flaky test") {
		t.Error("the title is in the description too")
	}
	// No: nothing opened, and it is left.
	if calls, note, left, _, _ := run(spec, "", "n", nil); len(calls) != 2 || note != "" || !left {
		t.Errorf("on no: %v, %q, left %v", calls, note, left)
	}
	// One open already, with the text its file has (as GitHub gives it,
	// with its own line ends): not opened again, its link told, and
	// nothing asked.
	title, text, _, _ := prRead(ws, "pr.md")
	view, _ := json.Marshal(map[string]any{"title": title, "body": strings.ReplaceAll(text, "\n", "\r\n") + "\r\n", "labels": []string{}})
	openView = string(view)
	if calls, note, left, said, _ := run(spec, "https://github.com/o/r/pull/9", "y", nil); len(calls) != 2 || !strings.Contains(note, "pull/9") || left || !strings.Contains(said, "open already") || strings.Contains(said, "differ") || strings.Contains(said, "could not be read") {
		t.Errorf("with one open: %v, %q, left %v\n%s", calls, note, left, said)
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

// A pull request's file may name its labels, on the line after the title:
// they are shown before the yes, added once it is open, and are no part
// of the description. One that is open already gets those it lacks.
func TestPRLabels(t *testing.T) {
	ws := t.TempDir()
	write := func(name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(ws, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("pr.md", "# Fix the thing\nlabels: backport release-1.2, Backport release-1.1 ,backport release-1.2\n\nWhy it was wrong.\n")
	title, body, labels, err := prRead(ws, "pr.md")
	if err != nil || title != "Fix the thing" || body != "Why it was wrong." || len(labels) != 2 || labels[0] != "backport release-1.2" || labels[1] != "Backport release-1.1" {
		t.Fatalf("read: %q %q %v %v", title, body, labels, err)
	}
	write("plain.md", "# Fix the thing\n\nWhy.\n\nlabels: not this, it is in the text\n")
	if _, body, labels, err := prRead(ws, "plain.md"); err != nil || len(labels) != 0 || !strings.Contains(body, "labels: not this") {
		t.Errorf("a line further down is text: %q %v %v", body, labels, err)
	}
	// A description may itself begin with the word: it follows a blank line.
	write("text.md", "# metrics: add tenant label\n\nLabels: tenant and namespace are added to every series.\n")
	if _, body, labels, err := prRead(ws, "text.md"); err != nil || len(labels) != 0 || !strings.HasPrefix(body, "Labels: tenant") {
		t.Errorf("a description that begins with Labels: %q %v %v", body, labels, err)
	}
	write("only.md", "# Fix the thing\nlabels: a\n")
	if _, _, _, err := prRead(ws, "only.md"); err == nil {
		t.Error("labels and no description is read")
	}
	write("many.md", "# Fix\nlabels: a,b,c,d,e,f,g,h,i,j,k\n\nWhy.\n")
	if _, _, _, err := prRead(ws, "many.md"); err == nil {
		t.Error("eleven labels are read")
	}

	real := ghPull
	defer func() { ghPull = real }()
	spec := pushSpec{Clone: "r", Remote: "fork", Branch: "fix-x", PR: "pr.md", Into: "o/r"}
	lastHow := 0
	run := func(open, has, answer string, noLabel string) (calls [][]string, note, said, body string) {
		ghPull = func(args ...string) (string, error) {
			calls = append(calls, args)
			switch args[1] {
			case "list":
				return open, nil
			case "view":
				return has, nil
			case "edit":
				if args[len(args)-1] == noLabel {
					return "'" + noLabel + "' not found", errors.New("exit 1")
				}
				for i, a := range args {
					if a == "--body-file" {
						b, _ := os.ReadFile(args[i+1])
						body = string(b)
					}
				}
				return "", nil
			}
			for i, a := range args {
				if a == "--body-file" {
					b, _ := os.ReadFile(args[i+1])
					body = string(b)
				}
			}
			return "https://github.com/o/r/pull/12", nil
		}
		var out bytes.Buffer
		note, lastHow = spec.openPR(ws, "git@github.com:me/r.git", func(id, prompt string, cs ...choice) string { return answer }, &out)
		return calls, note, out.String(), body
	}
	edits := func(calls [][]string) (out []string) {
		for _, c := range calls {
			if c[1] == "edit" {
				out = append(out, strings.Join(c[2:], " "))
			}
		}
		return out
	}
	// Opened: shown before the yes, added after, not in the description.
	calls, note, said, body := run("", "", "y", "")
	if got := edits(calls); len(got) != 2 || got[0] != "https://github.com/o/r/pull/12 --add-label backport release-1.2" || !strings.Contains(said, "Labels") || !strings.Contains(said, "Labelled") || !strings.Contains(note, "labelled backport release-1.2") || strings.Contains(body, "labels:") {
		t.Errorf("on yes: %v\nnote %q\nbody %q\n%s", got, note, body, said)
	}
	// Not opened: none added.
	if calls, _, _, _ := run("", "", "n", ""); len(edits(calls)) != 0 {
		t.Errorf("on no: %v", edits(calls))
	}
	// One the repository lacks leaves the other, and is said.
	if calls, note, said, _ := run("", "", "y", "Backport release-1.1"); len(edits(calls)) != 2 || !strings.Contains(said, "Not labelled") || !strings.Contains(note, "could not be added") {
		t.Errorf("a label that is not there: %v, %q\n%s", edits(calls), note, said)
	}
	// Open already, with the same text and one of the two labels: the
	// other is added on a yes, and nothing else is asked.
	view := func(title, body string, labels ...string) string {
		type l struct {
			Name string `json:"name"`
		}
		v := struct {
			Title  string `json:"title"`
			Body   string `json:"body"`
			Labels []l    `json:"labels"`
		}{Title: title, Body: body}
		for _, n := range labels {
			v.Labels = append(v.Labels, l{n})
		}
		b, _ := json.Marshal(v)
		return string(b)
	}
	calls, note, said, _ = run("https://github.com/o/r/pull/9", view("Fix the thing", "Why it was wrong.\r\n", "backport release-1.2"), "y", "")
	if got := edits(calls); len(got) != 1 || got[0] != "https://github.com/o/r/pull/9 --add-label Backport release-1.1" || !strings.Contains(note, "pull/9") || strings.Contains(said, "differ") {
		t.Errorf("open already: %v, %q\n%s", got, note, said)
	}
	if calls, _, _, _ := run("https://github.com/o/r/pull/9", view("Fix the thing", "Why it was wrong.", "backport release-1.2"), "n", ""); len(edits(calls)) != 0 {
		t.Errorf("open already, on no: %v", edits(calls))
	}
	// With them all: nothing asked, nothing added.
	if calls, _, said, _ := run("https://github.com/o/r/pull/9", view("Fix the thing", "Why it was wrong.", "Backport release-1.1", "backport release-1.2"), "y", ""); len(edits(calls)) != 0 || strings.Contains(said, "lacks") {
		t.Errorf("open already with them all: %v\n%s", edits(calls), said)
	}
	// Open already with another description (the first commit's message,
	// say): shown, and replaced with the file's on a yes; kept on a no.
	old := view("fix: a commit subject", "the commit's message", "Backport release-1.1", "backport release-1.2")
	calls, note, said, body = run("https://github.com/o/r/pull/9", old, "y", "")
	got := edits(calls)
	if len(got) != 1 || !strings.HasPrefix(got[0], "https://github.com/o/r/pull/9 --title Fix the thing --body-file ") || body != "Why it was wrong.\n" || !strings.Contains(said, "differ") || !strings.Contains(said, "Replaced") || !strings.Contains(note, "are now as in pr.md") {
		t.Errorf("another description, on yes: %v, body %q, note %q\n%s", got, body, note, said)
	}
	// What is there now is shown too: a yes writes over it.
	if !strings.Contains(said, "On GitHub now") || !strings.Contains(said, "the commit's message") {
		t.Errorf("what it writes over is not shown:\n%s", said)
	}
	// A no leaves the question open (from the phone it is also what no
	// answer reads as); keeping it is an answer of its own.
	if calls, note, _, _ := run("https://github.com/o/r/pull/9", old, "n", ""); len(edits(calls)) != 0 || !strings.Contains(note, "were not replaced") || lastHow != prKept {
		t.Errorf("another description, on no: %v, %q, %d", edits(calls), note, lastHow)
	}
	if calls, note, _, _ := run("https://github.com/o/r/pull/9", old, "k", ""); len(edits(calls)) != 0 || !strings.Contains(note, "keeps its title and description") || lastHow != prAlready {
		t.Errorf("another description, kept: %v, %q, %d", edits(calls), note, lastHow)
	}
	// It cannot be read: nothing is changed, and it is not taken as in
	// line with its file.
	if calls, _, said, _ := run("https://github.com/o/r/pull/9", "not json", "y", ""); len(edits(calls)) != 0 || !strings.Contains(said, "could not be read") || lastHow != prFailed {
		t.Errorf("unreadable: %v, %d\n%s", edits(calls), lastHow, said)
	}
}

// A session does not hand the user labels to add: ws adds them.
func TestLabelsNotByHand(t *testing.T) {
	dir := t.TempDir()
	for _, next := range []string{
		"Once the PR is open: add the labels backport release-1.19 and backport release-1.18",
		"after the push, add label backport release-1.2 to #12",
	} {
		if err := checkStep(dir, "review", "push", "fix staged", next, false); err == nil || !strings.Contains(err.Error(), "labels:") {
			t.Errorf("%q: %v", next, err)
		}
	}
	for _, next := range []string{"P on its row", "post the replies; the labels are named in pr-fix.md", "", "push; ws will add the backport labels", "read brief-metrics.md: adding labels to the histogram changes its cardinality"} {
		if err := checkStep(dir, "review", "push", "fix staged", next, false); err != nil {
			t.Errorf("%q refused: %v", next, err)
		}
	}
}

// A session does not hand the user a gh command for what ws carries out.
func TestGhNotByHand(t *testing.T) {
	for text, want := range map[string]bool{
		"read pr-x.md, then replace the description: cd ~/x && tail -n +3 pr-x.md | gh pr edit 11354 -R o/r --body-file -": true,
		"gh pr comment 12 -R o/r --body 'done'": true,
		"gh pr create --fill":                   true,
		"P on its row":                          false,
		"gh run rerun 123 --failed":             false,
		"the gh pr checks output is in ci.txt":  false,
	} {
		if got := ghByHand.MatchString(text); got != want {
			t.Errorf("%q: %v", text, got)
		}
	}
	now := time.Now()
	root := t.TempDir()
	rs := []row{{Kind: "session", Workspace: "fix", Sandbox: "fix", State: "idle", Eff: "review", Declared: "review", Do: "read", Line: "green; its description is the old commit message", NextStep: "read pr-x.md, then: gh pr edit 5 -R o/r --body-file pr-x.md", DeclaredAt: now, Since: now}}
	rs[0].Cause = causeOf(rs[0], root)
	classify(rs, state{}, now)
	f, ok := faultOf(rs, rs[0], root, state{}, now)
	if !ok || !strings.Contains(f.Why, "gh command") || !strings.Contains(auditText(f), "pr=<file>") {
		t.Errorf("a gh command by hand: %+v, %v", f, ok)
	}
}
