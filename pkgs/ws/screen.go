package main

import (
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
)

// Levels: what a row asks of the user, and so the section it is listed in.
const (
	act     = "act"     // NEEDS YOU: asking, blocked, stalled
	turn    = "turn"    // REVIEW: something for the user to read
	yours   = "yours"   // YOUR PRS: replies and failing CI on their own pull requests
	working = "working" // WORKING
	waiting = "waiting" // WAITING ON OTHERS: CI, an author, a reviewer
	quiet   = "quiet"   // QUIET
)

// needsUser reports whether a row at this level is for the user to act on.
func needsUser(level string) bool { return level == act || level == turn || level == yours }

// How long something for the user may wait before its age is shown in red.
const overdue = 24 * time.Hour

// How long a project with no session may go with nothing happening before it
// is stalled.
const projectStall = 3 * 24 * time.Hour

var groups = []struct {
	level, title, summary, colour string
}{
	{act, "NEEDS YOU", "need you", red},
	{turn, "REVIEW", "to review", yellow},
	{yours, "YOUR PRS", "of your PRs", magenta},
	{working, "WORKING", "working", green},
	{waiting, "WAITING ON OTHERS", "waiting on others", blue},
	{quiet, "QUIET", "quiet", dim},
}

const (
	red     = "\033[31m"
	yellow  = "\033[33m"
	green   = "\033[32m"
	blue    = "\033[34m"
	magenta = "\033[35m"
	dim     = "\033[2m"
	bold    = "\033[1m"
	reverse = "\033[7m"
	reset   = "\033[0m"
)

func levelOf(r row, now time.Time) string {
	// A session's own account of where it stands, as far as ws sees it
	// hold (status.go), decides its section. Time never moves a row.
	switch r.Eff {
	case "working":
		return working
	case "asking", "blocked", "stalled":
		return act
	case "review":
		return turn
	case "waiting":
		return waiting
	case "done":
		return quiet
	}
	switch r.State {
	case "waiting", "blocked":
		return act
	case "idle", "idle+shell", "stopped": // at its prompt, or stopped there, without having said why
		return turn
	case "busy":
		return working
	case "review", "re-review": // someone else's pull request to read
		return turn
	case "reply", "ci-fail": // the user's own pull request
		return yours
	case "stalled", "finished", "untracked":
		return turn
	case "reminder":
		if now.Sub(r.Since) >= 0 { // due
			return act
		}
		return quiet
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

	// Which list (tree.go): "" by urgency, "inbox" the to-do list, "tree"
	// grouped by project, "projects" a row per project.
	view    string
	views   []projectView // the projects, for the views that list them
	project string        // on the Projects list: the one project listed from the inside
	// The Claude accounts, for view "accounts": one per row given to layout.
	accounts []account
	// For view "recents": per row given to layout, when it was last active
	// and whether that was the user opening it.
	recent []recency

	// The scoreboard (progress.go): a line above every list, and the whole
	// of view "progress". nil for none.
	progress *tallies
	// Where the workspaces are, for the Inbox to see what one holds for
	// the user (tree.go); "" for not looking.
	root string
	// The phone's pages: its Inbox lists apart what cannot be done from it.
	phone bool

	// The Inbox in groups, each row with its reason (groups.go): the key
	// inbox.groups, read once for each refresh.
	groups bool

	selected bool // the interactive list: the row at sel is highlighted
	// An empty Inbox of the interactive list has an animal cross it
	// (animals.go): frame is how far it has come.
	animate bool
	frame   int
	seed    uint64
	sel     int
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
	if c[act]+c[turn]+c[yours] == 0 {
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
	if s.view == "progress" && !s.wide {
		return s.progressLines(footer)
	}
	lines, rowOf = s.layoutRows(rs, footer)
	// Today's progress, under the first line of every list. Not of the
	// accounts: their first line is the first account's.
	if l := s.progressLine(); l != "" && len(lines) > 0 && !s.wide && s.view != "accounts" {
		lines = slices.Insert(lines, 1, l)
		rowOf = slices.Insert(rowOf, 1, -1)
	}
	return lines, rowOf
}

func (s screen) layoutRows(rs []row, footer []string) (lines []string, rowOf []int) {
	switch {
	case s.wide:
	case s.view == "tree":
		return s.grouped(rs, footer)
	case s.view == "inbox":
		return s.inbox(rs, footer)
	case s.view == "projects" && s.project != "":
		return s.projectTasks(rs, footer)
	case s.view == "projects":
		return s.projectRows(rs, footer)
	case s.view == "accounts":
		return s.accountRows(rs, footer)
	case s.view == "recents":
		return s.recentRows(rs, footer)
	case s.view == "reminders":
		return s.reminderList(rs, footer)
	case s.view == "intake":
		return s.intakeList(rs, footer)
	case s.view == "working":
		return s.workingRows(rs, footer)
	case s.view == "dev":
		return s.devRows(rs, footer)
	}
	if !s.wide {
		return s.compact(rs, footer)
	}
	put := func(i int, text string) {
		lines, rowOf = append(lines, text), append(rowOf, i)
	}
	put(-1, s.head(rs))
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
		waited := ago(s.now.Sub(r.since()))
		if left := r.since().Sub(s.now); r.Kind == "reminder" && left > 0 {
			waited = until(left)
		}
		c := []string{mark, r.State, waited, r.Name()}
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
	TaskOf       string `json:"task_of,omitempty"`
	Goal         string `json:"goal,omitempty"`
	Wave         string `json:"wave,omitempty"`
	WavesDone    int    `json:"waves_done,omitempty"`
	WavesTotal   int    `json:"waves_total,omitempty"`
	Stage        string `json:"review_stage,omitempty"`
	// What the session says of itself (ws status), and what ws makes of it.
	Status   string `json:"status,omitempty"`      // working, asking, blocked, review, waiting, done, stalled
	Declared string `json:"declared,omitempty"`    // the state the session declared
	Line     string `json:"status_line,omitempty"` // its line: what and why
	Do       string `json:"do,omitempty"`          // for a row that needs the user, their step: post, merge, ci, push, decide, fix, review, read or look
	Risk     string `json:"risk,omitempty"`        // low, normal or high: what the session rated what it staged
	// What comes first: urgent, high, normal or low. Set by the user
	// (priority_set), or worked out by ws from priority_why.
	Priority     string `json:"priority,omitempty"`
	PrioritySet  bool   `json:"priority_set,omitempty"`
	PriorityWhy  string `json:"priority_why,omitempty"`
	PriorityHint string `json:"priority_hint,omitempty"`  // ws would rank it higher than was set, and why
	Unblocks     int    `json:"unblocks,omitempty"`       // open pull requests that wait on it
	Context      int64  `json:"context_tokens,omitempty"` // its conversation is nearly full: how many tokens it carries
	Brief        string `json:"brief,omitempty"`          // the file in the workspace that says what it staged
	NextStep     string `json:"next_step,omitempty"`      // the user's next step, in its words
	On           string `json:"waiting_on,omitempty"`     // ci, author, reviewer or other
	SaidAt       string `json:"declared_at,omitempty"`
	Note         string `json:"status_note,omitempty"` // when what ws sees differs from what it declared
	// Stuck on its screen, with something waiting behind it (stuck.go):
	// only on such rows, and only with the key stuck.detect on.
	Stuck *stuck `json:"stuck,omitempty"`
	// In the grouped Inbox (groups.go), with the key inbox.groups on:
	// which group, 0 stuck, 1 waiting on you, 2 more; and for group 1 why.
	Group    *int   `json:"group,omitempty"`
	GroupWhy string `json:"group_why,omitempty"`
	// What the row is in the Inbox for (handled.go), and since when; when
	// the user dealt with it, while that stands; and what keeps it out
	// while its session is asked.
	Cause     string `json:"cause,omitempty"`
	CauseAt   string `json:"cause_at,omitempty"`
	HandledAt string `json:"handled_at,omitempty"`
	Unclear   string `json:"kept_out,omitempty"`
}

func writeJSON(out io.Writer, rs []row, now time.Time, root ...string) error {
	// The group is of the Inbox's own rows, by the step the Inbox works
	// out for each, which looks into the workspace (root) as its list does.
	grouped := loadConfig().Inbox.Groups
	where := ""
	if len(root) > 0 {
		where = root[0]
	}
	leads := map[string]bool{}
	for _, r := range rs {
		if r.Lead {
			leads[r.Name()] = true
		}
	}
	js := make([]jsonRow, 0, len(rs))
	for _, r := range rs {
		j := jsonRow{
			Level: r.Level, Kind: r.Kind, State: r.State,
			Since: r.since().Format(time.RFC3339), Waited: ago(now.Sub(r.since())),
			Name: r.Name(), Workspace: r.Workspace, Sandbox: r.Sandbox, Attached: r.Attached,
			Session: r.Session, Task: r.Task, Next: r.Next, YourMove: r.Move, Branch: r.Branches,
			URL: r.URL, Title: r.Title, Reason: r.Reason,
			Status: r.Eff, Declared: r.Declared, Line: r.Line, NextStep: r.NextStep, On: r.On, Note: r.Note,
			Project: r.Project, Parent: r.Parent, TaskOf: r.TaskOf, Goal: r.Goal, Wave: r.Wave, WavesDone: r.WavesDone, WavesTotal: r.WavesTotal, Stage: r.Stage,
			Risk: r.Risk, Brief: r.Brief,
			Stuck:    r.Stuck,
			Priority: r.Pri, PrioritySet: r.PriSet, PriorityWhy: r.PriWhy, PriorityHint: r.PriHint, Unblocks: r.Unblocks,
			Context: r.Context,
		}
		if needsUser(r.Level) && r.Kind != "reminder" {
			j.Do = stepOf(r, kidsOf(rs, r), where)
		}
		if listed := needsUser(r.Level) && !(r.Parent != "" && leads[r.Parent]); grouped && listed {
			g, why, detail := inboxGroup(r, kidsOf(rs, r), stepOf(r, kidsOf(rs, r), where), false, now)
			j.Group, j.GroupWhy = &g, groupWhy(why, detail)
		}
		if !r.SnoozedUntil.IsZero() {
			j.SnoozedUntil = r.SnoozedUntil.Format(time.RFC3339)
		}
		if r.Cause.What != "" && (needsUser(r.Level) || !r.HandledAt.IsZero() || r.Unclear != "") {
			j.Cause, j.CauseAt = r.Cause.What, r.Cause.At.Format(time.RFC3339)
		}
		if !r.HandledAt.IsZero() {
			j.HandledAt = r.HandledAt.Format(time.RFC3339)
		}
		j.Unclear = r.Unclear
		if !r.DeclaredAt.IsZero() {
			j.SaidAt = r.DeclaredAt.Format(time.RFC3339)
		}
		js = append(js, j)
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(js)
}

// seg is a piece of a row's tag, with the colour that says what it means:
// red waits on an answer, green is ready to act on or Claude at work,
// yellow is the user's move, dim is the rest.
type seg struct{ text, colour string }

// tag says in a few words where a row stands. kids are the rows grouped
// under it: a project's pull requests, or the session reviewing a pull
// request.
func tag(r row, kids []row) []seg {
	var out []seg
	if r.Kind == "github" {
		switch {
		case r.State == "ci-fail":
			out = append(out, seg{"CI failing", red})
		case strings.HasSuffix(r.Reason, "requested changes"):
			out = append(out, seg{"changes requested", red})
		case r.State == "reply":
			who, _, _ := strings.Cut(r.Reason, " ")
			out = append(out, seg{"reply from " + who, ""})
		default:
			out = append(out, seg{r.State, ""})
		}
		switch r.Stage {
		case "":
		case "draft ready":
			out = append(out, seg{r.Stage, green})
		case "Claude is working on it":
			out = append(out, seg{"working", green})
		case "Claude has a question":
			out = append(out, seg{"question", red})
		case "draft saved, session stopped":
			out = append(out, seg{"stopped", yellow})
		case "not started", "nothing staged":
			out = append(out, seg{r.Stage, yellow})
		default:
			out = append(out, seg{"untracked", yellow})
		}
		if r.Back && needsUser(r.Level) {
			out = append(out, seg{"new", green})
		}
		if !r.HandledAt.IsZero() {
			out = append(out, seg{"dealt with", dim})
		}
		if !r.SnoozedUntil.IsZero() {
			out = append(out, seg{"snoozed", dim})
		}
		return out
	}
	if r.Kind == "reminder" {
		return []seg{{"reminder", red}}
	}
	if r.Woken != "" {
		out = append(out, seg{"woken: " + r.Woken, dim})
	}
	if r.PRState != "" {
		out = append(out, seg{"PR " + r.PRState, green})
	}
	if r.ReviewOf != "" {
		out = append(out, seg{"review of " + r.ReviewOf, dim})
	}
	said := true
	switch r.Eff {
	case "working":
		out = append(out, seg{"working", green})
	case "asking":
		out = append(out, seg{"asking", red})
	case "blocked":
		out = append(out, seg{"blocked", red})
	case "stalled":
		out = append(out, seg{"stalled", red})
	case "review":
		// The step it leaves the user, as the session named it. With
		// none named: a review workspace finished a review to post, and
		// anything else is something to read.
		step := map[string]string{"post": "to post", "push": "to push", "merge": "to merge", "ci": "CI needs you", "decide": "to decide", "read": "to read"}[r.Do]
		// A push that also opens a pull request says so.
		if r.Do == "push" && slices.ContainsFunc(r.SaidPush, func(p pushSpec) bool { return p.PR != "" }) {
			step = "to push, open PR"
		}
		switch {
		case step != "":
			out = append(out, seg{step, yellow})
		case r.ReviewOf != "":
			out = append(out, seg{"to post", yellow})
		default:
			out = append(out, seg{"to read", yellow})
		}
	case "waiting":
		on := map[string]string{"ci": "CI", "author": "author", "reviewer": "reviewer"}[r.On]
		if on == "" {
			on = "waiting"
		}
		out = append(out, seg{on, blue})
	case "done":
		out = append(out, seg{"done", dim})
	default:
		said = false
	}
	if said {
		if r.Note != "" {
			out = append(out, seg{r.Note, ""})
		} else if r.Line != "" {
			out = append(out, seg{r.Line, ""})
		}
	} else {
		switch r.State {
		case "waiting":
			out = append(out, seg{"question", red})
		case "blocked":
			out = append(out, seg{"blocked", red})
		case "busy":
			out = append(out, seg{"working", green})
		case "idle", "idle+shell":
			out = append(out, seg{"idle", yellow})
		case "stopped":
			out = append(out, seg{"stopped", dim})
		case "stalled", "untracked":
			out = append(out, seg{r.State, yellow})
		case "finished":
			out = append(out, seg{"finished", green})
		case "no-claude":
			out = append(out, seg{"shell only", dim})
		default:
			out = append(out, seg{"no session", dim})
		}
	}
	if r.Context > 0 {
		out = append(out, seg{"context " + tokenText(r.Context), yellow})
	}
	if r.WavesTotal > 0 {
		if r.WaveN > 0 {
			out = append(out, seg{fmt.Sprintf("wave %d/%d", r.WaveN, r.WavesTotal), dim})
		} else {
			out = append(out, seg{"waves done", green})
		}
	}
	n, colour := 0, yellow
	for _, k := range kids {
		if k.Kind == "github" && needsUser(k.Level) {
			n++
			if k.Level == act {
				colour = red
			}
		}
	}
	switch {
	case n == 1:
		out = append(out, seg{"1 PR", colour})
	case n > 1:
		out = append(out, seg{fmt.Sprintf("%d PRs", n), colour})
	}
	if r.Back && needsUser(r.Level) {
		out = append(out, seg{"new", green})
	}
	if !r.HandledAt.IsZero() {
		out = append(out, seg{"dealt with", dim})
	}
	if !r.SnoozedUntil.IsZero() {
		out = append(out, seg{"snoozed", dim})
	}
	return out
}

// kidsOf are the rows grouped under a lead row.
func kidsOf(rs []row, lead row) []row {
	if !lead.Lead {
		return nil
	}
	var out []row
	for _, r := range rs {
		if r.Parent != "" && r.Parent == lead.Name() {
			out = append(out, r)
		}
	}
	return out
}

// compact is the list at a glance: one line per piece of work, as a name, a
// short coloured tag and how long it has waited. The sentences (titles, what
// Claude last said) are for the preview and for -w.
func (s screen) compact(rs []row, footer []string) (lines []string, rowOf []int) {
	put := func(i int, text string) {
		lines, rowOf = append(lines, text), append(rowOf, i)
	}
	put(-1, s.head(rs))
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

	leads := map[string]bool{}
	for _, r := range rs {
		if r.Lead {
			leads[r.Name()] = true
		}
	}
	// A row grouped under one that is listed is part of that row's tag.
	var top []int
	for i, r := range rs {
		if (r.Parent == "" || !leads[r.Parent]) && (r.Level != quiet || s.all) {
			top = append(top, i)
		}
	}
	plain := func(segs []seg) string {
		var t []string
		for _, g := range segs {
			t = append(t, g.text)
		}
		return strings.Join(t, " · ")
	}
	nameW, tagW, ageW := 0, 0, 0
	for _, i := range top {
		nameW = max(nameW, len([]rune(rs[i].Name())))
		tagW = max(tagW, len([]rune(plain(tag(rs[i], kidsOf(rs, rs[i]))))))
		ageW = max(ageW, len(ago(s.now.Sub(rs[i].since()))))
		if rs[i].Kind == "reminder" && rs[i].since().After(s.now) {
			ageW = max(ageW, 6)
		}
	}
	if room := s.width - 2 - 2 - 2 - ageW; s.width > 0 && nameW+tagW > room {
		// The name is what the row is; the tag gives way first, to a point.
		tagW = min(tagW, max(18, room-nameW))
		nameW = min(nameW, max(12, room-tagW))
	}

	for _, g := range groups {
		first := true
		for _, i := range top {
			r := rs[i]
			if r.Level != g.level {
				continue
			}
			if first {
				put(-1, "")
				put(-1, s.paint(bold+g.colour, g.title))
				first = false
			}
			put(i, s.rowLine(i, r, r.Name(), tag(r, kidsOf(rs, r)), "", nameW, tagW, ageW))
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
	for _, f := range footer {
		if s.width > 0 {
			f = short(f, s.width)
		}
		put(-1, s.paint(dim, f))
	}
	return lines, rowOf
}

// plainTag is a tag's text without colour, for measuring.
func plainTag(segs []seg) string {
	var t []string
	for _, g := range segs {
		t = append(t, g.text)
	}
	return strings.Join(t, " · ")
}

// rowLine is one row of the list: a dot in its level's colour, its name
// (label), its tag and how long it has waited, in columns of the widths
// given, after indent. Row i is the one highlighted when it is selected.
func (s screen) rowLine(i int, r row, label string, segs []seg, indent string, nameW, tagW, ageW int) string {
	pad := func(text string, w int) string { return strings.Repeat(" ", max(0, w-len([]rune(text)))) }
	name := short(label, nameW)
	whole := short(plainTag(segs), tagW)
	age := ago(s.now.Sub(r.since()))
	if left := r.since().Sub(s.now); r.Kind == "reminder" && left > 0 {
		age = until(left) // not yet due
	}
	if s.selected && i == s.sel {
		text := indent + liveMark(r) + " " + name + pad(name, nameW) + "  " + whole + pad(whole, tagW) + "  " + pad(age, ageW) + age
		return reverse + bold + text + pad(text, s.width) + reset
	}
	var t []string
	used := 0
	for _, sg := range segs {
		text := sg.text
		if room := tagW - used; len([]rune(text)) > room {
			if room < 2 {
				break
			}
			text = short(text, room)
		}
		used += len([]rune(text)) + 3
		t = append(t, s.paint(sg.colour, text))
	}
	ageColour := dim
	if needsUser(r.Level) && s.now.Sub(r.since()) > overdue {
		ageColour = red // it has waited on the user a long time
	}
	nameColour := ""
	if r.Level == quiet {
		nameColour = dim
	}
	return indent + s.paint(levelColour(r.Level), liveMark(r)) + " " + s.paint(nameColour, name) + pad(name, nameW) + "  " +
		strings.Join(t, s.paint(dim, " · ")) + pad(whole, tagW) + "  " + pad(age, ageW) + s.paint(ageColour, age)
}
