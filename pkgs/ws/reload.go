package main

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// A Claude session reads its CLAUDE.md files and its list of skills when it
// starts, so a change to them reaches a running session only by restarting
// it. Each sandbox remembers the instructions it started with; when those on
// disk are different, the watcher restarts it, with its conversation carried
// on, once it is idle and nothing else runs in it.

// instructions is a fingerprint of what a session is told at its start: the
// global CLAUDE.md, the CLAUDE.md new workspaces get, and every skill.
func instructions(cfg config, home string) string {
	h := sha256.New()
	add := func(name string, b []byte) { fmt.Fprintf(h, "%s %d\n%s\n", name, len(b), b) }
	b, _ := os.ReadFile(filepath.Join(home, ".claude", "CLAUDE.md"))
	add("global", b)
	if cfg.ClaudeMD != "" {
		b, _ = os.ReadFile(cfg.ClaudeMD)
		add("workspace", b)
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
}

// reload restarts one sandbox with its conversation carried on.
func reload(w world, h holder, s session) error {
	cmd := resumeCommand(w.projectsDir, h.Dir, s.SessionID)
	if cmd == "" {
		return fmt.Errorf("%s has no conversation on disk to carry on; left running", h.Name)
	}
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
	st.Reloaded[h.Workspace] = reloaded{At: time.Now().UnixMilli(), Since: since}
	if err := st.save(w.statePath); err != nil {
		return err
	}
	if err := tmux("kill-session", "-t", "="+h.Name).Run(); err != nil {
		return fmt.Errorf("could not stop %s: %w", h.Name, err)
	}
	// start refuses while the old sandbox still holds the workspace.
	for range 50 {
		if _, ok := holderIn(w.root, h.Dir); !ok {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if _, err := start(w.root, h.Dir, cmd); err != nil {
		return fmt.Errorf("%s was stopped and did not start again (ws resume %s): %w", h.Name, h.Workspace, err)
	}
	return nil
}

// reloadGrace is how long after a restart a session's own idle time is
// still the restart's, not something it did.
const reloadGrace = 3 * time.Minute

// outdated lists the sandboxes running on older instructions: those that can
// be restarted now, and for the rest why not.
func outdated(w world, home string) (ready []holder, of map[string]session, blocked map[string]string) {
	want := instructions(loadConfig(), home)
	of, blocked = map[string]session{}, map[string]string{}
	now := time.Now()
	for _, h := range holders(w.root) {
		if h.Instructions == want || h.Workspace == "" {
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
		ready = append(ready, h)
		of[h.Name] = in[0]
	}
	return ready, of, blocked
}

// reloadAll restarts every outdated sandbox that can be, or only those
// named, and says what it did.
func reloadAll(w world, home string, names []string) error {
	ready, of, blocked := outdated(w, home)
	failed := 0
	for _, h := range ready {
		if len(names) > 0 && !slices.Contains(names, h.Name) && !slices.Contains(names, h.Workspace) {
			continue
		}
		if err := reload(w, h, of[h.Name]); err != nil {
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
