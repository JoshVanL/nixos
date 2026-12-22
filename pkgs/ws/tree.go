package main

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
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
	put(-1, s.head(rs))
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
			// Its own rows, and its tasks: the workspaces its manager directs.
			if r.Project != v.Name && r.TaskOf != v.Name {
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
			if r.TaskOf == v.Name {
				// Reviewing a pull request listed here: part of that row.
				if r.Parent != "" && leads[r.Parent] {
					continue
				}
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
	case r.State == "idle" || r.State == "idle+shell" || r.State == "stopped":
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

// inboxActions are the steps the Inbox lists, in the order it lists them:
// what other people wait on first, then the user's own, then what is only
// to be looked at. Each has what Enter does for it (ws do).
var inboxActions = [][2]string{
	{"remind", "a reminder: d when it is done, z for an hour later"},
	{"post", "post what is staged, each part after your y (ws post)"},
	{"merge", "open the pull request in the browser, to merge or approve it"},
	{"ci", "run its failed CI jobs again; runs that wait for approval after your y (ws ci)"},
	{"push", "show the commit, then commit and push after your y (ws push)"},
	{"decide", "open the session, which waits for your answer"},
	{"fix", "hand your pull request to its session: the comments and CI on it (ws review)"},
	{"review", "hand the pull request to a session for a review (ws review)"},
	{"read", "open the session, which has something for you to read"},
	{"look", "open it"},
}

// stepPR is the pull request a row's step is about: its own, the one it
// reviews, or the one its session named; "" for a row about none.
func stepPR(step string, r row, kids []row) string {
	pr := r.PR
	if pr == "" {
		pr = r.ReviewOf
	}
	if pr == "" {
		pr = r.SaidPR
	}
	// A project listed for its pull requests stands for the one of them
	// that has this step, whatever its session last spoke of.
	if r.Raised {
		for _, k := range kids {
			if k.Kind == "github" && needsUser(k.Level) && stepOf(k, nil, "") == step {
				return k.PR
			}
		}
	}
	return pr
}

// doCommand is the ws command that carries out a step for a row, nil when
// there is none (a reminder, or a row with nothing to open).
func doCommand(step string, r row, kids []row) []string {
	name, pr := target(r), stepPR(step, r, kids)
	switch {
	case step == "post" && r.Tracker && r.Workspace != "" && !filepath.IsAbs(r.Workspace):
		// An update for the tracker is all it has to post: that goes by
		// workspace, whatever pull request the row is about.
		return []string{"post", r.Workspace}
	case step == "post" && pr != "":
		return []string{"post", pr}
	case step == "push" && r.Workspace != "" && !filepath.IsAbs(r.Workspace):
		return []string{"push", r.Workspace}
	case step == "ci" && pr != "":
		return []string{"ci", pr}
	case step == "merge" && pr != "":
		return []string{"web", pr}
	case (step == "review" || step == "fix") && pr != "":
		return []string{"review", pr}
	case r.Kind == "job" && controlJob(r):
		// A job of the control session's: answered in that session.
		return []string{"control"}
	case step == "remind" || name == "":
		return nil
	}
	return []string{"open", name}
}

// restateRows are the sessions to ask to say their status again: running
// in a sandbox, blocked or with something to review, and either not
// having said which step that leaves the user, or having staged a post or
// a push without the brief and the risk tier that go with it (noBrief).
// With names, only those among them.
func restateRows(rs []row, names []string) []row {
	var out []row
	for _, r := range rs {
		if r.Kind == "github" || r.Sandbox == "" || hostHolder(r.Sandbox) || (r.Do != "" && !noBrief(r)) {
			continue
		}
		// One the user has answered already on GitHub has nothing left to
		// post: said again, it would come back into the list.
		if r.Reviewed != "" {
			continue
		}
		if r.Declared != "blocked" && r.Declared != "review" {
			continue
		}
		// What it said still stands: asked while it shows something else
		// (a turn running, a question on screen), it would be interrupted.
		if r.Eff != r.Declared {
			continue
		}
		if len(names) > 0 && !slices.Contains(names, r.Sandbox) && !slices.Contains(names, r.Workspace) {
			continue
		}
		out = append(out, r)
	}
	return out
}

// actionRank is a step's place in the Inbox's order; one ws does not know
// goes last, with "look".
func actionRank(a string) int {
	if i := slices.IndexFunc(inboxActions, func(x [2]string) bool { return x[0] == a }); i >= 0 {
		return i
	}
	return len(inboxActions) - 1
}

// deskOnly reports whether a step needs the terminal. None does now: what
// is posted or pushed is shown and confirmed on the phone as well
// (serve.go, act). Kept for a step that may need the desk again.
func deskOnly(step string) bool { return false }

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// phoneStep is what the phone says of a row's step: what to do about it
// from there, or that it waits for the desk.
func phoneStep(step, name string) string {
	switch step {
	case "post":
		return "A review, replies or an update are staged. See each and post it below, or at the desk: ws do " + name
	case "push":
		return "Work is ready to commit and push. See it and confirm below, or at the desk: ws do " + name
	case "decide":
		return "It waits for your answer: write it below."
	case "fix":
		return "Comments or failing CI on your pull request: Review round hands it to its session."
	case "review":
		return "A review nobody has started: Review round hands it to a session."
	case "merge":
		return "Ready to merge or approve: Open on GitHub."
	case "ci":
		return "Its CI needs you. At the desk, ws do " + name + " runs its failed jobs again, and asks before it approves runs that wait."
	case "read":
		return "It has something for you to read: see its last message below."
	}
	return ""
}

// actionHint is what Enter does for a step.
func actionHint(a string) string {
	return inboxActions[actionRank(a)][1]
}

// stagedIn reports whether a workspace holds something for `ws post`: a
// staged review not yet created, or a file of replies.
var stagedIn memo[bool]

func hasStaged(dir string) bool { return stagedForGitHub(dir) || offersLinear(dir) }

// stagedForGitHub is hasStaged without what is drafted for the tracker.
func stagedForGitHub(dir string) bool {
	return stagedIn.get(dir, 10*time.Second, func() bool {
		// Replies not yet posted: one posted stays in its file.
		if len(openDrafts(dir, "")) > 0 {
			return true
		}
		reviews, _ := filepath.Glob(filepath.Join(dir, "pr*review*"))
		for _, d := range reviews {
			if fi, err := os.Stat(d); err == nil && fi.IsDir() && !reviewSettled(d) {
				return true
			}
		}
		return false
	})
}

// stepOf is the user's step for a row that needs them: what its session
// said (ws status --do), else what ws can work out, so the list is right
// for sessions that have not said and for rows with none.
func stepOf(r row, kids []row, root string) string {
	// A session that said "post" before the user posted it all has nothing
	// left to post, whatever its status still says: the step is worked out
	// again, and is no posting.
	said := r.Do
	if said == "post" && root != "" && r.Kind != "github" && r.Workspace != "" && !filepath.IsAbs(r.Workspace) && !r.Staged && !hasStaged(filepath.Join(root, r.Workspace)) {
		said = ""
	}
	// A push with nothing named to push cannot be carried out, whoever
	// says it: the step is worked out from what there is.
	if said == "push" && len(r.Push) == 0 && r.Kind != "github" {
		said = ""
	}
	switch {
	case r.Kind == "reminder":
		return "remind"
	case said != "":
		return said
	case r.Eff == "asking" || r.State == "waiting" || r.Stage == "Claude has a question":
		return "decide"
	case r.Kind == "github" && r.Back && backStep(kids, root) != "":
		// Back for what its session asks: the step is the session's,
		// said or not (a question with no step is one to answer).
		return backStep(kids, root)
	case r.Staged || slices.ContainsFunc(kids, func(k row) bool { return k.Staged }):
		return "post"
	case r.Kind != "github" && r.Workspace != "" && !filepath.IsAbs(r.Workspace) && root != "" && hasStaged(filepath.Join(root, r.Workspace)):
		return "post"
	case r.Raised:
		// A project listed for its pull requests: the step is theirs, the
		// most pressing first.
		best := "look"
		for _, k := range kids {
			if k.Kind == "github" && needsUser(k.Level) {
				if s := stepOf(k, nil, root); actionRank(s) < actionRank(best) {
					best = s
				}
			}
		}
		return best
	case r.Kind == "github" && (r.State == "ci-fail" || r.State == "reply"):
		// On the user's own pull request: its session's to deal with.
		return "fix"
	case r.Kind == "github" && (r.Stage == "not started" || r.Stage == "nothing staged" || (r.Stage == "" && (r.State == "review" || r.State == "re-review"))):
		return "review"
	}
	return "look"
}

// leadIn matches what a session's line often starts with, naming again what
// the row already names: "dapr/dapr#123: ", "PR 122 (codeql bump): ".
var leadIn = regexp.MustCompile(`^(?:(?:[\w./-]*#\d+|PR \d+|\d{3,6})(?: \([^)]{0,40}\))?(?:,? (?:and )?)?)+:\s+`)

// gist is a row's reason in a few words, for one line of the Inbox.
func gist(r row, kids []row) string {
	text := r.Line
	// A project listed for its pull requests is listed for those, not for
	// what its session said (as why has it).
	if r.Note != "" || text == "" || r.Raised {
		text = why(r, kids)
	}
	text = strings.Join(strings.Fields(text), " ")
	return leadIn.ReplaceAllString(text, "")
}

// projectFor is the project a row's work is part of, for a row that is not
// the project's own: a task of it, a pull request its waves name, or a
// pull request reviewed by one of its tasks.
func projectFor(r row, kids []row) string {
	switch {
	case r.TaskOf != "":
		return r.TaskOf
	case r.Project != "" && r.Project != r.Name():
		return r.Project
	}
	for _, k := range kids {
		if k.TaskOf != "" {
			return k.TaskOf
		}
	}
	return ""
}

// inboxSegs is what an Inbox line says after the name: the project the
// work is part of, then where it stands.
func inboxSegs(r row, kids []row, step string) []seg {
	segs := []seg{{gist(r, kids), ""}}
	if risk, _ := stagedBy(r, kids, step); risk != "" {
		segs = append([]seg{{risk + " risk", riskColour(risk)}}, segs...)
	}
	if tag := priTag(r); tag != "" {
		segs = append([]seg{{tag, priColour(r.Pri)}}, segs...)
	}
	if p := projectFor(r, kids); p != "" {
		segs = append([]seg{{p, magenta}}, segs...)
	}
	return segs
}

// inbox is the to-do list: the rows that need the user, one line each, in
// the order to take them, each starting with the step it is.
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
	acts := map[int]string{}
	// In groups (groups.go): each row's group, and its reason.
	group := map[int]int{}
	segsOf := func(i int) []seg { return inboxSegs(rs[i], kidsOf(rs, rs[i]), acts[i]) }
	if s.groups {
		reason := map[int][]seg{}
		plainSegs := segsOf
		segsOf = func(i int) []seg {
			if _, ok := reason[i]; !ok {
				g, why, detail := inboxGroup(rs[i], kidsOf(rs, rs[i]), acts[i], false, s.now)
				group[i], reason[i] = g, groupSegs(why, detail)
			}
			return append(slices.Clone(reason[i]), plainSegs(i)...)
		}
	}
	nameW, tagW, ageW, actW := 0, 0, 0, 0
	for i, r := range rs {
		if (r.Parent != "" && leads[r.Parent]) || !needsUser(r.Level) {
			continue
		}
		top = append(top, i)
		acts[i] = stepOf(r, kidsOf(rs, r), s.root)
		actW = max(actW, len(acts[i]))
		nameW = max(nameW, len([]rune(r.Name())))
		tagW = max(tagW, len([]rune(plainTag(segsOf(i)))))
		ageW = max(ageW, len(ago(s.now.Sub(r.since()))))
	}
	// By priority, then what frees the most other work, then by step and
	// the one that has waited longest.
	slices.SortStableFunc(top, func(a, b int) int {
		// Its group first, where the Inbox is in groups.
		if d := group[a] - group[b]; d != 0 {
			return d
		}
		// The more pressing first, and among those what frees the most
		// other work. The step and the wait order what is left.
		if d := priRank(rs[a].Pri) - priRank(rs[b].Pri); d != 0 {
			return d
		}
		if d := rs[b].Unblocks - rs[a].Unblocks; d != 0 {
			return d
		}
		if d := actionRank(acts[a]) - actionRank(acts[b]); d != 0 {
			return d
		}
		// Within a step, what is quickest to clear first.
		ra, _ := stagedBy(rs[a], kidsOf(rs, rs[a]), acts[a])
		rb, _ := stagedBy(rs[b], kidsOf(rs, rs[b]), acts[b])
		if d := riskRank(ra) - riskRank(rb); d != 0 {
			return d
		}
		return rs[a].since().Compare(rs[b].since())
	})
	if s.groups && len(top) > 0 {
		groups := make([]int, 0, len(top))
		for _, i := range top {
			groups = append(groups, group[i])
		}
		lines[0] = s.groupHead(groups)
	}
	// What was dealt with today is said, so that a short list is seen to
	// be short for that, and how to get the last one back.
	if n := dealtToday(rs, s.now); n > 0 {
		lines[0] += s.paint(dim, fmt.Sprintf("  ·  %d dealt with today (u brings the last back)", n))
	}
	numW := len(fmt.Sprint(len(top)))
	nameW += actW + 2
	if room := s.width - numW - 1 - 2 - 2 - 2 - ageW; s.width > 0 && nameW+tagW > room {
		tagW = min(tagW, max(18, room-nameW))
		nameW = min(nameW, max(actW+2+12, room-tagW))
	}
	put(-1, "")
	if len(top) == 0 {
		put(-1, s.paint(bold+green, "Nothing needs you."))
		if s.animate {
			put(-1, "")
			for _, l := range animalLines(s.frame, min(s.width, 100), s.seed) {
				put(-1, s.paint(dim, l))
			}
		}
	}
	// On the phone nothing is posted or pushed (those take a y at a
	// terminal), so there the list is in two: what can be done from it,
	// then what waits for the desk.
	if s.phone {
		slices.SortStableFunc(top, func(a, b int) int {
			return btoi(deskOnly(acts[a])) - btoi(deskOnly(acts[b]))
		})
	}
	// In two only when something does wait for the desk.
	anyDesk := slices.ContainsFunc(top, func(i int) bool { return deskOnly(acts[i]) })
	for n, i := range top {
		if s.phone && anyDesk && (n == 0 || deskOnly(acts[i]) != deskOnly(acts[top[n-1]])) {
			if deskOnly(acts[i]) {
				put(-1, "AT THE DESK")
			} else {
				put(-1, "YOU CAN DO HERE")
			}
		}
		label := fmt.Sprintf("%-*s  %s", actW, acts[i], rs[i].Name())
		put(i, s.rowLine(i, rs[i], label, segsOf(i), fmt.Sprintf("%*d ", numW, n+1), nameW, tagW, ageW))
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
// workspace. In the order of the time column, the latest first. Done projects are left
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
	// By the time column, the latest first: the projects that moved most
	// recently are the ones in hand. The dot still says which need the user.
	slices.SortStableFunc(out, func(a, b row) int { return b.since().Compare(a.since()) })
	return out
}

// projectRows lists the rows of projectRowsOf: where each project is in its
// waves, its open pull requests, its session, and what needs the user.
func (s screen) projectRows(rs []row, footer []string) (lines []string, rowOf []int) {
	put := func(i int, text string) {
		lines, rowOf = append(lines, text), append(rowOf, i)
	}
	put(-1, s.head(rs))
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
	name := h.Workspace
	if name == "" {
		name = h.Name
	}
	_ = verifyLocked(path, func() error {
		st, err := loadState(path)
		if err != nil {
			return err
		}
		if st.Opened == nil {
			st.Opened = map[string]int64{}
		}
		st.Opened[name] = time.Now().UnixMilli()
		return st.save(path)
	})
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
	put(-1, s.head(rs))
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
	// Its priority first, normal as well: this is where projects are ranked.
	pri := priTag(r)
	if pri == "" {
		pri = priNormal
	}
	out := append([]seg{{pri, priColour(r.Pri)}, {wave, dim}, {fmt.Sprintf("%d open", v.Open), dim}}, tag(own, nil)...)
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

// partOf says what a row is to a project: 1 its manager (the project's
// own session), 2 a task, 3 one of its pull requests, 0 nothing.
func partOf(r row, project string) int {
	switch {
	case r.Kind != "github" && r.Workspace == project:
		return 1
	case r.TaskOf == project:
		return 2
	case r.Kind == "github" && r.Project == project:
		return 3
	}
	return 0
}

// projectTasks lists one project from the inside: its manager, its tasks
// and its pull requests, each a row to open.
func (s screen) projectTasks(rs []row, footer []string) (lines []string, rowOf []int) {
	put := func(i int, text string) {
		lines, rowOf = append(lines, text), append(rowOf, i)
	}
	head := s.project
	for _, v := range s.views {
		if v.Name == s.project && v.Goal != "" {
			head += ": " + v.Goal
		}
	}
	if s.width > 0 {
		head = short(head, s.width)
	}
	put(-1, s.paint(bold, head))
	// What can be merged now, and what waits on what: the order to land in.
	for _, v := range s.views {
		if v.Name != s.project {
			continue
		}
		for _, line := range linkLines(v.Links) {
			put(-1, s.paint(dim, line))
		}
		if v.Backlog > 0 {
			put(-1, s.paint(dim, fmt.Sprintf("Backlog: %s found and not given out yet", plural(v.Backlog, "thing"))))
		}
		if len(v.Landing.Ready) > 0 {
			l := "Ready to merge now: " + strings.Join(v.Landing.Ready, ", ")
			if s.width > 0 {
				l = short(l, s.width)
			}
			put(-1, s.paint(green, l))
		}
		for _, pr := range slices.Sorted(maps.Keys(v.Landing.WaitsOn)) {
			l := pr + " " + v.Landing.landText(pr)
			if s.width > 0 {
				l = short(l, s.width)
			}
			put(-1, s.paint(dim, l))
		}
	}
	if l := s.projectFlow(s.project); l != "" {
		if s.width > 0 {
			l = short(l, s.width)
		}
		put(-1, s.paint(dim, l))
	}
	nameW, tagW, ageW := 0, 0, 0
	tags := make([][]seg, len(rs))
	for i, r := range rs {
		tags[i] = tag(r, kidsOf(rs, r))
		nameW = max(nameW, len([]rune(r.Name())))
		tagW = max(tagW, len([]rune(plainTag(tags[i]))))
		ageW = max(ageW, len(ago(s.now.Sub(r.since()))))
	}
	if room := s.width - 2 - 2 - 2 - ageW; s.width > 0 && nameW+tagW > room {
		tagW = min(tagW, max(18, room-nameW))
		nameW = min(nameW, max(12, room-tagW))
	}
	titles := []string{"", "MANAGER", "TASKS", "PULL REQUESTS"}
	last := 0
	for i, r := range rs {
		if part := partOf(r, s.project); part != last {
			put(-1, "")
			put(-1, s.paint(dim, titles[part]))
			last = part
		}
		put(i, s.rowLine(i, r, r.Name(), tags[i], "", nameW, tagW, ageW))
	}
	if !slices.ContainsFunc(rs, func(r row) bool { return partOf(r, s.project) == 2 }) {
		put(-1, "")
		put(-1, s.paint(dim, "No tasks yet."))
	}
	put(-1, "")
	if !s.phone {
		put(-1, s.paint(dim, "enter opens a row · A all that is staged · esc back to the projects"))
	}
	for _, f := range footer {
		if s.width > 0 {
			f = short(f, s.width)
		}
		put(-1, s.paint(dim, f))
	}
	return lines, rowOf
}

// inTurn reports whether a row's session is working right now. By the
// session's own state, not the row's level: a project's row is raised to
// its most pressing pull request's level while its session works on.
func inTurn(r row) bool {
	if r.Kind == "github" || r.Kind == "reminder" || r.Kind == "account" {
		return r.Level == working
	}
	return r.State == "busy" || r.Eff == "working" || (r.Level == working && !r.Raised)
}

// workingOf are the rows a session is working on right now, the one that
// has worked longest first: that is the one to look in on.
func workingOf(rs []row) []row {
	var out []row
	for _, r := range rs {
		if inTurn(r) {
			out = append(out, r)
		}
	}
	slices.SortStableFunc(out, func(a, b row) int { return a.Since.Compare(b.Since) })
	return out
}

// workingRows lists what is being worked on now: one line each, with the
// project it is part of, what its session says it is doing, and for how
// long. rs are workingOf's.
func (s screen) workingRows(rs []row, footer []string) (lines []string, rowOf []int) {
	put := func(i int, text string) {
		lines, rowOf = append(lines, text), append(rowOf, i)
	}
	put(-1, s.paint(bold, fmt.Sprintf("%d working", len(rs))))
	if s.account != "" {
		put(-1, s.account)
	}
	put(-1, "")
	if len(rs) == 0 {
		put(-1, s.paint(dim, "No session is working right now."))
	}
	tags := make([][]seg, len(rs))
	nameW, tagW, ageW := 0, 0, 0
	for i, r := range rs {
		kids := kidsOf(rs, r)
		tags[i] = tag(r, kids)
		if p := projectFor(r, kids); p != "" {
			tags[i] = append([]seg{{p, magenta}}, tags[i]...)
		}
		nameW = max(nameW, len([]rune(r.Name())))
		tagW = max(tagW, len([]rune(plainTag(tags[i]))))
		ageW = max(ageW, len(ago(s.now.Sub(r.Since))))
	}
	if room := s.width - 2 - 2 - 2 - ageW; s.width > 0 && nameW+tagW > room {
		tagW = min(tagW, max(18, room-nameW))
		nameW = min(nameW, max(12, room-tagW))
	}
	for i, r := range rs {
		// The age is its session's: how long it has worked, whatever its
		// row was raised for.
		r.Raised = false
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

// noBrief reports whether a row has a post or a push staged for the user
// without the brief or the risk tier. Not when its pull request is over:
// what was staged for it has nothing left to say.
func noBrief(r row) bool {
	return (r.Do == "post" || r.Do == "push") && (r.Risk == "" || r.Brief == "") && r.PRState == ""
}

// restateAsk is what ws restate types into a row's session, in one line.
func restateAsk(r row) string {
	if noBrief(r) {
		return "[ws] What you staged for the user has no brief or risk tier. Write a short Markdown file at the top of your workspace (brief-<pull request or topic>.md) with four headings, a few lines each: `## What changed`, `## Why`, `## How it was checked` (what you ran and what it showed, and what you did not check), `## Look at first`. Then run exactly `ws status --brief <that file> --risk low|normal|high`, with nothing else on the line: it adds them to the status you last said, which stays as it is with its step, what to push and next step (`ws status --help` says which tier is which; when unsure, the higher). Its answer must name the tier and the brief, as in `(--do push, low risk, brief brief-x.md)`: if it shows only your status and its age, the `ws` in your sandbox is an older one that did nothing, so say so to the user and change nothing. Only if what you staged has gone out already or its pull request is over, say in full the status that is true now instead. Do nothing else: no other work, and do not commit, push or post."
	}
	return "[ws] Say your status again, with the step it leaves the user: run your last `ws status` once more with `--do` added (post, push, merge, ci, decide or read; `ws status --help` explains each). For work to commit and push, name it with `--push clone=<directory>,remote=<remote>,branch=<branch>,message=<file>`, writing the commit message to a file at the top of the workspace first. Keep `--next` and `--pr` if your status had them. With `--do post` or `--do push`, also give `--brief <file>` and `--risk low|normal|high`. Keep the line to a few words. Do nothing else: no other work, and do not commit or push."
}

// controlJob reports whether a background job's row is one of the control
// session's.
func controlJob(r row) bool {
	home, err := os.UserHomeDir()
	return err == nil && r.Kind == "job" && r.Workspace == controlDir(home)
}

// backStep is the step of the session under a pull request's row that
// needs the user, "" when none does or it has nothing of its own to do (a
// turn that ended without a word leaves the pull request's own step).
func backStep(kids []row, root string) string {
	_, s := backKid(kids, root)
	return s
}

// backKid is that session with its step.
func backKid(kids []row, root string) (row, string) {
	for _, k := range kids {
		if k.Kind != "github" && needsUser(k.Level) {
			if s := stepOf(k, nil, root); s != "" && s != "look" {
				return k, s
			}
		}
	}
	return row{}, ""
}
