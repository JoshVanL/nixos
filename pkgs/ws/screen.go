package main

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"
)

// Levels: how much a row needs the user.
const (
	act     = "act"     // NEEDS YOU NOW
	turn    = "turn"    // YOUR TURN
	working = "working" // WORKING
	quiet   = "quiet"   // QUIET
)

// How long a row may wait on the user before it needs them now. GitHub gets
// longer so that a batch of review requests does not turn everything red.
const (
	sessionCold = time.Hour
	githubCold  = 24 * time.Hour
)

// How long a project with no session may go with nothing happening before it
// is stalled, and before a stalled project needs the user now.
const (
	projectStall = 3 * 24 * time.Hour
	projectCold  = 7 * 24 * time.Hour
)

var groups = []struct {
	level, title, summary, colour string
}{
	{act, "NEEDS YOU NOW", "need you now", red},
	{turn, "YOUR TURN", "your turn", yellow},
	{working, "WORKING", "working", green},
	{quiet, "QUIET", "quiet", dim},
}

const (
	red     = "\033[31m"
	yellow  = "\033[33m"
	green   = "\033[32m"
	dim     = "\033[2m"
	bold    = "\033[1m"
	reverse = "\033[7m"
	reset   = "\033[0m"
)

func levelOf(r row, now time.Time) string {
	waited := now.Sub(r.Since)
	switch r.State {
	case "waiting", "blocked":
		return act
	case "idle", "idle+shell":
		if waited > sessionCold {
			return act
		}
		return turn
	case "busy":
		return working
	case "review", "reply", "ci-fail", "re-review":
		if waited > githubCold {
			return act
		}
		return turn
	case "stalled":
		if waited > projectCold {
			return act
		}
		return turn
	case "finished", "untracked":
		return turn
	}
	return quiet
}

func levelColour(level string) string {
	for _, g := range groups {
		if g.level == level {
			return g.colour
		}
	}
	return ""
}

func levelRank(level string) int {
	for i, g := range groups {
		if g.level == level {
			return i
		}
	}
	return len(groups)
}

// counts returns the number of rows at each level. A project's GitHub rows
// count as part of the project, so the numbers are things to switch to.
func counts(rs []row) map[string]int {
	c := map[string]int{}
	for _, r := range rs {
		if r.Parent == "" {
			c[r.Level]++
		}
	}
	return c
}

// agoText is a duration as "3m ago", or "just now".
func agoText(d time.Duration) string {
	if a := ago(d); a != "now" {
		return a + " ago"
	}
	return "just now"
}

type screen struct {
	next     string   // the control Claude's latest suggestion
	projects []string // a line per project, shown first
	account  string   // the live Claude account's usage
	wide     bool     // every column, nothing shortened
	all      bool     // list QUIET rows too
	width    int      // terminal width to fit, 0 for no limit
	colour   bool
	now      time.Time

	selected bool // the interactive list: the row at sel is highlighted
	sel      int
}

func (s screen) paint(colour, text string) string {
	if !s.colour || colour == "" {
		return text
	}
	return colour + text + reset
}

// summary is the line above the groups, e.g. "2 need you now · 3 your turn".
func (s screen) summary(c map[string]int) string {
	var parts []string
	for _, g := range groups {
		if c[g.level] > 0 {
			parts = append(parts, s.paint(g.colour, fmt.Sprintf("%d %s", c[g.level], g.summary)))
		}
	}
	line := strings.Join(parts, " · ")
	if c[act]+c[turn] == 0 {
		line = s.paint(bold+green, "Nothing needs you.") + "  " + line
	}
	return strings.TrimSpace(line)
}

// print writes the rows grouped under coloured headings, the groups that need
// the user first. QUIET rows are only counted unless all is set.
func (s screen) print(out io.Writer, rs []row, footer []string) {
	lines, _ := s.layout(rs, footer)
	for _, l := range lines {
		fmt.Fprintln(out, l)
	}
}

// layout is the screen as lines, and for each line the index in rs of the
// row it shows, or -1.
func (s screen) layout(rs []row, footer []string) (lines []string, rowOf []int) {
	put := func(i int, text string) {
		lines, rowOf = append(lines, text), append(rowOf, i)
	}
	put(-1, s.summary(counts(rs)))
	if s.account != "" {
		put(-1, s.account)
	}
	if len(s.projects) > 0 {
		put(-1, "")
		put(-1, s.paint(bold, "PROJECTS"))
		for _, l := range s.projects {
			put(-1, l)
		}
	}

	// A project's pull request is listed under the project's row only when
	// that row is among these: a filter, or a project marked done, can leave
	// the pull request without it, and then it stands on its own.
	leads := map[string]bool{}
	for _, r := range rs {
		if r.Lead {
			leads[r.Name()] = true
		}
	}
	child := func(r row) bool { return r.Parent != "" && leads[r.Parent] }

	header := []string{"", "STATE", "WAITED", "NAME", "MOVE"}
	if s.wide {
		header = []string{"", "STATE", "WAITED", "NAME", "WORKSPACE", "SESSION", "WINDOW", "BRANCH", "TASK", "MOVE"}
	}
	cells := func(r row) []string {
		mark := "●"
		if child(r) {
			mark = "└"
		}
		c := []string{mark, r.State, ago(s.now.Sub(r.since())), r.Name()}
		if s.wide {
			window := ""
			if r.Sandbox != "" {
				window = map[bool]string{true: "yes", false: "no"}[r.Attached]
			}
			c = append(c, r.Workspace, r.Session, window, r.Branches, r.Task)
		}
		return append(c, r.Move)
	}

	// Column widths are shared by all groups, so the columns line up.
	var shown []row
	for _, r := range rs {
		if r.Level != quiet || s.all {
			shown = append(shown, r)
		}
	}
	widths := make([]int, len(header))
	for _, r := range shown {
		for i, c := range cells(r) {
			widths[i] = max(widths[i], len([]rune(c)))
		}
	}
	if s.wide {
		for i, h := range header {
			widths[i] = max(widths[i], len(h))
		}
	}
	last := len(widths) - 1
	if s.width > 0 {
		used := 0
		for _, w := range widths[:last] {
			used += w + 2
		}
		widths[last] = max(10, s.width-used)
	}

	for _, g := range groups {
		// A project's GitHub rows follow it, in its group.
		var in []int
		inGroup := false
		for i, r := range rs {
			if !child(r) {
				inGroup = r.Level == g.level
			}
			if inGroup && (r.Level != quiet || s.all) {
				in = append(in, i)
			}
		}
		if len(in) == 0 {
			continue
		}
		put(-1, "")
		put(-1, s.paint(bold+g.colour, g.title))
		if s.wide {
			put(-1, s.paint(dim, s.line(header, widths)))
		}
		for _, i := range in {
			r := rs[i]
			c := cells(r)
			c[last] = short(c[last], widths[last])
			text := s.line(c, widths)
			if s.selected && i == s.sel {
				put(i, reverse+text+strings.Repeat(" ", max(0, s.width-len([]rune(text))))+reset)
				continue
			}
			// The dot carries the row's colour; NEEDS YOU NOW rows are bold.
			dot := s.paint(levelColour(r.Level), c[0])
			rest := strings.TrimPrefix(text, c[0])
			switch r.Level {
			case act:
				rest = s.paint(bold, rest)
			case quiet:
				rest = s.paint(dim, rest)
			}
			put(i, dot+rest)
		}
	}

	if s.next != "" || len(footer) > 0 {
		put(-1, "")
	}
	if s.next != "" {
		next := s.next
		if s.width > 0 {
			next = short(next, s.width)
		}
		put(-1, s.paint(bold, next))
	}
	if len(footer) > 0 {
		for _, f := range footer {
			put(-1, s.paint(dim, f))
		}
	}
	return lines, rowOf
}

// line pads cells to their column widths. Padding is counted in runes, so
// that colour codes, added afterwards, never shift a column.
func (s screen) line(cells []string, widths []int) string {
	var b strings.Builder
	for i, c := range cells {
		if i == len(cells)-1 {
			b.WriteString(c)
			break
		}
		pad := widths[i] - len([]rune(c))
		if i == 2 { // WAITED reads best right-aligned
			b.WriteString(strings.Repeat(" ", pad) + c)
		} else {
			b.WriteString(c + strings.Repeat(" ", pad))
		}
		b.WriteString("  ")
	}
	return strings.TrimRight(b.String(), " ")
}

// jsonRow is a row as `ws --json` prints it, for the control Claude.
type jsonRow struct {
	Level        string `json:"level"`
	Kind         string `json:"kind"`
	State        string `json:"state"`
	Since        string `json:"since"`
	Waited       string `json:"waited"`
	Name         string `json:"name"`
	Workspace    string `json:"workspace,omitempty"`
	Sandbox      string `json:"sandbox,omitempty"`
	Attached     bool   `json:"attached,omitempty"`
	Session      string `json:"session,omitempty"`
	Task         string `json:"task,omitempty"`
	Next         string `json:"next,omitempty"`
	YourMove     string `json:"your_move,omitempty"`
	Branch       string `json:"branch,omitempty"`
	URL          string `json:"url,omitempty"`
	Title        string `json:"title,omitempty"`
	Reason       string `json:"reason,omitempty"`
	SnoozedUntil string `json:"snoozed_until,omitempty"`
	Project      string `json:"project,omitempty"`
	Parent       string `json:"grouped_under,omitempty"`
	Goal         string `json:"goal,omitempty"`
	Wave         string `json:"wave,omitempty"`
	WavesDone    int    `json:"waves_done,omitempty"`
	WavesTotal   int    `json:"waves_total,omitempty"`
	Stage        string `json:"review_stage,omitempty"`
}

func writeJSON(out io.Writer, rs []row, now time.Time) error {
	js := make([]jsonRow, 0, len(rs))
	for _, r := range rs {
		j := jsonRow{
			Level: r.Level, Kind: r.Kind, State: r.State,
			Since: r.since().Format(time.RFC3339), Waited: ago(now.Sub(r.since())),
			Name: r.Name(), Workspace: r.Workspace, Sandbox: r.Sandbox, Attached: r.Attached,
			Session: r.Session, Task: r.Task, Next: r.Next, YourMove: r.Move, Branch: r.Branches,
			URL: r.URL, Title: r.Title, Reason: r.Reason,
			Project: r.Project, Parent: r.Parent, Goal: r.Goal, Wave: r.Wave, WavesDone: r.WavesDone, WavesTotal: r.WavesTotal, Stage: r.Stage,
		}
		if !r.SnoozedUntil.IsZero() {
			j.SnoozedUntil = r.SnoozedUntil.Format(time.RFC3339)
		}
		js = append(js, j)
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(js)
}
