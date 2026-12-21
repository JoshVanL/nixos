package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
)

// A Claude session reads its CLAUDE.md files and its list of skills when it
// starts, so a change to them reaches a running session only by restarting
// it. Each sandbox remembers the instructions it started with; when those on
// disk are different, the watcher restarts it, with its conversation carried
// on, once it is idle and nothing else runs in it.

// storePath matches a path's start in the Nix store, up to the name of what
// is there: the part that differs from one build to the next.
var storePath = regexp.MustCompile(`/nix/store/[0-9a-z]{32}-`)

// instructions is a fingerprint of what a session is told at its start: the
// global CLAUDE.md, the CLAUDE.md new workspaces get, every skill, and the
// tokens its sandbox is given.
func instructions(cfg config, home string) string {
	h := sha256.New()
	add := func(name string, b []byte) { fmt.Fprintf(h, "%s %d\n%s\n", name, len(b), b) }
	b, _ := os.ReadFile(filepath.Join(home, ".claude", "CLAUDE.md"))
	add("global", b)
	if cfg.ClaudeMD != "" {
		b, _ = os.ReadFile(cfg.ClaudeMD)
		add("workspace", b)
	}
	// The hooks a session runs under are read at its start too.
	var settings struct {
		Hooks json.RawMessage `json:"hooks"`
	}
	if b, err := os.ReadFile(filepath.Join(home, ".claude", "settings.json")); err == nil && json.Unmarshal(b, &settings) == nil {
		if h := strings.TrimSpace(string(settings.Hooks)); h != "" && h != "{}" && h != "null" {
			// Without where a program sits in the Nix store: that changes
			// with every build of it, which is no change to what a session
			// is told, and would have every session restarted for it.
			add("hooks", storePath.ReplaceAll(settings.Hooks, []byte("/nix/store/")))
		}
	}
	// The tokens a sandbox is given are read at its start as well: one
	// that was rotated reaches a running session only by a restart. As a
	// digest: the token itself goes nowhere.
	names := tokenNames(cfg)
	for _, n := range names {
		if tok := readToken(cfg.Tokens[n]); tok != "" {
			add("token "+n, []byte(tokenDigest(tok)))
		}
	}
	skills := filepath.Join(home, ".claude", "skills")
	entries, _ := os.ReadDir(skills)
	for _, e := range entries {
		// Where a link leads says when a packaged skill changed, whichever
		// of its files did.
		to, _ := filepath.EvalSymlinks(filepath.Join(skills, e.Name()))
		b, _ = os.ReadFile(filepath.Join(skills, e.Name(), "SKILL.md"))
		add("skill "+e.Name()+" "+to, b)
	}
	return fmt.Sprintf("%x", h.Sum(nil))[:16]
}

// templateMark is where a workspace records the CLAUDE.md that ws gave it,
// as its checksum, so that ws can tell its own copy from one edited since.
func templateMark(dir string) string { return filepath.Join(dir, ".claude", "ws-claude-md.sha256") }

func sum(b []byte) string { return fmt.Sprintf("%x", sha256.Sum256(b)) }

// refreshTemplate brings a workspace's CLAUDE.md up to the current one for
// new workspaces, as long as it is still the copy ws wrote. One that was
// edited since is the workspace's own and is left alone.
func refreshTemplate(cfg config, dir string) {
	if cfg.ClaudeMD == "" {
		return
	}
	want, err := os.ReadFile(cfg.ClaudeMD)
	if err != nil {
		return
	}
	md := filepath.Join(dir, "CLAUDE.md")
	have, err := os.ReadFile(md)
	mark, _ := os.ReadFile(templateMark(dir))
	switch {
	case os.IsNotExist(err), err == nil && sum(have) == strings.TrimSpace(string(mark)):
		if os.WriteFile(md, want, 0o644) != nil {
			return
		}
	case err != nil, string(have) != string(want):
		return
	}
	if os.MkdirAll(filepath.Dir(templateMark(dir)), 0o755) == nil {
		_ = os.WriteFile(templateMark(dir), []byte(sum(want)+"\n"), 0o644)
	}
}

// canReload says whether a sandbox may be restarted to pick up new
// instructions without losing anything, and if not, why.
func canReload(h holder, in []session, busyProcs bool, now time.Time) (bool, string) {
	switch {
	case h.Workspace == "":
		return false, "not a workspace's sandbox"
	case h.Attached:
		return false, "open in a window"
	case len(in) == 0:
		return false, "no Claude session in it"
	case len(in) > 1:
		return false, "more than one Claude session in it"
	case in[0].Status == "shell":
		return false, "a background shell is running in it"
	case in[0].Status != "idle":
		return false, "its session is " + in[0].Status
	case now.Sub(time.UnixMilli(in[0].StatusUpdatedAt)) < time.Minute:
		return false, "its session only just finished"
	case busyProcs:
		return false, "containers are running in it"
	}
	return true, ""
}

// containersIn reports whether a sandbox has containers running: a restart
// would stop them.
//
// ponytail: only podman's containers (conmon) are looked for; anything else
// a session left running in the background shows as status "shell".
func containersIn(h holder) bool {
	if h.NS == "" {
		return false
	}
	links, _ := filepath.Glob("/proc/[0-9]*/ns/pid")
	for _, l := range links {
		if ns, _ := os.Readlink(l); ns != h.NS {
			continue
		}
		if comm, _ := os.ReadFile(filepath.Join(filepath.Dir(filepath.Dir(l)), "comm")); strings.TrimSpace(string(comm)) == "conmon" {
			return true
		}
	}
	return false
}

// reloaded is a sandbox ws restarted for new instructions: when, and since
// when its session had been waiting, which the restart must not reset.
type reloaded struct {
	At    int64 `json:"at"`
	Since int64 `json:"since"`
	// The instructions it was restarted for. A sandbox is restarted for the
	// same ones only once, whatever it reports afterwards: a restart that
	// did not take must never turn into restarting it over and over.
	For string `json:"for,omitempty"`
}

// reload restarts one sandbox with its conversation carried on.
func reload(w world, h holder, s session, want string) error {
	cmd := resumeCommand(w.projectsDir, h.Dir, s.SessionID)
	if cmd == "" {
		return fmt.Errorf("%s has no conversation on disk to carry on; left running", h.Name)
	}
	// Looked at again, right before it is stopped: what was seen of it
	// may be from many restarts ago, and it may have started on
	// something since.
	if cur, err := findHolder(w.root, h.Name); err != nil {
		return fmt.Errorf("%s is no longer running; nothing restarted", h.Name)
	} else if ok, why := canReload(cur, sessionsIn(cur, w.sessionsDir), containersIn(cur), time.Now()); !ok {
		return fmt.Errorf("%s was left running: %s", h.Name, why)
	}
	err := verifyLocked(w.statePath, func() error {
		st, err := loadState(w.statePath)
		if err != nil {
			return err
		}
		if st.Reloaded == nil {
			st.Reloaded = map[string]reloaded{}
		}
		since := s.StatusUpdatedAt
		if old, ok := st.Reloaded[h.Workspace]; ok && since < old.At+reloadGrace.Milliseconds() {
			since = old.Since // restarted before, and idle ever since
		}
		st.Reloaded[h.Workspace] = reloaded{At: time.Now().UnixMilli(), Since: since, For: want}
		return st.save(w.statePath)
	})
	if err != nil {
		return err
	}
	if err := tmux("kill-session", "-t", "="+h.Name).Run(); err != nil {
		return fmt.Errorf("could not stop %s: %w", h.Name, err)
	}
	// A new sandbox exits at once while the old one still holds the
	// workspace's lock, which it does until its last process is gone.
	gone := false
	for range 200 {
		if _, ok := holderIn(w.root, h.Dir); !ok && unlocked(filepath.Join(h.Dir, ".sandbox.lock")) {
			gone = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !gone {
		return fmt.Errorf("%s was stopped but its sandbox has not let go of the workspace after 20s; start it with: ws resume %s", h.Name, h.Workspace)
	}
	for range 3 {
		if _, err = start(w.root, h.Dir, cmd); err == nil {
			return nil
		}
		time.Sleep(2 * time.Second)
	}
	return fmt.Errorf("%s was stopped and did not start again (ws resume %s): %w", h.Name, h.Workspace, err)
}

// unlocked reports whether nothing holds a sandbox's lock file.
func unlocked(path string) bool {
	fd, err := syscall.Open(path, syscall.O_RDWR|syscall.O_CLOEXEC, 0)
	if err != nil {
		return os.IsNotExist(err)
	}
	defer syscall.Close(fd)
	if syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return false
	}
	_ = syscall.Flock(fd, syscall.LOCK_UN)
	return true
}

// reloadGrace is how long after a restart a session's own idle time is
// still the restart's, not something it did.
const reloadGrace = 3 * time.Minute

// outdated lists the sandboxes running on older instructions: those that can
// be restarted now, and for the rest why not.
func outdated(w world, home string) (ready []holder, of map[string]session, blocked map[string]string, want string) {
	want = instructions(loadConfig(), home)
	of, blocked = map[string]session{}, map[string]string{}
	now := time.Now()
	st, err := loadState(w.statePath)
	if err != nil {
		return nil, of, blocked, want // without the record of restarts, restart nothing
	}
	// With a token's file missing or empty, a sandbox cannot start: one
	// that is stopped now would not come back. Nothing is restarted until
	// the file is there (it is likely being replaced), and the list says so.
	readable, missing := tokensReadable(loadConfig())
	for _, h := range holders(w.root) {
		// A live trial of ws eval runs to its end as it started.
		if evalTrialOf(w.root, h.Dir) || (!stale(h, want, st) && !needsDoor(w.root, h, st, now)) {
			continue
		}
		in := sessionsIn(h, w.sessionsDir)
		if len(in) == 0 {
			continue // a shell: nothing read the instructions
		}
		if ok, why := canReload(h, in, containersIn(h), now); !ok {
			blocked[h.Name] = why
			continue
		}
		// Nothing to carry on: a restart would refuse it every time, and
		// keep the watcher from those listed after it.
		if !hasConversation(w.projectsDir, h.Dir, in[0].SessionID) {
			blocked[h.Name] = "its session has no conversation on disk yet"
			continue
		}
		if !readable {
			blocked[h.Name] = "the token " + missing + " cannot be read, so it could not start again"
			continue
		}
		ready = append(ready, h)
		of[h.Name] = in[0]
	}
	return ready, of, blocked, want
}

// reloadAll restarts every outdated sandbox that can be, or only those
// named, and says what it did.
func reloadAll(w world, home string, names []string) error {
	ready, of, blocked, want := outdated(w, home)
	failed := 0
	for _, h := range ready {
		if len(names) > 0 && !slices.Contains(names, h.Name) && !slices.Contains(names, h.Workspace) {
			continue
		}
		if err := reload(w, h, of[h.Name], want); err != nil {
			fmt.Printf("%-40s FAILED: %s\n", h.Name, err)
			failed++
			continue
		}
		fmt.Printf("%-40s restarted, conversation carried on\n", h.Name)
	}
	for _, n := range slices.Sorted(func(yield func(string) bool) {
		for n := range blocked {
			if !yield(n) {
				return
			}
		}
	}) {
		if len(names) == 0 || slices.Contains(names, n) {
			fmt.Printf("%-40s left running: %s\n", n, blocked[n])
		}
	}
	if len(ready) == 0 && len(blocked) == 0 {
		fmt.Println("Every session runs on the current CLAUDE.md and skills.")
	}
	if failed > 0 {
		return fmt.Errorf("%d did not start again", failed)
	}
	return nil
}

// needsDoor reports whether a sandbox is that of a project made a manager
// after it started: its door to ws is opened when it starts, so it is
// restarted for it, as for new instructions. Not twice in a short while: a
// door that will not open must not become restarting it over and over.
func needsDoor(root string, h holder, st state, now time.Time) bool {
	if h.Workspace == "" || !st.Managers[h.Workspace] || !exists(root, filepath.Join(h.Workspace, "PROJECT.md")) {
		return false
	}
	if _, err := os.Stat(projectDoorPath(filepath.Join(root, h.Workspace))); err == nil {
		return false
	}
	return now.Sub(time.UnixMilli(st.Reloaded[h.Workspace].At)) > 10*time.Minute
}

// stale reports whether a sandbox runs on instructions other than want and
// has not been restarted for them yet.
func stale(h holder, want string, st state) bool {
	if h.Workspace == "" || h.Instructions == want {
		return false
	}
	// Restarted for these already: it has them, whatever it reports.
	return st.Reloaded[h.Workspace].For != want
}
