package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Workspaces, ws's state and Claude's conversations live where they survive
// a reboot but are not uploaded with the machine's backups. Most of that can
// be had again (clones, pushed work) or is kept out on purpose. What exists
// nowhere else is small: each workspace's top-level Markdown (PROJECT.md,
// HANDOVER.md, drafted replies, reports) and staged reviews, ws's own state,
// Claude's memory and plans, and the work in each clone that no remote has
// (backup_git.go). Those are copied into a directory that is backed up.
//
// Nothing is deleted from the copy unless asked (prune): a workspace removed
// by mistake must not lose its backup at the next pass.

// The largest file taken; a report is far smaller, a stray dump is not ours.
const backupMax = 2 << 20

// backupFiles lists what a pass copies, as source path to path under dest.
func backupFiles(w world, cfg config) map[string]string {
	out := map[string]string{}
	var template []byte
	if cfg.ClaudeMD != "" {
		template, _ = os.ReadFile(cfg.ClaudeMD)
	}
	files, _ := filepath.Glob(filepath.Join(w.root, "*", "*.md"))
	for _, f := range files {
		fi, err := os.Lstat(f)
		if err != nil || !fi.Mode().IsRegular() || fi.Size() > backupMax {
			continue
		}
		// The CLAUDE.md every workspace starts with is recreated, not kept.
		if filepath.Base(f) == "CLAUDE.md" && template != nil {
			if b, err := os.ReadFile(f); err == nil && bytes.Equal(b, template) {
				continue
			}
		}
		rel, _ := filepath.Rel(w.root, f)
		out[f] = filepath.Join("workspace", rel)
	}
	// A review a session staged for `ws post`, with its notes.
	staged, _ := filepath.Glob(filepath.Join(w.root, "*", "pr*review*", "*"))
	for _, f := range staged {
		if fi, err := os.Lstat(f); err == nil && fi.Mode().IsRegular() && fi.Size() <= backupMax {
			rel, _ := filepath.Rel(w.root, f)
			out[f] = filepath.Join("workspace", rel)
		}
	}
	// The phone's keys and sign-in, and what ws has seen happen.
	// And the keys set with ws try (try.go), which are in no other file.
	for _, name := range []string{"state.json", "running.json", "push.json", "phone-token", "prs.json", "journal.jsonl", "try.json"} {
		f := filepath.Join(filepath.Dir(w.statePath), name)
		if fi, err := os.Stat(f); err == nil && fi.Mode().IsRegular() {
			out[f] = filepath.Join("ws", name)
		}
	}
	// What ws eval measured (eval.go): small, and a comparison needs the
	// earlier run to still exist.
	evals := filepath.Join(filepath.Dir(w.statePath), "evals")
	runs, _ := filepath.Glob(filepath.Join(evals, "*", "*"))
	for _, f := range runs {
		name := filepath.Base(f)
		if !evalRunID.MatchString(filepath.Base(filepath.Dir(f))) || (name != "manifest.json" && name != "trials.jsonl") {
			continue
		}
		if fi, err := os.Lstat(f); err == nil && fi.Mode().IsRegular() && fi.Size() <= backupMax {
			rel, _ := filepath.Rel(evals, f)
			out[f] = filepath.Join("ws", "evals", rel)
		}
	}
	// What Claude remembers between sessions, and its plans. Not its
	// conversations (large) nor its logins (had again by logging in).
	claude := filepath.Join(w.home(), ".claude")
	memory, _ := filepath.Glob(filepath.Join(claude, "projects", "*", "memory", "*.md"))
	plans, _ := filepath.Glob(filepath.Join(claude, "plans", "*.md"))
	for _, f := range append(memory, plans...) {
		if fi, err := os.Lstat(f); err == nil && fi.Mode().IsRegular() && fi.Size() <= backupMax {
			rel, _ := filepath.Rel(claude, f)
			out[f] = filepath.Join("claude", rel)
		}
	}
	return out
}

// home is the user's home directory, which the state file sits two
// directories into (~/sandbox/.ws/state.json).
func (w world) home() string {
	return filepath.Dir(filepath.Dir(filepath.Dir(w.statePath)))
}

// copyFile copies src over dst in one step, keeping its modification time,
// which is how the next pass knows it is unchanged.
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	fi, err := in.Stat()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".ws-backup-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err = io.Copy(tmp, in); err == nil {
		// As private as the original: the phone's keys are among them.
		err = tmp.Chmod(fi.Mode().Perm())
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chtimes(tmp.Name(), fi.ModTime(), fi.ModTime())
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), dst)
}

// same reports whether dst is already a copy of src: same size and time.
func same(src, dst string) bool {
	a, err1 := os.Stat(src)
	b, err2 := os.Stat(dst)
	return err1 == nil && err2 == nil && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

// errBackupRunning is a pass found already under way. It is not a failure:
// that pass does the work.
var errBackupRunning = errors.New("a backup is already running; it will finish by itself")

// backup does one pass and returns the files it copied, relative to dest.
// A file it cannot copy does not stop the others; the first error is returned
// with what was done.
func backup(w world, cfg config) (copied []string, err error) {
	if cfg.BackupDir == "" {
		return nil, nil
	}
	// One pass at a time: the scheduled one may still be reading the
	// clones when another is asked for by hand.
	if err := os.MkdirAll(cfg.BackupDir, 0o755); err != nil {
		return nil, err
	}
	lock, err := os.OpenFile(filepath.Join(cfg.BackupDir, ".lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	if syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return nil, errBackupRunning
	}
	for src, rel := range backupFiles(w, cfg) {
		dst := filepath.Join(cfg.BackupDir, rel)
		if same(src, dst) {
			continue
		}
		if e := copyFile(src, dst); e != nil {
			if err == nil {
				err = e
			}
			continue
		}
		copied = append(copied, rel)
	}
	// Work in the clones that no remote has.
	clones, holding, e := backupClones(w, cfg)
	if e != nil && err == nil {
		err = e
	}
	for _, c := range clones {
		copied = append(copied, filepath.Join("workspace", filepath.Dir(c), clonesDir, filepath.Base(c)))
	}
	_ = os.WriteFile(filepath.Join(cfg.BackupDir, ".unpushed"), []byte(strconv.Itoa(holding)+"\n"), 0o644)
	// So that it does not grow for ever: copies of what has long gone.
	if _, e := backupExpire(w, cfg, time.Now()); e != nil && err == nil {
		err = e
	}
	stamp := filepath.Join(cfg.BackupDir, ".last")
	if err == nil {
		err = os.WriteFile(stamp, []byte(time.Now().Format(time.RFC3339)+"\n"), 0o644)
	}
	return copied, err
}

// backupAge is how long ago a pass last finished without error; ok is false
// when backups are off or none has.
func backupAge(cfg config, now time.Time) (age time.Duration, ok bool) {
	if cfg.BackupDir == "" {
		return 0, false
	}
	fi, err := os.Stat(filepath.Join(cfg.BackupDir, ".last"))
	if err != nil {
		return 0, false
	}
	return now.Sub(fi.ModTime()), true
}

// backupExpire removes the copy of a workspace, or of a clone in one, that
// has been gone for cfg.BackupKeepDays, and returns what it removed. Kept
// that long because it may have been deleted by mistake; a marker in the
// copy says since when it is gone, and goes if it comes back.
func backupExpire(w world, cfg config, now time.Time) (removed []string, err error) {
	keep := time.Duration(cfg.BackupKeepDays) * 24 * time.Hour
	if keep <= 0 {
		return nil, nil
	}
	// No workspaces at all is a disk that is not there, not a clean-up:
	// nothing may expire on that.
	if live, _ := os.ReadDir(w.root); len(live) == 0 {
		return nil, nil
	}
	expired := func(copy string, there bool) bool {
		mark := filepath.Join(copy, ".gone")
		if there {
			os.Remove(mark)
			return false
		}
		fi, e := os.Stat(mark)
		if e != nil {
			_ = os.WriteFile(mark, nil, 0o644)
			return false
		}
		return now.Sub(fi.ModTime()) >= keep
	}
	drop := func(copy, rel string) {
		if e := os.RemoveAll(copy); e != nil {
			if err == nil {
				err = e
			}
			return
		}
		_ = os.RemoveAll(filepath.Join(cfg.BackupDir, ".checked", rel))
		removed = append(removed, rel)
	}
	dirs, _ := filepath.Glob(filepath.Join(cfg.BackupDir, "workspace", "*"))
	for _, d := range dirs {
		name := filepath.Base(d)
		there := exists(w.root, name)
		if expired(d, there) {
			drop(d, name)
			continue
		}
		if !there {
			continue // its clones go with it
		}
		clones, _ := filepath.Glob(filepath.Join(d, clonesDir, "*"))
		for _, c := range clones {
			rel := filepath.Join(name, filepath.Base(c))
			if expired(c, exists(w.root, filepath.Join(rel, ".git"))) {
				drop(c, rel)
				continue
			}
			// Kept as long after its clone had nothing unpushed left
			// (backupClone marks when): by then it was restored, or
			// never will be.
			if fi, e := os.Stat(filepath.Join(c, pushedMark)); e == nil && now.Sub(fi.ModTime()) >= keep {
				drop(c, rel)
			}
		}
	}
	return removed, err
}

// backupSize is how much the copy holds, in bytes.
func backupSize(cfg config) (total int64) {
	_ = filepath.WalkDir(cfg.BackupDir, func(_ string, d os.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if fi, e := d.Info(); e == nil {
				total += fi.Size()
			}
		}
		return nil
	})
	return total
}

// backupPrune removes the copies of workspaces that no longer exist.
func backupPrune(w world, cfg config) (removed []string, err error) {
	dirs, _ := filepath.Glob(filepath.Join(cfg.BackupDir, "workspace", "*"))
	for _, d := range dirs {
		name := filepath.Base(d)
		if exists(w.root, name) {
			continue
		}
		if e := os.RemoveAll(d); e != nil {
			if err == nil {
				err = e
			}
			continue
		}
		removed = append(removed, name)
	}
	return removed, err
}

// backupRestore copies a workspace's files back from the backup. A file in
// the workspace that is newer than its copy is left alone unless force.
func backupRestore(w world, cfg config, name string, force bool) (restored, kept []string, err error) {
	name = strings.TrimRight(name, "/")
	if name == "" || strings.ContainsAny(name, "/") || name == "." || name == ".." {
		return nil, nil, fmt.Errorf("%q is not a workspace name", name)
	}
	// Listed, not globbed: a name is taken as it is, whatever characters it has.
	from := filepath.Join(cfg.BackupDir, "workspace", name)
	entries, _ := os.ReadDir(from)
	var files []string
	for _, e := range entries {
		if e.Type().IsRegular() && strings.HasSuffix(e.Name(), ".md") {
			files = append(files, e.Name())
		}
		// A staged review, with everything in it.
		if e.IsDir() && e.Name() != clonesDir {
			inside, _ := os.ReadDir(filepath.Join(from, e.Name()))
			for _, f := range inside {
				if f.Type().IsRegular() {
					files = append(files, filepath.Join(e.Name(), f.Name()))
				}
			}
		}
	}
	if len(files) == 0 && !exists(from, clonesDir) {
		return nil, nil, fmt.Errorf("the backup has nothing for %q (see %s)", name, filepath.Join(cfg.BackupDir, "workspace"))
	}
	for _, rel := range files {
		src, dst := filepath.Join(from, rel), filepath.Join(w.root, name, rel)
		if a, e := os.Stat(dst); e == nil && !force {
			if b, _ := os.Stat(src); b != nil && a.ModTime().After(b.ModTime()) {
				kept = append(kept, rel)
				continue
			}
		}
		if same(src, dst) {
			continue
		}
		if e := copyFile(src, dst); e != nil {
			return restored, kept, e
		}
		restored = append(restored, rel)
	}
	return restored, kept, nil
}

var heldWork memo[bool]

// holdsWork reports whether a workspace had, at the last backup pass, a
// clone with work no remote has: something to commit or push.
func holdsWork(workspace string) bool {
	if workspace == "" || filepath.IsAbs(workspace) {
		return false
	}
	return heldWork.get(workspace, 30*time.Second, func() bool {
		cfg := loadConfig()
		if cfg.BackupDir == "" {
			return false
		}
		copies, _ := filepath.Glob(filepath.Join(cfg.BackupDir, "workspace", workspace, clonesDir, "*"))
		return slices.ContainsFunc(copies, func(c string) bool { return !exists(c, pushedMark) && !exists(c, ".gone") })
	})
}

// unpushedClones is how many clones held unpushed work at the last pass.
func unpushedClones(cfg config) int {
	b, _ := os.ReadFile(filepath.Join(cfg.BackupDir, ".unpushed"))
	n, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	return n
}
