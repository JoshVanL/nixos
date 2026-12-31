package main

import (
	"fmt"
	"time"
)

// A row the user set to wait for GitHub: there is nothing left for them to
// do on it until something happens there (a review, a comment, CI, a
// merge). It leaves the Inbox for WAITING ON OTHERS, and comes back by
// itself when that happens, or when its session has something new to say.

// waitGrace is how long after the user set a row to wait its session's
// own status is not taken as news: a session told that something was just
// posted says where it stands once more, with what it said before.
const waitGrace = 2 * time.Minute

// waitKept is how long a wait is kept at all.
const waitKept = 60 * 24 * time.Hour

// waitsOn reports whether a row still waits for GitHub, and since when.
func waitsOn(st state, r row) (time.Time, bool) {
	at, ok := st.Waiting[r.Name()]
	if !ok && r.Kind != "github" && r.Workspace != "" {
		at, ok = st.Waiting[r.Workspace]
	}
	if !ok {
		return time.Time{}, false
	}
	since := time.UnixMilli(at)
	switch {
	case r.Kind == "github":
		// Its time is the newest thing on the pull request.
		if r.Since.After(since) {
			return since, false
		}
	case r.State == "waiting" && r.Since.After(since):
		// A question on its screen.
		return since, false
	case r.DeclaredAt.After(since.Add(waitGrace)):
		// Its session said where it stands, after the wait began.
		return since, false
	case r.Workspace != "" && time.UnixMilli(st.Woken[r.Workspace].At).After(since):
		// ws handed its session a change on its pull requests.
		return since, false
	}
	return since, true
}

// setWaiting sets rows to wait for GitHub, or with off takes that back.
func setWaiting(statePath string, off bool, names ...string) error {
	return verifyLocked(statePath, func() error {
		st, err := loadState(statePath)
		if err != nil {
			return err
		}
		if st.Waiting == nil {
			st.Waiting = map[string]int64{}
		}
		now := time.Now()
		for k, at := range st.Waiting {
			if now.Sub(time.UnixMilli(at)) > waitKept {
				delete(st.Waiting, k)
			}
		}
		for _, n := range names {
			if n == "" {
				continue
			}
			if off {
				delete(st.Waiting, n)
			} else {
				st.Waiting[n] = now.UnixMilli()
				delete(st.Snoozed, n)
			}
		}
		return st.save(statePath)
	})
}

func waitNote(since time.Time, now time.Time) string {
	return fmt.Sprintf("you set it to wait for GitHub %s ago: it comes back when something happens there (W takes that back)", ago(now.Sub(since)))
}

// ownMarks lays what the user has just done over rows read a moment
// earlier (the watcher's last picture of the list): what they marked
// done is gone, what they snoozed is quiet, and what they set to wait for
// GitHub waits. The list then shows a key's effect when it comes back
// from a command, not at the watcher's next round.
func ownMarks(rs []row, st state, now time.Time) []row {
	if len(st.Parked) == 0 && len(st.Snoozed) == 0 && len(st.Waiting) == 0 && len(st.Priority) == 0 {
		return rs
	}
	out := make([]row, 0, len(rs))
	for _, r := range rs {
		key := r.Name()
		if r.Kind != "github" && r.Workspace != "" {
			key = r.Workspace
		}
		if at, ok := st.Parked[key]; ok && r.Kind != "job" && r.Kind != "reminder" && !r.Since.After(time.UnixMilli(at)) {
			continue
		}
		if until, ok := snoozedTill(st, r, now); ok && r.SnoozedUntil.IsZero() {
			r.Level, r.SnoozedUntil = quiet, time.UnixMilli(until)
		}
		// A priority set since: on the row, else on its project.
		switch p, own := priSetOn(r, st); {
		case p != "":
			r.Pri, r.PriSet, r.PriOwn, r.PriWhy = p, true, own, ""
		case r.PriSet:
			// Handed back to ws, which works it out at its next round.
			r.Pri, r.PriSet, r.PriOwn = priNormal, false, false
		}
		since, waits := waitsOn(st, r)
		switch {
		case waits && needsUser(r.Level):
			r.Level, r.Waits, r.Note = waiting, true, waitNote(since, now)
		case !waits && r.Waits:
			// Taken back: its own level is read again in a moment.
			r.Level, r.Waits, r.Note = act, false, ""
		}
		out = append(out, r)
	}
	return out
}

// snoozedTill is until when a row is snoozed: by its own name, or with
// its project, whose snooze quiets its tasks and its pull requests too.
// The later of them when both are.
func snoozedTill(st state, r row, now time.Time) (int64, bool) {
	var till int64
	for _, name := range []string{r.Name(), r.TaskOf, r.Project} {
		if until := st.Snoozed[name]; name != "" && until > now.UnixMilli() && until > till {
			till = until
		}
	}
	return till, till != 0
}
