package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStartGate(t *testing.T) {
	three, none, big := 3, 0, 500.0
	cfg := config{ProjectWaitCap: 6, ProjectTokensPerDay: 100}
	// The machine's limits, and the project's own where the user set them:
	// also to none.
	if l := limitsOf(cfg, designRec{}); l.Waiting != 6 || l.Tokens != 100 {
		t.Errorf("the machine's limits: %+v", l)
	}
	if l := limitsOf(cfg, designRec{WaitCap: &three, DayTokens: &big}); l.Waiting != 3 || l.Tokens != 500 {
		t.Errorf("the project's own: %+v", l)
	}
	if l := limitsOf(cfg, designRec{WaitCap: &none}); l.Waiting != 0 || startGate(l, 40, 0) != "" {
		t.Errorf("a limit set to none still holds: %+v", l)
	}
	rs := []row{
		{Workspace: "proj", Project: "proj", Level: yours},
		{Workspace: "t1", TaskOf: "proj", Level: act},
		{Workspace: "t2", TaskOf: "proj", Level: quiet},
		{Kind: "github", Project: "proj", Level: turn},
		{Workspace: "proj2", Project: "proj2", Raised: true, Level: turn},
		{Workspace: "t3", TaskOf: "other", Level: act},
		{Workspace: "alone", Level: act},
	}
	// Not its pull requests' rows, nor a row listed only for them.
	if n := waitingOn(rs, "proj2"); n != 0 {
		t.Errorf("%d rows of proj2 wait, want 0", n)
	}
	if n := waitingOn(rs, "proj"); n != 2 {
		t.Errorf("%d rows of proj wait, want 2", n)
	}
	if n := waitingOn(rs, ""); n != 0 {
		t.Errorf("%d rows of no project", n)
	}
	l := limits{Waiting: 3, Tokens: 100}
	if why := startGate(l, 2, 99); why != "" {
		t.Errorf("under both limits: %s", why)
	}
	if why := startGate(l, 3, 0); !strings.Contains(why, "3 things of this project wait") {
		t.Errorf("at the waiting limit: %q", why)
	}
	if why := startGate(l, 0, 100); !strings.Contains(why, "100M of its 100M tokens") {
		t.Errorf("at the token limit: %q", why)
	}
	if why := startGate(limits{}, 99, 9999); why != "" {
		t.Errorf("with no limits: %s", why)
	}
	now := time.Date(2026, 12, 22, 15, 0, 0, 0, time.Local)
	b := tokenBook{Days: map[string]map[string]tokenUse{
		"2026-12-22": {"proj": {Out: 2_000_000, In: 1_000_000, Read: 10_000_000}, "other": {Out: 9_000_000}},
		"2026-12-21": {"proj": {Out: 50_000_000}},
	}}
	// 5 x 2M written, 1M sent, a tenth of 10M read: 12M, of today only.
	if got := spentOn(b, "proj", now); got != 12 {
		t.Errorf("spent today: %v, want 12", got)
	}
}

func TestDigest(t *testing.T) {
	w, dir := campaignRoot(t, testDesign, testWaves)
	now := time.Date(2026, 12, 22, 18, 0, 0, 0, time.Local)
	_ = os.WriteFile(filepath.Join(dir, logFile), []byte("# Log\n\n## 21/12/2026\n- old news\n\n## 22/12/2026\n- the suite fails for sealing only\n- task seal is on the version byte\n\n## Notes\nlater\n"), 0o644)
	if got := logToday(dir, now, 200); got != "the suite fails for sealing only task seal is on the version byte" {
		t.Errorf("today's entry: %q", got)
	}
	if got := logToday(dir, now.AddDate(0, 0, 1), 200); got != "" {
		t.Errorf("a day with no entry: %q", got)
	}
	st := loadStateOr(w.statePath)
	st.Managers = map[string]bool{"proj": true}
	ps := readProjects(w.root)
	rs := []row{{Workspace: "proj", Project: "proj", Level: yours}}
	b := tokenBook{Days: map[string]map[string]tokenUse{"2026-12-22": {"proj": {Out: 4_000_000}}}}
	lines := digest(w.root, ps, st, rs, b, now)
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "proj: design not agreed yet, 1 wait on you, 20M tokens. the suite fails") {
		t.Fatalf("the digest: %q", lines)
	}
	// In its build phase it says which wave it is on.
	rec := st.Designs["proj"]
	rec.Phase, rec.AgreedAt = phaseBuild, now.UnixMilli()
	st.Designs["proj"] = rec
	if l := digest(w.root, ps, st, nil, tokenBook{}, now); len(l) != 1 || !strings.HasPrefix(l[0], "proj: wave 1 of 2. ") {
		t.Errorf("in its build phase: %q", l)
	}
	// A project with no manager, or with no log, is not in it.
	st.Managers = nil
	if l := digest(w.root, ps, st, rs, b, now); len(l) != 0 {
		t.Errorf("a project with no manager is in the digest: %q", l)
	}
	// Once a day from the set time on, on days off too.
	sat := time.Date(2026, 12, 26, 18, 30, 0, 0, time.Local)
	if !digestDue("18:00", sat, sat.AddDate(0, 0, -1)) {
		t.Error("not due on a day off")
	}
	if digestDue("18:00", sat, sat.Add(-10*time.Minute)) {
		t.Error("due twice a day")
	}
	if digestDue("18:00", sat.Add(-2*time.Hour), sat.AddDate(0, 0, -1)) {
		t.Error("due before its time")
	}
	if digestDue("", sat, time.Time{}) {
		t.Error("due with no time set")
	}
}

func TestRetroDue(t *testing.T) {
	open := parseProject("proj", testWaves)
	done := parseProject("proj", strings.ReplaceAll(testWaves, "- [ ]", "- [x]"))
	agreed := designRec{Phase: phaseBuild, AgreedAt: 1}
	for name, c := range map[string]struct {
		p    project
		rec  designRec
		want bool
	}{
		"finished":            {done, agreed, true},
		"waves still open":    {open, agreed, false},
		"asked already":       {done, designRec{Phase: phaseBuild, AgreedAt: 1, RetroAsked: 5}, false},
		"still in its design": {done, designRec{Phase: phaseDesign}, false},
		"never had a design":  {done, designRec{}, false},
		"no waves":            {parseProject("proj", "# X\n"), agreed, false},
	} {
		if got := retroDue(c.p, c.rec); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
	if !strings.Contains(retroAsk, retroFile) || !strings.Contains(retroAsk, "at most three") {
		t.Error("the asking does not say what to write")
	}
}
