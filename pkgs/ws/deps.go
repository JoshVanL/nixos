package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// A wave's pull requests often cannot land in any order: one is stacked on
// another, or touches what another moves. PROJECT.md says so beside the
// pull request, in brackets:
//
//	- [ ] 2. Pages: o/docs#1770 (on #1767), o/docs#1771 (on #1767, o/site#12)
//
// From that ws works out which pull requests can be merged now and what
// each of the others waits on, and tells a pull request's session when
// what it was on has merged, so that it merges the base in at once. The
// merging itself stays the user's.

// onRE finds the brackets that say what a pull request is on.
var onRE = regexp.MustCompile(`(?i)\(\s*(?:(?:stacked|based|depends|waits)\s+)?on\s+((?:[^()]|\([^()]*\))*)\)`)

// depRE finds a pull request inside those brackets: in full, by its
// address, or as #n for one in the same repository.
var depRE = regexp.MustCompile(`(?:(?:https://github\.com/)?([\w.-]+)/([\w.-]+))?(?:#|/pull/)(\d+)`)

// splitDeps takes the "(on ...)" brackets out of a wave's line. after is,
// for each pull request that had one, the pull requests it is on. A bracket
// counts when it names a pull request and follows one in the same item of
// the line: the end of a Markdown link or a short note may lie between,
// a comma or semicolon may not. Any other bracket is left where it is.
func splitDeps(line string) (clean string, after map[string][]string) {
	var b strings.Builder
	last := 0
	// The pull request the bracket before was beside: one directly after
	// it is beside the same.
	prev, prevEnd := "", -1
	for _, loc := range onRE.FindAllStringSubmatchIndex(line, -1) {
		deps := depRE.FindAllStringSubmatch(line[loc[2]:loc[3]], -1)
		before := prRefRE.FindAllStringSubmatchIndex(line[last:loc[0]], -1)
		if len(deps) == 0 {
			continue
		}
		// A bracket that names what something is on is taken out of the
		// line whatever it follows: what it names is never a pull request
		// of the wave.
		b.WriteString(line[last:loc[0]])
		was := last
		last = loc[1]
		pr, owner, repo := "", "", ""
		switch {
		case len(before) > 0:
			m := before[len(before)-1]
			for i := range m {
				m[i] += was
			}
			if strings.ContainsAny(line[m[1]:loc[0]], ",;") {
				prev = ""
				continue
			}
			owner, repo = line[m[2]:m[3]], line[m[4]:m[5]]
			pr = fmt.Sprintf("%s/%s#%s", owner, repo, line[m[6]:m[7]])
		case prev != "" && strings.TrimSpace(line[prevEnd:loc[0]]) == "":
			pr = prev
			pm := prRefRE.FindStringSubmatch(prev)
			owner, repo = pm[1], pm[2]
		default:
			prev = ""
			continue
		}
		prev, prevEnd = pr, loc[1]
		for _, d := range deps {
			on := fmt.Sprintf("%s/%s#%s", owner, repo, d[3])
			if d[1] != "" {
				on = fmt.Sprintf("%s/%s#%s", d[1], d[2], d[3])
			}
			if after == nil {
				after = map[string][]string{}
			}
			if !strings.EqualFold(on, pr) && !slices.ContainsFunc(after[pr], func(have string) bool { return strings.EqualFold(have, on) }) {
				after[pr] = append(after[pr], on)
			}
		}
	}
	b.WriteString(line[last:])
	return b.String(), after
}

// landing is where a project's open pull requests stand for merging.
type landing struct {
	// Ready can be merged now, in the order of the waves: approved, CI
	// not failing or running, and nothing it is on still open.
	Ready []string `json:"ready_to_merge,omitempty"`
	// WaitsOn is, for each of the others that is on something, what of
	// that is not merged yet.
	WaitsOn map[string][]string `json:"waits_on,omitempty"`
}

// on is what each pull request of the project is on, over all its waves,
// by the pull request in lower case.
func (p project) on() map[string][]string {
	out := map[string][]string{}
	for _, w := range p.Waves {
		for pr, list := range w.After {
			k := strings.ToLower(pr)
			for _, o := range list {
				if !slices.ContainsFunc(out[k], func(have string) bool { return strings.EqualFold(have, o) }) {
					out[k] = append(out[k], o)
				}
			}
		}
	}
	return out
}

// land works out the landing of a project from the pull requests whose
// state ws has (known). Names are compared without regard to case, as
// GitHub does.
func (p project) land(prs []myPR) landing {
	var l landing
	byKey := map[string]myPR{}
	for _, m := range prs {
		byKey[strings.ToLower(m.PR)] = m
	}
	on := p.on()
	seen := map[string]bool{}
	for _, w := range p.Waves {
		for _, pr := range w.PRs {
			k := strings.ToLower(pr)
			m, known := byKey[k]
			if seen[k] || !known || m.State != "OPEN" {
				continue
			}
			seen[k] = true
			var waits []string
			for _, base := range on[k] {
				if byKey[strings.ToLower(base)].State != "MERGED" {
					waits = append(waits, base)
				}
			}
			// A repository with no checks has none to pass. A review
			// is asked for: one that GitHub does not report as approved
			// is for the user to judge, not for ws to call ready.
			green := m.Checks == "SUCCESS" || m.Checks == ""
			switch {
			case len(waits) > 0:
				if l.WaitsOn == nil {
					l.WaitsOn = map[string][]string{}
				}
				l.WaitsOn[pr] = waits
			case !m.Draft && !m.Conflict && !m.Unsure && m.Review == "APPROVED" && green:
				l.Ready = append(l.Ready, pr)
			}
		}
	}
	return l
}

// shortPR is a pull request as a wave's line may name it beside another of
// the same repository: #n there, in full elsewhere.
func shortPR(pr, beside string) string {
	a, b := prRE.FindStringSubmatch(pr), prRE.FindStringSubmatch(beside)
	if a != nil && b != nil && strings.EqualFold(a[1]+"/"+a[2], b[1]+"/"+b[2]) {
		return "#" + a[3]
	}
	return pr
}

// landText says where a pull request stands for merging, after its state;
// "" when there is nothing to add.
func (l landing) landText(pr string) string {
	if slices.Contains(l.Ready, pr) {
		return "ready to merge"
	}
	if on := l.WaitsOn[pr]; len(on) > 0 {
		var names []string
		for _, o := range on {
			names = append(names, shortPR(o, pr))
		}
		return "waits on " + strings.Join(names, ", ")
	}
	return ""
}

// A base may be anyone's pull request, also one in none of the searches ws
// reads GitHub with, and those searches forget a merged one after a while.
// So ws keeps for itself which bases it has seen merged, and asks GitHub
// for the state of one it cannot see.

// baseAskEvery is how often GitHub is asked for a base in no search.
const baseAskEvery = 10 * time.Minute

// basesAsked bounds how many bases GitHub is asked about in one round, and
// basesAtOnce how many of those questions run at a time: PROJECT.md is a
// session's to write, and must not be a way to spend the user's GitHub
// allowance.
const (
	basesAsked  = 10
	basesAtOnce = 3
)

// baseState asks GitHub for one pull request's state: OPEN, MERGED or
// CLOSED. It gives up after a while: a stalled connection must not hold
// whoever waits.
func baseState(pr string) (string, error) {
	m := prRE.FindStringSubmatch(pr)
	if m == nil {
		return "", fmt.Errorf("%q is not a pull request", pr)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	b, err := exec.CommandContext(ctx, "gh", "api", fmt.Sprintf("repos/%s/%s/pulls/%s", m[1], m[2], m[3])).Output()
	if err != nil {
		return "", err
	}
	var got struct {
		State  string `json:"state"`
		Merged bool   `json:"merged"`
	}
	if err := json.Unmarshal(b, &got); err != nil {
		return "", err
	}
	if got.Merged {
		return "MERGED", nil
	}
	return strings.ToUpper(got.State), nil
}

// baseAsker asks GitHub beside the watcher's loop, which must never wait
// on the network: ask starts a question and answers with what an earlier
// one brought back.
type baseAsker struct {
	mu   sync.Mutex
	got  map[string]string
	busy map[string]bool
	from func(pr string) (string, error)
}

var errAsking = errors.New("asked, not answered yet")

func (a *baseAsker) ask(pr string) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	k := strings.ToLower(pr)
	if s, ok := a.got[k]; ok {
		delete(a.got, k)
		return s, nil
	}
	if a.busy == nil {
		a.got, a.busy = map[string]string{}, map[string]bool{}
	}
	if !a.busy[k] && len(a.busy) < basesAtOnce {
		a.busy[k] = true
		go func() {
			s, err := a.from(pr)
			a.mu.Lock()
			defer a.mu.Unlock()
			delete(a.busy, k)
			if err != nil {
				s = "" // not known: asked again after a while
			}
			a.got[k] = s
		}()
	}
	return "", errAsking
}

// bases is the watcher's asker.
var bases = &baseAsker{from: baseState}

// noteBases looks at every base the projects name and returns those that
// have merged since the last look, as the projects wrote them. What it
// learns is kept in p (Merged, Asked), for the caller to save.
func (p *prWatch) noteBases(ps map[string]project, gh ghCache, now time.Time, ask func(pr string) (string, error)) (merged []string) {
	state := map[string]string{}
	for pr, s := range gh.Closed {
		state[strings.ToLower(pr)] = s
	}
	for _, m := range gh.Mine {
		state[strings.ToLower(m.PR)] = m.State
	}
	if p.Merged == nil {
		p.Merged = map[string]int64{}
	}
	if p.Asked == nil {
		p.Asked = map[string]int64{}
	}
	named := map[string]bool{}
	// Those GitHub must be asked about: the one asked longest ago first,
	// so that a bound on how many are asked goes round all of them.
	var due []string
	for _, name := range slices.Sorted(maps.Keys(ps)) {
		on := ps[name].on()
		for _, dep := range slices.Sorted(maps.Keys(on)) {
			for _, base := range on[dep] {
				k := strings.ToLower(base)
				if named[k] {
					continue
				}
				named[k] = true
				if p.Merged[k] != 0 {
					continue
				}
				if state[k] == "" {
					if now.UnixMilli()-p.Asked[k] >= baseAskEvery.Milliseconds() {
						due = append(due, base)
					}
					continue
				}
				if state[k] == "MERGED" {
					p.Merged[k] = now.UnixMilli()
					merged = append(merged, base)
				}
			}
		}
	}
	slices.SortStableFunc(due, func(a, b string) int {
		return int(min(max(p.Asked[strings.ToLower(a)]-p.Asked[strings.ToLower(b)], -1), 1))
	})
	for _, base := range due[:min(len(due), basesAsked)] {
		// Counted as asked once it is answered: until then ask only
		// says that it is on its way.
		got, err := ask(base)
		if err != nil {
			continue
		}
		k := strings.ToLower(base)
		p.Asked[k] = now.UnixMilli()
		if got == "MERGED" {
			p.Merged[k] = now.UnixMilli()
			merged = append(merged, base)
		}
	}
	// What no project names any more is forgotten.
	maps.DeleteFunc(p.Merged, func(k string, _ int64) bool { return !named[k] })
	maps.DeleteFunc(p.Asked, func(k string, _ int64) bool { return !named[k] || p.Merged[k] != 0 })
	return merged
}

// baseMerged are the events for the pull requests that were on one that
// just merged: told at once, each merges the base branch in while the
// change is small.
func baseMerged(merged []string, ps map[string]project, urlOf func(pr string) string, at time.Time) []prEvent {
	var out []prEvent
	told := map[string]bool{}
	for _, base := range merged {
		for _, name := range slices.Sorted(maps.Keys(ps)) {
			on := ps[name].on()
			for _, w := range ps[name].Waves {
				for _, pr := range w.PRs {
					k := strings.ToLower(pr + " " + base)
					if told[k] || !slices.ContainsFunc(on[strings.ToLower(pr)], func(o string) bool { return strings.EqualFold(o, base) }) {
						continue
					}
					told[k] = true
					out = append(out, prEvent{PR: pr, URL: urlOf(pr), At: at,
						What: "what it is on, " + shortPR(base, pr) + ", merged: merge the base branch in now and resolve any conflict, while the change is small"})
				}
			}
		}
	}
	return out
}

// known is every pull request whose state ws has: the user's own, the
// others' that GitHub says are over, and the bases ws has seen merged.
func known(root string, c ghCache) []myPR {
	out := slices.Clone(c.Mine)
	// Whether each conflicts with its base is in the other read. GitHub
	// answers "unknown" for a while after a base moved, which is when a
	// conflict is most likely: then it is not ready, and what the watcher
	// last knew of it stands.
	prw := loadPRWatch(root)
	for i, m := range out {
		pulse := c.Pulses[m.PR]
		out[i].Conflict, out[i].Unsure = pulse.Conflict, pulse.MergeUnknown
		if old, ok := prw.Pulses[m.PR]; ok && pulse.MergeUnknown {
			out[i].Conflict = old.Conflict
		}
	}
	have := map[string]bool{}
	for _, m := range c.Mine {
		have[strings.ToLower(m.PR)] = true
	}
	for _, pr := range slices.Sorted(maps.Keys(c.Closed)) {
		if k := strings.ToLower(pr); !have[k] {
			have[k] = true
			out = append(out, myPR{PR: pr, State: c.Closed[pr]})
		}
	}
	merged := prw.Merged
	for _, k := range slices.Sorted(maps.Keys(merged)) {
		if !have[k] {
			out = append(out, myPR{PR: k, State: "MERGED"})
		}
	}
	return out
}
