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
	"strconv"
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
	// The number it is given in its line ("2. SDK support"), else its
	// place: what is accepted for a wave stays with it when waves are
	// added or split above it.
	Num int
	PRs []string // owner/repo#number
	// For a pull request named with "(on ...)": the pull requests it is
	// on, which merge before it (deps.go).
	After map[string][]string
	// What proves it done, from the "done when:" line under it
	// (campaign.go).
	DoneWhen string
}

type project struct {
	Name, Goal string
	Backlog    int // things under "## Backlog" not ticked: found and not yet given out (found.go)
	Waves      []wave
	branches   map[string]map[string]bool // clone directory (the repo name) to its local branches
	moved      time.Time                  // when the workspace or one of its branches last changed
}

// prRefRE finds pull request references inside a line.
var prRefRE = regexp.MustCompile(`(?:https://github\.com/)?([\w.-]+)/([\w.-]+)(?:#|/pull/)(\d+)`)

func parseProject(name, s string) project {
	p := project{Name: name}
	waves := 0       // the level of the "## Waves" heading while inside its section: checkboxes elsewhere are notes
	backlog := false // inside the "## Backlog" section
	for _, line := range strings.Split(s, "\n") {
		t := strings.TrimSpace(line)
		if p.Goal == "" {
			p.Goal = strings.TrimSpace(strings.TrimLeft(t, "# "))
			continue
		}
		if strings.HasPrefix(t, "#") {
			level := len(t) - len(strings.TrimLeft(t, "#"))
			backlog = strings.HasPrefix(strings.ToLower(strings.TrimLeft(t, "# ")), "backlog")
			switch {
			case strings.HasPrefix(strings.ToLower(strings.TrimLeft(t, "# ")), "wave") && (waves == 0 || level <= waves):
				waves = level
			case level <= waves: // a sub-heading inside the section groups waves; this ends it
				waves = 0
			}
			continue
		}
		// A backlog item is a list item not ticked.
		if backlog && len(t) > 2 && (t[0] == '-' || t[0] == '*') && t[1] == ' ' && !strings.HasPrefix(strings.ToLower(t[2:]), "[x]") {
			p.Backlog++
		}
		if m := doneWhenRE.FindStringSubmatch(t); waves != 0 && m != nil && len(p.Waves) > 0 {
			p.Waves[len(p.Waves)-1].DoneWhen = oneLine(m[1])
			continue
		}
		if waves == 0 || len(t) < 6 || (t[0] != '-' && t[0] != '*') || t[1] != ' ' || t[2] != '[' || t[4] != ']' {
			continue
		}
		w := wave{Done: t[3] == 'x' || t[3] == 'X'}
		// What each pull request is on is said in brackets beside it, and
		// is no pull request of the wave itself (deps.go).
		rest, after := splitDeps(t[5:])
		w.After = after
		for _, m := range prRefRE.FindAllStringSubmatch(rest, -1) {
			w.PRs = append(w.PRs, fmt.Sprintf("%s/%s#%s", m[1], m[2], m[3]))
		}
		// The wave's name is the text before its pull requests.
		text := prRefRE.ReplaceAllString(rest, "")
		if loc := prRefRE.FindStringIndex(rest); loc != nil && strings.TrimSpace(rest[:loc[0]]) != "" {
			text = rest[:loc[0]]
		}
		w.Text = strings.Trim(oneLine(text), " :,;-(")
		if m := waveNumRE.FindStringSubmatch(w.Text); m != nil {
			w.Num, _ = strconv.Atoi(m[1])
		}
		if w.Num <= 0 || p.hasWave(w.Num) {
			w.Num = 0 // given one below, after the highest a line names
		}
		p.Waves = append(p.Waves, w)
	}
	// A wave whose line gives no number takes one after the highest given:
	// its place among the others can change, a number in use cannot.
	next := 0
	for _, w := range p.Waves {
		next = max(next, w.Num)
	}
	for i := range p.Waves {
		if p.Waves[i].Num == 0 {
			next++
			p.Waves[i].Num = next
		}
	}
	return p
}

// loadProjects reads every project under root, by workspace name.
func loadProjects(root string) map[string]project {
	return projects.get(root, 10*time.Second, func() map[string]project { return readProjects(root) })
}

var projects memo[map[string]project]

func readProjects(root string) map[string]project {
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
// it, or it is the user's own and its head branch is a local branch of the
// project's clone of its repo. Someone else's pull request can share a branch
// name, so those belong only when named.
func (p project) owns(pr, headRef string, own bool) bool {
	for _, w := range p.Waves {
		if slices.Contains(w.PRs, pr) {
			return true
		}
	}
	m := prRE.FindStringSubmatch(pr)
	return own && m != nil && headRef != "" && p.branches[m[2]][headRef]
}

// projectOf returns the project a pull request belongs to, or "". mine is
// the user's own pull requests.
func projectOf(ps map[string]project, mine []myPR, pr, headRef string) string {
	own := slices.ContainsFunc(mine, func(m myPR) bool { return m.PR == pr })
	for _, name := range slices.Sorted(maps.Keys(ps)) {
		if ps[name].owns(pr, headRef, own) {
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
	// Which of its open pull requests can be merged now, and what the
	// others wait on (deps.go).
	Landing landing `json:"landing,omitzero"`
	Backlog int     `json:"backlog,omitempty"` // found and not yet given out
	// What it is in the company's tracker, as the user linked it (link.go).
	Links []tie `json:"links,omitempty"`

	Level        string `json:"level,omitempty"`                 // of the project's row
	PullsWaiting int    `json:"pull_requests_waiting,omitempty"` // of its pull requests, how many need the user
	// The user marked it done and nothing of it has needed them since: it is
	// only listed with the quiet rows.
	Done bool `json:"done,omitempty"`
}

// view matches the user's pull requests to the project's waves. A pull
// request found by branch that no wave names goes in Other. One a wave names
// that the list lacks (too old, or someone else's) has only its reference.
func (p project) view(mine []myPR) projectView {
	v := projectView{Name: p.Name, Goal: p.Goal, Moved: p.moved, Waves: []waveView{}, Backlog: p.Backlog}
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
		if !counted[m.PR] && p.owns(m.PR, m.HeadRef, true) {
			v.Other = append(v.Other, m)
			count(m)
		}
	}
	v.Landing = p.land(mine)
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
		if m.MergedAt.IsZero() { // someone else's: GitHub's searches give no date
			return "merged"
		}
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
	if m.Conflict {
		parts = append(parts, "conflicts")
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
func newProject(root, name, goal string, prs []string, design bool) error {
	name = parkKey(root, name)
	if filepath.IsAbs(name) || strings.Contains(name, "/") || !exists(root, name) {
		return fmt.Errorf("no workspace named %q", name)
	}
	name0 := name
	path := filepath.Join(root, name, "PROJECT.md")
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if os.IsExist(err) {
		return fmt.Errorf("%s already exists", path)
	} else if err != nil {
		return err
	}
	waves := ""
	if len(prs) > 0 {
		waves = "- [ ] 1. Pull requests: " + strings.Join(prs, ", ") + "\n"
	}
	if _, err := fmt.Fprintf(f, "# %s\n\n## Waves\n%s", oneLine(goal), waves); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if design {
		projectNotes(root, name0)
	}
	if len(prs) > 0 {
		fmt.Fprintf(os.Stderr, "wrote %s\nIts session is the manager: say what is wanted, and it gives each pull request to a task:\n  ws start %s -p '...'\n", path, name)
		return nil
	}
	if design {
		fmt.Fprintf(os.Stderr, "wrote %s\n", path)
		return nil
	}
	fmt.Fprintf(os.Stderr, "wrote %s\nHave its session plan the waves (this reaches the sandbox already running there, or starts it):\n"+
		"  ws start %s -p 'Plan this project in PROJECT.md: under \"## Waves\", one \"- [ ] N. name: owner/repo#123\" line per wave of pull requests, in order. Add each pull request to its wave when you open it, tick the wave when all of them have merged, and keep the file current.'\n", path, name)
	return nil
}

// projectViews is every project with its pull requests and, from its row,
// where its session stands and what it needs.
func projectViews(ps map[string]project, mine []myPR, rs []row, parked map[string]int64, now time.Time) []projectView {
	views := []projectView{}
	for _, n := range slices.Sorted(maps.Keys(ps)) {
		v := ps[n].view(mine)
		_, v.Done = parked[n]
		for _, r := range rs {
			if r.Project != n {
				continue
			}
			if r.Level != quiet {
				v.Done = false // something of it is back on the list
			}
			// The session's own time in its state; its pull requests have their own column.
			if r.Kind != "github" && v.State == "" {
				// Without the wave prefix: the wave has its own place here.
				v.State, v.Waited, v.Next, v.Level = r.State, ago(now.Sub(r.Since)), strings.TrimPrefix(r.Move, wavePrefix(r)), r.Level
			}
			if r.Parent != "" && needsUser(r.Level) {
				v.PullsWaiting++
			}
		}
		views = append(views, v)
	}
	return views
}

// projectTable is the projects in a line each: where each is in its waves,
// its pull requests, its session, and what it needs from the user.
func projectTable(views []projectView, s screen) []string {
	if !s.wide {
		return projectLines(views, s)
	}
	var lines [][]string
	widths := make([]int, 6)
	for _, v := range views {
		where := "no waves planned"
		switch {
		case v.Current > 0:
			where = fmt.Sprintf("wave %d of %d", v.Current, len(v.Waves))
		case len(v.Waves) > 0:
			where = fmt.Sprintf("all %d waves done", len(v.Waves))
		}
		needs := ""
		switch {
		case v.PullsWaiting == 1:
			needs = "1 pull request needs you"
		case v.PullsWaiting > 1:
			needs = fmt.Sprintf("%d pull requests need you", v.PullsWaiting)
		}
		if !s.wide {
			needs = "" // the list's rows and the preview say it
		} else if needsUser(v.Level) && v.State != "" && v.Next != "" {
			if needs != "" {
				needs += "; "
			}
			// The wave is its own column here.
			if _, rest, ok := strings.Cut(v.Next, "] "); ok && strings.HasPrefix(v.Next, "[wave ") {
				needs += rest
			} else {
				needs += v.Next
			}
		}
		l := []string{"●", v.Name, where, fmt.Sprintf("%d open, %d merged", v.Open, v.Merged), strings.TrimSpace(stateText(v.State) + " " + v.Waited), needs}
		for i, c := range l {
			widths[i] = max(widths[i], len([]rune(c)))
		}
		lines = append(lines, l)
	}
	var out []string
	for i, l := range lines {
		if s.width > 0 {
			used := 0
			for _, w := range widths[:5] {
				used += w + 2
			}
			l[5] = short(l[5], max(10, s.width-used))
		}
		var b strings.Builder
		for j, c := range l[1:5] {
			b.WriteString("  " + c + strings.Repeat(" ", widths[j+1]-len([]rune(c))))
		}
		out = append(out, strings.TrimRight(s.paint(levelColour(views[i].Level), "●")+b.String()+"  "+l[5], " "))
	}
	return out
}

// projectLines is projectTable at a glance: the name, the wave, the open
// pull requests and a coloured word for where its session stands.
func projectLines(views []projectView, s screen) []string {
	nameW, waveW, openW := 0, 0, 0
	if !s.all { // done projects are quiet rows
		views = slices.DeleteFunc(slices.Clone(views), func(v projectView) bool { return v.Done })
	}
	cells := make([][3]string, len(views))
	for i, v := range views {
		wave := "no waves"
		switch {
		case v.Current > 0:
			wave = fmt.Sprintf("wave %d/%d", v.Current, len(v.Waves))
		case len(v.Waves) > 0:
			wave = "waves done"
		}
		cells[i] = [3]string{v.Name, wave, fmt.Sprintf("%d open", v.Open)}
		nameW, waveW, openW = max(nameW, len([]rune(v.Name))), max(waveW, len(wave)), max(openW, len(cells[i][2]))
	}
	if s.width > 0 {
		nameW = min(nameW, max(12, s.width-2-2-waveW-2-openW-2-12))
	}
	pad := func(text string, w int) string { return text + strings.Repeat(" ", max(0, w-len([]rune(text)))) }
	var out []string
	for i, v := range views {
		var t []string
		for _, sg := range tag(row{State: v.State}, nil) {
			t = append(t, s.paint(sg.colour, sg.text))
		}
		switch {
		case v.PullsWaiting == 1:
			t = append(t, s.paint(yellow, "1 PR"))
		case v.PullsWaiting > 1:
			t = append(t, s.paint(yellow, fmt.Sprintf("%d PRs", v.PullsWaiting)))
		}
		out = append(out, s.paint(levelColour(v.Level), "●")+" "+pad(short(cells[i][0], nameW), nameW)+"  "+
			s.paint(dim, pad(cells[i][1], waveW)+"  "+pad(cells[i][2], openW))+"  "+strings.Join(t, s.paint(dim, " · ")))
	}
	return out
}

// showProjects prints every project in a line each, or one project's page.
func showProjects(w world, name string, asJSON bool, out io.Writer, s screen) error {
	ps := loadProjects(w.root)
	if _, ok := ps[name]; name != "" && !ok {
		return fmt.Errorf("no project named %q; a project is a workspace with a PROJECT.md (ws project new)", name)
	}
	var views []projectView
	if snap, ok := w.latest(s.now); ok {
		views = snap.Views
	} else {
		// Not collect: it lists background sessions and reads every transcript.
		c, _ := loadGitHub()
		rs, err := w.fast(s.now, ps, c)
		if err != nil {
			return err
		}
		for i := range rs {
			if rs[i].Project != "" && rs[i].Kind != "github" {
				w.fillMove(&rs[i])
				if rs[i].Move == "" {
					rs[i].Move = rs[i].Wave
				}
			}
		}
		st, _ := loadState(w.statePath)
		views = withLinks(projectViews(ps, known(w.root, c), rs, st.Parked, s.now), shownLinks(w.root, st.Links))
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	if name != "" {
		for _, v := range views {
			if v.Name != name {
				continue
			}
			if asJSON {
				return enc.Encode(v)
			}
			s.progress = progressOf(w.statePath, s.now)
			if st, err := loadState(w.statePath); err == nil && !asJSON {
				for _, l := range designLines(w.root, ps[v.Name], st) {
					fmt.Fprintln(out, l)
				}
				for _, l := range append(acceptLines(st, ps[v.Name]), waveLines(st, ps[v.Name])...) {
					fmt.Fprintln(out, l)
				}
				if rs, err := w.collectFast(s.now); err == nil {
					for _, l := range limitLines(loadConfig(), ps[v.Name], st.Designs[v.Name], rs, tokensOf(w.statePath), s.now) {
						fmt.Fprintln(out, l)
					}
				}
			}
			printProject(out, v, s)
		}
		return nil
	}
	if asJSON {
		return enc.Encode(views)
	}
	if len(views) == 0 {
		fmt.Fprintln(out, "No projects yet. Make a workspace one: ws project new <workspace> <goal>")
		return nil
	}
	for _, l := range projectTable(views, s) {
		fmt.Fprintln(out, l)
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
	// What can be merged now comes first: it is the next thing to do.
	if len(v.Landing.Ready) > 0 {
		fmt.Fprintln(out, s.paint(green, "Ready to merge now, in this order: ")+strings.Join(v.Landing.Ready, ", "))
		fmt.Fprintln(out)
	}
	if len(v.Waves) == 0 {
		fmt.Fprintln(out, "No waves planned yet. Ask its session to plan them in PROJECT.md.")
	}

	width := 0
	for _, w := range v.Waves {
		width = max(width, len([]rune(w.Text)))
	}
	width = min(max(width, len("Not in a wave")), 40)
	pr := func(m myPR) string {
		text := strings.TrimSpace(m.PR + " " + m.describe())
		switch land := v.Landing.landText(m.PR); land {
		case "":
		case "ready to merge":
			text += ", " + s.paint(green, land)
		default:
			text += ", " + s.paint(yellow, land)
		}
		return text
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
	if len(v.Links) > 0 {
		fmt.Fprintln(out)
		for _, line := range linkLines(v.Links) {
			fmt.Fprintln(out, s.paint(dim, line))
		}
	}
	if v.Backlog > 0 {
		fmt.Fprintln(out)
		fmt.Fprintln(out, s.paint(dim, fmt.Sprintf("Backlog: %s found and not given out yet (## Backlog in PROJECT.md)", plural(v.Backlog, "thing"))))
	}
	// Where its items' time went, when ws has recorded it (flow.go).
	if l := s.projectFlow(v.Name); l != "" {
		fmt.Fprintln(out)
		fmt.Fprintln(out, s.paint(dim, l))
	}
}

// waveNumRE is the number a wave's line gives it.
var waveNumRE = regexp.MustCompile(`^(\d{1,4})[.):]`)

// waveNum is a project's wave by its number.
func (p project) waveNum(n int) (wave, bool) {
	for _, w := range p.Waves {
		if w.Num == n {
			return w, true
		}
	}
	return wave{}, false
}

func (p project) hasWave(n int) bool {
	_, ok := p.waveNum(n)
	return ok
}

// projectNotes gives a project the files it is carried on from over weeks
// (campaign.go). Never written over: a workspace may hold them already.
func projectNotes(root, name string) {
	for file, text := range map[string]string{
		logFile:       "# Log\n\nOne entry for each day the project was worked on, newest last: a heading with the date (## 22/12/2026), then what moved, what waits on whom and what is next.\n",
		decisionsFile: "# Decisions\n\nEach decision with its date and its reason, newest last. What is settled here is not reopened without something new.\n",
	} {
		if f, err := os.OpenFile(filepath.Join(root, name, file), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644); err == nil {
			_, _ = f.WriteString(text)
			_ = f.Close()
		}
	}
}
