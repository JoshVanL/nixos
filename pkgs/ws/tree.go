package main

import (
	"fmt"
	"slices"
	"strings"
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
