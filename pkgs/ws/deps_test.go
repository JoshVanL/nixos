package main

import (
	"bytes"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// "(on ...)" beside a pull request says what it is on, and is no pull
// request of the wave itself.
func TestProjectDeps(t *testing.T) {
	p := parseProject("docs", `# Merge the docs round

## Waves

- [ ] 1. Base: o/docs#1767
- [ ] 2. Pages: o/docs#1770 (on #1767), https://github.com/o/docs/pull/1771 (stacked on #1767, o/site#12), o/docs#1772
- [ ] 3. Notes (on the side): o/docs#1780
`)
	if len(p.Waves) != 3 {
		t.Fatalf("waves: %+v", p.Waves)
	}
	w := p.Waves[1]
	if strings.Join(w.PRs, " ") != "o/docs#1770 o/docs#1771 o/docs#1772" {
		t.Fatalf("the wave's pull requests: %v", w.PRs)
	}
	if strings.Join(w.After["o/docs#1770"], " ") != "o/docs#1767" || strings.Join(w.After["o/docs#1771"], " ") != "o/docs#1767 o/site#12" || len(w.After["o/docs#1772"]) != 0 {
		t.Fatalf("what each is on: %v", w.After)
	}
	if w.Text != "2. Pages" {
		t.Errorf("the wave's name: %q", w.Text)
	}
	// Brackets that speak of no pull request stay part of the name.
	if got := p.Waves[2]; got.Text != "3. Notes (on the side)" || len(got.After) != 0 || strings.Join(got.PRs, " ") != "o/docs#1780" {
		t.Errorf("wave 3: %+v", got)
	}

	root := filepath.Join(t.TempDir(), "workspace")
	green := func(pr string) myPR { return myPR{PR: pr, State: "OPEN", Review: "APPROVED", Checks: "SUCCESS"} }
	gh := ghCache{Mine: []myPR{green("o/docs#1767"), green("o/docs#1770"), green("o/docs#1771"), {PR: "o/docs#1772", State: "OPEN", Review: "APPROVED", Checks: "FAILURE"}}}
	v := p.view(known(root, gh))
	if strings.Join(v.Landing.Ready, " ") != "o/docs#1767" || len(v.Landing.WaitsOn) != 2 {
		t.Fatalf("before the base merges: %+v", v.Landing)
	}
	if got := v.Landing.landText("o/docs#1771"); got != "waits on #1767, o/site#12" {
		t.Errorf("1771 %q", got)
	}
	// The base merges, and someone else's pull request too.
	gh.Mine[0].State, gh.Mine[0].MergedAt = "MERGED", time.Now()
	v = p.view(known(root, gh))
	if strings.Join(v.Landing.Ready, " ") != "o/docs#1770" || strings.Join(v.Landing.WaitsOn["o/docs#1771"], " ") != "o/site#12" {
		t.Fatalf("after the base merged: %+v", v.Landing)
	}
	gh.Closed = map[string]string{"o/site#12": "MERGED"}
	v = p.view(known(root, gh))
	if strings.Join(v.Landing.Ready, " ") != "o/docs#1770 o/docs#1771" || len(v.Landing.WaitsOn) != 0 {
		t.Fatalf("after both merged: %+v", v.Landing)
	}
	var b bytes.Buffer
	printProject(&b, v, screen{})
	if page := b.String(); !strings.Contains(page, "Ready to merge now, in this order: o/docs#1770, o/docs#1771") || !strings.Contains(page, "o/docs#1770 open, approved, ready to merge") {
		t.Errorf("the project page:\n%s", page)
	}
	t.Log("\n" + b.String())

}

// A base counts as merged once ws has seen it so, whoever's it is and
// however it is spelt; its dependents are told once.
func TestBasesRemembered(t *testing.T) {
	root := filepath.Join(t.TempDir(), "workspace")
	p := parseProject("docs", "# Goal\n\n## Waves\n\n- [ ] 1. A: o/docs#1770\n- [ ] 2. B: [o/docs#1771](https://github.com/o/docs/pull/1771) (on O/Site#12), o/docs#1772 [draft] (on #1770)\n- [ ] 3. C: o/docs#1770 (on o/else#5)\n")
	ps := map[string]project{"docs": p}
	if on := p.on(); strings.Join(on["o/docs#1771"], " ") != "O/Site#12" || strings.Join(on["o/docs#1772"], " ") != "o/docs#1770" || strings.Join(on["o/docs#1770"], " ") != "o/else#5" {
		t.Fatalf("what each is on: %v", on)
	}
	if strings.Contains(strings.Join(p.Waves[1].PRs, " "), "Site") {
		t.Fatalf("a base became a pull request of the wave: %v", p.Waves[1].PRs)
	}
	now := time.Now()
	gh := ghCache{Mine: []myPR{
		{PR: "o/docs#1770", State: "OPEN", Review: "APPROVED", Checks: "SUCCESS"},
		{PR: "o/docs#1771", State: "OPEN", Review: "APPROVED"}, // a repository with no checks
		{PR: "o/docs#1772", State: "OPEN", Review: "APPROVED", Checks: "SUCCESS"},
	}}
	// A bracket beside its second mention counts: 1770 waits on o/else#5.
	if l := p.land(known(root, gh)); len(l.Ready) != 0 || len(l.WaitsOn) != 3 {
		t.Fatalf("before anything merged: %+v", l)
	}
	asked := map[string]int{}
	answers := map[string]string{"O/Site#12": "OPEN", "o/else#5": "OPEN"}
	ask := func(pr string) (string, error) {
		asked[pr]++
		if answers[pr] == "" {
			return "", fmt.Errorf("not found")
		}
		return answers[pr], nil
	}
	var prw prWatch
	if m := prw.noteBases(ps, gh, now, ask); len(m) != 0 || asked["O/Site#12"] != 1 || asked["o/docs#1770"] != 0 {
		t.Fatalf("first look: merged %v, asked %v", m, asked)
	}
	// Not asked again at once.
	prw.noteBases(ps, gh, now.Add(time.Minute), ask)
	if asked["O/Site#12"] != 1 {
		t.Fatalf("asked again within a minute: %v", asked)
	}
	// Someone else's base merges, seen only by asking.
	answers["O/Site#12"] = "MERGED"
	m := prw.noteBases(ps, gh, now.Add(baseAskEvery), ask)
	if strings.Join(m, " ") != "O/Site#12" {
		t.Fatalf("merged: %v", m)
	}
	told := baseMerged(m, ps, func(pr string) string { return "https://github.com/" + pr }, now)
	if len(told) != 1 || told[0].PR != "o/docs#1771" || !strings.Contains(told[0].What, "O/Site#12, merged") || !strings.Contains(told[0].What, "merge the base branch in") {
		t.Fatalf("told: %+v", told)
	}
	if again := prw.noteBases(ps, gh, now.Add(2*baseAskEvery), ask); len(again) != 0 {
		t.Fatalf("told twice: %v", again)
	}
	// Kept for the views, after GitHub's searches have forgotten it.
	if err := prw.save(root); err != nil {
		t.Fatal(err)
	}
	l := p.land(known(root, gh))
	if strings.Join(l.Ready, " ") != "o/docs#1771" || len(l.WaitsOn["o/docs#1771"]) != 0 {
		t.Fatalf("after someone else's base merged: %+v", l)
	}
}

// The bracket is read however it is written, and what it names is never a
// pull request of the wave; a pull request that conflicts is not ready.
func TestDepsForms(t *testing.T) {
	p := parseProject("docs", `# Goal

## Waves

- [ ] 1. A: [o/docs#1771](https://github.com/o/docs/pull/1771) (on [#1767](https://github.com/o/docs/pull/1767))
- [ ] 2. B: o/docs#1772 (On o/docs#1767), o/docs#1773 (depends on #1772)
- [ ] 3. C: o/docs#1774, and all of it (on o/site#9)
`)
	on := p.on()
	if strings.Join(on["o/docs#1771"], " ") != "o/docs#1767" || strings.Join(on["o/docs#1772"], " ") != "o/docs#1767" || strings.Join(on["o/docs#1773"], " ") != "o/docs#1772" {
		t.Fatalf("what each is on: %v", on)
	}
	for _, w := range p.Waves {
		for _, pr := range w.PRs {
			if pr == "o/docs#1767" || pr == "o/site#9" {
				t.Errorf("a base became a pull request of wave %q: %v", w.Text, w.PRs)
			}
		}
	}
	ok := func(pr string) myPR { return myPR{PR: pr, State: "OPEN", Review: "APPROVED", Checks: "SUCCESS"} }
	root := filepath.Join(t.TempDir(), "workspace")
	gh := ghCache{
		Mine:   []myPR{{PR: "o/docs#1767", State: "MERGED"}, ok("o/docs#1771"), ok("o/docs#1772")},
		Pulses: map[string]prPulse{"o/docs#1772": {Conflict: true}},
	}
	l := p.land(known(root, gh))
	if strings.Join(l.Ready, " ") != "o/docs#1771" {
		t.Fatalf("ready: %v (a conflicting pull request is not)", l.Ready)
	}
	if d := known(root, gh)[2].describe(); !strings.Contains(d, "conflicts") {
		t.Errorf("described as %q", d)
	}
}

// GitHub is asked beside the loop: the first ask only starts it, a later
// one has the answer, and one that fails is asked again.
func TestBaseAsker(t *testing.T) {
	release := make(chan struct{})
	calls := 0
	a := &baseAsker{from: func(pr string) (string, error) {
		calls++
		<-release
		if calls == 1 {
			return "", fmt.Errorf("no network")
		}
		return "MERGED", nil
	}}
	wait := func(want string) {
		t.Helper()
		for i := 0; i < 200; i++ {
			if s, err := a.ask("O/R#1"); err == nil {
				if s != want {
					t.Fatalf("answered %q, want %q", s, want)
				}
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatal("never answered")
	}
	if _, err := a.ask("o/r#1"); err == nil {
		t.Fatal("answered before GitHub did")
	}
	close(release)
	wait("")       // the failed one: not known
	wait("MERGED") // asked again
}

// A second bracket beside the same pull request counts too; GitHub not yet
// saying whether one conflicts keeps it from ready; and only so many bases
// are asked about in one round.
func TestDepsMore(t *testing.T) {
	p := parseProject("docs", "# Goal\n\n## Waves\n\n- [ ] 1. A: o/docs#1770 (on o/docs#1767) (on o/site#2), o/docs#1771\n")
	on := p.on()
	if strings.Join(on["o/docs#1770"], " ") != "o/docs#1767 o/site#2" || len(on["o/docs#1771"]) != 0 {
		t.Fatalf("what each is on: %v", on)
	}
	root := filepath.Join(t.TempDir(), "workspace")
	gh := ghCache{
		Mine:   []myPR{{PR: "o/docs#1771", State: "OPEN", Review: "APPROVED", Checks: "SUCCESS"}},
		Pulses: map[string]prPulse{"o/docs#1771": {MergeUnknown: true}},
	}
	if l := p.land(known(root, gh)); len(l.Ready) != 0 {
		t.Fatalf("ready while GitHub does not know whether it conflicts: %v", l.Ready)
	}
	var line strings.Builder
	line.WriteString("# Goal\n\n## Waves\n\n- [ ] 1. A: o/r#1")
	for i := 0; i < 100; i++ {
		fmt.Fprintf(&line, " (on a/b#%d)", 1000+i)
	}
	big := parseProject("big", line.String()+"\n")
	asked := 0
	var prw prWatch
	prw.noteBases(map[string]project{"big": big}, ghCache{}, time.Now(), func(string) (string, error) { asked++; return "OPEN", nil })
	if asked != basesAsked {
		t.Fatalf("asked about %d bases in one round", asked)
	}
	// And only a few questions run at a time.
	hold := make(chan struct{})
	a := &baseAsker{from: func(string) (string, error) { <-hold; return "OPEN", nil }}
	for i := 0; i < 20; i++ {
		_, _ = a.ask(fmt.Sprintf("o/r#%d", i))
	}
	a.mu.Lock()
	running := len(a.busy)
	a.mu.Unlock()
	close(hold)
	if running != basesAtOnce {
		t.Fatalf("%d questions at once", running)
	}
}

// The bound on questions goes round all the bases: one answered goes to
// the back of the queue.
func TestBasesTakeTurns(t *testing.T) {
	var line strings.Builder
	line.WriteString("# Goal\n\n## Waves\n\n- [ ] 1. A: o/r#1")
	for i := 0; i < 25; i++ {
		fmt.Fprintf(&line, " (on a/b#%d)", 1000+i)
	}
	ps := map[string]project{"big": parseProject("big", line.String()+"\n")}
	var prw prWatch
	seen := map[string]bool{}
	now := time.Now()
	for round := 0; round < 3; round++ {
		prw.noteBases(ps, ghCache{}, now.Add(time.Duration(round)*baseAskEvery), func(pr string) (string, error) { seen[pr] = true; return "OPEN", nil })
	}
	if len(seen) != 25 {
		t.Fatalf("%d of 25 bases were asked about in three rounds", len(seen))
	}
}
