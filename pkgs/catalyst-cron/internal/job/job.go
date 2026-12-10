// Package job is a scheduled systemd unit or workflow, as configured by the
// nix module.
package job

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/robfig/cron/v3"
)

type Job struct {
	// Name is also the name of its workflow schedule on Catalyst: at most
	// 30 letters, digits and "-".
	Name string `json:"name"`
	// Cron is a standard 5 field spec, in TimeZone.
	Cron string `json:"cron"`
	// TimeZone is the IANA zone Cron is in, e.g. Europe/London. UTC when
	// empty.
	TimeZone string `json:"timeZone,omitempty"`
	Unit     string `json:"unit,omitempty"`
	// User runs Unit as a user unit of this user, when set.
	User string `json:"user,omitempty"`
	// Doctor is the App ID hosting the job-doctor agent, which explains why
	// Unit failed, when set.
	Doctor string `json:"doctor,omitempty"`

	// Workflow, in place of Unit, is a workflow of App ID AppID to run with
	// Input.
	Workflow string `json:"workflow,omitempty"`
	AppID    string `json:"appId,omitempty"`
	Input    string `json:"input,omitempty"`
}

// Load reads a JSON list of jobs, and checks each runs one thing on a cron
// spec that parses.
func Load(path string) ([]Job, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var jobs []Job
	if err := json.Unmarshal(b, &jobs); err != nil {
		return nil, err
	}
	for _, j := range jobs {
		if !validName.MatchString(j.Name) || strings.HasPrefix(j.Name, reservedPrefix) {
			return nil, fmt.Errorf("job %q: a name is 1 to 30 letters, digits and '-', not starting with %s, as it names the job's workflow schedule", j.Name, reservedPrefix)
		}
		// Five fields and nothing else: Schedule puts the seconds and the
		// time zone before them, which "@daily" or a zone in the spec
		// itself would make into something no schedule takes.
		if f := strings.Fields(j.Cron); len(f) != 5 || strings.ContainsAny(j.Cron, "@=") {
			return nil, fmt.Errorf("job %s: cron %q must be five fields (minute hour day month weekday)", j.Name, j.Cron)
		}
		if _, err := cron.ParseStandard(j.Cron); err != nil {
			return nil, fmt.Errorf("job %s: %w", j.Name, err)
		}
		if _, err := time.LoadLocation(j.TimeZone); err != nil {
			return nil, fmt.Errorf("job %s: time zone: %w", j.Name, err)
		}
		if (j.Unit == "") == (j.Workflow == "") {
			return nil, fmt.Errorf("job %s: needs exactly one of unit and workflow", j.Name)
		}
		if j.Workflow != "" && j.AppID == "" {
			return nil, fmt.Errorf("job %s: workflow needs an appId", j.Name)
		}
	}
	return jobs, nil
}

// validName is what a workflow schedule may be named, but for names with
// the runtime's own prefix.
var validName = regexp.MustCompile(`^[A-Za-z0-9-]{1,30}$`)

const reservedPrefix = "dapr-internal-schedule-"

// Schedule is when the job runs, as a workflow schedule takes it: a 6 field
// cron spec with seconds, in the job's time zone. Without a zone the spec
// is in UTC.
func (j Job) Schedule() string {
	spec := "0 " + strings.Join(strings.Fields(j.Cron), " ")
	if j.TimeZone != "" {
		return "CRON_TZ=" + j.TimeZone + " " + spec
	}
	return spec
}

// NextRun is the first cron time after now.
func (j Job) NextRun(now time.Time) (time.Time, error) {
	s, err := cron.ParseStandard(j.Cron)
	if err != nil {
		return time.Time{}, err
	}
	// Cron specs follow the zone of the time given, and the workflow clock is
	// UTC, so use this machine's local time.
	return s.Next(now.Local()), nil
}
