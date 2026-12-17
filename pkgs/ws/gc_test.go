package main

import (
	"crypto/rand"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A finished workspace is offered for removal only when nothing in it
// exists nowhere else; removed, it comes back from the trash as it was.
func TestGC(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	for k, v := range map[string]string{"GIT_CONFIG_GLOBAL": "/dev/null", "GIT_CONFIG_NOSYSTEM": "1",
		"GIT_AUTHOR_NAME": "Josh", "GIT_AUTHOR_EMAIL": "j@example.com", "GIT_COMMITTER_NAME": "Josh", "GIT_COMMITTER_EMAIL": "j@example.com"} {
		t.Setenv(k, v)
	}
	home := t.TempDir()
	root := filepath.Join(home, "sandbox", "workspace")
	w := world{root: root, sessionsDir: filepath.Join(home, ".claude", "sessions"), projectsDir: filepath.Join(home, ".claude", "projects"),
		statePath: filepath.Join(home, "sandbox", ".ws", "state.json")}
	cfg := config{BackupDir: filepath.Join(home, "backup"), TrashKeepDays: 14}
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
	origin := filepath.Join(home, "origin.git")
	git(home, "init", "-q", "--bare", origin)
	old := time.Now().Add(-10 * 24 * time.Hour)
	// A workspace with one clone, everything pushed, idle for ten days,
	// its session having said done.
	// Nothing in it touched for ten days.
	age := func(name string) {
		_ = filepath.WalkDir(filepath.Join(root, name), func(p string, _ os.DirEntry, _ error) error { return os.Chtimes(p, old, old) })
	}
	mk := func(name string) string {
		t.Helper()
		dir := filepath.Join(root, name)
		clone := filepath.Join(dir, "repo")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		git(home, "clone", "-q", origin, clone)
		write(filepath.Join(clone, name+".txt"), "one\n")
		git(clone, "add", ".")
		git(clone, "commit", "-q", "-m", "first")
		git(clone, "push", "-q", "origin", "HEAD:refs/heads/"+name)
		git(clone, "fetch", "-q", "origin")
		write(filepath.Join(dir, "HANDOVER.md"), "# "+name+"\n")
		b, _ := json.Marshal(declared{State: "done", Line: "finished", At: old.UnixMilli()})
		write(filepath.Join(dir, ".ws", "status.json"), string(b))
		age(name)
		return clone
	}
	backup := func() {
		t.Helper()
		for src, rel := range backupFiles(w, cfg) {
			if err := copyFile(src, filepath.Join(cfg.BackupDir, rel)); err != nil {
				t.Fatal(err)
			}
		}
		write(filepath.Join(cfg.BackupDir, ".last"), "")
	}
	clean := mk("clean")
	_ = clean
	dirty := mk("dirty")
	write(filepath.Join(dirty, "new.txt"), "not committed\n")
	ahead := mk("ahead")
	write(filepath.Join(ahead, "more.txt"), "x\n")
	git(ahead, "add", ".")
	git(ahead, "commit", "-q", "-m", "never pushed")
	detached := mk("detached")
	git(detached, "checkout", "-q", "--detach")
	write(filepath.Join(detached, "d.txt"), "x\n")
	git(detached, "add", ".")
	git(detached, "commit", "-q", "-m", "on no branch")
	stashed := mk("stashed")
	write(filepath.Join(stashed, "stashed.txt"), "changed\n")
	git(stashed, "stash", "-q")
	tree := mk("tree")
	git(tree, "worktree", "add", "-q", "-b", "side", filepath.Join(root, "tree", "work", "pr", "side"))
	write(filepath.Join(root, "tree", "work", "pr", "side", "w.txt"), "in a worktree\n")
	broken := mk("broken")
	write(filepath.Join(broken, ".git", "HEAD"), "garbage\n")
	mk("drafts")
	write(filepath.Join(root, "drafts", "replies-r-7.md"), "https://github.com/o/r/pull/7#discussion_r1\nDone.\n")
	mk("recent")
	write(filepath.Join(root, "recent", "HANDOVER.md"), "# worked on today\n")
	mk("late") // its notes change after the backup ran
	mk("going")
	// On a branch begun from nothing, with another branch never pushed.
	orphan := mk("orphan")
	git(orphan, "checkout", "-q", "-b", "feat")
	write(filepath.Join(orphan, "f.txt"), "x\n")
	git(orphan, "add", ".")
	git(orphan, "commit", "-q", "-m", "on feat")
	git(orphan, "switch", "-q", "--orphan", "scratch")
	// A repository inside a clone, which the clone is told to ignore.
	inner := mk("inner")
	write(filepath.Join(inner, ".git", "info", "exclude"), "vendor-x/\n")
	git(home, "init", "-q", filepath.Join(inner, "vendor-x"))
	// A directory tree deeper than is looked into.
	mk("deep")
	write(filepath.Join(root, "deep", "a", "b", "c", "d", "e", "f", "g", "x.txt"), "x\n")
	// Named pull requests: one whose state nobody knows, one merged, one
	// that GitHub says is closed when asked.
	for name, pr := range map[string]string{"named": "o/r#8", "over": "o/r#5", "shut": "o/r#6"} {
		mk(name)
		b, _ := json.Marshal(declared{State: "waiting", PR: pr, At: old.UnixMilli()})
		write(filepath.Join(root, name, ".ws", "status.json"), string(b))
		age(name)
	}
	// Not finished at all: nothing said, not marked, no pull request.
	mk("busy")
	_ = os.Remove(filepath.Join(root, "busy", ".ws", "status.json"))
	// Another workspace whose name begins with one that is removed.
	mk("clean-2")
	for _, f := range []string{"clean", "clean-repo", "clean-2", "clean-2-repo"} {
		enc := notAlnum.ReplaceAllString(filepath.Join(root, f), "-")
		if strings.HasSuffix(f, "-repo") {
			enc = notAlnum.ReplaceAllString(filepath.Join(root, strings.TrimSuffix(f, "-repo"), "repo"), "-")
		}
		write(filepath.Join(w.projectsDir, enc, "talk.jsonl"), "{}\n")
		_ = os.Chtimes(filepath.Join(w.projectsDir, enc, "talk.jsonl"), old, old)
	}
	st := state{Parked: map[string]int64{"clean": time.Now().UnixMilli(), "named": time.Now().UnixMilli()}, Priority: map[string]string{"clean": priLow, "clean-2": priHigh},
		Links: map[string][]tie{"clean": {{Kind: "issue", ID: "ENG-1", URL: "https://linear.app/acme/issue/ENG-1"}}}}
	if err := st.save(w.statePath); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"detached", "tree", "broken", "dirty", "ahead", "stashed", "drafts", "orphan", "inner", "deep"} {
		age(n)
	}
	backup()
	write(filepath.Join(root, "late", "notes.md"), "written after the backup\n")
	age("late")

	now := time.Now()
	g, err := newGC(w, cfg, now)
	if err != nil {
		t.Fatal(err)
	}
	if g.blind == "" {
		t.Fatal("with GitHub never read, it must not offer anything")
	}
	if k := g.kept("going", true); !strings.Contains(k, "has not read GitHub") {
		t.Errorf("with GitHub unread: %q", k)
	}
	asked := 0
	g.blind, g.prs, g.openOf = "", map[string]string{"o/r#5": "MERGED"}, map[string]string{}
	g.ask = func(pr string) (string, error) {
		asked++
		return map[string]string{"o/r#6": "CLOSED"}[pr], nil
	}
	got := map[string]gcItem{}
	for _, it := range g.list(true, nil) {
		got[it.Name] = it
	}
	for name, want := range map[string]string{
		"clean": "", "clean-2": "", "going": "",
		"dirty": "changed or new, not committed", "ahead": "never pushed", "detached": "never pushed", "stashed": "stashed",
		"tree": "work/pr/side holds", "broken": "git could not be asked", "drafts": "drafted and not posted",
		"recent": "worked in", "late": "not in the backup yet",
		"orphan": "never pushed", "inner": "another repository in vendor-x", "deep": "nested deeper",
		"named": "o/r#8 is not known to be merged or closed", "over": "", "shut": "",
	} {
		it, ok := got[name]
		if !ok {
			t.Errorf("%s: not listed as finished", name)
			continue
		}
		if (want == "") != (it.Kept == "") || !strings.Contains(it.Kept, want) {
			t.Errorf("%s: kept %q, want %q", name, it.Kept, want)
		}
	}
	if _, ok := got["busy"]; ok {
		t.Error("a workspace that is not finished was listed")
	}
	if got["over"].Why != "its pull requests merged" || got["shut"].Why != "its pull requests closed" || asked == 0 {
		t.Errorf("why: %q %q, asked %d", got["over"].Why, got["shut"].Why, asked)
	}
	if got["clean"].Why != "you marked it done" || got["going"].Why != "its session said done" {
		t.Errorf("why: %q %q", got["clean"].Why, got["going"].Why)
	}

	// With no backup, or one that has not run, nothing is offered.
	off, _ := newGC(w, config{}, now)
	off.blind, off.ask = "", nil
	if k := off.kept("going", true); !strings.Contains(k, "backups are off") {
		t.Errorf("with backups off: %q", k)
	}
	// An open pull request on its branch, or a project not yet landed.
	g.openOf["going"] = "o/r#9"
	if k := g.kept("going", true); !strings.Contains(k, "o/r#9 is still open") {
		t.Errorf("with an open pull request: %q", k)
	}
	delete(g.openOf, "going")
	// A sandbox holding it.
	release, ok := tryLock(filepath.Join(root, "going"))
	if !ok {
		t.Fatal("the lock was not free")
	}
	if err := g.remove("going"); err == nil || !strings.Contains(err.Error(), "sandbox") {
		t.Errorf("removed under a held lock: %v", err)
	}
	release()
	// Work added after the list was made: checked again, and kept.
	write(filepath.Join(root, "going", "repo", "late.txt"), "added since\n")
	age("going")
	if err := g.remove("going"); err == nil || !strings.Contains(err.Error(), "not committed") {
		t.Errorf("removed with work added since the list: %v", err)
	}
	if err := g.remove("busy"); err == nil {
		t.Error("removed a workspace that is not finished")
	}
	for _, bad := range []string{"..", "clean/repo", "nope", ""} {
		if err := g.remove(bad); err == nil {
			t.Errorf("removed %q", bad)
		}
	}

	// Removed: gone from the workspaces, with its own conversations and
	// what the state said of it, and none of its neighbour's.
	before := git(filepath.Join(root, "clean", "repo"), "rev-parse", "HEAD")
	if err := g.remove("clean"); err != nil {
		t.Fatal(err)
	}
	if exists(root, "clean") || !exists(root, "clean-2") {
		t.Fatal("the wrong workspace went")
	}
	talks, _ := filepath.Glob(filepath.Join(w.projectsDir, "*"))
	if len(talks) != 2 {
		t.Fatalf("conversations left: %v", talks)
	}
	for _, f := range talks {
		if !strings.Contains(f, "clean-2") {
			t.Fatalf("a conversation of the neighbour went, or one of its own stayed: %v", talks)
		}
	}
	after, _ := loadState(w.statePath)
	if _, ok := after.Parked["clean"]; ok || after.Priority["clean"] != "" || after.Priority["clean-2"] != priHigh || len(after.Links) != 0 {
		t.Fatalf("state after: %+v %+v", after.Parked, after.Priority)
	}
	trash := listTrash(root)
	if len(trash) != 1 || trash[0].Name != "clean" || len(trash[0].Moved) != 3 {
		t.Fatalf("trash: %+v", trash)
	}
	// Not deleted before its time; deleted after; kept for ever with 0.
	if gone := expireTrash(root, 14, now.Add(13*24*time.Hour)); len(gone) != 0 {
		t.Fatalf("deleted early: %v", gone)
	}
	if gone := expireTrash(root, 0, now.Add(400*24*time.Hour)); len(gone) != 0 {
		t.Fatalf("deleted with no limit set: %v", gone)
	}
	// Brought back as it was.
	if err := os.MkdirAll(filepath.Join(root, "clean"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := restoreTrashed(w, "clean"); err == nil {
		t.Fatal("restored over a workspace of the same name")
	}
	// The state saved meanwhile, which drops the map the removal emptied.
	if mid, err := loadState(w.statePath); err != nil || mid.save(w.statePath) != nil {
		t.Fatal(err)
	}
	_ = os.Remove(filepath.Join(root, "clean"))
	if err := restoreTrashed(w, "clean"); err != nil {
		t.Fatal(err)
	}
	if git(filepath.Join(root, "clean", "repo"), "rev-parse", "HEAD") != before || len(listTrash(root)) != 0 {
		t.Fatal("not back as it was")
	}
	talks, _ = filepath.Glob(filepath.Join(w.projectsDir, "*"))
	back, _ := loadState(w.statePath)
	if _, ok := back.Parked["clean"]; len(talks) != 4 || !ok || back.Priority["clean"] != priLow || len(back.Links["clean"]) != 1 {
		t.Fatalf("back: %d conversations, state %+v %+v", len(talks), back.Parked, back.Priority)
	}
	if err := restoreTrashed(w, "clean"); err == nil {
		t.Fatal("restored what is not in the trash")
	}
	// And deleted for good once its days are over.
	g2, _ := newGC(w, cfg, now)
	g2.blind, g2.prs, g2.openOf, g2.ask = "", map[string]string{}, map[string]string{}, nil
	if err := g2.remove("clean"); err != nil {
		t.Fatal(err)
	}
	if gone := expireTrash(root, 14, now.Add(15*24*time.Hour)); len(gone) != 1 || len(listTrash(root)) != 0 {
		t.Fatalf("not deleted after its days: %v", gone)
	}

	// A container store is cleared only where no sandbox is open.
	write(filepath.Join(root, "clean-2", ".containers", "overlay", "layer"), strings.Repeat("x", 8192))
	_ = os.Chmod(filepath.Join(root, "clean-2", ".containers", "overlay"), 0o500)
	if _, err := dropContainers(root, map[string]bool{"clean-2": true}, "clean-2"); err == nil {
		t.Fatal("cleared the store of an open sandbox")
	}
	if n, err := dropContainers(root, nil, "clean-2"); err != nil || n == 0 || exists(root, "clean-2/.containers") {
		t.Fatalf("store not cleared: %d %v", n, err)
	}
	if !exists(root, "clean-2/repo") {
		t.Fatal("more than the store went")
	}

	// The doors: the list, never a removal.
	for _, ok := range [][]string{{"gc"}, {"gc", "--json"}} {
		if allowed, _ := doorAllows(ok); !allowed {
			t.Errorf("%v refused to control", ok)
		}
		if allowed, _ := devDoorAllows(ok); !allowed {
			t.Errorf("%v refused to the dev window", ok)
		}
	}
	for _, bad := range [][]string{{"gc", "--remove"}, {"gc", "--containers"}, {"gc", "--empty"}, {"gc", "--restore", "x"}, {"gc", "clean", "--remove"}} {
		if allowed, _ := doorAllows(bad); allowed {
			t.Errorf("%v allowed to control", bad)
		}
		if allowed, _ := devDoorAllows(bad); allowed {
			t.Errorf("%v allowed to the dev window", bad)
		}
		if allowed, _ := projectDoorAllows(world{root: root}, "proj")(bad); allowed {
			t.Errorf("%v allowed to a manager", bad)
		}
	}
	if allowed, _ := projectDoorAllows(world{root: root}, "proj")([]string{"gc"}); allowed {
		t.Error("the list given to a manager")
	}
}

// What the review of ws gc found: a verifier is only what ws noted as
// one, a project with a wave not started is not finished, a deletion cut
// short is finished later, and a restore keeps what it could not put back.
func TestGCEdges(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, "sandbox", "workspace")
	w := world{root: root, sessionsDir: filepath.Join(home, "s"), projectsDir: filepath.Join(home, ".claude", "projects"),
		statePath: filepath.Join(home, "sandbox", ".ws", "state.json")}
	write := func(path, s string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	status := func(name string, d declared) {
		b, _ := json.Marshal(d)
		write(filepath.Join(root, name, ".ws", "status.json"), string(b))
	}
	status("task", declared{State: "review", Do: "post"})
	status("task-verify", declared{State: "done"})
	status("jwt-verify", declared{State: "waiting"}) // a clone of a repository of that name, no verifier
	write(filepath.Join(root, "proj", "PROJECT.md"), "# goal\n\n## Waves\n\n- [x] 1. Core: o/r#1\n- [ ] 2. SDK support\n")
	st := state{Verifies: map[string]verifyRec{"task-verify": {Task: "task"}}}
	if err := st.save(w.statePath); err != nil {
		t.Fatal(err)
	}
	g, err := newGC(w, config{}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	g.blind, g.ask, g.prs = "", nil, map[string]string{"o/r#1": "MERGED"}
	if why := g.finished("task-verify"); why != "" {
		t.Errorf("a verifier whose task still has a post staged: %q", why)
	}
	if why := g.finished("jwt-verify"); why != "" {
		t.Errorf("a workspace that only ends in -verify: %q", why)
	}
	if err := g.remove("jwt-verify"); err == nil {
		t.Error("removed a workspace that only ends in -verify")
	}
	status("task", declared{State: "waiting"})
	if why := g.finished("task-verify"); !strings.Contains(why, "nothing staged") {
		t.Errorf("a verifier whose task has nothing staged: %q", why)
	}
	if why := g.finished("proj"); why != "" {
		t.Errorf("a project with a wave not started: %q", why)
	}
	if k := g.kept("proj", false); !strings.Contains(k, "open waves") {
		t.Errorf("a project with a wave not started is kept as: %q", k)
	}

	// A deletion cut short after its note went is finished by the sweep.
	half := filepath.Join(gcTrash(root), "x.1"+goingSuffix)
	write(filepath.Join(half, "workspace", "big"), "left behind")
	_ = os.Chmod(filepath.Join(half, "workspace"), 0o500)
	expireTrash(root, 14, time.Now())
	if _, err := os.Lstat(half); err == nil {
		t.Error("a deletion cut short was left in the trash")
	}

	// A restore that cannot put a conversation back keeps it in the trash.
	entry := filepath.Join(gcTrash(root), "old.5")
	to := filepath.Join(w.projectsDir, "-old")
	write(filepath.Join(entry, "workspace", "HANDOVER.md"), "# old\n")
	write(filepath.Join(entry, "talk-0", "talk.jsonl"), "the old conversation\n")
	write(filepath.Join(to, "talk.jsonl"), "a new one\n")
	b, _ := json.Marshal(trashed{Name: "old", At: 5, Moved: map[string]string{"workspace": filepath.Join(root, "old"), "talk-0": to}})
	write(filepath.Join(entry, "TRASHED.json"), string(b))
	err = restoreTrashed(w, "old")
	if err == nil || !strings.Contains(err.Error(), "kept in") || !exists(root, "old") {
		t.Fatalf("restore with a conversation in the way: %v", err)
	}
	if kept, _ := os.ReadFile(filepath.Join(entry, "talk-0", "talk.jsonl")); string(kept) != "the old conversation\n" {
		t.Error("the old conversation was deleted")
	}
	if now, _ := os.ReadFile(filepath.Join(to, "talk.jsonl")); string(now) != "a new one\n" {
		t.Error("the new conversation was overwritten")
	}
}

// The weekly look says in one line what is safe to remove, and nothing
// when nothing is.
func TestGCReportText(t *testing.T) {
	if got := gcReportText([]gcItem{{Name: "a", Kept: "open"}}); got != "" {
		t.Errorf("with nothing safe: %q", got)
	}
	got := gcReportText([]gcItem{{Name: "a", Bytes: 3 << 30}, {Name: "b"}, {Name: "c", Kept: "dirty"}})
	for _, want := range []string{"2 workspaces are finished and safe to remove", "3.0 GB, 1 not measured yet", "1 more finished but kept", "ws gc --remove"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in %q", want, got)
		}
	}
	if got := gcReportText([]gcItem{{Name: "a"}}); !strings.Contains(got, "1 workspace is finished") || !strings.Contains(got, "size not measured yet") {
		t.Errorf("%q", got)
	}
	// One line on the intake list, replaced and not repeated.
	path := filepath.Join(t.TempDir(), ".ws", "state.json")
	file := func(text string, now time.Time) {
		t.Helper()
		if err := fileGCLine(path, text, now, false); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	file("3 workspaces", now)
	file("4 workspaces", now.Add(time.Hour))
	file("5 workspaces", now.Add(8*24*time.Hour))
	l, _ := loadIntake(path)
	if len(l.Items) != 1 || !strings.Contains(l.Items[0].Text, "5 workspaces") {
		t.Fatalf("%+v", l.Items)
	}
}

// With nothing safe any more, last week's line goes.
func TestGCLineGoes(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".ws", "state.json")
	now := time.Now()
	if err := fileGCLine(path, "3 workspaces", now, false); err != nil {
		t.Fatal(err)
	}
	if err := fileGCLine(path, "", now.Add(time.Hour), false); err != nil {
		t.Fatal(err)
	}
	if l, _ := loadIntake(path); len(l.Items) != 0 {
		t.Fatalf("%+v", l.Items)
	}
}

// After a removal the weekly line is brought up to date, taken off when
// nothing is left, and never put back where the user took it off.
func TestGCLineAfterRemoval(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".ws", "state.json")
	now := time.Now()
	text := func() string {
		l, _ := loadIntake(path)
		if len(l.Items) == 0 {
			return ""
		}
		return l.Items[len(l.Items)-1].Text
	}
	if err := fileGCLine(path, "2 workspaces left", now, true); err != nil || text() != "" {
		t.Fatalf("a line added where there was none: %q %v", text(), err)
	}
	_ = fileGCLine(path, "5 workspaces", now, false)
	if err := fileGCLine(path, "2 workspaces left", now.Add(time.Minute), true); err != nil || text() != "2 workspaces left" {
		t.Fatalf("not brought up to date: %q %v", text(), err)
	}
	if err := fileGCLine(path, "", now.Add(2*time.Minute), true); err != nil || text() != "" {
		t.Fatalf("not taken off with nothing left: %q %v", text(), err)
	}
	if l, _ := loadIntake(path); len(l.Items) != 0 {
		t.Fatalf("%+v", l.Items)
	}
}

// A list is given the sizes the watcher has not measured, and keeps them.
func TestGCMeasure(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, "sandbox", "workspace")
	// Bytes that do not compress: what is measured is what the disk holds.
	noise := func(n int) []byte {
		b := make([]byte, n)
		_, _ = rand.Read(b)
		return b
	}
	for name, n := range map[string]int{"small": 1 << 12, "big": 1 << 21} {
		_ = os.MkdirAll(filepath.Join(root, name, ".containers"), 0o755)
		_ = os.WriteFile(filepath.Join(root, name, "f"), noise(n), 0o644)
		_ = os.WriteFile(filepath.Join(root, name, ".containers", "layer"), noise(1<<16), 0o644)
	}
	g := &gc{w: world{root: root}, now: time.Now(), sizes: map[string]gcSize{"known": {At: time.Now().UnixMilli(), Bytes: 7}}}
	items := []gcItem{{Name: "small"}, {Name: "known", Bytes: 7}, {Name: "big"}, {Name: "kept", Kept: "open"}}
	g.measure(items)
	// How much a file just written takes is not said at once by every
	// filesystem, so only that each was measured is checked, not how big.
	by := map[string]gcItem{}
	for _, it := range items {
		by[it.Name] = it
	}
	if by["big"].Bytes <= 0 || by["small"].Bytes <= 0 || by["big"].Containers <= 0 || by["big"].Containers > by["big"].Bytes || by["known"].Bytes != 7 {
		t.Fatalf("%+v", items)
	}
	if items[len(items)-1].Name != "kept" {
		t.Fatalf("what is kept is listed last: %+v", items)
	}
	kept := loadSizes(root)
	if kept["big"].Bytes != by["big"].Bytes || kept["small"].Bytes == 0 || kept["known"].Bytes != 0 {
		t.Fatalf("kept: %+v", kept)
	}
}
