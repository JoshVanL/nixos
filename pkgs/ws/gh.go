package main

import (
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// GitHub in the terminal: `ws gh` runs gh-dash, a dashboard on the user's own
// gh login, with sections for the inbox and each project and with keys that
// come back into ws. `ws view` and `ws diff` print one pull request.

// dashConfig is the gh-dash configuration: the inbox searches, a section per
// project, and keys that run ws on the selected pull request.
func dashConfig(ps map[string]project) string {
	var b strings.Builder
	section := func(title, filters string) {
		fmt.Fprintf(&b, "  - title: %q\n    filters: %q\n", title, filters)
	}
	b.WriteString("# Written by `ws gh` each time it runs; edits are lost.\nprSections:\n")
	// The same searches as the ws inbox (fetchGitHub); gh-dash adds is:pr.
	section("Review requested", "is:open user-review-requested:@me")
	section("My pull requests", "is:open author:@me")
	section("Reviewed by me", "is:open reviewed-by:@me -author:@me")
	for _, name := range slices.Sorted(maps.Keys(ps)) {
		// ponytail: a section is one search, and a search takes one head
		// branch, so a project shows the pull requests of the branch most of
		// its clones share. `ws project <name>` lists every one.
		if branch := ps[name].mainBranch(); branch != "" {
			section(name, "author:@me head:"+branch)
		}
	}
	b.WriteString(`issuesSections: []
defaults:
  view: prs
  preview:
    open: true
    width: 0.5
# ws runs it from the home directory; sections must not narrow to a repo.
smartFilteringAtLaunch: false
keybindings:
  prs:
    - key: O
      name: ws open (the Claude session for it)
      command: ws open {{.RepoName}}#{{.PrNumber}}
    - key: D
      name: ws done (hide until new activity)
      command: ws done {{.RepoName}}#{{.PrNumber}}
    - key: Z
      name: ws snooze (quiet for an hour)
      command: ws snooze {{.RepoName}}#{{.PrNumber}}
`)
	return b.String()
}

// mainBranch is the branch name most of a project's clones have.
func (p project) mainBranch() string {
	n := map[string]int{}
	for _, set := range p.branches {
		for br := range set {
			n[br]++
		}
	}
	best := ""
	for _, br := range slices.Sorted(maps.Keys(n)) {
		if n[br] > n[best] {
			best = br
		}
	}
	return best
}

// loggedIn checks that gh has the user's own login, which everything here
// acts with. It says what to do when it has not: the error gh itself gives
// comes after a screen of unrelated output.
func loggedIn() error {
	if os.Getenv("GH_TOKEN") != "" || exec.Command("gh", "auth", "token").Run() == nil {
		return nil
	}
	return fmt.Errorf("gh is not logged in to GitHub. Log in once with:\n\n  gh auth login\n")
}

// dash runs gh-dash on the configuration for the current projects.
func dash(root, home string) error {
	if err := loggedIn(); err != nil {
		return err
	}
	path := filepath.Join(runDir(), "gh-dash.yml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(path, []byte(dashConfig(loadProjects(root))), 0o600); err != nil {
		return err
	}
	cmd := exec.Command("gh-dash", "--config", path)
	cmd.Dir = home // not a clone, whose own .gh-dash.yml would win
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}

// prURL turns a name ws shows for a pull request into its URL.
func prURL(name string) (string, error) {
	m := prRE.FindStringSubmatch(name)
	if m == nil {
		return "", fmt.Errorf("%q is not a pull request (owner/repo#number, or its URL)", name)
	}
	return fmt.Sprintf("https://github.com/%s/%s/pull/%s", m[1], m[2], m[3]), nil
}

// gh runs gh on the terminal. gh pages long output itself.
func gh(args ...string) error {
	if err := loggedIn(); err != nil {
		return err
	}
	cmd := exec.Command("gh", args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}

// prNames completes pull requests: the inbox, then the user's own.
func prNames(given []string) []string {
	var names []string
	c, _ := loadGitHub()
	for _, it := range c.Items {
		names = append(names, it.PR+"\t"+it.Reason)
	}
	for _, m := range c.Mine {
		if m.State == "OPEN" && !slices.ContainsFunc(c.Items, func(it ghItem) bool { return it.PR == m.PR }) {
			names = append(names, m.PR+"\t"+m.Title)
		}
	}
	return slices.DeleteFunc(names, func(n string) bool {
		pr, _, _ := strings.Cut(n, "\t")
		return slices.Contains(given, pr)
	})
}
