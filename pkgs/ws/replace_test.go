package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// A bot's backport branch holds an empty placeholder commit, which the
// resolved cherry-pick replaces: the one push ws forces, and only when
// nothing of substance leaves the branch.
func TestPushReplacesAPlaceholder(t *testing.T) {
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
		if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	origin := filepath.Join(base, "origin.git")
	git(base, "init", "-q", "--bare", origin)
	ws := filepath.Join(base, "workspace", "proj")
	clone := filepath.Join(ws, "cli")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	git(base, "clone", "-q", origin, clone)
	write(filepath.Join(clone, "a.txt"), "one\n")
	git(clone, "add", ".")
	git(clone, "commit", "-q", "-m", "first")
	git(clone, "push", "-q", "origin", "HEAD:main", "HEAD:release-1.2")
	// The change on main, which is to be backported.
	write(filepath.Join(clone, "a.txt"), "one\nfixed\n")
	git(clone, "commit", "-q", "-am", "the fix")
	git(clone, "push", "-q", "origin", "HEAD:main")
	fix := git(clone, "rev-parse", "HEAD")
	// The bot's branch: the release branch and an empty commit.
	bot := filepath.Join(base, "bot")
	git(base, "clone", "-q", "--branch", "release-1.2", origin, bot)
	git(bot, "commit", "-q", "--allow-empty", "-m", "chore: placeholder for backport #7 to release-1.2")
	branch := "backport-7-to-release-1.2"
	git(bot, "push", "-q", "origin", "HEAD:"+branch)
	placeholder := git(bot, "rev-parse", "HEAD")

	github := pushURL
	pushURL = regexp.MustCompile(`^` + regexp.QuoteMeta(base) + `/[\w.-]+$`)
	defer func() { pushURL = github }()
	push := func(answers string, spec pushSpec, sc *script) (string, []string) {
		t.Helper()
		pushRan = nil
		var out bytes.Buffer
		pushed, _ := pushWorkspace(ws, []pushSpec{spec}, strings.NewReader(answers), &out, sc)
		return out.String(), pushed
	}
	tip := func(b string) string { return git(origin, "rev-parse", "refs/heads/"+b) }

	// The session did as the bot's description says: reset to the release
	// branch, and the cherry-pick on it.
	git(clone, "fetch", "-q", "origin")
	git(clone, "checkout", "-q", "-B", branch, "origin/release-1.2")
	git(clone, "cherry-pick", "-x", fix)
	picked := git(clone, "rev-parse", "HEAD")
	spec := pushSpec{Clone: "cli", Remote: "origin", Branch: branch}

	// Shown as a forced push, with the commit that leaves; a no pushes nothing.
	said, pushed := push("n\n", spec, nil)
	if len(pushed) != 0 || !strings.Contains(said, "forced push") || !strings.Contains(said, "placeholder for backport #7") || tip(branch) != placeholder {
		t.Fatalf("on no: %v\n%s", pushed, said)
	}
	// Not from the phone.
	if said, pushed := push("", spec, &script{mark: "m", answers: map[string]string{}}); len(pushed) != 0 || !strings.Contains(said, "at the terminal") || tip(branch) != placeholder {
		t.Errorf("from the phone: %v\n%s", pushed, said)
	}
	// A yes replaces it, over the commit that was shown and no other.
	said, pushed = push("y\n", spec, nil)
	if len(pushed) != 1 || tip(branch) != picked {
		t.Fatalf("on yes: %v, the branch is at %s, want %s\n%s", pushed, tip(branch), picked, said)
	}
	lease := false
	for _, args := range pushRan {
		lease = lease || strings.Contains(strings.Join(args, " "), "--force-with-lease=refs/heads/"+branch+":"+placeholder)
	}
	if !lease {
		t.Errorf("pushed without a lease on the placeholder: %v", pushRan)
	}

	// The cherry-pick pushed on top of the placeholder, as was done by
	// mistake: put right by the same cherry-pick on the release branch.
	git(bot, "cherry-pick", fix)
	git(bot, "push", "-q", "--force", "origin", "HEAD:"+branch)
	onTop := git(bot, "rev-parse", "HEAD")
	if said, pushed := push("y\n", spec, nil); len(pushed) != 1 || tip(branch) != picked || !strings.Contains(said, "the fix") {
		t.Errorf("over a placeholder and the same change: %v, at %s (was %s)\n%s", pushed, tip(branch), onTop, said)
	}

	// A commit there whose change the clone does not carry: never replaced.
	write(filepath.Join(bot, "theirs.txt"), "someone else\n")
	git(bot, "add", ".")
	git(bot, "commit", "-q", "-m", "theirs")
	git(bot, "push", "-q", "--force", "origin", "HEAD:"+branch)
	theirs := tip(branch)
	if said, pushed := push("y\n", spec, nil); len(pushed) != 0 || tip(branch) != theirs || !strings.Contains(said, "theirs") || !strings.Contains(said, "no commit of the clone makes the same") {
		t.Errorf("over someone's work: %v\n%s", pushed, said)
	}
	// One that differs from the clone's only in white space is not the
	// same change: never replaced.
	git(bot, "reset", "-q", "--hard", "origin/release-1.2")
	git(bot, "commit", "-q", "--allow-empty", "-m", "placeholder again")
	write(filepath.Join(bot, "a.txt"), "one\n  fixed\n")
	git(bot, "commit", "-q", "-am", "the fix, indented")
	git(bot, "push", "-q", "--force", "origin", "HEAD:"+branch)
	spaced := tip(branch)
	if said, pushed := push("y\n", spec, nil); len(pushed) != 0 || tip(branch) != spaced || !strings.Contains(said, "the fix, indented") {
		t.Errorf("over a change that differs in white space: %v\n%s", pushed, said)
	}
	// Any other branch: never, whatever is on it.
	git(bot, "checkout", "-q", "-B", "feat-x", "origin/release-1.2")
	git(bot, "commit", "-q", "--allow-empty", "-m", "empty")
	git(bot, "push", "-q", "origin", "HEAD:feat-x")
	other := spec
	other.Branch = "feat-x"
	if said, pushed := push("y\n", other, nil); len(pushed) != 0 || !strings.Contains(said, "never forces a push") {
		t.Errorf("a branch that is no backport: %v\n%s", pushed, said)
	}
	// The clone behind the branch, with nothing of its own: nothing to
	// put in its place.
	git(clone, "checkout", "-q", "-B", branch, "origin/release-1.2")
	if said, pushed := push("y\n", spec, nil); len(pushed) != 0 || tip(branch) != spaced {
		t.Errorf("with no commit of its own: %v\n%s", pushed, said)
	}
	for _, c := range []struct {
		name string
		want bool
	}{{"backport-11369-to-release-1.19", true}, {"backport-7-to-release/1.2", true}, {"backport-x-to-main", false}, {"my-backport-7-to-main", false}, {"backport-7-to-", false}, {"main", false}} {
		if got := backportBranch.MatchString(c.name); got != c.want {
			t.Errorf("%s: a backport branch %v, want %v", c.name, got, c.want)
		}
	}
}

// A commit message that would be refused at the push is refused when it
// is staged.
func TestPushMessage(t *testing.T) {
	ws := t.TempDir()
	for name, text := range map[string]string{"ok.txt": "cli: fix\n\nWhy.\n", "empty.txt": " \n", "long.txt": strings.Repeat("a line of someone else's message\n", 3000), "ctl.txt": "cli: fix\x1b[2K\n"} {
		_ = os.WriteFile(filepath.Join(ws, name), []byte(text), 0o644)
	}
	_ = os.Symlink("/etc/hostname", filepath.Join(ws, "link.txt"))
	if b, err := pushMessage(ws, "ok.txt"); err != nil || !strings.HasPrefix(string(b), "cli: fix") {
		t.Errorf("a plain message: %q %v", b, err)
	}
	for name, want := range map[string]string{"empty.txt": "is empty", "long.txt": "longer than 64 KB", "ctl.txt": "control characters", "link.txt": "not inside the workspace", "none.txt": "missing"} {
		if _, err := pushMessage(ws, name); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", name, err, want)
		}
	}
}

// A branch whose pull request has merged gets no second one: the labels
// its file names are added to the merged one, and nothing else of it is
// touched.
func TestOpenPRMerged(t *testing.T) {
	ws := t.TempDir()
	_ = os.WriteFile(filepath.Join(ws, "pr.md"), []byte("# Fix the flaky test\nlabels: backport release-1.2\n\nWhat was wrong.\n"), 0o644)
	real := ghPull
	defer func() { ghPull = real }()
	var calls [][]string
	merged := "https://github.com/o/r/pull/9\tabc123\tmain\tFix the flaky test"
	ghPull = func(args ...string) (string, error) {
		calls = append(calls, args)
		switch {
		case args[1] == "list" && strings.Contains(strings.Join(args, " "), "--state merged"):
			return merged, nil
		case args[0] == "repo":
			return "main", nil
		case args[1] == "list":
			return "", nil
		case args[1] == "view":
			b, _ := json.Marshal(map[string]any{"title": "Fix the flaky test (#9)", "body": "edited on GitHub", "labels": []string{}})
			return string(b), nil
		}
		return "", nil
	}
	spec := pushSpec{Clone: "dapr", Remote: "fork", Branch: "fix-x", PR: "pr.md", Into: "o/r"}
	ran := func() string {
		var all []string
		for _, c := range calls {
			all = append(all, strings.Join(c, " "))
		}
		return strings.Join(all, "\n")
	}
	var out bytes.Buffer
	note, how := spec.openPR(ws, "git@github.com:me/r.git", func(id, prompt string, cs ...choice) string { return "y" }, &out)
	if strings.Contains(ran(), "pr create") || strings.Contains(ran(), "--body-file") || !strings.Contains(ran(), "pr edit https://github.com/o/r/pull/9 --add-label backport release-1.2") {
		t.Errorf("with its pull request merged, ran:\n%s", ran())
	}
	if how == prFailed || !strings.Contains(note, "has merged") || !strings.Contains(out.String(), "No new one is opened") || strings.Contains(out.String(), "differ") {
		t.Errorf("said: %q (%d)\n%s", note, how, out.String())
	}
	// By the commit the branch is at, under another title.
	calls, merged = nil, "https://github.com/o/r/pull/9\tabc123\tmain\tAnother title"
	spec.at = "abc123"
	if _, _ = spec.openPR(ws, "git@github.com:me/r.git", func(id, prompt string, cs ...choice) string { return "y" }, &out); strings.Contains(ran(), "pr create") {
		t.Errorf("the same commit as the merged one, ran:\n%s", ran())
	}
	// Into another branch than the merged one went to: its own.
	calls = nil
	port := spec
	port.Base = "release-1.2"
	if _, _ = port.openPR(ws, "git@github.com:me/r.git", func(id, prompt string, cs ...choice) string { return "y" }, &out); !strings.Contains(ran(), "pr create") {
		t.Errorf("the same commit into another branch, ran:\n%s", ran())
	}
	// New commits under the title of the merged one: its own too.
	calls, merged = nil, "https://github.com/o/r/pull/9\tabc123\tmain\tFix the flaky test"
	spec.at = "def456"
	if _, _ = spec.openPR(ws, "git@github.com:me/r.git", func(id, prompt string, cs ...choice) string { return "y" }, &out); !strings.Contains(ran(), "pr create") {
		t.Errorf("new commits under an old title, ran:\n%s", ran())
	}
	// Merged into another branch than the repository's main one, and
	// now asked for into that: its own.
	calls, merged = nil, "https://github.com/o/r/pull/9\tabc123\tfeature\tFix the flaky test"
	spec.at = "abc123"
	if _, _ = spec.openPR(ws, "git@github.com:me/r.git", func(id, prompt string, cs ...choice) string { return "y" }, &out); !strings.Contains(ran(), "pr create") {
		t.Errorf("merged into a feature branch, now into main, ran:\n%s", ran())
	}
	// New work on a branch name used before: its own pull request.
	calls = nil
	spec.at = "def456"
	if _, _ = spec.openPR(ws, "git@github.com:me/r.git", func(id, prompt string, cs ...choice) string { return "y" }, &out); !strings.Contains(ran(), "pr create") {
		t.Errorf("new work on an old branch name, ran:\n%s", ran())
	}
}
