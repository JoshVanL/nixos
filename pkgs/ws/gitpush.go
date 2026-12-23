package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Sessions never commit or push: the work they leave is the user's to send.
// Typing the two git commands for every one of them is most of what working
// through the list costs, so `ws push` does it, after showing what will go
// and being told yes.
//
// This runs on the host with the user's credentials, on a clone that is a
// session's: its files, its .git/config and its hooks are whatever the
// session wrote. These rules follow, and everything here keeps them:
//
//   - The session says what to push as data (a pushSpec in its status),
//     never as a command, and every part is checked.
//   - Git never runs on the host with the clone's own configuration, which
//     can name programs to run. The commit is made and pushed from a
//     repository of ws's own, made for the occasion, that borrows the
//     clone's objects and working files and nothing else of it. What is read
//     from the clone itself (its HEAD, its remote's address) is read in the
//     jail (backup_git.go). A clone with a repository nested in it is
//     refused: git would step into that one with its configuration.
//   - What is shown is what is sent. The changes are staged once, into
//     ws's own index, before anything is asked; the diff shown is of that,
//     and the commit is of that, whatever the session writes meanwhile. The
//     message is read once. What the remote already has is asked of the
//     remote. And nothing a session wrote reaches the terminal with a
//     control character in it.

// pushSpec is one clone's work to commit and push.
type pushSpec struct {
	Clone   string `json:"clone"`             // the directory in the workspace
	Remote  string `json:"remote"`            // one of the clone's own remotes
	Branch  string `json:"branch"`            // the branch on that remote
	Message string `json:"message,omitempty"` // a file in the workspace holding the commit message
	// A pull request to open once the branch is pushed (openpr.go): the
	// file with its title and description, the repository it goes to,
	// and the branch there, when not that repository's main one.
	PR   string `json:"pr,omitempty"`
	Into string `json:"into,omitempty"`
	Base string `json:"base,omitempty"`
	// local is a commit that stays on this machine (ws accept): what the
	// remote has is read from what the clone last fetched of it and of
	// its origin, and the remote is not asked. Never set by a session.
	local bool
	// at is the commit the branch is at on the remote once pushed, for
	// telling a pull request of it that has merged (openpr.go).
	at string
	// labelsOnly leaves a pull request's title and description alone:
	// for one that has merged.
	labelsOnly bool
}

const pushForm = "--push clone=<directory>,remote=<remote>,branch=<branch>[,message=<file>][,pr=<file>,into=<owner/repo>[,base=<branch>]]"

// control reports whether s has a control character other than those
// allowed: what could move a terminal's cursor or rewrite what it shows.
func control(s string, allowed string) bool {
	return strings.ContainsFunc(s, func(r rune) bool {
		return (r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0)) && !strings.ContainsRune(allowed, r)
	})
}

// plain is text a session wrote, made safe to print: its control characters
// (but newlines and tabs) shown as "?".
func plain(s string) string {
	return strings.Map(func(r rune) rune {
		if (r < 0x20 && r != '\n' && r != '\t') || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			return '?'
		}
		return r
	}, s)
}

// validate checks the fields as written, before anything on disk is looked
// at: each must be a plain name, with nothing in it that git, a path or a
// terminal could read as more than that.
func (p pushSpec) validate() error {
	for name, v := range map[string]string{"clone": p.Clone, "remote": p.Remote, "branch": p.Branch, "message": p.Message, "pr": p.PR, "into": p.Into, "base": p.Base} {
		if strings.ContainsAny(v, ",= ") || control(v, "") || strings.HasPrefix(v, "-") {
			return fmt.Errorf("--push: %s %q must be a plain name (no spaces, commas, =, control characters or leading -)", name, v)
		}
	}
	switch {
	case p.Clone == "" || p.Remote == "" || p.Branch == "":
		return fmt.Errorf("--push needs clone, remote and branch: %s", pushForm)
	case p.Clone == "." || strings.Contains(p.Clone, "\\") || !filepath.IsLocal(p.Clone):
		return fmt.Errorf("--push: clone %q must be a directory inside the workspace, by its path from the top", p.Clone)
	case strings.ContainsAny(p.Remote, ":/\\"):
		return fmt.Errorf("--push: remote %q must be the name of a remote (as git remote lists it), not an address", p.Remote)
	case strings.ContainsAny(p.Branch, ":\\~^?*["):
		return fmt.Errorf("--push: %q is not a branch name", p.Branch)
	case p.Message != "" && !filepath.IsLocal(p.Message):
		return fmt.Errorf("--push: message %q must be a file inside the workspace", p.Message)
	}
	if err := p.checkPR(); err != nil {
		return err
	}
	return nil
}

// parsePush reads a --push value: clone=cli,remote=fork,branch=feat-x[,message=file].
func parsePush(s string) (pushSpec, error) {
	var p pushSpec
	for _, part := range strings.Split(s, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok || v == "" {
			return p, fmt.Errorf("--push %q: expected %s", s, pushForm)
		}
		switch k {
		case "clone":
			p.Clone = v
		case "remote":
			p.Remote = v
		case "branch":
			p.Branch = v
		case "message":
			p.Message = v
		case "pr":
			p.PR = v
		case "into":
			p.Into = v
		case "base":
			p.Base = v
		default:
			return p, fmt.Errorf("--push %q: unknown part %q; expected %s", s, k, pushForm)
		}
	}
	return p, p.validate()
}

// pushURL matches the addresses ws pushes to: a repository on GitHub, over
// HTTPS or SSH. Anything else a clone's configuration names (a local path,
// another host, a transport that runs a program) is refused. A variable so
// that tests can push to a repository on disk.
// sshGitHub is a repository on GitHub named for SSH, with its owner and name.
var sshGitHub = regexp.MustCompile(`^(?:git@github\.com:|ssh://git@github\.com/)([\w.-]+/[\w.-]+?)(?:\.git)?/?$`)

var pushURL = regexp.MustCompile(`^(?:https://github\.com/|git@github\.com:|ssh://git@github\.com/)[\w.-]+/[\w.-]+?(?:\.git)?/?$`)

// httpsGitHub is a repository on GitHub named for HTTPS, with its owner
// and name.
var httpsGitHub = regexp.MustCompile(`^https://github\.com/([\w.-]+/[\w.-]+?)(?:\.git)?/?$`)

// pushOver is the address a push goes to. A repository on GitHub is pushed
// to over SSH, with the user's key, whatever its remote says: the clones
// of a sandbox name theirs for HTTPS, to read without a key, and the host
// has no password for GitHub to push with.
func pushOver(url string) string {
	if m := httpsGitHub.FindStringSubmatch(url); m != nil {
		return "git@github.com:" + m[1] + ".git"
	}
	return url
}

// pushHead names a branch of a repository on GitHub, as a pull request's
// head is named: "owner/repo:branch" in lower case.
func pushHead(url, branch string) string {
	repo := url
	for _, re := range []*regexp.Regexp{sshGitHub, httpsGitHub} {
		if m := re.FindStringSubmatch(url); m != nil {
			repo = m[1]
		}
	}
	return strings.ToLower(repo + ":" + branch)
}

// under reports whether path, with every link in it followed, lies in dir.
func under(path, dir string) bool {
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	base, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(base, real)
	return err == nil && filepath.IsLocal(rel)
}

// emptyTree is the tree with nothing in it, which every repository knows.
const emptyTree = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"

// aheadShown is how many of the commits the remote lacks are listed.
const aheadShown = 30

// pushWork is a pushSpec checked against what is on disk, with what there
// is to send and the repository of ws's own to send it from.
type pushWork struct {
	pushSpec
	Dir       string   // the clone, where it really is
	Root      string   // its workspace, where that really is
	As        string   // the path the workspace was given by, which a link may lead through
	Local     string   // the branch the clone has checked out; "" for none
	Subject   string   // the first line of the commit it is at
	Shallow   bool     // the clone's history is cut short
	Sub       bool     // it has repositories inside it (submodules), which are left alone
	URL       string   // where the remote is: what is pushed to
	Text      []byte   // the commit message, read once
	Changed   []string // tracked files with uncommitted changes
	Untracked []string // new files, not ignored, that the session did not add
	Added     []string // new files the session added (git add): among Changed
	Nested    []string // repositories inside the clone: never added
	Ahead     []string // commits the remote branch lacks, newest first, a line each, at most aheadShown
	AheadAll  int      // how many it lacks in all
	NewBranch bool     // the remote has no such branch yet
	Replaces  string   // the remote branch's tip that a yes replaces (a forced push, replace.go); "" for a push that only adds
	Lost      []string // the commits that leave the remote branch then, newest first, a line each
	gitDir    string   // ws's own repository
	was       string   // the commit the clone is at
	base      string   // what the remote has of this branch's history: its tip, or where a new branch leaves the remote's others
	lacks     []string // the revisions that name the commits the remote lacks
	// What a yes commits, staged when the clone was checked: its tracked
	// changes, and those with the new files besides. "" for nothing.
	tree, treeNew string
}

// git is a git command in ws's own repository, on the clone's working
// files. Its configuration is the user's and ws's, never the clone's;
// hooks and whatever else could run a program are off besides.
func (w pushWork) git(args ...string) *exec.Cmd {
	base := []string{
		"--git-dir=" + w.gitDir, "--work-tree=" + w.Dir,
		"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "submodule.recurse=false",
		"-c", "diff.ignoreSubmodules=all", "-c", "protocol.ext.allow=never", "-c", "protocol.file.allow=user", "-c", "core.pager=cat",
	}
	cmd := exec.Command(gitPath(), append(base, args...)...)
	cmd.Dir = w.Dir
	return cmd
}

// out runs a git command of w.git and returns what it printed, trimmed.
func (w pushWork) out(stdin string, args ...string) (string, error) {
	cmd := w.git(args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	b, err := cmd.Output()
	return strings.TrimSpace(string(b)), err
}

// pushRan records the git commands run to commit and push, for the tests
// to read.
var pushRan [][]string

// pushRefused is what the last push refused for naming Claude as an
// author or linking to a session, for telling the session.
var pushRefused []string

// check validates a pushSpec against its workspace, makes the repository
// to work from, stages what would be committed, and asks the remote what
// it has. Every refusal is here, before anything is asked of the user. The
// caller removes the repository (cleanup).
func (p pushSpec) check(workspace string) (w pushWork, err error) {
	if err := p.validate(); err != nil {
		return w, err
	}
	// The clone may be deeper in the workspace, or reached by a link in
	// it: where that leads is worked out once, has to be inside the
	// workspace, and is what is used from here on, never the link.
	w = pushWork{pushSpec: p}
	real, e := filepath.EvalSymlinks(filepath.Join(workspace, p.Clone))
	if fi, e2 := os.Lstat(real); e != nil || e2 != nil || !fi.IsDir() || !exists(real, ".git") {
		return w, fmt.Errorf("%s is not a repository in the workspace", p.Clone)
	}
	base, e := filepath.EvalSymlinks(workspace)
	if e != nil {
		return w, e
	}
	if rel, e := filepath.Rel(base, real); e != nil || !filepath.IsLocal(rel) || rel == "." {
		return w, fmt.Errorf("%s is not a clone inside the workspace: it is the workspace itself, or leads outside it", p.Clone)
	}
	w.Dir, w.Root = real, base
	if w.As, e = filepath.Abs(workspace); e != nil {
		return w, e
	}
	// From the clone itself, read in the jail: where its objects are, the
	// commit it is at, and the address of the remote.
	common, err := w.in("rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return w, fmt.Errorf("%s: not a git repository ws can read: %w", p.Clone, err)
	}
	objects := filepath.Join(strings.TrimSpace(string(common)), "objects")
	if !under(objects, workspace) {
		return w, fmt.Errorf("%s keeps its repository outside the workspace", p.Clone)
	}
	head, err := w.in("rev-parse", "-q", "--verify", "HEAD^{commit}")
	if err != nil {
		return w, fmt.Errorf("%s has no commit yet", p.Clone)
	}
	w.was = strings.TrimSpace(string(head))
	if !regexp.MustCompile(`^[0-9a-f]{40,64}$`).MatchString(w.was) {
		return w, fmt.Errorf("%s: its HEAD does not read as a commit", p.Clone)
	}
	url, _ := w.in("config", "--get", "remote."+p.Remote+".pushurl")
	if len(bytes.TrimSpace(url)) == 0 {
		if url, err = w.in("config", "--get", "remote."+p.Remote+".url"); err != nil {
			return w, fmt.Errorf("%s has no remote named %q", p.Clone, p.Remote)
		}
	}
	w.URL = strings.TrimSpace(string(url))
	// A fork that is not called as its upstream is (forkNames), in a
	// clone made before that was known.
	if origin, e := w.in("config", "--get", "remote.origin.url"); e == nil {
		w.URL = forkFixed(loadConfig(), strings.TrimSpace(string(origin)), w.URL)
	}
	if !pushURL.MatchString(w.URL) {
		return w, fmt.Errorf("%s: remote %q is at %q, which is not a repository on GitHub: ws does not push there", p.Clone, p.Remote, plain(w.URL))
	}
	if err := exec.Command(gitPath(), "check-ref-format", "--branch", p.Branch).Run(); err != nil {
		return w, fmt.Errorf("%q is not a valid branch name", p.Branch)
	}
	if p.Message != "" {
		if w.Text, err = pushMessage(workspace, p.Message); err != nil {
			return w, err
		}
	}

	// ws's own repository: the clone's objects, borrowed, and its commit.
	if w.gitDir, err = os.MkdirTemp("", "ws-push-*"); err != nil {
		return w, err
	}
	defer func() {
		if err != nil {
			w.cleanup()
		}
	}()
	if out, e := exec.Command(gitPath(), "init", "-q", "--bare", w.gitDir).CombinedOutput(); e != nil {
		return w, fmt.Errorf("git init: %s", strings.TrimSpace(string(out)))
	}
	if err = os.WriteFile(filepath.Join(w.gitDir, "objects", "info", "alternates"), []byte(objects+"\n"), 0o644); err != nil {
		return w, err
	}
	for _, args := range [][]string{{"update-ref", "refs/heads/ws-push", w.was}, {"symbolic-ref", "HEAD", "refs/heads/ws-push"}, {"read-tree", "HEAD"}} {
		if out, e := w.git(args...).CombinedOutput(); e != nil {
			return w, fmt.Errorf("%s: git %s: %s", p.Clone, args[0], plain(strings.TrimSpace(string(out))))
		}
	}
	// A clone whose history is cut short says where in a file, which ws's
	// own repository needs too: without it git looks for commits that are
	// not there.
	if b, e := os.ReadFile(filepath.Join(strings.TrimSpace(string(common)), "shallow")); e == nil && len(b) > 0 && len(b) < 8<<20 {
		var keep []string
		for _, l := range strings.Fields(string(b)) {
			if regexp.MustCompile(`^[0-9a-f]{40,64}$`).MatchString(l) {
				keep = append(keep, l)
			}
		}
		if len(keep) > 0 {
			w.Shallow = true
			if err = os.WriteFile(filepath.Join(w.gitDir, "shallow"), []byte(strings.Join(keep, "\n")+"\n"), 0o644); err != nil {
				return w, err
			}
		}
	}
	if b, e := w.in("symbolic-ref", "-q", "--short", "HEAD"); e == nil {
		w.Local = strings.TrimSpace(string(b))
	}
	w.Subject, _ = w.out("", "log", "-1", "--format=%s", "HEAD")
	// A repository inside the clone, as a submodule: git would run in it
	// with its own configuration to see what changed there.
	tree, e := w.out("", "ls-tree", "-r", "HEAD")
	if e != nil {
		return w, fmt.Errorf("%s: git ls-tree: %w", p.Clone, e)
	}
	for _, l := range strings.Split(tree, "\n") {
		if strings.HasPrefix(l, "160000 ") {
			// Never looked into (every git here ignores them), never
			// staged: the commit keeps them as the last one has them.
			w.Sub = true
		}
	}
	status, e := w.git("status", "--porcelain=v1", "-z", "--untracked-files=all", "--ignore-submodules=all").Output()
	if e != nil {
		return w, fmt.Errorf("%s: git status: %w", p.Clone, e)
	}
	// Every path a change touches, as git names it: those to take as they
	// are now, and those that are gone.
	var paths, gone []string
	entries := strings.Split(string(status), "\x00")
	for i := 0; i < len(entries); i++ {
		entry := entries[i]
		switch {
		case len(entry) < 4:
		case strings.HasPrefix(entry, "??") && strings.HasSuffix(entry, "/"):
			// A directory listed whole is a repository of its own.
			w.Nested = append(w.Nested, entry[3:])
		case strings.HasPrefix(entry, "??"):
			w.Untracked = append(w.Untracked, entry[3:])
		default:
			w.Changed = append(w.Changed, entry[3:])
			if entry[0] == 'D' || entry[1] == 'D' {
				gone = append(gone, entry[3:])
			} else {
				paths = append(paths, entry[3:])
			}
			if entry[0] == 'R' || entry[0] == 'C' {
				i++ // the name it had before follows as an entry of its own
				switch {
				case i >= len(entries):
				case entry[0] == 'R':
					gone = append(gone, entries[i])
				default:
					paths = append(paths, entries[i])
				}
			}
		}
	}
	// A new file the session added to the clone's own index (git add) is
	// part of its change, as its commit message says: committed with the
	// rest on a yes, and shown with it. Left out without [a] are only the
	// files nobody named.
	if added, e := w.in("diff", "--cached", "--name-only", "--diff-filter=A", "-z", "--no-renames"); e == nil {
		for _, f := range strings.Split(string(added), "\x00") {
			// One that git status does not list is ignored by a
			// .gitignore and was added all the same (git add -f).
			if f == "" || slices.Contains(w.Changed, f) {
				continue
			}
			if fi, e := os.Lstat(filepath.Join(w.Dir, f)); e != nil || fi.IsDir() || !filepath.IsLocal(f) {
				continue
			}
			w.Untracked = slices.DeleteFunc(w.Untracked, func(u string) bool { return u == f })
			w.Changed, w.Added, paths = append(w.Changed, f), append(w.Added, f), append(paths, f)
		}
	}
	if len(w.Changed) > 0 && w.Text == nil {
		return w, fmt.Errorf("%s has uncommitted changes and the session named no commit message file (message=<file>)", p.Clone)
	}
	// Staged now, by name, into ws's own index: what is shown and what is
	// committed are this, whatever is written in the clone from here on.
	// What is gone is removed without a look at the files: git refuses to
	// look for one below a link, which is what a directory replaced by a
	// link leaves of the files it held.
	if len(gone) > 0 {
		if err = w.stage(gone, "--force-remove"); err != nil {
			return w, err
		}
	}
	if len(paths) > 0 {
		if err = w.stage(paths, "--add", "--remove"); err != nil {
			return w, err
		}
	}
	if len(w.Changed) > 0 {
		if w.tree, err = w.out("", "write-tree"); err != nil {
			return w, err
		}
	}

	// What the remote has, asked of the remote itself, not of what the
	// clone remembers of it.
	//
	// A remote reached over SSH is first asked over HTTPS, which a public
	// repository answers to anyone: reading it then needs no key, and so
	// no PIN or touch before anything is shown. Only what a yes pushes
	// goes over SSH. A private one does not answer, and is asked as it is.
	read := w.URL
	heads, e := "", fmt.Errorf("not asked")
	if p.local {
		// Branches of the remote as refs/heads, those of origin beside
		// them under a name no branch to push has.
		var lines []string
		for _, of := range [][2]string{{p.Remote, "refs/heads/"}, {"origin", "refs/of-origin/"}} {
			remote, as := of[0], of[1]
			if as == "refs/of-origin/" && p.Remote == "origin" {
				continue
			}
			b, _ := w.in("for-each-ref", "--format=%(objectname)%09"+as+"%(refname:lstrip=3)", "refs/remotes/"+remote)
			lines = append(lines, nonEmptyLines(b)...)
		}
		heads, e = strings.Join(lines, "\n"), nil
	}
	if m := sshGitHub.FindStringSubmatch(w.URL); m != nil && !p.local {
		open := "https://github.com/" + m[1]
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		cmd := exec.CommandContext(ctx, gitPath(), "--git-dir="+w.gitDir, "-c", "credential.helper=", "-c", "core.askPass=", "ls-remote", "--heads", open)
		cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=", "SSH_ASKPASS=")
		b, err := cmd.Output()
		cancel()
		if err == nil {
			heads, e, read = strings.TrimSpace(string(b)), nil, open
		}
	}
	if e != nil {
		heads, e = w.out("", "ls-remote", "--heads", w.URL)
	}
	if e != nil {
		return w, fmt.Errorf("%s: %s could not be asked what it has (%w): nothing is pushed blind", p.Clone, p.Remote, e)
	}
	tip, tips := "", []string{}
	for _, l := range strings.Split(heads, "\n") {
		sha, ref, ok := strings.Cut(l, "\t")
		if !ok || !regexp.MustCompile(`^[0-9a-f]{40,64}$`).MatchString(sha) {
			continue
		}
		tips = append(tips, sha)
		if ref == "refs/heads/"+p.Branch {
			tip = sha
		}
	}
	// Those of its commits this clone has too.
	var known []string
	if len(tips) > 0 {
		have, _ := w.out(strings.Join(tips, "\n")+"\n", "cat-file", "--batch-check")
		for _, l := range strings.Split(have, "\n") {
			if f := strings.Fields(l); len(f) >= 2 && f[1] == "commit" {
				known = append(known, f[0])
			}
		}
	}
	if tip == "" && len(tips) > 0 && len(known) == 0 && !p.local {
		// A branch new to a remote the clone has not fetched of late (a
		// fork synced since): its main branch is fetched, into ws's own
		// repository and not the clone, to have something to compare with.
		if w.git("fetch", "-q", "--no-tags", read, "HEAD").Run() == nil {
			if sha, e := w.out("", "rev-parse", "--verify", "-q", "FETCH_HEAD^{commit}"); e == nil && sha != "" {
				known = []string{sha}
			}
		}
	}
	// With its history cut short, a clone may reach none of the remote's
	// branches. What it has that they lack is still what a push sends:
	// shown as that, and said to be all the clone knows.
	cut := func() error {
		w.NewBranch = true
		w.lacks = append([]string{"HEAD", "--not"}, known...)
		revs, e := w.out("", append([]string{"rev-list"}, w.lacks...)...)
		if e != nil || revs == "" {
			return fmt.Errorf("%s: its history is cut short (a shallow clone) and ws cannot work out what a push would add; push by hand from a shell in the clone", p.Clone)
		}
		all := strings.Split(revs, "\n")
		w.base = emptyTree
		if parent, e := w.out("", "rev-parse", "--verify", "-q", all[len(all)-1]+"^^{commit}"); e == nil && parent != "" {
			if w.git("cat-file", "-e", parent).Run() == nil {
				w.base = parent
			}
		}
		return nil
	}
	never := fmt.Sprintf("%s: %s %s has commits this clone does not build on (it was rebased, or the branch moved on). ws never forces a push: merge the remote branch in, or push by hand from a shell there", p.Clone, p.Remote, p.Branch)
	switch {
	case tip != "":
		if !strings.Contains(strings.Join(known, " "), tip) || w.git("merge-base", "--is-ancestor", tip, "HEAD").Run() != nil {
			// Only a bot's backport branch, and only when nothing of
			// substance leaves it (replace.go).
			lost, why := w.replaceable(tip, read, known)
			if errors.Is(why, errNotBackport) {
				return w, fmt.Errorf("%s", never)
			}
			if why != nil {
				return w, fmt.Errorf("%s: %s %s has commits this clone does not build on, and ws replaces a backport branch only when nothing is lost by it: %w", p.Clone, p.Remote, p.Branch, why)
			}
			w.Replaces, w.Lost = tip, lost
		}
		w.base, w.lacks = tip, []string{tip + "..HEAD"}
	case len(tips) == 0:
		// A repository with nothing in it yet: all of it is new there.
		w.NewBranch, w.base, w.lacks = true, emptyTree, []string{"HEAD"}
	case len(known) == 0 && w.Shallow:
		if err = cut(); err != nil {
			return w, err
		}
	case len(known) == 0:
		return w, fmt.Errorf("%s: none of the branches of %s is in this clone's history, so ws cannot show what a push would add there; push by hand from a shell in the clone", p.Clone, p.Remote)
	default:
		// A branch new to the remote: what it adds is what none of the
		// remote's own branches has.
		w.NewBranch = true
		w.lacks = append([]string{"HEAD", "--not"}, known...)
		if w.base, e = w.out("", append([]string{"merge-base", "HEAD"}, known...)...); e != nil || w.base == "" {
			if !w.Shallow {
				return w, fmt.Errorf("%s: this clone's history shares nothing with the branches of %s; push by hand from a shell in the clone", p.Clone, p.Remote)
			}
			if err = cut(); err != nil {
				return w, err
			}
		}
	}
	count, _ := w.out("", append([]string{"rev-list", "--count"}, w.lacks...)...)
	w.AheadAll, _ = strconv.Atoi(count)
	list, _ := w.out("", append([]string{"log", "--oneline", "-n", strconv.Itoa(aheadShown)}, w.lacks...)...)
	w.Ahead = nonEmptyLines([]byte(plain(list)))
	// The commits it would send out that are the user's to answer for:
	// none names Claude as an author, in its message or as who made it,
	// or links to a session (attribution.go). Those are the ones committed
	// in the user's name (every one, when the clone names nobody) and any
	// committed as Claude: a merge's other side included, where a session
	// can have its own. Another person's commit that rides along is
	// theirs. And one the repository it was cloned from has already is
	// nobody's to reword.
	mine := map[string]bool{}
	for _, scope := range []string{"--local", "--global"} {
		if e, _ := w.out("", "config", scope, "--get", "user.email"); e != "" {
			mine[strings.ToLower(e)] = true
		}
	}
	logs, err := w.out("", append([]string{"log", "-n", "500", "--format=%H%x1f%an <%ae>%x1f%cn <%ce>%x1f%ce%x1f%B%x1e"}, w.lacks...)...)
	if err != nil {
		return w, fmt.Errorf("%s: the commits it would push could not be read (%w): nothing is pushed unread", p.Clone, err)
	}
	var upstream []string
	asked := false
	for _, c := range strings.Split(logs, "\x1e") {
		f := strings.SplitN(strings.TrimSpace(c), "\x1f", 5)
		if len(f) != 5 {
			continue
		}
		if len(mine) > 0 && !mine[strings.ToLower(f[3])] && !claudeIdentity.MatchString(f[2]) {
			continue
		}
		what := "commit " + f[0][:min(len(f[0]), 9)] + " in " + p.Clone
		bad := attributionIn(what, f[4])
		for _, who := range f[1:3] {
			if bad == nil && claudeIdentity.MatchString(who) {
				bad = attributionErr{What: what, Line: who}
			}
		}
		if bad == nil {
			continue
		}
		// Upstream's: reachable from what the clone last fetched of its
		// origin, or from a branch origin has now that the clone has too.
		// Asked only here, when it matters.
		if !asked {
			asked = true
			if refs, err := w.in("for-each-ref", "--format=%(objectname)", "refs/remotes/origin"); err == nil {
				for _, sha := range strings.Fields(string(refs)) {
					if regexpSHA.MatchString(sha) {
						upstream = append(upstream, "^"+sha)
					}
				}
			}
			for _, sha := range w.originTips() {
				upstream = append(upstream, "^"+sha)
			}
		}
		if left, err := w.out(strings.Join(upstream, "\n")+"\n", "rev-list", "-n", "1", "--stdin", f[0]); len(upstream) > 0 && err == nil && left == "" {
			continue
		}
		return w, fmt.Errorf("%w (if that commit is the upstream repository's and not this branch's own, run git fetch origin in %s and say your status again)", bad, p.Clone)
	}
	return w, nil
}

func (w pushWork) cleanup() {
	if w.gitDir != "" {
		os.RemoveAll(w.gitDir)
	}
}

func nonEmptyLines(b []byte) []string {
	var out []string
	for _, l := range strings.Split(string(b), "\n") {
		if strings.TrimSpace(l) != "" {
			out = append(out, l)
		}
	}
	return out
}

// stage brings these paths of the clone into ws's own index.
func (w pushWork) stage(names []string, how ...string) error {
	cmd := w.git(append(append([]string{"update-index"}, how...), "-z", "--stdin")...)
	cmd.Stdin = strings.NewReader(strings.Join(names, "\x00") + "\x00")
	if b, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%s: staging its changes: %w: %s", w.Clone, err, strings.TrimSpace(string(b)))
	}
	return nil
}

// stageNew stages the new files on top of the changes, once: when they are
// first asked for, to be shown or committed. Not before: they can be large
// (a built binary, test output), and most pushes leave them out. What was
// shown of them is what a then commits.
func (w *pushWork) stageNew() error {
	if w.treeNew != "" || !w.canNew() {
		return nil
	}
	err := w.stage(w.Untracked, "--add")
	if err == nil {
		w.treeNew, err = w.out("", "write-tree")
	}
	return err
}

// canNew reports whether the new files can be committed too: there are
// some, and a message to commit them with.
func (w pushWork) canNew() bool { return len(w.Untracked) > 0 && w.Text != nil }

// names is file names a session chose, one to a line, safe to print: no
// name can make a line of its own.
func names(list []string) string {
	clean := make([]string, len(list))
	for i, n := range list {
		clean[i] = strings.NewReplacer("\n", "?", "\t", "?").Replace(plain(n))
	}
	return strings.Join(clean, "\n")
}

// commits is the tree a yes would commit: the tracked changes, or those
// and the new files; "" when there is nothing to commit.
func (w pushWork) commits(withNew bool) string {
	if withNew && w.treeNew != "" {
		return w.treeNew
	}
	return w.tree
}

// commit commits what was staged (with the new files too when asked), in
// ws's own repository, and returns the commit it is then at: the one the
// clone was at when nothing was staged. Nothing leaves the machine.
func (w pushWork) commit(withNew bool, out io.Writer) (sha string, err error) {
	if tree := w.commits(withNew); tree != "" {
		// The index becomes exactly what was staged and shown; the
		// working files are not read again.
		if err := w.run(out, nil, "read-tree", tree); err != nil {
			return "", fmt.Errorf("git read-tree: %w", err)
		}
		// The message that was shown, as bytes, kept as it is but for
		// blank lines at its ends: a line starting with # is part of it.
		if err := w.run(out, w.Text, "commit", "-q", "-s", "--no-verify", "--cleanup=whitespace", "-F", "-"); err != nil {
			return "", fmt.Errorf("git commit: %w", err)
		}
	}
	return w.out("", "rev-parse", "HEAD")
}

// run is a git command of w.git that is shown as it runs.
func (w pushWork) run(out io.Writer, stdin []byte, args ...string) error {
	cmd := w.git(args...)
	pushRan = append(pushRan, cmd.Args)
	fmt.Fprintf(out, "%s$ git %s%s\n", dim, plain(strings.Join(args, " ")), reset)
	cmd.Stdout, cmd.Stderr = out, out
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	} else {
		cmd.Stdin = os.Stdin // for a passphrase or a key's touch
	}
	return cmd.Run()
}

// send commits what was staged (with the new files too when asked) and
// pushes the branch. It returns the commit pushed.
func (w pushWork) send(withNew bool, out io.Writer) (sha string, err error) {
	if _, err := w.commit(withNew, out); err != nil {
		return "", err
	}
	args := []string{"push", "--no-verify"}
	if w.Replaces != "" {
		// Only over the commit that was shown: a branch that moved since
		// is refused by the remote.
		args = append(args, "--force-with-lease=refs/heads/"+w.Branch+":"+w.Replaces)
	}
	if err := w.run(out, nil, append(args, pushOver(w.URL), "HEAD:refs/heads/"+w.Branch)...); err != nil {
		return "", fmt.Errorf("git push: %w", err)
	}
	return w.out("", "rev-parse", "HEAD")
}

// lineUp gives the clone the commit that was made for it, so that its
// branch is where the remote's now is and its files no longer show as
// changed. In the jail, as all git in the clone. It reports whether it did:
// not when the session has moved the clone on meanwhile.
func (w pushWork) lineUp(sha string) bool {
	if sha == w.was {
		return true // nothing was committed: the clone had it all
	}
	bundle := filepath.Join(w.gitDir, "new.bundle")
	if w.git("bundle", "create", "-q", bundle, "refs/heads/ws-push", "^"+w.was).Run() != nil {
		return false
	}
	if now, err := w.in("rev-parse", "HEAD"); err != nil || strings.TrimSpace(string(now)) != w.was {
		return false
	}
	if _, err := w.write([]string{w.gitDir}, "fetch", "-q", bundle, "refs/heads/ws-push"); err != nil {
		return false
	}
	// Mixed: the branch and index move to the commit, the files stay.
	_, err := w.write(nil, "reset", "-q", sha)
	return err == nil
}

// showDiff shows what a yes would send. Through a pager on a terminal: it
// can be long. git is asked for no colour, and every control character in
// what it prints is made visible (plain): colour codes written into a file
// are enough to hide part of a line. The colours are then put on here, by
// what each line is, so that the only codes the terminal gets are ws's.
func (w pushWork) showDiff(out io.Writer, withNew bool) {
	f, _ := out.(*os.File)
	st, err := os.Stdout.Stat()
	terminal := f == os.Stdout && err == nil && st.Mode()&os.ModeCharDevice != 0
	var page bytes.Buffer
	show := func(args ...string) {
		cmd := w.git(append([]string{"-c", "color.ui=never", "--no-pager"}, args...)...)
		text, _ := cmd.CombinedOutput()
		page.WriteString(colourDiff(plain(string(text)), terminal))
	}
	defer func() {
		less, err := exec.LookPath("less")
		if !terminal || err != nil {
			_, _ = out.Write(page.Bytes())
			return
		}
		// -R passes colours through, and only those; LESSSECURE takes
		// away its shell, its editor and its files.
		cmd := exec.Command(less, "-FXR")
		cmd.Env = append(os.Environ(), "LESSSECURE=1", "LESS=", "LESSOPEN=", "LESSCLOSE=")
		cmd.Stdin, cmd.Stdout, cmd.Stderr = &page, out, out
		if cmd.Run() != nil {
			_, _ = out.Write(page.Bytes())
		}
	}()
	const safe = "--no-ext-diff"
	after := "HEAD"
	if w.tree != "" {
		after = w.tree
		fmt.Fprintf(&page, "%sUncommitted, as y commits it:%s\n", bold, reset)
		show("diff", safe, "--no-textconv", "HEAD", w.tree)
	}
	if withNew && w.treeNew != "" {
		fmt.Fprintf(&page, "%sThe new files, which only a commits besides:%s\n", bold, reset)
		show("diff", safe, "--no-textconv", after, w.treeNew)
	}
	if w.AheadAll > 0 {
		// Along the branch's own line: each of its commits, and for a
		// merge what the merge itself changed beyond bringing the other
		// branch in (a conflict's resolution, or anything slipped in).
		// What the other branch brought is that branch's, and is counted
		// in the total below, not shown commit by commit.
		own, _ := w.out("", append([]string{"rev-list", "--count", "--first-parent"}, w.lacks...)...)
		fmt.Fprintf(&page, "%sCommits the remote lacks, along this branch (%s of %d; the rest came in through merges):%s\n", bold, own, w.AheadAll, reset)
		show(append([]string{"log", "-p", "--stat", "--first-parent", "--diff-merges=remerge", safe, "--no-textconv"}, w.lacks...)...)
	}
	if after == "HEAD" && w.AheadAll == 0 {
		if !withNew || w.treeNew == "" {
			fmt.Fprintln(&page, "Nothing to show: no uncommitted changes and no commits the remote lacks.")
		}
		return
	}
	// The whole of it, merges and all: nothing reaches the branch that is
	// not counted here.
	fmt.Fprintf(&page, "%sIn all, against what %s has of this branch now:%s\n", bold, plain(w.Remote), reset)
	show("diff", "--stat", "--stat-count=40", safe, "--no-textconv", w.base, after)
}

// colourDiff colours a diff, or a log with diffs, that holds no control
// characters: added lines green, removed red, the place in the file cyan,
// a file's and a commit's heading bold.
func colourDiff(text string, colour bool) string {
	if !colour {
		return text
	}
	const cyan = "\033[36m"
	var b strings.Builder
	for line := range strings.SplitSeq(text, "\n") {
		c := ""
		switch {
		case strings.HasPrefix(line, "+++ "), strings.HasPrefix(line, "--- "), strings.HasPrefix(line, "diff --"), strings.HasPrefix(line, "index "):
			c = bold
		case strings.HasPrefix(line, "commit "):
			c = bold + yellow
		case strings.HasPrefix(line, "@@"):
			c = cyan
		case strings.HasPrefix(line, "+"):
			c = green
		case strings.HasPrefix(line, "-"):
			c = red
		}
		if c != "" && line != "" {
			b.WriteString(c + line + reset)
		} else {
			b.WriteString(line)
		}
		b.WriteByte('\n')
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// pushWorkspace walks the user through a workspace's pushes: shows each,
// asks, and commits and pushes on yes. It returns what was pushed, for
// telling the session, and an error when one could not be.
func pushWorkspace(workspace string, specs []pushSpec, in io.Reader, out io.Writer, sc *script) (pushed []string, err error) {
	pushed, _, _, err = pushWorkspaceAll(workspace, specs, in, out, sc, "")
	return pushed, err
}

// pushWorkspaceAll also says how many were left (skipped, or not reached;
// one with nothing to push is neither pushed nor left), and which branches
// of which repositories are on the remote now as the clones have them
// (heads, "owner/repo:branch" in lower case). also is what else the user's
// yes stands for, so that an answer given to one thing is not taken for
// another.
func pushWorkspaceAll(workspace string, specs []pushSpec, in io.Reader, out io.Writer, sc *script, also string) (pushed []string, left int, heads []string, err error) {
	read := bufio.NewReader(in)
	ask := func(prompt string) string {
		fmt.Fprint(out, prompt)
		s, _ := read.ReadString('\n')
		return strings.ToLower(strings.TrimSpace(s))
	}
	failed := 0
	defer func() {
		if err == nil && failed > 0 {
			err = fmt.Errorf("%d of %d could not be pushed", failed, len(specs))
		}
	}()
	for i, spec := range specs {
		fmt.Fprintf(out, "\n%s[%d/%d] %s%s -> %s %s\n", bold, i+1, len(specs), plain(spec.Clone), reset, plain(spec.Remote), plain(spec.Branch))
		fmt.Fprintf(out, "%sLooking at what %s has, to show what a push would add. Nothing is pushed before your y; if your key asks for a PIN or a touch now, it is to read a private repository.%s\n", dim, plain(spec.Remote), reset)
		// Whether its branch is on GitHub as the clone has it, after this.
		there, sent, head := false, false, ""
		// A pull request that cannot be opened as written is said before
		// anything is pushed for it.
		if spec.PR != "" {
			if _, _, err := prText(workspace, spec.PR); err != nil {
				fmt.Fprintf(out, "%sNot pushed: its pull request cannot be opened as written: %s%s\n", red, plain(err.Error()), reset)
				if ae := (attributionErr{}); errors.As(err, &ae) {
					pushRefused = append(pushRefused, plain(err.Error()))
				}
				failed++
				continue
			}
		}
		w, err := spec.check(workspace)
		if err != nil {
			w.cleanup()
			// Its session is told, so that it puts the text right.
			if ae := (attributionErr{}); errors.As(err, &ae) {
				pushRefused = append(pushRefused, plain(err.Error()))
			}
			fmt.Fprintf(out, "%sNot pushed: %s%s\n", red, plain(err.Error()), reset)
			failed++
			continue
		}
		done := func() bool {
			defer w.cleanup()
			commits := w.tree != ""
			withNew := w.canNew()
			// The remote branch has the clone's commit already, whatever
			// else is asked about new files.
			there = !commits && w.AheadAll == 0 && !w.NewBranch
			if !commits && w.AheadAll == 0 && len(w.Untracked) == 0 && !w.NewBranch {
				fmt.Fprintln(out, "Nothing to push: it has no changes, and the remote branch has every commit.")
				there = true
				heads = append(heads, pushHead(w.URL, spec.Branch))
				return true
			}
			// What is sent is the commit the clone is at, whatever its
			// branch is called: said first, and loudly when the names differ.
			at := "no branch (a detached commit)"
			if w.Local != "" {
				at = "branch " + plain(w.Local)
			}
			fmt.Fprintf(out, "The clone is on %s%s%s, at %s %s\n", bold, at, reset, w.was[:min(10, len(w.was))], one(w.Subject, 90))
			if note := acceptedNote(workspace, w, commits); note != "" {
				fmt.Fprintln(out, note)
			}
			if w.Local != w.Branch {
				fmt.Fprintf(out, "%s%sThat is not the branch it would be pushed as (%s). Check this is the commit that was meant: a session that names the wrong clone sends the wrong work.%s\n", bold, yellow, plain(w.Branch), reset)
			}
			if w.Shallow {
				fmt.Fprintf(out, "%sThe clone's history is cut short (a shallow clone): the commits below are all it knows of that the remote lacks. GitHub refuses the push if it lacks what they build on.%s\n", yellow, reset)
			}
			if w.Sub {
				fmt.Fprintf(out, "%sIt has repositories inside it (submodules): they are not looked into, and stay as the last commit has them.%s\n", dim, reset)
			}
			fmt.Fprintf(out, "To: %s%s%s, branch %s", bold, pushOver(w.URL), reset, w.Branch)
			if w.NewBranch {
				fmt.Fprint(out, " (new there)")
			}
			fmt.Fprintln(out)
			if w.Replaces != "" {
				fmt.Fprintf(out, "%s%sThis is a forced push: it replaces what the branch has there (%s), and is refused if the branch has moved since.%s\n", bold, yellow, w.Replaces[:min(10, len(w.Replaces))], reset)
				fmt.Fprintf(out, "Commits that leave the branch (%d), each empty or with its change in a commit pushed:\n%s\n", len(w.Lost), indent(plain(strings.Join(w.Lost, "\n"))))
			}
			if w.AheadAll > 0 {
				fmt.Fprintf(out, "Commits the remote lacks (%d):\n%s\n", w.AheadAll, indent(strings.Join(w.Ahead, "\n")))
				if more := w.AheadAll - len(w.Ahead); more > 0 {
					fmt.Fprintf(out, "    %sand %d more, all of which are pushed: d shows what they change%s\n", yellow, more, reset)
				}
			}
			if commits {
				stat, _ := w.out("", "diff", "--stat", "--no-ext-diff", "--no-textconv", "HEAD", w.tree)
				fmt.Fprintf(out, "Uncommitted, to be committed (%d files):\n%s\n", len(w.Changed), indent(plain(stat)))
				if len(w.Added) > 0 {
					fmt.Fprintf(out, "Of those, new files the session added (%d):\n%s\n", len(w.Added), indent(names(w.Added)))
				}
			}
			if len(w.Untracked) > 0 {
				fmt.Fprintf(out, "%sOther new files, which the session did not add: left out unless you choose [a] (%d):%s\n%s\n", yellow, len(w.Untracked), reset, indent(names(w.Untracked)))
			}
			if len(w.Nested) > 0 {
				fmt.Fprintf(out, "%sRepositories inside the clone, never added:%s\n%s\n", yellow, reset, indent(names(w.Nested)))
			}
			// Shown whenever a commit may be made, also one of only new files.
			if w.Text != nil && (commits || withNew) {
				fmt.Fprintf(out, "The commit message (%s), to which your sign-off is added:\n%s\n", plain(w.Message), indent(strings.TrimRight(string(w.Text), "\n")))
			}
			// y alone has something to send: a commit to make, commits the
			// remote lacks, or a branch it lacks (of commits it has).
			plainYes := commits || w.AheadAll > 0 || w.NewBranch
			if w.NewBranch && !commits && w.AheadAll == 0 {
				fmt.Fprintln(out, "The branch is new there, at a commit the remote already has.")
			}
			var options []string
			if plainYes {
				options = append(options, "[y]es")
			}
			if withNew {
				options = append(options, "[a] yes, with the new files")
			}
			if !plainYes && !withNew {
				fmt.Fprintln(out, "Nothing to push but new files, and the session named no commit message for them.")
				left++
				failed++
				return true
			}
			options = append(options, "[d]iff", "[n]o", "[q]uit")
			// From the phone: named by what would be committed and sent, so
			// that a yes to one state of the clone is no yes to another.
			// What a yes with the new files would commit is fixed now: each
			// answer is a run of its own, and must be about what was shown.
			if sc != nil && withNew {
				if err := w.stageNew(); err != nil {
					withNew = false
				}
			}
			id := askID("push", spec.Clone, spec.Remote, spec.Branch, w.URL, w.was, w.base, w.tree, w.treeNew, strconv.Itoa(w.AheadAll), string(w.Text), also, w.Replaces)
			// A push that replaces commits is answered where all of it
			// can be read.
			if sc != nil && w.Replaces != "" {
				fmt.Fprintln(out, "A forced push is answered at the terminal, not from the phone: ws push there.")
				left++
				return true
			}
			var choices []choice
			if plainYes {
				choices = append(choices, choice{"y", "Commit and push"})
			}
			if withNew {
				choices = append(choices, choice{"a", "Commit and push, with the new files"})
			}
			choices = append(choices, choice{"d", "Show the diff"})
			for {
				a := ""
				if sc != nil {
					a = sc.ask(out, id, choices...)
				} else {
					a = ask(fmt.Sprintf("Commit and push %s? %s: ", plain(spec.Clone), strings.Join(options, "  ")))
				}
				switch {
				case (a == "y" || a == "yes") && plainYes, a == "a" && withNew:
					var sha string
					err := error(nil)
					if a == "a" {
						err = w.stageNew()
					}
					if err == nil {
						sha, err = w.send(a == "a", out)
					}
					if err != nil {
						fmt.Fprintf(out, "%sFailed: %s. Nothing after it was run.%s\n", red, err, reset)
						failed++
						return true
					}
					fmt.Fprintf(out, "%sPushed.%s\n", green, reset)
					there, sent, head = true, true, sha
					note := fmt.Sprintf("%s to %s %s, as commit %s", spec.Clone, spec.Remote, spec.Branch, short(sha, 12))
					if !w.lineUp(sha) {
						// The session is told how, in what it is sent.
						note += " (its clone could not be given that commit: there, run `git fetch " + spec.Remote + " " + spec.Branch + "` and `git reset FETCH_HEAD`, which keeps the files)"
					}
					pushed = append(pushed, note)
					heads = append(heads, pushHead(w.URL, spec.Branch))
					return true
				case a == "d" || a == "diff":
					if err := w.stageNew(); err != nil {
						fmt.Fprintf(out, "%sThe new files could not be read, and are not shown: %s%s\n", red, plain(err.Error()), reset)
					}
					w.showDiff(out, withNew)
				case a == "n" || a == "no" || a == "":
					fmt.Fprintln(out, "Skipped.")
					left++
					return true
				case a == "q" || a == "quit":
					return false
				}
			}
		}()
		// The pull request it names, once its branch is there.
		if done && there && spec.PR != "" {
			if spec.at = head; spec.at == "" {
				spec.at = w.was
			}
			note, how := spec.openPR(workspace, w.URL, func(id, prompt string, cs ...choice) string {
				if sc != nil {
					return sc.ask(out, id, cs...)
				}
				return ask(prompt)
			}, out)
			switch {
			case how == prFailed:
				left++
				failed++
				// What did go through, and what did not, is told.
				if note != "" && sent {
					pushed[len(pushed)-1] += "; " + note
				} else if note != "" && strings.Contains(note, "open already") {
					pushed = append(pushed, note)
				}
			case how == prDeclined && sent:
				// Pushed, and its pull request still to open: its session
				// stages that again, so that it stays the user's step.
				left++
				pushed[len(pushed)-1] += "; its pull request is not open yet: say your status again with --do push and the same --push, so that the user can open it"
			case how == prKept && sc != nil:
				// From the phone a question not answered yet reads as a
				// no: it stays to be answered. What was done is told.
				left++
				if sent {
					pushed[len(pushed)-1] += "; " + note
				} else {
					pushed = append(pushed, note)
				}
			case how == prDeclined:
				left++
			case sent:
				pushed[len(pushed)-1] += "; " + note
			default:
				// The branch was there already: told to its session alone.
				pushed = append(pushed, note)
			}
		}
		if !done {
			return pushed, left + len(specs) - i, heads, nil
		}
	}
	return pushed, left, heads, nil
}

// in runs git in the clone, jailed with its workspace, to read it.
func (w pushWork) in(args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd, err := jailedGitIn(ctx, w.Root, w.As, w.Dir, false, nil, args...)
	if err != nil {
		return nil, err
	}
	return cmd.Output()
}

// write runs git in the clone, jailed with its workspace, where it may
// change the clone. also are further paths it may read.
func (w pushWork) write(also []string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd, err := jailedGitIn(ctx, w.Root, w.As, w.Dir, true, also, args...)
	if err != nil {
		return nil, err
	}
	return cmd.CombinedOutput()
}

// originTips is the branch tips of the repository the clone was made
// from (its origin, where that is on GitHub) that the clone has too:
// what is reachable from them is upstream's, not the branch's own. Asked
// without a key, as the push remote is; none when it does not answer.
func (w pushWork) originTips() []string {
	origin, err := w.in("config", "--get", "remote.origin.url")
	url := strings.TrimSpace(string(origin))
	if err != nil || !pushURL.MatchString(url) {
		return nil
	}
	if m := sshGitHub.FindStringSubmatch(url); m != nil {
		url = "https://github.com/" + m[1]
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, gitPath(), "--git-dir="+w.gitDir, "-c", "credential.helper=", "-c", "core.askPass=", "ls-remote", "--heads", url)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=", "SSH_ASKPASS=")
	b, err := cmd.Output()
	if err != nil {
		return nil
	}
	var tips []string
	for _, l := range strings.Split(string(b), "\n") {
		if sha, _, ok := strings.Cut(l, "\t"); ok && regexp.MustCompile(`^[0-9a-f]{40,64}$`).MatchString(sha) {
			tips = append(tips, sha)
		}
	}
	if len(tips) == 0 {
		return nil
	}
	var known []string
	have, _ := w.out(strings.Join(tips, "\n")+"\n", "cat-file", "--batch-check")
	for _, l := range strings.Split(have, "\n") {
		if f := strings.Fields(l); len(f) >= 2 && f[1] == "commit" {
			known = append(known, f[0])
		}
	}
	return known
}

// pushMessage reads the commit message a session named, as it would be
// committed. Checked when it is staged and again when it is pushed.
func pushMessage(workspace, file string) ([]byte, error) {
	// Opened once, through a root: a link in the workspace may point at
	// any file of the user's, which would then be published, and one
	// checked by name could be swapped for such a link before it is read.
	root, e := os.OpenRoot(workspace)
	if e != nil {
		return nil, e
	}
	f, e := root.Open(file)
	root.Close()
	if e != nil {
		return nil, fmt.Errorf("the message file %s is missing, or not inside the workspace", file)
	}
	defer f.Close()
	fi, e := f.Stat()
	if e != nil || !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("the message file %s is not a plain file, or cannot be read", file)
	}
	text, e := io.ReadAll(io.LimitReader(f, pushMessageMost+1))
	switch {
	case e != nil:
		return nil, fmt.Errorf("the message file %s cannot be read", file)
	case len(bytes.TrimSpace(text)) == 0:
		return nil, fmt.Errorf("the message file %s is empty", file)
	case len(text) > pushMessageMost:
		return nil, fmt.Errorf("the message file %s is longer than %d KB, which no commit message needs: say what the commit does, not all that the commits it carries said", file, pushMessageMost>>10)
	}
	// Shown as text and committed as text: nothing in it that a terminal
	// would act on. A carriage return alone is such a thing: what follows
	// it is drawn over what stood before it.
	text = bytes.ReplaceAll(text, []byte("\r\n"), []byte("\n"))
	if control(string(text), "\n\t") {
		return nil, fmt.Errorf("the message file %s has control characters in it, which a commit message has no use for", file)
	}
	if err := attributionIn("the commit message "+file, string(text)); err != nil {
		return nil, err
	}
	return text, nil
}

// pushMessageMost is the longest commit message ws commits.
const pushMessageMost = 64 << 10
