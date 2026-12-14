package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
)

// The list shows only what is still waiting, so clearing ten things looks
// like clearing none. The journal is what happened: what arrived for the
// user, what they cleared, what merged, which waves were finished. The
// watcher writes it; everything that shows progress is counted from it.

// event is one line of the journal.
type event struct {
	At      int64  `json:"at"`   // Unix milliseconds
	Kind    string `json:"kind"` // arrived, cleared, merged or wave
	Name    string `json:"name"` // the row, pull request or project
	Title   string `json:"title,omitempty"`
	Project string `json:"project,omitempty"`
}

const (
	journalKeep = 90 * 24 * time.Hour
	// A row that leaves and is back within this was not cleared: a session
	// that answered and asked again, a status that flickered.
	bounce = 2 * time.Minute
)

func journalPath(statePath string) string {
	return filepath.Join(filepath.Dir(statePath), "journal.jsonl")
}

// appendEvents adds events to the journal. The watcher is its only writer.
func appendEvents(path string, evs []event) error {
	if len(evs) == 0 {
		return nil
	}
	var b bytes.Buffer
	for _, e := range evs {
		line, _ := json.Marshal(e)
		b.Write(line)
		b.WriteByte('\n')
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, err = f.Write(b.Bytes())
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// loadJournal reads the events from since on. A line that does not parse is
// skipped: one cut short by a crash must not hide the rest.
func loadJournal(path string, since time.Time) []event {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []event
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		var e event
		if json.Unmarshal(sc.Bytes(), &e) == nil && e.At >= since.UnixMilli() {
			out = append(out, e)
		}
	}
	return out
}

// trimJournal drops events older than journalKeep, rewriting the file only
// when there are some.
func trimJournal(path string, now time.Time) {
	all := loadJournal(path, time.Time{})
	kept := loadJournal(path, now.Add(-journalKeep))
	if len(kept) == len(all) {
		return
	}
	var b bytes.Buffer
	for _, e := range kept {
		line, _ := json.Marshal(e)
		b.Write(line)
		b.WriteByte('\n')
	}
	tmp := path + ".tmp"
	if os.WriteFile(tmp, b.Bytes(), 0o644) == nil {
		_ = os.Rename(tmp, path)
	}
}

// journaler finds what happened between one look at the rows and the next.
// What it knows is from its first look, which records nothing: a restart of
// the watcher is not a day's work.
type journaler struct {
	seeded  bool
	started time.Time
	in      map[string]bool      // rows that need the user, by name
	leaving map[string]time.Time // rows that left, until they have stayed away
	merged  map[string]bool      // pull requests seen merged
	waves   map[string]int       // by project: waves ticked
}

// observe returns what happened since the last look.
func (j *journaler) observe(rs []row, gh ghCache, views []projectView, now time.Time) (evs []event) {
	at := now.UnixMilli()
	in := map[string]row{}
	for _, r := range rs {
		// A session under its pull request's row is the same piece of work.
		if r.Parent != "" {
			continue
		}
		// A snoozed row comes back: it stays as it was.
		if needsUser(r.Level) || (!r.SnoozedUntil.IsZero() && j.in[r.Name()]) {
			in[r.Name()] = r
		}
	}
	merged := map[string]string{} // pull request to its title
	for _, p := range gh.Mine {
		// With when it merged: an old one that only now comes into the
		// list read from GitHub is not news.
		if p.State == "MERGED" && (!j.seeded || p.MergedAt.After(j.started)) {
			merged[p.PR] = p.Title
		}
	}
	for pr, state := range gh.Closed {
		if state == "MERGED" {
			if _, ok := merged[pr]; !ok {
				merged[pr] = ""
			}
		}
	}
	waves := map[string]int{}
	for _, v := range views {
		waves[v.Name] = 0 // known, so that its first wave counts too
		for _, wv := range v.Waves {
			if wv.Done {
				waves[v.Name]++
			}
		}
	}

	if !j.seeded {
		j.seeded, j.started = true, now
		j.in, j.leaving, j.merged, j.waves = map[string]bool{}, map[string]time.Time{}, map[string]bool{}, waves
		for name := range in {
			j.in[name] = true
		}
		for pr := range merged {
			j.merged[pr] = true
		}
		return nil
	}

	for name, r := range in {
		if _, back := j.leaving[name]; back {
			delete(j.leaving, name) // it only stepped out
			continue
		}
		if !j.in[name] {
			j.in[name] = true
			evs = append(evs, event{At: at, Kind: "arrived", Name: name, Title: r.Title, Project: r.Project})
		}
	}
	for name := range j.in {
		if _, still := in[name]; !still {
			if _, ok := j.leaving[name]; !ok {
				j.leaving[name] = now
			}
		}
	}
	for name, left := range j.leaving {
		if now.Sub(left) >= bounce {
			delete(j.leaving, name)
			delete(j.in, name)
			evs = append(evs, event{At: left.UnixMilli(), Kind: "cleared", Name: name})
		}
	}
	for pr, title := range merged {
		if !j.merged[pr] {
			j.merged[pr] = true
			evs = append(evs, event{At: at, Kind: "merged", Name: pr, Title: title})
		}
	}
	for name, n := range waves {
		if had, known := j.waves[name]; known && n > had {
			evs = append(evs, event{At: at, Kind: "wave", Name: name, Title: fmt.Sprintf("wave %d finished", n)})
		}
		j.waves[name] = n
	}
	sort.SliceStable(evs, func(a, b int) bool { return evs[a].At < evs[b].At })
	return evs
}

// count is how much of each kind happened in a stretch of time.
type count struct {
	Cleared int `json:"cleared"`
	Arrived int `json:"arrived"`
	Merged  int `json:"merged"`
	Waves   int `json:"waves"`
}

func (c *count) add(kind string) {
	switch kind {
	case "cleared":
		c.Cleared++
	case "arrived":
		c.Arrived++
	case "merged":
		c.Merged++
	case "wave":
		c.Waves++
	}
}

func (c count) any() bool { return c != count{} }

// tallies is the journal counted: the scoreboard.
type tallies struct {
	Today    count   `json:"today"`
	Week     count   `json:"this_week"`
	LastWeek count   `json:"last_week"`
	Days     []count `json:"last_14_days"` // oldest first, today last
	// What the user clears on a usual working day: the median of the
	// working days among the last 14 that had any activity. 0 while there
	// is too little history to say.
	Usual int `json:"usual_day"`
	// Working days in a row, up to today, with something merged. A weekend
	// does not break it, and today does not until it is over.
	Streak   int     `json:"streak_days"`
	Finished []event `json:"finished_today"` // cleared, merged and waves, newest first
	// Where the time went: what rows waited on, and for how long (flow.go).
	Flow *flowTallies `json:"where_the_time_went,omitempty"`
}

const tallyDays = 14

func dayOf(t time.Time) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, t.Location())
}

func workday(t time.Time) bool {
	return t.Weekday() != time.Saturday && t.Weekday() != time.Sunday
}

// tally counts the journal as of now.
func tally(evs []event, now time.Time) tallies {
	today := dayOf(now)
	monday := today.AddDate(0, 0, -(int(today.Weekday())+6)%7)
	t := tallies{Days: make([]count, tallyDays)}
	byDay := map[time.Time]*count{}
	for _, e := range evs {
		when := time.UnixMilli(e.At).In(now.Location())
		day := dayOf(when)
		if byDay[day] == nil {
			byDay[day] = &count{}
		}
		byDay[day].add(e.Kind)
		switch {
		case !day.Before(monday):
			t.Week.add(e.Kind)
		case !day.Before(monday.AddDate(0, 0, -7)):
			t.LastWeek.add(e.Kind)
		}
		if day.Equal(today) && e.Kind != "arrived" {
			t.Finished = append(t.Finished, e)
		}
	}
	slices.Reverse(t.Finished)
	var usual []int
	for i := range tallyDays {
		day := today.AddDate(0, 0, i-(tallyDays-1))
		if c := byDay[day]; c != nil {
			t.Days[i] = *c
			if i < tallyDays-1 && workday(day) && c.any() {
				usual = append(usual, c.Cleared)
			}
		}
	}
	t.Today = t.Days[tallyDays-1]
	if len(usual) >= 3 {
		slices.Sort(usual)
		t.Usual = usual[len(usual)/2]
	}
	for day := today; ; day = day.AddDate(0, 0, -1) {
		c := byDay[day]
		switch {
		case c != nil && c.Merged > 0:
			t.Streak++
		case !workday(day), day.Equal(today): // does not break it
		default:
			return t
		}
		if today.Sub(day) > journalKeep {
			return t
		}
	}
}

var tallied memo[tallies]

// progressOf is the scoreboard as of now, read from the journal at most
// every few seconds.
func progressOf(statePath string, now time.Time) *tallies {
	t := tallied.get(statePath, 5*time.Second, func() tallies {
		return tally(loadJournal(journalPath(statePath), now.AddDate(0, 0, -100)), now)
	})
	t.Flow = flowOf(statePath, now)
	return &t
}

// meter draws done of target as a bar of cells.
func (s screen) meter(done, target, cells int, colour string) string {
	full := 0
	if target > 0 {
		full = min(cells, done*cells/target)
	}
	return s.paint(colour, strings.Repeat("█", full)) + s.paint(dim, strings.Repeat("░", cells-full))
}

// plural is "1 thing" or "3 things".
func plural(n int, one string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %ss", n, one)
}

// countText is a stretch's counts as words: what was cleared against what
// arrived, and what merged.
func (s screen) countText(c count) string {
	parts := []string{fmt.Sprintf("%d cleared", c.Cleared), fmt.Sprintf("%d arrived", c.Arrived)}
	if d := c.Cleared - c.Arrived; d > 0 {
		parts[1] += " " + s.paint(green, fmt.Sprintf("(+%d)", d))
	} else if d < 0 {
		parts[1] += " " + s.paint(yellow, fmt.Sprintf("(%d)", d))
	}
	parts = append(parts, fmt.Sprintf("%d merged", c.Merged))
	if c.Waves > 0 {
		parts = append(parts, plural(c.Waves, "wave"))
	}
	return strings.Join(parts, " · ")
}

// target is what today's bar fills toward: the usual day, or ten while
// there is no history.
func (t tallies) target() int {
	if t.Usual > 0 {
		return t.Usual
	}
	return 10
}

// progressLine is the one line above every list: today, as a bar toward the
// usual day.
func (s screen) progressLine() string {
	t := s.progress
	if t == nil {
		return ""
	}
	colour := blue
	if t.Today.Cleared >= t.target() {
		colour = green
	}
	cells := 12
	if s.width > 0 && s.width < 70 {
		cells = 6
	}
	line := "Today  " + s.meter(t.Today.Cleared, t.target(), cells, colour) + "  " + s.countText(t.Today)
	var tail []string
	if t.Usual > 0 {
		tail = append(tail, fmt.Sprintf("usual day %d", t.Usual))
	}
	if t.Streak > 0 {
		tail = append(tail, fmt.Sprintf("streak %d", t.Streak))
	}
	if len(tail) > 0 && (s.width == 0 || s.width >= 90) {
		line += s.paint(dim, "    "+strings.Join(tail, " · "))
	}
	return line
}

// progressLines is the Progress view: today and the week as bars, the last
// two weeks day by day, each project's waves, and what was finished today.
func (s screen) progressLines(footer []string) (lines []string, rowOf []int) {
	put := func(text string) { lines, rowOf = append(lines, text), append(rowOf, -1) }
	t := s.progress
	if t == nil {
		t = &tallies{Days: make([]count, tallyDays)}
	}
	cells := 20
	if s.width > 0 && s.width < 70 {
		cells = 8
	}
	put(s.paint(bold, "PROGRESS"))
	todayColour := blue
	if t.Today.Cleared >= t.target() {
		todayColour = green
	}
	put("Today      " + s.meter(t.Today.Cleared, t.target(), cells, todayColour) + "  " + s.countText(t.Today))
	weekTarget := max(t.LastWeek.Cleared, t.Week.Cleared, 1)
	weekColour := blue
	if t.LastWeek.Cleared > 0 && t.Week.Cleared >= t.LastWeek.Cleared {
		weekColour = green
	}
	put("This week  " + s.meter(t.Week.Cleared, weekTarget, cells, weekColour) + "  " + s.countText(t.Week))
	put("Last week  " + s.meter(t.LastWeek.Cleared, weekTarget, cells, dim) + "  " + s.paint(dim, fmt.Sprintf("%d cleared · %d arrived · %d merged", t.LastWeek.Cleared, t.LastWeek.Arrived, t.LastWeek.Merged)))
	var facts []string
	if t.Usual > 0 {
		facts = append(facts, fmt.Sprintf("A usual day: %d cleared", t.Usual))
	} else {
		facts = append(facts, "A usual day: not known yet (a few working days of history are needed)")
	}
	switch {
	case t.Streak > 0:
		facts = append(facts, plural(t.Streak, "working day")+" in a row with something merged")
	default:
		facts = append(facts, "nothing merged today or on the last working day")
	}
	put(s.paint(dim, strings.Join(facts, " · ")))

	put("")
	put(s.paint(bold, "LAST 14 DAYS") + s.paint(dim, "  cleared each day; * marks a day with a merge"))
	most := 1
	for _, d := range t.Days {
		most = max(most, d.Cleared)
	}
	steps := []rune("▁▂▃▄▅▆▇█")
	var bars, marks, names strings.Builder
	for i, d := range t.Days {
		day := dayOf(s.now).AddDate(0, 0, i-(tallyDays-1))
		step := " "
		if d.Cleared > 0 {
			step = string(steps[min(len(steps)-1, d.Cleared*len(steps)/(most+1))])
		}
		colour := blue
		if !workday(day) {
			colour = dim
		}
		bars.WriteString(" " + s.paint(colour, step+step))
		mark := "  "
		if d.Merged > 0 {
			mark = s.paint(green, "* ")
		}
		marks.WriteString(" " + mark)
		names.WriteString(" " + day.Format("Mon")[:2])
	}
	put(bars.String())
	put(marks.String())
	put(s.paint(dim, names.String()))

	var projects []string
	nameW := 0
	for _, v := range s.views {
		if len(v.Waves) > 0 && !v.Done {
			nameW = max(nameW, len([]rune(v.Name)))
		}
	}
	for _, v := range s.views {
		if len(v.Waves) == 0 || v.Done {
			continue
		}
		done, pulls, merged := 0, 0, 0
		for _, wv := range v.Waves {
			if wv.Done {
				done++
			}
			for _, p := range wv.Pulls {
				pulls++
				if p.State == "MERGED" {
					merged++
				}
			}
		}
		colour := blue
		if done == len(v.Waves) {
			colour = green
		}
		projects = append(projects, fmt.Sprintf("%-*s  %s  wave %d/%d  %s", nameW, v.Name, s.meter(done, len(v.Waves), cells, colour), done, len(v.Waves),
			s.paint(dim, fmt.Sprintf("%d of %s merged", merged, plural(pulls, "pull request")))))
	}
	if len(projects) > 0 {
		put("")
		put(s.paint(bold, "PROJECTS"))
		for _, l := range projects {
			put(l)
		}
	}

	put("")
	if fl := s.flowLines(t.Flow); len(fl) > 0 {
		for _, l := range fl {
			put(l)
		}
		put("")
	}
	put(s.paint(bold, "FINISHED TODAY"))
	if len(t.Finished) == 0 {
		put(s.paint(dim, "Nothing yet today."))
	}
	for _, e := range t.Finished {
		what, colour := "cleared", ""
		switch e.Kind {
		case "merged":
			what, colour = "merged ", green
		case "wave":
			what, colour = "wave   ", green
		}
		line := time.UnixMilli(e.At).In(s.now.Location()).Format("15:04") + "  " + s.paint(colour, what) + "  " + e.Name
		if e.Title != "" {
			line += s.paint(dim, "  "+e.Title)
		}
		if s.width > 0 {
			line = clip(line, s.width)
		}
		put(line)
	}
	if len(footer) > 0 {
		put("")
		for _, l := range footer {
			put(s.paint(dim, l))
		}
	}
	return lines, rowOf
}

// doneNotes are the notifications for what just finished: a merge or a wave
// with the day's count. A row merely cleared moves the bar and says nothing.
func doneNotes(evs []event, t tallies) (notes []string) {
	for _, e := range evs {
		switch e.Kind {
		case "merged":
			what := e.Name
			if e.Title != "" {
				what += " " + e.Title
			}
			notes = append(notes, fmt.Sprintf("Merged: %s · %d merged today", what, t.Today.Merged))
		case "wave":
			notes = append(notes, fmt.Sprintf("Merged: %s, %s", e.Name, e.Title))
		}
	}
	return notes
}

// summaryNote is the end-of-day notification, or "" on a day with nothing
// to say.
func summaryNote(t tallies, needing int) string {
	if !t.Today.any() {
		return ""
	}
	s := fmt.Sprintf("Today: %d cleared, %d merged, %d new.", t.Today.Cleared, t.Today.Merged, t.Today.Arrived)
	if t.Streak > 0 {
		s += fmt.Sprintf(" Streak %d.", t.Streak)
	}
	return s + fmt.Sprintf(" Still needing you: %d.", needing)
}

// summaryDue reports whether the end-of-day summary is to be sent now: on a
// working day, from the set time on, once.
func summaryDue(at string, now time.Time, sent time.Time) bool {
	set, err := time.ParseInLocation("15:04", at, now.Location())
	if err != nil || !workday(now) || dayOf(sent).Equal(dayOf(now)) {
		return false
	}
	due := dayOf(now).Add(time.Duration(set.Hour())*time.Hour + time.Duration(set.Minute())*time.Minute)
	return !now.Before(due)
}
