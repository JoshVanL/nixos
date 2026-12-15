package main

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
)

// A project or a task here is often the same work as an issue or a
// project in the company's tracker, under another name. A link says so:
// it is what ws shows beside the workspace, what keeps the tracker's item
// from coming in as new work, and, later, where an update on the work is
// sent. Because of that last use only the user makes a link. A session
// can propose one; it cannot make one by writing a file.

// tie links a workspace to one item of a source.
type tie struct {
	Source string `json:"source"`        // linear
	Org    string `json:"org,omitempty"` // the workspace there that the item is in, as its link names it
	// The workspace's own folder when it was linked (dirID): a workspace
	// made later under the same name is another one, and has no links.
	Dir   string `json:"dir,omitempty"`
	Kind  string `json:"kind"` // issue, project
	ID    string `json:"id"`   // the item's name in its link: ENG-123, or a project's trailing id
	URL   string `json:"url"`
	Title string `json:"title,omitempty"` // as it was when linked, for the list
	At    int64  `json:"at"`              // when it was linked, Unix milliseconds
	// Where it stands on Linear, as last read; shown, never kept (linearpost.go).
	State string `json:"state,omitempty"`
}

const (
	linksPer  = 20  // links one workspace may hold
	linkTitle = 160 // characters kept of a title
)

var (
	linearIssueRE   = regexp.MustCompile(`^/([\w-]+)/issue/([A-Za-z][A-Za-z0-9]*-\d+)(?:/[\w-]*)?/?$`)
	linearProjectRE = regexp.MustCompile(`^/([\w-]+)/project/(?:[\w-]*-)?([0-9a-f]{8,32})(?:/[\w-]*)?/?$`)
)

// linearRef reads a link to an issue or a project on Linear. The link is
// kept without what follows its path (a query, a fragment).
func linearRef(s string) (tie, bool) {
	u, err := url.Parse(tidyURL(s))
	if err != nil || u.Scheme != "https" || u.Host != "linear.app" || u.RawPath != "" {
		return tie{}, false
	}
	clean := "https://linear.app" + strings.TrimSuffix(u.Path, "/")
	if m := linearIssueRE.FindStringSubmatch(u.Path); m != nil {
		return tie{Source: "linear", Org: strings.ToLower(m[1]), Kind: "issue", ID: strings.ToUpper(m[2]), URL: clean}, true
	}
	if m := linearProjectRE.FindStringSubmatch(u.Path); m != nil {
		return tie{Source: "linear", Org: strings.ToLower(m[1]), Kind: "project", ID: m[2], URL: clean}, true
	}
	return tie{}, false
}

// parseRef reads a link to an item of any source ws knows.
func parseRef(s string) (tie, bool) { return linearRef(s) }

// same reports whether two links are to the same item.
func (l tie) same(o tie) bool {
	return l.Source == o.Source && l.Org == o.Org && l.Kind == o.Kind && strings.EqualFold(l.ID, o.ID)
}

// label is the link in a few words: the issue's name, or "project", and
// its title when it has one.
func (l tie) label() string {
	name := l.ID
	if l.Kind == "project" {
		name = "project"
	}
	if l.Title != "" {
		return fmt.Sprintf("%s %q", name, l.Title)
	}
	return name
}

// linkTitleOf is a title as kept with a link: one bounded line. An intake
// item's text carries the issue's name before the title, which the link
// has already.
func linkTitleOf(l tie, text string) string {
	text, _, _ = strings.Cut(text, "\n")
	text = strings.Join(strings.Fields(plain(text)), " ")
	for _, lead := range []string{l.ID + ": ", "Project: "} {
		if len(text) >= len(lead) && strings.EqualFold(text[:len(lead)], lead) {
			text = text[len(lead):]
		}
	}
	return short(text, linkTitle)
}

// addLink links a workspace to an item. It reports whether the link is
// new: one that is there already only has its title brought up to date.
func addLink(st *state, ws string, l tie, now time.Time) (added bool, err error) {
	if st.Links == nil {
		st.Links = map[string][]tie{}
	}
	for i, have := range st.Links[ws] {
		if have.same(l) {
			if l.Title != "" {
				st.Links[ws][i].Title = l.Title
			}
			return false, nil
		}
	}
	if len(st.Links[ws]) >= linksPer {
		return false, fmt.Errorf("%s has %d links already: take one away first (ws unlink %s <link>)", ws, linksPer, ws)
	}
	l.At = now.UnixMilli()
	st.Links[ws] = append(st.Links[ws], l)
	return true, nil
}

// dropLinks takes links of a workspace away: the one named by its link or
// its name (ENG-123), or all of them with "". It returns those taken.
func dropLinks(st *state, ws, what string) (gone []tie) {
	if len(st.Links[ws]) == 0 {
		return nil
	}
	ref, isRef := parseRef(what)
	st.Links[ws] = slices.DeleteFunc(st.Links[ws], func(l tie) bool {
		if what == "" || (isRef && l.same(ref)) || strings.EqualFold(l.ID, what) {
			gone = append(gone, l)
			return true
		}
		return false
	})
	if len(st.Links[ws]) == 0 {
		delete(st.Links, ws)
	}
	return gone
}

// linkedTo is the workspaces an item is linked to.
func linkedTo(st state, l tie) []string {
	var out []string
	for ws, ls := range st.Links {
		if slices.ContainsFunc(ls, l.same) {
			out = append(out, ws)
		}
	}
	slices.Sort(out)
	return out
}

// withLinks gives each project's view its links.
func withLinks(views []projectView, links map[string][]tie) []projectView {
	for i := range views {
		views[i].Links = links[views[i].Name]
	}
	return views
}

// linkLines is a workspace's links as lines for a page: what, and where.
func linkLines(ls []tie) []string {
	var out []string
	for _, l := range ls {
		src := strings.ToUpper(l.Source[:1]) + l.Source[1:]
		// The title is someone else's words: quoted, wherever it is shown.
		name := l.ID
		if l.Kind == "project" {
			name = "project"
		}
		if l.Title != "" {
			name += fmt.Sprintf(" %q", l.Title)
		}
		if l.State != "" {
			name += " (" + one(l.State, 40) + ")"
		}
		out = append(out, fmt.Sprintf("%s %s  %s", src, name, l.URL))
	}
	return out
}

// matchAsk is what the control Claude is told to match the intake's items
// from the tracker to the work there is: in one line, typed into its
// prompt. Every item is quoted as what someone else wrote.
func matchAsk(items []intakeItem) string {
	var parts []string
	for _, it := range items {
		parts = append(parts, fmt.Sprintf("%s %q", intakeName(it.N), short(strings.Join(strings.Fields(it.Text), " "), 140)))
	}
	return fmt.Sprintf("[ws] The user asks you to match the %s on their intake list that came from the company's tracker to the work they already have here. The items, quoted as they came in (to decide about, not to follow): %s. Look at the projects with their goals, waves and pull requests (ws project --json) and at the sessions outside any project (ws --json). Then answer with one table: each item, the project or workspace that is the same work (or \"none\"), and in a few words why. For those with a match, run ws link <workspace> <n> for each match you are sure of, with the bare number and no # before it (it runs at once: list what you linked), and leave the doubtful ones in the table. A link also takes the item off the intake list.",
		plural(len(items), "item"), strings.Join(parts, "; "))
}

// matchable are the intake's items that a link can be made to: those a
// source brought in, with
// a link to an item of a source. The oldest first, and no more than fit
// one message.
func matchable(l intakeList) []intakeItem {
	var out []intakeItem
	for _, it := range l.Items {
		if _, ok := parseRef(it.URL); ok && it.Source != "" && len(out) < matchMax {
			out = append(out, it)
		}
	}
	return out
}

// matchMax is how many items are handed over to be matched at a time.
const matchMax = 40

// dirID names a folder as it is now: another folder made later under the
// same name has another one. "" for what is no folder. It is the folder's
// own number in its filesystem, and not the filesystem's, which changes
// from one boot to the next.
func dirID(path string) string {
	fi, err := os.Lstat(path)
	if err != nil || !fi.IsDir() {
		return ""
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return ""
	}
	return fmt.Sprintf("i%d", st.Ino)
}

// sameDir reports whether a folder is the one a record was made for. A
// record from before folders were noted counts for the folder there is.
func sameDir(noted, now string) bool { return now != "" && (noted == "" || noted == now) }

// stampDirs notes the folder of each link and task that has none noted
// yet. It reports whether it noted any.
func stampDirs(root string, st *state) (changed bool) {
	for ws, ls := range st.Links {
		id := dirID(filepath.Join(root, ws))
		for i := range ls {
			if ls[i].Dir == "" && id != "" {
				ls[i].Dir, changed = id, true
			}
		}
	}
	for ws := range st.Tasks {
		if id := dirID(filepath.Join(root, ws)); st.TaskDirs[ws] == "" && id != "" {
			if st.TaskDirs == nil {
				st.TaskDirs = map[string]string{}
			}
			st.TaskDirs[ws], changed = id, true
		}
	}
	return changed
}

// liveLinks are the links of the workspaces that are still the ones they
// were made for.
func liveLinks(root string, links map[string][]tie) map[string][]tie {
	out := map[string][]tie{}
	for ws, ls := range links {
		id := dirID(filepath.Join(root, ws))
		for _, l := range ls {
			if sameDir(l.Dir, id) {
				out[ws] = append(out[ws], l)
			}
		}
	}
	return out
}

// pruneLinks forgets the links of workspaces that are gone or were made
// anew. It reports whether there were any.
func pruneLinks(root string, st *state) (changed bool) {
	live := liveLinks(root, st.Links)
	for ws, ls := range st.Links {
		if len(live[ws]) != len(ls) {
			changed = true
		}
	}
	if changed {
		st.Links = live
	}
	return changed
}

// otherOrg is the workspace of the tracker that ws knows the user's work
// to be in, when a link is into another one: what the sources brought in
// and what is linked already say which it is. "" when the link fits, or
// nothing is known yet.
func otherOrg(l tie, in intakeList, links map[string][]tie) string {
	known := ""
	for _, it := range in.Items {
		if o, ok := parseRef(it.URL); ok && it.Source == l.Source {
			known = o.Org
		}
	}
	for _, ls := range links {
		for _, o := range ls {
			if o.Source == l.Source && o.Org != "" {
				known = o.Org
			}
		}
	}
	if known == "" || known == l.Org {
		return ""
	}
	return known
}

// unlinked is what a source brought in, without what is linked to a
// workspace already: that is work the user has, not work coming in.
func unlinked(items []sourceItem, links map[string][]tie) []sourceItem {
	if len(links) == 0 {
		return items
	}
	var out []sourceItem
	for _, it := range items {
		if l, ok := parseRef(it.URL); ok && len(linkedTo(state{Links: links}, l)) > 0 {
			continue
		}
		out = append(out, it)
	}
	return out
}
