package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

// A session at work notices things that are not its task: a bug next door,
// a flaky test, a doc that is wrong. Mentioned in passing they scroll away,
// and fixed on the spot they bloat the change. `ws found` is where they go
// instead: one line, written by the session in its own workspace. The
// watcher gathers them, tells the project's manager of each once (who puts
// it in PROJECT.md's backlog or gives it to a task), and keeps them all
// for the user to list.

// finding is one thing a session noticed.
type finding struct {
	At        int64  `json:"at"` // Unix milliseconds
	What      string `json:"what"`
	PR        string `json:"pr,omitempty"`        // the pull request it is about, if any
	Workspace string `json:"workspace,omitempty"` // who found it (set by the watcher)
	Project   string `json:"project,omitempty"`   // whose manager was told (set by the watcher)
	ToUser    bool   `json:"to_user,omitempty"`   // its manager could not be told: on the user's intake list instead
}

const (
	foundMax  = 300       // characters of one finding
	foundRead = 256 << 10 // bytes read of a workspace's file
	foundTake = 5         // findings taken from one workspace in one look
	foundLine = 4 << 10   // bytes of one line of the file
	foundPR   = 200       // characters of the pull request a finding names
	foundKeep = 90 * 24 * time.Hour
)

// foundFile is where a session's findings are written, in its workspace.
func foundFile(dir string) string { return filepath.Join(dir, ".ws", "found.jsonl") }

// foundPath is the watcher's record of all of them.
func foundPath(statePath string) string {
	return filepath.Join(filepath.Dir(statePath), "found.jsonl")
}

// tidyFinding is a finding's text as ws keeps and shows it: one line, with
// no control character, of a bounded length.
func tidyFinding(what string) string {
	what = strings.Join(strings.Fields(plain(strings.ToValidUTF8(what, "?"))), " ")
	if r := []rune(what); len(r) > foundMax {
		what = string(r[:foundMax-1]) + "…"
	}
	return what
}

// addFinding is what `ws found` does in a session's workspace.
func addFinding(dir, what, pr string, now time.Time) error {
	what = tidyFinding(what)
	if what == "" {
		return fmt.Errorf(`say what you found, in a line: ws found "the retry test in pkg/x is flaky: it failed 2 of 10 runs"`)
	}
	if pr != "" {
		key, ok := prKey(pr)
		if !ok || len(pr) > foundPR {
			return fmt.Errorf("--pr %q is not a pull request (owner/repo#number, or its URL)", pr)
		}
		pr = key
	}
	line, err := json.Marshal(finding{At: now.UnixMilli(), What: what, PR: pr})
	if err != nil {
		return err
	}
	path := foundFile(dir)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, err = f.Write(append(line, '\n'))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// readRegular reads a file beneath root that a session may have written:
// at most max bytes, of its end when tail is set, and only when it is a
// plain file. It never waits: what is a pipe, or a link to one, is not
// opened for reading at all.
func readRegular(root *os.Root, path string, max int64, tail bool) ([]byte, error) {
	f, err := root.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a plain file", path)
	}
	if tail && fi.Size() > max {
		if _, err := f.Seek(-max, io.SeekEnd); err != nil {
			return nil, err
		}
	}
	return io.ReadAll(io.LimitReader(f, max))
}

// readFindings reads a workspace's findings newer than after, the oldest
// first and at most foundTake of them. The file is the session's to write:
// it is opened beneath the workspace, its end is read up to a bound (it
// only grows, and what is new is at its end), and every field is checked.
func readFindings(dir string, after int64, now time.Time) []finding {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil
	}
	defer root.Close()
	b, err := readRegular(root, filepath.Join(".ws", "found.jsonl"), foundRead, true)
	if err != nil {
		return nil
	}
	lines := bytes.Split(b, []byte("\n"))
	if len(b) == foundRead && len(lines) > 0 {
		lines = lines[1:] // cut into: the rest of a line, not one
	}
	var out []finding
	for _, line := range lines {
		var fd finding
		if len(line) == 0 || len(line) > foundLine || json.Unmarshal(line, &fd) != nil {
			continue
		}
		fd.What = tidyFinding(fd.What)
		// Not from the future: a time ahead of now would hide every
		// finding after it.
		if fd.What == "" || fd.At <= after || fd.At > now.UnixMilli() {
			continue
		}
		if key, ok := prKey(fd.PR); ok && len(fd.PR) <= foundPR {
			fd.PR = key
		} else {
			fd.PR = ""
		}
		fd.Workspace, fd.Project, fd.ToUser = "", "", false
		out = append(out, fd)
	}
	slices.SortStableFunc(out, func(a, b finding) int { return int(min(max(a.At-b.At, -1), 1)) })
	if len(out) > foundTake {
		out = out[:foundTake]
	}
	return out
}

// Whether a project's manager can be told of a finding now.
const (
	reachNow   = ""      // it runs: told at its next pause
	reachLater = "later" // it does not run: the finding goes to the user
	reachNever = "never" // it is not to be woken: the finding goes to the user
)

// gatherFound takes what sessions found since the last look. seen is, by
// workspace, the time of the newest finding taken, and is brought up to
// date. reach says whether a project's manager can be told now. It returns
// the findings, each with who found it and the project whose manager is to
// hear, and one event per workspace for those managers: a workspace's
// findings are told together, so that many of them do not push what else
// waits for the manager out of its queue.
func gatherFound(root string, ps map[string]project, st state, seen map[string]int64, now time.Time, reach func(project string) string) (found []finding, evs map[string][]prEvent) {
	evs = map[string][]prEvent{}
	files, _ := filepath.Glob(filepath.Join(root, "*", ".ws", "found.jsonl"))
	slices.Sort(files)
	for _, file := range files {
		ws := filepath.Base(filepath.Dir(filepath.Dir(file)))
		project := managerOf(root, ws, ps, st)
		how := reachNow
		if project != "" && reach != nil {
			how = reach(project)
		}
		var told []string
		for _, fd := range readFindings(filepath.Join(root, ws), seen[ws], now) {
			seen[ws] = max(seen[ws], fd.At)
			fd.Workspace, fd.Project = ws, project
			if _, own := ps[ws]; own {
				fd.Project = ws // a project's own session: its to file, nobody to tell
			}
			// Every finding is recorded at once. One whose manager cannot
			// be told now is put before the user instead of waiting.
			fd.ToUser = project != "" && how != reachNow
			found = append(found, fd)
			if project == "" || fd.ToUser {
				continue
			}
			what := fmt.Sprintf("%q", fd.What)
			if fd.PR != "" {
				what += " (about " + fd.PR + ")"
			}
			told = append(told, what)
		}
		if len(told) > 0 {
			evs[project] = append(evs[project], prEvent{PR: ws, Task: true, At: now,
				What: "found, outside its task: " + strings.Join(told, "; ") + ". Put each in PROJECT.md under ## Backlog, or give it to a task"})
		}
	}
	// A workspace that is gone has nothing left to take.
	maps.DeleteFunc(seen, func(ws string, _ int64) bool { return !exists(root, ws) })
	return found, evs
}

// saveFound adds findings to the watcher's record.
func saveFound(path string, found []finding) error {
	if len(found) == 0 {
		return nil
	}
	var b bytes.Buffer
	for _, fd := range found {
		line, _ := json.Marshal(fd)
		b.Write(line)
		b.WriteByte('\n')
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, err = f.Write(b.Bytes())
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// loadFound reads the record from since on, oldest first.
func loadFound(path string, since time.Time) []finding {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []finding
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		var fd finding
		if json.Unmarshal(sc.Bytes(), &fd) == nil && fd.At >= since.UnixMilli() && fd.What != "" {
			out = append(out, fd)
		}
	}
	return out
}

// trimFound drops findings older than foundKeep.
func trimFound(path string, now time.Time) {
	all, kept := loadFound(path, time.Time{}), loadFound(path, now.Add(-foundKeep))
	if len(kept) == len(all) {
		return
	}
	var b bytes.Buffer
	for _, fd := range kept {
		line, _ := json.Marshal(fd)
		b.Write(line)
		b.WriteByte('\n')
	}
	tmp := path + ".tmp"
	if os.WriteFile(tmp, b.Bytes(), 0o644) == nil {
		_ = os.Rename(tmp, path)
	}
}

// printFound lists findings, newest first: when, who, and what.
func printFound(out io.Writer, found []finding, now time.Time) {
	if len(found) == 0 {
		fmt.Fprintln(out, "Nothing found yet. A session files what it notices outside its task with: ws found \"...\"")
		return
	}
	for i := len(found) - 1; i >= 0; i-- {
		fd := found[i]
		who := fd.Workspace
		if fd.Project != "" && fd.Project != fd.Workspace {
			who += " (" + fd.Project + ")"
		}
		line := fmt.Sprintf("%-4s %s%s%s  %s", ago(now.Sub(time.UnixMilli(fd.At))), dim, who, reset, fd.What)
		if fd.PR != "" {
			line += "  " + dim + fd.PR + reset
		}
		fmt.Fprintln(out, line)
	}
}

// inSandbox reports whether a command, by its name and how many arguments
// it was given, runs inside a sandbox: only what writes files of the
// session's own workspace, and what must not fail noisily.
func inSandbox(name string, nargs int) bool {
	switch name {
	case "note", "status", "completion", "help":
		return true
	case "found": // filing, not listing what everyone found
		return nargs > 0
	}
	return strings.HasPrefix(name, "__complete")
}
