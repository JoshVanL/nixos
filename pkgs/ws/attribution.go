package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Nothing goes out in the user's name that names Claude as an author or
// links to a session: no commit, pull request, review, reply or update.
// Sessions are told so (their instructions), and Claude Code is set not
// to add its trailers. This is the check behind both: ws refuses to
// commit, push, open or post a text that carries one, wherever it came
// from (a message a session wrote, a commit picked from someone else).

// attributionREs each match one line that carries it.
var attributionREs = []*regexp.Regexp{
	// A trailer naming Claude or Anthropic as an author.
	regexp.MustCompile(`(?i)^\s*co-authored-by\s*:.*(claude|anthropic)`),
	// The trailer a session on the web adds, and any link to a session.
	regexp.MustCompile(`(?i)^\s*claude-session\s*:`),
	regexp.MustCompile(`(?i)\bclaude\.ai/(code|chat|share)\b`),
	regexp.MustCompile(`(?i)\bnoreply@anthropic\.com\b`),
	regexp.MustCompile(`(?i)generated (with|by) \[?claude\b`),
}

// attributed is the first line of a text that carries Claude's
// attribution or a link to a session, "" for a text with none.
func attributed(text string) string {
	for _, line := range strings.Split(text, "\n") {
		for _, re := range attributionREs {
			if re.MatchString(line) {
				return strings.TrimSpace(line)
			}
		}
	}
	return ""
}

// attributionErr is the refusal of something that carries it.
type attributionErr struct {
	What string // what carries it: "the commit message fix.txt", "commit 1a2b3c4"
	Line string
}

func (e attributionErr) Error() string {
	return fmt.Sprintf("%s names Claude as an author or links to a session (%q): ws sends nothing out with that. Take the line out", e.What, one(plain(e.Line), 120))
}

// attributionIn checks a text, and says what carries it.
func attributionIn(what, text string) error {
	if line := attributed(text); line != "" {
		return attributionErr{What: what, Line: line}
	}
	return nil
}

// stagedAttribution checks what a session stages for the user to send
// out, as it says so (ws status --do push or post): the commit messages
// it names, and what it drafted to post. Said then, the session puts it
// right before the user ever sees it; ws push and ws post check again.
func stagedAttribution(dir, step string, specs []pushSpec) error {
	if step != "push" && step != "post" {
		return nil
	}
	for _, sp := range specs {
		if sp.Message == "" || !filepath.IsLocal(sp.Message) {
			continue
		}
		if b, err := os.ReadFile(filepath.Join(dir, sp.Message)); err == nil {
			if err := attributionIn("the commit message "+sp.Message, string(b)); err != nil {
				return err
			}
		}
	}
	left, _ := pendingDrafts(dir, "")
	for _, d := range left {
		if err := attributionIn("a reply in "+filepath.Base(d.File), d.Body); err != nil {
			return err
		}
	}
	reviews, _ := filepath.Glob(filepath.Join(dir, "pr*review*"))
	for _, rv := range reviews {
		if reviewSettled(rv) {
			continue
		}
		files, _ := filepath.Glob(filepath.Join(rv, "*.md"))
		for _, f := range files {
			if b, err := os.ReadFile(f); err == nil {
				if err := attributionIn(filepath.Join(filepath.Base(rv), filepath.Base(f)), string(b)); err != nil {
					return err
				}
			}
		}
	}
	for _, n := range pendingLinear(dir) {
		if err := attributionIn("an update drafted for Linear", n.Body); err != nil {
			return err
		}
	}
	return nil
}
