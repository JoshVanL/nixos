package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/workflow"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/joshvanl/catalyst-cron/internal/job"
)

// A job's row of `catalyst-cron list`, from its workflow schedule.
func TestScheduled(t *testing.T) {
	loc, err := time.LoadLocation("Europe/London")
	if err != nil {
		t.Fatal(err)
	}
	orig := time.Local
	time.Local = loc
	t.Cleanup(func() { time.Local = orig })

	j := job.Job{Name: "zfs-backup", Cron: "0 13 * * *", TimeZone: "Europe/London", Unit: "zfs_uploader.service"}
	at := func(h, m int) *timestamppb.Timestamp {
		return timestamppb.New(time.Date(2026, 12, 10, h, m, 0, 0, time.UTC))
	}
	run := func(st protos.OrchestrationStatus) *protos.WorkflowScheduleRun {
		return &protos.WorkflowScheduleRun{InstanceId: "zfs-backup_ab12cd_20261210T130000Z", RuntimeStatus: &st,
			CreatedTimestamp: at(13, 0), LastUpdatedTimestamp: at(13, 44)}
	}
	sched := func(st *protos.WorkflowScheduleStatus) *workflow.WorkflowSchedule {
		return &protos.WorkflowSchedule{Name: j.Name, Schedule: j.Schedule(), Status: st}
	}
	failed := run(workflow.StatusFailed)
	failed.FailureDetails = &protos.TaskFailureDetails{ErrorMessage: "upload failed: no route to host\nmore"}

	for name, c := range map[string]struct {
		s    *workflow.WorkflowSchedule
		err  error
		want [4]string
	}{
		"not there":        {nil, status.Error(codes.NotFound, "x"), [4]string{"-", "-", "not scheduled", ""}},
		"unreachable":      {nil, errors.New("down"), [4]string{"-", "-", "error: down", ""}},
		"never run":        {sched(&protos.WorkflowScheduleStatus{NextRunTime: at(13, 0)}), nil, [4]string{"Thu 10 Dec 13:00", "-", "-", ""}},
		"ran":              {sched(&protos.WorkflowScheduleStatus{NextRunTime: at(13, 0), LastRunTime: at(13, 0), LastRun: run(workflow.StatusCompleted)}), nil, [4]string{"Thu 10 Dec 13:00", "Thu 10 Dec 13:00", "ok 44m0s", ""}},
		"running":          {sched(&protos.WorkflowScheduleStatus{LastRunTime: at(13, 0), LastRun: run(workflow.StatusRunning)}), nil, [4]string{"-", "Thu 10 Dec 13:00", "running", ""}},
		"failed":           {sched(&protos.WorkflowScheduleStatus{LastRunTime: at(13, 0), LastRun: failed}), nil, [4]string{"-", "Thu 10 Dec 13:00", "failed 44m0s", "upload failed: no route to host"}},
		"schedule stopped": {sched(&protos.WorkflowScheduleStatus{State: workflow.WorkflowScheduleStateFailed, FailureMessage: wrapperspb.String("no such workflow")}), nil, [4]string{"-", "-", "schedule failed: no such workflow", ""}},
	} {
		next, last, state, result := scheduled(j, c.s, c.err)
		if got := [4]string{next, last, state, result}; got != c.want {
			t.Errorf("%s: got %q, want %q", name, got, c.want)
		}
	}
	// The service has not yet taken up a changed time.
	old := sched(&protos.WorkflowScheduleStatus{})
	old.Schedule = "CRON_TZ=Europe/London 0 0 12 * * *"
	if _, _, state, _ := scheduled(j, old, nil); !strings.HasPrefix(state, "still scheduled as CRON_TZ=Europe/London 0 0 12") {
		t.Errorf("a schedule behind the configuration: %q", state)
	}
	// Also when it has run: how the run went, and that it is behind.
	old.Status = &protos.WorkflowScheduleStatus{LastRun: run(workflow.StatusCompleted)}
	if _, _, state, _ := scheduled(j, old, nil); !strings.HasPrefix(state, "ok 44m0s; still scheduled as") {
		t.Errorf("a schedule behind the configuration, with a run: %q", state)
	}
	// A last run that can no longer be read is not taken for one running.
	gone := sched(&protos.WorkflowScheduleStatus{LastRun: &protos.WorkflowScheduleRun{InstanceId: "x"}})
	if _, _, state, _ := scheduled(j, gone, nil); !strings.HasPrefix(state, "unknown") {
		t.Errorf("a run with no status: %q", state)
	}
	// A workflow job's summary is its result.
	wf := job.Job{Name: "bump-go", Cron: "0 9 * * 1", Workflow: "bump", AppID: "a"}
	done := run(workflow.StatusCompleted)
	done.Output = wrapperspb.String(`{"summary":"go: 1.26.9 to 1.26.10\ndetails","notify":true}`)
	s := &protos.WorkflowSchedule{Name: wf.Name, Schedule: wf.Schedule(), Status: &protos.WorkflowScheduleStatus{LastRun: done}}
	if _, _, _, result := scheduled(wf, s, nil); result != "go: 1.26.9 to 1.26.10" {
		t.Errorf("a workflow job's result: %q", result)
	}
}

func TestLoadEnv(t *testing.T) {
	path := filepath.Join(t.TempDir(), "env")
	env := "# comment=ignored\n\nCC_A=https://x:443\n  CC_B=\"quoted=value\"\nnot a var\n"
	if err := os.WriteFile(path, []byte(env), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := loadEnv(path); err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]string{"CC_A": "https://x:443", "CC_B": "quoted=value", "# comment": ""} {
		if got := os.Getenv(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
}
