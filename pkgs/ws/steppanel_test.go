package main

import (
	"bufio"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Enter on a row shows what there is to read, decide or look at before a
// session is opened, and sends an answer only after the user's yes.
func TestStepPanel(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "design")
	_ = os.MkdirAll(filepath.Join(dir, "notes"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "design-attack.md"), []byte("# The attack\n"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "outside.md"), []byte("not its file\n"), 0o644)

	run := func(r row, step, typed string) (stepPanel, string, []string, []string) {
		t.Helper()
		var out strings.Builder
		var paged, told []string
		got := showStep(&out, bufio.NewReader(strings.NewReader(typed)), root, r, step,
			func(p string) error { paged = append(paged, p); return nil },
			func(s string) error { told = append(told, s); return nil })
		return got, out.String(), paged, told
	}

	// One showing a question of Claude's own is answered on its screen,
	// and an answer that cannot be sent opens the session with it kept.
	asks := row{Kind: "session", Workspace: "design", Sandbox: "design", Eff: "asking", Do: "decide", Line: "rename the field?"}
	menu := asks
	menu.State = "waiting"
	if got, _, _, told := run(menu, "decide", "yes\ny\n"); got != panelNone || len(told) != 0 {
		t.Errorf("a question on its screen: %v, told %v", got, told)
	}
	var kept strings.Builder
	if got := showStep(&kept, bufio.NewReader(strings.NewReader("rename it\ny\n\n")), root, asks, "decide", nil, func(string) error { return errors.New("no running sandbox") }); got != panelOpen || !strings.Contains(kept.String(), "rename it") || !strings.Contains(kept.String(), "no running sandbox") {
		t.Errorf("an answer that cannot be sent: %v\n%s", got, kept.String())
	}

	// To read: the file its next step names, by any of the ways it is written.
	_ = os.MkdirAll(filepath.Join(dir, "pkg", "design"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "pkg", "design", "retry.go"), []byte("package design\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "Makefile"), []byte("all:\n"), 0o644)
	// A file of any kind, and one in a folder named like the workspace.
	for next, want := range map[string]string{"pkg/design/retry.go": "pkg/design/retry.go", "the Makefile.": "Makefile"} {
		r := row{Kind: "session", Workspace: "design", Eff: "review", Do: "read", Line: "the retry loop", NextStep: next}
		if got, out, paged, _ := run(r, "read", "\n"); got != panelDone || len(paged) != 1 || paged[0] != filepath.Join(dir, want) {
			t.Errorf("read %q: %v, paged %v\n%s", next, got, paged, out)
		}
	}
	for _, next := range []string{"design-attack.md", "/home/josh/sandbox/workspace/design/design-attack.md", "read ~/sandbox/workspace/design/design-attack.md, then say so", "read " + filepath.Join(dir, "design-attack.md") + " first"} {
		r := row{Kind: "session", Workspace: "design", Eff: "review", Do: "read", Line: "the design attack", NextStep: next}
		got, out, paged, told := run(r, "read", "\n")
		if got != panelDone || len(paged) != 1 || paged[0] != filepath.Join(dir, "design-attack.md") || len(told) != 0 || !strings.Contains(out, "the design attack") {
			t.Errorf("read %q: %v, paged %v\n%s", next, got, paged, out)
		}
	}
	read := row{Kind: "session", Workspace: "design", Eff: "review", Do: "read", NextStep: "design-attack.md"}
	if got, _, _, _ := run(read, "read", "o\n"); got != panelOpen {
		t.Errorf("o after reading: %v", got)
	}
	// No file it can show, or one outside its workspace: as before.
	for _, next := range []string{"", "the summary in my last message", "../outside.md", "/etc/passwd.txt", "~/outside.md", "/x/design/../outside.md", "missing.md"} {
		r := read
		r.NextStep = next
		if got, _, paged, _ := run(r, "read", "\n"); got != panelNone || len(paged) != 0 {
			t.Errorf("read %q: %v, paged %v", next, got, paged)
		}
	}

	// To decide: the question, an answer, and a yes before it is sent.
	ask := row{Kind: "session", Workspace: "design", Sandbox: "design", Eff: "asking", Do: "decide", Line: "keep POST-only or allow GET?", NextStep: "I recommend POST-only"}
	got, out, _, told := run(ask, "decide", "POST-only\ny\n")
	if got != panelDone || len(told) != 1 || told[0] != "POST-only" || !strings.Contains(out, "keep POST-only or allow GET?") || !strings.Contains(out, "I recommend POST-only") {
		t.Errorf("an answer: %v, told %v\n%s", got, told, out)
	}
	for name, typed := range map[string]string{"no yes": "POST-only\n\n", "a no": "POST-only\nn\n", "nothing": "\n", "end of input": ""} {
		if got, _, _, told := run(ask, "decide", typed); got != panelLeft || len(told) != 0 {
			t.Errorf("%s: %v, told %v", name, got, told)
		}
	}
	if got, _, _, told := run(ask, "decide", "o\n"); got != panelOpen || len(told) != 0 {
		t.Errorf("o at the question: %v", got)
	}
	// One ws stopped is reached by its workspace; a row with no question
	// to show goes on as before.
	stopped := ask
	stopped.Sandbox = ""
	if _, out, _, told := run(stopped, "decide", "yes do it\ny\n"); len(told) != 1 || !strings.Contains(out, "To design:") {
		t.Errorf("a stopped session: told %v\n%s", told, out)
	}
	silent := ask
	silent.Line = ""
	if got, _, _, _ := run(silent, "decide", "x\ny\n"); got != panelNone {
		t.Errorf("no question said: %v", got)
	}

	// It said nothing: what it last said, and a key to ask it.
	look := row{Kind: "session", Workspace: "design", Sandbox: "design", State: "idle", LastText: "one\ntwo\nI have finished the refactor."}
	got, out, _, told = run(look, "look", "a\n")
	if got != panelDone || len(told) != 1 || told[0] != whereAsk || !strings.Contains(out, "I have finished the refactor.") {
		t.Errorf("a silent session: %v, told %v\n%s", got, told, out)
	}
	if got, _, _, told := run(look, "look", "\n"); got != panelDone || len(told) != 0 {
		t.Errorf("back: %v, told %v", got, told)
	}
	// One that did say where it stands is not for this panel.
	said := look
	said.Eff = "review"
	if got, _, _, _ := run(said, "look", "a\n"); got != panelNone {
		t.Errorf("it said its status: %v", got)
	}
	// Nor is a step ws carries out itself.
	if got, _, _, _ := run(ask, "post", "y\n"); got != panelNone {
		t.Errorf("a post: %v", got)
	}
}
