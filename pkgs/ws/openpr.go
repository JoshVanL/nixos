package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// Opening a pull request is the user's, as a push is: a session cannot
// (its sandbox refuses gh pr create), and must not hand him the command
// to type. It names the pull request beside the push it belongs to
// (pr=<file>,into=<owner/repo>[,base=<branch>]), and ws push shows it and
// opens it after his yes, once the branch is on GitHub.

var repoName = regexp.MustCompile(`^[A-Za-z0-9][\w.-]*/[\w.-]+$`)

const (
	prFileMax   = 64 << 10
	prTitleMax  = 200
	prLabelsMax = 10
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

// prRead reads the pull request a session wrote: its first line is the
// title (a leading "# " dropped), the rest the description. A line
// "labels: <label>, <label>" right after the title names the labels the
// pull request gets once it is open (a change to backport: the
// repository's backport labels), and is no part of the description.
func prRead(workspace, file string) (title, body string, labels []string, err error) {
	// Opened once, by a handle that cannot leave the workspace: a file
	// checked by name could be swapped for a link before it is read.
	bad := fmt.Errorf("%s cannot be read, or is not a file inside the workspace", file)
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return "", "", nil, bad
	}
	f, err := root.Open(file)
	_ = root.Close()
	if err != nil {
		return "", "", nil, bad
	}
	defer func() { _ = f.Close() }()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		return "", "", nil, bad
	}
	b, err := io.ReadAll(io.LimitReader(f, prFileMax+1))
	if err != nil {
		return "", "", nil, bad
	}
	if len(b) > prFileMax {
		return "", "", nil, fmt.Errorf("%s is too long for a pull request's description", file)
	}
	if err := attributionIn("the pull request in "+file, string(b)); err != nil {
		return "", "", nil, err
	}
	first, rest, _ := strings.Cut(strings.TrimLeft(string(b), "\n"), "\n")
	title = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(first), "# "))
	body = strings.TrimSpace(rest)
	// Only the very next line: a description, which follows a blank
	// line, may itself begin with "Labels:".
	if line, after, _ := strings.Cut(rest, "\n"); labelsLine.MatchString(strings.TrimSpace(line)) {
		for _, l := range strings.Split(labelsLine.FindStringSubmatch(strings.TrimSpace(line))[1], ",") {
			if l = strings.TrimSpace(l); l != "" && !slices.Contains(labels, l) {
				labels = append(labels, l)
			}
		}
		body = strings.TrimSpace(after)
	}
	switch {
	case title == "" || strings.HasPrefix(title, "#"):
		return "", "", nil, fmt.Errorf("%s must start with the pull request's title, as \"# <title>\"", file)
	case len(title) > prTitleMax || control(title, ""):
		return "", "", nil, fmt.Errorf("the title in %s is too long, or has control characters", file)
	case len(labels) > prLabelsMax || slices.ContainsFunc(labels, func(l string) bool { return len(l) > 50 || control(l, "") }):
		return "", "", nil, fmt.Errorf("the labels in %s are too many or too long (at most %d, of 50 characters)", file, prLabelsMax)
	case body == "":
		return "", "", nil, fmt.Errorf("%s has a title and no description", file)
	}
	return title, body, labels, nil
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
	title, body, labels, err := prRead(workspace, p.PR)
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
		note := fmt.Sprintf("the pull request of %s %s is open already, %s", p.Clone, p.Branch, plain(have))
		more, how := p.updatePR(have, title, body, labels, ask, out)
		return note + more, how
	}
	// One of this branch that has merged, with the branch where it was
	// or under the same title: the work is in. No second pull request is
	// opened for it; the labels its file names are added to the merged one.
	if was, err := ghPull("pr", "list", "--repo", p.Into, "--head", p.Branch, "--state", "merged", "--limit", "20", "--json", "url,title,headRefOid,headRepositoryOwner,baseRefName",
		"--jq", fmt.Sprintf(`.[] | select((.headRepositoryOwner.login // "" | ascii_downcase) == %q) | [.url, .headRefOid, .baseRefName, .title] | @tsv`, strings.ToLower(owner))); err != nil {
		fmt.Fprintf(out, "%sNo pull request opened: GitHub could not be asked whether one of this branch has merged (%s)%s\n", red, one(plain(was), 200), reset)
		return "", prFailed
	} else {
		for _, l := range strings.Split(was, "\n") {
			f := strings.SplitN(l, "\t", 4)
			if len(f) != 4 || !strings.HasPrefix(f[0], "https://github.com/") || (p.Base != "" && f[2] != p.Base) {
				continue
			}
			// By the commit the branch is at: new commits on a branch
			// name used before are new work, under whatever title. By
			// title only where the commit is not known.
			if (p.at != "" && f[1] == p.at) || (p.at == "" && strings.EqualFold(strings.TrimSpace(f[3]), strings.TrimSpace(title))) {
				// With no base= it goes to the repository's main branch:
				// one merged into another branch is not it.
				if p.Base == "" {
					b, err := ghPull("repo", "view", p.Into, "--json", "defaultBranchRef", "--jq", ".defaultBranchRef.name")
					if err != nil || b == "" {
						fmt.Fprintf(out, "%sNo pull request opened: GitHub did not say which branch of %s is its main one (%s)%s\n", red, plain(p.Into), one(plain(b), 200), reset)
						return "", prFailed
					}
					if b != f[2] {
						continue
					}
				}
				fmt.Fprintf(out, "Its pull request has merged: %s\n%sNo new one is opened for work that is in. Its title and description stay; only labels it lacks are added.%s\n", plain(f[0]), dim, reset)
				note := fmt.Sprintf("the pull request of %s %s has merged, %s: no new one was opened, and its title and description were left", p.Clone, p.Branch, plain(f[0]))
				q := p
				q.labelsOnly = true
				more, how := q.updatePR(f[0], title, body, labels, ask, out)
				return note + more, how
			}
		}
	}
	into := p.Into
	if p.Base != "" {
		into += ", branch " + p.Base
	}
	fmt.Fprintf(out, "\n%sA pull request to open%s, from %s into %s%s%s:\n", bold, reset, plain(head), bold, plain(into), reset)
	fmt.Fprintf(out, "%s%s%s\n\n%s\n", bold, plain(title), reset, indent(plain(body)))
	if len(labels) > 0 {
		fmt.Fprintf(out, "\n%sLabels%s, added once it is open: %s\n", bold, reset, plain(strings.Join(labels, ", ")))
	}
	id := askID("openpr", p.Clone, p.Branch, p.Into, p.Base, head, title, body, strings.Join(labels, "\x00"))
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
	return fmt.Sprintf("the pull request of %s %s is open now, %s", p.Clone, p.Branch, plain(link)) + labelled(out, link, labels), prOpened
}

// How openPR ended.
const (
	prOpened = iota
	prAlready
	// Open already, and the user left its text or its labels as they
	// are, against what its session wrote.
	prKept
	prDeclined
	prFailed
)

// labelsLine is the line of a pull request's file that names its labels.
var labelsLine = regexp.MustCompile(`(?i)^labels\s*:\s*(.+)$`)

// prText is prRead without the labels.
func prText(workspace, file string) (title, body string, err error) {
	title, body, _, err = prRead(workspace, file)
	return title, body, err
}

// addLabels puts labels on a pull request, each by itself, so that one
// the repository does not have leaves the others. It says which were not
// added, and why.
func addLabels(link string, labels []string) (failed []string) {
	for _, l := range labels {
		if got, err := ghPull("pr", "edit", link, "--add-label", l); err != nil {
			failed = append(failed, fmt.Sprintf("%s (%s)", l, one(plain(got), 120)))
		}
	}
	return failed
}

// labelled adds a pull request's labels after it is open, says so, and
// gives what to tell the session about them.
func labelled(out io.Writer, link string, labels []string) string {
	if len(labels) == 0 {
		return ""
	}
	failed := addLabels(link, labels)
	if len(failed) == 0 {
		fmt.Fprintf(out, "%sLabelled: %s%s\n", green, plain(strings.Join(labels, ", ")), reset)
		return "; labelled " + plain(strings.Join(labels, ", "))
	}
	fmt.Fprintf(out, "%sNot labelled: %s%s\nAdd those on the pull request's page; the rest are on it.\n", red, strings.Join(failed, "; "), reset)
	return "; these labels could not be added, and the user was told: " + strings.Join(failed, "; ")
}

// updatePR brings a pull request that is open already in line with the
// file its session wrote: its title and description where they differ,
// and the labels it lacks, each on a yes of its own. It gives what to
// tell the session.
func (p pushSpec) updatePR(link, title, body string, labels []string, ask func(id, prompt string, cs ...choice) string, out io.Writer) (note string, how int) {
	how = prAlready
	got, err := ghPull("pr", "view", link, "--json", "title,body,labels")
	var is struct {
		Title  string `json:"title"`
		Body   string `json:"body"`
		Labels []struct {
			Name string `json:"name"`
		} `json:"labels"`
	}
	if err == nil {
		err = json.Unmarshal([]byte(got), &is)
	}
	if err != nil {
		// Not taken as in line with its file: that was not seen.
		fmt.Fprintf(out, "%sIt could not be read (%s), so it is not known whether its text and labels are as %s has them.%s\n", red, one(plain(got), 200), plain(p.PR), reset)
		return "; it could not be read, so its title, description and labels were not compared with " + plain(p.PR), prFailed
	}
	same := func(a, b string) bool {
		return strings.TrimSpace(strings.ReplaceAll(a, "\r\n", "\n")) == strings.TrimSpace(strings.ReplaceAll(b, "\r\n", "\n"))
	}
	// A no is the answer at the terminal. From the phone it is also what
	// a question not answered yet reads as, so keeping is an answer of
	// its own there (k), and a no leaves the question open (prKept).
	keep := choice{"k", "Keep it as it is"}
	if !p.labelsOnly && (!same(is.Title, title) || !same(is.Body, body)) {
		// Both are shown: what a yes writes, and what it writes over,
		// which someone may have edited on GitHub since.
		fmt.Fprintf(out, "\n%sIts title and description differ from %s.%s\n\n%sOn GitHub now:%s\n%s\n\n%s\n\n%sThey would become:%s\n%s%s%s\n\n%s\n", bold, plain(p.PR), reset, bold, reset, plain(is.Title), indent(plain(strings.ReplaceAll(is.Body, "\r\n", "\n"))), bold, reset, bold, plain(title), reset, indent(plain(body)))
		a := ask(askID("editpr", link, title, body, is.Title, is.Body), "Replace its title and description with this, in your name? [y]es  [n]o: ", choice{"y", "Replace the description"}, keep)
		switch {
		case a == "k":
			fmt.Fprintln(out, "Kept as it is.")
			note += "; the user keeps its title and description as they are on GitHub"
		case a != "y" && a != "yes":
			fmt.Fprintln(out, "Left as it is.")
			note += "; its title and description were not replaced"
			how = prKept
		default:
			if failed := editPR(link, title, body); failed != "" {
				fmt.Fprintf(out, "%sNot replaced: %s%s\n", red, failed, reset)
				note += "; its description could not be replaced (" + failed + ")"
				how = prFailed
			} else {
				fmt.Fprintf(out, "%sReplaced.%s\n", green, reset)
				note += "; its title and description are now as in " + plain(p.PR)
			}
		}
	}
	// The labels its file names that it lacks.
	var missing []string
	for _, l := range labels {
		if !slices.ContainsFunc(is.Labels, func(o struct {
			Name string `json:"name"`
		}) bool {
			return strings.EqualFold(strings.TrimSpace(o.Name), l)
		}) {
			missing = append(missing, l)
		}
	}
	if len(missing) > 0 {
		// Said before the question: from the phone only what is printed
		// is shown with it.
		fmt.Fprintf(out, "\n%sIt lacks labels its session names:%s %s\n", bold, reset, plain(strings.Join(missing, ", ")))
		a := ask(askID("labels", link, strings.Join(missing, "\x00")), "Add them, in your name? [y]es  [n]o: ", choice{"y", "Add the labels"}, choice{"k", "Do not add them"})
		switch {
		case a == "y" || a == "yes":
			note += labelled(out, link, missing)
		case a == "k":
			fmt.Fprintln(out, "Not labelled.")
			note += "; the user does not want the labels " + plain(strings.Join(missing, ", ")) + " added"
		default:
			fmt.Fprintln(out, "Not labelled.")
			note += "; the labels " + plain(strings.Join(missing, ", ")) + " were not added"
			if how == prAlready {
				how = prKept
			}
		}
	}
	return note, how
}

// editPR replaces a pull request's title and description; "" when done.
func editPR(link, title, body string) string {
	tmp, err := os.CreateTemp("", "ws-pr-*.md")
	if err != nil {
		return err.Error()
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	_, err = tmp.WriteString(body + "\n")
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err.Error()
	}
	if got, err := ghPull("pr", "edit", link, "--title", title, "--body-file", tmp.Name()); err != nil {
		return one(plain(got), 200)
	}
	return ""
}
