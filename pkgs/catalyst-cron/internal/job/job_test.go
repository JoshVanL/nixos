package job

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestNextRun(t *testing.T) {
	loc, err := time.LoadLocation("America/Sao_Paulo")
	if err != nil {
		t.Fatal(err)
	}
	orig := time.Local
	time.Local = loc
	t.Cleanup(func() { time.Local = orig })

	// 2026-09-25 15:30 UTC is 12:30 in Sao Paulo (UTC-3).
	now := time.Date(2026, 9, 25, 15, 30, 0, 0, time.UTC)

	for spec, want := range map[string]time.Time{
		"0 13 * * *": time.Date(2026, 9, 25, 16, 0, 0, 0, time.UTC),
		"0 12 * * *": time.Date(2026, 9, 26, 15, 0, 0, 0, time.UTC),
		"0 0 * * 1":  time.Date(2026, 9, 28, 3, 0, 0, 0, time.UTC),
	} {
		got, err := Job{Cron: spec}.NextRun(now)
		if err != nil {
			t.Fatalf("%s: %v", spec, err)
		}
		if !got.Equal(want) {
			t.Errorf("%s: got %s, want %s", spec, got, want)
		}
	}

	if _, err := (Job{Cron: "not a cron"}).NextRun(now); err == nil {
		t.Error("expected error for invalid spec")
	}
}

func TestSchedule(t *testing.T) {
	for want, j := range map[string]Job{
		"CRON_TZ=Europe/London 0 0 13 * * 1-5": {Cron: "0 13 * * 1-5", TimeZone: "Europe/London"},
		"CRON_TZ=Europe/London 0 */10 * * * *": {Cron: " */10  * * * * ", TimeZone: "Europe/London"},
		"0 30 9 * * 1":                         {Cron: "30 9 * * 1"}, // no zone: UTC
	} {
		if got := j.Schedule(); got != want {
			t.Errorf("%+v: got %q, want %q", j, got, want)
		}
	}
}

func TestLoad(t *testing.T) {
	for jobs, ok := range map[string]bool{
		`[{"name":"zfs-backup","cron":"0 13 * * *","timeZone":"Europe/London","unit":"a.service"}]`: true,
		`[{"name":"a","cron":"0 13 * * *","timeZone":"Mars/Olympus","unit":"a.service"}]`:           false,
		// A name is its workflow schedule's: 30 letters, digits and '-'.
		`[{"name":"bump-catalyst-agents-deps","cron":"0 13 * * *","unit":"a.service"}]`:       true,
		`[{"name":"a-name-of-thirty-one-characters","cron":"0 13 * * *","unit":"a.service"}]`: false,
		`[{"name":"with_underscore","cron":"0 13 * * *","unit":"a.service"}]`:                 false,
		`[{"name":"","cron":"0 13 * * *","unit":"a.service"}]`:                                false,
		`[{"name":"dapr-internal-schedule-x","cron":"0 13 * * *","unit":"a.service"}]`:        false,
		// Five fields only: what Schedule puts before them would make
		// anything else into a spec no schedule takes.
		`[{"name":"a","cron":"@daily","unit":"a.service"}]`:                                   false,
		`[{"name":"a","cron":"@every 10m","unit":"a.service"}]`:                               false,
		`[{"name":"a","cron":"CRON_TZ=UTC 0 13 * * *","unit":"a.service"}]`:                   false,
		`[{"name":"a","cron":"0 0 13 * * *","unit":"a.service"}]`:                             false,
		`[{"name":"a","cron":"0 13 * * *","unit":"a.service"}]`:                               true,
		`[{"name":"a","cron":"0 13 * * *","workflow":"bump","appId":"x","input":"y"}]`:        true,
		`[{"name":"a","cron":"0 13 * * *"}]`:                                                  false,
		`[{"name":"a","cron":"0 13 * * *","unit":"a.service","workflow":"bump","appId":"x"}]`: false,
		`[{"name":"a","cron":"0 13 * * *","workflow":"bump"}]`:                                false,
		`[{"name":"a","cron":"not a cron","unit":"a.service"}]`:                               false,
	} {
		path := filepath.Join(t.TempDir(), "jobs.json")
		if err := os.WriteFile(path, []byte(jobs), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(path); (err == nil) != ok {
			t.Errorf("%s: got err %v, want ok %t", jobs, err, ok)
		}
	}
}
