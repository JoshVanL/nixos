package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// treeItem is a line of a group in the grouped view: a row of rs (i), or a
// pull request of the project that is not in the inbox (i < 0).
type treeItem struct {
	i     int
	label string
	segs  []seg
}

type treeGroup struct {
	title, note string // a project's name and where its waves stand, or a heading
	project     bool
	items       []treeItem
	rank        int // of its most urgent row
	first       int // index in rs of its first row
}

// prStanding says in a word or two where one of the user's own open pull
// requests stands.
func prStanding(p myPR) string {
	switch {
	case p.Draft:
		return "draft"
	case p.Checks == "FAILURE" || p.Checks == "ERROR":
		return "checks failing"
	case p.Review == "CHANGES_REQUESTED":
		return "changes requested"
	case p.Review == "APPROVED":
		return "approved"
	}
	return "waiting on review"
}

// grouped is the list grouped by what the rows belong to: a group per project
// with its session and pull requests beneath, then the reviews, the other
// work and the reminders. Dots keep their level's colour, and the groups
// with something urgent come first.
func (s screen) grouped(rs []row, footer []string) (lines []string, rowOf []int) {
	put := func(i int, text string) {
		lines, rowOf = append(lines, text), append(rowOf, i)
	}
	put(-1, s.summary(counts(rs)))
	if s.account != "" {
		put(-1, s.account)
	}

	visible := func(r row) bool { return r.Level != quiet || s.all }
	leads := map[string]bool{}
	for _, r := range rs {
		if r.Lead {
			leads[r.Name()] = true
		}
	}
	last := levelRank(quiet) + 1
	add := func(g *treeGroup, i int, label string, segs []seg) {
		if len(g.items) == 0 || g.first < 0 {
			g.first = i
		}
		g.rank = min(g.rank, levelRank(rs[i].Level))
		g.items = append(g.items, treeItem{i, label, segs})
	}

	var projects []*treeGroup
	inProject := map[string]bool{}
	for _, v := range s.views {
		if v.Done && !s.all {
			continue
		}
		wave := "no waves"
		switch {
		case v.Current > 0:
			wave = fmt.Sprintf("wave %d/%d", v.Current, len(v.Waves))
		case len(v.Waves) > 0:
			wave = "waves done"
		}
		g := &treeGroup{title: v.Name, note: wave, project: true, rank: last, first: -1}
		listed := map[string]bool{}
		for i, r := range rs {
			if r.Project != v.Name {
				continue
			}
			inProject[rowKey(r)] = true
			if r.Kind == "github" {
				listed[r.PR] = true
			}
			if !visible(r) {
				continue
			}
			if r.Kind == "github" {
				add(g, i, r.Name(), tag(r, nil))
				continue
			}
			// The header says the wave and the rows beneath are the pull
			// requests, so the session's tag is only its own state.
			own := r
			own.WavesTotal = 0
			add(g, i, "session", tag(own, nil))
		}
		// The rest of its open pull requests, which need nothing right now.
		pulls := slices.Clone(v.Other)
		for _, w := range v.Waves {
			pulls = append(pulls, w.Pulls...)
		}
		for _, p := range pulls {
			if p.State == "OPEN" && !listed[p.PR] {
				listed[p.PR] = true
				g.items = append(g.items, treeItem{-1, p.PR, []seg{{prStanding(p), dim}}})
			}
		}
		projects = append(projects, g)
	}
	slices.SortStableFunc(projects, func(a, b *treeGroup) int {
		if a.rank != b.rank {
			return a.rank - b.rank
		}
		if (a.first < 0) != (b.first < 0) {
			if a.first < 0 {
				return 1
			}
			return -1
		}
		return a.first - b.first
	})

	reviews := &treeGroup{title: "REVIEWS", rank: last}
	other := &treeGroup{title: "OTHER", rank: last}
	reminders := &treeGroup{title: "REMINDERS", rank: last}
	for i, r := range rs {
		// A session reviewing a listed pull request is part of that row.
		if inProject[rowKey(r)] || !visible(r) || (r.Parent != "" && leads[r.Parent] && r.Kind != "github") {
			continue
		}
		g := other
		switch {
		case r.Kind == "reminder":
			g = reminders
		// The user's own pull request outside any project is other work.
		case r.ReviewOf != "" || (r.Kind == "github" && r.State != "ci-fail" && r.State != "reply"):
			g = reviews
		}
		add(g, i, r.Name(), tag(r, kidsOf(rs, r)))
	}
	all := append(projects, reviews, other, reminders)

	nameW, tagW, ageW := 0, 0, 0
	for _, g := range all {
		for _, it := range g.items {
			nameW = max(nameW, len([]rune(it.label)))
			tagW = max(tagW, len([]rune(plainTag(it.segs))))
			if it.i >= 0 {
				ageW = max(ageW, len(ago(s.now.Sub(rs[it.i].since()))))
				if rs[it.i].Kind == "reminder" && rs[it.i].since().After(s.now) {
					ageW = max(ageW, 6)
				}
			}
		}
	}
	const indent = "  "
	if room := s.width - len(indent) - 2 - 2 - 2 - ageW; s.width > 0 && nameW+tagW > room {
		tagW = min(tagW, max(18, room-nameW))
		nameW = min(nameW, max(12, room-tagW))
	}
	pad := func(text string, w int) string { return text + strings.Repeat(" ", max(0, w-len([]rune(text)))) }

	for _, g := range all {
		if !g.project && len(g.items) == 0 {
			continue
		}
		put(-1, "")
		if g.project {
			colour := dim
			if g.rank < last {
				colour = levelColour(groups[g.rank].level)
			}
			title := g.title
			if s.width > 0 {
				title = short(title, max(12, s.width-4-len(g.note)))
			}
			put(-1, s.paint(colour, "●")+" "+s.paint(bold, title)+"  "+s.paint(dim, g.note))
		} else {
			put(-1, s.paint(bold, g.title))
		}
		for _, it := range g.items {
			if it.i < 0 {
				put(-1, s.paint(dim, indent+"○ "+pad(short(it.label, nameW), nameW)+"  "+short(plainTag(it.segs), tagW)))
				continue
			}
			put(it.i, s.rowLine(it.i, rs[it.i], it.label, it.segs, indent, nameW, tagW, ageW))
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

// why says in a sentence what a row waits on the user for: what kind of
// thing it is, then what ws knows about it.
func why(r row, kids []row) string {
	// The tag beside it already has the wave and the review's stage.
	detail := strings.TrimPrefix(r.Move, wavePrefix(r))
	if r.Stage != "" {
		detail = strings.TrimPrefix(detail, "["+r.Stage+"] ")
	}
	detail = strings.Join(strings.Fields(strings.ReplaceAll(detail, "**", "")), " ")
	// What the session says itself, and what ws adds when it sees otherwise.
	// A project raised by its pull requests is listed for those, not for
	// what its session says: that case is below.
	if r.Eff != "" && !r.Raised && (r.Line != "" || r.Note != "") {
		said := r.Line
		switch {
		case r.Note != "" && said != "":
			said = r.Note + " (it said: " + said + ")"
		case r.Note != "":
			said = r.Note
		}
		if r.NextStep != "" {
			said += ". Next: " + r.NextStep
		}
		return said
	}
	lead := ""
	switch {
	case r.Kind == "github" || r.Kind == "reminder":
	case r.Raised:
		// Its session is not what waits: say which pull requests do.
		var prs []string
		for _, k := range kids {
			if k.Kind == "github" && needsUser(k.Level) {
				prs = append(prs, k.PR+" ("+plainTag(tag(k, nil))+")")
			}
		}
		lead, detail = "its pull requests need you", strings.Join(prs, ", ")
		if len(prs) == 1 {
			lead = "its pull request needs you"
		}
	case r.State == "waiting":
		lead = "Claude is asking you something"
	case r.State == "blocked":
		lead = "Claude is blocked and needs you"
	case r.State == "idle" || r.State == "idle+shell":
		lead = "Claude finished its turn without saying what it needs"
	case r.State == "stalled":
		lead = "nothing has happened here for a while"
	}
	switch {
	case lead == "":
		return detail
	case detail == "":
		return lead
	}
	return lead + ": " + detail
}

// inbox is the to-do list: only the rows that need the user, numbered in
// the order to take them, each with why it waits on them beneath.
func (s screen) inbox(rs []row, footer []string) (lines []string, rowOf []int) {
	put := func(i int, text string) {
		lines, rowOf = append(lines, text), append(rowOf, i)
	}
	c := counts(rs)
	put(-1, s.summary(c))
	if s.account != "" {
		put(-1, s.account)
	}
	leads := map[string]bool{}
	for _, r := range rs {
		if r.Lead {
			leads[r.Name()] = true
		}
	}
	var top []int
	nameW, tagW, ageW := 0, 0, 0
	for i, r := range rs {
		if (r.Parent != "" && leads[r.Parent]) || !needsUser(r.Level) {
			continue
		}
		top = append(top, i)
		nameW = max(nameW, len([]rune(r.Name())))
		tagW = max(tagW, len([]rune(plainTag(tag(r, kidsOf(rs, r))))))
		ageW = max(ageW, len(ago(s.now.Sub(r.since()))))
	}
	numW := len(fmt.Sprint(len(top)))
	if room := s.width - numW - 1 - 2 - 2 - 2 - ageW; s.width > 0 && nameW+tagW > room {
		tagW = min(tagW, max(18, room-nameW))
		nameW = min(nameW, max(12, room-tagW))
	}
	put(-1, "")
	if len(top) == 0 {
		put(-1, s.paint(bold+green, "Nothing needs you."))
	}
	for n, i := range top {
		kids := kidsOf(rs, rs[i])
		put(i, s.rowLine(i, rs[i], rs[i].Name(), tag(rs[i], kids), fmt.Sprintf("%*d ", numW, n+1), nameW, tagW, ageW))
		reason := strings.Repeat(" ", numW+3) + why(rs[i], kids)
		if s.width > 0 {
			reason = short(reason, s.width)
		}
		put(i, s.paint(dim, reason))
	}
	if rest := c[working] + c[quiet]; rest > 0 {
		put(-1, "")
		put(-1, s.paint(dim, fmt.Sprintf("%d working · %d quiet, in the other views", c[working], c[quiet])))
	}
	for _, f := range footer {
		if s.width > 0 {
			f = short(f, s.width)
		}
		put(-1, s.paint(dim, f))
	}
	return lines, rowOf
}

// projectRowsOf is a row per project, to list and act on the projects
// themselves: the project's own row when it has one, else one made for its
// workspace. Those that need the user come first. Done projects are left
// out unless all is set.
func projectRowsOf(views []projectView, rs []row, all bool) []row {
	var out []row
	for _, v := range views {
		if v.Done && !all {
			continue
		}
		r := row{Kind: "workspace", State: "-", Level: quiet, Workspace: v.Name, Project: v.Name, Since: v.Moved}
		if i := slices.IndexFunc(rs, func(r row) bool { return r.Project == v.Name && r.Kind != "github" }); i >= 0 {
			r = rs[i]
		}
		r.Parent, r.Lead = "", false
		out = append(out, r)
	}
	slices.SortStableFunc(out, func(a, b row) int { return levelRank(a.Level) - levelRank(b.Level) })
	return out
}

// projectRows lists the rows of projectRowsOf: where each project is in its
// waves, its open pull requests, its session, and what needs the user.
func (s screen) projectRows(rs []row, footer []string) (lines []string, rowOf []int) {
	put := func(i int, text string) {
		lines, rowOf = append(lines, text), append(rowOf, i)
	}
	put(-1, s.summary(counts(rs)))
	if s.account != "" {
		put(-1, s.account)
	}
	put(-1, "")
	if len(rs) == 0 {
		put(-1, s.paint(dim, "No projects. A project is a workspace with a PROJECT.md (ws project new)."))
	}
	tags := make([][]seg, len(rs))
	nameW, tagW, ageW := 0, 0, 0
	for i, r := range rs {
		tags[i] = projectTag(r, s.views)
		nameW = max(nameW, len([]rune(r.Name())))
		tagW = max(tagW, len([]rune(plainTag(tags[i]))))
		ageW = max(ageW, len(ago(s.now.Sub(r.since()))))
	}
	if room := s.width - 2 - 2 - 2 - ageW; s.width > 0 && nameW+tagW > room {
		tagW = min(tagW, max(18, room-nameW))
		nameW = min(nameW, max(12, room-tagW))
	}
	for i, r := range rs {
		put(i, s.rowLine(i, r, r.Name(), tags[i], "", nameW, tagW, ageW))
	}
	if len(footer) > 0 {
		put(-1, "")
	}
	for _, f := range footer {
		if s.width > 0 {
			f = short(f, s.width)
		}
		put(-1, s.paint(dim, f))
	}
	return lines, rowOf
}

// accountRowsOf is a row per Claude account, to list them and switch
// between them.
func accountRowsOf(accs []account) []row {
	var out []row
	for _, a := range accs {
		name := a.Name
		if name == "" {
			name = "(unsaved)"
		}
		out = append(out, row{Kind: "account", Workspace: name, Level: quiet})
	}
	return out
}

// accountRows lists the Claude accounts (s.accounts, one per row of rs):
// each limit as a bar with when it resets, the live account marked, and
// where there is most room when the live one is running out.
func (s screen) accountRows(rs []row, footer []string) (lines []string, rowOf []int) {
	put := func(i int, text string) {
		lines, rowOf = append(lines, text), append(rowOf, i)
	}
	if len(rs) == 0 {
		put(-1, s.paint(dim, "No Claude account matches. Add one with `ws account add <name>`."))
	}
	nameW, labelW := 0, 0
	for i, a := range s.accounts {
		if i < len(rs) {
			nameW = max(nameW, len([]rune(rs[i].Workspace)))
		}
		if a.Usage != nil {
			for _, l := range a.Usage.Limits {
				labelW = max(labelW, len([]rune(l.Label)))
			}
		}
	}
	pad := func(text string, w int) string { return text + strings.Repeat(" ", max(0, w-len([]rune(text)))) }
	const cells = 20
	for i, a := range s.accounts {
		if i >= len(rs) {
			break
		}
		if i > 0 {
			put(-1, "")
		}
		// The account is as full as its fullest limit that still applies.
		top := 0.0
		if a.Usage != nil && !a.stale(s.now) {
			for _, l := range a.Usage.Limits {
				if !s.now.After(l.Resets) {
					top = max(top, l.Percent)
				}
			}
		}
		dot := usageColour(top)
		if dot == "" {
			dot = green
		}
		live := "    "
		if a.Live {
			live = "live"
		}
		head := "● " + pad(rs[i].Workspace, nameW) + "  " + live + "  " + a.Email
		if s.selected && i == s.sel {
			put(i, reverse+bold+head+strings.Repeat(" ", max(0, s.width-len([]rune(head))))+reset)
		} else {
			put(i, s.paint(dot, "●")+" "+s.paint(bold, pad(rs[i].Workspace, nameW))+"  "+s.paint(green, live)+"  "+s.paint(dim, a.Email))
		}
		switch {
		case a.Usage == nil:
			put(i, s.paint(dim, "    usage not read yet"))
		case len(a.Usage.Limits) == 0:
			put(i, s.paint(dim, "    no limit applies now"))
		case a.Live && !a.stale(s.now) && a.aged(s.now) != "":
			put(i, s.paint(yellow, "   "+a.aged(s.now)+": Anthropic allows few reads an hour"))
		}
		if a.Usage != nil {
			for _, l := range a.Usage.Limits {
				pct, when := l.Percent, "resets "+resetTime(l.Resets, s.now)
				if a.stale(s.now) { // in use, and not read for too long to say
					put(i, "    "+pad(l.Label, labelW)+"  "+s.paint(dim, strings.Repeat("?", cells)+"  unknown"))
					continue
				}
				if s.now.After(l.Resets) { // a saved reading whose window has ended
					pct, when = 0, "has reset"
				}
				full := min(cells, max(0, int(pct/100*cells+0.5)))
				colour := usageColour(pct)
				if colour == "" {
					colour = green
				}
				put(i, "    "+pad(l.Label, labelW)+"  "+s.paint(colour, strings.Repeat("█", full))+s.paint(dim, strings.Repeat("░", cells-full))+
					fmt.Sprintf("  %3.0f%%   ", pct)+s.paint(dim, when))
			}
		}
		if a.Unsure != "" {
			note := "    " + a.Unsure
			if a.Usage != nil {
				note = "    last read " + agoText(s.now.Sub(a.Usage.Fetched)) + ": " + a.Unsure
			}
			put(i, s.paint(dim, note))
		}
		if a.Name == "" {
			put(i, s.paint(dim, "    not saved: ws account save <name>"))
		}
	}
	for _, a := range s.accounts {
		if !a.Live || a.Usage == nil {
			continue
		}
		if top, ok := a.Usage.highest(); ok && top.Percent >= 75 {
			if alt, l, ok := alternative(s.accounts, top.Label); ok {
				put(-1, "")
				put(-1, s.paint(bold, fmt.Sprintf("Most room for %s: %s (%.0f%%). Enter on it, twice, to switch.", top.Label, alt.Name, l.Percent)))
			}
		}
	}
	if len(footer) > 0 {
		put(-1, "")
	}
	for _, f := range footer {
		if s.width > 0 {
			f = short(f, s.width)
		}
		put(-1, s.paint(dim, f))
	}
	return lines, rowOf
}

// noteOpened records that the user opened a sandbox now, for the recents.
func noteOpened(h holder) {
	home, err := os.UserHomeDir()
	if err != nil {
		return
	}
	path := filepath.Join(home, "sandbox", ".ws", "state.json")
	st, err := loadState(path)
	if err != nil {
		return
	}
	if st.Opened == nil {
		st.Opened = map[string]int64{}
	}
	name := h.Workspace
	if name == "" {
		name = h.Name
	}
	st.Opened[name] = time.Now().UnixMilli()
	_ = st.save(path)
}

// recency is when a row was last active, and whether that was the user
// opening it and not something it did.
type recency struct {
	At     time.Time
	Opened bool
}

// recentRows is the rows to list as recents, newest first, with each one's
// recency: every row that stands alone (not one folded under another), by
// the later of when its state last changed and when the user last opened
// it. Reminders not yet due are left out: their time is in the future.
func recentRows(rs []row, opened map[string]int64) ([]row, []recency) {
	leads := map[string]bool{}
	for _, r := range rs {
		if r.Lead {
			leads[r.Name()] = true
		}
	}
	type item struct {
		r row
		c recency
	}
	var items []item
	for _, r := range rs {
		if (r.Parent != "" && leads[r.Parent]) || r.Kind == "reminder" {
			continue
		}
		c := recency{At: r.Since}
		if r.DeclaredAt.After(c.At) {
			c.At = r.DeclaredAt
		}
		if at := time.UnixMilli(opened[r.Name()]); opened[r.Name()] > 0 && at.After(c.At) {
			c = recency{At: at, Opened: true}
		}
		items = append(items, item{r, c})
	}
	slices.SortStableFunc(items, func(a, b item) int { return b.c.At.Compare(a.c.At) })
	out, when := make([]row, len(items)), make([]recency, len(items))
	for i, it := range items {
		out[i], when[i] = it.r, it.c
	}
	return out, when
}

// recentRows lists the rows of recentRows: each with where it stands, and
// how long ago it last changed or was opened.
func (s screen) recentRows(rs []row, footer []string) (lines []string, rowOf []int) {
	put := func(i int, text string) {
		lines, rowOf = append(lines, text), append(rowOf, i)
	}
	put(-1, s.summary(counts(rs)))
	if s.account != "" {
		put(-1, s.account)
	}
	put(-1, "")
	if len(rs) == 0 {
		put(-1, s.paint(dim, "Nothing yet."))
	}
	tags := make([][]seg, len(rs))
	shown := make([]row, len(rs))
	nameW, tagW, ageW := 0, 0, 0
	for i, r := range rs {
		tags[i] = tag(r, kidsOf(rs, r))
		shown[i] = r
		if i < len(s.recent) {
			// The age column is how long ago it was last active.
			shown[i].Since, shown[i].Raised = s.recent[i].At, false
			if s.recent[i].Opened {
				tags[i] = append(tags[i], seg{"you opened it", dim})
			}
		}
		nameW = max(nameW, len([]rune(r.Name())))
		tagW = max(tagW, len([]rune(plainTag(tags[i]))))
		ageW = max(ageW, len(ago(s.now.Sub(shown[i].since()))))
	}
	if room := s.width - 2 - 2 - 2 - ageW; s.width > 0 && nameW+tagW > room {
		tagW = min(tagW, max(18, room-nameW))
		nameW = min(nameW, max(12, room-tagW))
	}
	for i := range rs {
		put(i, s.rowLine(i, shown[i], rs[i].Name(), tags[i], "", nameW, tagW, ageW))
	}
	if len(footer) > 0 {
		put(-1, "")
	}
	for _, f := range footer {
		if s.width > 0 {
			f = short(f, s.width)
		}
		put(-1, s.paint(dim, f))
	}
	return lines, rowOf
}

// projectTag is a project's row in the projects view: where it is in its
// waves, its open pull requests, its session, and what needs the user.
func projectTag(r row, views []projectView) []seg {
	var v projectView
	if j := slices.IndexFunc(views, func(v projectView) bool { return v.Name == r.Project }); j >= 0 {
		v = views[j]
	}
	wave := "no waves"
	switch {
	case v.Current > 0:
		wave = fmt.Sprintf("wave %d/%d", v.Current, len(v.Waves))
	case len(v.Waves) > 0:
		wave = "waves done"
	}
	own := r
	own.WavesTotal = 0
	out := append([]seg{{wave, dim}, {fmt.Sprintf("%d open", v.Open), dim}}, tag(own, nil)...)
	switch {
	case v.PullsWaiting == 1:
		out = append(out, seg{"1 PR needs you", yellow})
	case v.PullsWaiting > 1:
		out = append(out, seg{fmt.Sprintf("%d PRs need you", v.PullsWaiting), yellow})
	}
	if v.Done {
		out = append(out, seg{"done", dim})
	}
	return out
}

// reminderTag is a reminder's row in the reminders view: when it is due,
// and what it says.
func reminderTag(r row, now time.Time) []seg {
	when := "due"
	if r.Since.After(now) {
		when = r.Since.Local().Format("Mon 02/01 15:04")
	}
	colour := red
	if r.Level != act {
		colour = dim
	}
	return []seg{{when, colour}, {r.Move, ""}}
}

// devRows is the Dev view: the dev window's session, or how to start it.
func (s screen) devRows(rs []row, footer []string) (lines []string, rowOf []int) {
	put := func(i int, text string) {
		lines, rowOf = append(lines, text), append(rowOf, i)
	}
	put(-1, "The dev window: Claude on ws and this machine's configuration, with your shell beside it")
	put(-1, "")
	if len(rs) == 0 {
		put(-1, s.paint(dim, "Not running. Enter starts it and opens it (or: ws dev)."))
	}
	for i, r := range rs {
		segs := tag(r, nil)
		put(i, s.rowLine(i, r, r.Name(), segs, "", len([]rune(r.Name())), len([]rune(plainTag(segs))), len(ago(s.now.Sub(r.since())))))
	}
	if len(rs) > 0 {
		put(-1, "")
		put(-1, s.paint(dim, "Enter opens it. F9 moves between Claude and the shell; Ctrl+\\ leaves it running."))
	}
	if len(footer) > 0 {
		put(-1, "")
	}
	for _, f := range footer {
		if s.width > 0 {
			f = short(f, s.width)
		}
		put(-1, s.paint(dim, f))
	}
	return lines, rowOf
}

// reminderRows is every reminder, due or not, the one due first at the top.
func reminderRows(rs []row) []row {
	var out []row
	for _, r := range rs {
		if r.Kind == "reminder" {
			out = append(out, r)
		}
	}
	slices.SortStableFunc(out, func(a, b row) int { return a.Since.Compare(b.Since) })
	return out
}

// reminderList lists the rows of reminderRows: each with its text, and how
// long it has been due or how long until it is.
func (s screen) reminderList(rs []row, footer []string) (lines []string, rowOf []int) {
	put := func(i int, text string) {
		lines, rowOf = append(lines, text), append(rowOf, i)
	}
	due := 0
	for _, r := range rs {
		if !r.Since.After(s.now) {
			due++
		}
	}
	put(-1, fmt.Sprintf("%d reminders, %d due", len(rs), due))
	put(-1, "")
	if len(rs) == 0 {
		put(-1, s.paint(dim, "No reminders. Add one with: ws remind <when> <what>, e.g. ws remind 3d renew the certificate"))
	}
	nameW, tagW, ageW := 0, 0, 0
	tags := make([][]seg, len(rs))
	for i, r := range rs {
		tags[i] = reminderTag(r, s.now)
		nameW = max(nameW, len([]rune(r.Name())))
		tagW = max(tagW, len([]rune(plainTag(tags[i]))))
		ageW = max(ageW, len(ago(s.now.Sub(r.since()))), 6)
	}
	if room := s.width - 2 - 2 - 2 - ageW; s.width > 0 && nameW+tagW > room {
		tagW = min(tagW, max(18, room-nameW))
		nameW = min(nameW, max(12, room-tagW))
	}
	for i, r := range rs {
		put(i, s.rowLine(i, r, r.Name(), tags[i], "", nameW, tagW, ageW))
	}
	if len(footer) > 0 {
		put(-1, "")
	}
	for _, f := range footer {
		if s.width > 0 {
			f = short(f, s.width)
		}
		put(-1, s.paint(dim, f))
	}
	return lines, rowOf
}
