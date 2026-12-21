package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

// `ws eval auto` is the suite run without anyone asking for it, from a
// timer. The scripted suite is free: it runs once for each new build of
// ws, and is skipped when the build that runs now has its result kept.
// With --live it runs the cases a real session can be given, once, within
// the tokens the machine's configuration allows.
//
// It says nothing while all is well. A case that did not pass is put in
// the user's Inbox as a reminder, and shown as a notification.

// evalAlert is the reminder a failed automatic run leaves.
const evalAlert = "ws-evals"

// evalAutoOpts is what an automatic run is given.
type evalAutoOpts struct {
	Live      bool
	MaxTokens int64
	Reserve   float64
	Trials    int
}

// evalAuto runs what is due and tells of what did not pass. tell is how
// the user hears of it; rig is how a live run reaches the machine.
func evalAuto(out io.Writer, home string, w world, cases []evalCase, o evalAutoOpts, rig liveRig, tell func(text string) error, now time.Time) error {
	root := evalRoot(home)
	var m evalManifest
	var trials []evalTrial
	var err error
	if o.Live {
		if o.MaxTokens <= 0 {
			fmt.Fprintln(out, "no tokens are allowed for automatic live runs (evals.live.maxTokens): nothing started")
			return nil
		}
		m, trials, err = runLive(root, evalTrialsRoot(home), w, cases, "factory", liveOpts{MaxTokens: o.MaxTokens, Reserve: o.Reserve, Trials: max(o.Trials, 1), Label: "auto"}, rig)
		if err != nil && len(trials) == 0 {
			// Not started (a limit is near, usage unread): no result, and
			// nothing to tell. The next run tries again.
			fmt.Fprintf(out, "not run: %s\n", err)
			return nil
		}
	} else {
		if id := evalKeptFor(root, cases); id != "" {
			fmt.Fprintf(out, "this build's result is kept as %s\n", id)
			return nil
		}
		m, trials, err = runSuite(root, cases, "factory", "good", "auto", 1, now)
	}
	if err != nil {
		return err
	}
	r := reportOf(m, trials)
	fmt.Fprintf(out, "%s: %d of %d passed\n", m.Run, r.Passed, r.Started)
	var bad []string
	for _, tr := range trials {
		// A live trial that could not run (a limit, no session) is no
		// failure of the factory's: it is in the report, and not
		// something to act on. A scripted one that could not run is a
		// crash or a script that no longer plays, and is told.
		if tr.Outcome == evalPass || (o.Live && (tr.Outcome == evalInfra || tr.Outcome == "cancelled")) {
			continue
		}
		name := tr.Case + " (" + tr.Outcome
		if len(tr.Reasons) > 0 {
			name += ": " + strings.Join(tr.Reasons, ", ")
		}
		if name += ")"; !slices.Contains(bad, name) {
			bad = append(bad, name)
		}
	}
	if len(bad) == 0 {
		return nil
	}
	kind := "scripted"
	if o.Live {
		kind = "live"
	}
	return tell(fmt.Sprintf("%s did not pass in the %s evals: %s. See: ws eval report %s", plural(len(bad), "case"), kind, strings.Join(bad, "; "), m.Run))
}

// evalKeptFor is the kept scripted run of this very build and these very
// cases, "" when there is none yet.
func evalKeptFor(root string, cases []evalCase) string {
	digest := binaryDigest()
	if digest == "" {
		return ""
	}
	for _, id := range evalRuns(root) {
		m, _, err := loadRun(root, id)
		if err != nil || m.Mode != "offline" || m.Scripts != "good" || m.Ended == nil || m.Binary != digest || len(m.Cases) != len(cases) {
			continue
		}
		same := true
		for _, c := range cases {
			same = same && m.Cases[c.ID] == c.digest
		}
		if same {
			return id
		}
	}
	return ""
}

// evalTell puts what did not pass where the user will see it: a reminder
// in their Inbox, due now, and a notification. One reminder, replaced by
// the next: the newest result is the one that counts.
func evalTell(statePath string, now time.Time) func(string) error {
	return func(text string) error {
		err := verifyLocked(statePath, func() error {
			st, err := loadState(statePath)
			if err != nil {
				return err
			}
			if st.Reminders == nil {
				st.Reminders = map[string]reminder{}
			}
			st.Reminders[evalAlert] = reminder{Due: now.UnixMilli(), Text: text}
			return st.save(statePath)
		})
		// Best effort: no notification daemon is no reason to fail.
		_ = exec.Command("notify-send", "--app-name=ws", "--urgency=normal", "--", "ws evals", text).Run()
		return err
	}
}

// armRig makes a live run end its trial and stop its sandbox when the
// process is told to stop, where it would otherwise leave a session
// running unseen.
func armRig(rig *liveRig) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	var hit atomic.Bool
	rig.interrupted = hit.Load
	rig.sleep = func(d time.Duration) {
		select {
		case <-ch:
			hit.Store(true)
		case <-time.After(d):
		}
	}
}
