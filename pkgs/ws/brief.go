package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// What a session stages for the user (a review, replies, a push) comes with
// a brief and a risk tier, so that the user's time goes where it is needed:
// a low-risk item is passed in seconds, a high-risk one is read with care.
// The brief is a short Markdown file at the top of the workspace, and the
// tier is the session's own rating: both are shown, neither is trusted to
// decide anything. Nothing goes out without the user's y, whatever they say.

// risks are the tiers a session may give, in the order the Inbox lists
// them within a step: what is quickest to clear first.
var risks = [][2]string{
	{"low", "docs, comments, tests only, a mechanical change: nothing that runs differently"},
	{"normal", "an ordinary change to code, or a review with findings"},
	{"high", "an API or data format, security, concurrency, something hard to undo, or more than one repository"},
}

// briefMax is how much of a brief is read: it is a summary, not the work.
const briefMax = 8 << 10

func knownRisk(r string) bool {
	for _, k := range risks {
		if k[0] == r {
			return true
		}
	}
	return false
}

// riskRank orders rows within a step: low first, then those that gave no
// tier, normal, and high last.
func riskRank(r string) int {
	switch r {
	case "low":
		return 0
	case "high":
		return 3
	case "normal":
		return 2
	}
	return 1
}

// briefName reports whether a brief's name is one ws will read: a Markdown
// file in the workspace, by a plain relative path, whose own name starts
// with "brief". That name is also how ws post knows the file is no draft
// of replies (isBrief).
func briefName(name string) bool {
	base := filepath.Base(name)
	return name != "" && filepath.IsLocal(name) && !control(name, "") &&
		strings.HasPrefix(base, "brief") && strings.HasSuffix(base, ".md")
}

// isBrief reports whether a file in a workspace is a brief, by its name:
// what ws post must never take for replies to post, whatever links it has.
func isBrief(path string) bool { return briefName(filepath.Base(path)) }

// openBrief opens a workspace's brief. It is opened beneath the workspace:
// no link in its path, whenever it is put there, leads out of it.
func openBrief(dir, name string) (*os.File, error) {
	if !briefName(name) {
		return nil, fmt.Errorf("not a brief's name")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("not a regular file")
	}
	return f, nil
}

// checkBrief reads the tier and the brief as a session gave them, with the
// step they go with. Nothing is written.
func checkBrief(dir, do, risk, brief string) error {
	if risk == "" && brief == "" {
		return nil
	}
	if do != "post" && do != "push" {
		return fmt.Errorf("--risk and --brief go with --do post or --do push: they describe what you staged for the user")
	}
	if risk != "" && !knownRisk(risk) {
		var list []string
		for _, k := range risks {
			list = append(list, fmt.Sprintf("  %-7s %s", k[0], k[1]))
		}
		return fmt.Errorf("unknown --risk %q; the tiers are:\n%s", risk, strings.Join(list, "\n"))
	}
	if brief == "" {
		return nil
	}
	if !briefName(brief) {
		return fmt.Errorf("--brief %q: name it brief-<pull request or topic>.md, by its path from the top of the workspace", brief)
	}
	f, err := openBrief(dir, brief)
	if err != nil {
		return fmt.Errorf("--brief %q: no such file in the workspace; write it first", brief)
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil && st.Size() == 0 {
		return fmt.Errorf("--brief %q is empty", brief)
	}
	return nil
}

// setBrief records the tier and the brief for the status just set, whose
// step setAction recorded.
func setBrief(dir, risk, brief string) error {
	if risk == "" && brief == "" {
		return nil
	}
	d, _ := loadDeclared(dir)
	if err := checkBrief(dir, d.Do, risk, brief); err != nil {
		return err
	}
	d.Risk, d.Brief = risk, brief
	return d.save(dir)
}

// readBrief is a workspace's brief, safe to print; "" when there is none
// to read.
func readBrief(dir, name string) string {
	f, err := openBrief(dir, name)
	if err != nil {
		return ""
	}
	defer f.Close()
	b, _ := io.ReadAll(io.LimitReader(f, briefMax))
	return strings.TrimSpace(plain(strings.ToValidUTF8(string(b), "?")))
}

// stagedBy is the tier and the brief of what a row has for the user: its
// own, or for a pull request's row those of the session working on it.
// from is the row that gave them. They count only for the step they were
// given with: a row whose step has moved on (its replies are posted, and
// what is left is a push nobody rated) has neither.
func stagedBy(r row, kids []row, step string) (risk string, from row) {
	if step != "post" && step != "push" {
		return "", row{}
	}
	if r.Do == step && (r.Risk != "" || r.Brief != "") {
		return r.Risk, r
	}
	for _, k := range kids {
		if k.Kind != "github" && k.Do == step && (k.Risk != "" || k.Brief != "") {
			return k.Risk, k
		}
	}
	return "", row{}
}

// briefOf is the brief a row's session wrote for its step, by the name its
// status gave.
func briefOf(root string, r row, kids []row, step string) string {
	_, from := stagedBy(r, kids, step)
	if from.Brief == "" || from.Workspace == "" || filepath.IsAbs(from.Workspace) || root == "" {
		return ""
	}
	return readBrief(filepath.Join(root, from.Workspace), from.Brief)
}

// printBrief shows a workspace's brief before the user is asked anything
// about what it staged: what he reads first. pr is the pull request being
// posted, when there is one: a brief written for another is not shown.
// about what it staged: what he reads first.
func printBrief(out io.Writer, dir, pr string) {
	d, ok := loadDeclared(dir)
	if !ok || !d.current() || !needsBrief(d) || (pr != "" && d.PR != "" && !strings.EqualFold(d.PR, pr)) {
		return
	}
	text := readBrief(dir, d.Brief)
	verdict := verdictText(filepath.Dir(dir), filepath.Base(dir), true)
	if d.Risk == "" && text == "" && verdict == "" {
		return
	}
	fmt.Fprintf(out, "\n%sBrief%s", bold, reset)
	if d.Risk != "" {
		fmt.Fprintf(out, "  %srisk: %s%s", riskColour(d.Risk), d.Risk, reset)
	}
	fmt.Fprintln(out)
	if text == "" {
		fmt.Fprintf(out, "%s(the session gave no brief)%s\n", dim, reset)
	} else {
		fmt.Fprintln(out, indent(text))
	}
	// What a second session, which saw only the result, made of it.
	if verdict != "" {
		fmt.Fprintf(out, "%sVerifier: %s%s\n", verdictColour(verdict), verdict, reset)
	}
}

// verdictColour is green for a verdict that passes and is of what is
// staged now, and yellow for any other: one to read.
func verdictColour(verdict string) string {
	if strings.HasPrefix(verdict, "passes") && !strings.Contains(verdict, staleMark) {
		return green
	}
	return yellow
}

func riskColour(r string) string {
	switch r {
	case "low":
		return green
	case "high":
		return red
	}
	return yellow
}

// needsBrief reports whether a status leaves the user something staged
// that should come with a tier and a brief.
func needsBrief(d declared) bool {
	return (d.State == "blocked" || d.State == "review") && (d.Do == "post" || d.Do == "push")
}

// briefHow tells a session how to give the brief and the tier.
var briefHow = func() string {
	var list []string
	for _, k := range risks {
		list = append(list, fmt.Sprintf("  %-7s %s", k[0], k[1]))
	}
	return "write a short Markdown file at the top of the workspace (brief-<pull request or topic>.md) with these four headings, a few lines each:\n" +
		"  ## What changed\n  ## Why\n  ## How it was checked   (what you ran and what it showed; say what you did not check)\n  ## Look at first       (the one or two places most worth the user's eyes)\n" +
		"and name it with --brief <that file>, with --risk and one of:\n" +
		strings.Join(list, "\n") + "\n" +
		"When unsure between two tiers, give the higher."
}()

// briefAsk is what a session is told when it staged something without a
// tier or a brief.
var briefAsk = "What you staged needs a brief and a risk tier, so the user knows what it is before opening it. " +
	"Run your ws status again with the same words, --do and --push as before, and for it " + briefHow + "\n" +
	"Then stop, without repeating your answer."

// addBrief gives the status a session last said its brief and risk tier,
// and says that status again as it stands: the same state, line, step and
// what to push. For a session that staged a post or a push before it knew
// to say them, which would otherwise have to repeat its whole status from
// memory.
func addBrief(dir, risk, brief string, now time.Time) error {
	d, ok := loadDeclared(dir)
	if !ok || d.State == "" {
		return fmt.Errorf("you have said no status yet: say it in full, ws status <state> \"...\" --do ... --brief ... --risk ...")
	}
	if d.Do != "post" && d.Do != "push" {
		return fmt.Errorf("your status (%s: %s) stages no post or push for the user, so there is nothing for a brief to describe: say your status in full instead", d.State, d.Line)
	}
	if risk == "" || brief == "" {
		return fmt.Errorf("give both: ws status --brief <file> --risk low|normal|high")
	}
	if err := checkBrief(dir, d.Do, risk, brief); err != nil {
		return err
	}
	d.Risk, d.Brief = risk, brief
	d.At, d.SaidTurn = now.UnixMilli(), d.TurnAt
	return d.save(dir)
}
