package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

// Opening a pull request is the user's, as a push is: a session cannot
// (its sandbox refuses gh pr create), and must not hand him the command
// to type. It names the pull request beside the push it belongs to
// (pr=<file>,into=<owner/repo>[,base=<branch>]), and ws push shows it and
// opens it after his yes, once the branch is on GitHub.

var repoName = regexp.MustCompile(`^[A-Za-z0-9][\w.-]*/[\w.-]+$`)

const (
	prFileMax  = 64 << 10
	prTitleMax = 200
)

// checkPR checks the parts of a push that name a pull request to open, as
// written.
func (p pushSpec) checkPR() error {
	switch {
	case p.PR == "" && p.Into == "" && p.Base == "":
		return nil
	case p.PR == "" || p.Into == "":
		return fmt.Errorf("--push: a pull request to open needs both pr=<file with its title and description> and into=<owner/repo>")
	case !filepath.IsLocal(p.PR):
		return fmt.Errorf("--push: pr %q must be a file inside the workspace", p.PR)
	case !repoName.MatchString(p.Into):
		return fmt.Errorf("--push: into %q must be the repository the pull request goes to, as owner/repo", p.Into)
	case strings.ContainsAny(p.Base, ":\\~^?*["):
		return fmt.Errorf("--push: base %q is not a branch name", p.Base)
	}
	return nil
}

// prText reads the pull request a session wrote: its first line is the
// title (a leading "# " dropped), the rest the description.
func prText(workspace, file string) (title, body string, err error) {
	// Opened once, by a handle that cannot leave the workspace: a file
	// checked by name could be swapped for a link before it is read.
	bad := fmt.Errorf("%s cannot be read, or is not a file inside the workspace", file)
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return "", "", bad
	}
	f, err := root.Open(file)
	_ = root.Close()
	if err != nil {
		return "", "", bad
	}
	defer func() { _ = f.Close() }()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		return "", "", bad
	}
	b, err := io.ReadAll(io.LimitReader(f, prFileMax+1))
	if err != nil {
		return "", "", bad
	}
	if len(b) > prFileMax {
		return "", "", fmt.Errorf("%s is too long for a pull request's description", file)
	}
	first, rest, _ := strings.Cut(strings.TrimLeft(string(b), "\n"), "\n")
	title = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(first), "# "))
	body = strings.TrimSpace(rest)
	switch {
	case title == "" || strings.HasPrefix(title, "#"):
		return "", "", fmt.Errorf("%s must start with the pull request's title, as \"# <title>\"", file)
	case len(title) > prTitleMax || control(title, ""):
		return "", "", fmt.Errorf("the title in %s is too long, or has control characters", file)
	case body == "":
		return "", "", fmt.Errorf("%s has a title and no description", file)
	}
	return title, body, nil
}

// ghPull runs gh for a pull request. A variable so that tests open none.
var ghPull = func(args ...string) (string, error) {
	out, err := exec.Command("gh", args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// prHead is the branch as GitHub names it for a pull request into
// another repository: owner:branch, or the branch alone within one.
func prHead(url, branch, into string) (owner, head string) {
	repo, _, _ := strings.Cut(pushHead(url, branch), ":")
	owner, _, _ = strings.Cut(repo, "/")
	if strings.EqualFold(repo, into) {
		return owner, branch
	}
	return owner, owner + ":" + branch
}

// openPR shows the pull request a push names and opens it after the
// user's yes. It says what to tell the session, and whether it is left
// undone: one that is open already is not opened again, and its link told.
func (p pushSpec) openPR(workspace, url string, ask func(id, prompt string, cs ...choice) string, out io.Writer) (note string, how int) {
	title, body, err := prText(workspace, p.PR)
	if err != nil {
		fmt.Fprintf(out, "%sNo pull request opened: %s%s\n", red, plain(err.Error()), reset)
		return "", prFailed
	}
	owner, head := prHead(url, p.Branch, p.Into)
	// One open for this branch already: nothing to open.
	have, err := ghPull("pr", "list", "--repo", p.Into, "--head", p.Branch, "--state", "open", "--json", "url,headRepositoryOwner",
		"--jq", fmt.Sprintf(`[.[] | select((.headRepositoryOwner.login // "" | ascii_downcase) == %q) | .url] | first // ""`, strings.ToLower(owner)))
	if err != nil {
		fmt.Fprintf(out, "%sNo pull request opened: GitHub could not be asked whether one is open already (%s)%s\n", red, one(plain(have), 200), reset)
		return "", prFailed
	}
	if have != "" {
		fmt.Fprintf(out, "Its pull request is open already: %s\n", plain(have))
		return fmt.Sprintf("the pull request of %s %s is open already, %s", p.Clone, p.Branch, plain(have)), prAlready
	}
	into := p.Into
	if p.Base != "" {
		into += ", branch " + p.Base
	}
	fmt.Fprintf(out, "\n%sA pull request to open%s, from %s into %s%s%s:\n", bold, reset, plain(head), bold, plain(into), reset)
	fmt.Fprintf(out, "%s%s%s\n\n%s\n", bold, plain(title), reset, indent(plain(body)))
	id := askID("openpr", p.Clone, p.Branch, p.Into, p.Base, head, title, body)
	a := ask(id, fmt.Sprintf("Open this pull request on %s, in your name? [y]es  [n]o: ", plain(p.Into)), choice{"y", "Open the pull request"})
	if a != "y" && a != "yes" {
		fmt.Fprintln(out, "Not opened.")
		return "", prDeclined
	}
	tmp, err := os.CreateTemp("", "ws-pr-*.md")
	if err != nil {
		fmt.Fprintf(out, "%sNo pull request opened: %s%s\n", red, err, reset)
		return "", prFailed
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	_, err = tmp.WriteString(body + "\n")
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		fmt.Fprintf(out, "%sNo pull request opened: %s%s\n", red, err, reset)
		return "", prFailed
	}
	args := []string{"pr", "create", "--repo", p.Into, "--head", head, "--title", title, "--body-file", tmp.Name()}
	if p.Base != "" {
		args = append(args, "--base", p.Base)
	}
	got, err := ghPull(args...)
	if err != nil {
		fmt.Fprintf(out, "%sThe pull request could not be opened: %s%s\n", red, one(plain(got), 300), reset)
		return "", prFailed
	}
	// gh prints the new pull request's address last.
	link := got
	if i := strings.LastIndexAny(got, " \n"); i >= 0 {
		link = got[i+1:]
	}
	fmt.Fprintf(out, "%sOpened: %s%s\n", green, plain(link), reset)
	return fmt.Sprintf("the pull request of %s %s is open now, %s", p.Clone, p.Branch, plain(link)), prOpened
}

// How openPR ended.
const (
	prOpened = iota
	prAlready
	prDeclined
	prFailed
)
