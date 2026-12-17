package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// The journal counts what was cleared. It does not say where the time went:
// how long things waited on the user, and for which step, against how long
// they were with a session, on CI or with a reviewer. The flow log does. The
// watcher writes a span each time a row passes from one of these to another,
// and what is shown is their sum. With many sessions the user is what work
// waits on most: this is the measure of that, and of whether a change to ws
// made it better.

// span is a stretch one row spent waiting on one thing.
type span struct {
	At      int64  `json:"at"` // when it ended, Unix milliseconds
	Ms      int64  `json:"ms"` // how long it was
	Name    string `json:"name"`
	Project string `json:"project,omitempty"`
	// What it waited on: "you:<step>" (the user, and the step it was),
	// session, ci, reviewer, author or other.
	Phase string `json:"phase"`
	// For a stretch on the user: when the wait it is part of began.
	Wait int64 `json:"wait,omitempty"`
}

// openSpan is a stretch that has not ended: kept beside the log, so that a
// restart of the watcher goes on counting it.
type openSpan struct {
	Phase   string `json:"phase"`
	Project string `json:"project,omitempty"`
	Since   int64  `json:"since"`
	// For a stretch on the user: when the wait it is part of began. A
	// wait goes on over midnight and over a change of step.
	Wait int64 `json:"wait,omitempty"`
}

// openFlow is what is kept beside the log: the stretches still running,
// and when the watcher last looked.
type openFlow struct {
	At   int64               `json:"at"`
	Open map[string]openSpan `json:"open"`
}

const (
	flowKeep = 90 * 24 * time.Hour
	// A stretch shorter than this is a flicker between two looks, not time
	// spent anywhere.
	flowMin = 5 * time.Second
	// What the totals cover.
	flowDays = 7
	// With no look for longer than this, the watcher or the machine was
	// off: no session worked meanwhile.
	flowGap = 10 * time.Minute
	// How often what is open is written when nothing changed, so that the
	// time of the last look is known after a stop.
	flowBeat = time.Minute
)

func flowPath(statePath string) string { return filepath.Join(filepath.Dir(statePath), "flow.jsonl") }
func flowOpenPath(statePath string) string {
	return filepath.Join(filepath.Dir(statePath), "flow-open.json")
}

func onUser(phase string) bool { return strings.HasPrefix(phase, "you:") }

// phaseOf is what a row waits on now; "" for a row that waits on nothing
// (quiet, parked, snoozed). A session in a turn is what it waits on,
// whatever level its row has: a project's row is raised for its pull
// requests, and a pull request's row stands for the session under it.
func phaseOf(r row, kids []row, root string) string {
	switch {
	case !r.SnoozedUntil.IsZero():
		return ""
	case inTurn(r) && r.Kind != "github", slices.ContainsFunc(kids, func(k row) bool { return k.Kind != "github" && inTurn(k) }):
		return "session"
	case needsUser(r.Level):
		return "you:" + stepOf(r, kids, root)
	case r.Level == working:
		return "session"
	case r.Level == waiting:
		switch r.On {
		case "ci", "reviewer", "author":
			return r.On
		}
		return "other"
	}
	return ""
}

// flower turns successive looks at the rows into spans.
type flower struct {
	statePath string
	open      map[string]openSpan // by row
	last      time.Time           // the look before this one
	saved     time.Time           // when what is open was last written
}

func loadOpen(statePath string) openFlow {
	var o openFlow
	if b, err := os.ReadFile(flowOpenPath(statePath)); err == nil {
		_ = json.Unmarshal(b, &o)
	}
	if o.Open == nil {
		o.Open = map[string]openSpan{}
	}
	return o
}

// nextDay is the start of the calendar day after t's. It is always after
// t, also where the clocks go forward at midnight and that hour does not
// exist.
func nextDay(t time.Time) time.Time {
	y, m, d := t.Date()
	next := time.Date(y, m, d+1, 0, 0, 0, 0, t.Location())
	for !next.After(t) {
		next = next.Add(time.Hour)
	}
	return next
}

func sameDay(a, b time.Time) bool {
	ay, am, ad := a.Date()
	by, bm, bd := b.In(a.Location()).Date()
	return ay == by && am == bm && ad == bd
}

// observe returns the spans that ended since the last look, and reports
// whether what is open is to be saved.
func (f *flower) observe(rs []row, root string, now time.Time) (spans []span, save bool) {
	if f.open == nil {
		o := loadOpen(f.statePath)
		f.open = o.Open
		if o.At > 0 {
			f.last = time.UnixMilli(o.At)
		}
	}
	cur := map[string]openSpan{}
	for _, r := range rs {
		// A session under its pull request's row is the same piece of work.
		if r.Parent != "" || r.Kind == "reminder" || r.Kind == "account" {
			continue
		}
		kids := kidsOf(rs, r)
		if p := phaseOf(r, kids, root); p != "" {
			// A project's own row is of that project, as its tasks and
			// pull requests are.
			project := projectFor(r, kids)
			if project == "" {
				project = r.Project
			}
			cur[r.Name()] = openSpan{Phase: p, Project: project, Since: now.UnixMilli()}
		}
	}
	end := func(name string, o openSpan, at time.Time) {
		if ms := at.UnixMilli() - o.Since; ms >= flowMin.Milliseconds() {
			spans = append(spans, span{At: at.UnixMilli(), Ms: ms, Name: name, Project: o.Project, Phase: o.Phase, Wait: o.Wait})
		}
	}
	// Nothing looked for a while: the watcher or the machine was off, and
	// no session worked through that. What waited on a person went on
	// waiting.
	off := !f.last.IsZero() && now.Sub(f.last) > flowGap
	for _, name := range slices.Sorted(maps.Keys(f.open)) {
		o := f.open[name]
		if off && o.Phase == "session" {
			end(name, o, f.last)
			delete(f.open, name)
			save = true
			continue
		}
		// Cut at each midnight it ran over, so that a day's total is that
		// day's.
		for n := 0; n < 400; n++ {
			since := time.UnixMilli(o.Since).In(now.Location())
			if sameDay(since, now) || !since.Before(now) {
				break
			}
			midnight := nextDay(since)
			end(name, o, midnight)
			o.Since, save = midnight.UnixMilli(), true
			f.open[name] = o
		}
		if c, still := cur[name]; !still || c.Phase != o.Phase {
			end(name, o, now)
			delete(f.open, name)
			save = true
			// One step on the user after another is one wait.
			if still && onUser(c.Phase) && onUser(o.Phase) {
				c.Wait = o.Wait
				f.open[name] = c
			}
		}
	}
	for name, c := range cur {
		if _, has := f.open[name]; !has {
			if onUser(c.Phase) {
				c.Wait = c.Since
			}
			f.open[name], save = c, true
		}
	}
	f.last = now
	if now.Sub(f.saved) >= flowBeat {
		save = true
	}
	return spans, save
}

// save records the spans and what is open. The watcher is the only writer.
func (f *flower) save(spans []span) error {
	if len(spans) > 0 {
		var b bytes.Buffer
		for _, s := range spans {
			line, _ := json.Marshal(s)
			b.Write(line)
			b.WriteByte('\n')
		}
		file, err := os.OpenFile(flowPath(f.statePath), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		_, err = file.Write(b.Bytes())
		if cerr := file.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
	}
	b, err := json.Marshal(openFlow{At: f.last.UnixMilli(), Open: f.open})
	if err != nil {
		return err
	}
	tmp := flowOpenPath(f.statePath) + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	f.saved = f.last
	return os.Rename(tmp, flowOpenPath(f.statePath))
}

// loadFlow reads the spans that ended from since on; a line that does not
// parse is skipped.
func loadFlow(path string, since time.Time) []span {
	file, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer file.Close()
	var out []span
	sc := bufio.NewScanner(file)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		var s span
		if json.Unmarshal(sc.Bytes(), &s) == nil && s.At >= since.UnixMilli() && s.Ms > 0 {
			out = append(out, s)
		}
	}
	return out
}

// trimFlow drops spans older than flowKeep, rewriting the file only when
// there are some.
func trimFlow(path string, now time.Time) {
	all, kept := loadFlow(path, time.Time{}), loadFlow(path, now.Add(-flowKeep))
	if len(kept) == len(all) {
		return
	}
	var b bytes.Buffer
	for _, s := range kept {
		line, _ := json.Marshal(s)
		b.Write(line)
		b.WriteByte('\n')
	}
	tmp := path + ".tmp"
	if os.WriteFile(tmp, b.Bytes(), 0o644) == nil {
		_ = os.Rename(tmp, path)
	}
}

// flowTotals is time by what was waited on, in milliseconds: the phases of
// span, with the user's steps each their own ("you:post").
type flowTotals map[string]int64

// you is the time that waited on the user, over every step.
func (t flowTotals) you() int64 {
	var ms int64
	for phase, n := range t {
		if strings.HasPrefix(phase, "you:") {
			ms += n
		}
	}
	return ms
}

// flowTallies is where the time went: item-time, summed over every row, so
// ten rows waiting an hour each are ten hours.
type flowTallies struct {
	Today flowTotals `json:"today"`
	Days  flowTotals `json:"last_7_days"`
	// The same seven days, by project; "" is what is part of none.
	Projects map[string]flowTotals `json:"by_project_last_7_days,omitempty"`
	// Waits on the user that ended in those days, each counted whole (over
	// midnight and a change of step), and the
	// median of how long one was.
	Waits      int   `json:"waits_on_you"`
	MedianWait int64 `json:"median_wait_on_you_ms"`
	// The tokens the sessions used in the same days (stall.go).
	Tokens tokenTallies `json:"tokens,omitzero"`
}

// tallyFlow sums the spans as of now. open are the stretches still running:
// they count up to now.
func tallyFlow(spans []span, open map[string]openSpan, now time.Time) flowTallies {
	t := flowTallies{Today: flowTotals{}, Days: flowTotals{}, Projects: map[string]flowTotals{}}
	today := dayOf(now)
	from := today.AddDate(0, 0, -(flowDays - 1))
	// Each wait on the user, whole: its pieces share when it began.
	waits := map[string]int64{}
	running := map[string]bool{}
	add := func(s span, ended bool) {
		// A span lies within one day (observe cuts at midnight): the day
		// of its start.
		day := dayOf(time.UnixMilli(s.At - s.Ms).In(now.Location()))
		if day.Before(from) {
			return
		}
		t.Days[s.Phase] += s.Ms
		if t.Projects[s.Project] == nil {
			t.Projects[s.Project] = flowTotals{}
		}
		t.Projects[s.Project][s.Phase] += s.Ms
		if !day.Before(today) {
			t.Today[s.Phase] += s.Ms
		}
		if onUser(s.Phase) {
			key := fmt.Sprintf("%s %d", s.Name, s.Wait)
			// From when the wait began to the end of its last piece: the
			// pieces before these days are not read, and are part of it.
			if waits[key] = max(waits[key], s.At-s.Wait); !ended {
				running[key] = true
			}
		}
	}
	for _, s := range spans {
		add(s, true)
	}
	for name, o := range open {
		if ms := now.UnixMilli() - o.Since; ms > 0 {
			add(span{At: now.UnixMilli(), Ms: ms, Name: name, Project: o.Project, Phase: o.Phase, Wait: o.Wait}, false)
		}
	}
	var whole []int64
	for key, ms := range waits {
		if !running[key] { // one still running has no length yet
			whole = append(whole, ms)
		}
	}
	slices.Sort(whole)
	if t.Waits = len(whole); t.Waits > 0 {
		t.MedianWait = whole[len(whole)/2]
	}
	return t
}

var flowed memo[flowTallies]

// flowOf is where the time went as of now, read at most every half minute:
// it moves slowly and the log is long.
func flowOf(statePath string, now time.Time) *flowTallies {
	t := flowed.get(statePath, 30*time.Second, func() flowTallies {
		t := tallyFlow(loadFlow(flowPath(statePath), dayOf(now).AddDate(0, 0, -flowDays)), loadOpen(statePath).Open, now)
		t.Tokens = tokensOf(statePath).tally(now)
		return t
	})
	return &t
}

// spanText is a length of time in a few characters: 45m, 3h 20m, 2d 4h.
func spanText(ms int64) string {
	d := time.Duration(ms) * time.Millisecond
	switch {
	case d < time.Minute:
		return "0m"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return strings.TrimSuffix(fmt.Sprintf("%dh %dm", int(d.Hours()), int(d.Minutes())%60), " 0m")
	}
	return strings.TrimSuffix(fmt.Sprintf("%dd %dh", int(d.Hours())/24, int(d.Hours())%24), " 0h")
}

// flowParts are the phases other than the user's, in the order shown, with
// what each is called.
var flowParts = [][2]string{{"session", "with sessions"}, {"ci", "on CI"}, {"reviewer", "on reviewers"}, {"author", "on authors"}, {"other", "on others"}}

// flowLine is a total in one line: for a project's page and the summary.
func flowLine(t flowTotals) string {
	var parts []string
	if ms := t.you(); ms > 0 {
		parts = append(parts, "on you "+spanText(ms))
	}
	for _, p := range flowParts {
		if t[p[0]] > 0 {
			parts = append(parts, p[1]+" "+spanText(t[p[0]]))
		}
	}
	return strings.Join(parts, " · ")
}

// flowLines is the Progress view's account of where the time went.
func (s screen) flowLines(t *flowTallies) (lines []string) {
	if t == nil || len(t.Days) == 0 {
		return nil
	}
	lines = append(lines, s.paint(bold, "WHERE THE TIME WENT")+s.paint(dim, fmt.Sprintf("  last %d days, summed over every item", flowDays)))
	var total int64
	for _, ms := range t.Days {
		total += ms
	}
	row := func(name string, ms int64, detail string) {
		if ms <= 0 {
			return
		}
		line := fmt.Sprintf("%-15s %8s  %3d%%", name, spanText(ms), ms*100/max(total, 1))
		if detail != "" {
			line += "  " + s.paint(dim, detail)
		}
		if s.width > 0 {
			line = clip(line, s.width)
		}
		lines = append(lines, line)
	}
	// The user's own, by step, the longest first.
	var steps []string
	for phase := range t.Days {
		if strings.HasPrefix(phase, "you:") {
			steps = append(steps, phase)
		}
	}
	slices.SortFunc(steps, func(a, b string) int {
		if d := t.Days[b] - t.Days[a]; d != 0 {
			return int(min(max(d, -1), 1))
		}
		return strings.Compare(a, b)
	})
	var detail []string
	for _, phase := range steps {
		detail = append(detail, strings.TrimPrefix(phase, "you:")+" "+spanText(t.Days[phase]))
	}
	row("waiting on you", t.Days.you(), strings.Join(detail, " · "))
	for _, p := range flowParts {
		row(p[1], t.Days[p[0]], "")
	}
	if t.Waits > 0 {
		lines = append(lines, s.paint(dim, fmt.Sprintf("A wait on you was %s at the median, over %d of them.", spanText(t.MedianWait), t.Waits)))
	}
	if today := flowLine(t.Today); today != "" {
		line := "Today: " + today
		if s.width > 0 {
			line = clip(line, s.width)
		}
		lines = append(lines, s.paint(dim, line))
	}
	// Where they go, by weight: what is written counts most, what is
	// read from the cache least (stall.go, weight).
	byKind, byModel := shares(t.Tokens.Kinds), shares(t.Tokens.Models)
	for _, l := range [][2]string{{fmt.Sprintf("Tokens, last %d days: ", flowDays), tokenLine(t.Tokens.Days)},
		{"  of those, by kind of session: ", byKind}, {"  of those, by model: ", byModel}, {"Tokens today: ", tokenLine(t.Tokens.Today)}} {
		if l[1] == "" {
			continue
		}
		line := l[0] + l[1]
		if s.width > 0 {
			line = clip(line, s.width)
		}
		lines = append(lines, s.paint(dim, line))
	}
	return lines
}

// projectFlow is a project's share of the last days in a line; "" when
// nothing is recorded for it.
func (s screen) projectFlow(name string) string {
	if s.progress == nil || s.progress.Flow == nil {
		return ""
	}
	l := flowLine(s.progress.Flow.Projects[name])
	if u := s.progress.Flow.Tokens.Projects[name]; !u.zero() {
		if l != "" {
			l += " · "
		}
		l += fmt.Sprintf("tokens %s written, %s read", tokenText(u.Out), tokenText(u.In+u.Write+u.Read))
	}
	if l == "" {
		return ""
	}
	return fmt.Sprintf("Last %d days: %s", flowDays, l)
}
