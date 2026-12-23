package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// watcher turns state changes into bar text and notifications.
type watcher struct {
	root   string
	status map[string]string // session ID to last seen status
	level  map[string]string // row ID to last seen level
	said   map[string]bool   // sessions that say where they stand, by ID
	prw    *prWatch          // where each pull request stood at the last GitHub read (events.go)
	// A hand-over of pull request changes to a session, running beside the
	// loop, and where it reports how it went.
	waking   bool
	wakeDone chan wakeResult
	// When starting a stopped session for what waits was last tried.
	tried map[string]time.Time
	// When sessions waiting on a finished pull request were last looked for.
	auditAt time.Time // when sessions were last asked to put their status right
	overAt  time.Time
	prs     map[string]bool // GitHub items seen, by URL and state; nil before the first fetch
	warned  map[string]bool // account limits already warned about, by limit and reset

	// Workspaces whose session ws has just restarted: its coming back to its
	// prompt is not news.
	quiet       func(ws string) bool
	toldStopped bool            // the popup about stopped sandboxes was shown
	reminded    map[string]bool // reminders already announced, by name and due time
}

// usageNotes warns once per limit and reset when the live account passes
// 90%, naming the account with the most room.
func (w *watcher) usageNotes(accs []account, auto bool) (notes []string) {
	for _, acc := range accs {
		if !acc.Live || acc.Usage == nil {
			continue
		}
		for _, l := range acc.Usage.Limits {
			// The reset time differs by a fraction of a second on every reading.
			key := l.Label + " " + l.Resets.Round(time.Minute).String()
			if l.Percent < 90 || w.warned[key] {
				continue
			}
			w.warned[key] = true
			note := fmt.Sprintf("Claude %s is at %.0f%% of its %s limit", acc.Name, l.Percent, l.Label)
			// With an order set ws switches by itself: no hint to.
			if alt, al, ok := alternative(accs, l.Label); ok && !auto {
				note += fmt.Sprintf("; ws account use %s (%.0f%%)", alt.Name, al.Percent)
			}
			notes = append(notes, note)
		}
	}
	return notes
}

// step takes the current live sessions and the workspace (or, outside the
// workspaces, directory) whose window has focus ("" if none), and returns a notification for each session that
// stopped working out of sight.
func (w *watcher) step(sessions []session, focused string) (notes []string) {
	status := map[string]string{}
	for _, s := range sessions {
		status[s.SessionID] = s.Status
		ws := workspaceOf(w.root, s.Cwd)
		where := ws
		if where == "" {
			where = filepath.Clean(s.Cwd)
		}
		// Both resolved: the session records its directory without symlinks.
		if s.Status == "busy" || resolve(where) == resolve(focused) || w.status[s.SessionID] != "busy" {
			continue
		}
		if w.quiet != nil && w.quiet(ws) {
			continue
		}
		if w.said[s.SessionID] {
			continue // it says itself where it stands: moved reports that
		}
		name := ws
		switch {
		case ws == "" && s.Name != "":
			name = s.Name
		case ws == "":
			name = s.Cwd
		case s.Name != "" && s.Name != ws:
			name = ws + " (" + s.Name + ")"
		}
		what := "finished"
		if s.Status == "waiting" {
			what = "needs input"
		}
		notes = append(notes, name+" "+what)
	}
	w.status = status
	return notes
}

// moved returns a notification for each row that has come to need the user
// since the last call: a session that says it is asking or blocked, one with
// something for them to review, and one whose wait on others is over. A
// session that only went to wait on CI or an author is no news. The row whose
// window has the focus is being looked at already.
func (w *watcher) moved(rs []row, focused string) (notes []string) {
	level := map[string]string{}
	said := map[string]bool{}
	for _, r := range rs {
		id := r.SessionID
		if id == "" {
			id = r.Kind + ":" + r.Name()
		}
		level[id] = r.Level
		if r.Eff == "" {
			continue // step speaks for a session that does not say where it stands
		}
		said[r.SessionID] = true
		was, known := w.level[id]
		if !known || was == r.Level || resolve(r.Workspace) == resolve(focused) {
			continue
		}
		what := r.Note
		if what == "" {
			what = r.Line
		}
		switch {
		case r.Level == act && what == "": // a question on its screen
			notes = append(notes, fmt.Sprintf("Needs you: %s: has a question for you", r.Name()))
		case r.Level == act:
			notes = append(notes, fmt.Sprintf("Needs you: %s: %s: %s", r.Name(), r.Eff, what))
		case r.Level == turn && what == "":
			notes = append(notes, fmt.Sprintf("To review: %s: finished", r.Name()))
		case r.Level == turn:
			notes = append(notes, fmt.Sprintf("To review: %s: %s", r.Name(), what))
		}
	}
	w.level, w.said = level, said
	return notes
}

// newPRs returns a notification for each GitHub item not seen before. The
// first fetch only records what is there, so a restart does not flood.
func (w *watcher) newPRs(items []ghItem) (notes []string) {
	first := w.prs == nil
	seen := map[string]bool{}
	for _, it := range items {
		key := it.URL + " " + it.State
		seen[key] = true
		if !first && !w.prs[key] {
			notes = append(notes, it.PR+": "+it.Reason)
		}
	}
	w.prs = seen
	return notes
}

// reminders returns a notification for each reminder that has come due
// since it was last announced. One that is snoozed is forgotten here, so it
// is announced again when the snooze ends.
func (w *watcher) reminders(rs []row) (notes []string) {
	if w.reminded == nil {
		w.reminded = map[string]bool{}
	}
	for _, r := range rs {
		if r.Kind != "reminder" {
			continue
		}
		switch key := fmt.Sprintf("%s %d", r.Reminder, r.Since.UnixMilli()); {
		case r.Level != act:
			delete(w.reminded, key)
		case !w.reminded[key]:
			w.reminded[key] = true
			notes = append(notes, "Reminder: "+r.Move)
		}
	}
	return notes
}

// popup turns a note into a desktop notification: a short title, what
// happened, and how much it matters, which the notification daemon shows as
// the colour of its frame. Something waiting on an answer is critical,
// something finished is normal, and news (a new pull request) is low.
func popup(note string) (urgency, title, body string) {
	switch {
	case strings.HasPrefix(note, "Reminder: "): // first: its text may end like the others
		return "critical", "Reminder", strings.TrimPrefix(note, "Reminder: ")
	case strings.HasPrefix(note, "Today: "): // the day's summary (progress.go)
		return "normal", "Today", strings.TrimPrefix(note, "Today: ")
	case strings.HasPrefix(note, "Merged: "):
		return "low", "Merged", strings.TrimPrefix(note, "Merged: ")
	// By their start first: a session's own line ends them, and may end
	// like one of the notes told by their ending below.
	case strings.HasPrefix(note, "Needs you: "):
		name, rest, _ := strings.Cut(strings.TrimPrefix(note, "Needs you: "), ": ")
		return "critical", name, rest
	case strings.HasPrefix(note, "To review: "):
		name, rest, _ := strings.Cut(strings.TrimPrefix(note, "To review: "), ": ")
		return "normal", name, "for you to review: " + rest
	case strings.HasSuffix(note, " needs input"):
		return "critical", strings.TrimSuffix(note, " needs input"), "has a question for you"
	case strings.HasSuffix(note, " finished"):
		return "normal", strings.TrimSuffix(note, " finished"), "finished: your turn"
	case strings.HasPrefix(note, "Claude ") || strings.Contains(note, "have stopped") || strings.HasPrefix(note, "GitHub token rejected"):
		what, cmd, _ := strings.Cut(note, "; ")
		if cmd == "" {
			what, cmd, _ = strings.Cut(note, ": ")
		}
		return "critical", what, cmd
	}
	if title, body, ok := strings.Cut(note, ": "); ok {
		return "low", title, body
	}
	return "normal", "ws", note
}

// withProject starts a note about a task, or a project's pull request,
// with the project it is part of: a batch of them reads as one piece of
// work, on the desktop and on the phone.
func withProject(title, body string, rs []row) string {
	for _, r := range rs {
		if r.Name() != title {
			continue
		}
		if p := projectFor(r, kidsOf(rs, r)); p != "" && !strings.Contains(body, p) {
			return strings.TrimSuffix(p+" · "+body, " · ")
		}
		break
	}
	return body
}

// withPRTitle puts a pull request's title first in a notification about it,
// or about the session working on or reviewing it: "dapr/dapr#10152" or a
// workspace's name alone does not say what the change is. The session's
// pull request is the one it reviews, or the one it named with its status.
func withPRTitle(title, body string, rs []row, gh ghCache) string {
	titles := map[string]string{}
	add := func(pr, t string) {
		if t != "" {
			titles[pr] = t
		}
	}
	for _, p := range gh.Mine {
		add(p.PR, p.Title)
	}
	for _, it := range gh.Items {
		add(it.PR, it.Title)
	}
	for _, r := range rs {
		if r.Kind == "github" {
			add(r.PR, r.Title)
		}
	}
	for _, r := range rs {
		named := r.Name() == title
		switch {
		case r.Kind == "github":
			// Only a review workspace: a project's has several pull requests.
			named = named || (r.Workspace == title && reviewWorkspace(r.Workspace, r.PR))
		case r.Workspace != "":
			// "workspace (session name)" is how step names a session.
			named = named || r.Workspace == title || strings.HasPrefix(title, r.Workspace+" (")
		}
		if !named {
			continue
		}
		for _, pr := range []string{r.PR, r.ReviewOf, r.SaidPR} {
			if t := titles[pr]; pr != "" && t != "" {
				if strings.Contains(body, t) {
					return body
				}
				return short(t, 70) + "\n" + body
			}
		}
	}
	return body
}

// bar is the text for the dwm bar: what needs the user, then the time.
func bar(c map[string]int, now time.Time) string {
	var parts []string
	if c[act] > 0 {
		parts = append(parts, fmt.Sprintf("%d need you", c[act]))
	}
	if c[turn] > 0 {
		parts = append(parts, fmt.Sprintf("%d to review", c[turn]))
	}
	if c[yours] > 0 {
		parts = append(parts, fmt.Sprintf("%d of your PRs", c[yours]))
	}
	date := fmt.Sprintf("%s %d/%.2d/%.2d %.2d:%.2d",
		now.Weekday(), now.Year(), now.Month(), now.Day(), now.Hour(), now.Minute())
	if len(parts) == 0 {
		return date
	}
	// ASCII only: dwm stops drawing the bar at a character its font lacks.
	return strings.Join(parts, ", ") + " | " + date
}

func watch(w world, home string) {
	wt := &watcher{root: w.root, status: map[string]string{}, level: map[string]string{}, warned: map[string]bool{}}
	// The build that runs now is the one sandboxes are to follow (live.go).
	if self, err := os.Executable(); err == nil {
		if err := noteLive(w.root, self); err != nil {
			fmt.Fprintf(os.Stderr, "live: %s\n", err)
		}
	}
	accs := accounts{home: home, whois: tokenOwner}
	var usageAt, loginAt time.Time
	var usageFresh bool
	var usageText string
	var jobs []job
	var jobsRead bool
	var jobsAt, ghAt, briefAt, reloadAt, tokensAt, verifyAt, threadsAt time.Time
	var tokening atomic.Bool
	var gcAt time.Time
	var gcBusy atomic.Bool
	stuckW := newStuckWatch(w.root, w.statePath)
	var idleAt time.Time
	var idling atomic.Bool
	var campaignAt time.Time
	var campaigning atomic.Bool
	var tokenAt time.Time
	var tokenChecking atomic.Bool
	var tokenStates, tokenUnsure atomic.Value
	tokenSeen := ""
	tokenTold := map[string]bool{}
	var switchAt2, switched time.Time
	var stayAt time.Time
	var staying atomic.Bool
	var switching atomic.Bool
	switchNote := make(chan string, 2)
	// The scoreboard: what happened, and when the day's summary last went.
	jr := &journaler{}
	fl := &flower{statePath: w.statePath}
	digestStamp := filepath.Join(filepath.Dir(w.statePath), "digest-sent")
	var digestSent time.Time
	if fi, err := os.Stat(digestStamp); err == nil {
		digestSent = fi.ModTime()
	}
	summaryStamp := filepath.Join(filepath.Dir(w.statePath), "summary-sent")
	var summarySent time.Time
	if fi, err := os.Stat(summaryStamp); err == nil {
		summarySent = fi.ModTime()
	}
	// Sandboxes on older instructions (reload.go): one is restarted at a
	// time, beside the loop, and what is left is said in the list.
	var reloading, verifying, threading, reffing atomic.Bool
	var refsAt time.Time
	var reloadNote atomic.Value
	cfg := loadConfig()
	briefing := make(chan struct{}, 1)
	// Slow work (the Claude CLI, the network) runs beside the loop and hands
	// its result over here, so the bar's clock and the popups keep moving.
	jobsDone := make(chan []job, 1)
	usageDone := make(chan []account, 1)
	last := ""
	for {
		now := time.Now()
		// Listing background sessions starts the Claude CLI; once a minute.
		if now.Sub(jobsAt) > time.Minute {
			jobsAt = now
			go func() {
				select {
				case jobsDone <- blockedJobs():
				default: // the last result was not taken yet
				}
			}()
		}
		select {
		case jobs = <-jobsDone:
			// nil is a listing that failed: nothing is known of the jobs.
			jobsRead = jobs != nil
		default:
		}
		var notes []string
		// The live account's usage, shown in the bar from 75% of any limit.
		// Looked at every 5 minutes, but read anew only every usageEvery.
		// Another login is live (ws account use, or a /login in a
		// session): the figure shown is the last account's. It goes now,
		// and the new one's is read anew, not taken from when it was
		// last live.
		maxAge := usageEvery
		if at := accs.changed(); !at.Equal(loginAt) {
			if !loginAt.IsZero() {
				usageAt, usageText, usageFresh = time.Time{}, "", true
			}
			loginAt = at
		}
		if usageFresh {
			maxAge = time.Minute
		}
		if now.Sub(usageAt) > 5*time.Minute {
			usageAt, usageFresh = now, false
			go func() {
				select {
				case usageDone <- accs.list(maxAge):
				default:
				}
			}()
		}
		select {
		case list := <-usageDone:
			usageText = ""
			notes = append(notes, wt.usageNotes(list, len(accs.order()) > 0)...)
			for _, acc := range list {
				if acc.Live {
					usageText = barUsage(acc, now)
				}
			}
		default:
		}
		// The account that is to stay live (stay.go): said, loudly and to
		// the phone whatever the desk is doing, while another one is.
		if now.Sub(stayAt) > time.Minute && staying.CompareAndSwap(false, true) {
			stayAt = now
			go func() {
				defer staying.Store(false)
				if _, ok := accs.staying(time.Now()); !ok {
					return
				}
				title, body := accs.stayCheck(accs.liveName(), time.Now())
				if title == "" {
					return
				}
				fmt.Fprintf(os.Stderr, "account: %s: %s\n", title, body)
				_ = exec.Command("notify-send", "--app-name=ws", "--urgency=critical", "--", title, body).Run()
				if cfg.Phone.Enable && cfg.Phone.URL != "" {
					if _, err := pushAll(w.statePath, cfg.Phone.URL, "critical", pushNote{Title: title, Body: body, URL: "/"}); err != nil {
						fmt.Fprintf(os.Stderr, "phone: %s\n", err)
					}
				}
			}()
		}
		// The account to be on (account.go): looked at every minute from
		// the readings there are, with nothing asked of Anthropic, so that
		// an account is come back to the minute its limit resets.
		if now.Sub(switchAt2) > time.Minute && switching.CompareAndSwap(false, true) {
			switchAt2 = now
			go func() {
				defer switching.Store(false)
				order := accs.order()
				if len(order) == 0 {
					return
				}
				to, why, note, full := pickAccount(accs.list(1000*time.Hour), order, accs.held(), time.Now())
				if note != "" {
					select {
					case switchNote <- note:
					default:
					}
				}
				// Not to and fro: a switch stands for a while, unless the
				// account switched to turns out to be full itself.
				if to == "" || (!full && time.Since(switched) < 10*time.Minute) {
					return
				}
				if err := accs.use(to); err != nil {
					fmt.Fprintf(os.Stderr, "account: not switched to %s: %s\n", to, err)
					return
				}
				accs.hold("")
				switched = time.Now()
				fmt.Fprintf(os.Stderr, "account: switched to %s: %s\n", to, why)
				select {
				case switchNote <- "Account switched to " + to + ": " + why:
				default:
				}
			}()
		}
		select {
		case n := <-switchNote:
			// A switch is always said. That nothing has room is said
			// once for each time it comes about (the note names when
			// the limit resets).
			if strings.HasPrefix(n, "Account switched") || !wt.warned["account "+n] {
				wt.warned["account "+n] = true
				notes = append(notes, n)
			}
		default:
		}
		// Slow, so not in this loop: the bar's clock must keep moving.
		if now.Sub(ghAt) > time.Minute {
			ghAt = now
			go func() {
				if _, err := refreshGitHub(); err != nil {
					fmt.Fprintf(os.Stderr, "GitHub inbox not updated: %s\n", err)
				}
			}()
		}
		// Which review threads are resolved, for the pull requests that
		// replies are drafted for (threads.go).
		if now.Sub(threadsAt) > time.Minute && !threading.Load() {
			threadsAt = now
			threading.Store(true)
			go func() {
				defer threading.Store(false)
				readThreads(w.root, time.Now(), askThreads)
			}()
		}
		// Where what is linked to the tracker stands there, for the list
		// (linearpost.go).
		if now.Sub(refsAt) > 5*time.Minute && !reffing.Load() {
			refsAt = now
			if lc := loadConfig().Sources.Linear; lc.Enable {
				reffing.Store(true)
				go func() {
					defer reffing.Store(false)
					_ = verifyLocked(w.statePath, func() error {
						st, err := loadState(w.statePath)
						if err != nil || !stampDirs(w.root, &st) {
							return err
						}
						return st.save(w.statePath)
					})
					if st, err := loadState(w.statePath); err == nil {
						readRefs(w.root, liveLinks(w.root, st.Links), time.Now(), askRef(lc))
					}
				}()
			}
		}
		// A verifier that waited its turn is started when there is room,
		// one a round of this.
		if now.Sub(verifyAt) > 30*time.Second && !verifying.Load() {
			verifyAt = now
			verifying.Store(true)
			go func() {
				defer verifying.Store(false)
				startQueued(w, home)
			}()
		}
		// Sessions idle for long are stopped, one a round, beside the
		// loop (idle.go): each holds memory the machine does not have.
		if now.Sub(idleAt) > 20*time.Second && idling.CompareAndSwap(false, true) {
			idleAt = now
			go func() {
				defer idling.Store(false)
				name, err := idleRound(w, loadConfig(), time.Now())
				switch {
				case err != nil:
					fmt.Fprintf(os.Stderr, "idle: %s\n", err)
				case name != "":
					fmt.Fprintf(os.Stderr, "idle: %s stopped; it starts again when there is something for it\n", name)
				}
			}()
		}
		// A design that is ready goes to its second reader, and a manager
		// whose conversation is old is started on a fresh one from the
		// project's files (campaign.go): one of each a round, beside the
		// loop.
		if now.Sub(campaignAt) > 30*time.Second && campaigning.CompareAndSwap(false, true) {
			campaignAt = now
			go func() {
				defer campaigning.Store(false)
				if name, err := designRound(w, time.Now()); err != nil {
					fmt.Fprintf(os.Stderr, "design: %s\n", err)
				} else if name != "" {
					fmt.Fprintf(os.Stderr, "design: %s's design is with its second reader\n", name)
				}
				if name, err := verdictRound(w, home); err != nil {
					fmt.Fprintf(os.Stderr, "design: %s\n", err)
				} else if name != "" {
					fmt.Fprintf(os.Stderr, "design: %s is told what its second reader found\n", name)
				}
				if name, err := agreedRound(w, home); err != nil {
					fmt.Fprintf(os.Stderr, "design: %s\n", err)
				} else if name != "" {
					fmt.Fprintf(os.Stderr, "design: %s is told the user agreed\n", name)
				}
				if what, err := waveRound(w, home); err != nil {
					fmt.Fprintf(os.Stderr, "wave: %s\n", err)
				} else if what != "" {
					fmt.Fprintf(os.Stderr, "wave: the manager of %s is told what its tests found\n", what)
				}
				if name, err := retroRound(w, home, time.Now()); err != nil {
					fmt.Fprintf(os.Stderr, "retro: %s\n", err)
				} else if name != "" {
					fmt.Fprintf(os.Stderr, "retro: %s is asked what the project taught\n", name)
				}
				if did, err := lookoutRound(w, loadConfig(), time.Now()); err != nil {
					fmt.Fprintf(os.Stderr, "lookout: %s\n", err)
				} else if did != "" {
					fmt.Fprintf(os.Stderr, "lookout: %s\n", did)
				}
				if ws, err := planRound(w, time.Now()); err != nil {
					fmt.Fprintf(os.Stderr, "plan: %s\n", err)
				} else if ws != "" {
					fmt.Fprintf(os.Stderr, "plan: %s has its plan, and its builder is started\n", ws)
				}
				if did, err := freshRound(w, loadConfig(), home, time.Now()); err != nil {
					fmt.Fprintf(os.Stderr, "fresh: %s\n", err)
				} else if did != "" {
					fmt.Fprintf(os.Stderr, "fresh: %s\n", did)
				}
			}()
		}
		if now.Sub(reloadAt) > 30*time.Second && !reloading.Load() {
			reloadAt = now
			reloading.Store(true)
			go func() {
				defer reloading.Store(false)
				ready, of, blocked, want := outdated(w, home)
				note := ""
				if n := len(ready) + len(blocked); n > 0 {
					note = fmt.Sprintf("↻ %d sessions run on an older CLAUDE.md, skills or tokens: each is restarted, conversation carried on, once it is idle with nothing else running (ws reload says why one is not)", n)
				}
				reloadNote.Store(note)
				if len(ready) == 0 {
					return
				}
				h := ready[0]
				if err := reload(w, h, of[h.Name], want); err != nil {
					fmt.Fprintf(os.Stderr, "reload: %s\n", err)
					return
				}
				fmt.Fprintf(os.Stderr, "reload: restarted %s for the new instructions\n", h.Name)
			}()
		}
		st, err := loadState(w.statePath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s\n", err)
		}
		wt.quiet = func(ws string) bool {
			rl, ok := st.Reloaded[ws]
			return ok && now.Sub(time.UnixMilli(rl.At)) < reloadGrace
		}
		gh, ok := loadGitHub()
		if ok {
			notes = append(notes, wt.newPRs(gh.Items)...)
		}
		sessions := liveSessions(w.sessionsDir)
		ps, hs := loadProjects(w.root), holders(w.root)
		rs := rows(w.root, ps, sessions, jobs, hs, gh, st, now)
		// A session that has moved on since the user dealt with its row,
		// and a job blocked no more: what comes next from them is new
		// (handled.go).
		if n := forgetHandled(w.statePath, rs, jobs, jobsRead); n > 0 {
			fmt.Fprintf(os.Stderr, "inbox: %d dealt with earlier have moved on since\n", n)
		}
		// For every command that shows the list (see snapshot.go).
		w.fill(rs)
		// Which rows are stuck on their screen (stuck.go): here only, as
		// it reads screens, and only with its key on.
		stuckW.menus = loadConfig().Inbox.AnswerMenus
		stuckW.mark(rs, loadConfig().Stuck.Detect, now)
		noteRunning(w.statePath, hs, rs)
		// The transcripts, for how full each session is and what was
		// used (stall.go). Reading them is slow at first: beside the loop.
		if now.Sub(tokensAt) > tokenEvery && !tokening.Load() {
			tokensAt = now
			tokening.Store(true)
			var tell func(sandbox, text string) error
			if cfg.WakeSessions {
				tell = func(sandbox, text string) error { return send(w.root, w.sessionsDir, home, sandbox, text) }
			}
			// When each session started: what its transcript holds from
			// before is a copy of an earlier one's.
			started := map[string]time.Time{}
			for _, s := range sessions {
				if s.StartedAt > 0 {
					started[s.SessionID] = time.UnixMilli(s.StartedAt)
				}
			}
			go func(rs []row, st state) {
				defer tokening.Store(false)
				for _, l := range watchTokens(w, rs, started, st, cfg.Stall, now, tell) {
					fmt.Fprintln(os.Stderr, l)
				}
			}(slices.Clone(rs), st)
		}
		warn := warnings(w.statePath, hs)
		// The tokens the sandboxes are given, asked of GitHub once an
		// hour, beside the loop (tokencheck.go).
		// Again at once when a token's file changed, and soon when
		// GitHub could not be asked about one.
		every := tokenAskEvery
		if u, _ := tokenUnsure.Load().(bool); u {
			every = tokenAskRetry
		}
		digests := tokenDigests(cfg)
		if (now.Sub(tokenAt) > every || digests != tokenSeen) && tokenChecking.CompareAndSwap(false, true) {
			tokenAt, tokenSeen = now, digests
			prev, _ := tokenStates.Load().([]tokenState)
			go func() {
				defer tokenChecking.Store(false)
				states, unsure := checkTokens(loadConfig(), prev)
				if states == nil {
					states = []tokenState{}
				}
				tokenStates.Store(states)
				tokenUnsure.Store(unsure)
			}()
		}
		if states, _ := tokenStates.Load().([]tokenState); len(states) > 0 {
			warn = append(warn, tokenWarnings(states, now)...)
			if note := tokenNote(states, tokenTold); note != "" {
				notes = append(notes, note)
			}
		}
		if note, _ := reloadNote.Load().(string); note != "" {
			warn = append(warn, note)
		}
		if n := len(stopped(w.statePath, hs)); n > 0 {
			if !wt.toldStopped {
				wt.toldStopped = true
				notes = append(notes, fmt.Sprintf("%d sandboxes have stopped: ws resume", n))
			}
		} else {
			wt.toldStopped = false
		}
		views := withLinks(projectViews(ps, known(w.root, gh), rs, st.Parked, now), shownLinks(w.root, st.Links))
		writeSnapshot(snapshot{At: now, Rows: rs, Views: views, Warn: warn})

		// What happened since the last look, for the scoreboard
		// (progress.go). Not without GitHub's list: its rows missing would
		// read as all of them cleared.
		if ok {
			evs := jr.observe(rs, gh, views, now)
			if err := appendEvents(journalPath(w.statePath), evs); err != nil {
				fmt.Fprintf(os.Stderr, "journal: %s\n", err)
			}
			if len(evs) > 0 {
				tallied.forget(w.statePath)
				notes = append(notes, doneNotes(evs, *progressOf(w.statePath, now))...)
			}
			// And what each row waits on, for where the time went (flow.go).
			if spans, changed := fl.observe(rs, w.root, now); changed {
				if err := fl.save(spans); err != nil {
					fmt.Fprintf(os.Stderr, "flow: %s\n", err)
				}
				flowed.forget(w.statePath)
			}
		}
		// The day's line for each project that runs for weeks, on days
		// off too (limits.go).
		if digestDue(cfg.Progress.SummaryAt, now, digestSent) {
			digestSent = now
			_ = os.WriteFile(digestStamp, nil, 0o644)
			if lines := digest(w.root, ps, st, rs, tokensOf(w.statePath), now); len(lines) > 0 {
				notes = append(notes, "Projects today: "+strings.Join(lines, " | "))
			}
		}
		if summaryDue(cfg.Progress.SummaryAt, now, summarySent) {
			summarySent = now
			_ = os.WriteFile(summaryStamp, nil, 0o644)
			c := counts(rs)
			if note := summaryNote(*progressOf(w.statePath, now), c[act]+c[turn]+c[yours]); note != "" {
				notes = append(notes, note)
			}
			trimJournal(journalPath(w.statePath), now)
			trimFlow(flowPath(w.statePath), now)
			trimFound(foundPath(w.statePath), now)
		}
		// The sizes of the workspaces, a few at a time, and the trash
		// emptied of what has been in it long enough (gc.go). Beside the
		// loop: both read or delete whole trees.
		if now.Sub(gcAt) > 2*time.Minute && gcBusy.CompareAndSwap(false, true) {
			gcAt = now
			go func() {
				defer gcBusy.Store(false)
				for began := time.Now(); time.Since(began) < 20*time.Second; {
					if !measureNext(w.root, time.Now()) {
						break
					}
				}
				for _, name := range expireTrash(w.root, cfg.TrashKeepDays, time.Now()) {
					fmt.Fprintf(os.Stderr, "gc: %s deleted from the trash\n", name)
				}
			}()
		}

		// Keep the control Claude's suggestion current: when what needs the
		// user changes, at most every 15 minutes, on the cheaper model.
		// Compared with the brief on disk, which only a brief that worked
		// writes: one that failed is tried again.
		if key := attentionKey(rs); key != "" && key != briefedKey() && now.Sub(briefAt) > 15*time.Minute {
			select {
			case briefing <- struct{}{}:
				briefAt = now
				go func() {
					defer func() { <-briefing }()
					if _, err := brief(home, key, []string{"--model", "sonnet"}, nil); err != nil {
						fmt.Fprintf(os.Stderr, "brief: %s\n", err)
					}
				}()
			default: // one is already running
			}
		}

		notes = append(notes, wt.reminders(rs)...)
		// Changes on each workspace's pull requests, handed to its session.
		if cfg.WakeSessions {
			// A session whose row cannot be carried out is asked, once
			// for each such status, to say it again (audit.go).
			if wt.prw != nil && wt.prw.Pending != nil && now.Sub(wt.auditAt) > 10*time.Minute {
				wt.auditAt = now
				for ws, e := range auditToTell(rs, w.root, st, hs, wt.prw, now) {
					wt.prw.Pending[ws] = trimPending(append(wt.prw.Pending[ws], e), now)
					fmt.Fprintf(os.Stderr, "wake: %s: asked to say its status again\n", ws)
				}
				for _, f := range returned(rs, st) {
					fmt.Fprintf(os.Stderr, "inbox: %s: %s\n", f.Row, f.Why)
				}
				_ = wt.prw.save(w.root)
			}
			for _, l := range wt.wakeSessions(w, home, gh, hs, now) {
				fmt.Fprintln(os.Stderr, "wake:", l)
			}
		}
		focused := focusedWorkspace()
		// moved first: it says which sessions step is to leave to it.
		notes = append(notes, wt.moved(rs, focused)...)
		notes = append(notes, wt.step(sessions, focused)...)
		for _, note := range notes {
			// Best effort: a missing notification daemon must not stop the bar.
			urgency, title, body := popup(note)
			body = withPRTitle(title, body, rs, gh)
			body = withProject(title, body, rs)
			_ = exec.Command("notify-send", "--app-name=ws", "--urgency="+urgency, "--", title, body).Run()
			// And to the phone, beside the loop: the network may be slow.
			if idle, known := desktopIdle(); toPhone(cfg.Phone, urgency, idle, known) {
				go func() {
					if _, err := pushAll(w.statePath, cfg.Phone.URL, urgency, phoneNote(title, body, rs)); err != nil {
						fmt.Fprintf(os.Stderr, "phone: %s\n", err)
					}
				}()
			}
		}
		text := bar(counts(rs), now)
		if usageText != "" {
			text = usageText + ", " + text
		}
		if text != last {
			// A failure (X restarting, say) is retried on the next round rather
			// than ending the service, which nothing would restart.
			if err := exec.Command("xprop", "-root", "-set", "WM_NAME", text).Run(); err != nil {
				fmt.Fprintf(os.Stderr, "failed to set the bar: %s\n", err)
			} else {
				last = text
			}
		}
		time.Sleep(3 * time.Second)
	}
}

// focusedWorkspace returns the workspace whose terminal window has focus,
// from the files attach writes. It removes the files of closed windows.
func focusedWorkspace() string {
	out, err := exec.Command("xprop", "-root", "_NET_ACTIVE_WINDOW").Output()
	if err != nil {
		return ""
	}
	f := strings.Fields(string(out))
	if len(f) == 0 {
		return ""
	}
	active, err := strconv.ParseUint(f[len(f)-1], 0, 64) // "... window id # 0x6000003"
	if err != nil {
		return ""
	}
	files, _ := filepath.Glob(filepath.Join(runDir(), "*.window"))
	focused := ""
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		rec := strings.SplitN(strings.TrimSpace(string(b)), " ", 3)
		pid, _ := strconv.Atoi(strings.TrimSuffix(filepath.Base(f), ".window"))
		if len(rec) < 2 || procStart(pid) != rec[1] {
			os.Remove(f)
			continue
		}
		if id, err := strconv.ParseUint(rec[0], 10, 64); err == nil && id == active && len(rec) == 3 {
			focused = rec[2]
		}
	}
	return focused
}
