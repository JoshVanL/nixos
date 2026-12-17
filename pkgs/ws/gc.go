package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"
)

// ws never removed a workspace, so the clones, the container stores and
// the conversations of finished work stayed for ever. `ws gc` lists the
// workspaces that are finished and hold nothing that exists nowhere else,
// and on the user's yes moves them to a trash, from which they can be
// brought back until the trash is emptied of them (gcTrashDays).
//
// A workspace is finished when the pull requests it names are merged or
// closed, when the user marked it done, or when its session said done.
// It is offered only when, besides, every check in (gc).kept passes; a
// check that cannot be made counts as failed. Nothing but the emptying of
// old trash deletes, and nothing here is reachable through a door.

const (
	gcIdle     = 3 * 24 * time.Hour // not offered while used this lately
	gcDepth    = 6                  // how deep in a workspace clones are looked for
	gcSizeKept = 24 * time.Hour     // how long a measured size stands
)

// gcItem is one finished workspace: why it is finished, and why it is not
// offered for removal ("" when it is).
type gcItem struct {
	Name       string `json:"name"`
	Why        string `json:"finished"`
	Kept       string `json:"kept,omitempty"`
	Bytes      int64  `json:"bytes,omitempty"`            // as last measured; 0 for not yet
	Containers int64  `json:"containers_bytes,omitempty"` // of that, its container store
	Idle       string `json:"idle,omitempty"`             // since it was last worked in
	Other      int    `json:"other_files,omitempty"`      // files beside its clones and notes: kept only in the trash
}

// gcSizes is what the watcher measured, by workspace.
type gcSize struct {
	At         int64 `json:"at"`
	Bytes      int64 `json:"bytes"`
	Containers int64 `json:"containers,omitempty"`
}

func gcSizesPath(root string) string { return filepath.Join(filepath.Dir(root), ".ws", "sizes.json") }
func gcTrash(root string) string     { return filepath.Join(filepath.Dir(root), ".trash") }

func loadSizes(root string) map[string]gcSize {
	out := map[string]gcSize{}
	if b, err := os.ReadFile(gcSizesPath(root)); err == nil {
		_ = json.Unmarshal(b, &out)
	}
	return out
}

// diskUsage is what a directory takes on disk, and of that its container
// store. Other filesystems under it are not counted.
func diskUsage(dir string) (total, containers int64) {
	top, err := os.Lstat(dir)
	if err != nil {
		return 0, 0
	}
	dev := top.Sys().(*syscall.Stat_t).Dev
	store := filepath.Join(dir, ".containers") + string(filepath.Separator)
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return nil
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok {
			return nil
		}
		if st.Dev != dev {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		n := st.Blocks * 512
		total += n
		if strings.HasPrefix(path, store) {
			containers += n
		}
		return nil
	})
	return total, containers
}

// measureNext measures the workspace whose size is oldest or unknown, and
// keeps it, and reports whether there was one. One a call: the watcher
// calls it now and then, beside its loop.
func measureNext(root string, now time.Time) (measured bool) {
	sizes := loadSizes(root)
	ents, _ := os.ReadDir(root)
	pick, oldest := "", now.Add(-gcSizeKept).UnixMilli()
	have := map[string]bool{}
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		have[e.Name()] = true
		if at := sizes[e.Name()].At; at < oldest {
			pick, oldest = e.Name(), at
		}
	}
	changed := false
	for name := range sizes {
		if !have[name] {
			delete(sizes, name)
			changed = true
		}
	}
	if pick != "" {
		total, containers := diskUsage(filepath.Join(root, pick))
		sizes[pick] = gcSize{At: time.Now().UnixMilli(), Bytes: total, Containers: containers}
		changed = true
	}
	if !changed {
		return false
	}
	if b, err := json.Marshal(sizes); err == nil {
		tmp := fmt.Sprintf("%s.%d.tmp", gcSizesPath(root), os.Getpid())
		if os.WriteFile(tmp, b, 0o644) == nil {
			_ = os.Rename(tmp, gcSizesPath(root))
		}
	}
	return pick != ""
}

// gc holds what the checks read, gathered once for a whole list.
type gc struct {
	w        world
	cfg      config
	now      time.Time
	st       state
	ps       map[string]project
	prs      map[string]string // pull request (lower case) to OPEN, MERGED or CLOSED
	openOf   map[string]string // workspace to an open pull request of the user's on its branch
	held     map[string]bool   // workspaces a sandbox holds
	live     []session
	backedUp map[string]string // what the backup copies, source to copy
	sizes    map[string]gcSize
	// unpushed asks git whether a clone holds work no remote has. A
	// variable so that tests can stand in for the jail.
	unpushed func(wsDir, clone string) (string, error)
	// Why what GitHub says cannot be relied on now ("" when it can): with
	// that unknown, nothing is offered.
	blind string
	// ask asks GitHub for the state of a pull request the watcher does
	// not follow; nil for not asking.
	ask func(pr string) (string, error)
}

func newGC(w world, cfg config, now time.Time) (*gc, error) {
	st, err := loadState(w.statePath)
	if err != nil {
		return nil, err
	}
	g := &gc{w: w, cfg: cfg, now: now, st: st, ps: readProjects(w.root), prs: map[string]string{}, openOf: map[string]string{},
		held: map[string]bool{}, live: liveSessions(w.sessionsDir), sizes: loadSizes(w.root), unpushed: unpushedIn, ask: baseState}
	gh, ok := loadGitHub()
	switch {
	case !ok:
		g.blind = "ws has not read GitHub yet, so it cannot tell which pull requests are open"
	case now.Sub(gh.Fetched) > 6*time.Hour:
		g.blind = "ws last read GitHub " + ago(now.Sub(gh.Fetched)) + " ago, so it cannot tell which pull requests are open"
	}
	heads := cloneHeads{}
	for _, p := range known(w.root, gh) {
		g.prs[strings.ToLower(p.PR)] = p.State
		if p.State == "OPEN" {
			if ws := prWorkspace(w.root, ghItem{PR: p.PR, HeadRef: p.HeadRef}, heads); ws != "" {
				g.openOf[ws] = p.PR
			}
		}
	}
	// What is asked of the user now is open, whoever wrote it.
	for _, it := range gh.Items {
		g.prs[strings.ToLower(it.PR)] = "OPEN"
		if ws := prWorkspace(w.root, it, heads); ws != "" {
			g.openOf[ws] = it.PR
		}
	}
	for _, h := range holders(w.root) {
		g.held[h.Workspace] = true
	}
	if cfg.BackupDir != "" {
		g.backedUp = backupFiles(w, cfg)
	}
	return g, nil
}

// named is the pull requests a workspace names: the one it reviews, the
// one its session gave with its status, and for a project those of its
// waves.
func (g *gc) named(name string) []string {
	dir := filepath.Join(g.w.root, name)
	var out []string
	if pr := reviewOf(dir); pr != "" {
		out = append(out, pr)
	}
	if d, ok := loadDeclared(dir); ok && d.PR != "" {
		if _, isPR := prKey(d.PR); isPR {
			out = append(out, d.PR)
		}
	}
	for _, w := range g.ps[name].Waves {
		out = append(out, w.PRs...)
	}
	return out
}

// stateOf is a pull request's state: what the watcher last read, and for
// one it does not follow (someone else's, or long merged) what GitHub
// answers now, asked once. "" when it cannot be told.
func (g *gc) stateOf(pr string) string {
	k := strings.ToLower(pr)
	if s, ok := g.prs[k]; ok {
		return s
	}
	s := ""
	if g.ask != nil {
		s, _ = g.ask(pr)
	}
	g.prs[k] = s
	return s
}

func (g *gc) over(pr string) bool {
	s := g.stateOf(pr)
	return s == "MERGED" || s == "CLOSED"
}

// finished says why a workspace is finished, or "" when it is not.
func (g *gc) finished(name string) string {
	// A verifier, which ws made for a task and noted as such, goes with
	// its task, or once its task has nothing left that a verdict is for.
	if task := g.st.Verifies[name].Task; task != "" {
		d, _ := loadDeclared(filepath.Join(g.w.root, task))
		switch {
		case !exists(g.w.root, task):
			return "its task is gone"
		case g.finished(task) != "":
			return "its task is finished"
		case len(d.Push) == 0 && d.Do != "post" && d.Do != "push":
			return "its task has nothing staged that its verdict is for"
		}
		return ""
	}
	dir := filepath.Join(g.w.root, name)
	d, said := loadDeclared(dir)
	// A project with a wave not ticked that names no pull request yet has
	// work still to come.
	unstarted := slices.ContainsFunc(g.ps[name].Waves, func(w wave) bool { return !w.Done && len(w.PRs) == 0 })
	if named := g.named(name); len(named) > 0 && !unstarted {
		why := "merged"
		for _, pr := range named {
			if !g.over(pr) {
				why = ""
				break
			}
			if g.stateOf(pr) == "CLOSED" {
				why = "closed"
			}
		}
		if why != "" {
			return "its pull requests " + why
		}
	}
	if at, ok := g.st.Parked[name]; ok && !g.w.activeAt(dir).After(time.UnixMilli(at).Add(10*time.Minute)) {
		return "you marked it done"
	}
	if said && d.State == "done" {
		return "its session said done"
	}
	return ""
}

// kept says why a finished workspace is not offered for removal, or ""
// when every check passed. deep also asks git, which is slow: without it
// the answer is "" only as far as the quick checks go.
func (g *gc) kept(name string, deep bool) string {
	dir := filepath.Join(g.w.root, name)
	real, err := filepath.EvalSymlinks(dir)
	if err != nil || !plainWorkspace(name) || name == devName || name == "control" {
		return "not a workspace ws removes"
	}
	if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() {
		return "not a directory of its own"
	}
	if g.held[name] {
		return "a sandbox is open in it"
	}
	for _, s := range g.live {
		if s.Cwd == dir || s.Cwd == real || strings.HasPrefix(s.Cwd, dir+"/") || strings.HasPrefix(s.Cwd, real+"/") {
			return "a session runs in it"
		}
	}
	if g.blind != "" {
		return g.blind
	}
	// A pull request it names, unless GitHub says it is over.
	for _, pr := range g.named(name) {
		if !g.over(pr) {
			return pr + " is not known to be merged or closed"
		}
	}
	if pr := g.openOf[name]; pr != "" {
		return pr + " is still open"
	}
	// A project, while any of its waves is open; a task, while its project is.
	open := func(p project) bool {
		return slices.ContainsFunc(p.Waves, func(w wave) bool {
			return !w.Done && (len(w.PRs) == 0 || slices.ContainsFunc(w.PRs, func(pr string) bool {
				return !g.over(pr)
			}))
		})
	}
	if p, ok := g.ps[name]; ok && open(p) {
		return "a project with open waves"
	}
	task := name
	if t := g.st.Verifies[name].Task; t != "" {
		task = t
	}
	if of := managerOf(g.w.root, task, g.ps, g.st); of != "" && of != name && open(g.ps[of]) && !strings.HasPrefix(g.finished(task), "its pull requests") {
		return "a task of " + of + ", which is not finished"
	}
	if d, ok := loadDeclared(dir); ok && len(d.Push) > 0 && d.State != "done" {
		return "it has work staged to push"
	}
	if n := len(openDrafts(dir, "")); n > 0 {
		return plural(n, "reply") + " drafted and not posted"
	}
	if stagedForGitHub(dir) {
		return "it has something staged to post"
	}
	if n := len(pendingLinear(dir)); n > 0 {
		return plural(n, "update") + " for Linear not posted"
	}
	if last := g.w.activeAt(dir); g.now.Sub(last) < gcIdle {
		return "worked in " + ago(g.now.Sub(last)) + " ago"
	}
	if at, ok := g.st.Opened[name]; ok && g.now.Sub(time.UnixMilli(at)) < gcIdle {
		return "you opened it " + ago(g.now.Sub(time.UnixMilli(at))) + " ago"
	}
	// Its notes must be where the machine's backups reach.
	if g.cfg.BackupDir == "" {
		return "backups are off, so its notes would exist nowhere else"
	}
	if age, ok := backupAge(g.cfg, g.now); !ok || age > 2*time.Hour {
		return "the backup has not run lately"
	}
	for src, rel := range g.backedUp {
		if strings.HasPrefix(src, dir+"/") && !same(src, filepath.Join(g.cfg.BackupDir, rel)) {
			return "its notes are not in the backup yet (" + filepath.Base(src) + ")"
		}
	}
	if !deep {
		return ""
	}
	clones, err := clonesIn(dir)
	if err != nil {
		return "its clones could not be listed: " + one(err.Error(), 80)
	}
	for _, c := range clones {
		rel, _ := filepath.Rel(dir, c)
		what, err := g.unpushed(dir, c)
		if err != nil {
			return "git could not be asked about " + rel + ", so it may hold work"
		}
		if what != "" {
			return rel + " holds " + what
		}
	}
	return ""
}

// clonesIn finds the git repositories and worktrees in a workspace: every
// directory with a .git, down to gcDepth. A repository is not looked
// into for more: git itself reports on what is inside it.
func clonesIn(dir string) ([]string, error) {
	var out []string
	var walk func(d string, depth int) error
	walk = func(d string, depth int) error {
		if isRepo(d) {
			out = append(out, d)
			return nil
		}
		ents, err := os.ReadDir(d)
		if err != nil {
			return err
		}
		if depth >= gcDepth {
			// Not looked into further: what is below may be a clone.
			if slices.ContainsFunc(ents, func(e os.DirEntry) bool { return e.IsDir() }) {
				return fmt.Errorf("%s is nested deeper than ws looks", d)
			}
			return nil
		}
		for _, e := range ents {
			if !e.IsDir() || e.Name() == ".containers" || e.Name() == "node_modules" {
				continue
			}
			if err := walk(filepath.Join(d, e.Name()), depth+1); err != nil {
				return err
			}
		}
		return nil
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, e := range ents {
		if e.IsDir() && e.Name() != ".containers" {
			if err := walk(filepath.Join(dir, e.Name()), 1); err != nil {
				return nil, err
			}
		}
	}
	// The workspace itself may be a repository.
	if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
		out = append(out, dir)
	}
	return out, nil
}

// unpushedIn asks git, in the jail, whether a clone holds work that no
// remote has, and says what in a few words ("" for nothing). Any failure
// is an error: it must never read as "nothing".
func unpushedIn(wsDir, clone string) (string, error) {
	real, err := filepath.EvalSymlinks(wsDir)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(wsDir, clone)
	if err != nil {
		return "", err
	}
	run := func(args ...string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		cmd, err := jailedGitIn(ctx, real, wsDir, filepath.Join(real, rel), false, nil,
			append([]string{"-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null"}, args...)...)
		if err != nil {
			return "", err
		}
		b, err := cmd.Output()
		return strings.TrimSpace(string(b)), err
	}
	status, err := run("status", "--porcelain=v1", "--untracked-files=all")
	if err != nil {
		return "", err
	}
	if status != "" {
		return plural(len(strings.Split(status, "\n")), "file") + " changed or new, not committed", nil
	}
	// Commits on any branch, or where it stands on none, which no remote
	// has. Commits that only the reflog still knows (left behind by an
	// amend, a rebase, or a checkout away from a detached commit) are not
	// counted: every rebase leaves some, and the trash keeps them a while.
	ahead, err := run("rev-list", "--branches", "HEAD", "--not", "--remotes", "--max-count=1")
	if err != nil {
		// With no commit where it stands (a new repository, or a branch
		// begun from nothing), the branches alone are asked about. Any
		// other failure is one.
		if head, e := run("rev-parse", "--verify", "-q", "HEAD"); e == nil || head != "" {
			return "", err
		}
		if ahead, err = run("rev-list", "--branches", "--not", "--remotes", "--max-count=1"); err != nil {
			return "", err
		}
	}
	// A repository inside this one that git is told to ignore is not
	// reported on by it: it may hold work of its own.
	ignored, err := run("status", "--porcelain=v1", "--ignored", "--untracked-files=normal")
	if err != nil {
		return "", err
	}
	for _, l := range strings.Split(ignored, "\n") {
		if p, ok := strings.CutPrefix(l, "!! "); ok {
			p = strings.Trim(p, `"`)
			if isRepo(filepath.Join(clone, p)) {
				return "another repository in " + strings.TrimSuffix(p, "/") + ", which git ignores", nil
			}
		}
	}
	if ahead != "" {
		return "commits that were never pushed", nil
	}
	stash, err := run("stash", "list")
	if err != nil {
		return "", err
	}
	if stash != "" {
		return "stashed changes", nil
	}
	return "", nil
}

// list is every finished workspace, the ones that may go first.
func (g *gc) list(deep bool, progress func(string)) []gcItem {
	ents, _ := os.ReadDir(g.w.root)
	var out []gcItem
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		why := g.finished(name)
		if why == "" {
			continue
		}
		if progress != nil {
			progress(name)
		}
		it := gcItem{Name: name, Why: why, Kept: g.kept(name, deep), Bytes: g.sizes[name].Bytes, Containers: g.sizes[name].Containers}
		dir := filepath.Join(g.w.root, name)
		if last := g.w.activeAt(dir); !last.IsZero() {
			it.Idle = ago(g.now.Sub(last))
		}
		it.Other = otherFiles(dir)
		out = append(out, it)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if (out[i].Kept == "") != (out[j].Kept == "") {
			return out[i].Kept == ""
		}
		return out[i].Bytes > out[j].Bytes
	})
	return out
}

// otherFiles counts what is at the top of a workspace beside its clones,
// its notes and what ws and Claude keep there: files that are in no
// remote and no backup, and so live on only in the trash.
func otherFiles(dir string) (n int) {
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		name := e.Name()
		if strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".md") {
			continue
		}
		p := filepath.Join(dir, name)
		if !e.IsDir() {
			n++
			continue
		}
		if cs, err := clonesIn(dir); err == nil && slices.ContainsFunc(cs, func(c string) bool { return c == p || strings.HasPrefix(c, p+"/") }) {
			continue
		}
		if m, _ := filepath.Match("pr*review*", name); m {
			continue
		}
		n++
	}
	return n
}

func gb(n int64) string {
	switch {
	case n <= 0:
		return "not measured"
	case n < 1<<30:
		return fmt.Sprintf("%d MB", n>>20)
	}
	return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
}

// printGC prints the list.
func printGC(out io.Writer, items []gcItem, trash []trashed, now time.Time, keepDays int) {
	var safe, kept []gcItem
	var free int64
	for _, it := range items {
		if it.Kept == "" {
			safe = append(safe, it)
			free += it.Bytes
		} else {
			kept = append(kept, it)
		}
	}
	if len(safe) == 0 {
		fmt.Fprintln(out, "Nothing is safe to remove.")
	} else {
		fmt.Fprintf(out, "%sSafe to remove: %s, %s%s (ws gc --remove)\n", bold, plural(len(safe), "workspace"), gb(free), reset)
		for _, it := range safe {
			note := ""
			if it.Other > 0 {
				note = fmt.Sprintf("; %s beside its clones and notes, kept only in the trash", plural(it.Other, "other file"))
			}
			fmt.Fprintf(out, "  %-44s %10s  %s, idle %s%s\n", plain(it.Name), gb(it.Bytes), it.Why, it.Idle, note)
		}
	}
	if len(kept) > 0 {
		fmt.Fprintf(out, "\n%sFinished, but kept: %s%s\n", bold, plural(len(kept), "workspace"), reset)
		for _, it := range kept {
			fmt.Fprintf(out, "  %-44s %10s  %s: %s\n", plain(it.Name), gb(it.Bytes), it.Why, plain(it.Kept))
		}
	}
	if len(trash) > 0 {
		var n int64
		for _, t := range trash {
			n += t.Bytes
		}
		fmt.Fprintf(out, "\n%sIn the trash: %s, %s%s (ws gc --trash)\n", bold, plural(len(trash), "workspace"), gb(n), reset)
	}
}

// The trash.

// trashed is one removed workspace: a directory in the trash holding the
// workspace as it was, its conversations, and this note of where each
// came from and what the state said of it.
type trashed struct {
	Name  string                     `json:"name"`
	At    int64                      `json:"at"`
	Why   string                     `json:"why"`
	Bytes int64                      `json:"bytes,omitempty"`
	Moved map[string]string          `json:"moved"` // name in the trash entry to where it was
	State map[string]json.RawMessage `json:"state,omitempty"`
	dir   string
}

func listTrash(root string) []trashed {
	ents, _ := os.ReadDir(gcTrash(root))
	var out []trashed
	for _, e := range ents {
		dir := filepath.Join(gcTrash(root), e.Name())
		b, err := os.ReadFile(filepath.Join(dir, "TRASHED.json"))
		if err != nil {
			continue
		}
		var t trashed
		if json.Unmarshal(b, &t) == nil && t.Name != "" {
			t.dir = dir
			out = append(out, t)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].At < out[j].At })
	return out
}

// tryLock takes a workspace's sandbox lock without waiting, and gives
// what releases it. ok is false when a sandbox holds it.
func tryLock(dir string) (release func(), ok bool) {
	// Making the lock where there was none must not count as the
	// workspace having been worked in: its time is put back.
	was, werr := os.Stat(dir)
	if _, err := os.Lstat(filepath.Join(dir, ".sandbox.lock")); err == nil {
		werr = errors.New("there already")
	}
	defer func() {
		if werr == nil {
			_ = os.Chtimes(dir, was.ModTime(), was.ModTime())
		}
	}()
	fd, err := syscall.Open(filepath.Join(dir, ".sandbox.lock"), syscall.O_RDWR|syscall.O_CREAT|syscall.O_CLOEXEC, 0o644)
	if err != nil {
		return nil, false
	}
	if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		syscall.Close(fd)
		return nil, false
	}
	return func() { syscall.Close(fd) }, true
}

// talksOf is the folders of Claude's conversations that belong to a
// workspace: the one for the workspace itself and those for directories
// in it. A folder is named after its directory with every character that
// is no letter or digit made a dash, so another workspace whose name
// begins with this one's must not be taken for a directory in it: a
// folder goes to the workspace with the longest name that fits.
func (w world) talksOf(name string) []string {
	enc := func(p string) string { return notAlnum.ReplaceAllString(p, "-") }
	roots := []string{w.root}
	if real, err := filepath.EvalSymlinks(w.root); err == nil && real != w.root {
		roots = append(roots, real)
	}
	others, _ := os.ReadDir(w.root)
	var out []string
	for _, root := range roots {
		mine := enc(filepath.Join(root, name))
		folders, _ := filepath.Glob(filepath.Join(w.projectsDir, mine+"*"))
		for _, f := range folders {
			base := filepath.Base(f)
			if base != mine && !strings.HasPrefix(base, mine+"-") {
				continue
			}
			longer := slices.ContainsFunc(others, func(o os.DirEntry) bool {
				other := enc(filepath.Join(root, o.Name()))
				return o.Name() != name && len(other) > len(mine) && (base == other || strings.HasPrefix(base, other+"-"))
			})
			if !longer {
				out = append(out, f)
			}
		}
	}
	return out
}

// stateKeys moves what the state file says of a name out of it (take) or
// back into it. Under the state's lock, on the file as it is: every map
// in it that has the name as a key, whatever it is for.
func stateKeys(statePath, name string, put map[string]json.RawMessage) (taken map[string]json.RawMessage, err error) {
	err = verifyLocked(statePath, func() error {
		b, err := os.ReadFile(statePath)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		var all map[string]json.RawMessage
		if err := json.Unmarshal(b, &all); err != nil {
			return err
		}
		taken = map[string]json.RawMessage{}
		changed := false
		for field, raw := range all {
			var m map[string]json.RawMessage
			if json.Unmarshal(raw, &m) != nil || m == nil {
				continue
			}
			if put == nil {
				v, ok := m[name]
				if !ok {
					continue
				}
				taken[field] = v
				delete(m, name)
			} else {
				v, ok := put[field]
				if _, have := m[name]; !ok || have {
					continue
				}
				m[name] = v
			}
			nb, err := json.Marshal(m)
			if err != nil {
				return err
			}
			all[field], changed = nb, true
		}
		// A map the state no longer has, because this was all it held.
		for field, v := range put {
			var m map[string]json.RawMessage
			if raw, ok := all[field]; ok && json.Unmarshal(raw, &m) == nil && m != nil {
				continue
			}
			nb, err := json.Marshal(map[string]json.RawMessage{name: v})
			if err != nil {
				return err
			}
			all[field], changed = nb, true
		}
		if !changed {
			return nil
		}
		nb, err := json.MarshalIndent(all, "", "  ")
		if err != nil {
			return err
		}
		tmp := fmt.Sprintf("%s.%d.gc.tmp", statePath, os.Getpid())
		if err := os.WriteFile(tmp, append(nb, '\n'), 0o644); err != nil {
			return err
		}
		return os.Rename(tmp, statePath)
	})
	return taken, err
}

// remove moves a workspace to the trash. Every check is made again, now
// and with git, under the workspace's lock: what the list said a moment
// ago is not relied on.
func (g *gc) remove(name string) error {
	dir := filepath.Join(g.w.root, name)
	why := g.finished(name)
	if why == "" {
		return fmt.Errorf("%s is not finished", name)
	}
	release, ok := tryLock(dir)
	if !ok {
		return fmt.Errorf("%s: a sandbox is open in it", name)
	}
	defer release()
	if kept := g.kept(name, true); kept != "" {
		return fmt.Errorf("%s is kept: %s", name, kept)
	}
	entry := filepath.Join(gcTrash(g.w.root), fmt.Sprintf("%s.%d", name, g.now.UnixMilli()))
	if err := os.MkdirAll(entry, 0o700); err != nil {
		return err
	}
	t := trashed{Name: name, At: g.now.UnixMilli(), Why: why, Bytes: g.sizes[name].Bytes, Moved: map[string]string{}}
	talks := g.w.talksOf(name)
	note := func() error {
		b, err := json.MarshalIndent(t, "", "  ")
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(entry, "TRASHED.json"), append(b, '\n'), 0o600)
	}
	// The note first, so that an entry is never without one; then the
	// workspace, in one step, which is what makes it gone.
	t.Moved["workspace"] = dir
	if err := note(); err != nil {
		return err
	}
	if err := os.Rename(dir, filepath.Join(entry, "workspace")); err != nil {
		_ = os.RemoveAll(entry)
		return fmt.Errorf("%s could not be moved to the trash: %w", name, err)
	}
	// Its conversations, where they can be moved: on another disk they
	// stay where they are, and are named for removal by hand.
	for i, f := range talks {
		as := fmt.Sprintf("talk-%d", i)
		if err := os.Rename(f, filepath.Join(entry, as)); err == nil {
			t.Moved[as] = f
		}
	}
	if folder := sessionsFolder(g.w.home(), dir); gcIsDir(folder) {
		if err := os.Rename(folder, filepath.Join(entry, "sessions")); err == nil {
			t.Moved["sessions"] = folder
		}
	}
	if taken, err := stateKeys(g.w.statePath, name, nil); err == nil {
		t.State = taken
	}
	return note()
}

// restore brings a workspace back from the trash, with what was moved
// beside it and what the state said of it.
func restoreTrashed(w world, name string) error {
	var t *trashed
	for _, e := range listTrash(w.root) {
		if e.Name == name {
			t = &e // the newest of that name
		}
	}
	if t == nil {
		return fmt.Errorf("%s is not in the trash (ws gc --trash)", name)
	}
	dst := t.Moved["workspace"]
	if dst == "" || filepath.Dir(dst) != w.root {
		return fmt.Errorf("%s: its note does not say where it was", name)
	}
	if _, err := os.Lstat(dst); err == nil {
		return fmt.Errorf("a workspace named %s exists again: rename or remove it first", name)
	}
	if err := os.Rename(filepath.Join(t.dir, "workspace"), dst); err != nil {
		return err
	}
	// What was moved beside it goes back where nothing has taken its
	// place. The rest stays in the trash, which is then kept.
	var left []string
	for as, to := range t.Moved {
		if as == "workspace" {
			continue
		}
		if _, err := os.Lstat(filepath.Join(t.dir, as)); err != nil {
			continue // was never moved
		}
		if _, err := os.Lstat(to); err == nil {
			left = append(left, to)
			continue
		}
		_ = os.MkdirAll(filepath.Dir(to), 0o755)
		if err := os.Rename(filepath.Join(t.dir, as), to); err != nil {
			left = append(left, to)
		}
	}
	if len(t.State) > 0 {
		if _, err := stateKeys(w.statePath, name, t.State); err != nil {
			return fmt.Errorf("%s is back, but what the list knew of it (done, links, priority) was not put back, and is kept in %s: %w", name, t.dir, err)
		}
	}
	if len(left) > 0 {
		slices.Sort(left)
		return fmt.Errorf("%s is back, but %s of its conversations could not be: something is there again (%s). They are kept in %s", name, plural(len(left), "folder"), strings.Join(left, ", "), t.dir)
	}
	return deleteEntry(t.dir)
}

// isRepo reports whether a directory is a git repository: a clone or a
// worktree (a .git in it), or a bare one.
func isRepo(d string) bool {
	if _, err := os.Lstat(filepath.Join(d, ".git")); err == nil {
		return true
	}
	_, head := os.Stat(filepath.Join(d, "HEAD"))
	return head == nil && gcIsDir(filepath.Join(d, "objects")) && gcIsDir(filepath.Join(d, "refs"))
}

// deleteEntry deletes one entry of the trash for good. It is first given
// a name that marks it as going, so that one cut short part-way (the
// machine stopping) is not left as a directory nothing lists: sweepTrash
// finishes it.
func deleteEntry(dir string) error {
	going := dir
	if !strings.HasSuffix(dir, goingSuffix) {
		going = dir + goingSuffix
		if err := os.Rename(dir, going); err != nil {
			return err
		}
	}
	return removeAll(going)
}

const goingSuffix = ".deleting"

// sweepTrash finishes deletions that were cut short.
func sweepTrash(root string) {
	ents, _ := os.ReadDir(gcTrash(root))
	for _, e := range ents {
		if strings.HasSuffix(e.Name(), goingSuffix) {
			_ = removeAll(filepath.Join(gcTrash(root), e.Name()))
		}
	}
}

// removeAll deletes a tree for good, also where a build or a container
// left directories that cannot be written to.
func removeAll(dir string) error {
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = os.Chmod(path, 0o700)
		}
		return nil
	})
	return os.RemoveAll(dir)
}

// expireTrash deletes what has been in the trash for longer than days;
// 0 keeps everything. It is the only place ws deletes a workspace.
func expireTrash(root string, days int, now time.Time) (gone []string) {
	sweepTrash(root)
	if days <= 0 {
		return nil
	}
	for _, t := range listTrash(root) {
		if now.Sub(time.UnixMilli(t.At)) < time.Duration(days)*24*time.Hour {
			continue
		}
		// Only a directory that is in the trash and nowhere else.
		if filepath.Dir(t.dir) != gcTrash(root) {
			continue
		}
		if deleteEntry(t.dir) == nil {
			gone = append(gone, t.Name)
		}
	}
	return gone
}

// dropContainers deletes the container store of a workspace no sandbox
// holds: images are pulled again when next needed.
func dropContainers(root string, held map[string]bool, name string) (freed int64, err error) {
	dir := filepath.Join(root, name)
	store := filepath.Join(dir, ".containers")
	if !plainWorkspace(name) || !gcIsDir(store) {
		return 0, nil
	}
	if held[name] {
		return 0, fmt.Errorf("%s: a sandbox is open in it", name)
	}
	release, ok := tryLock(dir)
	if !ok {
		return 0, fmt.Errorf("%s: a sandbox is open in it", name)
	}
	defer release()
	freed, _ = diskUsage(store)
	// Clearing it is not work in the workspace: its time stays.
	if was, err := os.Stat(dir); err == nil {
		defer os.Chtimes(dir, was.ModTime(), was.ModTime())
	}
	// Renamed aside first: a sandbox started meanwhile finds no store, and
	// makes a new one, not half of the old.
	aside := filepath.Join(dir, fmt.Sprintf(".containers.gone.%d", os.Getpid()))
	if err := os.Rename(store, aside); err != nil {
		return 0, err
	}
	return freed, removeAll(aside)
}

func gcIsDir(p string) bool {
	fi, err := os.Lstat(p)
	return err == nil && fi.IsDir()
}

// gcCommand is `ws gc`: the list, or with one of the options what it
// names. in and out are the terminal: everything that removes asks.
func gcCommand(w world, cfg config, in io.Reader, out io.Writer, names []string, remove, containers, showTrash, empty, asJSON bool, restore string) error {
	now := time.Now()
	asking := remove || containers || empty
	if asking && (!term(os.Stdin) || !term(os.Stdout)) {
		return fmt.Errorf("ws gc asks before it removes anything, so that runs only on a terminal")
	}
	// The whole line is the answer: a second word must not answer the
	// next question.
	lines := bufio.NewReader(in)
	read := func(prompt string) string {
		fmt.Fprint(out, prompt)
		s, _ := lines.ReadString('\n')
		return strings.ToLower(strings.TrimSpace(s))
	}
	switch {
	case restore != "":
		if err := restoreTrashed(w, restore); err != nil {
			return err
		}
		fmt.Fprintf(out, "%s is back.\n", restore)
		return nil
	case showTrash || empty:
		trash := listTrash(w.root)
		if len(trash) == 0 {
			fmt.Fprintln(out, "The trash is empty.")
			return nil
		}
		for _, t := range trash {
			goes := "kept until you empty it"
			if cfg.TrashKeepDays > 0 {
				goes = "deleted " + time.UnixMilli(t.At).Add(time.Duration(cfg.TrashKeepDays)*24*time.Hour).Format("02/01/2006")
			}
			fmt.Fprintf(out, "  %-44s %10s  removed %s (%s), %s\n", plain(t.Name), gb(t.Bytes), time.UnixMilli(t.At).Format("02/01/2006"), t.Why, goes)
		}
		if !empty {
			fmt.Fprintln(out, "\nws gc --restore <name> brings one back.")
			return nil
		}
		failed := 0
		if a := read(fmt.Sprintf("\nDelete these %d for good? This cannot be undone. [y]es  [N]o: ", len(trash))); a != "y" && a != "yes" {
			fmt.Fprintln(out, "Nothing deleted.")
			return nil
		}
		for _, t := range trash {
			if filepath.Dir(t.dir) != gcTrash(w.root) {
				continue
			}
			if err := deleteEntry(t.dir); err != nil {
				failed++
				fmt.Fprintf(out, "%s: %s\n", t.Name, err)
			}
		}
		if failed > 0 {
			return fmt.Errorf("%d of %d could not be deleted, and are still in the trash", failed, len(trash))
		}
		fmt.Fprintln(out, "The trash is empty.")
		return nil
	}
	g, err := newGC(w, cfg, now)
	if err != nil {
		return err
	}
	if containers {
		type store struct {
			name string
			n    int64
		}
		var stores []store
		var total int64
		ents, _ := os.ReadDir(w.root)
		for _, e := range ents {
			if len(names) > 0 && !slices.Contains(names, e.Name()) {
				continue
			}
			if g.held[e.Name()] || !gcIsDir(filepath.Join(w.root, e.Name(), ".containers")) {
				continue
			}
			n := g.sizes[e.Name()].Containers
			if n == 0 && g.sizes[e.Name()].At != 0 {
				continue // measured, and empty
			}
			stores = append(stores, store{e.Name(), n})
			total += n
		}
		if len(stores) == 0 {
			fmt.Fprintln(out, "No container store to clear: none but those of open sandboxes.")
			return nil
		}
		sort.Slice(stores, func(i, j int) bool { return stores[i].n > stores[j].n })
		for _, s := range stores {
			fmt.Fprintf(out, "  %-44s %10s\n", plain(s.name), gb(s.n))
		}
		a := read(fmt.Sprintf("\nClear the container stores of these %s (%s measured)? Images are pulled again when needed. [y]es  [N]o: ", plural(len(stores), "workspace"), gb(total)))
		if a != "y" && a != "yes" {
			fmt.Fprintln(out, "Nothing cleared.")
			return nil
		}
		var freed int64
		for _, s := range stores {
			n, err := dropContainers(w.root, g.held, s.name)
			if err != nil {
				fmt.Fprintf(out, "%s: not cleared: %s\n", s.name, err)
				continue
			}
			freed += n
		}
		fmt.Fprintf(out, "Cleared: %s.\n", gb(freed))
		return nil
	}
	if !asJSON {
		fmt.Fprintf(out, "%sLooking at every finished workspace, asking git about each clone and measuring what has no size yet: this takes a while, the first time most of all.%s\n", dim, reset)
	}
	items := g.list(true, nil)
	g.measure(items)
	if len(names) > 0 {
		items = slices.DeleteFunc(items, func(it gcItem) bool { return !slices.Contains(names, it.Name) })
		for _, n := range names {
			if !slices.ContainsFunc(items, func(it gcItem) bool { return it.Name == n }) {
				fmt.Fprintf(out, "%s is not finished, or is no workspace: left alone.\n", n)
			}
		}
	}
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(struct {
			Items []gcItem  `json:"workspaces"`
			Trash []trashed `json:"trash"`
		}{items, listTrash(w.root)})
	}
	printGC(out, items, listTrash(w.root), now, cfg.TrashKeepDays)
	if !remove {
		return nil
	}
	var safe []gcItem
	for _, it := range items {
		if it.Kept == "" {
			safe = append(safe, it)
		}
	}
	if len(safe) == 0 {
		return nil
	}
	keep := "until you empty the trash"
	if cfg.TrashKeepDays > 0 {
		keep = fmt.Sprintf("for %d days", cfg.TrashKeepDays)
	}
	a := read(fmt.Sprintf("\nMove these %s to the trash? They can be brought back %s. [y]es all  [o]ne by one  [N]o: ", plural(len(safe), "workspace"), keep))
	if a != "y" && a != "yes" && a != "o" {
		fmt.Fprintln(out, "Nothing removed.")
		return nil
	}
	moved := 0
	// The weekly line on the intake list said what was true before this:
	// it is brought up to date, or taken off when nothing is left.
	var went []string
	defer func() {
		if len(went) == 0 {
			return
		}
		left := slices.DeleteFunc(slices.Clone(items), func(it gcItem) bool { return slices.Contains(went, it.Name) })
		if err := fileGCLine(w.statePath, gcReportText(left), time.Now(), true); err != nil {
			fmt.Fprintf(out, "%sThe line on the intake list was not brought up to date: %s%s\n", dim, plain(err.Error()), reset)
		}
	}()
	for _, it := range safe {
		if a == "o" {
			switch read(fmt.Sprintf("%s (%s, %s)? [y]es  [n]o  [q]uit: ", plain(it.Name), gb(it.Bytes), it.Why)) {
			case "y", "yes":
			case "q", "quit":
				fmt.Fprintf(out, "%s moved to the trash.\n", plural(moved, "workspace"))
				return nil
			default:
				continue
			}
		}
		// Checked again, now: the list is a moment old.
		g.now = time.Now()
		if err := g.remove(it.Name); err != nil {
			fmt.Fprintf(out, "%sNot removed: %s%s\n", yellow, plain(err.Error()), reset)
			continue
		}
		moved++
		went = append(went, it.Name)
		fmt.Fprintf(out, "%s: in the trash.\n", plain(it.Name))
	}
	fmt.Fprintf(out, "%s moved to the trash. ws gc --restore <name> brings one back.\n", plural(moved, "workspace"))
	return nil
}

// gcFrom is how what the weekly look files on the intake list is marked.
const gcFrom = "ws: clean-up"

func gcReportPath(root string) string {
	return filepath.Join(filepath.Dir(root), ".ws", "gc-report.json")
}

// gcReportText is the line for the user: how much is safe to remove, and
// what else is finished. "" when there is nothing to say.
func gcReportText(items []gcItem) string {
	var safe, kept, unsized int
	var free int64
	for _, it := range items {
		if it.Kept != "" {
			kept++
			continue
		}
		safe++
		free += it.Bytes
		if it.Bytes == 0 {
			unsized++
		}
	}
	if safe == 0 {
		return ""
	}
	size := gb(free)
	switch {
	case unsized == safe:
		size = "size not measured yet"
	case unsized > 0:
		size += fmt.Sprintf(", %d not measured yet", unsized)
	}
	text := fmt.Sprintf("%s finished and safe to remove (%s): ws gc lists them, ws gc --remove moves them to the trash.",
		plural(safe, "workspace")+" "+map[bool]string{true: "is", false: "are"}[safe == 1], size)
	if kept > 0 {
		text += fmt.Sprintf(" %d more finished but kept, each with its reason.", kept)
	}
	return text
}

// gcReport is the weekly look, run with no terminal: it works the list
// out as `ws gc` does, keeps it for reading, and files one line on the
// intake list when something is safe to remove, in place of last week's.
// It removes nothing.
func gcReport(w world, cfg config, out io.Writer, now time.Time) error {
	g, err := newGC(w, cfg, now)
	if err != nil {
		return err
	}
	if g.blind != "" {
		return fmt.Errorf("nothing looked at: %s", g.blind)
	}
	items := g.list(true, nil)
	g.measure(items)
	if b, err := json.MarshalIndent(struct {
		At    int64     `json:"at"`
		Items []gcItem  `json:"workspaces"`
		Trash []trashed `json:"trash"`
	}{now.UnixMilli(), items, listTrash(w.root)}, "", "  "); err == nil {
		tmp := fmt.Sprintf("%s.%d.tmp", gcReportPath(w.root), os.Getpid())
		if os.WriteFile(tmp, append(b, '\n'), 0o644) == nil {
			_ = os.Rename(tmp, gcReportPath(w.root))
		}
	}
	text := gcReportText(items)
	if err := fileGCLine(w.statePath, text, now, false); err != nil {
		return err
	}
	if text == "" {
		text = "Nothing is safe to remove."
	}
	fmt.Fprintln(out, text)
	return nil
}

// fileGCLine puts the weekly line on the intake list in place of the one
// before it, which said what was true then; with no text it only takes
// that one off. Once a week, however often it is run. With onlyReplace it
// changes a line that is there and adds none.
func fileGCLine(statePath, text string, now time.Time, onlyReplace bool) error {
	year, week := now.ISOWeek()
	key := fmt.Sprintf("gc-%d-W%02d", year, week)
	return intakeLocked(statePath, func(l *intakeList) (bool, error) {
		var stale []int
		for _, it := range l.Items {
			if it.From == gcFrom {
				stale = append(stale, it.N)
			}
		}
		gone := l.done(now, stale...)
		// After a removal the line is brought up to date where there is
		// one: one the user took off is not put back.
		if text == "" || (onlyReplace && len(gone) == 0) {
			return len(gone) > 0, nil
		}
		// A line taken off above is put back as it now reads.
		if len(gone) > 0 {
			delete(l.Seen, key)
		}
		return l.add(text, gcFrom, "", key, now) > 0 || len(gone) > 0, nil
	})
}

// measure fills in the sizes the watcher has not got to yet, or that are
// old, for the workspaces listed, a few at once, and keeps them for the
// next look. `ws gc` is slow already, and a list without sizes says little.
func (g *gc) measure(items []gcItem) {
	type got struct {
		i           int
		total, cont int64
	}
	var want []int
	for i, it := range items {
		if s := g.sizes[it.Name]; s.At == 0 || g.now.Sub(time.UnixMilli(s.At)) > 7*24*time.Hour {
			want = append(want, i)
		}
	}
	if len(want) == 0 {
		return
	}
	jobs, done := make(chan int), make(chan got)
	for range 4 {
		go func() {
			for i := range jobs {
				total, cont := diskUsage(filepath.Join(g.w.root, items[i].Name))
				done <- got{i, total, cont}
			}
		}()
	}
	go func() {
		for _, i := range want {
			jobs <- i
		}
		close(jobs)
	}()
	for range want {
		r := <-done
		items[r.i].Bytes, items[r.i].Containers = r.total, r.cont
		g.sizes[items[r.i].Name] = gcSize{At: time.Now().UnixMilli(), Bytes: r.total, Containers: r.cont}
	}
	// Over what the watcher has written meanwhile, for these names only.
	all := loadSizes(g.w.root)
	for _, i := range want {
		all[items[i].Name] = g.sizes[items[i].Name]
	}
	if b, err := json.Marshal(all); err == nil {
		tmp := fmt.Sprintf("%s.%d.tmp", gcSizesPath(g.w.root), os.Getpid())
		if os.MkdirAll(filepath.Dir(tmp), 0o755) == nil && os.WriteFile(tmp, b, 0o644) == nil {
			_ = os.Rename(tmp, gcSizesPath(g.w.root))
		}
	}
	sort.SliceStable(items, func(i, j int) bool {
		if (items[i].Kept == "") != (items[j].Kept == "") {
			return items[i].Kept == ""
		}
		return items[i].Bytes > items[j].Bytes
	})
}
