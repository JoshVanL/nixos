package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Sandboxes stop when the machine reboots, and can be stopped by a logout.
// The conversations in them are on disk, so `ws resume` starts each sandbox
// again with Claude resumed where it was. The watcher keeps the list of what
// was running, on disk that survives a reboot.

// running is a sandbox the watcher saw, with the Claude session in it.
type running struct {
	Dir     string `json:"dir"`
	Session string `json:"session,omitempty"`
}

func runningPath(statePath string) string {
	return filepath.Join(filepath.Dir(statePath), "running.json")
}

func loadRunning(statePath string) []running {
	var rs []running
	b, _ := os.ReadFile(runningPath(statePath))
	_ = json.Unmarshal(b, &rs)
	return rs
}

// The list is read from disk every time: `ws kill` in another process takes
// a sandbox off it, and a copy kept here would put it back.
//
// noteRunning adds the sandboxes running now to the list, with the session
// in each. Nothing is ever taken off here: a sandbox that is not running may
// have been stopped by a logout, a reboot, `ws stop`, or a resume that was
// interrupted half way, and each of those must leave it on the list. Only
// `ws kill` (forgetRunning) removes one, and a workspace that was deleted
// drops out.
func noteRunning(statePath string, hs []holder, rs []row) {
	old := loadRunning(statePath)
	list := slices.Clone(old)
	list = slices.DeleteFunc(list, func(r running) bool {
		_, err := os.Stat(r.Dir)
		// One with no directory is not a workspace: "." always exists.
		return !filepath.IsAbs(r.Dir) || os.IsNotExist(err)
	})
	for _, h := range hs {
		if hostHolder(h.Name) || h.Dir == "" {
			continue
		}
		dir, session := filepath.Clean(h.Dir), ""
		for _, row := range rs {
			if row.Sandbox == h.Name && row.SessionID != "" {
				session = row.SessionID
			}
		}
		i := slices.IndexFunc(list, func(r running) bool { return r.Dir == dir })
		switch {
		case i < 0:
			list = append(list, running{Dir: dir, Session: session})
		case session != "": // one not seen this time (starting, untracked) keeps the last
			list[i].Session = session
		}
	}
	slices.SortFunc(list, func(a, b running) int { return strings.Compare(a.Dir, b.Dir) })
	if !slices.Equal(list, old) {
		saveRunning(statePath, list)
	}
}

func saveRunning(statePath string, rs []running) {
	b, _ := json.Marshal(rs)
	tmp := runningPath(statePath) + ".tmp"
	if os.MkdirAll(filepath.Dir(tmp), 0o755) == nil && os.WriteFile(tmp, append(b, '\n'), 0o644) == nil {
		_ = os.Rename(tmp, runningPath(statePath))
	}
}

func forgetRunning(statePath, dir string) {
	rs := slices.DeleteFunc(loadRunning(statePath), func(r running) bool { return r.Dir == filepath.Clean(dir) })
	saveRunning(statePath, rs)
}

// stopped is the recorded sandboxes that are not running now.
func stopped(statePath string, hs []holder) []running {
	var out []running
	st, _ := loadState(statePath)
	for _, r := range loadRunning(statePath) {
		if _, err := os.Stat(r.Dir); err != nil {
			continue
		}
		// One ws is restarting for new instructions (reload.go) is down
		// for a moment, not stopped. If it has not come back in two
		// minutes, it has.
		// One ws stopped for being idle (idle.go) is started when there
		// is something for it, not with all the others.
		if _, ok := st.Idled[filepath.Base(r.Dir)]; ok {
			continue
		}
		if rl, ok := st.Reloaded[filepath.Base(r.Dir)]; ok && time.Since(time.UnixMilli(rl.At)) < 2*time.Minute {
			continue
		}
		if !slices.ContainsFunc(hs, func(h holder) bool { return filepath.Clean(h.Dir) == r.Dir }) {
			out = append(out, r)
		}
	}
	return out
}

// warnings are the lines ws shows about sandboxes: ones that have stopped,
// and workspaces left with two.
func warnings(statePath string, hs []holder) []string {
	warn := duplicates(hs)
	if n := len(stopped(statePath, hs)); n > 0 {
		warn = append([]string{fmt.Sprintf("! %d sandboxes that were running have stopped (a reboot or logout). Start them again, conversations resumed: ws resume", n)}, warn...)
	}
	// The inbox is fetched every minute. When that has not worked for a
	// while, what the list says about pull requests is old, and looks current.
	if c, ok := loadGitHub(); ok && time.Since(c.Fetched) > 20*time.Minute {
		warn = append(warn, fmt.Sprintf("! GitHub was last read %s: pull requests here may be out of date (ws --refresh shows why)", agoText(time.Since(c.Fetched))))
	}
	// A backup nobody sees fail is none.
	if cfg := loadConfig(); cfg.BackupDir != "" {
		switch age, ok := backupAge(cfg, time.Now()); {
		case !ok:
			warn = append(warn, "! The backup of plans, drafts and unpushed work has never finished: ws backup")
		case age > time.Hour:
			warn = append(warn, fmt.Sprintf("! The backup of plans, drafts and unpushed work last finished %s: ws backup", agoText(age)))
		}
	}
	return warn
}

var notAlnum = regexp.MustCompile(`[^a-zA-Z0-9]`)

// lastConversation finds the newest Claude conversation held in a
// directory, and whether it ran with permissions skipped (claude-d).
//
// ponytail: this leans on how Claude Code names its transcript folders (the
// directory with every character but letters and digits turned into "-").
// If that changes, nothing is found and sandboxes start without resuming.
func lastConversation(projectsDir, dir string) (id string, skip bool) {
	var newest string
	var at int64
	for _, d := range []string{dir, resolve(dir)} {
		files, _ := filepath.Glob(filepath.Join(projectsDir, notAlnum.ReplaceAllString(d, "-"), "*.jsonl"))
		for _, f := range files {
			if fi, err := os.Stat(f); err == nil && fi.ModTime().UnixNano() > at {
				newest, at = f, fi.ModTime().UnixNano()
			}
		}
	}
	if newest == "" {
		return "", false
	}
	return strings.TrimSuffix(filepath.Base(newest), ".jsonl"), skipsPermissions(newest)
}

// skipsPermissions reports whether a conversation last ran in the mode
// claude-d gives it.
func skipsPermissions(transcript string) bool {
	f, err := os.Open(transcript)
	if err != nil {
		return false
	}
	defer f.Close()
	if fi, err := f.Stat(); err == nil && fi.Size() > 1<<20 {
		_, _ = f.Seek(-1<<20, io.SeekEnd)
	}
	b, _ := io.ReadAll(f)
	m := regexp.MustCompile(`"permissionMode":"([^"]*)"`).FindAllSubmatch(b, -1)
	return len(m) > 0 && string(m[len(m)-1][1]) == "bypassPermissions"
}

// resumeCommand is what to run in a new sandbox for the workspace at dir to
// carry on its conversation: the given session, else the newest one held
// there, else "" for none.
func resumeCommand(projectsDir, dir, session string) string {
	skip := false
	if path := transcriptPath(projectsDir, session); session != "" && path != "" {
		skip = skipsPermissions(path)
	} else {
		session, skip = lastConversation(projectsDir, dir)
	}
	if session == "" {
		return ""
	}
	_ = skip // every sandboxed session skips them now: see sandboxClaude
	return sandboxClaude + " --resume " + shellQuote(session)
}

// sandboxClaude is how ws starts Claude inside a sandbox: without permission
// prompts. The sandbox is what limits a session (what it can reach, tokens
// that only read, no push), so a prompt there protects nothing and only
// leaves sessions stuck waiting on one. The deny rules in Claude's settings
// still hold.
const sandboxClaude = "claude-d"

// resume starts the sandboxes that were running and are not now, each with
// its Claude conversation resumed. names limits it to those workspaces.
func resume(w world, names []string) error {
	list := stopped(w.statePath, holders(w.root))
	if len(names) > 0 {
		list = nil
		for _, n := range names {
			dir := filepath.Join(w.root, parkKey(w.root, n))
			if !exists(w.root, parkKey(w.root, n)) {
				return fmt.Errorf("no workspace named %q", n)
			}
			r := running{Dir: dir}
			for _, old := range loadRunning(w.statePath) {
				if old.Dir == dir {
					r = old
				}
			}
			list = append(list, r)
		}
	}
	if len(list) == 0 {
		fmt.Println("Nothing to resume: every sandbox that was running still is.")
		return nil
	}
	failed := 0
	for _, r := range list {
		name := filepath.Base(r.Dir)
		if h, ok := holderIn(w.root, r.Dir); ok {
			fmt.Printf("%-40s already running\n", h.Name)
			continue
		}
		cmd := resumeCommand(w.projectsDir, r.Dir, r.Session)
		if _, err := start(w.root, r.Dir, cmd); err != nil {
			fmt.Printf("%-40s FAILED: %s\n", name, err)
			failed++
			continue
		}
		what := "conversation resumed"
		if cmd == "" {
			what = "no conversation to resume: a shell"
		}
		fmt.Printf("%-40s %s\n", name, what)
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d did not start", failed, len(list))
	}
	return nil
}
