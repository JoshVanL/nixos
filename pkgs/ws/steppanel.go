package main

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

// The step panel. Enter on a row whose step is
// to read something, to decide something or to look shows what there is
// to do before any session is opened: the file to read is shown, the
// question is put with a line for the answer, and a row that said nothing
// shows what its session last said. Without it Enter opens the session,
// and the user has to ask it what it wants.

// stepPanel is what the panel did with a row.
type stepPanel int

const (
	panelNone stepPanel = iota // not a row for the panel: go on as before
	panelDone                  // carried out
	panelLeft                  // looked at and left: a question not answered
	panelOpen                  // the user asked for the session
)

// fileIn finds the file a next step names: a path in the workspace, given
// from its top or in full. "" when it names none that is there.
var pathWord = regexp.MustCompile(`[~\w./@+-]+`)

func fileIn(root, ws, text string) string {
	if ws == "" || filepath.IsAbs(ws) {
		return ""
	}
	dir := filepath.Join(root, ws)
	top, err := os.OpenRoot(dir)
	if err != nil {
		return ""
	}
	defer top.Close()
	for _, word := range pathWord.FindAllString(text, 40) {
		word = strings.TrimRight(word, ".")
		rel := word
		if filepath.IsAbs(word) || strings.HasPrefix(word, "~") {
			// Written from the home or the workspaces' folder, as its
			// session sees it or as the user does: the same place.
			i := strings.Index(word, "/"+ws+"/")
			if i < 0 {
				continue
			}
			rel = word[i+len(ws)+2:]
		}
		// Within the workspace only, whatever the text says.
		if fi, err := top.Stat(rel); err == nil && fi.Mode().IsRegular() {
			return filepath.Join(dir, rel)
		}
	}
	return ""
}

// showStep is the panel for one row. page shows a file, tell sends text
// to the row's session and ask puts a question to the user: all three
// given, so that a test needs no terminal.
func showStep(out io.Writer, in *bufio.Reader, root string, r row, step string, page func(path string) error, tell func(text string) error) stepPanel {
	ask := func(q string) string {
		fmt.Fprint(out, q)
		line, _ := in.ReadString('\n')
		return strings.TrimSpace(line)
	}
	head := func() {
		fmt.Fprintf(out, "%s%s%s\n", bold, r.Name(), reset)
		if r.Line != "" {
			fmt.Fprintf(out, "  %s\n", plain(r.Line))
		}
		if r.NextStep != "" {
			fmt.Fprintf(out, "  %sNext:%s %s\n", dim, reset, plain(r.NextStep))
		}
	}
	// Its session, running or one ws starts for a message.
	reach := r.Sandbox
	if reach == "" && r.Kind == "session" && r.Workspace != "" && !filepath.IsAbs(r.Workspace) {
		reach = r.Workspace
	}
	switch {
	case step == "read":
		path := fileIn(root, r.Workspace, r.NextStep+" "+r.Line)
		if path == "" {
			return panelNone
		}
		head()
		if err := page(path); err != nil {
			fmt.Fprintf(out, "%s could not be shown: %s\n", path, err)
			return panelNone
		}
		if a := strings.ToLower(ask("\n[Enter] back to the list  [o]pen its session: ")); a == "o" || a == "open" {
			return panelOpen
		}
		return panelDone
	// Not one showing a question or a permission prompt of Claude's own:
	// that is answered on its screen, and nothing can be typed past it.
	case step == "decide" && (r.Eff == "asking" || r.Eff == "blocked") && reach != "" && r.Line != "" && r.State != "waiting":
		head()
		answer := ask("\nYour answer (empty: back to the list, o: open its session): ")
		switch strings.ToLower(answer) {
		case "":
			return panelLeft
		case "o", "open":
			return panelOpen
		}
		fmt.Fprintf(out, "\nTo %s:\n  %s\n", reach, plain(answer))
		if a := strings.ToLower(ask("Send it? [y]es  [N]o: ")); a != "y" && a != "yes" {
			fmt.Fprintln(out, "Not sent.")
			return panelLeft
		}
		if err := tell(answer); err != nil {
			// The answer is not lost: it stays on screen, and the session
			// is opened to give it there.
			fmt.Fprintf(out, "Not sent: %s\nYour answer, to give it there:\n  %s\n", err, plain(answer))
			ask("\n[Enter] open its session: ")
			return panelOpen
		}
		fmt.Fprintln(out, "Sent.")
		return panelDone
	case step == "look" && r.Eff == "" && r.Kind == "session" && r.Do == "":
		// It said nothing of where it stands: what it last said, then.
		head()
		if r.LastText != "" {
			fmt.Fprintf(out, "%sIt did not say what it needs. What it last said:%s\n%s\n", dim, reset, indent(tailOf(plain(r.LastText), 12)))
		} else {
			fmt.Fprintf(out, "%sIt did not say what it needs.%s\n", dim, reset)
		}
		q := "\n[Enter] back to the list  [o]pen its session: "
		if reach != "" {
			q = "\n[a]sk it where it stands  [o]pen its session  [Enter] back to the list: "
		}
		switch a := strings.ToLower(ask(q)); {
		case a == "o" || a == "open":
			return panelOpen
		case (a == "a" || a == "ask") && reach != "":
			if err := tell(whereAsk); err != nil {
				fmt.Fprintf(out, "Not asked: %s\n", err)
			} else {
				fmt.Fprintln(out, "Asked. Its row says what it needs once it answers.")
			}
		}
		return panelDone
	}
	return panelNone
}

// whereAsk is what the panel types into a session that ended its turn
// without saying where it stands.
const whereAsk = "[ws] You ended your turn without saying where you stand. Say it now with `ws status` (`ws status --help` explains the states), with the step it leaves the user in `--do` if there is one, and `done` if nothing is left."

// tailOf is the last n lines of a text.
func tailOf(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// pageFile shows a file in the user's pager.
func pageFile(path string) error {
	pager := os.Getenv("PAGER")
	if pager == "" {
		pager = "less"
	}
	// Through the shell: PAGER may hold options. The file is its
	// argument, never part of the command.
	cmd := exec.Command("sh", "-c", pager+` "$1"`, "pager", path)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}
