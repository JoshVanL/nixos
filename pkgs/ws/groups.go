package main

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// The Inbox in groups (the key inbox.groups): the same rows, in the same
// order within a group, but with what waits on the user before the rest,
// and each such row saying why it is there. Group 0 is the rows stuck on
// their screen, once those are moved (stuck.move); group 1 the rows with
// one of three reasons, the first that holds: someone waits, work waits,
// or its priority; group 2 every other row that needs the user.

const (
	groupStuck = iota
	groupWaiting
	groupMore
)

const (
	whySomeone  = "Someone waits"
	whyWork     = "Work waits"
	whyPriority = "Priority"
)

// groupDetail is how much of a reason's detail a row of the list shows.
const groupDetail = 34

var handle = regexp.MustCompile(`@[A-Za-z0-9][A-Za-z0-9_-]*`)

// inboxGroup says which group a row of the Inbox is in, why, and what ws
// knows of that: who waits and since when, what waits, or where its
// priority is from. step is the step the Inbox worked out for the row,
// kids the rows listed under it, and stuckFirst whether stuck rows are
// moved to a group of their own.
func inboxGroup(r row, kids []row, step string, stuckFirst bool, now time.Time) (group int, why, detail string) {
	// What is listed under it counts only where it needs the user too:
	// not a pull request the user snoozed or set to wait for GitHub.
	kids = slices.DeleteFunc(slices.Clone(kids), func(k row) bool { return !needsUser(k.Level) || paused(k) })
	if stuckFirst && r.Stuck != nil {
		return groupStuck, stuckWord, r.Stuck.Screen
	}
	// Someone waits: on this pull request, or on one listed under it.
	var longest time.Duration
	var of row
	for _, o := range append([]row{r}, kids...) {
		if d, ok := personWaits(o, now); ok && d > longest {
			longest, of = d, o
		}
	}
	if longest > 0 {
		detail = "waited " + ago(longest)
		if who := handle.FindString(of.Reason); who != "" {
			detail = who + " has waited " + ago(longest)
		}
		if of.Name() != r.Name() {
			detail = shortPR(of.Name(), "") + ": " + detail
		}
		return groupWaiting, whySomeone, detail
	}
	// Work waits: other pull requests on this one, or something staged
	// that only the user's step sends out.
	n := r.Unblocks
	for _, k := range kids {
		n = max(n, k.Unblocks)
	}
	switch {
	case n > 0:
		if n == 1 {
			return groupWaiting, whyWork, "1 pull request waits on it"
		}
		return groupWaiting, whyWork, plural(n, "pull request") + " wait on it"
	case step == "push":
		return groupWaiting, whyWork, "staged to push"
	case step == "post":
		return groupWaiting, whyWork, "staged to post"
	}
	if r.Pri == priUrgent || r.Pri == priHigh {
		detail = "set by you"
		if !r.PriSet {
			detail = r.PriWhy
		}
		return groupWaiting, whyPriority, detail
	}
	return groupMore, "", ""
}

// groupSegs is the start of a row's text in the grouped Inbox: its reason
// in bold, then what is known of it.
func groupSegs(why, detail string) []seg {
	if why == "" {
		return nil
	}
	colour := bold
	if why == stuckWord {
		colour = bold + red
	}
	out := []seg{{why, colour}}
	if detail != "" {
		// Short: what the row says of itself comes after it, and a
		// narrow terminal has room for little.
		out = append(out, seg{short(detail, groupDetail), dim})
	}
	return out
}

// groupHead is the grouped Inbox's first line, counted from the rows it
// lists: "1 stuck · 4 waiting on you · 4 more".
func (s screen) groupHead(groups []int) string {
	var n [3]int
	for _, g := range groups {
		if g >= 0 && g < len(n) {
			n[g]++
		}
	}
	var parts []string
	for g, part := range []struct{ word, colour string }{{"stuck", bold + red}, {"waiting on you", bold}, {"more", ""}} {
		if n[g] > 0 {
			parts = append(parts, s.paint(part.colour, fmt.Sprintf("%d %s", n[g], part.word)))
		}
	}
	if len(parts) == 0 {
		return s.paint(bold+green, "Nothing needs you.")
	}
	return strings.Join(parts, " · ")
}

// groupWhy is a row's reason and its detail in one line, for ws --json
// and the phone's card.
func groupWhy(why, detail string) string {
	return strings.Join(slices.DeleteFunc([]string{why, detail}, func(s string) bool { return s == "" }), " · ")
}
