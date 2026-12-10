package workflows

import (
	"context"
	"encoding/json"
	"errors"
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

// fake is a runtime's schedules and workflow instances, recording what was
// done to them in order.
type fake struct {
	schedules map[string]*workflow.WorkflowSchedule
	instances map[string]bool
	did       []string
	// listErr, when set, is what listing schedules answers; terminateErr
	// what terminating an instance does.
	listErr, terminateErr error
	// finished are instances that have already ended.
	finished map[string]bool
	// pageSize splits the listing, to follow continuation tokens.
	pageSize int
}

func (f *fake) FetchWorkflowMetadata(_ context.Context, id string, _ ...workflow.FetchWorkflowMetadataOptions) (*workflow.WorkflowMetadata, error) {
	if !f.instances[id] {
		return nil, api.ErrInstanceNotFound
	}
	md := &workflow.WorkflowMetadata{InstanceId: id, RuntimeStatus: workflow.StatusRunning}
	if f.finished[id] {
		md.RuntimeStatus = workflow.StatusTerminated
	}
	return md, nil
}

func (f *fake) TerminateWorkflow(_ context.Context, id string, opts ...workflow.TerminateOptions) error {
	if f.terminateErr != nil {
		return f.terminateErr
	}
	req := &protos.TerminateRequest{Recursive: true} // the client's default
	for _, o := range opts {
		if err := api.TerminateOptions(o)(req); err != nil {
			return err
		}
	}
	if req.GetRecursive() {
		f.did = append(f.did, "terminate, with the runs it started, "+id)
		return nil
	}
	f.did = append(f.did, "terminate "+id)
	return nil
}

func (f *fake) WaitForWorkflowCompletion(_ context.Context, id string, _ ...workflow.FetchWorkflowMetadataOptions) (*workflow.WorkflowMetadata, error) {
	return &workflow.WorkflowMetadata{InstanceId: id}, nil
}

func (f *fake) PurgeWorkflowState(_ context.Context, id string, _ ...workflow.PurgeOptions) error {
	f.did = append(f.did, "purge "+id)
	delete(f.instances, id)
	return nil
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
	legacy := func(name string) string { return "peach-" + name }
	zfs := job.Job{Name: "zfs-backup", Cron: "0 13 * * 1-5", TimeZone: "Europe/London", Unit: "zfs_uploader.service"}
	wp := job.Job{Name: "wp-fetch", Cron: "0 9 * * *", TimeZone: "Europe/London", Unit: "wp-fetch.service", User: "josh"}
	bump := job.Job{Name: "bump-go", Cron: "15 11 * * 1", TimeZone: "Europe/London", Workflow: "bump", AppID: "peach-agents", Input: "go"}

	// The move: each job has an old Schedule instance and no schedule. The
	// instance is ended before the schedule is made, job by job, and
	// another program's instance is left alone.
	f := &fake{schedules: map[string]*workflow.WorkflowSchedule{}, instances: map[string]bool{"peach-zfs-backup": true, "peach-wp-fetch": true, "someone-elses": true}}
	if err := Sync(ctx, f, []job.Job{zfs, wp, bump}, legacy); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"terminate peach-zfs-backup", "purge peach-zfs-backup", "create zfs-backup CRON_TZ=Europe/London 0 0 13 * * 1-5",
		"terminate peach-wp-fetch", "purge peach-wp-fetch", "create wp-fetch CRON_TZ=Europe/London 0 0 9 * * *",
		"create bump-go CRON_TZ=Europe/London 0 15 11 * * 1",
	}
	if !slices.Equal(f.did, want) {
		t.Fatalf("the move did:\n%s\nwant:\n%s", strings.Join(f.did, "\n"), strings.Join(want, "\n"))
	}
	if !f.instances["someone-elses"] {
		t.Error("an instance that is no job's was ended")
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
	if err := Sync(ctx, f, []job.Job{zfs, wp, bump}, legacy); err != nil || len(f.did) != 0 {
		t.Fatalf("an unchanged set: %v %v", f.did, err)
	}

	// A changed time, a changed job, a job taken out, and a schedule that
	// stopped: replaced, replaced, deleted, made again. Over several pages.
	f.did, f.pageSize = nil, 2
	zfs.Cron = "30 12 * * *"
	wp.User = "root"
	f.schedules["old-job"] = has(job.Job{Name: "old-job", Cron: "0 1 * * *", Unit: "x.service"})
	f.schedules["bump-go"].Status.State = workflow.WorkflowScheduleStateFailed
	if err := Sync(ctx, f, []job.Job{zfs, wp, bump}, legacy); err != nil {
		t.Fatal(err)
	}
	slices.Sort(f.did)
	want = []string{"create bump-go CRON_TZ=Europe/London 0 15 11 * * 1", "create wp-fetch CRON_TZ=Europe/London 0 0 9 * * *", "create zfs-backup CRON_TZ=Europe/London 0 30 12 * * *", "delete old-job"}
	if !slices.Equal(f.did, want) {
		t.Fatalf("after changes:\n%s\nwant:\n%s", strings.Join(f.did, "\n"), strings.Join(want, "\n"))
	}

	// An old instance that cannot be terminated stops the move there, with
	// its job left on it: never a schedule beside a live instance, and
	// never a wait with no end. One that has already ended is only purged.
	f = &fake{schedules: map[string]*workflow.WorkflowSchedule{}, instances: map[string]bool{"peach-zfs-backup": true}, terminateErr: status.Error(codes.Unavailable, "down")}
	if err := Sync(ctx, f, []job.Job{zfs}, legacy); err == nil || len(f.schedules) != 0 {
		t.Fatalf("with an instance that cannot be ended: %v, schedules %v", err, f.schedules)
	}
	f = &fake{schedules: map[string]*workflow.WorkflowSchedule{}, instances: map[string]bool{"peach-zfs-backup": true}, finished: map[string]bool{"peach-zfs-backup": true},
		terminateErr: status.Error(codes.FailedPrecondition, "already ended")}
	if err := Sync(ctx, f, []job.Job{zfs}, legacy); err != nil || !slices.Equal(f.did, []string{"purge peach-zfs-backup", "create zfs-backup CRON_TZ=Europe/London 0 30 12 * * *"}) {
		t.Fatalf("with an instance already ended: %v, did %v", err, f.did)
	}

	// A runtime with no workflow schedules: said, with nothing touched, so
	// that the old instances go on running the jobs.
	f = &fake{schedules: map[string]*workflow.WorkflowSchedule{}, instances: map[string]bool{"peach-zfs-backup": true}, listErr: status.Error(codes.Unimplemented, "unknown method")}
	if err := Sync(ctx, f, []job.Job{zfs}, legacy); !errors.Is(err, ErrNoSchedules) || len(f.did) != 0 || !f.instances["peach-zfs-backup"] {
		t.Fatalf("with no schedules in the runtime: %v, did %v", err, f.did)
	}
	// Any other failure to list is an error, and also touches nothing.
	f.listErr = status.Error(codes.Unavailable, "down")
	if err := Sync(ctx, f, []job.Job{zfs}, legacy); err == nil || errors.Is(err, ErrNoSchedules) || len(f.did) != 0 {
		t.Fatalf("with the runtime down: %v, did %v", err, f.did)
	}
}
