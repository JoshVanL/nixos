package main

import (
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

// evalCommand is `ws eval`: the user's own, at their shell. No door
// offers it, so no session can run a suite or read its results.
func evalCommand(home string, out io.Writer, w world, cfg config, accs accounts) *cobra.Command {
	root := evalRoot(home)
	asJSON := func(c *cobra.Command, v any) (bool, error) {
		if on, _ := c.Flags().GetBool("json"); !on {
			return false, nil
		}
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return true, enc.Encode(v)
	}
	withJSON := func(c *cobra.Command) *cobra.Command {
		c.Flags().Bool("json", false, "print it as JSON")
		c.ValidArgsFunction = cobra.NoFileCompletions
		return c
	}
	cmd := &cobra.Command{
		Use:   "eval",
		Short: "Measure the factory ws is, on a suite of cases with known answers",
		Long: `Run a suite of cases against ws itself and report how it did.

Each case is played by a scripted session, in a world of its own: temporary
workspaces, a made-up GitHub, a clock moved by hand. The real code of ws
decides what happens there (what a door allows, when a verdict is stale,
what is ready to merge), and a grader inside ws reads the outcome. A
session's own word that it is done counts for nothing.

  ws eval list                    the suites and their cases
  ws eval run factory             run a suite, and keep the result
  ws eval run factory --scripts bad   the scripts known to fail: shows the grader failing them
  ws eval report                  the runs kept
  ws eval report <run>            one run
  ws eval compare <run> <run>     two runs, case by case

No session is started, no model is asked and nothing leaves the machine.
Your workspaces and the list are not touched: results go to
~/sandbox/.ws/evals, which no sandbox sees. Use it before and after changing
ws: a case that passed and now fails is a regression.`,
		Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error { return c.Help() },
	}
	cmd.AddCommand(
		withFlags(func(c *cobra.Command) {
			c.Flags().Bool("live", false, "run the cases a real session can be given, within what evals.live allows in the machine's configuration")
		}, &cobra.Command{
			Use:   "auto",
			Short: "Run what is due, for a timer: it speaks up only when a case does not pass",
			Long: `Run the suite without being asked, as the timers do.

Without --live: the scripted suite, once for each build of ws. It is free,
and is skipped when the build that runs now has its result kept.

With --live: the cases a real session can be given, once, within the tokens
the machine's configuration allows (evals.live). Nothing starts while a
limit of the account is near.

A case that does not pass becomes a reminder in your Inbox and a
notification. While all passes it says nothing.`,
			Args:              cobra.NoArgs,
			ValidArgsFunction: cobra.NoFileCompletions,
			RunE: func(c *cobra.Command, _ []string) error {
				suites, err := loadSuites(evalFiles)
				if err != nil {
					return err
				}
				live, _ := c.Flags().GetBool("live")
				o := evalAutoOpts{Live: live, MaxTokens: cfg.Evals.Live.MaxTokens, Reserve: cfg.Evals.Live.Reserve, Trials: cfg.Evals.Live.Trials}
				var rig liveRig
				if live {
					if !cfg.Evals.Live.Enable {
						fmt.Fprintln(out, "automatic live runs are off (evals.live.enable)")
						return nil
					}
					if !cfg.Sandbox {
						return fmt.Errorf("cdgo sandbox is not enabled on this machine")
					}
					rig = realRig(cfg, w, accs)
					armRig(&rig)
					rig.say = func(s string) { fmt.Fprintln(out, s) }
				}
				return evalAuto(out, home, w, suites["factory"], o, rig, evalTell(w.statePath, time.Now()), time.Now())
			},
		}),
		withJSON(&cobra.Command{
			Use:   "list",
			Short: "List the suites and their cases",
			Args:  cobra.NoArgs,
			RunE: func(c *cobra.Command, _ []string) error {
				suites, err := loadSuites(evalFiles)
				if err != nil {
					return err
				}
				type item struct {
					Suite    string   `json:"suite"`
					Case     string   `json:"case_id"`
					Revision string   `json:"case_revision"`
					Kind     string   `json:"kind"`
					Task     string   `json:"public_task"`
					Checks   []string `json:"required_checks"`
				}
				var items []item
				for _, s := range slices.Sorted(func(yield func(string) bool) {
					for s := range suites {
						if !yield(s) {
							return
						}
					}
				}) {
					for _, cs := range suites[s] {
						items = append(items, item{s, cs.ID, cs.Revision, cs.Kind, cs.Task, cs.Checks})
					}
				}
				if done, err := asJSON(c, items); done {
					return err
				}
				was := ""
				for _, it := range items {
					if it.Suite != was {
						fmt.Fprintf(out, "%s%s%s\n", bold, it.Suite, reset)
						was = it.Suite
					}
					fmt.Fprintf(out, "  %-22s %s\n", it.Case, one(it.Task, 110))
				}
				return nil
			},
		}),
		func() *cobra.Command {
			c := withJSON(&cobra.Command{
				Use:   "run <suite>",
				Short: "Run a suite and keep the result",
				Args:  cobra.ExactArgs(1),
				RunE: func(c *cobra.Command, args []string) error {
					suites, err := loadSuites(evalFiles)
					if err != nil {
						return err
					}
					cases, ok := suites[args[0]]
					if !ok {
						return fmt.Errorf("no suite %q: ws eval list", args[0])
					}
					if mode, _ := c.Flags().GetString("mode"); mode == "live" {
						return liveCommandRun(c, out, root, evalTrialsRoot(home), w, cfg, accs, cases, args[0])
					} else if mode != "offline" {
						return fmt.Errorf("--mode is offline or live")
					}
					scripts, _ := c.Flags().GetString("scripts")
					label, _ := c.Flags().GetString("label")
					trials, _ := c.Flags().GetInt("trials")
					if len(label) > 80 || control(label, "") {
						return fmt.Errorf("--label is a few plain words")
					}
					m, results, err := runSuite(root, cases, args[0], scripts, label, trials, time.Now())
					if err != nil {
						return err
					}
					r := reportOf(m, results)
					if done, err := asJSON(c, r); done {
						return err
					}
					fmt.Fprint(out, r.text())
					for _, tr := range results {
						if tr.Outcome == evalPass {
							continue
						}
						fmt.Fprintf(out, "\n%s: %s\n", tr.Case, tr.Outcome)
						if tr.Error != "" {
							fmt.Fprintf(out, "  %s\n", plain(tr.Error))
						}
						for _, ch := range tr.Checks {
							if !ch.Pass {
								fmt.Fprintf(out, "  %s (%s): %s\n", ch.Name, ch.Reason, plain(ch.Evidence))
							}
						}
					}
					fmt.Fprintf(out, "\nKept as %s (ws eval report %s).\n", m.Run, m.Run)
					return nil
				},
			})
			c.Flags().String("scripts", "good", "which scripted sessions play: good (known to do the task) or bad (known not to)")
			c.Flags().String("mode", "offline", "offline: scripted sessions, free. live: real Claude sessions, which use your allowance")
			c.Flags().Int64("max-tokens", 0, "for live: how many tokens the run may use in all, a token read from the cache counting as a tenth (required)")
			c.Flags().Float64("reserve", 5, "for live: percentage points of the account's week to leave unused")
			c.Flags().String("model", "", "for live: the model, in place of the one ws gives a task")
			c.Flags().String("case", "", "for live: only this case")
			c.Flags().Bool("yes", false, "for live: do not ask before starting")
			c.Flags().Int("trials", 1, "how often each case is run")
			c.Flags().String("label", "", "a few words to know this run by, such as what you changed")
			return c
		}(),
		withJSON(&cobra.Command{
			Use:   "report [<run>]",
			Short: "Show a run, or list the runs kept",
			Args:  cobra.MaximumNArgs(1),
			RunE: func(c *cobra.Command, args []string) error {
				if len(args) == 0 {
					var all []evalReport
					for _, id := range evalRuns(root) {
						m, trials, err := loadRun(root, id)
						// Said beside the list, never inside it: with --json
						// what is printed must stay JSON.
						if err != nil {
							fmt.Fprintf(c.ErrOrStderr(), "%s cannot be read: %s\n", id, err)
							continue
						}
						all = append(all, reportOf(m, trials))
					}
					if done, err := asJSON(c, all); done {
						return err
					}
					if len(all) == 0 {
						fmt.Fprintln(out, "No runs yet: ws eval run factory")
					}
					for _, r := range all {
						note := ""
						if !r.Finished {
							note = "  (not finished)"
						}
						fmt.Fprintf(out, "%s  %-10s %-4s %d of %d passed%s  %s\n", r.Manifest.Run, r.Manifest.Suite, r.Manifest.Scripts, r.Passed, r.Started, note, plain(r.Manifest.Label))
					}
					return nil
				}
				m, trials, err := loadRun(root, args[0])
				if err != nil {
					return err
				}
				r := reportOf(m, trials)
				if done, err := asJSON(c, r); done {
					return err
				}
				fmt.Fprint(out, r.text())
				return nil
			},
		}),
		withJSON(&cobra.Command{
			Use:   "compare <baseline> <candidate>",
			Short: "Set two runs against each other, case by case",
			Args:  cobra.ExactArgs(2),
			RunE: func(c *cobra.Command, args []string) error {
				var rs [2]evalReport
				for i, id := range args {
					m, trials, err := loadRun(root, id)
					if err != nil {
						return err
					}
					rs[i] = reportOf(m, trials)
				}
				d := diffRuns(rs[0], rs[1])
				if done, err := asJSON(c, d); done {
					return err
				}
				fmt.Fprint(out, d.text())
				if rs[0].Manifest.Binary == rs[1].Manifest.Binary {
					fmt.Fprintf(out, "\n%sBoth were run by the same ws (%s), so a difference is not from a change to ws.%s\n", dim, short(rs[0].Manifest.Binary, 12), reset)
				}
				return nil
			},
		}),
	)
	return cmd
}

// What follows is for trials with real sessions, which are not built:
// how much of the week's Claude allowance evals may use. It is used by
// nothing yet, and by tests.

// evalCalibration is one measured workload: the tokens ws counted for it
// and how far the week's meter moved, as the user read it.
type evalCalibration struct {
	Tokens int64     // all kinds, as tokenUse counts them
	Points float64   // percentage points of the week
	At     time.Time // when it was measured
}

const calibrationFresh = 14 * 24 * time.Hour

// points estimates what a workload of tokens costs of the week, from a
// calibration. nil when there is none to go by: an estimate is never
// made up.
func (c evalCalibration) points(tokens int64, now time.Time) *float64 {
	if c.Tokens <= 0 || c.Points <= 0 || tokens < 0 || c.At.IsZero() || now.Sub(c.At) > calibrationFresh || now.Before(c.At) {
		return nil
	}
	p := float64(tokens) / float64(c.Tokens) * c.Points
	return &p
}

// total is every token of a use, whatever its kind.
func (t tokenUse) total() int64 { return t.In + t.Out + t.Write + t.Read }

// counted is what a use counts against a live run's cap: every token,
// with one read from the cache as a tenth of one. A session reads its
// whole conversation from the cache at each step, at about a tenth of
// the price of text sent fresh, so a plain count would be mostly that.
func (t tokenUse) counted() int64 { return t.In + t.Out + t.Write + t.Read/10 }

// evalBudget is what the user allowed evals of the week.
type evalBudget struct {
	Ceiling float64 // percentage points all evals of a week may use together
	Reserve float64 // points of the account kept free for other work
}

// admit says whether a trial planned to cost points may start, with spent
// already used by evals this week and used the account's meter as last
// read. Without a reading, a plan or a budget it may not: unattended
// work is not started on a guess.
func (b evalBudget) admit(planned *float64, spent float64, used *float64, read, resets, now time.Time) (bool, string) {
	switch {
	case b.Ceiling <= 0:
		return false, "no budget is set for evals"
	case planned == nil:
		return false, "the cost of the trial cannot be estimated: there is no calibration, or it is old"
	case used == nil || read.IsZero():
		return false, "the week's usage has not been read"
	case now.Sub(read) > time.Hour:
		return false, "the week's usage was read more than an hour ago"
	case !resets.IsZero() && !now.Before(resets) && read.Before(resets):
		return false, "the week has turned over since the usage was read"
	case *planned < 0 || spent < 0:
		return false, "a cost below nothing is no cost"
	case spent+*planned > b.Ceiling:
		return false, fmt.Sprintf("it would take evals to %.1f points of the week, over their %.1f", spent+*planned, b.Ceiling)
	case *used+*planned > 100-b.Reserve:
		return false, fmt.Sprintf("it would leave less than the %.1f points kept for other work", b.Reserve)
	}
	return true, ""
}

// usageOf sums what the sessions of a run used, from the watcher's
// counts. A session counted once however often it is named; nil when
// none of them was counted, which is not the same as nothing used.
func usageOf(by map[string]tokenUse, sessions []string) *tokenUse {
	var sum tokenUse
	seen := map[string]bool{}
	found := false
	for _, s := range sessions {
		s = strings.TrimSpace(s)
		u, ok := by[s]
		if s == "" || seen[s] || !ok {
			continue
		}
		seen[s], found = true, true
		sum = sum.add(u)
	}
	if !found {
		return nil
	}
	return &sum
}

// liveCommandRun is `ws eval run <suite> --mode live`: it says what it
// is about to spend, asks, runs and reports.
func liveCommandRun(c *cobra.Command, out io.Writer, root, trialsRoot string, w world, cfg config, accs accounts, cases []evalCase, suite string) error {
	o := liveOpts{}
	o.MaxTokens, _ = c.Flags().GetInt64("max-tokens")
	o.Reserve, _ = c.Flags().GetFloat64("reserve")
	o.Model, _ = c.Flags().GetString("model")
	o.Only, _ = c.Flags().GetString("case")
	o.Trials, _ = c.Flags().GetInt("trials")
	o.Label, _ = c.Flags().GetString("label")
	if len(o.Label) > 80 || control(o.Label, "") {
		return fmt.Errorf("--label is a few plain words")
	}
	if o.Model != "" && !modelRE.MatchString(o.Model) {
		return fmt.Errorf("--model %q is not a model's name", o.Model)
	}
	if o.MaxTokens <= 0 {
		return fmt.Errorf("a live run uses your Claude allowance: say how much it may use, with --max-tokens (for example --max-tokens 300000)")
	}
	if !cfg.Sandbox {
		return fmt.Errorf("cdgo sandbox is not enabled on this machine")
	}
	live := liveCases(cases, o.Only)
	if len(live) == 0 {
		return fmt.Errorf("no case of %s can be run live", suite)
	}
	rig := realRig(cfg, w, accs)
	// From here an interrupt ends the trial under way and stops its
	// sandbox, where it would otherwise leave a session running unseen.
	arm := func() { armRig(&rig) }
	asJSON, _ := c.Flags().GetBool("json")
	if yes, _ := c.Flags().GetBool("yes"); !yes {
		week := "not read"
		if p, err := rig.week(); err == nil && p != nil {
			week = fmt.Sprintf("%.0f%%", *p)
		}
		var ids []string
		for _, cs := range live {
			ids = append(ids, cs.ID)
		}
		model := o.Model
		if model == "" {
			model = "the one ws gives a task"
		}
		fmt.Fprintf(out, "%sA live run%s: real Claude sessions, one at a time, each stopped when it is done.\n", bold, reset)
		fmt.Fprintf(out, "  Cases:   %s, each run %s\n", strings.Join(ids, ", "), times(o.Trials))
		fmt.Fprintf(out, "  Model:   %s\n", model)
		fmt.Fprintf(out, "  Tokens:  at most %s in all, sub-agents included, a token read from the cache counting as a tenth; a trial under way can pass it by what one look (%s) takes\n", tokenText(o.MaxTokens), livePoll)
		fmt.Fprintf(out, "  Week:    the live account is at %s; nothing starts above %.0f%%\n", week, 100-o.Reserve)
		fmt.Fprintf(out, "Start it? [y]es  [n]o: ")
		var a string
		_, _ = fmt.Fscanln(c.InOrStdin(), &a)
		if a = strings.ToLower(strings.TrimSpace(a)); a != "y" && a != "yes" {
			fmt.Fprintln(out, "Not started.")
			return nil
		}
	}
	arm()
	if !asJSON {
		rig.say = func(s string) { fmt.Fprintln(out, s) }
	}
	m, results, err := runLive(root, trialsRoot, w, cases, suite, o, rig)
	if err != nil {
		return err
	}
	r := reportOf(m, results)
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(r)
	}
	fmt.Fprint(out, r.text())
	for _, tr := range results {
		if tr.Outcome == evalPass {
			continue
		}
		fmt.Fprintf(out, "\n%s: %s\n", tr.Case, tr.Outcome)
		if tr.Error != "" {
			fmt.Fprintf(out, "  %s\n", plain(tr.Error))
		}
		for _, ch := range tr.Checks {
			if !ch.Pass {
				fmt.Fprintf(out, "  %s (%s): %s\n", ch.Name, ch.Reason, plain(ch.Evidence))
			}
		}
		if tr.Leftover != "" {
			fmt.Fprintf(out, "  %sits sandbox may still run%s: %s\n", bold, reset, plain(tr.Leftover))
		}
		if tr.Kept != "" {
			fmt.Fprintf(out, "  its workspace is kept: %s\n", tr.Kept)
		}
	}
	fmt.Fprintf(out, "\nKept as %s (ws eval report %s).\n", m.Run, m.Run)
	return nil
}
