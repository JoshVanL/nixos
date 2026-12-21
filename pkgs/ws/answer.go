package main

import (
	"crypto/sha256"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Answering a menu from the list (the key inbox.answerMenus). When a
// session's screen shows a numbered menu, the watcher reads its options
// off the screen it already reads (stuck.go), and the user picks one from
// the row: Enter then the number in the terminal, a button on the phone.
// Both run `ws __opt`, which looks at the screen again before it presses
// anything, and never presses Enter on a menu it has not just read.

// option is one line of a menu: its number, its words, the hint under
// it, and whether the cursor is on it.
type option struct {
	N      int    `json:"n"`
	Label  string `json:"label"`
	Hint   string `json:"hint,omitempty"`
	Cursor bool   `json:"cursor,omitempty"`
	// On the first option only: the question the menu asks, which is
	// part of its name.
	Question string `json:"question,omitempty"`
}

var optionLine = regexp.MustCompile(`^\s*(❯\s*)?(\d+)\.\s+(\S.*?)\s*$`)

// freeText is an option that asks for typing, which a number cannot give.
func freeText(label string) bool {
	l := strings.ToLower(strings.TrimRight(label, ". "))
	return strings.HasPrefix(l, "type something") || l == "other"
}

// parseOptions reads the menu a screen shows: the numbered options right
// above the hint "Enter to select", with the cursor on one of them. It
// gives them only when every line of the menu reads as an option or as
// the rest of one, and they are numbered from 1 with none left out: a
// menu ws does not fully understand is not offered for answering. An
// option that asks for typing is left out of what is offered.
func parseOptions(screen string) []option {
	all := strings.Split(screen, "\n")
	hint := -1
	for i, l := range all {
		if strings.Contains(l, menuHint) {
			hint = i
		}
	}
	if hint < 0 {
		return nil
	}
	last := -1
	for i := hint - 1; i >= 0 && i >= hint-5; i-- {
		if optionLine.MatchString(boxEdge.Replace(all[i])) {
			last = i
			break
		}
		// Between the options and the hint there may be the rest of the
		// last option, or nothing: not other text.
		if c := cleanLine(all[i]); c != "" && !wrapsUnder(all, i) {
			return nil
		}
	}
	if last < 0 {
		return nil
	}
	first := last
	for i := last - 1; i >= 0; i-- {
		if optionLine.MatchString(boxEdge.Replace(all[i])) {
			first = i
			continue
		}
		if cleanLine(all[i]) != "" && wrapsUnder(all, i) {
			continue
		}
		break
	}
	var out []option
	cursor := false
	for i := first; i < hint; i++ {
		l := boxEdge.Replace(all[i])
		if m := optionLine.FindStringSubmatch(l); m != nil {
			n, err := strconv.Atoi(m[2])
			if err != nil || n != len(out)+1 || n > 9 {
				return nil
			}
			out = append(out, option{N: n, Label: one(plain(m[3]), 120), Cursor: m[1] != ""})
			cursor = cursor || m[1] != ""
			continue
		}
		if c := cleanLine(all[i]); c != "" && len(out) > 0 {
			o := &out[len(out)-1]
			o.Hint = one(plain(strings.TrimSpace(o.Hint+" "+c)), 200)
		}
	}
	// The question: the lines right above the options, up to a gap.
	var asked []string
	for i := first - 1; i >= 0 && len(asked) < 4; i-- {
		c := cleanLine(all[i])
		if c == "" && len(asked) > 0 {
			break
		}
		if c != "" {
			asked = append([]string{c}, asked...)
		}
	}
	if len(out) > 0 {
		out[0].Question = one(plain(strings.Join(asked, " ")), 300)
	}
	if !cursor || len(out) < 2 {
		return nil
	}
	return out
}

// pickable is the options a user may pick: not the ones that ask for typing.
func pickable(opts []option) []option {
	var out []option
	for _, o := range opts {
		if !freeText(o.Label) {
			out = append(out, o)
		}
	}
	return out
}

// optionsHash names a menu by its question and all its options, so that an answer meant
// for one menu is never given to another.
func optionsHash(opts []option) string {
	if len(opts) == 0 {
		return ""
	}
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%q\n", opts[0].Question)
	for _, o := range opts {
		_, _ = fmt.Fprintf(h, "%d %q\n", o.N, o.Label)
	}
	return fmt.Sprintf("%x", h.Sum(nil))[:12]
}

// errScreenChanged is the menu not being the one the user saw.
var errScreenChanged = fmt.Errorf("the screen changed: nothing was pressed (open it to see what it shows now)")

// answerWait is how long a session is given to take a key before its
// screen is read again.
var answerWait = 1500 * time.Millisecond

// answerOption picks option n of the menu named by hash in a session.
// read gives its screen, and press sends one key. The menu is read again
// first: if it is not that menu, nothing is pressed. Then the number is
// pressed, and after a moment the screen read once more: with the menu
// gone it is done; with the same menu still there and the cursor on n,
// Enter is pressed; with anything else, nothing more is pressed.
func answerOption(n int, hash string, read func() (string, error), press func(key string) error, wait func()) error {
	screen, err := read()
	if err != nil {
		return fmt.Errorf("its screen could not be read: %w", err)
	}
	opts := parseOptions(screen)
	if hash == "" || optionsHash(opts) != hash {
		return errScreenChanged
	}
	i := n - 1
	if i < 0 || i >= len(opts) || opts[i].N != n || freeText(opts[i].Label) {
		return fmt.Errorf("the menu has no option %d to pick", n)
	}
	// With the cursor on an option that takes typing, a number would be
	// typed into it.
	for _, o := range opts {
		if o.Cursor && freeText(o.Label) {
			return fmt.Errorf("its cursor is on an option that takes typing: nothing was pressed. Open it to answer")
		}
	}
	// The cursor is on it already: Enter picks it, on the menu just read.
	// A number then Enter could reach a menu that came after.
	if opts[i].Cursor {
		if err := press("Enter"); err != nil {
			return fmt.Errorf("the Enter key could not be sent: %w", err)
		}
		wait()
		if screen, err = read(); err == nil && optionsHash(parseOptions(screen)) == hash {
			return fmt.Errorf("the Enter key was pressed on %d, and the menu is still there. Open it to see", n)
		}
		return nil
	}
	if err := press(strconv.Itoa(n)); err != nil {
		return fmt.Errorf("the key could not be sent: %w", err)
	}
	wait()
	screen, err = read()
	if err != nil {
		return fmt.Errorf("%d was pressed, and its screen could not be read after: %w", n, err)
	}
	after := parseOptions(screen)
	switch {
	case len(after) == 0:
		return nil // the menu is gone: it took the number
	case optionsHash(after) != hash:
		return fmt.Errorf("%d was pressed, and another menu shows now: nothing more was pressed. Open it to see", n)
	case !after[i].Cursor:
		return fmt.Errorf("%d was pressed, and the menu did not move to it: nothing more was pressed. Open it to see", n)
	}
	// The same menu, read a moment ago, with the cursor on that option.
	if err := press("Enter"); err != nil {
		return fmt.Errorf("the Enter key could not be sent: %w", err)
	}
	wait()
	if screen, err = read(); err == nil && optionsHash(parseOptions(screen)) == hash {
		return fmt.Errorf("%d and Enter were pressed, and the menu is still there. Open it to see", n)
	}
	return nil
}

// optionsHint is the footer's word for a row with a menu: "Enter, then
// 1 Comment · 2 Request changes".
func optionsHint(opts []option) string {
	var parts []string
	for _, o := range pickable(opts) {
		parts = append(parts, fmt.Sprintf("%d %s", o.N, one(o.Label, 40)))
	}
	if len(parts) == 0 {
		return ""
	}
	return "Enter, then " + strings.Join(parts, " · ")
}

// menuName is what a menu's name (optionsHash) looks like.
var menuName = regexp.MustCompile(`^[0-9a-f]{12}$`)

// keysOf is the session a row's keys go to: its own, or for a pull
// request whose review shows a menu, that session's, as its page shows.
func keysOf(r row) string {
	if r.Sandbox == "" && r.OptionsOf != "" && loadConfig().Inbox.AnswerMenus {
		return r.OptionsOf
	}
	return r.Sandbox
}

// answerFor is how long after Enter a number still answers the menu.
const answerFor = 30 * time.Second
