package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// A session can sit on a screen nobody asked for: a menu of Claude Code's
// own ("Resume from summary"), an error at start. Claude Code reports it
// as waiting, like any question, or does not report it at all, so the row
// looks like one of many and what was staged behind it does not move.
//
// With the key stuck.detect on, the watcher says which rows are stuck:
// their screen contradicts what the session said of itself, and something
// waits behind it. Time never decides it. Nothing moves and nothing is
// notified: the row carries the evidence (ws --json, the preview), and
// each spell is written to a log, from which it can be counted how often
// ws was right before rows are moved on its word (stuck.move).

// stuckWord is what such a row is called.
const stuckWord = "Stuck"

// menuText is what the transcript gives for a session waiting with no
// question of its own asked: a menu or prompt nobody asked on purpose.
const menuText = "Waiting on a prompt or menu on its screen"

// stuck is the evidence on a stuck row.
type stuck struct {
	Screen string `json:"screen"` // the menu's question or the error, as its screen has it
	Says   string `json:"says"`   // what the session last said of itself
	Behind string `json:"behind"` // what waits behind it
}

// stuckWatch is the watcher's: the screens it read, and the spells open.
type stuckWatch struct {
	root    string
	logPath string
	// read gives a sandbox's screen, and staged whether a workspace holds
	// something staged for the user: variables, so that tests need
	// neither tmux nor a workspace.
	read   func(sandbox string) (string, error)
	staged func(ws string) bool
	seen   map[string]screenRead
	open   map[string]stuckEvent // by session: the spell it is in, as it was logged
	loaded bool
	// Also read the menus on those screens, for answering them from the
	// list (the key inbox.answerMenus).
	menus bool
}

// screenRead is a screen as last read: for which status of its session
// (stamp), and when.
type screenRead struct {
	stamp int64
	at    time.Time
	text  string
}

// screenEvery is how often an unchanged session's screen is read again.
const screenEvery = time.Minute

func newStuckWatch(root, statePath string) *stuckWatch {
	return &stuckWatch{
		root:    root,
		logPath: filepath.Join(filepath.Dir(statePath), "stuck.log"),
		read: func(sandbox string) (string, error) {
			// Not ws peek, which resizes a small window to read it.
			b, err := tmux("capture-pane", "-p", "-t", pane(sandbox)).Output()
			return string(b), err
		},
		staged: func(ws string) bool {
			return ws != "" && !filepath.IsAbs(ws) && (hasStaged(filepath.Join(root, ws)) || holdsWork(ws))
		},
		seen: map[string]screenRead{},
	}
}

// screenOf is a row's screen, read at most once for each status its
// session reports, and once a minute while that does not change. ok is
// false when it could not be read and there is none from before: a read
// that fails is tried again at the next look, and is not an empty screen.
func (sw *stuckWatch) screenOf(r row, now time.Time) (text string, ok bool) {
	stamp := r.Since.UnixMilli()
	got, had := sw.seen[r.Sandbox]
	if had && got.stamp == stamp && now.Sub(got.at) < screenEvery {
		return got.text, true
	}
	text, err := sw.read(r.Sandbox)
	if err != nil {
		return got.text, had
	}
	sw.seen[r.Sandbox] = screenRead{stamp: stamp, at: now, text: text}
	return text, true
}

// The blocking screens ws knows, in one place.

var (
	menuOption = regexp.MustCompile(`^\s*(?:❯\s*)?\d+\.\s+\S`)
	boxEdge    = strings.NewReplacer("│", "", "┃", "", "╭", "", "╮", "", "╰", "", "╯", "", "─", "", "━", "")
)

const menuHint = "Enter to select"

func cleanLine(l string) string { return strings.TrimSpace(boxEdge.Replace(l)) }

// menuOn finds a Claude Code menu on a screen: the hint "Enter to
// select", and above it the options with the cursor on one. It gives the
// menu's question (the line above its options) and its lines. Only what
// stands right above the hint is the menu: a numbered list further up is
// the conversation's.
func menuOn(screen string) (question string, lines []string, ok bool) {
	all := strings.Split(screen, "\n")
	hint := -1
	for i, l := range all {
		if strings.Contains(l, menuHint) {
			hint = i
		}
	}
	if hint < 0 {
		return "", nil, false
	}
	// The last option: the nearest line above the hint that is one.
	last := -1
	for i := hint - 1; i >= 0 && i >= hint-5; i-- {
		if menuOption.MatchString(boxEdge.Replace(all[i])) {
			last = i
			break
		}
	}
	if last < 0 {
		// A menu with no numbered options: the cursor's line stands for it.
		for i := hint - 1; i >= 0 && i >= hint-12; i-- {
			if strings.Contains(all[i], "❯") {
				return cleanLine(all[i]), []string{cleanLine(all[i])}, true
			}
		}
		return "", nil, false
	}
	// Its options, upward: numbered lines, and the lines a long one wraps
	// onto, which are indented under it.
	first, cursor := last, strings.Contains(all[last], "❯")
	for i := last - 1; i >= 0; i-- {
		c := cleanLine(all[i])
		switch {
		case menuOption.MatchString(boxEdge.Replace(all[i])):
			first = i
			cursor = cursor || strings.Contains(all[i], "❯")
			continue
		case c != "" && i > 0 && wrapsUnder(all, i):
			continue
		}
		break
	}
	if !cursor {
		return "", nil, false
	}
	for i := first - 1; i >= 0 && i >= first-4; i-- {
		if c := cleanLine(all[i]); c != "" {
			question = c
			lines = append(lines, c)
			break
		}
	}
	for i := first; i <= last && len(lines) < 12; i++ {
		if c := cleanLine(all[i]); c != "" {
			lines = append(lines, c)
		}
	}
	if question == "" {
		question = cleanLine(all[first])
	}
	return question, lines, true
}

// wrapsUnder reports whether line i is the rest of a numbered option
// above it: more indented than text at the margin, with an option within
// the few lines before it.
func wrapsUnder(all []string, i int) bool {
	l := boxEdge.Replace(all[i])
	if len(l)-len(strings.TrimLeft(l, " ")) < 3 {
		return false
	}
	for j := i - 1; j >= 0 && j >= i-3; j-- {
		if menuOption.MatchString(boxEdge.Replace(all[j])) {
			return true
		}
		if cleanLine(all[j]) == "" {
			return false
		}
	}
	return false
}

// configErrorOn finds Claude Code's complaint at start that its own
// configuration file cannot be read, which stops a session before it
// reports anything. Its own message, on a screen with no Claude Code on
// it yet: the file's name in what a session prints or asks to run is not
// that.
func configErrorOn(screen string) (line string, ok bool) {
	if strings.Contains(screen, "❯") || strings.Contains(screen, menuHint) {
		return "", false
	}
	for _, l := range strings.Split(screen, "\n") {
		low := strings.ToLower(l)
		if !strings.Contains(low, ".claude.json") || !strings.Contains(low, "config") {
			continue
		}
		for _, w := range []string{"isn't valid json", "is not valid json", "invalid json", "corrupted", "could not be parsed"} {
			if strings.Contains(low, w) {
				return cleanLine(l), true
			}
		}
	}
	return "", false
}

// evidenceOf says why a row's screen contradicts what its session said,
// with the screen's line that shows it and the lines it was read from; ""
// when it does not. A question the session asked on purpose is none: it
// said so (asking, blocked), or its transcript holds the question.
func evidenceOf(r row, screen string) (why, line string, lines []string) {
	if r.Declared == "asking" || r.Declared == "blocked" || r.Asks == "question" {
		return "", "", nil
	}
	question, menu, isMenu := menuOn(screen)
	bad, isError := configErrorOn(screen)
	switch {
	case isError:
		why, line, lines = "its screen shows an error in Claude Code's own configuration", bad, []string{bad}
	case r.State == "waiting" && r.Declared != "":
		why = "it said " + r.Declared + ", and its screen waits on a menu or prompt"
	case r.State == "waiting" && r.Asks == "menu":
		why = "its screen waits on a menu or prompt that it did not ask on purpose"
	case isMenu:
		why = "a menu is on its screen"
	default:
		return "", "", nil
	}
	if line == "" && isMenu {
		line, lines = question, menu
	}
	if line == "" {
		// The last thing on its screen, for want of anything known.
		all := strings.Split(screen, "\n")
		for i := len(all) - 1; i >= 0 && line == ""; i-- {
			line = cleanLine(all[i])
		}
		if line == "" {
			line = "(nothing on its screen that ws knows)"
		} else {
			lines = []string{line}
		}
	}
	return why, one(plain(line), 200), lines
}

// personWaits reports how long a person has waited for the user on a
// pull request's row, once that is a day or more: someone else's pull
// request that asks for them, or an answer owed on their own. By what
// GitHub says of it, not by the row's level, which is another while its
// review's session waits.
func personWaits(r row, now time.Time) (time.Duration, bool) {
	if r.Kind != "github" || !slices.Contains([]string{"review", "re-review", "reply"}, r.State) {
		return 0, false
	}
	d := now.Sub(r.since())
	return d, d >= priWaited
}

// behindOf says what waits behind a session's screen: something staged,
// someone or something waiting on it, or work that is urgent or high. ""
// for nothing, which is no stuck row whatever its screen shows. shown is
// the row the user sees for it: itself, or the pull request it reviews.
func (sw *stuckWatch) behindOf(r, shown row, rs []row, now time.Time) string {
	var parts []string
	switch {
	case shown.Kind == "github" && shown.Staged:
		parts = append(parts, "its review is staged behind this screen")
	case len(r.SaidPush) > 0:
		parts = append(parts, "work it staged to push")
	case sw.staged(r.Workspace):
		parts = append(parts, "something staged in its workspace")
	}
	if n := max(r.Unblocks, shown.Unblocks); n > 0 {
		parts = append(parts, plural(n, "pull request")+" that wait on it")
	}
	var longest time.Duration
	for _, o := range rs {
		if o.Workspace != r.Workspace || o.Workspace == "" {
			continue
		}
		if d, ok := personWaits(o, now); ok && d > longest {
			longest = d
		}
	}
	if longest > 0 {
		parts = append(parts, "someone who has waited "+ago(longest)+" for you")
	}
	for _, p := range []string{shown.Pri, r.Pri} {
		if p == priUrgent || p == priHigh {
			parts = append(parts, "work at "+p+" priority")
			break
		}
	}
	return strings.Join(parts, "; ")
}

// paused reports whether the user has set a row aside: snoozed, or
// waiting for GitHub. (One marked done is not in the list at all.)
func paused(r row) bool { return !r.SnoozedUntil.IsZero() || r.Waits }

// mark sets Stuck on the rows that are, and logs the spells that begin
// and end. With the key off it reads no screen and marks nothing, and
// the spells that were open are closed: nothing is known of them now.
func (sw *stuckWatch) mark(rs []row, on bool, now time.Time) {
	if !sw.loaded {
		sw.open, sw.loaded = openSpells(sw.logPath), true
	}
	if !on {
		for key, began := range sw.open {
			sw.end(key, began, "detection was switched off", now)
		}
		// Screens are still read for the menus to answer (answer.go).
		if !sw.menus {
			return
		}
	}
	// Why each session that was looked at is not stuck now; "" for one
	// that is. A session not looked at is not here.
	why := map[string]string{}
	found := map[string]stuckEvent{}
	live := map[string]bool{}
	for i, r := range rs {
		candidate := (r.Kind == "session" && r.State == "waiting") || (r.Kind == "sandbox" && r.State == "untracked")
		if r.Sandbox == "" {
			continue
		}
		if !candidate {
			if _, was := sw.open[r.Sandbox]; was {
				why[r.Sandbox] = "answered: its session moved on (" + r.State + ")"
			}
			continue
		}
		live[r.Sandbox] = true
		screen, ok := sw.screenOf(r, now)
		if !ok {
			// Not read, and nothing from before: as it was.
			if began, was := sw.open[r.Sandbox]; was {
				found[r.Sandbox] = began
			}
			continue
		}
		// The row the user sees: a review's session is listed under its
		// pull request, and is itself hidden.
		at := i
		if r.Parent != "" {
			if j := slices.IndexFunc(rs, func(o row) bool { return o.Kind == "github" && o.Name() == r.Parent }); j >= 0 {
				at = j
			}
		}
		// The menu on its screen, to answer from the list (answer.go).
		if sw.menus && r.State == "waiting" {
			if opts := parseOptions(screen); len(opts) > 0 {
				rs[i].Options, rs[i].OptionsOf = opts, r.Sandbox
				rs[at].Options, rs[at].OptionsOf = opts, r.Sandbox
			}
		}
		if !on {
			continue
		}
		evidence, line, lines := evidenceOf(r, screen)
		if evidence == "" {
			why[r.Sandbox] = "answered: its screen no longer shows it"
			continue
		}
		if paused(r) || paused(rs[at]) {
			why[r.Sandbox] = "its screen still waits, but you set it aside"
			continue
		}
		behind := sw.behindOf(r, rs[at], rs, now)
		if behind == "" {
			why[r.Sandbox] = "its screen still waits, but nothing waits behind it any more"
			continue
		}
		says := "nothing: it had not said where it stands"
		if r.Declared != "" {
			says = strings.TrimSuffix(r.Declared+": "+r.SaidLine, ": ")
		}
		s := &stuck{Screen: line, Says: one(plain(says), 200), Behind: behind}
		rs[i].Stuck, rs[at].Stuck = s, s
		found[r.Sandbox] = stuckEvent{At: now.Format(time.RFC3339), Row: rs[at].Name(), Session: r.Sandbox, Event: "stuck", Evidence: evidence, Impact: behind, Screen: lines}
	}
	// Screens of sessions that no longer wait are not kept.
	for sandbox := range sw.seen {
		if !live[sandbox] {
			delete(sw.seen, sandbox)
		}
	}
	for key, e := range found {
		if _, was := sw.open[key]; was {
			continue
		}
		sw.open[key] = e
		sw.log(e)
	}
	for key, began := range sw.open {
		if _, still := found[key]; still {
			continue
		}
		how, looked := why[key]
		if !looked {
			how = "gone: the row left the list"
		}
		sw.end(key, began, how, now)
	}
}

// end closes a spell and logs it.
func (sw *stuckWatch) end(key string, began stuckEvent, how string, now time.Time) {
	delete(sw.open, key)
	e := stuckEvent{At: now.Format(time.RFC3339), Row: began.Row, Session: key, Event: "ended", How: how}
	if at, err := time.Parse(time.RFC3339, began.At); err == nil {
		e.For = ago(now.Sub(at))
	}
	sw.log(e)
}

// stuckEvent is one line of the log: a spell that began, with why, or one
// that ended, with how and after how long. Row is the row the user sees,
// Session the sandbox whose screen it is.
type stuckEvent struct {
	At       string   `json:"at"`
	Row      string   `json:"row"`
	Session  string   `json:"session,omitempty"`
	Event    string   `json:"event"` // stuck, ended
	Evidence string   `json:"evidence,omitempty"`
	Impact   string   `json:"impact,omitempty"`
	Screen   []string `json:"screen,omitempty"`
	How      string   `json:"how,omitempty"`
	For      string   `json:"for,omitempty"`
}

// key is what a spell is kept by: its session, or for a line written
// before sessions were noted, its row.
func (e stuckEvent) key() string {
	if e.Session != "" {
		return e.Session
	}
	return e.Row
}

// stuckLogMax is the size past which the older half of the log is dropped.
const stuckLogMax = 2 << 20

func (sw *stuckWatch) log(e stuckEvent) {
	if sw.logPath == "" {
		return
	}
	b, err := json.Marshal(e)
	if err != nil {
		return
	}
	if os.MkdirAll(filepath.Dir(sw.logPath), 0o755) != nil {
		return
	}
	if fi, err := os.Stat(sw.logPath); err == nil && fi.Size() > stuckLogMax {
		sw.trim()
	}
	f, err := os.OpenFile(sw.logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(b, '\n'))
}

// trim drops the older half of the log, in one step. The spells that are
// open are written again at its top: the line that began one may be in
// the half that goes, and a watcher started again reads the open spells
// from the file.
func (sw *stuckWatch) trim() {
	old, err := os.ReadFile(sw.logPath)
	if err != nil {
		return
	}
	half := old[len(old)/2:]
	i := strings.IndexByte(string(half), '\n')
	if i < 0 {
		return
	}
	var out []byte
	kept := openSpells2(half[i+1:])
	keys := make([]string, 0, len(sw.open))
	for k := range sw.open {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if _, there := kept[k]; there {
			continue
		}
		if b, err := json.Marshal(sw.open[k]); err == nil {
			out = append(append(out, b...), '\n')
		}
	}
	out = append(out, half[i+1:]...)
	tmp := fmt.Sprintf("%s.%d.tmp", sw.logPath, os.Getpid())
	if os.WriteFile(tmp, out, 0o644) == nil {
		_ = os.Rename(tmp, sw.logPath)
	}
}

// openSpells reads from the log which sessions were stuck when it was
// last written, so that a watcher started again does not log them anew.
func openSpells(path string) map[string]stuckEvent {
	b, err := os.ReadFile(path)
	if err != nil {
		return map[string]stuckEvent{}
	}
	return openSpells2(b)
}

func openSpells2(b []byte) map[string]stuckEvent {
	open := map[string]stuckEvent{}
	sc := bufio.NewScanner(strings.NewReader(string(b)))
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		var e stuckEvent
		if json.Unmarshal(sc.Bytes(), &e) != nil || e.Row == "" {
			continue
		}
		switch e.Event {
		case "stuck":
			open[e.key()] = e
		case "ended":
			delete(open, e.key())
		}
	}
	return open
}

// stuckLines is the preview's account of a stuck row.
func stuckLines(s *stuck) [][2]string {
	if s == nil {
		return nil
	}
	return [][2]string{
		{stuckWord, "its screen wants an answer, and something waits behind it"},
		{"It says", s.Says},
		{"Its screen", s.Screen},
		{"Waiting behind it", s.Behind},
	}
}
