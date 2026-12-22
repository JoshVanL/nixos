package main

import (
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

// `ws inbox --audit` lists the rows of the Inbox whose step the user
// cannot carry out from the row: those they have to open and ask about.
// It only reads, and is the measure of whether the Inbox is worth its
// name: every such row is a fault of a session's status or of ws.

// auditFinding is one such row and what is wrong with it.
type auditFinding struct {
	Row  string `json:"row"`
	Step string `json:"step"`
	Why  string `json:"why"`
	// Kept out of the Inbox while its session is asked to put it right.
	Held bool `json:"held,omitempty"`
}

// auditRows goes through the rows that are the user's turn.
func auditRows(rs []row, root string) (found []auditFinding, turns int) {
	for _, r := range rs {
		// One kept out of the Inbox for its fault (handled.go) is still
		// one to ask: listed, and not counted among the user's turns.
		if r.Unclear != "" && r.Parent == "" {
			found = append(found, auditFinding{Row: r.Name(), Step: stepOf(r, kidsOf(rs, r), root), Why: r.Unclear, Held: true})
			continue
		}
		if !needsUser(r.Level) || r.Parent != "" {
			continue
		}
		turns++
		kids := kidsOf(rs, r)
		step := stepOf(r, kids, root)
		own := r.Kind != "github" && r.Workspace != "" && !filepath.IsAbs(r.Workspace)
		why := ""
		switch {
		case r.State == "finished":
			why = "every wave has merged: nothing is left to do"
		case own && (r.Declared == "blocked" || r.Declared == "review" || r.Declared == "asking") && ghByHand.MatchString(r.NextStep+" "+r.Line):
			why = "it hands you a gh command to run, for something ws carries out itself"
		case commandsFile.MatchString(r.NextStep):
			why = "it sends you to a file of commands to run by hand"
		case own && r.Do == "push" && len(r.Push) == 0:
			why = "it says push and names nothing to push"
		case own && r.Do == "post" && step != "post":
			why = "it says post and nothing is staged to post"
		case step == "look" && r.Kind == "session" && r.Eff == "":
			why = "its session did not say what it needs"
		case step == "look" && r.Kind != "github":
			why = "it names no step"
		case step == "decide" && own && r.Line != "" && !hostStep(r.NextStep) && !strings.Contains(r.Line+" "+r.NextStep, "?"):
			why = "it asks for a decision and says no question"
		case step == "read" && own && fileIn(root, r.Workspace, r.NextStep+" "+r.Line) == "":
			why = "it has something to read and names no file that is there"
		case (step == "merge" || step == "ci") && stepPR(step, r, kids) == "":
			why = "it names no pull request to open"
		case doCommand(step, r, kids) == nil && step != "remind":
			why = "Enter has nothing to run for it"
		}
		if why != "" {
			found = append(found, auditFinding{Row: r.Name(), Step: step, Why: why})
		}
	}
	return found, turns
}

func inboxCommand(w world, out io.Writer) *cobra.Command {
	c := &cobra.Command{
		Use:   "inbox --audit",
		Short: "List the Inbox rows whose step cannot be carried out from the row",
		Long: `With --audit: go through the rows that are your turn, and list each whose
step you could not carry out by pressing Enter on it, with what is wrong:
a session that did not say what it needs, a decision with no question, a
file to read that is not there, a push that names nothing. It only reads.`,
		Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			if on, _ := c.Flags().GetBool("audit"); !on {
				return fmt.Errorf("ws inbox --audit lists the rows that cannot be carried out; the Inbox itself is ws")
			}
			rs, err := w.collectFast(time.Now())
			if err != nil {
				return err
			}
			found, turns := auditRows(rs, w.root)
			// With the Inbox going by what was dealt with: a row that is
			// back with nothing new since is a fault of ws itself.
			if st, err := loadState(w.statePath); err == nil {
				found = append(found, returned(rs, st)...)
			}
			var held []auditFinding
			found = slices.DeleteFunc(found, func(f auditFinding) bool {
				if f.Held {
					held = append(held, f)
				}
				return f.Held
			})
			if asJSON, _ := c.Flags().GetBool("json"); asJSON {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				return enc.Encode(struct {
					Turns    int            `json:"rows"`
					Findings []auditFinding `json:"cannot_be_carried_out"`
					Held     []auditFinding `json:"kept_out_while_asked"`
				}{turns, append([]auditFinding{}, found...), append([]auditFinding{}, held...)})
			}
			for _, f := range found {
				fmt.Fprintf(out, "%-8s %-40s %s\n", f.Step, plain(f.Row), f.Why)
			}
			fmt.Fprintf(out, "%d of %s cannot be carried out from the row.\n", len(found), plural(turns, "row"))
			if len(held) > 0 {
				fmt.Fprintf(out, "\nKept out of the Inbox while its session is asked to say what it needs (at most %s):\n", ago(unclearFor))
				for _, f := range held {
					fmt.Fprintf(out, "%-8s %-40s %s\n", f.Step, plain(f.Row), f.Why)
				}
			}
			return nil
		},
	}
	c.Flags().Bool("audit", false, "list the rows whose step cannot be carried out from the row")
	c.Flags().Bool("json", false, "as JSON")
	return c
}

// auditTold is a fault of a session's status it was asked to put right.
type auditTold struct {
	Key string `json:"key"` // the fault, and the status it was found in
	At  int64  `json:"at"`  // Unix milliseconds
}

// auditEvery is how often at most one session is asked to say its status
// again: each asking is a turn of its own, and one ws stopped is started
// for it.
const auditEvery = 24 * time.Hour

// auditToTell is, by workspace, the request to say its status again, for
// each session whose row the user could not carry out: once for a fault
// in a status, and not again until that status has changed. Only
// sessions at rest that ws can reach.
func auditToTell(rs []row, root string, st state, hs []holder, prw *prWatch, now time.Time) map[string]prEvent {
	out := map[string]prEvent{}
	found, _ := auditRows(rs, root)
	// A row put right is forgotten, so that the same fault at a later
	// time is one to ask about again.
	faulty := map[string]bool{}
	for _, f := range found {
		if i := slices.IndexFunc(rs, func(r row) bool { return r.Name() == f.Row }); i >= 0 {
			faulty[rs[i].Workspace] = true
		}
	}
	// Forgotten only when its row is the user's turn and now right: one
	// that is only out of the way for a while (busy, snoozed, dealt
	// with) still has the status it was asked about.
	for ws := range prw.AuditTold {
		if !faulty[ws] && slices.ContainsFunc(rs, func(r row) bool { return r.Kind != "github" && r.Workspace == ws && needsUser(r.Level) }) {
			delete(prw.AuditTold, ws)
		}
	}
	for _, f := range found {
		i := slices.IndexFunc(rs, func(r row) bool { return r.Name() == f.Row })
		if i < 0 {
			continue
		}
		r := rs[i]
		ws := r.Workspace
		// Not one open in a window: the user may be typing in it, and what
		// is sent would be typed into their line.
		if r.Kind != "session" || ws == "" || filepath.IsAbs(ws) || st.NoWake[ws] || r.Attached || r.State == "busy" || r.State == "waiting" || r.State == "finished" {
			continue
		}
		_, idle := st.Idled[ws]
		if !idle && !slices.ContainsFunc(hs, func(h holder) bool { return h.Workspace == ws }) {
			continue // killed, or never started: nothing to tell
		}
		key := auditKey(f, r)
		// Asked a moment ago on the user's Enter (askAgain): not twice.
		if now.Sub(time.UnixMilli(st.Asked[ws])) < unclearFor {
			continue
		}
		if t, ok := prw.AuditTold[ws]; ok && (t.Key == key || now.Sub(time.UnixMilli(t.At)) < auditEvery) {
			continue
		}
		if prw.AuditTold == nil {
			prw.AuditTold = map[string]auditTold{}
		}
		prw.AuditTold[ws] = auditTold{Key: key, At: now.UnixMilli()}
		out[ws] = prEvent{PR: ws, At: now, Note: true, What: auditText(f)}
	}
	return out
}

// auditHint is what puts a fault right, in a sentence.
func auditHint(f auditFinding) string {
	switch {
	case strings.Contains(f.Why, "gh command"):
		return ghByHandHint("edit") + " A comment or replies go in a replies-*.md file with `--do post`."
	case strings.Contains(f.Why, "file of commands"):
		return "name no file of commands to run by hand. What is to be pushed goes through `--do push --push ...`; a step only they can take is one command or one link, written out in `--next`."
	case strings.Contains(f.Why, "no question"):
		return "with `--do decide`, put the question in the line, ending in a question mark, and your recommendation in `--next`. If it is not a decision but something to do on GitHub, name the pull request with `--pr` and use `--do ci` or `--do merge`, with the one thing to do in `--next`."
	case strings.Contains(f.Why, "names no file"):
		return "with `--do read`, name the file in `--next` by its path from the top of your workspace, and check that it is there."
	case strings.Contains(f.Why, "nothing is staged to post"):
		return "`ws post` finds nothing of yours left to post: a review already created on GitHub and replies already posted are done, and are not offered again. If something is still to post, stage it again (a new review folder, or a replies file with what is left) and say so with `--do post`; if what is left is another step, say that one."
	case strings.Contains(f.Why, "nothing to push"):
		return "with `--do push`, name each clone to push with `--push clone=...,remote=...,branch=...,message=...`."
	case strings.Contains(f.Why, "no pull request"):
		return "name the pull request with `--pr owner/repo#n`."
	}
	return "say where you stand (`ws status --help` explains the states), with the step it leaves them in `--do`."
}

// auditText is what a session is told of its row's fault.
func auditText(f auditFinding) string {
	return "Your row in the user's list cannot be carried out from the list: " + f.Why + ". They act on a row without opening your session, so say your status again with `ws status` so that it is enough: " + auditHint(f) + " If nothing is left for them to do, say `waiting` (with what you wait on) or `done`."
}

// askable reports whether a fault leaves Enter with nothing to carry out
// but opening the session to ask it: those ws asks about by itself.
func askable(f auditFinding) bool {
	for _, s := range []string{"nothing to push", "nothing is staged to post", "names no step", "did not say what it needs", "gh command", "file of commands"} {
		if strings.Contains(f.Why, s) {
			return true
		}
	}
	return false
}

// faultOf is the fault of a row that is the user's turn, if it has one
// ws can ask its session about: a session's own row, not open in a
// window (what is sent would be typed into the user's line).
func faultOf(rs []row, r row, root string, st state, now time.Time) (auditFinding, bool) {
	// Not a job (it has no session of its own to ask), nor a row that
	// leads others: that one stays where it is, with what is under it.
	if r.Kind == "github" || r.Kind == "job" || r.Workspace == "" || filepath.IsAbs(r.Workspace) || r.Attached || r.State == "busy" || r.Raised || r.Lead {
		return auditFinding{}, false
	}
	// Asked on an Enter before, and back still at fault: asking again
	// would only hide it again. It is opened, for the user to see.
	if now.Sub(time.UnixMilli(st.Asked[r.Workspace])) < auditEvery {
		return auditFinding{}, false
	}
	found, _ := auditRows(rs, root)
	for _, f := range found {
		if f.Row == r.Name() && !f.Held && askable(f) {
			return f, true
		}
	}
	return auditFinding{}, false
}

// askAgain asks a row's session, for the user, to say what it needs so
// that the row can be carried out, and notes when: the row is out of the
// Inbox until it has answered, or for unclearFor if it does not
// (hideUnclear). tell sends to the session, starting it if ws stopped it.
func askAgain(statePath, ws string, f auditFinding, now time.Time, tell func(text string) error) error {
	if err := tell("[ws] " + auditText(f)); err != nil {
		return err
	}
	return verifyLocked(statePath, func() error {
		st, err := loadState(statePath)
		if err != nil {
			return err
		}
		if st.Asked == nil {
			st.Asked = map[string]int64{}
		}
		// Those long past are dropped with it.
		for k, at := range st.Asked {
			if now.Sub(time.UnixMilli(at)) > 2*auditEvery {
				delete(st.Asked, k)
			}
		}
		st.Asked[ws] = now.UnixMilli()
		return st.save(statePath)
	})
}

// auditKey names one fault of one status, or of one turn's end for a
// session that said none: what a session is asked about once.
func auditKey(f auditFinding, r row) string {
	at := r.DeclaredAt
	if at.IsZero() {
		at = r.Since
	}
	return f.Why + " @" + at.UTC().Format(time.RFC3339)
}

// willAsk reports whether the watcher asks, or has asked, a row's
// session about this fault: not when it asked about another within the
// day, since it then leaves this one be (auditToTell).
func willAsk(told map[string]auditTold, f auditFinding, r row, now time.Time) bool {
	t, ok := told[r.Workspace]
	return !ok || t.Key == auditKey(f, r) || now.Sub(time.UnixMilli(t.At)) >= auditEvery
}
