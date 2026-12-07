package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Workspaces, ws's state and Claude's conversations live where they survive
// a reboot but are not uploaded with the machine's backups. Most of that can
// be had again (clones, pushed work) or is kept out on purpose. What exists
// nowhere else, and says where the work stands, is small: each workspace's
// top-level Markdown (PROJECT.md, HANDOVER.md, drafted replies, reports) and
// ws's own state. Those are copied into a directory that is backed up.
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
	for _, name := range []string{"state.json", "running.json"} {
		f := filepath.Join(filepath.Dir(w.statePath), name)
		if fi, err := os.Stat(f); err == nil && fi.Mode().IsRegular() {
			out[f] = filepath.Join("ws", name)
		}
	}
	return out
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
		err = tmp.Chmod(0o644)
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

// backup does one pass and returns the files it copied, relative to dest.
// A file it cannot copy does not stop the others; the first error is returned
// with what was done.
func backup(w world, cfg config) (copied []string, err error) {
	if cfg.BackupDir == "" {
		return nil, nil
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
			files = append(files, filepath.Join(from, e.Name()))
		}
	}
	if len(files) == 0 {
		return nil, nil, fmt.Errorf("the backup has nothing for %q (see %s)", name, filepath.Join(cfg.BackupDir, "workspace"))
	}
	for _, src := range files {
		dst := filepath.Join(w.root, name, filepath.Base(src))
		if a, e := os.Stat(dst); e == nil && !force {
			if b, _ := os.Stat(src); b != nil && a.ModTime().After(b.ModTime()) {
				kept = append(kept, filepath.Base(src))
				continue
			}
		}
		if same(src, dst) {
			continue
		}
		if e := copyFile(src, dst); e != nil {
			return restored, kept, e
		}
		restored = append(restored, filepath.Base(src))
	}
	return restored, kept, nil
}
