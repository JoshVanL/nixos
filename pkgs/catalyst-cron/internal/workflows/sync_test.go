package workflows

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/workflow"

	"github.com/joshvanl/catalyst-cron/internal/job"
)

// fake is a runtime's schedules, recording what was done to them in order.
type fake struct {
	schedules map[string]*workflow.WorkflowSchedule
	did       []string
	// listErr, when set, is what listing schedules answers.
	listErr error
	// pageSize splits the listing, to follow continuation tokens.
	pageSize int
}

func (f *fake) CreateWorkflowSchedule(_ context.Context, name, wf, schedule string, opts ...workflow.CreateWorkflowScheduleOptions) (*workflow.CreateWorkflowScheduleResponse, error) {
	req := &protos.CreateWorkflowScheduleRequest{Schedule: &protos.WorkflowSchedule{Name: name, WorkflowName: wf, Schedule: schedule}}
	for _, o := range opts {
		if err := api.CreateWorkflowScheduleOptions(o)(req); err != nil {
			return nil, err
		}
	}
	if _, ok := f.schedules[name]; ok && !req.GetOverwrite() {
		return nil, status.Error(codes.AlreadyExists, name)
	}
	req.Schedule.Status = &protos.WorkflowScheduleStatus{}
	f.schedules[name] = req.GetSchedule()
	f.did = append(f.did, "create "+name+" "+schedule)
	return &workflow.CreateWorkflowScheduleResponse{}, nil
}

func (f *fake) ListWorkflowSchedules(_ context.Context, opts ...workflow.ListWorkflowSchedulesOptions) (*workflow.ListWorkflowSchedulesResponse, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	req := &protos.ListWorkflowSchedulesRequest{}
	for _, o := range opts {
		if err := api.ListWorkflowSchedulesOptions(o)(req); err != nil {
			return nil, err
		}
	}
	var names []string
	for name := range f.schedules {
		names = append(names, name)
	}
	slices.Sort(names)
	// The token is the name to carry on after.
	if after := req.GetContinuationToken(); after != "" {
		names = names[slices.Index(names, after)+1:]
	}
	res := &workflow.ListWorkflowSchedulesResponse{}
	for i, name := range names {
		if f.pageSize > 0 && i == f.pageSize {
			res.ContinuationToken = &names[i-1]
			break
		}
		res.Schedules = append(res.Schedules, f.schedules[name])
	}
	return res, nil
}

func (f *fake) DeleteWorkflowSchedule(_ context.Context, name string) (*workflow.DeleteWorkflowScheduleResponse, error) {
	delete(f.schedules, name)
	f.did = append(f.did, "delete "+name)
	return &workflow.DeleteWorkflowScheduleResponse{}, nil
}

// has is a schedule as Sync would have made it for j.
func has(j job.Job) *workflow.WorkflowSchedule {
	b, _ := json.Marshal(j)
	skip := true
	return &protos.WorkflowSchedule{Name: j.Name, WorkflowName: Run, Schedule: j.Schedule(), Input: wrapperspb.String(string(b)),
		SkipMissed: &skip, Status: &protos.WorkflowScheduleStatus{}}
}

func TestSync(t *testing.T) {
	ctx := context.Background()
	zfs := job.Job{Name: "zfs-backup", Cron: "0 13 * * 1-5", TimeZone: "Europe/London", Unit: "zfs_uploader.service"}
	wp := job.Job{Name: "wp-fetch", Cron: "0 9 * * *", TimeZone: "Europe/London", Unit: "wp-fetch.service", User: "josh"}
	bump := job.Job{Name: "bump-go", Cron: "15 11 * * 1", TimeZone: "Europe/London", Workflow: "bump", AppID: "peach-agents", Input: "go"}

	// With no schedules yet, each job gets one.
	f := &fake{schedules: map[string]*workflow.WorkflowSchedule{}}
	if err := Sync(ctx, f, []job.Job{zfs, wp, bump}); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"create zfs-backup CRON_TZ=Europe/London 0 0 13 * * 1-5",
		"create wp-fetch CRON_TZ=Europe/London 0 0 9 * * *",
		"create bump-go CRON_TZ=Europe/London 0 15 11 * * 1",
	}
	if !slices.Equal(f.did, want) {
		t.Fatalf("the first sync did:\n%s\nwant:\n%s", strings.Join(f.did, "\n"), strings.Join(want, "\n"))
	}
	// What was made runs the job: Run, with the job as its input, one run
	// for the times missed.
	s := f.schedules["bump-go"]
	var input job.Job
	if err := json.Unmarshal([]byte(s.GetInput().GetValue()), &input); err != nil || input != bump || s.GetWorkflowName() != Run || !s.GetSkipMissed() {
		t.Errorf("the schedule made for bump-go: %+v (input %+v, %v)", s, input, err)
	}

	// Again, with nothing changed: nothing is done.
	f.did = nil
	if err := Sync(ctx, f, []job.Job{zfs, wp, bump}); err != nil || len(f.did) != 0 {
		t.Fatalf("an unchanged set: %v %v", f.did, err)
	}

	// A changed time, a changed job, a job taken out, and a schedule that
	// stopped: replaced, replaced, deleted, made again. Over several pages.
	f.did, f.pageSize = nil, 2
	zfs.Cron = "30 12 * * *"
	wp.User = "root"
	f.schedules["old-job"] = has(job.Job{Name: "old-job", Cron: "0 1 * * *", Unit: "x.service"})
	f.schedules["bump-go"].Status.State = workflow.WorkflowScheduleStateFailed
	if err := Sync(ctx, f, []job.Job{zfs, wp, bump}); err != nil {
		t.Fatal(err)
	}
	slices.Sort(f.did)
	want = []string{"create bump-go CRON_TZ=Europe/London 0 15 11 * * 1", "create wp-fetch CRON_TZ=Europe/London 0 0 9 * * *", "create zfs-backup CRON_TZ=Europe/London 0 30 12 * * *", "delete old-job"}
	if !slices.Equal(f.did, want) {
		t.Fatalf("after changes:\n%s\nwant:\n%s", strings.Join(f.did, "\n"), strings.Join(want, "\n"))
	}

	// A failure to list is an error, and touches nothing.
	f.did, f.listErr = nil, status.Error(codes.Unavailable, "down")
	if err := Sync(ctx, f, []job.Job{zfs}); err == nil || len(f.did) != 0 {
		t.Fatalf("with the runtime down: %v, did %v", err, f.did)
	}
}
