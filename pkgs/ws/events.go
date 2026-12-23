package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// ws reads GitHub every minute. Comparing each read with the one before
// gives what changed on every pull request a workspace owns or reviews: CI
// finishing, a review, a reply, new commits, a conflict, a merge. Those are
// handed to the workspace's session as one short message, so that it does
// the next round by itself and then says where it stands (ws status), which
// is what tells the user. Nothing is pushed or posted by any of this.

// prPulse is where one open pull request stands, as one GitHub read saw it.
type prPulse struct {
	URL     string `json:"url"`
	Title   string `json:"title,omitempty"`
	Mine    bool   `json:"mine,omitempty"` // the user wrote it
	Author  string `json:"author,omitempty"`
	HeadRef string `json:"head_ref,omitempty"`
	Head    string `json:"head,omitempty"` // its newest commit
	// Its newest commit that is work on it: not a merge of the base
	// branch into it (github.go, work). And the one of those at which
	// its checks were last seen to pass, kept from read to read.
	Work   string `json:"work,omitempty"`
	Green  string `json:"green,omitempty"`
	Checks string `json:"checks,omitempty"` // that commit's check rollup
	// When its checks were first seen as they are now, for this newest
	// commit (Unix milliseconds): a session that says it waits on CI
	// after that knew of them (status.go, ciKnown).
	ChecksAt int64 `json:"checks_at,omitempty"`
	// When its newest commit was first seen (Unix milliseconds); 0 for
	// one that was there before ws noted it.
	HeadAt   int64 `json:"head_at,omitempty"`
	Conflict bool  `json:"conflict,omitempty"`
	// GitHub had not worked out whether it conflicts (it does that again
	// after every push to the base branch): Conflict is not to be trusted.
	MergeUnknown bool      `json:"merge_unknown,omitempty"`
	GoneSince    time.Time `json:"gone_since,omitzero"` // left the open searches, final state not yet known
	OtherAt      time.Time `json:"other_at,omitzero"`   // newest word from someone else, no bot
	OtherWho     string    `json:"other_who,omitempty"`
	OtherOn      string    `json:"other_on,omitempty"` // COMMENTED, APPROVED, CHANGES_REQUESTED, ...
	// The user has reviewed it, and its author has neither pushed nor
	// answered since: there is nothing for another review to say. Reviewed
	// is how (APPROVED, CHANGES_REQUESTED, COMMENTED) and ReviewedAt when.
	Reviewed   string    `json:"reviewed,omitempty"`
	ReviewedAt time.Time `json:"reviewed_at,omitzero"`
	// The review comments that open its threads which are resolved: a
	// reply drafted to one of them is no longer something to post.
	Resolved []int64 `json:"resolved,omitempty"`
}

// pulses is where each pull request of the three inbox searches stands.
func pulses(requested, mine, reviewed ghResult) map[string]prPulse {
	out := map[string]prPulse{}
	take := func(res ghResult, own, reviewedByUser bool) {
		me := res.Data.Viewer.Login
		for _, pr := range res.Data.Search.Nodes {
			key := fmt.Sprintf("%s#%d", pr.Repository.NameWithOwner, pr.Number)
			if _, ok := out[key]; ok || pr.URL == "" {
				continue
			}
			p := prPulse{URL: pr.URL, Title: pr.Title, Mine: own, Author: pr.Author.Login, HeadRef: pr.HeadRefName,
				Head: pr.HeadRefOid, Conflict: pr.Mergeable == "CONFLICTING", MergeUnknown: pr.Mergeable == "UNKNOWN"}
			p.Work, _ = pr.work()
			for _, t := range pr.ReviewThreads.Nodes {
				for _, c := range t.First.Nodes {
					if id, err := strconv.ParseInt(c.ID, 10, 64); err == nil && t.IsResolved {
						p.Resolved = append(p.Resolved, id)
					}
				}
			}
			if _, checks := pr.newest(); checks != "" {
				p.Checks = checks
			}
			p.OtherAt, p.OtherWho, p.OtherOn = activity(pr, func(a ghActor) bool {
				return !strings.EqualFold(a.Login, me) && !isBot(a)
			})
			// As the inbox has it for "re-review", the other way round:
			// the user's review is the last word.
			if reviewedByUser {
				mineAt, _, how := activity(pr, func(a ghActor) bool { return strings.EqualFold(a.Login, me) })
				authorAt, _, _ := activity(pr, func(a ghActor) bool { return strings.EqualFold(a.Login, pr.Author.Login) })
				_, committed := pr.work()
				if !mineAt.IsZero() && !committed.After(mineAt) && !authorAt.After(mineAt) {
					if how == "" {
						how = "COMMENTED"
					}
					p.Reviewed, p.ReviewedAt = how, mineAt
				}
			}
			out[key] = p
		}
	}
	take(mine, true, false)
	// Before reviewed: one asked of the user again is not settled.
	take(requested, false, false)
	take(reviewed, false, true)
	return out
}

// prEvent is one thing that changed on a pull request.
type prEvent struct {
	PR   string    `json:"pr"`
	What string    `json:"what"`
	URL  string    `json:"url"`
	At   time.Time `json:"at"`
	// Task marks what a task of the project said (PR is then the task's
	// workspace), for its manager: no change on a pull request.
	Task bool `json:"task,omitempty"`
	// Note marks what ws itself asks of the session, in What as a whole
	// sentence: no change on a pull request, and not from a task.
	Note bool `json:"note,omitempty"`
}

func failing(checks string) bool { return checks == "FAILURE" || checks == "ERROR" }

// diffPulses is what changed between two GitHub reads. Only what other
// people and CI did counts: a session's own push is no news to it. A pull
// request new to the searches has nothing to compare with, and the inbox
// shows it already.
func diffPulses(old, now map[string]prPulse, gh ghCache, at time.Time) []prEvent {
	var out []prEvent
	add := func(pr, url, what string) { out = append(out, prEvent{PR: pr, What: what, URL: url, At: at}) }
	for _, pr := range slices.Sorted(maps.Keys(now)) {
		n, o := now[pr], old[pr]
		if _, ok := old[pr]; !ok {
			continue
		}
		if n.Mine {
			switch {
			case failing(n.Checks) && (!failing(o.Checks) || o.Head != n.Head):
				add(pr, n.URL+"/checks", "CI failed")
			// Not again for the same work, when only the base branch
			// was merged in since it last passed.
			case n.Checks == "SUCCESS" && (o.Checks != "SUCCESS" || o.Head != n.Head) && (n.Work == "" || o.Green != n.Work):
				add(pr, n.URL+"/checks", "CI passed")
			}
			if n.Conflict && !o.Conflict {
				add(pr, n.URL, "it now conflicts with its base branch")
			}
		} else if o.Head != "" && n.Head != o.Head && (n.Work == "" || o.Work == "" || n.Work != o.Work) {
			// The base branch merged in, by a bot or by hand, is not
			// new commits to look at: the work is what it was.
			add(pr, n.URL+"/files", "@"+n.Author+" pushed new commits")
		}
		if n.OtherAt.After(o.OtherAt) && n.OtherWho != "" {
			add(pr, n.URL, "@"+n.OtherWho+" "+map[string]string{
				"APPROVED":          "approved it",
				"CHANGES_REQUESTED": "requested changes",
				"DISMISSED":         "dismissed a review",
			}[n.OtherOn]+commented(n.OtherOn))
		}
	}
	// Gone from the open searches: merged or closed, when GitHub says which.
	for _, pr := range slices.Sorted(maps.Keys(old)) {
		if _, ok := now[pr]; ok {
			continue
		}
		o := old[pr]
		switch finalState(pr, gh) {
		case "MERGED":
			add(pr, o.URL, "it merged")
		case "CLOSED":
			add(pr, o.URL, "it was closed without merging")
		}
	}
	return out
}

// finalState is MERGED or CLOSED for a pull request GitHub says is over, or
// "" while that is not known.
func finalState(pr string, gh ghCache) string {
	state := gh.Closed[pr]
	for _, m := range gh.Mine {
		if strings.EqualFold(m.PR, pr) && m.State != "OPEN" {
			state = m.State
		}
	}
	return state
}

// settle is a new read made fit to compare with the one before, and to keep
// for the next: a conflict GitHub had not worked out yet keeps its last
// known value, and a pull request that left the searches before GitHub said
// how it ended is kept, for a day, so that its merge is not missed when the
// list saying so came late.
func settle(old, now map[string]prPulse, gh ghCache, at time.Time) map[string]prPulse {
	out := maps.Clone(now)
	for pr, n := range out {
		if o, ok := old[pr]; ok && n.MergeUnknown {
			n.Conflict = o.Conflict
			out[pr] = n
		}
	}
	for pr, o := range old {
		if _, ok := out[pr]; ok || finalState(pr, gh) != "" {
			continue
		}
		if o.GoneSince.IsZero() {
			o.GoneSince = at
		}
		if at.Sub(o.GoneSince) < 24*time.Hour {
			out[pr] = o
		}
	}
	return out
}

// stillOpen is a read without the pull requests kept only until it is known
// how they ended.
func stillOpen(prs map[string]prPulse) map[string]prPulse {
	out := map[string]prPulse{}
	for pr, p := range prs {
		if p.GoneSince.IsZero() {
			out[pr] = p
		}
	}
	return out
}

// standing is what is wrong with the user's own pull requests as they stand,
// for the first read, which has no earlier one to compare with: failing CI
// and conflicts. What other people said is in the inbox already, and a
// session cannot tell from one read whether it has dealt with it.
func standing(now map[string]prPulse, at time.Time) []prEvent {
	var out []prEvent
	for _, pr := range slices.Sorted(maps.Keys(now)) {
		p := now[pr]
		if !p.Mine {
			continue
		}
		if failing(p.Checks) {
			out = append(out, prEvent{PR: pr, What: "CI is failing", URL: p.URL + "/checks", At: at})
		}
		if p.Conflict {
			out = append(out, prEvent{PR: pr, What: "it conflicts with its base branch", URL: p.URL, At: at})
		}
	}
	return out
}

func commented(on string) string {
	if on == "APPROVED" || on == "CHANGES_REQUESTED" || on == "DISMISSED" {
		return ""
	}
	return "commented"
}

// prWatch is what the watcher keeps between reads, beside the state file.
type prWatch struct {
	Fetched time.Time            `json:"fetched"` // the GitHub read Pulses are from
	Pulses  map[string]prPulse   `json:"pulses"`
	Pending map[string][]prEvent `json:"pending,omitempty"` // by workspace: not handed over yet
	Log     map[string][]prEvent `json:"log,omitempty"`     // by workspace: the latest, oldest first
	// By task: when it last said where it stands, as its manager was told.
	TaskSaid map[string]int64 `json:"task_said,omitempty"`
	// The bases projects name ("(on ...)" in PROJECT.md), in lower case:
	// when each was seen merged, and when GitHub was last asked about one
	// that is in none of the searches (deps.go).
	Merged map[string]int64 `json:"merged_bases,omitempty"`
	Asked  map[string]int64 `json:"asked_bases,omitempty"`
	// By workspace: the time of the newest finding taken from it
	// (found.go).
	Found map[string]int64 `json:"found,omitempty"`
	// By workspace: when its session was last asked for an update to
	// what it is linked to (linearpost.go).
	LinearAsked map[string]int64  `json:"linear_asked,omitempty"`
	LinearOwed  map[string]string `json:"linear_owed,omitempty"`
	// When a pull request of a workspace last merged, to check that its
	// linked issue was closed (linearops.go).
	LinearMerges map[string]merge `json:"linear_merges,omitempty"`
	// By workspace: the wait on a pull request that was over (merged or
	// closed) which its session was last told of, as the pull request and
	// when it said it waits.
	OverTold map[string]overTold `json:"over_told,omitempty"`
	// By workspace: the review the user gave of the pull request it had
	// staged one for, which its session was told of (as "<pr> <when>").
	ReviewedTold map[string]string `json:"reviewed_told,omitempty"`
	// By workspace: the fault of its status (audit.go) that its session
	// was last asked to put right, and when.
	AuditTold map[string]auditTold `json:"audit_told,omitempty"`
}

func prWatchPath(root string) string { return filepath.Join(filepath.Dir(root), ".ws", "prs.json") }

func loadPRWatch(root string) prWatch {
	var p prWatch
	if b, err := os.ReadFile(prWatchPath(root)); err == nil {
		_ = json.Unmarshal(b, &p)
	}
	return p
}

func (p prWatch) save(root string) error {
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	path := prWatchPath(root)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// wokenFor is a short account of the events, for the list.
func wokenFor(evs []prEvent) string {
	var parts []string
	for _, e := range evs {
		if s := e.PR + " " + e.What; !slices.Contains(parts, s) {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, "; ")
}

// wakeText is the message a session is handed.
func wakeText(evs []prEvent) string {
	var parts, tasks []string
	var notes []string
	for _, e := range evs {
		if e.Task {
			tasks = append(tasks, e.PR+" "+e.What)
			continue
		}
		if e.Note {
			notes = append(notes, "[ws] "+e.What)
			continue
		}
		parts = append(parts, fmt.Sprintf("%s: %s (%s)", e.PR, e.What, e.URL))
	}
	var out []string
	if len(parts) > 0 {
		out = append(out, "[ws] Changes on your pull requests since you last looked: "+strings.Join(parts, "; ")+
			". Handle them now, without asking first, as your CLAUDE.md says for each kind of change. Push and post nothing.")
	}
	if len(tasks) > 0 {
		out = append(out, "[ws] Changes in your project, from its tasks: "+strings.Join(tasks, "; ")+
			". Read what each did (ws log <task>), give it its next step if it has one (ws send <task> '...'), and keep PROJECT.md current.")
	}
	out = append(out, notes...)
	return strings.Join(out, " ") + " Finish by saying where this stands with ws status."
}

// taskEvents is what a project's tasks have said since their manager was
// last told, by manager: a task that now asks, is blocked, has something to
// read or is done. said is when each task last spoke, and is brought up to
// date. A task seen for the first time is only noted: what it said before
// it was a task is no news.
func taskEvents(root string, ps map[string]project, st state, said map[string]int64, now time.Time) map[string][]prEvent {
	out := map[string][]prEvent{}
	for _, name := range slices.Sorted(maps.Keys(ps)) {
		for _, task := range tasksOf(root, ps[name], st) {
			d, ok := loadDeclared(filepath.Join(root, task))
			if !ok {
				continue
			}
			was, seen := said[task]
			said[task] = d.At
			if !seen || was == d.At || !slices.Contains([]string{"asking", "blocked", "review", "done"}, d.State) {
				continue
			}
			out[name] = append(out[name], prEvent{PR: task, Task: true, At: now, What: fmt.Sprintf("says %s: %q", d.State, d.Line)})
		}
	}
	return out
}

// wakeGap is the least time between two messages to one session, so that a
// flurry of comments is one round of work.
const wakeGap = 3 * time.Minute

// ignoredFor is how long a session may sit at its prompt after being woken
// without saying where it stands before the list says so.
const ignoredFor = 15 * time.Minute

// owners maps each pull request to the workspace whose session it belongs
// to: one that named it (ws status --pr), its project's, or its own review
// workspace. Only workspaces that exist are named.
func owners(root string, ps map[string]project, gh ghCache, said map[string]string, prs map[string]prPulse, live func(ws string) bool) map[string]string {
	out := map[string]string{}
	for pr, p := range prs {
		ws := said[strings.ToLower(pr)] // as typed by a session, in any case
		if ws == "" {
			ws = projectOf(ps, gh.Mine, pr, p.HeadRef)
			// A project's pull request with a workspace of its own is that
			// task's while that has a session: it does the round, and its
			// manager hears of it. With none, the manager gets the change,
			// which nobody else would.
			if own := prWorkspace(root, ghItem{PR: pr}, nil); ws != "" && own != "" && live != nil && live(own) {
				ws = own
			}
		}
		if ws == "" {
			ws = prWorkspace(root, ghItem{PR: pr, HeadRef: p.HeadRef}, nil)
		}
		if ws != "" && exists(root, ws) {
			out[pr] = ws
		}
	}
	return out
}

// wakeDecision is what to do with a workspace's pending events now: send
// them, hold them (a question is on its screen, which a message would be
// typed into), or wait (no session running, or one was woken lately).
func wakeDecision(running bool, in []session, last time.Time, now time.Time) (send, held bool) {
	switch {
	case !running || len(in) != 1:
		return false, false
	case in[0].Status == "waiting":
		return false, true
	case now.Sub(last) < wakeGap:
		return false, false
	}
	return true, false
}

// pendingLimit and pendingAge bound what waits for a session that is not
// running: what is older says nothing about now.
const (
	pendingLimit = 20
	pendingAge   = 24 * time.Hour
)

// trimPending is what is still worth handing a session of evs: not older
// than a day, the newest twenty, and for a pull request that has since
// merged or closed only that.
func trimPending(evs []prEvent, now time.Time) []prEvent {
	over := map[string]bool{}
	for _, e := range evs {
		if strings.HasPrefix(e.What, "it merged") || strings.HasPrefix(e.What, "it was closed") {
			over[e.PR] = true
		}
	}
	var out []prEvent
	for _, e := range evs {
		ends := strings.HasPrefix(e.What, "it merged") || strings.HasPrefix(e.What, "it was closed")
		if now.Sub(e.At) > pendingAge || over[e.PR] && !ends {
			continue
		}
		out = append(out, e)
	}
	if len(out) > pendingLimit {
		out = out[len(out)-pendingLimit:]
	}
	return out
}

// wakeResult is how a hand-over that ran beside the watch loop went.
type wakeResult struct {
	ws    string
	sent  int       // how many of the workspace's pending events it carried
	about string    // what they were, for the list
	at    time.Time // when it began: a turn the message started begins after it
	err   error
}

// wakeSessions takes the latest GitHub read, queues what changed for the
// workspace each change belongs to, and hands one workspace's queue to its
// session, beside the loop, since that takes a few seconds. It returns what
// it did, for the watcher's log.
func (wt *watcher) wakeSessions(w world, home string, gh ghCache, hs []holder, now time.Time) []string {
	var log []string
	if wt.prw == nil {
		p := loadPRWatch(w.root)
		wt.prw = &p
		wt.wakeDone = make(chan wakeResult, 1)
	}
	prw := wt.prw
	if prw.Pending == nil {
		prw.Pending = map[string][]prEvent{}
	}
	if prw.Log == nil {
		prw.Log = map[string][]prEvent{}
	}

	// A hand-over that finished since the last round.
	select {
	case r := <-wt.wakeDone:
		wt.waking = false
		if r.err != nil && !errors.Is(r.err, errStuck) { // stuck: sent, then a menu came up
			log = append(log, fmt.Sprintf("%s: could not hand over %d changes: %s", r.ws, r.sent, r.err))
			break
		}
		// What arrived while it was sent waits for the next round.
		if rest := prw.Pending[r.ws]; len(rest) > r.sent {
			prw.Pending[r.ws] = rest[r.sent:]
		} else {
			delete(prw.Pending, r.ws)
		}
		_ = prw.save(w.root)
		markWoken(w.statePath, r.ws, func(k *woken) { *k = woken{At: r.at.UnixMilli(), For: r.about} })
		log = append(log, fmt.Sprintf("%s: woken for %s", r.ws, r.about))
	default:
	}

	st, err := loadState(w.statePath)
	if err != nil {
		return log
	}
	mergedFor := map[string]string{} // the workspaces a pull request of which merged this round, with its title and branch
	if gh.Pulses != nil && gh.Fetched.After(prw.Fetched) {
		fresh := settle(prw.Pulses, gh.Pulses, gh, gh.Fetched)
		// The first read has nothing to compare with: what is wrong already
		// is raised once instead.
		evs := standing(stillOpen(fresh), gh.Fetched)
		if prw.Pulses != nil {
			carryGreen(prw.Pulses, fresh, gh.Fetched)
			evs = diffPulses(prw.Pulses, stillOpen(fresh), gh, gh.Fetched)
		}
		// A pull request that was on one that has merged is told so at
		// once (deps.go). Once per read of GitHub: a base in none of its
		// searches is asked about by itself.
		if merged := prw.noteBases(loadProjects(w.root), gh, now, bases.ask); len(merged) > 0 {
			// As GitHub spells each pull request, whatever PROJECT.md
			// wrote: that is how its owner is found.
			spelt := map[string]string{}
			for pr := range fresh {
				spelt[strings.ToLower(pr)] = pr
			}
			for _, e := range baseMerged(merged, loadProjects(w.root), func(pr string) string { u, _ := prURL(pr); return u }, gh.Fetched) {
				if pr, ok := spelt[strings.ToLower(e.PR)]; ok {
					e.PR = pr
					if u := fresh[pr].URL; u != "" {
						e.URL = u
					}
				}
				evs = append(evs, e)
			}
		}
		if len(evs) > 0 {
			// A session ws stopped for being idle counts as there: it is
			// started for what is handed to it (idle.go).
			said := map[string]string{}
			there := map[string]bool{}
			for _, h := range hs {
				there[h.Workspace] = h.Workspace != ""
			}
			for ws := range st.Idled {
				there[ws] = true
			}
			for _, r := range loadRunning(w.statePath) {
				if _, sleeps := asleep(w.statePath, st, w.root, filepath.Base(r.Dir)); sleeps && filepath.Dir(r.Dir) == w.root {
					there[filepath.Base(r.Dir)] = true
				}
			}
			for ws, ok := range there {
				if !ok {
					continue
				}
				if d, ok := loadDeclared(filepath.Join(w.root, ws)); ok && d.PR != "" {
					said[strings.ToLower(d.PR)] = ws
				}
			}
			own := owners(w.root, loadProjects(w.root), gh, said, maps2(prw.Pulses, fresh), func(ws string) bool {
				_, ok := holderIn(w.root, filepath.Join(w.root, ws))
				_, idle := asleep(w.statePath, st, w.root, ws)
				return ok || idle
			})
			for _, e := range evs {
				ws := own[e.PR]
				if ws == "" || st.NoWake[ws] {
					continue
				}
				prw.Pending[ws] = trimPending(append(prw.Pending[ws], e), now)
				prw.Log[ws] = append(prw.Log[ws], e)
				if n := len(prw.Log[ws]); n > 20 {
					prw.Log[ws] = prw.Log[ws][n-20:]
				}
				log = append(log, fmt.Sprintf("%s: %s %s", ws, e.PR, e.What))
				if strings.HasPrefix(e.What, "it merged") {
					mergedFor[ws] += " " + strings.ToLower(fresh[e.PR].Title+" "+fresh[e.PR].HeadRef)
				}
			}
		}
		prw.Fetched, prw.Pulses = gh.Fetched, fresh
		_ = prw.save(w.root)
	}

	// What a project's tasks said goes to its manager, the same way.
	if prw.TaskSaid == nil {
		prw.TaskSaid = map[string]int64{}
	}
	before := maps.Clone(prw.TaskSaid)
	for ws, evs := range taskEvents(w.root, loadProjects(w.root), st, prw.TaskSaid, now) {
		if st.NoWake[ws] {
			continue
		}
		prw.Pending[ws] = trimPending(append(prw.Pending[ws], evs...), now)
		for _, e := range evs {
			log = append(log, fmt.Sprintf("%s: %s %s", ws, e.PR, e.What))
		}
	}
	if !maps.Equal(before, prw.TaskSaid) {
		_ = prw.save(w.root)
	}

	// What sessions found outside their tasks: kept, and a task's told to
	// its manager the same way (found.go).
	if prw.Found == nil {
		prw.Found = map[string]int64{}
	}
	// A session that waits on a pull request which has merged or closed
	// is told so, once: it has things to tidy up, and the user nothing to
	// do (status.go, waitOver). Whichever way the merge was noticed, and
	// whoever else was told of it.
	if now.Sub(wt.overAt) > time.Minute {
		wt.overAt = now
		for ws, e := range oversToTell(w, st, hs, gh, prw, now) {
			prw.Pending[ws] = trimPending(append(prw.Pending[ws], e), now)
			log = append(log, fmt.Sprintf("%s: %s %s (it waits on it)", ws, e.PR, e.What))
		}
		// And one whose staged review the user's own review has
		// overtaken, with its manager: neither names it as a step again.
		for ws, e := range reviewedToTell(w, st, hs, gh, prw, now) {
			prw.Pending[ws] = trimPending(append(prw.Pending[ws], e), now)
			log = append(log, fmt.Sprintf("%s: told that %s was reviewed already", ws, e.PR))
		}
		_ = prw.save(w.root)
	}
	reach := func(project string) string {
		switch {
		case st.NoWake[project]:
			return reachNever
		case func() bool { _, ok := asleep(w.statePath, st, w.root, project); return ok }(): // stopped: started for it
			return reachNow
		case !slices.ContainsFunc(hs, func(h holder) bool { return h.Name == project || filepath.Base(h.Dir) == project }):
			return reachLater
		}
		return reachNow
	}
	found, fevs := gatherFound(w.root, loadProjects(w.root), st, prw.Found, now, reach)
	// What the lookout found about a pull request goes to the session
	// that has it, to check and put right: not to the user to pass on.
	for i, fd := range found {
		if fd.Workspace != lookoutName || fd.PR == "" || !wsMadeName(st, lookoutName) {
			continue
		}
		owner := prOwner(w.root, loadProjects(w.root), gh, fd.PR)
		// Only to one that runs or is started for it: else it stays on
		// the user's list.
		if owner == "" || owner == lookoutName || reach(owner) != reachNow {
			continue
		}
		found[i].Project = owner
		prw.Pending[owner] = trimPending(append(prw.Pending[owner], prEvent{PR: fd.PR, Note: true, At: now,
			What: "The lookout, a session that reads what is done on GitHub in the user's name, says of " + fd.PR + ": " + fmt.Sprintf("%q", fd.What) + ". Check that against the pull request as it is now. Where it is right, put it right as you would a review comment (the change staged, a reply or a corrected description drafted) and say where you stand with ws status; where it is wrong or settled already, say so in a line and go on"}), now)
		log = append(log, fmt.Sprintf("%s: handed what the lookout found about %s", owner, fd.PR))
	}
	if len(found) > 0 {
		if err := saveFound(foundPath(w.statePath), found); err != nil {
			log = append(log, "found: "+err.Error())
		}
		for ws, evs := range fevs {
			prw.Pending[ws] = trimPending(append(prw.Pending[ws], evs...), now)
			for _, e := range evs {
				log = append(log, fmt.Sprintf("%s: %s %s", ws, e.PR, e.What))
			}
		}
		_ = prw.save(w.root)
	}
	// What is linked to the tracker is asked for an update: when a pull
	// request of it merged, and weekly (linearpost.go).
	if prw.LinearAsked == nil {
		prw.LinearAsked = map[string]int64{}
	}
	if prw.LinearOwed == nil {
		prw.LinearOwed = map[string]string{}
	}
	wasAsked, wasOwed := maps.Clone(prw.LinearAsked), maps.Clone(prw.LinearOwed)
	for ws, evs := range linearAsks(w.root, st, prw.LinearAsked, prw.LinearOwed, slices.Sorted(maps.Keys(mergedFor)), func(ws string) bool {
		_, ok := holderIn(w.root, filepath.Join(w.root, ws))
		_, idle := asleep(w.statePath, st, w.root, ws)
		return ok || idle
	}, now) {
		prw.Pending[ws] = trimPending(append(prw.Pending[ws], evs...), now)
		log = append(log, fmt.Sprintf("%s: asked for an update to Linear", ws))
	}
	if !maps.Equal(wasAsked, prw.LinearAsked) || !maps.Equal(wasOwed, prw.LinearOwed) {
		_ = prw.save(w.root)
	}
	// What ran beside this loop has to tell sessions (verify.go).
	if gave := giveUps.take(); len(gave) > 0 {
		for ws, evs := range gave {
			prw.Pending[ws] = trimPending(append(prw.Pending[ws], evs...), now)
			for _, e := range evs {
				log = append(log, fmt.Sprintf("%s: %s %s", ws, e.PR, e.What))
			}
		}
		_ = prw.save(w.root)
	}
	// What comes in by itself goes on the intake list: what the sources
	// say is waiting (source.go), and what a session of no project found.
	iss := takeSources(sources(), now)
	if len(iss) > 0 {
		// What is linked to a workspace is work there is, not work coming in.
		lst, _ := loadState(w.statePath)
		iss = unlinked(iss, liveLinks(w.root, lst.Links))
	}
	noteSources(w.statePath, sources())
	// A linked issue still open well after its work merged.
	if len(mergedFor) > 0 {
		if prw.LinearMerges == nil {
			prw.LinearMerges = map[string]merge{}
		}
		for ws, said := range mergedFor {
			m := prw.LinearMerges[ws]
			if now.Sub(time.UnixMilli(m.At)) > closeAfter {
				m.Said = "" // an earlier merge, checked already
			}
			prw.LinearMerges[ws] = merge{At: now.UnixMilli(), Said: short(m.Said+" "+said, 2000)}
		}
		_ = prw.save(w.root)
	}
	var open []leftOpen
	if len(prw.LinearMerges) > 0 {
		lst, _ := loadState(w.statePath)
		live, ps := liveLinks(w.root, lst.Links), loadProjects(w.root)
		ofProject, alone := map[string][]tie{}, map[string]bool{}
		for ws := range prw.LinearMerges {
			_, isProject := ps[ws]
			if m := managerOf(w.root, ws, ps, lst); m != "" {
				ofProject[ws] = live[m]
			} else if !isProject {
				alone[ws] = true
			}
		}
		open = unclosed(live, ofProject, alone, loadRefs(w.root), prw.LinearMerges, now)
		// Past a week, or with no link left to check, a merge is no longer watched.
		for ws, m := range prw.LinearMerges {
			if len(live[ws])+len(ofProject[ws]) == 0 || now.Sub(time.UnixMilli(m.At)) > 7*24*time.Hour {
				delete(prw.LinearMerges, ws)
				_ = prw.save(w.root)
			}
		}
	}
	if len(iss) > 0 || len(found) > 0 || len(open) > 0 {
		added := 0
		if err := intakeLocked(w.statePath, func(l *intakeList) (bool, error) {
			before := len(l.Items)
			changed := l.takeIn(iss, found, now)
			for _, o := range open {
				if l.add(o.Text, "ws: not closed on Linear", o.URL, o.Key, now) > 0 {
					changed = true
				}
			}
			added = len(l.Items) - before
			return changed, nil
		}); err != nil {
			log = append(log, "intake: "+err.Error())
		} else if added > 0 {
			log = append(log, fmt.Sprintf("intake: %s came in", plural(added, "item")))
		}
	}

	if wt.waking {
		return log // one hand-over at a time
	}
	// The sessions of the more pressing work are told first.
	pri := workspacePri(w.root, st, loadProjects(w.root), priFactsOf(w.root, loadProjects(w.root), st))
	for _, ws := range slices.SortedFunc(maps.Keys(prw.Pending), func(a, b string) int {
		if d := priRank(pri(a)) - priRank(pri(b)); d != 0 {
			return d
		}
		return strings.Compare(a, b)
	}) {
		evs := trimPending(prw.Pending[ws], now)
		if len(evs) == 0 || st.NoWake[ws] {
			delete(prw.Pending, ws)
			_ = prw.save(w.root)
			if st.Woken[ws].Held > 0 {
				markWoken(w.statePath, ws, func(k *woken) { k.Held = 0 })
			}
			continue
		}
		prw.Pending[ws] = evs
		i := slices.IndexFunc(hs, func(h holder) bool { return h.Workspace == ws })
		var in []session
		if i >= 0 {
			in = sessionsIn(hs[i], w.sessionsDir)
		}
		// Stopped by ws for being idle: started, conversation carried
		// on, and handed what waits. Tried again only after a while when
		// that fails (no room under the cap, say).
		if _, was := asleep(w.statePath, st, w.root, ws); i < 0 && was && exists(w.root, ws) {
			if now.Sub(wt.tried[ws]) < 2*time.Minute {
				continue
			}
			if wt.tried == nil {
				wt.tried = map[string]time.Time{}
			}
			wt.tried[ws] = now
			wt.waking = true
			text, about := wakeText(evs), wokenFor(evs)
			go func() {
				at := time.Now()
				err := wakeUp(w, loadConfig(), ws)
				if err == nil {
					at = time.Now()
					err = send(w.root, w.sessionsDir, home, ws, text)
				}
				wt.wakeDone <- wakeResult{ws: ws, sent: len(evs), about: about, at: at, err: err}
			}()
			break
		}
		due, held := wakeDecision(i >= 0, in, time.UnixMilli(st.Woken[ws].At), now)
		if held && st.Woken[ws].Held != len(evs) {
			markWoken(w.statePath, ws, func(k *woken) { k.Held = len(evs) })
		}
		if !due {
			continue
		}
		wt.waking = true
		name, text, about := hs[i].Name, wakeText(evs), wokenFor(evs)
		go func() {
			at := time.Now()
			wt.wakeDone <- wakeResult{ws: ws, sent: len(evs), about: about, at: at,
				err: send(w.root, w.sessionsDir, home, name, text)}
		}()
		break
	}
	return log
}

// woken is the last time ws handed a session changes on its pull requests.
type woken struct {
	At   int64  `json:"at"`             // Unix milliseconds
	For  string `json:"for"`            // what changed, in short
	Held int    `json:"held,omitempty"` // changes waiting behind a question on its screen
}

// markWoken updates a workspace's record in the state file.
func markWoken(statePath, ws string, change func(*woken)) {
	// Under the state's lock: other things write the state beside the
	// watcher's loop (idle.go), and a save of an older copy would undo them.
	_ = verifyLocked(statePath, func() error {
		st, err := loadState(statePath)
		if err != nil {
			return err
		}
		if st.Woken == nil {
			st.Woken = map[string]woken{}
		}
		k := st.Woken[ws]
		change(&k)
		st.Woken[ws] = k
		return st.save(statePath)
	})
}

func maps2(a, b map[string]prPulse) map[string]prPulse {
	out := make(map[string]prPulse, len(a)+len(b))
	for k, v := range a {
		out[k] = v
	}
	for k, v := range b {
		out[k] = v
	}
	return out
}

// carryGreen notes, on what was just read, the work at which each pull
// request's checks were last seen to pass: now, or as the read before had
// it. In the read before it stays as it was, for comparing.
func carryGreen(old, fresh map[string]prPulse, now time.Time) {
	for pr, n := range fresh {
		n.Green = old[pr].Green
		if n.Checks == "SUCCESS" && n.Work != "" {
			n.Green = n.Work
		}
		// When its checks, and its newest commit, were first seen as they
		// are now.
		n.ChecksAt, n.HeadAt = now.UnixMilli(), now.UnixMilli()
		if o, ok := old[pr]; ok {
			// New commits are a change of its work: a merge of the base
			// branch moves its head and is nothing new to look at.
			if o.Head == n.Head || (n.Work != "" && o.Work == n.Work) {
				n.HeadAt = o.HeadAt
			}
			// 1 was once written for "not known".
			if o.Head == n.Head && o.Checks == n.Checks && o.ChecksAt > 1 {
				n.ChecksAt = o.ChecksAt
			}
		}
		fresh[pr] = n
	}
}

// oversToTell is, by workspace, the news that the pull request its
// session waits on has merged or closed, for the sessions not yet told:
// those that run, and those ws starts for news. It notes whom it gives.
func oversToTell(w world, st state, hs []holder, gh ghCache, prw *prWatch, now time.Time) map[string]prEvent {
	out := map[string]prEvent{}
	names := map[string]bool{}
	for _, h := range hs {
		if h.Workspace != "" {
			names[h.Workspace] = true
		}
	}
	for ws := range st.Idled {
		names[ws] = true
	}
	for _, r := range loadRunning(w.statePath) {
		if filepath.Dir(r.Dir) == w.root {
			names[filepath.Base(r.Dir)] = true
		}
	}
	for ws := range names {
		if st.NoWake[ws] || !exists(w.root, ws) {
			continue
		}
		dir := filepath.Join(w.root, ws)
		d, ok := loadDeclared(dir)
		if !ok || !d.current() || d.State != "waiting" {
			continue
		}
		if d.PR == "" { // a review workspace speaks of its pull request
			d.PR = reviewOf(dir)
		}
		// Once for a pull request and how it ended, however often its
		// session says again that it waits on it.
		how := prOver(d.PR, gh)
		if t := prw.OverTold[ws]; how == "" || (t.PR == strings.ToLower(d.PR) && t.How == how) {
			continue
		}
		if prw.OverTold == nil {
			prw.OverTold = map[string]overTold{}
		}
		prw.OverTold[ws] = overTold{PR: strings.ToLower(d.PR), How: how, At: now.UnixMilli()}
		// Told of it already, by the pull request's own news: not twice.
		// Told of it already, by the pull request's own news: not twice,
		// and what it said since then is its answer.
		told := false
		for _, e := range append(slices.Clone(prw.Pending[ws]), prw.Log[ws]...) {
			if strings.EqualFold(e.PR, d.PR) && (strings.HasPrefix(e.What, "it merged") || strings.HasPrefix(e.What, "it was closed")) {
				told = true
				prw.OverTold[ws] = overTold{PR: strings.ToLower(d.PR), How: how, At: e.At.UnixMilli()}
			}
		}
		if told {
			continue
		}
		url := ""
		if m := prRE.FindStringSubmatch(d.PR); m != nil {
			url = fmt.Sprintf("https://github.com/%s/%s/pull/%s", m[1], m[2], m[3])
		}
		out[ws] = prEvent{PR: d.PR, What: how, URL: url, At: now}
	}
	return out
}

// reviewedToTell is, by workspace, the news that a review its session
// staged has nothing left to say: the user reviewed that pull request
// after it was staged, and its author has pushed or answered nothing
// since. Told once for each such review, to the session and to its
// project's manager, so that neither goes on naming it as the user's
// step. Only sessions ws can reach: those that run, and those it starts
// for news.
func reviewedToTell(w world, st state, hs []holder, gh ghCache, prw *prWatch, now time.Time) map[string]prEvent {
	out := map[string]prEvent{}
	names := map[string]bool{}
	for _, h := range hs {
		if h.Workspace != "" {
			names[h.Workspace] = true
		}
	}
	for ws := range st.Idled {
		names[ws] = true
	}
	var ps map[string]project
	for _, ws := range slices.Sorted(maps.Keys(names)) {
		if st.NoWake[ws] || !exists(w.root, ws) {
			continue
		}
		dir := filepath.Join(w.root, ws)
		d, ok := loadDeclared(dir)
		if !ok || !d.current() || d.State != "review" || (d.Do != "" && d.Do != "post") {
			continue
		}
		pr := d.PR
		if pr == "" {
			pr = reviewOf(dir)
		}
		p, ok := gh.Pulses[pr]
		// An update for the tracker is still its to post, whatever became
		// of its review.
		if !ok || pr == "" || p.Reviewed == "" || !p.ReviewedAt.After(time.UnixMilli(d.At)) || len(openDrafts(dir, "")) > 0 || offersLinear(dir) {
			continue
		}
		key := strings.ToLower(pr) + " " + p.ReviewedAt.UTC().Format(time.RFC3339)
		if prw.ReviewedTold == nil {
			prw.ReviewedTold = map[string]string{}
		}
		how := strings.ToLower(strings.ReplaceAll(p.Reviewed, "_", " "))
		// One piece of news for a session a round: what does not fit now
		// is not marked as told, and comes the next round.
		if _, has := out[ws]; !has && prw.ReviewedTold[ws] != key {
			prw.ReviewedTold[ws] = key
			out[ws] = prEvent{PR: pr, URL: p.URL, At: now, Note: true,
				What: fmt.Sprintf("The user has reviewed %s themselves (%s) since you staged your review, and its author has pushed or answered nothing since: there is nothing left to post, and your row is no longer shown as their step. Say `ws status done \"...\"`. Only if your review holds something theirs did not cover and that must still be said, say what in one line with `ws status review ... --do post`.", pr, how)}
		}
		// Its manager, which may name the task's posting in its own line:
		// told of each such task, whenever it can be reached.
		if ps == nil {
			ps = loadProjects(w.root)
		}
		for _, name := range slices.Sorted(maps.Keys(ps)) {
			if name == ws || !st.Managers[name] || !names[name] || st.NoWake[name] || !slices.Contains(tasksOf(w.root, ps[name], st), ws) {
				continue
			}
			mkey := ws + " " + key
			if _, has := out[name]; has || prw.ReviewedTold["manager "+name+" "+ws] == mkey {
				continue
			}
			prw.ReviewedTold["manager "+name+" "+ws] = mkey
			out[name] = prEvent{PR: pr, URL: p.URL, At: now, Note: true,
				What: fmt.Sprintf("The review your task %s staged for %s has nothing left to post: the user reviewed it themselves (%s) and its author has pushed nothing since. Do not name it as a step of theirs. Say your status again without it.", ws, pr, how)}
		}
	}
	return out
}

// prOwner is the workspace that has a pull request: its own task's, else
// the project's that names it; "" for none.
func prOwner(root string, ps map[string]project, gh ghCache, pr string) string {
	head := gh.Pulses[pr].HeadRef
	if own := prWorkspace(root, ghItem{PR: pr, HeadRef: head}, nil); own != "" && exists(root, own) {
		return own
	}
	if p := projectOf(ps, gh.Mine, pr, head); p != "" && exists(root, p) {
		return p
	}
	return ""
}
