package main

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

// Sessions never commit or push: the work they leave is the user's to send.
// Typing the two git commands for every one of them is most of what working
// through the list costs, so `ws push` does it, after showing what will go
// and being told yes.
//
// This runs on the host with the user's credentials, on a clone that is a
// session's: its files, its .git/config and its hooks are whatever the
// session wrote. Two rules follow, and everything here keeps them:
//
//   - The session says what to push as data (a pushSpec in its status),
//     never as a command, and every part is checked.
//   - Git never runs on the host with the clone's own configuration, which
//     can name programs to run. The commit is made and pushed from a
//     repository of ws's own, made for the occasion, that borrows the
//     clone's objects and working files and nothing else of it. What is read
//     from the clone itself (its HEAD, its remote's address) is read in the
//     jail (backup_git.go).
//
// And the user is shown what their y will do: the address pushed to, the
// commits, the diff, the message, as the very bytes that are then used.

// pushSpec is one clone's work to commit and push.
type pushSpec struct {
	Clone   string `json:"clone"`             // the directory in the workspace
	Remote  string `json:"remote"`            // one of the clone's own remotes
	Branch  string `json:"branch"`            // the branch on that remote
	Message string `json:"message,omitempty"` // a file in the workspace holding the commit message
}

const pushForm = "--push clone=<directory>,remote=<remote>,branch=<branch>[,message=<file>]"

// validate checks the fields as written, before anything on disk is looked
// at: each must be a plain name, with nothing in it that git or a path
// could read as more than that.
func (p pushSpec) validate() error {
	for name, v := range map[string]string{"clone": p.Clone, "remote": p.Remote, "branch": p.Branch, "message": p.Message} {
		if strings.ContainsAny(v, ",=\x00\n\r \t") || strings.HasPrefix(v, "-") {
			return fmt.Errorf("--push: %s %q must be a plain name (no spaces, commas, = or leading -)", name, v)
		}
	}
	switch {
	case p.Clone == "" || p.Remote == "" || p.Branch == "":
		return fmt.Errorf("--push needs clone, remote and branch: %s", pushForm)
	case p.Clone == "." || p.Clone == ".." || strings.ContainsAny(p.Clone, "/\\"):
		return fmt.Errorf("--push: clone %q must be the name of a directory at the top of the workspace", p.Clone)
	case strings.ContainsAny(p.Remote, ":/\\"):
		return fmt.Errorf("--push: remote %q must be the name of a remote (as git remote lists it), not an address", p.Remote)
	case strings.ContainsAny(p.Branch, ":\\~^?*["):
		return fmt.Errorf("--push: %q is not a branch name", p.Branch)
	case p.Message != "" && !filepath.IsLocal(p.Message):
		return fmt.Errorf("--push: message %q must be a file inside the workspace", p.Message)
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
var pushURL = regexp.MustCompile(`^(?:https://github\.com/|git@github\.com:|ssh://git@github\.com/)[\w.-]+/[\w.-]+?(?:\.git)?/?$`)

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

// pushWork is a pushSpec checked against what is on disk, with what there
// is to send and the repository of ws's own to send it from.
type pushWork struct {
	pushSpec
	Dir       string   // the clone
	URL       string   // where the remote is: what is pushed to
	Text      []byte   // the commit message, read once
	Changed   []string // tracked files with uncommitted changes
	Untracked []string
	Ahead     []string // commits the remote branch lacks, newest first, a line each
	NewBranch bool     // the remote has no such branch yet (or could not be asked)
	gitDir    string   // ws's own repository
	was       string   // the commit the clone is at
}

// git is a git command in ws's own repository, on the clone's working
// files. Its configuration is the user's and ws's, never the clone's;
// hooks and whatever else could run a program are off besides.
func (w pushWork) git(args ...string) *exec.Cmd {
	base := []string{
		"--git-dir=" + w.gitDir, "--work-tree=" + w.Dir,
		"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "submodule.recurse=false",
		"-c", "protocol.ext.allow=never", "-c", "protocol.file.allow=user", "-c", "core.pager=cat",
	}
	cmd := exec.Command(gitPath(), append(base, args...)...)
	cmd.Dir = w.Dir
	return cmd
}

// pushRan records the git commands run to commit and push, for the tests
// to read.
var pushRan [][]string

// check validates a pushSpec against its workspace, makes the repository
// to work from, and reads what there is to commit and push. Every refusal
// is here, before anything is asked. The caller removes the repository
// (cleanup).
func (p pushSpec) check(workspace string) (w pushWork, err error) {
	if err := p.validate(); err != nil {
		return w, err
	}
	w = pushWork{pushSpec: p, Dir: filepath.Join(workspace, p.Clone)}
	if fi, err := os.Lstat(w.Dir); err != nil || !fi.IsDir() || !exists(w.Dir, ".git") {
		return w, fmt.Errorf("%s is not a repository at the top of the workspace", p.Clone)
	}
	// From the clone itself, read in the jail: where its objects are, the
	// commit it is at, and the address of the remote.
	common, err := gitIn(w.Dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return w, fmt.Errorf("%s: not a git repository ws can read: %w", p.Clone, err)
	}
	objects := filepath.Join(strings.TrimSpace(string(common)), "objects")
	if !under(objects, workspace) {
		return w, fmt.Errorf("%s keeps its repository outside the workspace (%s)", p.Clone, objects)
	}
	head, err := gitIn(w.Dir, "rev-parse", "-q", "--verify", "HEAD^{commit}")
	if err != nil {
		return w, fmt.Errorf("%s has no commit yet", p.Clone)
	}
	sha := strings.TrimSpace(string(head))
	w.was = sha
	url, _ := gitIn(w.Dir, "config", "--get", "remote."+p.Remote+".pushurl")
	if len(bytes.TrimSpace(url)) == 0 {
		if url, err = gitIn(w.Dir, "config", "--get", "remote."+p.Remote+".url"); err != nil {
			return w, fmt.Errorf("%s has no remote named %q", p.Clone, p.Remote)
		}
	}
	w.URL = strings.TrimSpace(string(url))
	if !pushURL.MatchString(w.URL) {
		return w, fmt.Errorf("%s: remote %q is at %q, which is not a repository on GitHub: ws does not push there", p.Clone, p.Remote, w.URL)
	}
	if err := exec.Command(gitPath(), "check-ref-format", "--branch", p.Branch).Run(); err != nil {
		return w, fmt.Errorf("%q is not a valid branch name", p.Branch)
	}
	if p.Message != "" {
		path := filepath.Join(workspace, p.Message)
		// With every link followed: a link in the workspace may point at
		// any file of the user's, which would then be published.
		if fi, err := os.Stat(path); err != nil || !fi.Mode().IsRegular() || !under(path, workspace) {
			return w, fmt.Errorf("the message file %s is missing, not a plain file, or not inside the workspace", p.Message)
		}
		if w.Text, err = os.ReadFile(path); err != nil || len(bytes.TrimSpace(w.Text)) == 0 || len(w.Text) > 64<<10 {
			return w, fmt.Errorf("the message file %s is empty, too long or cannot be read", p.Message)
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
	for _, args := range [][]string{{"update-ref", "refs/heads/ws-push", sha}, {"symbolic-ref", "HEAD", "refs/heads/ws-push"}, {"read-tree", "HEAD"}} {
		if out, e := w.git(args...).CombinedOutput(); e != nil {
			return w, fmt.Errorf("%s: git %s: %s", p.Clone, args[0], strings.TrimSpace(string(out)))
		}
	}
	status, e := w.git("status", "--porcelain=v1", "-z", "--untracked-files=all", "--ignore-submodules=all").Output()
	if e != nil {
		return w, fmt.Errorf("%s: git status: %w", p.Clone, e)
	}
	entries := strings.Split(string(status), "\x00")
	for i := 0; i < len(entries); i++ {
		entry := entries[i]
		switch {
		case len(entry) < 4:
		case strings.HasPrefix(entry, "??"):
			w.Untracked = append(w.Untracked, entry[3:])
		default:
			w.Changed = append(w.Changed, entry[3:])
			if entry[0] == 'R' || entry[0] == 'C' {
				i++ // the name it had before follows as an entry of its own
			}
		}
	}
	if len(w.Changed) > 0 && w.Text == nil {
		return w, fmt.Errorf("%s has uncommitted changes and the session named no commit message file (message=<file>)", p.Clone)
	}
	// What the remote branch has: asked of the remote itself, not of what
	// the clone remembers of it.
	if w.git("fetch", "-q", "--no-tags", w.URL, "refs/heads/"+p.Branch).Run() != nil {
		w.NewBranch = true
		out, _ := w.git("log", "--oneline", "-n", "10", "HEAD").Output()
		w.Ahead = nonEmptyLines(out)
		return w, nil
	}
	if w.git("merge-base", "--is-ancestor", "FETCH_HEAD", "HEAD").Run() != nil {
		return w, fmt.Errorf("%s: %s %s has commits this clone does not build on (it was rebased, or the branch moved on). ws never forces a push: merge the remote branch in, or push by hand from a shell there", p.Clone, p.Remote, p.Branch)
	}
	out, _ := w.git("log", "--oneline", "-n", "30", "FETCH_HEAD..HEAD").Output()
	w.Ahead = nonEmptyLines(out)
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

// send commits what is uncommitted (with the new files too when asked) and
// pushes the branch. It returns the commit pushed.
func (w pushWork) send(addUntracked bool, out io.Writer) (sha string, err error) {
	run := func(stdin []byte, args ...string) error {
		cmd := w.git(args...)
		pushRan = append(pushRan, cmd.Args)
		fmt.Fprintf(out, "%s$ git %s%s\n", dim, strings.Join(args, " "), reset)
		cmd.Stdout, cmd.Stderr = out, out
		if stdin != nil {
			cmd.Stdin = bytes.NewReader(stdin)
		} else {
			cmd.Stdin = os.Stdin // for a passphrase or a key's touch
		}
		return cmd.Run()
	}
	if len(w.Changed) > 0 || (addUntracked && len(w.Untracked) > 0) {
		stage := "-u" // what is tracked
		if addUntracked {
			stage = "-A"
		}
		if err := run(nil, "add", stage, "--ignore-errors", "."); err != nil {
			return "", fmt.Errorf("git add: %w", err)
		}
		// The message that was shown, as bytes: not read again from a file
		// that may have changed since.
		if err := run(w.Text, "commit", "-q", "-s", "--no-verify", "-F", "-"); err != nil {
			return "", fmt.Errorf("git commit: %w", err)
		}
	}
	if err := run(nil, "push", "--no-verify", w.URL, "HEAD:refs/heads/"+w.Branch); err != nil {
		return "", fmt.Errorf("git push: %w", err)
	}
	head, _ := w.git("rev-parse", "HEAD").Output()
	return strings.TrimSpace(string(head)), nil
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
	if now, err := gitIn(w.Dir, "rev-parse", "HEAD"); err != nil || strings.TrimSpace(string(now)) != w.was {
		return false
	}
	if _, err := gitWrite(w.Dir, []string{w.gitDir}, "fetch", "-q", bundle, "refs/heads/ws-push"); err != nil {
		return false
	}
	// Mixed: the branch and index move to the commit, the files stay.
	_, err := gitWrite(w.Dir, nil, "reset", "-q", sha)
	return err == nil
}

// pushWorkspace walks the user through a workspace's pushes: shows each,
// asks, and commits and pushes on yes. It returns what was pushed, for
// telling the session, and an error when one could not be.
func pushWorkspace(workspace string, specs []pushSpec, in io.Reader, out io.Writer) (pushed []string, err error) {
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
		fmt.Fprintf(out, "\n%s[%d/%d] %s%s -> %s %s\n", bold, i+1, len(specs), spec.Clone, reset, spec.Remote, spec.Branch)
		w, err := spec.check(workspace)
		if err != nil {
			fmt.Fprintf(out, "%sNot pushed: %s%s\n", red, err, reset)
			failed++
			continue
		}
		done := func() bool {
			defer w.cleanup()
			commits := len(w.Changed) > 0
			if !commits && len(w.Ahead) == 0 && len(w.Untracked) == 0 {
				fmt.Fprintln(out, "Nothing to push: it has no changes, and the remote branch has every commit.")
				return true
			}
			fmt.Fprintf(out, "To: %s%s%s, branch %s", bold, w.URL, reset, w.Branch)
			if w.NewBranch {
				fmt.Fprint(out, " (new there, or the remote could not be asked)")
			}
			fmt.Fprintln(out)
			if len(w.Ahead) > 0 {
				what := fmt.Sprintf("Commits the remote lacks (%d)", len(w.Ahead))
				if w.NewBranch {
					what = "Its newest commits"
				}
				fmt.Fprintf(out, "%s:\n%s\n", what, indent(strings.Join(w.Ahead, "\n")))
			}
			if commits {
				stat, _ := w.git("diff", "HEAD", "--stat", "--no-ext-diff", "--no-textconv", "--ignore-submodules=all").Output()
				fmt.Fprintf(out, "Uncommitted, to be committed (%d files):\n%s\n", len(w.Changed), indent(strings.TrimRight(string(stat), "\n")))
			}
			if len(w.Untracked) > 0 {
				fmt.Fprintf(out, "%sNew files, left out unless you choose [a] (%d):%s\n%s\n", yellow, len(w.Untracked), reset, indent(strings.Join(w.Untracked, "\n")))
			}
			// Shown whenever a commit may be made, also one of only new files.
			if w.Text != nil && (commits || len(w.Untracked) > 0) {
				fmt.Fprintf(out, "The commit message (%s), to which your sign-off is added:\n%s\n", w.Message, indent(strings.TrimRight(string(w.Text), "\n")))
			}
			withNew := len(w.Untracked) > 0 && w.Text != nil
			plain := commits || len(w.Ahead) > 0 // y alone has something to send
			var options []string
			if plain {
				options = append(options, "[y]es")
			}
			if withNew {
				options = append(options, "[a] yes, with the new files")
			}
			if !plain && !withNew {
				fmt.Fprintln(out, "Nothing to push but new files, and the session named no commit message for them.")
				failed++
				return true
			}
			options = append(options, "[d]iff", "[n]o", "[q]uit")
			for {
				switch a := ask(fmt.Sprintf("Commit and push %s? %s: ", spec.Clone, strings.Join(options, "  "))); {
				case (a == "y" || a == "yes") && plain, a == "a" && withNew:
					sha, err := w.send(a == "a", out)
					if err != nil {
						fmt.Fprintf(out, "%sFailed: %s. Nothing after it was run.%s\n", red, err, reset)
						failed++
						return true
					}
					fmt.Fprintf(out, "%sPushed.%s\n", green, reset)
					note := fmt.Sprintf("%s to %s %s, as commit %s", spec.Clone, spec.Remote, spec.Branch, short(sha, 12))
					if !w.lineUp(sha) {
						// The session is told how, in what it is sent.
						note += " (its clone could not be given that commit: there, run `git fetch " + spec.Remote + " " + spec.Branch + "` and `git reset FETCH_HEAD`, which keeps the files)"
					}
					pushed = append(pushed, note)
					return true
				case a == "d" || a == "diff":
					// The new files too, as they would be committed; the
					// index is ws's own and is put back.
					if withNew {
						_ = w.git("add", "-A", "--intent-to-add", ".").Run()
					}
					d := w.git("diff", "HEAD", "--no-ext-diff", "--no-textconv", "--ignore-submodules=all")
					d.Stdout, d.Stderr = out, out
					_ = d.Run()
					_ = w.git("read-tree", "HEAD").Run()
				case a == "n" || a == "no" || a == "":
					fmt.Fprintln(out, "Skipped.")
					return true
				case a == "q" || a == "quit":
					return false
				}
			}
		}()
		if !done {
			return pushed, nil
		}
	}
	return pushed, nil
}
