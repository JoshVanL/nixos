package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// The watcher (`ws watch`) gathers every row every few seconds for the bar.
// It writes what it found here, and the commands that only show the list
// read this instead of gathering it all again: reading the live state takes
// seconds (every process, a hundred workspaces, the Claude CLI), the file
// milliseconds. Anything that acts on a session (send, start, open) still
// looks at the live state itself.
type snapshot struct {
	At    time.Time     `json:"at"`
	Rows  []row         `json:"rows"`
	Views []projectView `json:"projects"`
	Warn  []string      `json:"warn"`
}

// How old a snapshot may be. The watcher writes one every 3 seconds; past
// this it is taken to have stopped, and the state is read directly.
const snapshotFresh = 12 * time.Second

func snapshotPath() string {
	return filepath.Join(runDir(), "snapshot.json")
}

func writeSnapshot(s snapshot) {
	b, err := json.Marshal(s)
	if err != nil || os.MkdirAll(runDir(), 0o700) != nil {
		return
	}
	tmp := snapshotPath() + ".tmp" // one writer: the watcher
	if os.WriteFile(tmp, b, 0o600) == nil {
		_ = os.Rename(tmp, snapshotPath())
	}
}

// latest returns the watcher's snapshot when it is fresh, with what the user
// has marked done or snoozed since it was written applied, so that `ws done`
// shows at once.
func (w world) latest(now time.Time) (snapshot, bool) {
	var s snapshot
	b, err := os.ReadFile(snapshotPath())
	if err != nil || json.Unmarshal(b, &s) != nil || now.Sub(s.At) > snapshotFresh || now.Before(s.At.Add(-time.Minute)) {
		return snapshot{}, false
	}
	st, err := loadState(w.statePath)
	if err != nil {
		return snapshot{}, false
	}
	rs := s.Rows[:0]
	for _, r := range s.Rows {
		// A reminder marked done since the snapshot is gone.
		if _, ok := st.Reminders[r.Reminder]; r.Kind == "reminder" && !ok {
			continue
		}
		switch at, parked := st.Parked[parkedKey(r)]; {
		case parked && r.Kind == "workspace":
			continue
		case parked && (r.Kind == "session" || r.Kind == "sandbox") && !r.Since.After(time.UnixMilli(at)):
			continue // as rows() hides it: until it does something new
		case parked && r.Kind == "github" && !r.Since.After(time.UnixMilli(at)):
			continue
		}
		// One dealt with since the snapshot leaves at once (handled.go).
		// Not one listed for something else than its own cause: a project
		// raised by a pull request, a review whose session has a question.
		if h, ok := st.Handled[handledKey(r)]; ok && handledKey(r) != "" && needsUser(r.Level) && r.State != "waiting" && !r.Raised && !r.Back && r.Stage != "Claude has a question" && !h.isNew(r.Cause) {
			r.Level, r.HandledAt = quiet, time.UnixMilli(h.At)
		}
		if until, ok := st.Snoozed[r.Name()]; ok && now.UnixMilli() < until && r.SnoozedUntil.IsZero() {
			r.Level, r.SnoozedUntil = quiet, time.UnixMilli(until)
		}
		rs = append(rs, r)
	}
	s.Rows = rs
	// A project marked done, or brought back, since the snapshot.
	for i, v := range s.Views {
		_, parked := st.Parked[v.Name]
		s.Views[i].Done = parked && !slices.ContainsFunc(rs, func(r row) bool { return r.Project == v.Name && r.Level != quiet })
	}
	return s, true
}

// parkedKey is the name `ws done` records for a row.
func parkedKey(r row) string {
	if r.Kind == "github" {
		return r.PR
	}
	return r.Workspace
}
