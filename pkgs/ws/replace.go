package main

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// ws pushes only what adds to a branch, with one exception. A backport
// that could not be cherry-picked cleanly is opened by a bot with an
// empty placeholder commit, on a branch of the repository itself, and its
// description has the placeholder replaced by the resolved cherry-pick.
// The placeholder cannot stay: it has no sign-off, and the pull request
// fails its checks while it is there. So such a branch may be replaced,
// when nothing of substance leaves it: every commit that goes is empty,
// or a commit that is pushed makes the very same change (from the same
// files to the same files). The user is shown it as a
// forced push, and the remote takes it only over the commit shown.

// backportBranch is how a bot names the branch of a backport.
var backportBranch = regexp.MustCompile(`^backport-\d{1,9}-to-[A-Za-z0-9][\w.-]*(?:/[\w.-]+)*$`)

// errNotBackport says a branch is not one ws ever replaces.
var errNotBackport = errors.New("not a backport branch")

// replaceMost is how many commits may leave a branch that is replaced.
const replaceMost = 20

// replaceable reports whether the clone's commit may replace the remote
// branch's tip, which it does not build on, and names the commits that
// leave the branch then. read is where the tip can be fetched from.
func (w pushWork) replaceable(tip, read string, theirs []string) (lost []string, err error) {
	if !backportBranch.MatchString(w.Branch) {
		return nil, errNotBackport
	}
	if w.git("cat-file", "-e", tip+"^{commit}").Run() != nil {
		// Into ws's own repository, never the clone.
		if w.git("fetch", "-q", "--no-tags", read, "refs/heads/"+w.Branch).Run() != nil || w.git("cat-file", "-e", tip+"^{commit}").Run() != nil {
			return nil, fmt.Errorf("what the branch has there (%s) could not be fetched to compare with", short(tip, 10))
		}
	}
	base, e := w.out("", "merge-base", tip, "HEAD")
	if e != nil || base == "" {
		return nil, fmt.Errorf("the clone's commit shares no history with the branch")
	}
	// A commit of its own: one that no branch of the remote has. The
	// release branch alone, moved on since, is nothing to put there.
	own := []string{"rev-list", "--count", "HEAD", "--not", tip}
	for _, t := range theirs {
		own = append(own, t)
	}
	if n, e := w.out("", append(own, "--")...); e != nil || n == "0" || n == "" {
		return nil, fmt.Errorf("the clone has no commit of its own to put in its place")
	}
	going, e := w.out("", "rev-list", "--parents", base+".."+tip, "--")
	if e != nil || going == "" {
		return nil, fmt.Errorf("the commits that would leave the branch could not be listed")
	}
	lines := strings.Split(going, "\n")
	if len(lines) > replaceMost {
		return nil, fmt.Errorf("%d commits would leave the branch, more than a backport's placeholder and its first tries", len(lines))
	}
	// The changes the clone's commits make, each as the files it starts
	// from and the files it ends with. Compared whole: what git takes for
	// the same change elsewhere (git cherry) overlooks white space.
	tree := func(rev string) string {
		t, e := w.out("", "rev-parse", "--verify", "-q", rev+"^{tree}")
		if e != nil {
			return ""
		}
		return t
	}
	carried := map[string]bool{}
	mine, e := w.out("", "rev-list", "--parents", "--max-count=200", base+"..HEAD", "--")
	if e != nil {
		return nil, fmt.Errorf("the clone's commits could not be listed")
	}
	for _, l := range strings.Split(mine, "\n") {
		if f := strings.Fields(l); len(f) == 2 {
			if from, to := tree(f[1]), tree(f[0]); from != "" && to != "" && from != to {
				carried[from+">"+to] = true
			}
		}
	}
	for _, l := range lines {
		f := strings.Fields(l)
		name, e := w.out("", "log", "-1", "--format=%h %s", f[0], "--")
		if e != nil || name == "" {
			return nil, fmt.Errorf("%s could not be read", short(f[0], 10))
		}
		if len(f) != 2 {
			return nil, fmt.Errorf("%s is a merge, or has no parent", one(name, 80))
		}
		to, from := tree(f[0]), tree(f[1])
		if to == "" || from == "" {
			return nil, fmt.Errorf("%s could not be read", one(name, 80))
		}
		if to != from && !carried[from+">"+to] {
			return nil, fmt.Errorf("%s makes a change that no commit of the clone makes the same: merge the remote branch in, or push by hand from a shell there", one(name, 80))
		}
		lost = append(lost, name)
	}
	return lost, nil
}
