package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"
)

// A Claude session at its prompt still holds memory, and a hundred of
// them hold more than the machine has. Its conversation is on disk, so a
// session that has been idle for a while is stopped (idleStop), listed as
// it stood, and started again with its conversation carried on the moment
// something is to be handed to it (wakeUp): a change on its pull
// requests, a message, or the user opening it. A cap on live sessions
// (config, maxLive) is held by stopping the ones idle longest.

// idled is a session ws stopped for being idle: when, which conversation
// to carry on, and since when it had waited, which its row keeps while it
// is stopped.
type idled struct {
	At      int64  `json:"at"`
	Session string `json:"session,omitempty"`
	Since   int64  `json:"since,omitempty"`
}

const (
	// wokenLately is how long after ws handed a session something it is
	// left running whatever its idle time: it is likely to be needed again.
	wokenLately = 10 * time.Minute
	// wakeWait is how long a started session is given to reach its prompt.
	wakeWait = 2 * time.Minute
	// idledSettle is how long a record of a stop is left alone by the
	// tidying of records: the stop itself takes a while.
	idledSettle = 2 * time.Minute
)

// idleFor is how long a session has been at its prompt.
func idleFor(st state, ws string, s session, now time.Time) time.Duration {
	return now.Sub(time.UnixMilli(idleSince(st, ws, s)))
}

// idleSince is since when a session has been at its prompt (Unix
// milliseconds): the very time its row in the list goes by, so that
// stopping it changes nothing about what the row is listed for.
func idleSince(st state, ws string, s session) int64 {
	since := s.StatusUpdatedAt
	if since == 0 {
		since = s.UpdatedAt
	}
	// Restarted by ws for new instructions and idle ever since: as long
	// as it had been before.
	if rl, ok := st.Reloaded[ws]; ok && since < rl.At+reloadGrace.Milliseconds() && rl.Since > 0 {
		since = rl.Since
	}
	return since
}

// idleCandidate is a sandbox that may be stopped now, with how long it
// has been idle.
type idleCandidate struct {
	h    holder
	s    session
	idle time.Duration
}

// keptRunning says why one sandbox is not to be stopped now, or "" when
// it may be. more gives a further reason from what only the machine
// knows (containers, a conversation on disk); nil for none.
func keptRunning(st state, h holder, in []session, now time.Time, more func(holder, session) string) string {
	if ok, why := canReload(h, in, false, now); !ok {
		return why
	}
	if st.Verifies[h.Workspace].Task != "" && now.Sub(time.UnixMilli(st.Verifies[h.Workspace].At)) < verifyStarting {
		return "a verifier that is starting"
	}
	if now.Sub(time.UnixMilli(st.Woken[h.Workspace].At)) < wokenLately {
		return "ws handed it something a moment ago"
	}
	if more != nil {
		return more(h, in[0])
	}
	return ""
}

// stoppable is the sandboxes that can be stopped without losing anything,
// the longest idle first, and for each other one why not.
func stoppable(st state, hs []holder, now time.Time, sessionsOf func(holder) []session, more func(holder, session) string) (ready []idleCandidate, blocked map[string]string) {
	blocked = map[string]string{}
	for _, h := range hs {
		if h.Workspace == "" || h.Name == devName {
			continue
		}
		in := sessionsOf(h)
		if why := keptRunning(st, h, in, now, more); why != "" {
			blocked[h.Name] = why
			continue
		}
		ready = append(ready, idleCandidate{h, in[0], idleFor(st, h.Workspace, in[0], now)})
	}
	sort.SliceStable(ready, func(i, j int) bool { return ready[i].idle > ready[j].idle })
	return ready, blocked
}

func (w world) sessionsOf(h holder) []session { return sessionsIn(h, w.sessionsDir) }

// machineKeeps is what only the machine knows of a sandbox that keeps it
// running: containers in it, or no conversation on disk to carry on.
func (w world) machineKeeps(h holder, s session) string {
	switch {
	case containersIn(h):
		return "containers are running in it"
	case !hasConversation(w.projectsDir, h.Dir, s.SessionID):
		return "it has no conversation on disk to carry on"
	}
	return ""
}

// stopSandbox stops a sandbox and waits until it has let go of its
// workspace: a new one exits at once while the old still holds the lock.
func stopSandbox(w world, h holder) error {
	if err := tmux("kill-session", "-t", "="+h.Name).Run(); err != nil {
		return fmt.Errorf("could not stop %s: %w", h.Name, err)
	}
	for range 200 {
		if _, ok := holderIn(w.root, h.Dir); !ok && unlocked(filepath.Join(h.Dir, ".sandbox.lock")) {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("%s was stopped but its sandbox has not let go of the workspace after 20s", h.Name)
}

// idleStop stops one idle sandbox, after noting what is needed to start
// it again as it stood. What was seen of it a moment ago is not relied
// on: it is looked at again here, right before it is stopped, and left
// running if it has started on something since.
func idleStop(w world, c idleCandidate) error {
	ws := c.h.Workspace
	at := time.Now()
	err := verifyLocked(w.statePath, func() error {
		st, err := loadState(w.statePath)
		if err != nil {
			return err
		}
		if st.Idled == nil {
			st.Idled = map[string]idled{}
		}
		st.Idled[ws] = idled{At: at.UnixMilli(), Session: c.s.SessionID, Since: idleSince(st, ws, c.s)}
		return st.save(w.statePath)
	})
	if err != nil {
		return err
	}
	// Now: its state as it is, and the record as it was written (another
	// writer of the state may have saved over it).
	st, err := loadState(w.statePath)
	h, running := holderIn(w.root, c.h.Dir)
	why := ""
	switch {
	case err != nil:
		why = err.Error()
	case !running:
		return nil // gone by itself: the record stands
	case st.Idled[ws].At != at.UnixMilli():
		why = "its record was not kept"
	default:
		in := w.sessionsOf(h)
		if why = keptRunning(st, h, in, time.Now(), w.machineKeeps); why == "" && in[0].SessionID != c.s.SessionID {
			why = "another session runs in it now"
		}
	}
	if why != "" {
		_ = forgetIdled(w.statePath, ws, at.UnixMilli())
		return fmt.Errorf("%s is left running: %s", c.h.Name, why)
	}
	if err := stopSandbox(w, h); err != nil {
		// Still running: not listed as stopped by ws.
		if _, running := holderIn(w.root, c.h.Dir); running {
			_ = forgetIdled(w.statePath, ws, at.UnixMilli())
		}
		return err
	}
	return nil
}

// forgetIdled takes a workspace off the list of those ws stopped. With
// only (not 0), just the record written at that moment: a newer one is
// another stop's.
func forgetIdled(statePath, ws string, only int64) error {
	return verifyLocked(statePath, func() error {
		st, err := loadState(statePath)
		if err != nil {
			return err
		}
		rec, ok := st.Idled[ws]
		if !ok || (only != 0 && rec.At != only) {
			return nil
		}
		delete(st.Idled, ws)
		return st.save(statePath)
	})
}

// errNoRoom is the cap on live sessions reached with none that can be
// stopped: what was to be handed over waits.
var errNoRoom = fmt.Errorf("as many sessions run as may at once, and none of them can be stopped now")

// live counts the sandboxes of workspaces that are running.
func live(hs []holder) (n int) {
	for _, h := range hs {
		if h.Workspace != "" && h.Name != devName {
			n++
		}
	}
	return n
}

// makeRoom stops the sandboxes idle longest until fewer run than the cap
// allows, so that one more may start.
func makeRoom(w world, cfg config) error {
	if cfg.MaxLive <= 0 {
		return nil
	}
	hs := holders(w.root)
	over := live(hs) - cfg.MaxLive + 1
	if over <= 0 {
		return nil
	}
	st, err := loadState(w.statePath)
	if err != nil {
		return err
	}
	ready, _ := stoppable(st, hs, time.Now(), w.sessionsOf, w.machineKeeps)
	for _, c := range ready {
		if over <= 0 {
			break
		}
		if idleStop(w, c) == nil {
			over--
		}
	}
	if over > 0 {
		return errNoRoom
	}
	return nil
}

// atPrompt waits until the one session of a sandbox sits at its prompt,
// so that what is typed into it next is read.
func atPrompt(w world, name string) error {
	for began := time.Now(); time.Since(began) < wakeWait; time.Sleep(time.Second) {
		h, err := findHolder(w.root, name)
		if err != nil {
			return fmt.Errorf("%s stopped while it was starting: %w", name, err)
		}
		in := shown(sessionsIn(h, w.sessionsDir))
		if len(in) == 1 && (in[0].Status == "idle" || in[0].Status == "shell") && time.Since(time.UnixMilli(in[0].StatusUpdatedAt)) > 2*time.Second {
			return nil
		}
		// Working, or asking: it is up, and send says what it makes of that.
		if len(in) == 1 && (in[0].Status == "busy" || in[0].Status == "waiting") {
			return nil
		}
	}
	return fmt.Errorf("%s was started but did not reach its prompt in %s (ws peek %s)", name, wakeWait, name)
}

// wakeUp starts the sandbox of a workspace ws had stopped, with its
// conversation carried on, and waits until its session is at its prompt.
// A workspace that is running is left as it is. One that was not stopped
// by ws is not started: its user stopped it.
//
// One at a time, across every ws on the machine: two that wake the same
// workspace must not both start it, and a burst of news must not start
// thirty at once.
func wakeUp(w world, cfg config, ws string) error {
	dir := filepath.Join(w.root, ws)
	if err := os.MkdirAll(filepath.Dir(w.statePath), 0o755); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(filepath.Dir(w.statePath), "wake.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	st, err := loadState(w.statePath)
	if err != nil {
		return err
	}
	rec, was := asleep(w.statePath, st, w.root, ws)
	if h, ok := holderIn(w.root, dir); ok {
		// Started a moment ago, by another that woke it or by the user:
		// at its prompt before anything is typed.
		if was {
			_ = forgetIdled(w.statePath, ws, 0)
			return atPrompt(w, h.Name)
		}
		return nil
	}
	if !was {
		return fmt.Errorf("%s has no sandbox running (ws open %s starts it)", ws, ws)
	}
	if _, err := os.Stat(dir); err != nil {
		return fmt.Errorf("%s is gone", ws)
	}
	cmd := resumeCommand(w.projectsDir, dir, rec.Session)
	if cmd == "" {
		return fmt.Errorf("%s has no conversation on disk to carry on (ws open %s starts it afresh)", ws, ws)
	}
	if err := makeRoom(w, cfg); err != nil {
		return err
	}
	name, err := start(w.root, dir, cmd)
	if err != nil {
		return err
	}
	if err := forgetIdled(w.statePath, ws, 0); err != nil {
		return err
	}
	return atPrompt(w, name)
}

// idleRound is the watcher's: it tidies the records of what ws stopped,
// and stops one sandbox, the one idle longest, when it has been idle
// longer than the configured time or more run than the cap allows. It
// says which it stopped.
func idleRound(w world, cfg config, now time.Time) (stopped string, err error) {
	st, err := loadState(w.statePath)
	if err != nil {
		return "", err
	}
	hs := holders(w.root)
	// One the user started again themselves (ws open), or whose workspace
	// is gone, is no longer stopped. Not a record just written: its stop
	// may still be under way.
	for ws, rec := range st.Idled {
		if now.Sub(time.UnixMilli(rec.At)) < idledSettle {
			continue
		}
		if slices.ContainsFunc(hs, func(h holder) bool { return h.Workspace == ws }) || !exists(w.root, ws) {
			_ = forgetIdled(w.statePath, ws, rec.At)
		}
	}
	limit := time.Duration(cfg.IdleStopHours * float64(time.Hour))
	crowded := cfg.MaxLive > 0 && live(hs) > cfg.MaxLive
	if limit <= 0 && !crowded {
		return "", nil
	}
	ready, _ := stoppable(st, hs, now, w.sessionsOf, w.machineKeeps)
	// The first that can in fact be stopped: one that cannot must not
	// keep the others running.
	var first error
	for _, c := range ready {
		if !crowded && (limit <= 0 || c.idle < limit) {
			break
		}
		if err := idleStop(w, c); err != nil {
			if first == nil {
				first = err
			}
			continue
		}
		return c.h.Name, nil
	}
	return "", first
}

// stoppedRow is the row of a workspace whose session is not running but
// whose word still stands: one ws stopped for being idle, or one that
// said it needs the user before it stopped (a reboot, a kill). It reads
// as its session's row did, with the state "stopped": what it asked for
// is still asked, and the row keeps the age it had.
func stoppedRow(root, ws string, st state, gh ghCache, now time.Time) (row, bool) {
	rec, was := st.Idled[ws]
	dir := filepath.Join(root, ws)
	d, ok := loadDeclared(dir)
	ok = ok && d.current() && (!was || d.Session == "" || rec.Session == "" || d.Session == rec.Session)
	if !was && !(ok && slices.Contains([]string{"asking", "blocked", "review", "waiting"}, d.State)) {
		return row{}, false
	}
	// One ws did not stop itself is listed so only while it is recent, as
	// a workspace without a session always was: the word of a session
	// that went away weeks ago is not brought back.
	if !was && now.Sub(lastTouched(dir)) > recent {
		return row{}, false
	}
	r := row{Kind: "session", State: "stopped", Workspace: ws, Since: lastTouched(dir)}
	switch {
	case was && rec.Since > 0:
		r.Since = time.UnixMilli(rec.Since)
	case ok:
		r.Since = time.UnixMilli(d.At)
	}
	if !ok {
		r.Note = "finished without saying what it needs"
		return r, true
	}
	if d.PR == "" { // a review workspace speaks of its pull request
		d.PR = reviews.get(dir, time.Hour, func() string { return reviewOf(dir) })
	}
	r.Eff = d.State
	switch d.State {
	case "working":
		r.Eff, r.Note = "stalled", "said it was working, and its session is stopped"
	case "waiting":
		// Told only if ws can start it: not one that was killed.
		_, reached := st.Idled[ws]
		if over := waitOver(d, gh); over != "" && overQuiet(root, ws, d, gh, st, reached, now) {
			r.Note = overNote(d, gh)
		} else if over != "" && !(strings.HasPrefix(over, "CI ") && ciKnown(root, d)) {
			r.Eff, r.Note = "review", overPrefix+over
		}
	}
	r.Declared, r.DeclaredAt = d.State, time.UnixMilli(d.At)
	r.Line, r.NextStep, r.On = d.Line, d.Next, d.On
	r.Do, r.Push = d.Do, d.Push
	r.Risk, r.Brief = d.Risk, d.Brief
	r.SaidPR = d.PR
	return r, true
}

// idleCommand is `ws idle`: what would be stopped and what would not, or
// with stopNow the stopping itself.
func idleCommand(w world, cfg config, out io.Writer, stopNow bool) error {
	st, err := loadState(w.statePath)
	if err != nil {
		return err
	}
	now := time.Now()
	hs := holders(w.root)
	ready, blocked := stoppable(st, hs, now, w.sessionsOf, w.machineKeeps)
	limit := time.Duration(cfg.IdleStopHours * float64(time.Hour))
	fmt.Fprintf(out, "%d sandboxes run, %d are stopped for being idle.", live(hs), len(st.Idled))
	switch {
	case limit <= 0:
		fmt.Fprintln(out, " ws stops none by itself (idleStopHours is 0).")
	default:
		fmt.Fprintf(out, " One idle for %s is stopped", agoText(limit))
		if cfg.MaxLive > 0 {
			fmt.Fprintf(out, ", and at most %d run at once", cfg.MaxLive)
		}
		fmt.Fprintln(out, ".")
	}
	stopped := 0
	for _, c := range ready {
		switch {
		case stopNow:
			if err := idleStop(w, c); err != nil {
				fmt.Fprintf(out, "  %-40s NOT stopped: %s\n", plain(c.h.Name), plain(err.Error()))
				continue
			}
			stopped++
			fmt.Fprintf(out, "  %-40s stopped (idle %s)\n", plain(c.h.Name), ago(c.idle))
		case limit > 0 && c.idle >= limit:
			fmt.Fprintf(out, "  %-40s idle %s: next to be stopped\n", plain(c.h.Name), ago(c.idle))
		default:
			fmt.Fprintf(out, "  %-40s idle %s\n", plain(c.h.Name), ago(c.idle))
		}
	}
	names := make([]string, 0, len(blocked))
	for n := range blocked {
		names = append(names, n)
	}
	slices.Sort(names)
	for _, n := range names {
		fmt.Fprintf(out, "  %-40s kept: %s\n", plain(n), blocked[n])
	}
	if stopNow {
		fmt.Fprintf(out, "%s stopped. Each starts again when there is something for it, or with ws open.\n", plural(stopped, "sandbox"))
	}
	return nil
}

// liveMark is the mark a row starts with. Its colour says how much the
// row needs the user; for a session its shape says what the session is
// doing, whatever it last said of itself: working, asking, at its prompt,
// or stopped (to be started again when there is something for it).
func liveMark(r row) string {
	if r.Kind != "session" && r.Kind != "sandbox" {
		return "●"
	}
	switch r.State {
	case "busy":
		return "▶"
	case "waiting", "blocked":
		return "?"
	case "stopped":
		return "○"
	}
	return "●"
}

// liveLine is the end of the list's first line: how many sessions run,
// how many of those work, and how many are stopped.
func (s screen) liveLine(rs []row) string {
	var running, busy, stopped int
	for _, r := range rs {
		if r.Kind != "session" && r.Kind != "sandbox" {
			continue
		}
		switch r.State {
		case "stopped":
			stopped++
		case "busy":
			busy++
			running++
		default:
			running++
		}
	}
	if running+stopped == 0 {
		return ""
	}
	text := fmt.Sprintf("%d live", running)
	if busy > 0 {
		text += fmt.Sprintf(" (%d working)", busy)
	}
	if stopped > 0 {
		text += fmt.Sprintf(", %d stopped", stopped)
	}
	return s.paint(dim, "  |  sessions: "+text)
}

// head is the list's first line: what needs the user, then the sessions,
// where there is room for them.
func (s screen) head(rs []row) string {
	line := s.summary(counts(rs))
	if live := s.liveLine(rs); s.width == 0 || visible(line)+visible(live) <= s.width {
		line += live
	}
	return line
}

// asleep says whether a workspace's session is one ws may start by
// itself when there is something for it, and which conversation to carry
// on: one ws stopped for being idle, or one that was running and no
// longer is (a reboot, a logout, or a stop whose record was lost), which
// `ws resume` would start as well. Not one the user stopped with ws
// kill, which is off that list, and none at all after `ws stop`, until
// `ws resume`: that is the user holding everything still.
func asleep(statePath string, st state, root, ws string) (idled, bool) {
	if st.Paused != 0 || ws == "" {
		return idled{}, false
	}
	if rec, ok := st.Idled[ws]; ok {
		return rec, true
	}
	dir := filepath.Join(root, ws)
	for _, r := range loadRunning(statePath) {
		if r.Dir == dir {
			return idled{Session: r.Session}, true
		}
	}
	return idled{}, false
}
