package main

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// The interactive list: what `ws` shows on a terminal. The same screen as
// `ws -1` prints, kept current, with a selected row to act on. Every action
// runs the ws command the user could have typed, so the list has no rules of
// its own (one sandbox per workspace included).

type ui struct {
	w    world
	home string

	rs []row
	// How many items wait in the intake, for the label of its key.
	intake int
	gh     ghCache
	jobs   []job
	views  []projectView
	acct   string    // the live account's usage, for the top of the lists
	accs   []account // every account, for the accounts view
	// The account an Enter asked to switch to: a second Enter does it.
	confirm string
	warn    []string // workspaces left with two sandboxes
	now     time.Time

	sel      string // key of the selected row, which survives a refresh
	top      int    // first line shown
	width    int
	height   int
	all      bool   // list QUIET rows
	view     string // which list: see screen.view
	sessions bool   // only workspaces and sessions that need the user
	filter   string
	// The empty Inbox's animal: whether it shows, how far it has come and
	// whether its timer runs.
	calm      bool
	frame     int
	animating bool
	groups    bool // the Inbox in groups (the key inbox.groups)
	// Answering a menu from the list (the key inbox.answerMenus): whether
	// it is on, and the row whose answer the next key is.
	answerMenus bool
	answering   string
	// The menu that was shown when Enter was pressed, and when: the
	// answer is for that menu, and not after a while.
	answerMenu string
	answerAt   time.Time
	seed       uint64 // which animals come, picked anew each time ws is opened
	filtering  bool   // typing the filter
	help       bool   // the keys are shown
	note       string // the result of the last action
	lastDone   string // for undo
	lines      []string
	rowOf      []int    // per line, index into shown, or -1
	order      []string // keys of the selectable rows, as last listed
	shown      []row
	noPreview  bool   // the preview pane is hidden
	inProject  string // on the Projects tab: the project whose tasks are listed
	// The Working list (w) is laid over a view: back is the view it came
	// from, which w or esc returns to.
	back string
	// Where the cursor was when a command was run on its row, counted
	// from 1 (0: not held), and until when it is kept there. The row may
	// move once its step is done; the cursor stays for the next one.
	hold      int
	holdUntil time.Time
	// Rows snoozed with z, until when: shown so at once, and kept so
	// while ws snooze, which looks the row up first, is still running.
	snoozed    map[string]time.Time
	local      map[string]localMark // what a key just did to a row (snooze)
	refreshing bool
	reviewing  map[string]bool // pull requests with a `ws review` under way
	loading    bool            // a load is under way; the next tick waits for it
	loaded     bool
}

type (
	rowsMsg struct {
		rs    []row
		gh    ghCache
		views []projectView
		warn  []string
		now   time.Time
	}
	acctMsg     []account
	failMsg     string // the rows could not be read; no reload, which would fail the same way at once
	jobsMsg     []job
	noteMsg     string
	tickMsg     time.Time
	animMsg     struct{}
	reviewedMsg struct { // a `ws review` came back
		pr   string
		note noteMsg
	}
	fetchMsg struct {
		err   error
		quiet bool // fetched in the background, so no note
	}
)

// key identifies a row across refreshes.
func rowKey(r row) string {
	if r.SessionID != "" {
		return "s:" + r.SessionID
	}
	return r.Kind + ":" + r.Name()
}

func (m ui) Init() tea.Cmd {
	// The rows first: the slower lookups would only compete with them.
	return tea.Batch(m.load(), tick())
}

// animTick moves the empty Inbox's animal on a step.
func animTick() tea.Cmd {
	return tea.Tick(70*time.Millisecond, func(time.Time) tea.Msg { return animMsg{} })
}

func tick() tea.Cmd {
	return tea.Tick(2*time.Second, func(t time.Time) tea.Msg { return tickMsg(t) })
}

// load gathers the rows off the UI's thread. Background jobs are slow to
// list, so they come from their own, rarer command.
func (m ui) load() tea.Cmd {
	w, jobs := m.w, m.jobs
	return func() tea.Msg {
		now := time.Now()
		c, _ := loadGitHub()
		// The watcher's snapshot when there is one: instant.
		if s, ok := w.latest(now); ok {
			// With what the user did since that picture was taken.
			if st, err := loadState(w.statePath); err == nil {
				s.Rows = ownMarks(s.Rows, st, now)
			}
			return rowsMsg{rs: s.Rows, gh: c, views: s.Views, warn: s.Warn, now: now}
		}
		st, err := loadState(w.statePath)
		if err != nil {
			return failMsg(err.Error())
		}
		ps := loadProjects(w.root)
		hs := holders(w.root)
		rs := rows(w.root, ps, liveSessions(w.sessionsDir), jobs, hs, c, st, now)
		w.fill(rs)
		return rowsMsg{rs: rs, gh: c, views: withLinks(projectViews(ps, known(w.root, c), rs, st.Parked, now), shownLinks(w.root, st.Links)), warn: warnings(w.statePath, hs), now: now}
	}
}

// Background sessions and the account's usage are slow to ask for (the
// Claude CLI, the network), so they come on their own, about once a minute.
func (m ui) loadJobs() tea.Cmd {
	return tea.Batch(
		func() tea.Msg { return jobsMsg(blockedJobs()) },
		m.loadAccounts(usageEvery),
	)
}

// loadAccounts reads every Claude account's usage, from readings no older
// than maxAge.
func (m ui) loadAccounts(maxAge time.Duration) tea.Cmd {
	home := m.home
	return func() tea.Msg { return acctMsg(accounts{home: home, whois: tokenOwner}.list(maxAge)) }
}

// ws runs a ws command on the terminal, with the list put aside meanwhile.
func (m ui) ws(args ...string) tea.Cmd {
	self, err := exec.LookPath("ws")
	if err != nil {
		self, _ = os.Executable()
	}
	// What prints and exits would vanish with the list drawn back over it:
	// a page stays until Enter, and so does any command's error.
	script := `"$0" "$@" || { printf '\n[that failed; Enter to go back to ws] '; read -r _; }`
	// `do` among them: what it posts or pushes prints its outcome.
	if args[0] == "project" || args[0] == "view" || args[0] == "diff" || args[0] == "post" || args[0] == "push" || args[0] == "do" {
		script = `"$0" "$@"; printf '\n[Enter to go back to ws] '; read -r _`
	}
	cmd := exec.Command("sh", append([]string{"-c", script, self}, args...)...)
	return tea.ExecProcess(cmd, func(err error) tea.Msg {
		if err != nil {
			return noteMsg(fmt.Sprintf("ws %s: %s", strings.Join(args, " "), err))
		}
		return noteMsg("")
	})
}

// quiet runs a ws command that prints nothing worth a screen, and shows
// what it said.
func (m ui) quiet(done string, args ...string) tea.Cmd {
	return func() tea.Msg {
		self, err := exec.LookPath("ws")
		if err != nil {
			self, _ = os.Executable()
		}
		out, err := exec.Command(self, args...).CombinedOutput()
		// The status is one line: the last, which is the error or, with no
		// note given, what the command says it did.
		if lines := strings.Split(strings.TrimSpace(string(out)), "\n"); err != nil || done == "" {
			done = lines[len(lines)-1]
		}
		return noteMsg(done)
	}
}

// action is what a key does to the selected row: a ws command to show on the
// terminal (run), one to run out of sight (quiet, with the note to show
// after), or just a note when the key does not apply to the row.
type action struct {
	run   []string
	quiet []string
	// A priority to set, as name and level: written at once, so that a
	// second press starts from the first.
	set  []string
	note string
}

// target is the name `ws open`, `ws next` and the like take for a row.
func target(r row) string {
	switch {
	case r.Kind == "github":
		return r.PR
	case r.Sandbox != "":
		return r.Sandbox
	case r.Workspace != "" && !filepath.IsAbs(r.Workspace):
		return r.Workspace
	}
	return ""
}

func keyAction(key string, r row) action {
	name := target(r)
	// A review workspace's session stands for its pull request too, when the
	// pull request has no row of its own (marked done, or no longer waiting).
	pr := r.PR
	if pr == "" {
		pr = r.ReviewOf
	}
	// An intake item is no session: it is handed to control, or done.
	if r.Kind == "intake" {
		switch key {
		case "enter", "o":
			return action{quiet: []string{"intake", "give", r.Name()}, note: r.Name() + " handed to the control Claude: c goes to it"}
		case "d":
			return action{quiet: []string{"intake", "done", r.Name()}, note: "off the intake list: " + r.Name()}
		case "m":
			// Every item that came from the tracker at once, to be matched
			// to the work there is.
			return action{quiet: []string{"intake", "match"}, note: "the items from Linear handed to the control Claude to match to your work: c goes to it"}
		}
		return action{note: "an intake item: enter hands it to the control Claude, m has all from Linear matched to your work, d when it is dealt with"}
	}
	outside := fmt.Sprintf("%s runs in a plain terminal, outside ws: go to its window", r.Name())
	if r.Kind == "reminder" {
		outside = "a reminder: d when it is done, z to be reminded again in an hour"
	}
	switch key {
	// o is enter everywhere, and in the Inbox, where enter does the row's
	// step, the way to the session itself: to talk to it.
	case "enter", "o":
		if name == "" {
			return action{note: outside}
		}
		return action{run: []string{"open", name}}
	case "n":
		if r.Kind == "github" || name == "" {
			return action{note: "n asks a session for your next steps: pick a session or workspace row"}
		}
		return action{run: []string{"next", name}}
	case "R":
		if pr == "" {
			return action{note: "R hands a pull request to its session (a review, or on yours the comments and CI): pick a pull request or a review of one"}
		}
		return action{quiet: []string{"review", pr}}
	case "v", "f", "P":
		if pr == "" {
			return action{note: "v, f and P are for a pull request (P also pushes a row that has a commit ready): pick a pull request or a review of one"}
		}
		return action{run: []string{map[string]string{"v": "view", "f": "diff", "P": "post"}[key], pr}}
	case "b":
		if pr == "" {
			return action{note: "b opens a pull request in the browser: pick a pull request or a review of one"}
		}
		return action{quiet: []string{"web", pr}, note: "opened " + pr + " in the browser"}
	case "A":
		// All that a project's tasks staged, in one sitting (batch.go).
		project := r.TaskOf
		if project == "" {
			project = r.Project
		}
		if project == "" {
			return action{note: "A goes through all that a project's tasks staged: pick a project, or a row of one"}
		}
		return action{run: []string{"do", "--staged", project}}
	case "p":
		if r.Project == "" {
			return action{note: r.Name() + " is not part of a project"}
		}
		return action{run: []string{"project", r.Project}}
	case "d":
		if r.Kind == "reminder" { // done removes it; there is nothing to undo
			return action{quiet: []string{"done", r.Name()}, note: "reminder removed: " + r.Name()}
		}
		k := r.Name()
		if r.Kind != "github" {
			k = r.Workspace
		}
		return action{quiet: []string{"done", k}, note: "done: " + k + " (u to undo)"}
	case "+", "-", "=":
		if r.Kind == "reminder" || r.Kind == "account" {
			return action{note: "+ and - set what comes first, for a project, a session or a pull request: pick one"}
		}
		// On a project's own row the whole project; on any other, that row.
		name := r.Name()
		if r.Lead && r.Project != "" {
			name = r.Project
		}
		to := "auto"
		if key != "=" {
			at := priRank(r.Pri) + map[string]int{"+": -1, "-": 1}[key]
			if at < 0 || at >= len(priLevels) {
				return action{note: name + " is " + r.Pri + " already"}
			}
			to = priLevels[at]
		}
		note := name + " is " + to + " now (= leaves it to ws)"
		if to == "auto" {
			note = name + ": what comes first is left to ws"
		}
		return action{set: []string{name, to}, note: note}
	case "W":
		if r.Kind == "reminder" || r.Kind == "account" {
			return action{note: "W sets a pull request or a session to wait for GitHub: pick one"}
		}
		if r.Waits {
			return action{quiet: []string{"wait", "--off", r.Name()}, note: r.Name() + " is yours to act on again"}
		}
		return action{quiet: []string{"wait", r.Name()}, note: r.Name() + " waits for GitHub: it comes back when something happens there (W again takes that back)"}
	case "z":
		return action{quiet: []string{"snooze", r.Name()}, note: "snoozed " + r.Name() + " for 1h"}
	}
	return action{}
}

// snooze shows the rows snoozed from this list as snoozed, for the short
// while until what ws reads says so itself. After that the rows are left
// as read, so that a snooze taken back elsewhere shows.
func (m ui) snooze(rs []row, now time.Time) []row {
	if len(m.snoozed) == 0 && len(m.local) == 0 {
		return rs
	}
	out := make([]row, 0, len(rs))
	for _, r := range rs {
		until, ok := m.snoozed[r.Name()]
		if ok && r.SnoozedUntil.IsZero() && now.Before(until.Add(snoozeShown-time.Hour)) {
			r.Level, r.SnoozedUntil = quiet, until
		}
		// What another key did to the row, shown the moment it is pressed.
		mark, ok := m.local[r.Name()]
		if !ok && r.Kind != "github" && r.Workspace != "" {
			mark, ok = m.local[r.Workspace]
		}
		if ok && now.Sub(mark.at) < snoozeShown {
			switch {
			case mark.what == "done":
				continue
			case mark.what == "wait" && needsUser(r.Level):
				r.Level, r.Waits, r.Note = waiting, true, waitNote(mark.at, now)
			case mark.what == "unwait" && r.Waits:
				r.Level, r.Waits, r.Note = act, false, ""
			}
		}
		out = append(out, r)
	}
	return out
}

// localMark is what a key did to a row a moment ago, shown at once and
// until what ws reads says so itself.
type localMark struct {
	what string // done, wait, unwait
	at   time.Time
}

// mark notes what a key did to the named row and shows it now.
func (m *ui) mark(name, what string) {
	local := maps.Clone(m.local)
	if local == nil {
		local = map[string]localMark{}
	}
	for k, v := range local {
		if time.Since(v.at) > snoozeShown {
			delete(local, k)
		}
	}
	local[name] = localMark{what: what, at: time.Now()}
	m.local = local
	m.rs = m.snooze(m.rs, time.Now())
}

// holdFor is how long the cursor keeps its place after a command on its
// row: until the session and GitHub have been read again.
const holdFor = 30 * time.Second

// snoozeShown is how long a snooze from the list is shown before ws has
// recorded it.
const snoozeShown = 20 * time.Second

func (m ui) selected() (row, bool) {
	for _, r := range m.shown {
		if rowKey(r) == m.sel {
			return r, true
		}
	}
	return row{}, false
}

// move moves the selection by n rows among those on screen.
func (m *ui) move(n int) {
	if len(m.shown) == 0 {
		return
	}
	// In the order the screen lists them, a row counted once however many
	// lines it takes.
	order := m.order
	if len(order) == 0 {
		return
	}
	at := slices.Index(order, m.sel)
	if at < 0 {
		at = 0
	} else {
		at = min(max(at+n, 0), len(order)-1)
	}
	m.sel = order[at]
}

// render lays the screen out again from the rows and settings.
func (m *ui) render() {
	m.shown = m.shown[:0]
	for _, r := range m.rs {
		if m.sessions && m.view != "working" && (r.Kind == "github" || !needsUser(r.Level)) {
			continue
		}
		if !matches(m.filter, r.State+" "+r.Move, r.Name(), r.Project, projectFor(r, kidsOf(m.rs, r))) {
			continue
		}
		m.shown = append(m.shown, r)
	}
	if m.view == "working" {
		m.shown = workingOf(m.shown)
	} else if m.view == "projects" && m.inProject != "" {
		// Inside a project: its manager, its tasks and its pull requests.
		m.shown = slices.DeleteFunc(m.shown, func(r row) bool { return partOf(r, m.inProject) == 0 })
		slices.SortStableFunc(m.shown, func(a, b row) int { return partOf(a, m.inProject) - partOf(b, m.inProject) })
	} else if m.view == "projects" {
		// A row per project, also those with nothing on the list.
		// Filtered as the other views are: by name, state, what its
		// session last said, and its goal.
		m.shown = slices.DeleteFunc(projectRowsOf(m.views, m.rs, m.all), func(r row) bool {
			goal := ""
			if i := slices.IndexFunc(m.views, func(v projectView) bool { return v.Name == r.Project }); i >= 0 {
				goal = m.views[i].Goal
			}
			return !matches(m.filter, r.State+" "+r.Move+" "+goal, r.Name())
		})
	}
	var accs []account
	if m.view == "accounts" {
		for _, a := range m.accs {
			if matches(m.filter, a.Email, a.Name) {
				accs = append(accs, a)
			}
		}
		// The live one first: it is the one being used up.
		slices.SortStableFunc(accs, func(a, b account) int {
			switch {
			case a.Live == b.Live:
				return 0
			case a.Live:
				return -1
			}
			return 1
		})
		m.shown = accountRowsOf(accs)
	}
	var recent []recency
	if m.view == "recents" {
		st, _ := loadState(m.w.statePath)
		m.shown, recent = recentRows(m.shown, st.Opened)
	}
	if m.view == "intake" {
		l, _ := loadIntake(m.w.statePath)
		m.shown = intakeRows(l)
	}
	if m.view == "reminders" {
		m.shown = reminderRows(m.shown)
	}
	if m.view == "dev" {
		m.shown = slices.DeleteFunc(slices.Clone(m.shown), func(r row) bool { return r.Sandbox != devName })
	}
	listW, listH, _, _ := m.split()
	s := screen{recent: recent, now: m.now, colour: true, width: listW, all: m.all, account: short(m.acct, max(listW, 20)), selected: true, sel: -1, accounts: accs, root: m.w.root}
	if m.view == "accounts" {
		s.account = "" // the whole view is the accounts
	}
	// Rows grouped under a listed one are part of it, not rows to select.
	leads := map[string]bool{}
	for _, r := range m.shown {
		if r.Lead {
			leads[r.Name()] = true
		}
	}
	listed := func(r row) bool {
		switch m.view {
		case "progress": // a scoreboard: nothing in it is a row
			return false
		case "projects", "accounts", "recents", "reminders", "dev", "working", "intake":
			return true
		case "inbox":
			return (r.Parent == "" || !leads[r.Parent]) && needsUser(r.Level)
		}
		// The grouped view lists a project's pull requests beneath it.
		return (r.Parent == "" || !leads[r.Parent] || (m.view == "tree" && r.Kind == "github")) && (r.Level != quiet || m.all)
	}
	s.view, s.views = m.view, m.views
	// Nothing in the Inbox: an animal crosses it, moved by its own timer.
	m.calm = m.loaded && m.view == "inbox" && m.filter == "" && !slices.ContainsFunc(m.shown, listed)
	s.animate, s.frame, s.seed = m.calm, m.frame, m.seed
	s.groups = m.groups
	s.project = m.inProject
	s.progress = progressOf(m.w.statePath, m.now)
	if m.view == "tree" {
		s.views = nil
		// Without the rows a filter hid, a project's header says nothing.
		for _, v := range m.views {
			if (m.filter == "" && !m.sessions) || slices.ContainsFunc(m.shown, func(r row) bool { return r.Project == v.Name }) {
				s.views = append(s.views, v)
			}
		}
	}
	if m.sel == "" || !slices.ContainsFunc(m.shown, func(r row) bool { return rowKey(r) == m.sel && listed(r) }) {
		// The row left the list (done, snoozed): take the one that was below
		// it, else the nearest above, so the cursor stays where it was.
		at := slices.Index(m.order, m.sel)
		m.sel = ""
		still := func(k string) bool {
			return slices.ContainsFunc(m.shown, func(r row) bool { return rowKey(r) == k && listed(r) })
		}
		if at >= 0 {
			above := slices.Clone(m.order[:at])
			slices.Reverse(above)
			near := append(slices.Clone(m.order[at+1:]), above...)
			if i := slices.IndexFunc(near, still); i >= 0 {
				m.sel = near[i]
			}
		}
	}
	if m.view == "" {
		s.projects = projectTable(m.views, s)
	}
	s.next = nextLine(m.rs, m.now)
	for range 2 {
		s.sel = slices.IndexFunc(m.shown, func(r row) bool { return rowKey(r) == m.sel })
		m.lines, m.rowOf = s.layout(m.shown, m.warn)
		m.order = m.order[:0]
		for _, i := range m.rowOf {
			// A row may take more than one line.
			if i < 0 {
				continue
			}
			if k := rowKey(m.shown[i]); len(m.order) == 0 || m.order[len(m.order)-1] != k {
				m.order = append(m.order, k)
			}
		}
		// Back from a command: the cursor stays at its place in the list,
		// whatever row is there now, not with the row it was on.
		if m.hold > 0 && !m.holdUntil.IsZero() && time.Now().After(m.holdUntil) {
			m.hold = 0
		}
		if m.hold > 0 && len(m.order) > 0 {
			if want := m.order[min(m.hold, len(m.order))-1]; want != m.sel {
				m.sel = want
				continue
			}
		}
		if m.sel != "" || len(m.order) == 0 {
			break
		}
		m.sel = m.order[0] // nothing selected: the first row on screen
	}

	// Keep the selected line in view, with the headings above it when the
	// selection is near the top.
	body := listH
	at := slices.Index(m.rowOf, s.sel)
	last := at // the row's last line, when it takes several
	for last >= 0 && last+1 < len(m.rowOf) && m.rowOf[last+1] == s.sel {
		last++
	}
	switch {
	case at < 0 || len(m.lines) <= body:
		m.top = 0
	case at < m.top+1:
		m.top = max(0, at-1)
	case last >= m.top+body:
		m.top = last - body + 1
	}
	if at >= 0 && at < body {
		m.top = 0
	}
}

// Update handles a message, and sets the empty Inbox's animal going the
// moment the Inbox is found empty, not at the next round.
func (m ui) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	next, cmd := m.update(msg)
	n, ok := next.(ui)
	if !ok || !n.calm || n.animating {
		return next, cmd
	}
	n.animating = true
	if n.seed == 0 {
		// Already in view: it does not have to walk in from the edge.
		n.seed, n.frame = rand.Uint64()|1, animalStart
		n.render()
	}
	return n, tea.Batch(cmd, animTick())
}

func (m ui) update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
	case rowsMsg:
		// The redesign's keys, read once for each refresh (try.go).
		cfg := loadConfig()
		m.groups, m.answerMenus = cfg.Inbox.Groups, cfg.Inbox.AnswerMenus
		if l, err := loadIntake(m.w.statePath); err == nil {
			m.intake = len(l.Items)
		}
		first := !m.loaded
		m.loading, m.loaded = false, true
		if first {
			m.rs, m.gh, m.views, m.warn, m.now = m.snooze(msg.rs, msg.now), msg.gh, msg.views, msg.warn, msg.now
			m.render()
			return m, m.loadJobs()
		}
		m.rs, m.gh, m.views, m.warn, m.now = m.snooze(msg.rs, msg.now), msg.gh, msg.views, msg.warn, msg.now
	case acctMsg:
		m.accs, m.acct = msg, accountLine(msg, screen{colour: true})
		if m.view == "accounts" && strings.HasPrefix(m.note, "reading ") {
			m.note = ""
		}
	case jobsMsg:
		m.jobs = msg
	case failMsg:
		m.loading, m.loaded, m.note = false, true, string(msg)
	case reviewedMsg:
		reviewing := maps.Clone(m.reviewing)
		delete(reviewing, msg.pr)
		m.reviewing = reviewing
		return m.Update(msg.note)
	case noteMsg:
		m.note = string(msg)
		// Its line replaced the menu's: the next key answers nothing.
		m.answering = ""
		if m.hold > 0 {
			m.holdUntil = time.Now().Add(holdFor)
		}
		m.render()
		// Back from a command, which may have merged or reviewed something:
		// read GitHub again rather than wait for the watcher's next fetch.
		if !m.refreshing && time.Since(m.gh.Fetched) > 15*time.Second {
			m.refreshing = true
			return m, tea.Batch(m.load(), func() tea.Msg { _, err := refreshGitHub(); return fetchMsg{err: err, quiet: true} })
		}
		return m, m.load()
	case fetchMsg:
		m.refreshing = false
		if !msg.quiet {
			m.note = "GitHub refreshed"
		}
		if msg.err != nil {
			m.note = "GitHub not refreshed: " + msg.err.Error()
		}
		m.render()
		return m, m.load()
	case animMsg:
		if !m.calm {
			m.animating = false
			return m, nil
		}
		m.frame++
		m.render()
		return m, animTick()
	case tickMsg:
		cmds := []tea.Cmd{tick()}
		if !m.loading {
			m.loading = true
			cmds = append(cmds, m.load())
		}
		if time.Time(msg).Second() < 3 { // about once a minute
			cmds = append(cmds, m.loadJobs())
		}
		return m, tea.Batch(cmds...)
	case tea.MouseMsg:
		m.hold = 0
		if msg.Action != tea.MouseActionPress || m.help {
			break
		}
		switch msg.Button {
		case tea.MouseButtonWheelUp:
			m.move(-1)
		case tea.MouseButtonWheelDown:
			m.move(1)
		case tea.MouseButtonLeft:
			listW, listH, _, _ := m.split()
			if l := m.top + msg.Y - 1; msg.Y >= 1 && msg.Y <= listH && msg.X < listW && l >= 0 && l < len(m.rowOf) && m.rowOf[l] >= 0 {
				k := rowKey(m.shown[m.rowOf[l]])
				if k == m.sel { // a click on the selected row opens it
					return m.key("enter")
				}
				m.sel = k
			}
		}
	case tea.KeyMsg:
		// Typed text can arrive several characters at once (a paste, or
		// fast typing), which is not a key with a name.
		if m.filtering && (msg.Type == tea.KeyRunes || msg.Type == tea.KeySpace) {
			m.filter += string(msg.Runes)
			m.render()
			return m, nil
		}
		return m.key(msg.String())
	}
	m.render()
	return m, nil
}

func (m ui) key(k string) (tea.Model, tea.Cmd) {
	if k == "ctrl+c" {
		return m, tea.Quit
	}
	m.hold = 0 // any key lets the cursor go
	// With the keys shown, nothing may act on the row hidden behind them.
	if m.help {
		switch k {
		case "q":
			return m, tea.Quit
		case "?", "esc", "enter":
			m.help = false
		}
		m.render()
		return m, nil
	}
	if m.filtering {
		switch k {
		// Enter keeps the filter and hands the keys back to the rows.
		case "enter":
			m.filtering = false
		case "esc":
			m.filtering, m.filter = false, ""
		// The arrows move in what the filter has found so far, without
		// ending it: letters would be typed into it.
		case "up":
			m.move(-1)
		case "down":
			m.move(1)
		case "backspace":
			if r := []rune(m.filter); len(r) > 0 {
				m.filter = string(r[:len(r)-1])
			}
		default:
			if len([]rune(k)) == 1 {
				m.filter += k
			}
		}
		m.render()
		return m, nil
	}
	m.note = ""
	// On the Projects tab, Enter goes into a project: its manager, tasks
	// and pull requests, each opened with Enter from there. Esc goes back.
	if r, ok := m.selected(); m.view == "projects" && m.inProject == "" && k == "enter" && ok && r.Project != "" {
		m.inProject, m.sel, m.top = r.Project, "", 0
		m.render()
		return m, nil
	}
	if m.inProject != "" && (k == "esc" || k == "backspace" || k == "left" || k == "h") && m.filter == "" {
		was := m.inProject
		m.inProject, m.sel = "", ""
		m.render()
		if i := slices.IndexFunc(m.shown, func(r row) bool { return r.Project == was }); i >= 0 {
			m.sel = rowKey(m.shown[i])
			m.render()
		}
		return m, nil
	}
	// Answering a menu (answer.go): after Enter on a row whose session
	// shows one, the next key is its answer, a number of the menu, or
	// drops it. Before the digits that switch views.
	if was := m.answering; was != "" {
		m.answering = ""
		r, ok := m.selected()
		opts := pickable(r.Options)
		n := 0
		if len(k) == 1 && k[0] >= '1' && k[0] <= '9' {
			n = int(k[0] - '0')
		}
		switch {
		case time.Since(m.answerAt) > answerFor:
			m.note = "not answered: that was a while ago (Enter on the row again)"
		case !ok || rowKey(r) != was || r.OptionsOf == "" || optionsHash(r.Options) != m.answerMenu:
			m.note = "not answered: its menu changed"
		case n == 0 || !slices.ContainsFunc(opts, func(o option) bool { return o.N == n }):
			m.note = "not answered"
		default:
			m.note = fmt.Sprintf("answering %s with %d...", r.Name(), n)
			m.render()
			return m, m.quiet(fmt.Sprintf("%s: answered with %d", r.Name(), n), "__opt", r.OptionsOf, k, m.answerMenu)
		}
		m.render()
		return m, nil
	}
	if r, ok := m.selected(); ok && k == "enter" && m.answerMenus && r.OptionsOf != "" && len(pickable(r.Options)) > 0 {
		m.answering, m.answerMenu, m.answerAt = rowKey(r), optionsHash(r.Options), time.Now()
		m.note = optionsHint(r.Options)[len("Enter, then "):] + "   (a number answers; any other key cancels; o opens it)"
		m.render()
		return m, nil
	}
	// Any key but the Enter that confirms it drops a pending switch.
	confirming := m.confirm
	m.confirm = ""
	var cmd tea.Cmd
	// In the Dev view, Enter opens the dev window, started if need be.
	if k == "enter" && m.view == "dev" {
		k = "D"
	}
	switch k {
	case "q", "ctrl+c":
		return m, tea.Quit
	case "esc":
		if (m.view == "working" || m.view == "intake") && m.filter == "" && !m.help {
			m.view, m.sel, m.top = m.back, "", 0
		}
		m.filter, m.help = "", false
	case "?":
		m.help = !m.help
	case "up", "k":
		m.move(-1)
	case "down", "j":
		m.move(1)
	case "pgup":
		m.move(-10)
	case "pgdown":
		m.move(10)
	case "home", "g":
		m.move(-1 << 20)
	case "end", "G":
		m.move(1 << 20)
	case " ", "space":
		m.noPreview = !m.noPreview
	case "a":
		m.all = !m.all
	case "tab", "shift+tab", "1", "2", "3", "4", "5", "6", "7", "8", "9":
		at := max(0, slices.IndexFunc(uiViews, func(v [2]string) bool { return v[0] == m.view }))
		switch k {
		case "tab":
			at = (at + 1) % len(uiViews)
		case "shift+tab":
			at = (at + len(uiViews) - 1) % len(uiViews)
		default:
			at = int(k[0] - '1')
		}
		m.view, m.note, m.inProject = uiViews[at][0], "", ""
		// Remembered for the next run, and for ws -1.
		if st, err := loadState(m.w.statePath); err == nil {
			st.View = m.view
			if err := st.save(m.w.statePath); err != nil {
				m.note = "view not remembered: " + err.Error()
			}
		}
	case "i":
		// What came in and is not dealt with yet, over whatever view this
		// is; i or esc goes back to it.
		if m.view == "intake" {
			m.view = m.back
		} else {
			if m.view != "working" {
				m.back = m.view
			}
			m.view, m.inProject = "intake", ""
		}
		m.sel, m.top = "", 0
	case "w":
		// What is being worked on now, over whatever view this is; w or
		// esc goes back to it.
		if m.view == "working" {
			m.view = m.back
		} else {
			if m.view != "intake" {
				m.back = m.view
			}
			m.view, m.inProject = "working", ""
		}
		m.sel, m.top, m.note = "", 0, ""
	case "s":
		m.sessions = !m.sessions
	case "/":
		m.filtering = true
	case "t":
		// A shell on the host in the row's directory: for diffs, commits and
		// pushes, which the sandbox is not for. Exiting it comes back here.
		r, ok := m.selected()
		name := target(r)
		if r.Kind != "github" && r.Workspace != "" {
			name = r.Workspace
		}
		dir, err := pathOf(m.w, name)
		if !ok || name == "" || err != nil {
			if dir = r.Workspace; !filepath.IsAbs(dir) {
				m.note = "no directory for this row yet"
				if err != nil {
					m.note = err.Error()
				}
				break
			}
		}
		shell := os.Getenv("SHELL")
		if shell == "" {
			shell = "/bin/sh"
		}
		c := exec.Command(shell)
		c.Dir = dir
		c.Env = append(os.Environ(), "WS_SHELL="+filepath.Base(dir))
		cmd = tea.ExecProcess(c, func(error) tea.Msg { return noteMsg("") })
	case "c":
		cmd = m.ws("control")
	case "D":
		cmd = m.ws("dev")
	case "H":
		cmd = m.ws("gh")
	case "r":
		if m.view == "accounts" {
			m.note, cmd = "reading usage...", m.loadAccounts(time.Second)
			break
		}
		if !m.refreshing {
			m.refreshing, m.note = true, "refreshing GitHub..."
			cmd = func() tea.Msg { _, err := refreshGitHub(); return fetchMsg{err: err} }
		}
	case "u":
		if m.lastDone == "" {
			// Nothing marked done here: the row last dealt with from
			// the Inbox comes back (handled.go), if there is one.
			cmd = m.quiet("", "undone", "--last")
		} else {
			if _, ok := m.local[m.lastDone]; ok {
				local := maps.Clone(m.local)
				delete(local, m.lastDone)
				m.local = local
			}
			cmd, m.lastDone = m.quiet("back: "+m.lastDone, "undone", m.lastDone), ""
		}
	default:
		r, ok := m.selected()
		if !ok {
			break
		}
		if r.Kind == "account" {
			acc, _ := m.account(r.Workspace)
			switch {
			case k != "enter":
				m.note = "an account: enter switches to it, r reads the usage again"
			case acc.Live:
				m.note = r.Workspace + " is already the live login"
			case acc.Name == "":
				m.note = "this login is not saved: ws account save <name>"
			case confirming != r.Workspace:
				// It changes the login of every session: asked for twice.
				m.confirm = r.Workspace
				m.note = "Enter again to make " + r.Workspace + " the login for all sessions (any other key cancels)"
			default:
				m.note = "switching to " + r.Workspace + "..."
				cmd = tea.Sequence(m.quiet(r.Workspace+" is now the login for every session", "account", "use", r.Workspace), m.loadAccounts(time.Second))
			}
			break
		}
		// A project's session stands for the pull request of its current
		// wave, when that is a single one: the review it is working on.
		if r.Kind != "github" && r.ReviewOf == "" && r.Project != "" {
			r.ReviewOf = wavePR(m.views, r.Project)
		}
		a := keyAction(k, r)
		// P is "send what is ready" on any row, in any view: what was
		// drafted is posted, and what was prepared is committed and pushed,
		// each shown first and done after a y.
		if k == "P" {
			// A push only when the session named what to push: a step
			// ws worked out by itself leaves P posting, as it was.
			if step := stepOf(r, kidsOf(m.rs, r), m.w.root); (step == "push" && r.Do == "push" && len(r.Push) > 0) || (step == "post" && r.Tracker) {
				if run := doCommand(step, r, kidsOf(m.rs, r)); run != nil {
					a = action{run: []string{"do", rowKey(r)}}
				}
			}
		}
		// In the Inbox, Enter does the row's step (ws do), not only opens it.
		if k == "enter" && m.view == "inbox" {
			if run := doCommand(stepOf(r, kidsOf(m.rs, r), m.w.root), r, kidsOf(m.rs, r)); run != nil {
				a = action{run: []string{"do", rowKey(r)}}
			}
		}
		switch {
		case a.set != nil:
			m.note = a.note
			if err := setPriority(m.w.statePath, a.set[1], a.set[0]); err != nil {
				m.note = err.Error()
			} else if st, err := loadState(m.w.statePath); err == nil {
				m.rs = ownMarks(slices.Clone(m.rs), st, time.Now())
			}
		case a.run != nil:
			m.hold, m.holdUntil = slices.Index(m.order, m.sel)+1, time.Time{}
			cmd = m.ws(a.run...)
		case a.quiet != nil:
			// Shown now, not when the command has finished and the list
			// has been read again.
			switch {
			case a.quiet[0] == "done":
				m.mark(a.quiet[1], "done")
			case a.quiet[0] == "wait" && a.quiet[1] == "--off":
				m.mark(a.quiet[2], "unwait")
			case a.quiet[0] == "wait":
				m.mark(a.quiet[1], "wait")
			}
			if a.quiet[0] == "done" && r.Kind != "reminder" {
				m.lastDone = a.quiet[1]
			}
			if a.quiet[0] == "review" {
				// It may take a while (a checkout, a sandbox), and a second
				// one on the same pull request would trip over the first.
				pr := a.quiet[1]
				if m.reviewing[pr] {
					m.note = "still working on " + pr
					break
				}
				reviewing := maps.Clone(m.reviewing)
				if reviewing == nil {
					reviewing = map[string]bool{}
				}
				reviewing[pr] = true
				m.reviewing, m.note = reviewing, "ws review "+pr+" ..."
				inner := m.quiet(a.note, a.quiet...)
				cmd = func() tea.Msg { return reviewedMsg{pr: pr, note: inner().(noteMsg)} }
				break
			}
			if a.quiet[0] == "snooze" {
				// Off the list now, not when ws snooze has finished.
				snoozed := maps.Clone(m.snoozed)
				if snoozed == nil {
					snoozed = map[string]time.Time{}
				}
				snoozed[a.quiet[1]] = time.Now().Add(time.Hour)
				m.snoozed = snoozed
				m.rs = m.snooze(m.rs, time.Now())
			}
			cmd = m.quiet(a.note, a.quiet...)
		default:
			m.note = a.note
		}
	}
	m.render()
	return m, cmd
}

// uiViews are the lists tab cycles through, as screen.view and its title.
var uiViews = [][2]string{{"progress", "Progress"}, {"projects", "Projects"}, {"inbox", "Inbox"}, {"accounts", "Accounts"}, {"reminders", "Reminders"}, {"tree", "Grouped"}, {"recents", "Recents"}, {"", "Urgency"}, {"dev", "Dev"}}

const uiKeys = "tab, 1-9 view   w working   i intake   space preview  / filter   s sessions only   a quiet rows   r refresh   c control   H GitHub   ? keys   q quit"

const uiHelp = `
  enter, click   open the row: its sandbox (started if needed), or for a pull
                 request its Claude session, prepared if there is none.
                 Ctrl+\ in a sandbox comes back here. In the Inbox, enter
                 does the row's step instead (see tab below).
  o              open the row's Claude session, to talk to it: what enter
                 does outside the Inbox, and the way to the session in it
  t           a shell on the host in the row's directory (a pull request:
                 its clone), for diffs, commits and pushes; exit comes back
  n              ask the row's session for your exact next steps (ws next)
  v, f           view the pull request with comments and checks; its diff
  R              hand the pull request to its session, started if there is
                 none: on someone else's it stages its review for P; on yours
                 it goes through the review comments (replies drafted for P)
                 and then checks and fixes failing CI
  P              send what is ready. On a row with a commit prepared: show
                 the commit and its diff, then commit and push after your y
                 (ws push). Otherwise:
                 post what was drafted for the pull request, each after you
                 confirm: replies, and a staged review, which is created as a
                 draft only you see and opened in the browser to submit
  b              open the pull request in the browser
  p              the row's project: waves and pull requests
  d, u           done: hide the row (a pull request until new activity); undo
  z              snooze the row for an hour
  +, -           what comes first: raise or lower the priority (urgent, high,
                 normal, low) of the row, or of the whole project on a
                 project's own row. = leaves it to ws, which works one out
                 from Linear, from who waits on you and from what other work
                 waits on. "high~" is one ws worked out; the more pressing
                 are listed first
  W              wait for GitHub: you have done your part, and the row leaves
                 the Inbox until something happens on its pull request (a
                 review, a comment, CI, a merge) or its session has news.
                 W on a row that waits takes that back
  c              the control Claude
  D              the dev window: Claude on ws and this machine, with a shell
  H              GitHub dashboard (gh-dash)
  space          hide or show the preview of the selected row
  A              all that the row's project has staged, in one sitting: each
                 task's review, replies or push in the order of its waves,
                 the low-risk ones first, each shown and confirmed as P and
                 enter do it one by one (ws do --staged <project>)
  s              only workspaces and sessions that need you, no GitHub rows
  w              what is being worked on right now: every session in a turn,
                 the one that has worked longest first, with its project and
                 what it says it is doing. w or esc goes back to the view
  i              the intake: what came in and is not dealt with yet (issues
                 assigned to you, what sessions found, what you or control
                 added with ws intake add). enter hands an item to the
                 control Claude, d marks it done. i or esc goes back
  tab, 1-9       the view, which ws remembers, in this order: Progress (what
                 you cleared and merged today and this week, each project's
                 waves, and what was finished today), Projects (a row per
                 project: enter lists its manager, tasks and pull
                 requests, esc goes back, d marks one done), Inbox (the
                 list to work down: one line per step, what other people
                 wait on first, and enter does the step: posts what is
                 staged, commits and pushes after your y, opens the session
                 or the pull request), Accounts (each Claude account's
                 usage; enter twice switches every session to it, r reads
                 the usage again), Reminders (every reminder, the next due
                 first; d when done, z for an hour later; ws remind adds
                 one), Grouped (by project), Recents (everything, newest
                 first: what last changed or you last opened), Urgency
                 and Dev (the dev
                 window: enter opens it, started if need be)
  The mark a session's row starts with says what the session is doing:
  ▶ working, ? showing a question, ● at its prompt, ○ stopped. A stopped
  session was idle for long and holds no memory; it is started again,
  conversation carried on, when you open it or there is something for
  it (ws idle lists them). The first line counts them.

  a              also list quiet rows
  /              filter by text; esc clears
  r              fetch GitHub now
  j k, arrows, wheel, g G   move
  q              quit
`

func (m ui) View() string {
	if m.width == 0 {
		return ""
	}
	if !m.loaded {
		return "ws: reading sessions, projects and the GitHub inbox..."
	}
	if m.help {
		return bold + "ws keys" + reset + "\n" + uiHelp + "\n" + dim + "? or esc to go back" + reset
	}
	listW, body, prevW, prevH := m.split()
	var tabs []string
	for _, v := range uiViews {
		if v[0] == m.view {
			tabs = append(tabs, reverse+bold+" "+v[1]+" "+reset)
		} else {
			tabs = append(tabs, dim+" "+v[1]+" "+reset)
		}
	}
	// Nor is the intake: i lays it over any view.
	if label := fmt.Sprintf(" i Intake %d ", m.intake); m.view == "intake" {
		tabs = append(tabs, reverse+bold+label+reset)
	} else {
		tabs = append(tabs, dim+label+reset)
	}
	// The Working list is no tab of its own: w lays it over any view.
	if label := fmt.Sprintf(" w Working %d ", len(workingOf(m.rs))); m.view == "working" {
		tabs = append(tabs, reverse+bold+label+reset)
	} else {
		tabs = append(tabs, dim+label+reset)
	}
	end := min(len(m.lines), m.top+body)
	out := append([]string{}, m.lines[min(m.top, end):end]...)
	for len(out) < body {
		out = append(out, "")
	}
	if r, ok := m.selected(); ok && prevW > 0 {
		pv := preview(r, m.rs, m.views, m.gh.Mine, m.w.root, m.now, prevW, prevH)
		if prevH == body && listW < m.width { // side by side
			for i := range out {
				line := clip(out[i], listW)
				out[i] = line + strings.Repeat(" ", max(0, listW-visible(line))) + dim + " │ " + reset + pv[i]
			}
		} else { // below the list
			out = append(out, dim+strings.Repeat("─", m.width)+reset)
			out = append(out, pv...)
		}
	}
	status := m.note
	// A row whose session shows a menu says how to answer it from here.
	if r, ok := m.selected(); status == "" && ok && m.answerMenus && r.OptionsOf != "" {
		status = optionsHint(r.Options)
	}
	switch {
	case m.filtering:
		status = "filter: " + m.filter + "█  (arrows move, enter keeps it and frees the keys, esc clears)"
	case status == "" && m.filter != "":
		status = "filter: " + m.filter + "  (esc to clear)"
	case status == "" && m.sessions:
		status = "only workspaces and sessions that need you (s for everything)"
	case status == "" && m.view == "inbox":
		// What Enter will do for the row the cursor is on.
		if r, ok := m.selected(); ok {
			step := stepOf(r, kidsOf(m.rs, r), m.w.root)
			status = "Enter: " + actionHint(step)
			// Said for what Enter will really run: a post with no pull
			// request named only opens the session.
			if run := doCommand(step, r, kidsOf(m.rs, r)); run != nil && run[0] == "open" && step != "decide" && step != "read" && step != "look" {
				status = "Enter: open the session (it named no pull request for its " + step + ")"
			}
			// Where Enter does something else, how to reach the session.
			if run := doCommand(step, r, kidsOf(m.rs, r)); target(r) != "" && (run == nil || run[0] != "open") {
				status += "   ·   o: talk to its Claude session"
			}
		}
	}
	return strings.Join(tabs, " ") + "\n" + strings.Join(out, "\n") + "\n" + bold + short(status, m.width) + reset + "\n" + dim + short(uiKeys, m.width) + reset
}

// split divides the screen between the list and the preview of the selected
// row: side by side when it is wide, otherwise the preview below. A preview
// width of 0 means no preview.
func (m ui) split() (listW, listH, prevW, prevH int) {
	body := max(1, m.height-3) // less the tabs, the status and the keys
	switch {
	case m.noPreview || m.width < 60 || body < 12 || m.view == "accounts": // its rows say it all
		return m.width, body, 0, 0
	case m.width >= 140:
		listW = min(max(64, m.width*45/100), 84)
		return listW, body, m.width - listW - 3, body
	}
	prevH = max(6, body*2/5)
	return m.width, body - prevH - 1, m.width, prevH
}

// interactive runs the list until the user quits.
func interactive(w world, home string, all, sessions bool) error {
	m := ui{w: w, home: home, all: all, sessions: sessions, now: time.Now(), loading: true}
	if st, err := loadState(w.statePath); err == nil {
		m.view = st.View
	}
	_, err := tea.NewProgram(m, tea.WithAltScreen(), tea.WithMouseCellMotion()).Run()
	return err
}

// wavePR is the pull request of a project's current wave, when the wave
// names exactly one.
func wavePR(views []projectView, project string) string {
	for _, v := range views {
		if v.Name == project && v.Current > 0 && v.Current <= len(v.Waves) {
			if ps := v.Waves[v.Current-1].Pulls; len(ps) == 1 {
				return ps[0].PR
			}
		}
	}
	return ""
}

// matches reports whether a row passes the filter. Every word of the filter
// must be found: anywhere in the row's text, or loosely in one of its names,
// with the letters in order but not together ("wfprio" finds
// "wf-priority-fairness"). Only names match loosely: in a sentence the
// letters of almost any word turn up in order somewhere.
func matches(filter, text string, names ...string) bool {
	text = strings.ToLower(text + " " + strings.Join(names, " "))
word:
	for _, w := range strings.Fields(strings.ToLower(filter)) {
		if strings.Contains(text, w) {
			continue
		}
		for _, n := range names {
			if inOrder(w, strings.ToLower(n)) {
				continue word
			}
		}
		return false
	}
	return true
}

// inOrder reports whether the letters of w appear in s in that order.
func inOrder(w, s string) bool {
	for _, c := range w {
		i := strings.IndexRune(s, c)
		if i < 0 {
			return false
		}
		s = s[i+len(string(c)):]
	}
	return true
}

// account is the account a row of the accounts view stands for.
func (m ui) account(name string) (account, bool) {
	for _, a := range m.accs {
		if a.Name == name || (a.Name == "" && name == "(unsaved)") {
			return a, true
		}
	}
	return account{}, false
}
