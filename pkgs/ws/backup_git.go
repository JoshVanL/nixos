package main

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// A clone in a workspace can be had again from GitHub, except for what was
// never pushed: commits on local branches, changes not committed, and new
// files. Those are saved beside the workspace's Markdown, small enough to be
// uploaded with the machine's backups:
//
//	workspace/<ws>/.clones/<clone>/unpushed.bundle    commits no remote has
//	workspace/<ws>/.clones/<clone>/uncommitted.patch  git diff HEAD
//	workspace/<ws>/.clones/<clone>/untracked.tar      new files, not ignored
//	workspace/<ws>/.clones/<clone>/HEAD.txt           branch, commit, remote
//
// A clone with nothing unpushed has no directory there.

// head is a clone's current commit, "" before its first.
func head(clone string) []byte {
	out, _ := gitIn(clone, "rev-parse", "-q", "--verify", "HEAD")
	return out
}

const (
	// In a clone's copy: since when the clone has had nothing unpushed.
	pushedMark = ".pushed"
	clonesDir  = ".clones"
	// The most untracked files taken from one clone: past it, it is a build
	// output or a download, not work.
	untrackedMax = 32 << 20
)

// A clone belongs to its session: everything in it, its .git/config and
// hooks included, is whatever the session (or what it was talked into)
// wrote. Git run there obeys that configuration, and much of it names
// programs to run: a file-system monitor for `git status`, filters for
// `git diff`, hooks, the ssh command. Run on the host, git in a clone would
// run a session's program outside its sandbox.
//
// So ws never does. Git in a clone runs in a jail of its own (jailedGit): no
// network, no home, nothing of the host but the Nix store and the
// workspace, read-only unless the caller needs to write. What a session
// planted runs where the session already is.

// jailProbe is whether bwrap is there to jail with, and works: looked up
// once.
var jailProbe = sync.OnceValues(func() (string, error) {
	bwrap, err := exec.LookPath("bwrap")
	if err != nil {
		return "", nil // no sandboxes on this machine: nothing is jailed, and nothing is a session's
	}
	if out, err := exec.Command(bwrap, "--unshare-all", "--die-with-parent", "--dev", "/dev", "--ro-bind", "/nix/store", "/nix/store", "--", gitPath(), "--version").CombinedOutput(); err != nil {
		return "", fmt.Errorf("git cannot be run in a sandbox, and is not run in a session's clone without one: %s", strings.TrimSpace(string(out)))
	}
	return bwrap, nil
})

func gitPath() string {
	if p, err := exec.LookPath("git"); err == nil {
		if real, err := filepath.EvalSymlinks(p); err == nil {
			return real
		}
		return p
	}
	return "git"
}

// jailedGit is the command for git in a clone, in its jail. The clone's
// workspace (its parent: a clone made as a worktree keeps its repository in
// a sibling) is bound read-only, or writable when write is set; also are
// bound read-only. Git never takes the index lock: a session may be working
// in the clone at the same moment.
func jailedGit(ctx context.Context, clone string, write bool, also []string, args ...string) (*exec.Cmd, error) {
	return jailedGitIn(ctx, filepath.Dir(clone), "", clone, write, also, args...)
}

// jailedGitIn is jailedGit for a clone anywhere below workspace, which is
// what the jail holds: a clone deeper down, or a worktree of another clone
// of the workspace, reaches its repository there and nothing beyond it.
//
// as is another path the workspace goes by, when it is reached through a
// link (~/sandbox is one): a worktree names its repository by the path it
// was made under, so the workspace is in the jail under that name too.
func jailedGitIn(ctx context.Context, workspace, as, clone string, write bool, also []string, args ...string) (*exec.Cmd, error) {
	bwrap, err := jailProbe()
	if err != nil {
		return nil, err
	}
	env := []string{"GIT_OPTIONAL_LOCKS=0", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0", "HOME=/tmp", "PATH=" + filepath.Dir(gitPath())}
	if bwrap == "" {
		cmd := exec.CommandContext(ctx, gitPath(), append([]string{"-C", clone}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0")
		return cmd, nil
	}
	bind := "--ro-bind"
	if write {
		bind = "--bind"
	}
	jail := []string{
		"--unshare-all", "--die-with-parent", "--new-session",
		"--proc", "/proc", "--dev", "/dev", "--tmpfs", "/tmp",
		"--ro-bind", "/nix/store", "/nix/store",
		bind, workspace, workspace,
	}
	if as != "" && as != workspace {
		jail = append(jail, bind, workspace, as)
	}
	for _, p := range also {
		jail = append(jail, "--ro-bind", p, p)
	}
	jail = append(jail, "--clearenv")
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		jail = append(jail, "--setenv", k, v)
	}
	jail = append(jail, "--chdir", clone, "--", gitPath())
	return exec.CommandContext(ctx, bwrap, append(jail, args...)...), nil
}

// gitIn runs git in a clone, jailed, and returns what it printed.
func gitIn(clone string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd, err := jailedGit(ctx, clone, false, nil, args...)
	if err != nil {
		return nil, err
	}
	return cmd.Output()
}

// gitWrite runs git in a clone, jailed, where it may change the clone:
// for putting saved work back. also are further paths it may read.
func gitWrite(clone string, also []string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd, err := jailedGit(ctx, clone, true, also, args...)
	if err != nil {
		return nil, err
	}
	return cmd.CombinedOutput()
}

// gitTo runs git in a clone, jailed, with its output written to a file.
func gitTo(path, clone string, args ...string) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd, err := jailedGit(ctx, clone, false, nil, args...)
	if err != nil {
		f.Close()
		return err
	}
	var said bytes.Buffer
	cmd.Stdout, cmd.Stderr = f, &said
	err = cmd.Run()
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil && said.Len() > 0 {
		// With what git said: "exit status 1" alone explains nothing.
		err = fmt.Errorf("%w: %s", err, short(oneLine(plain(said.String())), 300))
	}
	return err
}

// backupClones saves the unpushed work of every clone, one level into each
// workspace, as sessions lay them out. It returns the clones it wrote anew
// and how many hold unpushed work in all.
func backupClones(w world, cfg config) (saved []string, holding int, err error) {
	gits, _ := filepath.Glob(filepath.Join(w.root, "*", "*", ".git"))
	active := map[string]time.Time{} // by workspace
	for _, g := range gits {
		clone := filepath.Dir(g)
		rel, _ := filepath.Rel(w.root, clone)
		wsName := filepath.Dir(rel)
		dst := filepath.Join(cfg.BackupDir, "workspace", wsName, clonesDir, filepath.Base(rel))
		// Asking git about every clone takes minutes with a few hundred
		// of them, so one is looked at again only when a session has
		// worked in its workspace since, and once a day regardless (for
		// changes made by hand).
		stamp := filepath.Join(cfg.BackupDir, ".checked", wsName, filepath.Base(rel))
		if _, ok := active[wsName]; !ok {
			active[wsName] = w.activeAt(filepath.Join(w.root, wsName))
		}
		if fi, e := os.Stat(stamp); e == nil && time.Since(fi.ModTime()) < 24*time.Hour && !active[wsName].After(fi.ModTime()) {
			if exists("", dst) {
				holding++
			}
			continue
		}
		began := time.Now()
		wrote, has, e := backupClone(clone, dst)
		if e != nil && err == nil {
			err = fmt.Errorf("%s: %w", rel, e)
		}
		if e == nil {
			// Stamped with when the look began: work done during it
			// counts as newer.
			if os.MkdirAll(filepath.Dir(stamp), 0o755) == nil && os.WriteFile(stamp, nil, 0o644) == nil {
				_ = os.Chtimes(stamp, began, began)
			}
		}
		if has {
			holding++
		}
		if wrote {
			saved = append(saved, rel)
		}
	}
	return saved, holding, err
}

// activeAt is when a session last worked in a workspace: the newest of its
// own files and of the conversations Claude keeps for it and its clones.
func (w world) activeAt(dir string) time.Time {
	last := readTouched(dir)
	talks, _ := filepath.Glob(filepath.Join(w.projectsDir, notAlnum.ReplaceAllString(dir, "-")+"*", "*.jsonl"))
	for _, p := range talks {
		if fi, err := os.Stat(p); err == nil && fi.ModTime().After(last) {
			last = fi.ModTime()
		}
	}
	return last
}

// backupClone saves one clone's unpushed work into dst. wrote is whether
// anything was written; has is whether the clone holds unpushed work.
func backupClone(clone, dst string) (wrote, has bool, err error) {
	heads, err := gitIn(clone, "for-each-ref", "--format=%(refname) %(objectname)", "refs/heads")
	if err != nil {
		return false, false, err
	}
	status, err := gitIn(clone, "status", "--porcelain=v1", "-z", "--untracked-files=all")
	if err != nil {
		return false, false, err
	}
	// HEAD too: commits made on no branch are work as well. A failure here
	// must never read as "nothing unpushed".
	unpushed, err := gitIn(clone, "rev-list", "--branches", "HEAD", "--not", "--remotes", "--max-count=1")
	if err != nil && len(head(clone)) > 0 {
		return false, false, err
	}
	if len(status) == 0 && len(strings.TrimSpace(string(unpushed))) == 0 {
		// Nothing here that a remote lacks. An earlier copy is not removed
		// at once: this is also what a fresh clone looks like, made to
		// restore that copy onto, and what a mistaken reset leaves. It is
		// marked, and goes with the copies of what was deleted
		// (backupExpire).
		if exists(dst, "") && !exists(dst, pushedMark) {
			_ = os.WriteFile(filepath.Join(dst, pushedMark), nil, 0o644)
		}
		return false, false, nil
	}

	// Unchanged since the last pass: same branches, same changed files with
	// the same sizes and times.
	head := head(clone)
	sum := sha256.New()
	sum.Write(head)
	sum.Write(heads)
	sum.Write(status)
	for _, entry := range strings.Split(string(status), "\x00") {
		if len(entry) < 4 {
			continue
		}
		if fi, e := os.Lstat(filepath.Join(clone, entry[3:])); e == nil {
			fmt.Fprintf(sum, "%s %d %d\n", entry[3:], fi.Size(), fi.ModTime().UnixNano())
		}
	}
	print := hex.EncodeToString(sum.Sum(nil))
	if b, e := os.ReadFile(filepath.Join(dst, ".fingerprint")); e == nil && string(b) == print {
		os.Remove(filepath.Join(dst, pushedMark)) // it holds work again
		return false, true, nil
	}

	// Written beside dst and moved over it whole: a pass cut short must not
	// leave half of a copy in place of a good one.
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return false, true, err
	}
	tmp, err := os.MkdirTemp(filepath.Dir(dst), ".saving-*")
	if err != nil {
		return false, true, err
	}
	defer os.RemoveAll(tmp)

	if len(strings.TrimSpace(string(unpushed))) > 0 {
		// To its output, which is written here: the jail can write nowhere.
		bundle := []string{"bundle", "create", "-q", "-", "--branches", "HEAD", "--not", "--remotes"}
		if e := gitTo(filepath.Join(tmp, "unpushed.bundle"), clone, bundle...); e != nil {
			// A clone made without file contents (a pull request fetched
			// to be read) lacks those of commits it only fetched, and git
			// here has no network to get them. Such commits are someone's
			// pull request, on GitHub: they are saved without their file
			// contents, which is all this clone has of them. Work done
			// here always has its own.
			if e2 := gitTo(filepath.Join(tmp, "unpushed.bundle"), clone, append(slices.Clone(bundle), "--filter=blob:none")...); e2 != nil {
				return false, true, fmt.Errorf("git bundle: %w (and without file contents: %v)", e, e2)
			}
			note := "unpushed.bundle holds these commits without their file contents: this clone never had them\n(it was made with --filter, and they were fetched from a remote it does not track).\nThey are on GitHub. Fetch it into a clone made with --filter=blob:none.\n\n" + e.Error() + "\n"
			_ = os.WriteFile(filepath.Join(tmp, "unpushed.partial.txt"), []byte(note), 0o644)
		}
	}
	if len(head) > 0 { // a clone with no commit yet has nothing to diff against
		patch := filepath.Join(tmp, "uncommitted.patch")
		if e := gitTo(patch, clone, "diff", "HEAD", "--binary"); e != nil {
			// A clone made without file contents can lack what a changed
			// file held before, and git here has no network to get it:
			// there is then no patch to write. The changed files are
			// saved whole in its place, which needs their names only.
			os.Remove(patch)
			// By the index alone: comparing with HEAD's own files would
			// need the contents that are missing.
			names, e2 := gitIn(clone, "diff-index", "--name-only", "--no-renames", "-z", "HEAD")
			if e2 != nil {
				return false, true, fmt.Errorf("git diff: %w (and by name: %v)", e, e2)
			}
			if err := tarFiles(filepath.Join(tmp, "uncommitted.tar"), clone, strings.Split(string(names), "\x00")); err != nil {
				return false, true, err
			}
			note := "uncommitted.tar holds the changed files whole, in place of a patch: this clone lacks what they held before\n(it was made with --filter), and that could not be fetched during the backup. Files it removed are not in it.\n"
			_ = os.WriteFile(filepath.Join(tmp, "uncommitted.partial.txt"), []byte(note), 0o644)
		}
		if fi, e := os.Stat(patch); e == nil && fi.Size() == 0 {
			os.Remove(patch)
		}
	}
	others, _ := gitIn(clone, "ls-files", "--others", "--exclude-standard", "-z")
	if err := tarFiles(filepath.Join(tmp, "untracked.tar"), clone, strings.Split(string(others), "\x00")); err != nil {
		return false, true, err
	}
	branch, _ := gitIn(clone, "rev-parse", "--abbrev-ref", "HEAD")
	remote, _ := gitIn(clone, "remote", "get-url", "origin")
	info := fmt.Sprintf("branch: %s\ncommit: %s\nremote: %s\n", strings.TrimSpace(string(branch)), strings.TrimSpace(string(head)), strings.TrimSpace(string(remote)))
	// Every remote: the saved commits build on what any of them has (a
	// branch pushed to a fork), and a fresh clone knows only one.
	names, _ := gitIn(clone, "remote")
	for _, name := range strings.Fields(string(names)) {
		if u, e := gitIn(clone, "remote", "get-url", name); e == nil && name != "origin" {
			info += fmt.Sprintf("also: %s %s\n", name, strings.TrimSpace(string(u)))
		}
	}
	if err := os.WriteFile(filepath.Join(tmp, "HEAD.txt"), []byte(info), 0o644); err != nil {
		return false, true, err
	}
	if err := os.WriteFile(filepath.Join(tmp, ".fingerprint"), []byte(print), 0o644); err != nil {
		return false, true, err
	}
	if err := os.RemoveAll(dst); err != nil {
		return false, true, err
	}
	if err := os.Chmod(tmp, 0o755); err != nil {
		return false, true, err
	}
	return true, true, os.Rename(tmp, dst)
}

// tarFiles writes the regular files among names (relative to dir) into a
// tar at path: each up to backupMax, all together up to untrackedMax. No
// file is written when none qualifies.
func tarFiles(path, dir string, names []string) error {
	// Through a root: a name is the session's, and a directory in its way
	// may be a link out of the clone, to a file of the user's that would
	// then be saved, and uploaded, as the session's.
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	var tw *tar.Writer
	var f *os.File
	total := int64(0)
	for _, name := range names {
		if name == "" || !filepath.IsLocal(name) {
			continue
		}
		fi, err := root.Lstat(name)
		if err != nil || !fi.Mode().IsRegular() || fi.Size() > backupMax || total+fi.Size() > untrackedMax {
			continue
		}
		in, err := root.Open(name)
		if err != nil {
			continue
		}
		if tw == nil {
			if f, err = os.Create(path); err != nil {
				in.Close()
				return err
			}
			tw = tar.NewWriter(f)
		}
		hdr := &tar.Header{Name: name, Mode: int64(fi.Mode().Perm()), Size: fi.Size(), ModTime: fi.ModTime()}
		err = tw.WriteHeader(hdr)
		if err == nil {
			// Exactly the size in the header, should the file grow meanwhile.
			_, err = io.CopyN(tw, in, fi.Size())
		}
		in.Close()
		if err != nil {
			f.Close()
			return fmt.Errorf("%s: %w", name, err)
		}
		total += fi.Size()
	}
	if tw == nil {
		return nil
	}
	err = tw.Close()
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// untarNew unpacks a tar into dir, leaving alone every file that is already
// there, and returns how many it wrote.
func untarNew(path, dir string) (int, error) { return untar(path, dir, false) }

// untar unpacks a tar into dir and returns how many files it wrote. With
// over, a file that is there already is replaced; else it is left alone.
func untar(path, dir string, over bool) (int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	// Through a root: a directory on a file's way may be a link out of the
	// clone (one the saved commit itself put there), and the file would
	// be written wherever it leads.
	root, err := os.OpenRoot(dir)
	if err != nil {
		return 0, err
	}
	defer root.Close()
	tr := tar.NewReader(f)
	n := 0
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return n, nil
		}
		if err != nil {
			return n, err
		}
		// Only into dir: never by a path that climbs out of it.
		if !filepath.IsLocal(hdr.Name) || hdr.Typeflag != tar.TypeReg {
			continue
		}
		if parent := filepath.Dir(hdr.Name); parent != "." {
			if err := root.MkdirAll(parent, 0o755); err != nil {
				continue // its place leads out of the clone, or is a file
			}
		}
		if over {
			_ = root.Remove(hdr.Name) // the file itself, never what a link leads to
		}
		out, err := root.OpenFile(hdr.Name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, os.FileMode(hdr.Mode).Perm())
		if err != nil {
			continue // already there, or its place leads out of the clone
		}
		_, err = io.Copy(out, tr)
		if cerr := out.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return n, err
		}
		n++
	}
}

// restoreClones puts back the unpushed work saved for a workspace's clones
// and says, per clone, what it did. It only ever adds: commits come in under
// refs/ws-backup/, a branch is moved only forward, and changes are applied
// only onto a clean checkout of the commit they were made on. Anything else
// is left beside the clone for the user to apply.
func restoreClones(w world, cfg config, name string) (notes []string) {
	dirs, _ := filepath.Glob(filepath.Join(cfg.BackupDir, "workspace", name, clonesDir, "*"))
	for _, from := range dirs {
		c := filepath.Base(from)
		clone := filepath.Join(w.root, name, c)
		info := map[string]string{}
		var also [][2]string // the clone's other remotes: name, URL
		if b, err := os.ReadFile(filepath.Join(from, "HEAD.txt")); err == nil {
			for _, l := range strings.Split(string(b), "\n") {
				k, v, ok := strings.Cut(l, ": ")
				if name, u, two := strings.Cut(v, " "); ok && k == "also" && two {
					also = append(also, [2]string{name, u})
				} else if ok {
					info[k] = v
				}
			}
		}
		patch, files := filepath.Join(from, "uncommitted.patch"), filepath.Join(from, "untracked.tar")
		// The changed files whole, saved where no patch could be made.
		whole := filepath.Join(from, "uncommitted.tar")
		// beside leaves the saved changes next to the clone, for the user
		// to apply, and says which.
		beside := func() string {
			var left []string
			for _, f := range []string{patch, whole, files} {
				if exists("", f) && copyFile(f, clone+"."+filepath.Base(f)) == nil {
					left = append(left, c+"."+filepath.Base(f))
				}
			}
			if len(left) == 0 {
				return ""
			}
			return " Its uncommitted changes were left beside it: " + strings.Join(left, ", ") + "."
		}
		// An address or a name is repeated only when it is plainly one: what
		// was saved came from the session's clone, and the user may paste
		// what is printed here into a shell.
		if !exists(clone, ".git") {
			how := "its address was not saved as a repository on GitHub: see HEAD.txt in " + from
			if pushURL.MatchString(info["remote"]) {
				how = "git clone " + shellQuote(info["remote"]) + " " + shellQuote(clone)
			}
			notes = append(notes, fmt.Sprintf("%s: not there. Clone it first (%s), then run this again", plain(c), how))
			continue
		}
		bundle := filepath.Join(from, "unpushed.bundle")
		if exists("", bundle) {
			// The saved commits may build on what another remote has (a
			// branch pushed to a fork), which a fresh clone lacks. Those
			// are the user's to fetch: git here has no network.
			if out, err := gitWrite(clone, []string{from}, "fetch", "-q", bundle, "+refs/heads/*:refs/ws-backup/*"); err != nil {
				// In the session's sandbox, not on the host: git in the
				// clone obeys the clone's own configuration.
				var fetch []string
				for _, r := range also {
					if regexp.MustCompile(`^[\w.-]+$`).MatchString(r[0]) && pushURL.MatchString(r[1]) {
						fetch = append(fetch, fmt.Sprintf("git remote add %s %s; git fetch %s", shellQuote(r[0]), shellQuote(r[1]), shellQuote(r[0])))
					}
				}
				hint := "have its session fetch the clone's other remotes"
				if len(fetch) > 0 {
					hint = "have its session fetch what they build on, or run in the clone from a shell in its sandbox (ws open, never on the host): " + strings.Join(fetch, "; ")
				}
				notes = append(notes, fmt.Sprintf("%s: the saved commits could not be read (%s). They build on commits this clone lacks: %s. Then run this again.%s",
					plain(c), plain(oneLine(strings.TrimSpace(string(out)))), hint, beside()))
				continue
			}
			// Commits made on no branch, when there were any.
			_, _ = gitWrite(clone, []string{from}, "fetch", "-q", bundle, "+HEAD:refs/ws-backup/HEAD")
			notes = append(notes, fmt.Sprintf("%s: unpushed commits are back, under refs/ws-backup/", c))
		}
		status, _ := gitIn(clone, "status", "--porcelain=v1")
		clean := len(status) == 0
		if branch := info["branch"]; clean && branch != "" && branch != "HEAD" {
			saved := "refs/ws-backup/" + branch
			if _, err := gitIn(clone, "rev-parse", "--verify", "-q", saved); err == nil {
				if _, err := gitIn(clone, "rev-parse", "--verify", "-q", "refs/heads/"+branch); err != nil {
					_, _ = gitWrite(clone, nil, "checkout", "-q", "-b", branch, saved)
				} else if _, err := gitWrite(clone, nil, "checkout", "-q", branch); err == nil {
					_, _ = gitWrite(clone, nil, "merge", "-q", "--ff-only", saved)
				}
			} else {
				_, _ = gitWrite(clone, nil, "checkout", "-q", branch)
			}
		} else if clean && info["branch"] == "HEAD" {
			// It was on no branch: back to the saved commit, on none.
			if _, err := gitIn(clone, "rev-parse", "--verify", "-q", "refs/ws-backup/HEAD"); err == nil {
				_, _ = gitWrite(clone, nil, "checkout", "-q", "--detach", "refs/ws-backup/HEAD")
			}
		}
		if !exists("", patch) && !exists("", files) && !exists("", whole) {
			continue
		}
		cur, _ := gitIn(clone, "rev-parse", "HEAD")
		if !clean || strings.TrimSpace(string(cur)) != info["commit"] {
			// Not the checkout the changes were made on: applying them
			// could mix them into other work.
			notes = append(notes, fmt.Sprintf("%s: it has changes of its own, or is not at commit %s.%s", c, short(info["commit"], 12), beside()))
			continue
		}
		if exists("", patch) {
			if out, err := gitWrite(clone, []string{from}, "apply", "--whitespace=nowarn", patch); err != nil {
				_ = copyFile(patch, clone+".uncommitted.patch")
				notes = append(notes, fmt.Sprintf("%s: the patch did not apply and was left beside it: %s", c, oneLine(strings.TrimSpace(string(out)))))
				continue
			}
		}
		m := 0
		if exists("", whole) {
			m, _ = untar(whole, clone, true)
		}
		n := 0
		if exists("", files) {
			n, _ = untarNew(files, clone)
		}
		if m > 0 {
			notes = append(notes, fmt.Sprintf("%s: %d changed files put back whole (files it had removed are not removed again), %d new files put back", c, m, n))
			continue
		}
		notes = append(notes, fmt.Sprintf("%s: uncommitted changes applied, %d new files put back", c, n))
	}
	// Printed to the user's terminal, and made of names a session chose
	// and of what git said of its files: one line each, as plain text.
	for i, n := range notes {
		notes[i] = oneLine(plain(n))
	}
	return notes
}
