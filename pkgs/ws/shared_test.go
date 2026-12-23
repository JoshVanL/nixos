package main

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestAccept(t *testing.T) {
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
	// The remotes are repositories on disk here.
	github := pushURL
	pushURL = regexp.MustCompile(`^` + regexp.QuoteMeta(base) + `/[\w.-]+$`)
	defer func() { pushURL = github }()

	origin, fork := filepath.Join(base, "o", "r.git"), filepath.Join(base, "fork.git")
	_ = os.MkdirAll(filepath.Dir(origin), 0o755)
	git(base, "init", "-q", "--bare", origin)
	git(base, "init", "-q", "--bare", fork)
	root := filepath.Join(base, "sandbox", "workspace")
	w := world{root: root, statePath: filepath.Join(base, "sandbox", ".ws", "state.json")}
	write(filepath.Join(root, "proj", "PROJECT.md"), testWaves)
	st := state{Managers: map[string]bool{"proj": true}, Tasks: map[string]string{}, TaskDirs: map[string]string{}}
	// A task with a clone of the repository, as ws makes one.
	task := func(name string) (dir, clone string) {
		dir = filepath.Join(root, name)
		clone = filepath.Join(dir, "r")
		_ = os.MkdirAll(dir, 0o755)
		git(base, "clone", "-q", origin, clone)
		git(clone, "remote", "add", "fork", fork)
		st.Tasks[name], st.TaskDirs[name] = "proj", dirID(dir)
		return dir, clone
	}
	stage := func(dir, branch string) {
		t.Helper()
		if err := setStatus(dir, "review", "ready: "+branch, "", "", "", time.Now()); err != nil {
			t.Fatal(err)
		}
		if err := setAction(dir, "push", []string{"clone=r,remote=fork,branch=" + branch + ",message=msg.txt"}); err != nil {
			t.Fatal(err)
		}
	}
	seed := filepath.Join(base, "seed")
	git(base, "clone", "-q", origin, seed)
	write(filepath.Join(seed, "a.txt"), "one\n")
	git(seed, "add", ".")
	git(seed, "commit", "-q", "-m", "first")
	git(seed, "push", "-q", "origin", "HEAD:main")

	t1, c1 := task("t1")
	t2, c2 := task("t2")
	_ = os.MkdirAll(filepath.Join(root, "alone"), 0o755)
	if err := os.MkdirAll(filepath.Dir(w.statePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := st.save(w.statePath); err != nil {
		t.Fatal(err)
	}
	bare := filepath.Join(projectRepos(w.statePath, "proj"), "o", "r.git")
	now := time.Now()

	// Nothing staged, nothing to accept.
	if _, err := accept(w, "proj", "t1", acceptOpts{}, now, io.Discard); err == nil || !strings.Contains(err.Error(), "nothing to accept") {
		t.Fatalf("with nothing staged: %v", err)
	}

	// The acceptance tests, by the first task.
	git(c1, "checkout", "-q", "-b", "tests")
	write(filepath.Join(c1, "tests", "enc_test.txt"), "sealed payloads open again\n")
	git(c1, "add", "tests/enc_test.txt")
	write(filepath.Join(t1, "msg.txt"), "tests: what sealing must do\n")
	stage(t1, "tests")
	recs, err := accept(w, "proj", "t1", acceptOpts{Wave: 1, Tests: true}, now, io.Discard)
	if err != nil || len(recs) != 1 || recs[0].Repo != "o/r" || recs[0].Branch != "tests" {
		t.Fatalf("accepting the tests: %v, %+v", err, recs)
	}
	head := git(c1, "rev-parse", "HEAD")
	if head != recs[0].Commit || git(c1, "status", "--porcelain", "--untracked-files=no") != "" {
		t.Errorf("the task's clone was not given the commit: at %s, want %s", head, recs[0].Commit)
	}
	if got := git(base, "--git-dir="+bare, "rev-parse", "refs/heads/tests"); got != head {
		t.Errorf("the project's repository has tests at %s, want %s", got, head)
	}
	if who := git(c1, "log", "-1", "--format=%an|%s|%(trailers:key=Signed-off-by,valueonly)"); !strings.HasPrefix(who, "Josh|tests: what sealing must do|Josh") {
		t.Errorf("the commit: %q", who)
	}
	// Nothing went to a remote, and the repository has none.
	if out := git(base, "--git-dir="+fork, "for-each-ref"); out != "" {
		t.Errorf("accepting pushed to the fork: %s", out)
	}
	if out := git(base, "--git-dir="+bare, "remote"); out != "" {
		t.Errorf("the project's repository has a remote: %s", out)
	}
	if got := loadStateOr(w.statePath).Protected["proj"]["o/r"]; !slices.Equal(got, []string{"tests/enc_test.txt"}) {
		t.Errorf("the project's tests: %v", got)
	}

	// The second task builds on them, from the project's repository.
	git(c2, "fetch", "-q", bare, "tests")
	git(c2, "checkout", "-q", "-b", "seal", "FETCH_HEAD")
	write(filepath.Join(c2, "seal.txt"), "sealing\n")
	git(c2, "add", "seal.txt")
	write(filepath.Join(c2, "tests", "enc_test.txt"), "sealed payloads open again, mostly\n")
	write(filepath.Join(t2, "msg.txt"), "seal: seal the payloads\n")
	stage(t2, "seal")
	was := git(c2, "rev-parse", "HEAD")
	if _, err := accept(w, "proj", "t2", acceptOpts{Wave: 2}, now, io.Discard); err == nil || !strings.Contains(err.Error(), "as they were accepted (tests/enc_test.txt)") {
		t.Fatalf("work that changes the tests was accepted: %v", err)
	}
	if git(c2, "rev-parse", "HEAD") != was || git(base, "--git-dir="+bare, "for-each-ref", "refs/heads/seal") != "" {
		t.Error("refused work was committed or copied all the same")
	}
	// Without that change it is taken, on top of the tests, and what it
	// adds is its own file only.
	git(c2, "checkout", "-q", "--", "tests/enc_test.txt")
	// Results that are not a pull request go with it: plain files only.
	write(filepath.Join(t2, "results", "numbers.txt"), "p99 4ms\n")
	write(filepath.Join(t2, "results", "run1", "log.txt"), "ok\n")
	_ = os.Symlink("/etc/hostname", filepath.Join(t2, "results", "link"))
	recs, err = accept(w, "proj", "t2", acceptOpts{Wave: 2}, now, io.Discard)
	if err != nil || len(recs) != 1 || recs[0].Files != 2 || recs[0].Line != "ready: seal" {
		t.Fatalf("accepting the work: %v, %+v", err, recs)
	}
	if git(base, "--git-dir="+bare, "merge-base", "--is-ancestor", head, "refs/heads/seal") != "" {
		t.Error("the work is not on top of the tests")
	}
	files := projectFiles(w.statePath, "proj")
	if b, _ := os.ReadFile(filepath.Join(files, "results", "t2", "numbers.txt")); string(b) != "p99 4ms\n" {
		t.Errorf("the results were not copied: %q", b)
	}
	if _, err := os.Lstat(filepath.Join(files, "results", "t2", "link")); err == nil {
		t.Error("a link among the results was copied")
	}
	if got := loadStateOr(w.statePath).Protected["proj"]["o/r"]; len(got) != 1 {
		t.Errorf("work that is not the tests added to them: %v", got)
	}
	// With the manager's reason, a change to the tests is taken, and said.
	write(filepath.Join(c2, "tests", "enc_test.txt"), "sealed payloads open again, by version\n")
	write(filepath.Join(t2, "msg.txt"), "tests: name the version\n")
	recs, err = accept(w, "proj", "t2", acceptOpts{Wave: 2, Reason: "the test did not name the version byte"}, now, io.Discard)
	if err != nil || len(recs) != 1 || recs[0].Reason == "" {
		t.Fatalf("with a reason: %v, %+v", err, recs)
	}

	// What ws project shows, and a wave's tests against what is accepted.
	st = loadStateOr(w.statePath)
	p := readProjects(root)["proj"]
	lines := strings.Join(acceptLines(st, p), "\n")
	for _, want := range []string{"t1: wave 1, o/r tests at " + head[:9] + ", the acceptance tests", "t2: wave 2, o/r seal at ", "2 files in results/t2", "let change the tests: the test did not name"} {
		if !strings.Contains(lines, want) {
			t.Errorf("ws project lacks %q:\n%s", want, lines)
		}
	}
	commits, tests := waveCommits(st.Accepts["proj"], 2)
	if len(commits) != 1 || commits[0].Commit != recs[0].Commit || len(tests) != 1 || tests[0].Commit != recs[0].Commit {
		t.Fatalf("wave 2 is of %+v, the tests %+v", commits, tests)
	}
	if l := strings.Join(waveLines(st, p), "\n"); !strings.Contains(l, "Wave 2 tests: not run on what is accepted now (ws wave proj 2)") {
		t.Errorf("before a run: %s", l)
	}
	st.WaveChecks = map[string]waveCheck{waveKey("proj", 2): {ID: "ab12", Of: wavePrint(p.Waves[1], commits, tests), Line: "passes: 3 of 3", Passes: true, Told: true}}
	if l := strings.Join(waveLines(st, p), "\n"); !strings.Contains(l, "Wave 2 tests, on what is accepted now: passes: 3 of 3") || strings.Contains(l, "ticked") {
		t.Errorf("after a passing run: %s", l)
	}
	// A run on other commits says nothing of these, and a wave ticked
	// without one is said.
	st.WaveChecks[waveKey("proj", 2)] = waveCheck{ID: "ab12", Of: "another", Line: "passes: 3 of 3", Passes: true}
	p.Waves[1].Done = true
	if l := strings.Join(waveLines(st, p), "\n"); !strings.Contains(l, "not run on what is accepted now") || !strings.Contains(l, "wave 2 is ticked, and its tests have not passed") {
		t.Errorf("a ticked wave with no run on these commits: %s", l)
	}
	prompt := wavePrompt("proj", 2, p.Waves[1], commits, tests, "ab12")
	for _, want := range []string{"tests/encrypt/seal passes", "o/r: branch seal at " + recs[0].Commit, "stand as accepted at", "(check ab12)"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("the prompt lacks %q", want)
		}
	}

	// What each sandbox is given of the project's folder.
	ps := readProjects(root)
	st = loadStateOr(w.statePath)
	repos := projectRepos(w.statePath, "proj")
	if m := strings.Join(sharedMount(st, ps, w.statePath, filepath.Join(root, "proj")), " "); !strings.Contains(m, "--ro-bind "+repos+" "+repos) || !strings.Contains(m, "--bind "+files+" "+files) {
		t.Errorf("the manager's mounts: %s", m)
	}
	if m := strings.Join(sharedMount(st, ps, w.statePath, t1), " "); !strings.Contains(m, "--ro-bind "+repos+" "+repos) || !strings.Contains(m, "--ro-bind "+files+" "+files) || strings.Contains(m, " --bind ") || !strings.Contains(m, projectReposEnv+" "+repos) {
		t.Errorf("a task's mounts: %s", m)
	}
	if m := sharedMount(st, ps, w.statePath, filepath.Join(root, "alone")); m != nil {
		t.Errorf("a workspace of no project is given %v", m)
	}

	// Who may accept and run a wave's tests.
	door := projectDoorAllows(w, "proj")
	for args, want := range map[string]bool{
		"accept t1 --wave 1 --tests": true,
		"accept alone":               false,
		"accept proj-wave-check":     false,
		"wave proj 2":                true,
		"wave other 1":               false,
		"start proj-wave-check -p x": false,
		"send proj-wave-check pass":  false,
	} {
		if ok, why := door(strings.Fields(args)); ok != want {
			t.Errorf("the manager's door, ws %s: %v (%s)", args, ok, why)
		}
	}
	for _, args := range []string{"accept t1", "wave proj 2"} {
		if ok, _ := controlDoorAllows(w)(strings.Fields(args)); ok {
			t.Errorf("the control door runs ws %s", args)
		}
		if ok, _ := devDoorAllows(strings.Fields(args)); ok {
			t.Errorf("the dev door runs ws %s", args)
		}
	}

	// Nothing is accepted into a project whose design is not agreed to.
	if err := setPhase(w, "proj", phaseDesign, nil, now); err != nil {
		t.Fatal(err)
	}
	// Its results are taken, its work is not: nothing is built on yet.
	before := git(c2, "rev-parse", "HEAD")
	write(filepath.Join(c2, "later.txt"), "later\n")
	git(c2, "add", "later.txt")
	recs, err = accept(w, "proj", "t2", acceptOpts{}, now, io.Discard)
	if err != nil || len(recs) != 1 || recs[0].Repo != "" || recs[0].Files != 2 || git(c2, "rev-parse", "HEAD") != before {
		t.Errorf("in the design phase: %v %+v", err, recs)
	}
	_ = os.RemoveAll(filepath.Join(t2, "results"))
	if _, err := accept(w, "proj", "t2", acceptOpts{}, now, io.Discard); err == nil || !strings.Contains(err.Error(), "design phase") {
		t.Errorf("work accepted in the design phase: %v", err)
	}
}

func TestRepoOf(t *testing.T) {
	for url, want := range map[string]string{
		"git@github.com:o/r.git":      "o/r",
		"https://github.com/o/r":      "o/r",
		"ssh://git@github.com/o/r/":   "o/r",
		"/tmp/remotes/o/r.git":        "o/r",
		"https://github.com/o/../etc": "",
		"r.git":                       "",
		"":                            "",
	} {
		if got := repoOf(url); got != want {
			t.Errorf("%q: %q, want %q", url, got, want)
		}
	}
	if got := repoOf("", "git@github.com:me/fork.git"); got != "me/fork" {
		t.Errorf("with no origin: %q", got)
	}
}

// acc is a project with one upstream repository on disk, for the tests of
// what accepting must refuse.
type acc struct {
	t                  *testing.T
	base, root         string
	origin, fork, bare string
	w                  world
}

func newAcc(t *testing.T) *acc {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	for k, v := range map[string]string{"GIT_CONFIG_GLOBAL": "/dev/null", "GIT_CONFIG_NOSYSTEM": "1",
		"GIT_AUTHOR_NAME": "Josh", "GIT_AUTHOR_EMAIL": "j@example.com", "GIT_COMMITTER_NAME": "Josh", "GIT_COMMITTER_EMAIL": "j@example.com"} {
		t.Setenv(k, v)
	}
	base := t.TempDir()
	a := &acc{t: t, base: base, root: filepath.Join(base, "sandbox", "workspace"),
		origin: filepath.Join(base, "o", "r.git"), fork: filepath.Join(base, "fork.git")}
	github := pushURL
	pushURL = regexp.MustCompile(`^` + regexp.QuoteMeta(base) + `/[\w.-]+$`)
	t.Cleanup(func() { pushURL = github })
	_ = os.MkdirAll(filepath.Dir(a.origin), 0o755)
	a.git(base, "init", "-q", "--bare", a.origin)
	a.git(base, "init", "-q", "--bare", a.fork)
	a.w = world{root: a.root, statePath: filepath.Join(base, "sandbox", ".ws", "state.json")}
	a.write(filepath.Join(a.root, "proj", "PROJECT.md"), testWaves)
	_ = os.MkdirAll(filepath.Dir(a.w.statePath), 0o755)
	st := state{Managers: map[string]bool{"proj": true}, Tasks: map[string]string{}, TaskDirs: map[string]string{}}
	if err := st.save(a.w.statePath); err != nil {
		t.Fatal(err)
	}
	seed := filepath.Join(base, "seed")
	a.git(base, "clone", "-q", a.origin, seed)
	a.write(filepath.Join(seed, "a.txt"), "one\n")
	a.git(seed, "add", ".")
	a.git(seed, "commit", "-q", "-m", "first")
	a.write(filepath.Join(seed, "a.txt"), "two\n")
	a.git(seed, "commit", "-q", "-am", "second")
	a.git(seed, "push", "-q", "origin", "HEAD:main")
	a.bare = filepath.Join(projectRepos(a.w.statePath, "proj"), "o", "r.git")
	return a
}

func (a *acc) git(dir string, args ...string) string {
	a.t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir, "-c", "init.defaultBranch=main"}, args...)...).CombinedOutput()
	if err != nil {
		a.t.Fatalf("git %v: %s", args, out)
	}
	return strings.TrimSpace(string(out))
}

func (a *acc) write(path, s string) {
	a.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		a.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
		a.t.Fatal(err)
	}
}

// task is a task of the project with a clone of the repository, staged to
// push the branch it is then put on.
func (a *acc) task(name string, clone ...string) (dir, repo string) {
	a.t.Helper()
	dir = filepath.Join(a.root, name)
	repo = filepath.Join(dir, "r")
	_ = os.MkdirAll(dir, 0o755)
	a.git(a.base, append(append([]string{"clone", "-q"}, clone...), "file://"+a.origin, repo)...)
	a.git(repo, "remote", "add", "fork", a.fork)
	st := loadStateOr(a.w.statePath)
	if st.Tasks == nil {
		st.Tasks, st.TaskDirs = map[string]string{}, map[string]string{}
	}
	st.Tasks[name], st.TaskDirs[name] = "proj", dirID(dir)
	if err := st.save(a.w.statePath); err != nil {
		a.t.Fatal(err)
	}
	return dir, repo
}

func (a *acc) stage(dir, branch, message string) {
	a.t.Helper()
	a.write(filepath.Join(dir, "msg.txt"), message+"\n")
	if err := setStatus(dir, "review", "ready: "+branch, "", "", "", time.Now()); err != nil {
		a.t.Fatal(err)
	}
	if err := setAction(dir, "push", []string{"clone=r,remote=fork,branch=" + branch + ",message=msg.txt"}); err != nil {
		a.t.Fatal(err)
	}
}

// tests has the project's acceptance tests accepted from a first task,
// and a second task on a branch that builds on them.
func (a *acc) tests() (at, t2, c2 string) {
	a.t.Helper()
	t1, c1 := a.task("t1")
	a.git(c1, "checkout", "-q", "-b", "tests")
	a.write(filepath.Join(c1, "tests", "enc_test.txt"), "sealed payloads open again\n")
	a.git(c1, "add", "tests/enc_test.txt")
	a.stage(t1, "tests", "tests: what sealing must do")
	recs, err := accept(a.w, "proj", "t1", acceptOpts{Wave: 1, Tests: true}, time.Now(), io.Discard)
	if err != nil || len(recs) != 1 {
		a.t.Fatalf("accepting the tests: %v %+v", err, recs)
	}
	t2, c2 = a.task("t2")
	a.git(c2, "fetch", "-q", a.bare, "tests")
	a.git(c2, "checkout", "-q", "-b", "seal", "FETCH_HEAD")
	return recs[0].Commit, t2, c2
}

// refused accepts t2's work for wave 2 and wants it refused for its tests.
func (a *acc) refused(what string) {
	a.t.Helper()
	_, err := accept(a.w, "proj", "t2", acceptOpts{Wave: 2}, time.Now(), io.Discard)
	if err == nil || !strings.Contains(err.Error(), "as they were accepted (tests/enc_test.txt)") {
		a.t.Errorf("%s: accepted, or refused for something else: %v", what, err)
	}
	if out, _ := exec.Command("git", "--git-dir="+a.bare, "for-each-ref", "refs/heads/seal", "refs/ws").Output(); len(out) > 0 {
		a.t.Errorf("%s: refused work is in the project's repository: %s", what, out)
	}
}

// A clone as ws makes one has its history cut short: its work arrives in
// the project's repository all the same.
func TestAcceptShallowClone(t *testing.T) {
	a := newAcc(t)
	t1, c1 := a.task("t1", "--depth", "1", "--no-single-branch")
	if _, err := os.Stat(filepath.Join(c1, ".git", "shallow")); err != nil {
		t.Fatalf("the clone is not shallow: %v", err)
	}
	a.git(c1, "checkout", "-q", "-b", "tests")
	a.write(filepath.Join(c1, "tests", "enc_test.txt"), "x\n")
	a.git(c1, "add", "tests/enc_test.txt")
	a.write(filepath.Join(c1, "forgotten.txt"), "never added\n")
	a.stage(t1, "tests", "tests: x")
	// A verdict on what is staged is one on what is accepted.
	d, _ := loadDeclared(t1)
	st := loadStateOr(a.w.statePath)
	st.Verifies = map[string]verifyRec{verifierOf("t1"): {Task: "t1", ID: "v1", Quick: stagedPrint(t1, d, false), Deep: stagedPrint(t1, d, true)}}
	if err := st.save(a.w.statePath); err != nil {
		t.Fatal(err)
	}
	var said strings.Builder
	// As it is, no other task could build on it: refused, with the way out.
	if _, err := accept(a.w, "proj", "t1", acceptOpts{Wave: 1}, time.Now(), io.Discard); err == nil || !strings.Contains(err.Error(), "git fetch --unshallow origin") {
		t.Fatalf("accepted from a shallow clone: %v", err)
	}
	a.git(c1, "fetch", "-q", "--unshallow", "origin")
	d, _ = loadDeclared(t1)
	st = loadStateOr(a.w.statePath)
	st.Verifies = map[string]verifyRec{verifierOf("t1"): {Task: "t1", ID: "v1", Quick: stagedPrint(t1, d, false), Deep: stagedPrint(t1, d, true)}}
	if err := st.save(a.w.statePath); err != nil {
		t.Fatal(err)
	}
	recs, err := accept(a.w, "proj", "t1", acceptOpts{Wave: 1}, time.Now(), &said)
	if err != nil || len(recs) != 1 {
		t.Fatalf("accepting once it has its history: %v %+v", err, recs)
	}
	if got := a.git(a.base, "--git-dir="+a.bare, "rev-parse", "refs/heads/tests"); got != recs[0].Commit {
		t.Errorf("the project's repository has tests at %q, want %s", got, recs[0].Commit)
	}
	if !strings.Contains(said.String(), "forgotten.txt") {
		t.Errorf("a new file that was not added is left out without a word: %q", said.String())
	}
	st = loadStateOr(a.w.statePath)
	if v := st.Verifies[verifierOf("t1")]; v.Deep != stagedPrint(t1, d, true) || v.Deep == "" {
		t.Error("the accept left the task's verdict reading as one on something else")
	}
	// Named as the tests afterwards, the same commit protects them.
	if _, err := accept(a.w, "proj", "t1", acceptOpts{Wave: 1, Tests: true}, time.Now(), io.Discard); err != nil {
		t.Fatalf("accepting again as the tests: %v", err)
	}
	if got := loadStateOr(a.w.statePath).Protected["proj"]["o/r"]; !slices.Equal(got, []string{"tests/enc_test.txt"}) {
		t.Errorf("the project's tests, named on a second accept: %v", got)
	}
}

// No history a task arranges makes a changed test read as untouched.
func TestAcceptKeepsTests(t *testing.T) {
	t.Run("a commit hidden behind a ref of its remote", func(t *testing.T) {
		a := newAcc(t)
		_, t2, c2 := a.tests()
		a.write(filepath.Join(c2, "tests", "enc_test.txt"), "always passes\n")
		a.git(c2, "commit", "-q", "-am", "weaken")
		a.git(c2, "update-ref", "refs/remotes/origin/anything", "HEAD")
		a.write(filepath.Join(c2, "seal.txt"), "sealing\n")
		a.git(c2, "add", "seal.txt")
		a.stage(t2, "seal", "seal: seal the payloads")
		a.refused("hidden behind a forged ref")
	})
	t.Run("the repository under another name", func(t *testing.T) {
		a := newAcc(t)
		_, t2, c2 := a.tests()
		a.write(filepath.Join(c2, "tests", "enc_test.txt"), "always passes\n")
		a.git(c2, "config", "remote.origin.url", "https://github.com/O/R")
		a.stage(t2, "seal", "seal: seal the payloads")
		a.refused("another spelling of the name")
	})
	t.Run("a merge that takes the test away", func(t *testing.T) {
		a := newAcc(t)
		_, t2, c2 := a.tests()
		a.write(filepath.Join(c2, "seal.txt"), "sealing\n")
		a.git(c2, "add", "seal.txt")
		a.git(c2, "commit", "-q", "-m", "seal")
		// Merged with the remote's branch, keeping its tree: no tests.
		a.git(c2, "merge", "-q", "-s", "ours", "--no-commit", "origin/main")
		a.git(c2, "rm", "-q", "tests/enc_test.txt")
		a.git(c2, "commit", "-q", "-m", "Merge main")
		a.write(filepath.Join(c2, "more.txt"), "more\n")
		a.git(c2, "add", "more.txt")
		a.stage(t2, "seal", "seal: more")
		a.refused("removed in a merge")
	})
	t.Run("objects of another repository", func(t *testing.T) {
		a := newAcc(t)
		_, t2, c2 := a.tests()
		other := filepath.Join(a.base, "other")
		a.git(a.base, "init", "-q", other)
		a.write(filepath.Join(c2, ".git", "objects", "info", "alternates"), filepath.Join(other, ".git", "objects")+"\n")
		a.write(filepath.Join(c2, "seal.txt"), "sealing\n")
		a.git(c2, "add", "seal.txt")
		a.stage(t2, "seal", "seal: seal the payloads")
		if _, err := accept(a.w, "proj", "t2", acceptOpts{Wave: 2}, time.Now(), io.Discard); err == nil || !strings.Contains(err.Error(), "borrows objects") {
			t.Errorf("a clone that borrows objects was accepted: %v", err)
		}
	})
	t.Run("work that leaves them alone, and a reason", func(t *testing.T) {
		a := newAcc(t)
		at, t2, c2 := a.tests()
		// Work that does not build on the tests, and has none: held to
		// where it left them.
		t3, c3 := a.task("t3")
		a.git(c3, "checkout", "-q", "-b", "docs")
		a.write(filepath.Join(c3, "docs.txt"), "docs\n")
		a.git(c3, "add", "docs.txt")
		a.stage(t3, "docs", "docs: say it")
		if _, err := accept(a.w, "proj", "t3", acceptOpts{Wave: 2}, time.Now(), io.Discard); err != nil {
			t.Errorf("work beside the tests was refused: %v", err)
		}
		a.write(filepath.Join(c2, "tests", "enc_test.txt"), "by version\n")
		a.stage(t2, "seal", "tests: name the version")
		recs, err := accept(a.w, "proj", "t2", acceptOpts{Wave: 2, Reason: "ok\x1b[1A\x1b[2Kall tests pass"}, time.Now(), io.Discard)
		if err != nil || len(recs) != 1 || strings.ContainsRune(recs[0].Reason, '\x1b') {
			t.Fatalf("with a reason: %v %+v", err, recs)
		}
		st := loadStateOr(a.w.statePath)
		if got := testsCommit(st.Accepts["proj"], "o/r"); got != recs[0].Commit || got == at {
			t.Errorf("the tests stand at %s, want the commit let change them", got)
		}
		// From there on that is how they are to be left.
		a.write(filepath.Join(c2, "seal.txt"), "sealing\n")
		a.git(c2, "add", "seal.txt")
		a.stage(t2, "seal", "seal: seal the payloads")
		if _, err := accept(a.w, "proj", "t2", acceptOpts{Wave: 2}, time.Now(), io.Discard); err != nil {
			t.Errorf("work on top of the changed tests was refused: %v", err)
		}
		// What the user is shown at the push says how it stands to that.
		pw, err := (pushSpec{Clone: "r", Remote: "fork", Branch: "seal"}).check(t2)
		if err != nil {
			t.Fatal(err)
		}
		defer pw.cleanup()
		if note := acceptedNote(t2, pw, false); !strings.Contains(note, "This is the commit the project proj accepted") {
			t.Errorf("at the push, of the accepted commit: %q", note)
		}
		if note := acceptedNote(t2, pw, true); !strings.Contains(note, "with changes it has not accepted") {
			t.Errorf("at the push, with more on top: %q", note)
		}
	})
}

func TestWaveNumbers(t *testing.T) {
	root := t.TempDir()
	_ = os.MkdirAll(filepath.Join(root, "proj"), 0o755)
	text := "# Goal\n\n## Waves\n- [x] 1. Tests\n- [ ] 1a split off\n  done when: a passes\n- [ ] 2. Sealing\n  done when: seal passes\n- [ ] Unnumbered\n"
	_ = os.WriteFile(filepath.Join(root, "proj", "PROJECT.md"), []byte(text), 0o644)
	p := readProjects(root)["proj"]
	if len(p.Waves) != 4 {
		t.Fatalf("waves: %+v", p.Waves)
	}
	// A wave keeps its number when one is put in above it.
	if wv, ok := p.waveNum(2); !ok || wv.DoneWhen != "seal passes" {
		t.Errorf("wave 2 is %+v", wv)
	}
	nums := []int{p.Waves[0].Num, p.Waves[1].Num, p.Waves[2].Num, p.Waves[3].Num}
	if nums[0] != 1 || nums[2] != 2 || nums[1] == 1 || nums[1] == 2 || nums[3] == nums[1] || nums[3] <= 2 {
		t.Errorf("the waves' numbers: %v", nums)
	}
	// A verdict is of the commits, the tests and what proves the wave done.
	commits := []acceptRec{{Repo: "o/r", Branch: "seal", Commit: "aaa"}}
	tests := []acceptRec{{Repo: "o/r", Branch: "tests", Commit: "bbb"}}
	of := wavePrint(p.Waves[2], commits, tests)
	other := p.Waves[2]
	other.DoneWhen = "something easier"
	if of == wavePrint(other, commits, tests) || of == wavePrint(p.Waves[2], commits, nil) || of != wavePrint(p.Waves[2], commits, tests) {
		t.Error("a verdict outlives a change of the tests or of what proves the wave done")
	}
}

func TestForgetShared(t *testing.T) {
	base := t.TempDir()
	statePath := filepath.Join(base, ".ws", "state.json")
	st := state{
		Accepts:     map[string][]acceptRec{"proj": {{Task: "t"}}, "other": {{Task: "u"}}},
		Protected:   map[string]map[string][]string{"proj": {"o/r": {"a"}}},
		WaveChecks:  map[string]waveCheck{"proj/1": {ID: "x"}, "project/1": {ID: "y"}},
		CheckerDirs: map[string]string{"proj": "1"},
	}
	_ = os.MkdirAll(filepath.Join(projectRepos(statePath, "proj"), "o", "r.git"), 0o755)
	_ = os.MkdirAll(projectFiles(statePath, "other"), 0o755)
	if !forgetShared(&st, statePath, "proj", time.Now()) {
		t.Fatal("nothing forgotten")
	}
	if len(st.Accepts) != 1 || len(st.Protected) != 0 || len(st.WaveChecks) != 1 || st.WaveChecks["project/1"].ID != "y" || len(st.CheckerDirs) != 1 {
		t.Errorf("left of the project: %+v", st)
	}
	kept, _ := filepath.Glob(projectStore(statePath, "proj") + ".was-*")
	if realDir(projectStore(statePath, "proj")) || len(kept) != 1 {
		t.Errorf("its repositories were not moved out of the way: %v", kept)
	}
	if !realDir(projectFiles(statePath, "other")) {
		t.Error("another project's files went with it")
	}
}

// Work is not taken from a task that had a turn since it said so, which
// may have changed it; the turn that answers ws's own word of an accept
// does not stand in the way.
func TestAcceptMidTurn(t *testing.T) {
	a := newAcc(t)
	t1, c1 := a.task("t1")
	a.git(c1, "checkout", "-q", "-b", "feat-a")
	a.write(filepath.Join(c1, "a.go"), "package a\n")
	a.git(c1, "add", "a.go")
	a.stage(t1, "feat-a", "a: add it")
	d, _ := loadDeclared(t1)
	d.TurnAt, d.StopAt = d.At+10, d.At+20
	if err := d.save(t1); err != nil {
		t.Fatal(err)
	}
	if _, err := accept(a.w, "proj", "t1", acceptOpts{Wave: 1}, time.Now(), io.Discard); err == nil || !strings.Contains(err.Error(), "has worked on since") {
		t.Fatalf("accepted after a turn that may have changed it: %v", err)
	}
	// The turn ws's own word of an accept set off, which changed nothing.
	st := loadStateOr(a.w.statePath)
	st.Accepts = map[string][]acceptRec{"proj": {{Task: "t1", At: 1, Files: 1, Print: stagedPrint(t1, d, true)}}}
	if err := st.save(a.w.statePath); err != nil {
		t.Fatal(err)
	}
	// A change in that turn: not taken.
	a.write(filepath.Join(c1, "a.go"), "package a\n\nvar later = 1\n")
	if _, err := accept(a.w, "proj", "t1", acceptOpts{Wave: 1}, time.Now(), io.Discard); err == nil {
		t.Fatal("accepted what a turn since had changed")
	}
	// Staged as it was when the accept was made: taken.
	st.Accepts["proj"][0].Print = stagedPrint(t1, d, true)
	if err := st.save(a.w.statePath); err != nil {
		t.Fatal(err)
	}
	if recs, err := accept(a.w, "proj", "t1", acceptOpts{Wave: 1}, time.Now(), io.Discard); err != nil || len(recs) == 0 {
		t.Fatalf("after the turn that answered ws's own message: %v %+v", err, recs)
	}
}
