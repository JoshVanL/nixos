package main

import (
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
)

// Priority says what comes first: urgent, high, normal or low, the four
// levels a tracker has. The user sets it on a project, which its pull
// requests and tasks take, or on a single row; what they set always
// stands. Where they set none, ws works one out, and says from what: what
// the tracker says of the linked issue or project, a person kept waiting,
// and work that other work waits on. Where it works out something higher
// than what was set, the row says so and the user decides.

const (
	priUrgent = "urgent"
	priHigh   = "high"
	priNormal = "normal"
	priLow    = "low"
)

var priLevels = []string{priUrgent, priHigh, priNormal, priLow}

// priRank orders the levels, the most pressing first. None is normal.
func priRank(p string) int {
	if i := slices.Index(priLevels, p); i >= 0 {
		return i
	}
	return 2
}

// linearPri is a tracker's number for a priority as a level: 1 is urgent,
// 4 low, and 0 none.
func linearPri(n int) string {
	if n >= 1 && n <= 4 {
		return priLevels[n-1]
	}
	return ""
}

// priWaited is how long a person may wait for the user before their pull
// request counts as high.
const priWaited = 24 * time.Hour

// priFacts is what ws works a priority out from, beside the rows.
type priFacts struct {
	// By workspace: the most pressing level the tracker gives what it is
	// linked to, and which item says so.
	linear map[string][2]string
	// By pull request (lower case): the open pull requests that are on it.
	waiting map[string][]string
	// By pull request (lower case): the project whose waves name it.
	project map[string]string
}

func priFactsOf(root string, ps map[string]project, st state) priFacts {
	f := priFacts{linear: map[string][2]string{}, waiting: map[string][]string{}, project: map[string]string{}}
	if len(st.Links) > 0 {
		refs := loadRefs(root)
		for ws, ls := range liveLinks(root, st.Links) {
			for _, l := range ls {
				n := refs[l.key()]
				if n.Priority == "" || (f.linear[ws][0] != "" && priRank(n.Priority) >= priRank(f.linear[ws][0])) {
					continue
				}
				what := l.ID
				if l.Kind == "project" {
					what = "the project " + one(n.Title, 40)
				}
				f.linear[ws] = [2]string{n.Priority, what}
			}
		}
	}
	for name, p := range ps {
		for _, w := range p.Waves {
			for _, pr := range w.PRs {
				f.project[strings.ToLower(pr)] = name
			}
		}
		for pr, bases := range p.on() {
			for _, b := range bases {
				k := strings.ToLower(b)
				if !slices.Contains(f.waiting[k], pr) {
					f.waiting[k] = append(f.waiting[k], pr)
				}
			}
		}
	}
	return f
}

// prOf is the pull request a row is about, in lower case; "" for none.
func prOf(r row) string {
	for _, pr := range []string{r.PR, r.ReviewOf, r.SaidPR} {
		if pr != "" {
			return strings.ToLower(pr)
		}
	}
	return ""
}

// prioritise gives every row its priority.
func prioritise(rs []row, st state, f priFacts, now time.Time) {
	guess := make([]string, len(rs)) // what ws works out, set or not
	why := make([]string, len(rs))
	byPR := map[string][]int{}
	for i, r := range rs {
		guess[i] = priNormal
		if pr := prOf(r); pr != "" {
			byPR[pr] = append(byPR[pr], i)
		}
		for _, ws := range []string{r.Workspace, priProject(r)} {
			if l, ok := f.linear[ws]; ok && ws != "" && priRank(l[0]) < priRank(guess[i]) || (ok && ws != "" && why[i] == "") {
				guess[i], why[i] = l[0], fmt.Sprintf("Linear has %s as %s", l[1], l[0])
			}
		}
		// A person kept waiting: someone else's pull request that asks
		// for the user, or an answer owed on their own.
		if r.Kind == "github" && (r.Level == turn || r.Level == yours) && r.State != "ci-fail" && now.Sub(r.since()) >= priWaited && priRank(guess[i]) > priRank(priHigh) {
			guess[i], why[i] = priHigh, "someone has waited "+ago(now.Sub(r.since()))+" for you"
		}
	}
	// What the user set: on the row, else on its project.
	set := make([]string, len(rs))
	for i, r := range rs {
		set[i], rs[i].PriOwn = priSetOn(r, st)
	}
	level := func(i int) string {
		if set[i] != "" {
			return set[i]
		}
		return guess[i]
	}
	// Work that other work is on is at least as pressing as that work:
	// carried down the chain, however long it is.
	for range 8 {
		moved := false
		for pr, rows := range byPR {
			most := ""
			for _, d := range f.waiting[pr] {
				// One that only waits has no row: what the user set on
				// it, or on the project whose waves name it, counts.
				if len(byPR[strings.ToLower(d)]) == 0 {
					for _, k := range []string{strings.ToLower(d), f.project[strings.ToLower(d)]} {
						if p := st.Priority[k]; k != "" && slices.Contains(priLevels, p) {
							if most == "" || priRank(p) < priRank(most) {
								most = p
							}
							break
						}
					}
				}
				for _, j := range byPR[strings.ToLower(d)] {

					if most == "" || priRank(level(j)) < priRank(most) {
						most = level(j)
					}
				}
			}
			for _, i := range rows {
				rs[i].Unblocks = len(f.waiting[pr])
				if most != "" && priRank(most) < priRank(guess[i]) {
					guess[i], why[i], moved = most, fmt.Sprintf("%s on it, the most pressing %s", plural(len(f.waiting[pr]), "pull request")+" wait", most), true
				}
			}

		}
		if !moved {
			break
		}
	}
	for i := range rs {
		r := &rs[i]
		switch {
		case set[i] != "":
			r.Pri, r.PriSet = set[i], true
			// Only with a reason: plain normal is no finding.
			if priRank(guess[i]) < priRank(set[i]) && why[i] != "" {
				r.PriHint = fmt.Sprintf("ws would make it %s: %s", guess[i], why[i])
			}
		default:
			r.Pri, r.PriWhy = guess[i], why[i]
		}
	}
	// A project's own row, with none set, is as pressing as the most
	// pressing of its work.
	top := map[string]string{}
	for _, r := range rs {
		if p := priProject(r); p != "" && !r.Lead && (top[p] == "" || priRank(r.Pri) < priRank(top[p])) {
			top[p] = r.Pri
		}
	}
	for i := range rs {
		if r := &rs[i]; r.Lead && !r.PriSet && top[r.Project] != "" && priRank(top[r.Project]) < priRank(r.Pri) {
			r.Pri, r.PriWhy = top[r.Project], "the most pressing of its work"
		}
	}
}

// priTag is how a row's priority is shown: nothing for normal that ws
// worked out, the level otherwise, with a mark when it is not the user's.
func priTag(r row) string {
	switch {
	case r.Pri == "" || (r.Pri == priNormal && !r.PriSet):
		return ""
	case r.PriSet:
		return r.Pri
	}
	return r.Pri + "~"
}

// setPriority sets, or with "auto" hands back to ws, the priority of the
// named projects and rows.
func setPriority(statePath, level string, names ...string) error {
	if level != "auto" && !slices.Contains(priLevels, level) {
		return fmt.Errorf("priority is one of %s, or auto to leave it to ws", strings.Join(priLevels, ", "))
	}
	return verifyLocked(statePath, func() error {
		st, err := loadState(statePath)
		if err != nil {
			return err
		}
		if st.Priority == nil {
			st.Priority = map[string]string{}
		}
		for _, n := range names {
			// A pull request by its name in lower case, as it is looked up.
			if pr, ok := prKey(n); ok {
				n = strings.ToLower(pr)
			}
			if n == "" {
				continue
			}
			if level == "auto" {
				delete(st.Priority, n)
			} else {
				st.Priority[n] = level
			}
		}
		return st.save(statePath)
	})
}

// printPriorities lists what is not plain normal: what the user set, and
// what ws worked out and from what.
func printPriorities(out io.Writer, rs []row, asJSON bool) error {
	type line struct {
		Name     string `json:"name"`
		Priority string `json:"priority"`
		Set      bool   `json:"set"`
		Why      string `json:"why,omitempty"`
		Hint     string `json:"hint,omitempty"`
		Unblocks int    `json:"unblocks,omitempty"`
	}
	var ls []line
	for _, r := range rs {
		if r.Kind == "reminder" || r.Kind == "account" || (r.Pri == priNormal && !r.PriSet && r.Unblocks == 0) || r.Pri == "" {
			continue
		}
		// Under a project that says the same, a row is not said again.
		if r.Project != "" && !r.Lead && !r.PriOwn && r.PriSet {
			continue
		}
		ls = append(ls, line{r.Name(), r.Pri, r.PriSet, r.PriWhy, r.PriHint, r.Unblocks})
	}
	slices.SortStableFunc(ls, func(a, b line) int { return priRank(a.Priority) - priRank(b.Priority) })
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(ls)
	}
	if len(ls) == 0 {
		fmt.Fprintln(out, "Everything is normal: nothing set, and nothing ws would put first.")
		return nil
	}
	for _, l := range ls {
		by := "set by you"
		if !l.Set {
			by = "worked out: " + l.Why
		}
		if l.Hint != "" {
			by += "; " + l.Hint
		}
		if l.Unblocks > 0 {
			by += fmt.Sprintf("; %s on it", plural(l.Unblocks, "pull request")+" wait")
		}
		fmt.Fprintf(out, "%-7s %-40s %s\n", l.Priority, plain(l.Name), plain(by))
	}
	return nil
}

// workspacePri is how pressing a workspace's work is, for the order in
// which sessions are woken and verified: what the user set on it or on
// its project, else what the tracker says of either, else normal.
func workspacePri(root string, st state, ps map[string]project, f priFacts) func(ws string) string {
	return func(ws string) string {
		ws = strings.TrimSuffix(ws, "-verify")
		of := managerOf(root, ws, ps, st)
		for _, k := range []string{ws, of} {
			if p := st.Priority[k]; k != "" && slices.Contains(priLevels, p) {
				return p
			}
		}
		best := priNormal
		for i, k := range []string{ws, of} {
			if l, ok := f.linear[k]; ok && k != "" && (i == 0 || priRank(l[0]) < priRank(best)) {
				best = l[0]
			}
		}
		return best
	}
}

// priProject is the project a row's priority comes from when it has none
// of its own: the one it belongs to, or for a task its manager's.
func priProject(r row) string {
	if r.Project != "" {
		return r.Project
	}
	return r.TaskOf
}

// priSetOn is what the user set for a row, and whether on the row itself
// and not on its project. Pull requests are named in lower case.
func priSetOn(r row, st state) (level string, own bool) {
	keys := []string{r.Name(), strings.ToLower(r.Name())}
	if r.Kind != "github" && r.Workspace != "" {
		keys = append(keys, r.Workspace)
	}
	if pr := prOf(r); pr != "" {
		keys = append(keys, pr)
	}
	project := priProject(r)
	if r.Lead && project != "" {
		keys = append(keys, project)
	}
	for _, k := range keys {
		if p := st.Priority[k]; k != "" && slices.Contains(priLevels, p) {
			return p, true
		}
	}
	if p := st.Priority[project]; project != "" && slices.Contains(priLevels, p) {
		return p, false
	}
	return "", false
}

// priColour is the colour a priority is shown in.
func priColour(p string) string {
	return map[string]string{priUrgent: bold + red, priHigh: yellow, priNormal: dim, priLow: dim}[p]
}
