package main

import (
	"bufio"
	"fmt"
	"io"
	"slices"
	"strings"
)

// A project's tasks each stage their own review, replies or push. Taken one
// by one from the Inbox, that is a trip per item. ws do <project> walks all
// of them in one sitting: in the order the project's waves give, the quick
// ones first within a wave, each still shown and confirmed as ws post and
// ws push do it. Nothing goes out here that would not go out there.

// batchItem is one staged thing of a project: the row that has it, and the
// step to carry out for it.
type batchItem struct {
	Row  row
	Step string // post or push
	Risk string
	PR   string
}

// projectBatch lists what a project's tasks and pull requests have staged
// for the user, in the order to take it.
func projectBatch(rs []row, p project, root string) []batchItem {
	waveOf := func(pr string) int {
		for i, w := range p.Waves {
			if slices.ContainsFunc(w.PRs, func(have string) bool { return strings.EqualFold(have, pr) }) {
				return i
			}
		}
		return len(p.Waves)
	}
	var out []batchItem
	seen := map[string]bool{}
	for _, r := range rs {
		// Its tasks and its pull requests: the manager's own step is the
		// manager's row's, not part of the batch.
		if n := partOf(r, p.Name); n != 2 && n != 3 {
			continue
		}
		if !needsUser(r.Level) {
			continue
		}
		kids := kidsOf(rs, r)
		step := stepOf(r, kids, root)
		run := doCommand(step, r, kids)
		if (step != "post" && step != "push") || len(run) == 0 || run[0] != step {
			continue
		}
		// A pull request's row and its task's row name the same thing.
		if key := strings.Join(run, " "); seen[key] {
			continue
		} else {
			seen[key] = true
		}
		risk, _ := stagedBy(r, kids, step)
		out = append(out, batchItem{Row: r, Step: step, Risk: risk, PR: stepPR(step, r, kids)})
	}
	slices.SortStableFunc(out, func(a, b batchItem) int {
		if d := waveOf(a.PR) - waveOf(b.PR); d != 0 {
			return d
		}
		if d := riskRank(a.Risk) - riskRank(b.Risk); d != 0 {
			return d
		}
		return a.Row.since().Compare(b.Row.since())
	})
	return out
}

// runBatch walks the items: before each, enter goes into it, s skips it and
// q stops. carry carries one out (ws do on its row), where the user may
// still answer no to everything. It returns what was
// gone into and what was not, by name.
func runBatch(project string, items []batchItem, in io.Reader, out io.Writer, carry func(batchItem) error) (went, skipped []string) {
	read := bufio.NewReader(in)
	fmt.Fprintf(out, "%s%s%s: %d staged, in the order of its waves.\n", bold, plain(project), reset, len(items))
	for i, it := range items {
		fmt.Fprintf(out, "  %d. %-5s %s", i+1, it.Step, plain(it.Row.Name()))
		if it.Risk != "" {
			fmt.Fprintf(out, "  %s%s risk%s", riskColour(it.Risk), it.Risk, reset)
		}
		if line := it.Row.Line; line != "" {
			fmt.Fprintf(out, "  %s%s%s", dim, short(plain(line), 60), reset)
		}
		fmt.Fprintln(out)
	}
	stopped := false
	for i, it := range items {
		name := it.Row.Name()
		if stopped {
			skipped = append(skipped, name)
			continue
		}
		fmt.Fprintf(out, "\n%s[%d/%d] %s %s%s  (enter: go on · s: skip · q: stop) ", bold, i+1, len(items), it.Step, plain(name), reset)
		answer, err := read.ReadString('\n')
		switch a := strings.ToLower(strings.TrimSpace(answer)); {
		case err != nil && answer == "", a == "q":
			stopped = true
			skipped = append(skipped, name)
			continue
		case a == "s" || a == "n":
			skipped = append(skipped, name)
			continue
		}
		if err := carry(it); err != nil {
			fmt.Fprintf(out, "%s%s: %s%s\n", red, plain(name), plain(err.Error()), reset)
			skipped = append(skipped, name)
			continue
		}
		went = append(went, name)
	}
	return went, skipped
}

// batchReport is what the project's manager is told afterwards. ws knows
// which items the user went into, not what they answered there: whether
// each was posted or pushed is for its task to say.
func batchReport(went, skipped []string) string {
	text := "[ws] The user went through what your tasks staged."
	if len(went) > 0 {
		text += " Gone into: " + strings.Join(went, ", ") + ". Whether each was posted or pushed, its task says with its status once it is told (ws --json): do not take it as done before that."
	}
	if len(skipped) > 0 {
		text += " Left for later: " + strings.Join(skipped, ", ") + "."
	}
	return text
}
