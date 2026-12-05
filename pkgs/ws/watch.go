package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// watcher turns session state changes into bar text and notifications.
type watcher struct {
	root   string
	status map[string]string // session ID to last seen status
	unseen map[string]bool   // sessions that stopped and have not been looked at since
}

// step takes the current live sessions and the workspace whose window has
// focus ("" if none), and returns a notification for each session that
// stopped working out of sight.
//
// A session stays "unseen" until it works again, exits, or its workspace
// window gets focus. Sessions outside a cdgo-sandbox have no known window.
// ponytail: those are cleared by the first two only.
func (w *watcher) step(sessions []session, focused string) (notes []string) {
	status := map[string]string{}
	for _, s := range sessions {
		status[s.SessionID] = s.Status
		ws := workspaceOf(w.root, s.Cwd)
		inFocus := ws != "" && ws == focused

		if s.Status == "busy" || inFocus {
			delete(w.unseen, s.SessionID)
		} else if w.status[s.SessionID] == "busy" {
			w.unseen[s.SessionID] = true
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
	}
	for id := range w.unseen {
		if _, ok := status[id]; !ok {
			delete(w.unseen, id)
		}
	}
	w.status = status
	return notes
}

// bar is the text for the dwm bar: what needs attention, then the time.
func (w *watcher) bar(now time.Time) string {
	var waiting, done int
	for id := range w.unseen {
		if w.status[id] == "waiting" {
			waiting++
		} else {
			done++
		}
	}
	var parts []string
	if waiting > 0 {
		parts = append(parts, fmt.Sprintf("%d waiting", waiting))
	}
	if done > 0 {
		parts = append(parts, fmt.Sprintf("%d done", done))
	}
	date := fmt.Sprintf("%s %d/%.2d/%.2d %.2d:%.2d",
		now.Weekday(), now.Year(), now.Month(), now.Day(), now.Hour(), now.Minute())
	if len(parts) == 0 {
		return date
	}
	return strings.Join(parts, " · ") + " | " + date
}

func watch(root, sessionsDir string) {
	w := &watcher{root: root, status: map[string]string{}, unseen: map[string]bool{}}
	last := ""
	for {
		for _, note := range w.step(liveSessions(sessionsDir), focusedWorkspace()) {
			// Best effort: a missing notification daemon must not stop the bar.
			_ = exec.Command("notify-send", "--app-name=ws", note).Run()
		}
		if text := w.bar(time.Now()); text != last {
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
	files, _ := filepath.Glob(filepath.Join(os.Getenv("XDG_RUNTIME_DIR"), "ws", "*.window"))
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
