package main

import (
	"bytes"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

// The preview is the detail of the row selected in the interactive list:
// what the list's rows leave out to stay readable. It is built only from
// what is already on disk or in the watcher's snapshot, so moving the
// selection costs nothing.

// wrap breaks text into lines of at most width, keeping its own line breaks.
func wrap(text string, width int) []string {
	var out []string
	width = max(width, 10)
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimRight(line, " \t")
		if line == "" {
			out = append(out, "")
			continue
		}
		indent := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
		cur := ""
		for _, w := range strings.Fields(line) {
			for len([]rune(w)) > width { // a long URL or path
				r := []rune(w)
				if cur != "" {
					out, cur = append(out, cur), ""
				}
				out, w = append(out, string(r[:width])), string(r[width:])
			}
			switch {
			case cur == "":
				cur = indent + w
				if len([]rune(cur)) > width {
					cur = w
				}
			case len([]rune(cur))+1+len([]rune(w)) > width:
				out, cur = append(out, cur), w
			default:
				cur += " " + w
			}
		}
		if cur != "" {
			out = append(out, cur)
		}
	}
	return out
}

var drafts memo[int]

// briefs remembers each row's brief for a few seconds, for the same reason.
var briefs memo[string]

// previewKeys are the keys that do something for a row.
func previewKeys(r row) string {
	switch {
	case r.Kind == "github":
		return "enter open its session   v view   f diff   P post   R review   b browser   t terminal   d done   z snooze"
	case r.Kind == "reminder":
		return "d done (removes it)   z remind me again in an hour"
	case target(r) == "":
		return "this session runs in a plain terminal, outside ws"
	case r.ReviewOf != "":
		return "enter open   v view   f diff   P post   R review   b browser   n next steps   t terminal   d done   z snooze"
	case r.Project != "":
		return "enter open   n next steps   p project   R review   P post   t terminal   d done   z snooze"
	}
	return "enter open   n next steps   t terminal   d done   z snooze"
}

// preview is the detail for row r, as lines no wider than width and no more
// than height. all is every row, for the ones grouped under r.
func preview(r row, all []row, views []projectView, mine []myPR, root string, now time.Time, width, height int) []string {
	s := screen{colour: true, now: now, width: width}
	var out []string
	add := func(lines ...string) { out = append(out, lines...) }
	field := func(name, value string) {
		for i, l := range wrap(value, width-11) {
			if i == 0 {
				add(s.paint(dim, fmt.Sprintf("%-10s ", name)) + l)
			} else {
				add(strings.Repeat(" ", 11) + l)
			}
		}
	}
	// A heading takes a few lines at most; the detail below matters more.
	head := func(text, colour string) {
		lines := wrap(text, width)
		if len(lines) > 3 {
			lines = append(lines[:2], short(lines[2], width-1)+"…")
		}
		for _, l := range lines {
			add(s.paint(colour, l))
		}
	}
	kids := kidsOf(all, r)
	said := r.LastText

	if r.Kind == "github" {
		add(s.paint(bold, r.PR))
		head(r.Title, bold)
		add(fmt.Sprintf("%s, %s", r.Reason, agoText(now.Sub(r.Since))), s.paint(dim, r.URL), "")
		for _, m := range mine {
			if m.PR == r.PR {
				field("State", m.describe())
			}
		}
		if p := projectFor(r, kids); p != "" {
			field("Project", p)
		}
		if r.Stage != "" {
			stage := r.Stage
			for _, k := range kids {
				if k.Kind != "github" && k.State != "-" {
					stage += fmt.Sprintf(" (session %s %s)", k.State, ago(now.Sub(k.Since)))
					said = k.LastText
				}
			}
			field("Review", stage)
		}
		if r.Workspace != "" {
			field("Workspace", r.Workspace)
			dir := filepath.Join(root, r.Workspace)
			if n := drafts.get(dir+" "+r.PR, 10*time.Second, func() int { return len(openDrafts(dir, r.PR)) }); n > 0 {
				field("Drafted", fmt.Sprintf("%d replies ready to post: P", n))
			}
			if m := prRE.FindStringSubmatch(r.PR); m != nil {
				if rv, ok := findStagedReview(dir, m[3]); ok {
					field("Review", fmt.Sprintf("staged with %d inline comments: P creates it as a draft on GitHub", len(rv.Comments)))
				}
			}
		} else {
			field("Workspace", "none yet: enter starts a session on it")
		}
		if !r.SnoozedUntil.IsZero() {
			field("Snoozed", "until "+r.SnoozedUntil.Local().Format("15:04"))
		}
	} else {
		if r.Kind == "reminder" {
			add(s.paint(bold, "Reminder: "+r.Name()))
			add("")
			for _, l := range wrap(r.Move, width) {
				add(l)
			}
			add("", s.paint(dim, "due "+r.Since.Local().Format("Mon 02/01/2006 15:04")))
			keys := s.paint(dim, short(previewKeys(r), width))
			for len(out) < height-1 {
				out = append(out, "")
			}
			return append(out[:max(0, height-1)], keys)
		}
		add(s.paint(bold, r.Name()))
		if r.Goal != "" {
			head(r.Goal, bold)
		} else if r.Task != "" {
			head(r.Task, "")
		}
		add("")
		state := r.State
		if state == "-" {
			state = "no session"
		}
		if r.ReviewOf != "" {
			m := prRE.FindStringSubmatch(r.ReviewOf)
			field("Reviews", fmt.Sprintf("%s  https://github.com/%s/%s/pull/%s", r.ReviewOf, m[1], m[2], m[3]))
			if rv, ok := findStagedReview(filepath.Join(root, r.Workspace), m[3]); ok {
				field("Review", fmt.Sprintf("staged with %d inline comments: P creates it as a draft on GitHub", len(rv.Comments)))
			}
		}
		// A task: whose it is. Its manager directs it.
		if p := projectFor(r, kids); p != "" {
			field("Project", p+" (its manager directs this task)")
		}
		field("Session", fmt.Sprintf("%s for %s", state, ago(now.Sub(r.Since))))
		// Where the session itself says it stands, and what ws adds.
		if r.Declared != "" {
			field("Says", strings.TrimSuffix(r.Declared+": "+r.Line, ": "))
		}
		if r.NextStep != "" {
			field("Next step", r.NextStep)
		}
		if r.Note != "" {
			field("ws sees", r.Note)
		}
		for _, l := range stuckLines(r.Stuck) {
			field(l[0], l[1])
		}
		switch {
		case r.PriSet && r.PriHint != "":
			field("Priority", r.Pri+", set by you; "+r.PriHint)
		case r.PriSet:
			field("Priority", r.Pri+", set by you")
		case r.Pri != "" && r.Pri != priNormal:
			field("Priority", r.Pri+", worked out by ws: "+r.PriWhy)
		}
		if r.Unblocks > 0 {
			field("Unblocks", plural(r.Unblocks, "pull request")+" that wait on it")
		}
		if r.Woken != "" {
			if r.WokenAt.UnixMilli() > 0 {
				field("Woken", fmt.Sprintf("%s ago for %s", ago(now.Sub(r.WokenAt)), r.Woken))
			} else { // held before it was ever woken
				field("Woken", r.Woken)
			}
		}
		if r.Workspace != "" {
			// What ws last saw change on its pull requests, newest first.
			evs := loadPRWatch(root).Log[r.Workspace]
			for i := len(evs) - 1; i >= 0 && i >= len(evs)-3; i-- {
				field("PR change", fmt.Sprintf("%s ago: %s %s", ago(now.Sub(evs[i].At)), evs[i].PR, evs[i].What))
			}
		}
		if r.Workspace != "" && r.Workspace != r.Name() {
			field("Workspace", r.Workspace)
		}
		if r.Branches != "" {
			field("Branches", r.Branches)
		}
		if next := strings.TrimPrefix(r.Move, wavePrefix(r)); next != "" {
			field("Next", next)
		}
		if !r.SnoozedUntil.IsZero() {
			field("Snoozed", "until "+r.SnoozedUntil.Local().Format("15:04"))
		}
		var need []row
		for _, k := range kids {
			if k.Kind == "github" && needsUser(k.Level) {
				need = append(need, k)
			}
		}
		if len(need) > 0 {
			add("", s.paint(bold, "Pull requests that need you"))
			for _, k := range need {
				var t []string
				for _, sg := range tag(k, nil) {
					t = append(t, s.paint(sg.colour, sg.text))
				}
				add(fmt.Sprintf("  %s  %s  %s", k.PR, strings.Join(t, s.paint(dim, " · ")), s.paint(dim, ago(now.Sub(k.Since)))))
				add("    " + s.paint(dim, short(k.Title, width-4)))
			}
		}
		for _, v := range views {
			if v.Name != r.Project || r.Project == "" || len(v.Waves)+len(v.Other) == 0 {
				continue
			}
			var b bytes.Buffer
			printProject(&b, v, s)
			page := strings.Split(strings.TrimRight(b.String(), "\n"), "\n")
			if len(page) > 3 { // its heading and status are above already
				add("", s.paint(bold, "Waves"))
				for _, l := range page[3:] {
					add(clip(l, width))
				}
			}
		}
	}

	// What it staged, as its session rated and described it: read before
	// the item is opened.
	if risk, from := stagedBy(r, kids, stepOf(r, kids, root)); risk != "" || from.Brief != "" {
		text := briefs.get(root+" "+from.Workspace+" "+from.Brief, 10*time.Second, func() string { return briefOf(root, r, kids, from.Do) })
		title := s.paint(bold, "Brief")
		if risk != "" {
			title += "  " + s.paint(riskColour(risk), risk+" risk")
		}
		add("", title)
		if text == "" {
			add(s.paint(dim, "  (its session gave no brief)"))
		}
		if text != "" {
			for _, l := range wrap(text, width-2) {
				add("  " + l)
			}
		}
	}

	// What a second session, which saw only the result, made of it.
	if v := verdictFor(root, r, kids); v != "" {
		add("")
		for i, l := range wrap("Verifier: "+v, width) {
			if i == 0 {
				l = s.paint(bold, "Verifier:") + s.paint(verdictColour(v), strings.TrimPrefix(l, "Verifier:"))
			} else {
				l = s.paint(verdictColour(v), l)
			}
			add(l)
		}
	}

	if said != "" {
		add("", s.paint(bold, "Claude's last message"))
		for _, l := range wrap(said, width-2) {
			add("  " + l)
		}
	}

	// The keys stay on the last line; the text above gives way.
	keys := s.paint(dim, short(previewKeys(r), width))
	if height < 2 {
		return []string{keys}
	}
	if len(out) > height-1 {
		out = append(out[:height-2], s.paint(dim, "  ... (enter for the rest)"))
	}
	for len(out) < height-1 {
		out = append(out, "")
	}
	return append(out, keys)
}

// clip cuts a line that may hold colour codes to width visible characters.
func clip(s string, width int) string {
	n, esc := 0, false
	for i, r := range s {
		switch {
		case esc:
			esc = r != 'm'
		case r == '\033':
			esc = true
		default:
			if n++; n > width {
				return s[:i] + reset
			}
		}
	}
	return s
}

// visible is the width of a line without its colour codes.
func visible(s string) int {
	n, esc := 0, false
	for _, r := range s {
		switch {
		case esc:
			esc = r != 'm'
		case r == '\033':
			esc = true
		default:
			n++
		}
	}
	return n
}
