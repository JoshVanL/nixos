package main

import (
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// A project is a workspace with a PROJECT.md: work that lasts weeks and lands
// in waves of pull requests. The workspace's Claude session keeps the file
// current; ws only reads it. Line 1 is the goal, and each checkbox line is a
// wave, with the pull requests it names:
//
//	# Retention policies for workflow history
//
//	## Waves
//	- [x] 1. Core API: dapr/dapr#9123, dapr/dapr#9130
//	- [ ] 2. SDK support: dapr/go-sdk#701
//	- [ ] 3. Docs

type wave struct {
	Text string
	Done bool
	PRs  []string // owner/repo#number
}

type project struct {
	Name, Goal string
	Waves      []wave
	branches   map[string]map[string]bool // clone directory (the repo name) to its local branches
	moved      time.Time                  // when the workspace or one of its branches last changed
}

// prRefRE finds pull request references inside a line.
var prRefRE = regexp.MustCompile(`(?:https://github\.com/)?([\w.-]+)/([\w.-]+)(?:#|/pull/)(\d+)`)

func parseProject(name, s string) project {
	p := project{Name: name}
	for _, line := range strings.Split(s, "\n") {
		t := strings.TrimSpace(line)
		if p.Goal == "" {
			p.Goal = strings.TrimSpace(strings.TrimLeft(t, "# "))
			continue
		}
		if len(t) < 6 || (t[0] != '-' && t[0] != '*') || t[1] != ' ' || t[2] != '[' || t[4] != ']' {
			continue
		}
		w := wave{Done: t[3] == 'x' || t[3] == 'X'}
		rest := t[5:]
		for _, m := range prRefRE.FindAllStringSubmatch(rest, -1) {
			w.PRs = append(w.PRs, fmt.Sprintf("%s/%s#%s", m[1], m[2], m[3]))
		}
		// The wave's name is the text before its pull requests.
		text := prRefRE.ReplaceAllString(rest, "")
		if loc := prRefRE.FindStringIndex(rest); loc != nil && strings.TrimSpace(rest[:loc[0]]) != "" {
			text = rest[:loc[0]]
		}
		w.Text = strings.Trim(oneLine(text), " :,;-(")
		p.Waves = append(p.Waves, w)
	}
	return p
}

// loadProjects reads every project under root, by workspace name.
func loadProjects(root string) map[string]project {
	ps := map[string]project{}
	files, _ := filepath.Glob(filepath.Join(root, "*", "PROJECT.md"))
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		dir := filepath.Dir(f)
		p := parseProject(filepath.Base(dir), string(b))
		p.branches, p.moved = localBranches(dir)
		if t := lastTouched(dir); t.After(p.moved) {
			p.moved = t
		}
		ps[p.Name] = p
	}
	return ps
}

// localBranches lists the local branches of each repo clone in a workspace,
// by clone directory, which cdgo names after the repo, leaving out main and
// master. Local branches outlive a merge, so merged pull requests still
// match. It also returns when a branch last moved. The refs are read
// directly: the watcher calls this every few seconds.
func localBranches(dir string) (map[string]map[string]bool, time.Time) {
	out := map[string]map[string]bool{}
	var moved time.Time
	gits, _ := filepath.Glob(filepath.Join(dir, "*", ".git"))
	for _, g := range gits {
		set := map[string]bool{}
		heads := filepath.Join(g, "refs", "heads")
		_ = filepath.WalkDir(heads, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			if fi, err := d.Info(); err == nil && fi.ModTime().After(moved) {
				moved = fi.ModTime()
			}
			rel, _ := filepath.Rel(heads, p)
			set[filepath.ToSlash(rel)] = true
			return nil
		})
		if b, err := os.ReadFile(filepath.Join(g, "packed-refs")); err == nil {
			for _, l := range strings.Split(string(b), "\n") {
				if _, ref, ok := strings.Cut(l, " refs/heads/"); ok {
					set[strings.TrimSpace(ref)] = true
				}
			}
		}
		delete(set, "main")
		delete(set, "master")
		out[filepath.Base(filepath.Dir(g))] = set
	}
	return out, moved
}

// owns reports whether a pull request is part of the project: a wave names
// it, or its head branch is a local branch of the project's clone of its repo.
func (p project) owns(pr, headRef string) bool {
	for _, w := range p.Waves {
		if slices.Contains(w.PRs, pr) {
			return true
		}
	}
	m := prRE.FindStringSubmatch(pr)
	return m != nil && headRef != "" && p.branches[m[2]][headRef]
}

// projectOf returns the project a pull request belongs to, or "".
func projectOf(ps map[string]project, pr, headRef string) string {
	for _, name := range slices.Sorted(maps.Keys(ps)) {
		if ps[name].owns(pr, headRef) {
			return name
		}
	}
	return ""
}

type waveView struct {
	Text  string `json:"text"`
	Done  bool   `json:"done"`
	Pulls []myPR `json:"pulls"`
}

// projectView is a project with its pull requests, for the status page and
// for the project's row.
type projectView struct {
	Name    string     `json:"name"`
	Goal    string     `json:"goal"`
	State   string     `json:"state,omitempty"`
	Waited  string     `json:"waited,omitempty"`
	Next    string     `json:"next,omitempty"`
	Current int        `json:"current_wave"` // the first wave not ticked, from 1; 0 when all are
	Waves   []waveView `json:"waves"`
	Other   []myPR     `json:"not_in_a_wave,omitempty"`
	Open    int        `json:"open"`
	Merged  int        `json:"merged"`
	Moved   time.Time  `json:"last_activity"`
}

// view matches the user's pull requests to the project's waves. A pull
// request found by branch that no wave names goes in Other. One a wave names
// that the list lacks (too old, or someone else's) has only its reference.
func (p project) view(mine []myPR) projectView {
	v := projectView{Name: p.Name, Goal: p.Goal, Moved: p.moved, Waves: []waveView{}}
	byKey := map[string]myPR{}
	for _, m := range mine {
		byKey[m.PR] = m
	}
	counted := map[string]bool{}
	count := func(m myPR) {
		if counted[m.PR] {
			return
		}
		counted[m.PR] = true
		switch m.State {
		case "OPEN":
			v.Open++
		case "MERGED":
			v.Merged++
		}
		if m.UpdatedAt.After(v.Moved) {
			v.Moved = m.UpdatedAt
		}
	}
	for i, w := range p.Waves {
		wv := waveView{Text: w.Text, Done: w.Done, Pulls: []myPR{}}
		for _, k := range w.PRs {
			m, ok := byKey[k]
			if !ok {
				m = myPR{PR: k}
			}
			wv.Pulls = append(wv.Pulls, m)
			count(m)
		}
		if !w.Done && v.Current == 0 {
			v.Current = i + 1
		}
		v.Waves = append(v.Waves, wv)
	}
	for _, m := range mine {
		if !counted[m.PR] && p.owns(m.PR, m.HeadRef) {
			v.Other = append(v.Other, m)
			count(m)
		}
	}
	return v
}

func (v projectView) finished() bool {
	return len(v.Waves) > 0 && v.Current == 0 && v.Open == 0
}

// projectState is the state of a project's row when no session runs in it:
// finished, stalled, or "" for neither, with what it wants from the user.
func projectState(v projectView, now time.Time) (state, move string) {
	switch {
	case v.finished():
		return "finished", "All waves merged: ws done " + v.Name
	case now.Sub(v.Moved) <= projectStall:
		return "", ""
	case v.Open == 1:
		return "stalled", "Nothing moved; 1 pull request open"
	case v.Open > 1:
		return "stalled", fmt.Sprintf("Nothing moved; %d pull requests open", v.Open)
	case v.Current > 0:
		return "stalled", "Nothing running; next: " + v.Waves[v.Current-1].Text
	}
	return "stalled", "No waves planned in its PROJECT.md"
}

// wavePrefix starts a project row's move with where the project is.
func wavePrefix(r row) string {
	if r.Kind == "github" || r.WaveN == 0 {
		return ""
	}
	return fmt.Sprintf("[wave %d of %d] ", r.WaveN, r.WavesTotal)
}

// describe says where a pull request stands, e.g. "open, approved, CI failing".
func (m myPR) describe() string {
	switch m.State {
	case "":
		return ""
	case "MERGED":
		return "merged " + m.MergedAt.Local().Format("02/01/2006")
	case "CLOSED":
		return "closed"
	}
	parts := []string{"open"}
	if m.Draft {
		parts[0] = "draft"
	}
	switch m.Review {
	case "APPROVED":
		parts = append(parts, "approved")
	case "CHANGES_REQUESTED":
		parts = append(parts, "changes requested")
	}
	switch m.Checks {
	case "FAILURE", "ERROR":
		parts = append(parts, "CI failing")
	case "PENDING", "EXPECTED":
		parts = append(parts, "CI running")
	}
	return strings.Join(parts, ", ")
}

// newProject makes a workspace a project, writing its PROJECT.md.
func newProject(root, name, goal string) error {
	name = parkKey(root, name)
	if filepath.IsAbs(name) || strings.Contains(name, "/") || !exists(root, name) {
		return fmt.Errorf("no workspace named %q", name)
	}
	path := filepath.Join(root, name, "PROJECT.md")
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if os.IsExist(err) {
		return fmt.Errorf("%s already exists", path)
	} else if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(f, "# %s\n\n## Waves\n", oneLine(goal)); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "wrote %s\nHave its session plan the waves (a session started before this rule existed needs the format):\n"+
		"  ws send %s 'Plan this project in PROJECT.md: under \"## Waves\", one \"- [ ] N. name: owner/repo#123\" line per wave of pull requests, in order. Add each pull request to its wave when you open it, tick the wave when all of them have merged, and keep the file current.'\n", path, name)
	return nil
}

// showProjects prints every project in a line each, or one project's page.
func showProjects(w world, name string, asJSON bool, out io.Writer, s screen) error {
	ps := loadProjects(w.root)
	names := slices.Sorted(maps.Keys(ps))
	if name != "" {
		if _, ok := ps[name]; !ok {
			return fmt.Errorf("no project named %q; a project is a workspace with a PROJECT.md (ws project new)", name)
		}
		names = []string{name}
	}
	c, _ := loadGitHub()
	rs, err := w.collectFast(s.now)
	if err != nil {
		return err
	}
	var views []projectView
	for _, n := range names {
		v := ps[n].view(c.Mine)
		for _, r := range rs {
			if r.Project == n && r.Kind != "github" {
				if name != "" {
					w.fillMove(&r)
				}
				v.State, v.Waited, v.Next = r.State, ago(s.now.Sub(r.Since)), r.Move
				break
			}
		}
		views = append(views, v)
	}

	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if name != "" {
			return enc.Encode(views[0])
		}
		if views == nil {
			views = []projectView{}
		}
		return enc.Encode(views)
	}
	if name != "" {
		printProject(out, views[0], s)
		return nil
	}
	if len(views) == 0 {
		fmt.Fprintln(out, "No projects yet. Make a workspace one: ws project new <workspace> <goal>")
		return nil
	}
	var lines [][]string
	widths := make([]int, 4)
	for _, v := range views {
		where := "no waves planned"
		switch {
		case v.Current > 0:
			where = fmt.Sprintf("wave %d of %d", v.Current, len(v.Waves))
		case len(v.Waves) > 0:
			where = fmt.Sprintf("all %d waves done", len(v.Waves))
		}
		l := []string{v.Name, where, fmt.Sprintf("%d open, %d merged", v.Open, v.Merged), stateText(v.State) + " " + v.Waited}
		for i, c := range l {
			widths[i] = max(widths[i], len([]rune(c)))
		}
		lines = append(lines, l)
	}
	for _, l := range lines {
		fmt.Fprintln(out, s.line(l, widths))
	}
	return nil
}

func stateText(state string) string {
	if state == "-" || state == "" {
		return "no session"
	}
	return state
}

// printProject writes a project's page: its goal, where it stands, and each
// wave with its pull requests.
func printProject(out io.Writer, v projectView, s screen) {
	fmt.Fprintln(out, s.paint(bold, v.Name+": "+v.Goal))
	status := stateText(v.State) + " " + v.Waited
	if v.Next != "" {
		status += ": " + v.Next
	}
	fmt.Fprintln(out, status)
	fmt.Fprintln(out)
	if len(v.Waves) == 0 {
		fmt.Fprintln(out, "No waves planned yet. Ask its session to plan them in PROJECT.md.")
	}

	width := 0
	for _, w := range v.Waves {
		width = max(width, len([]rune(w.Text)))
	}
	width = min(max(width, len("Not in a wave")), 40)
	pr := func(m myPR) string {
		return strings.TrimSpace(m.PR + " " + m.describe())
	}
	block := func(mark, colour, text string, pulls []string) {
		text = short(text, width)
		first := s.paint(colour, mark) + " " + text + strings.Repeat(" ", width-len([]rune(text))) + "  "
		indent := strings.Repeat(" ", width+4)
		for i, p := range pulls {
			if i == 0 {
				fmt.Fprintln(out, first+p)
			} else {
				fmt.Fprintln(out, indent+p)
			}
		}
	}
	for i, w := range v.Waves {
		mark, colour := "○", dim
		switch {
		case w.Done:
			mark, colour = "✓", green
		case i+1 == v.Current:
			mark, colour = "●", yellow
		}
		var pulls []string
		for _, m := range w.Pulls {
			pulls = append(pulls, pr(m))
		}
		if len(pulls) == 0 {
			pulls = []string{map[bool]string{true: "done", false: "not started"}[w.Done]}
		}
		block(mark, colour, w.Text, pulls)
	}
	if len(v.Other) > 0 {
		var pulls []string
		for _, m := range v.Other {
			pulls = append(pulls, pr(m))
		}
		block(" ", "", "Not in a wave", pulls)
	}
}
