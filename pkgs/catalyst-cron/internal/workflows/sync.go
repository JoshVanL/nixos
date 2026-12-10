package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/workflow"

	"github.com/joshvanl/catalyst-cron/internal/job"
)

// Each job is a workflow schedule of the runtime's own, named after the
// job, that starts Run with the job as its input. The runtime keeps the
// time, starts each run as an instance of its own, and reports how the
// last one went: none of that is this program's to do.

// ErrNoSchedules is returned by Sync when the runtime it talks to has no
// workflow schedules. Nothing was changed.
var ErrNoSchedules = errors.New("the runtime has no workflow schedules")

// Client is what Sync needs of the workflow client.
type Client interface {
	FetchWorkflowMetadata(ctx context.Context, id string, opts ...workflow.FetchWorkflowMetadataOptions) (*workflow.WorkflowMetadata, error)
	TerminateWorkflow(ctx context.Context, id string, opts ...workflow.TerminateOptions) error
	WaitForWorkflowCompletion(ctx context.Context, id string, opts ...workflow.FetchWorkflowMetadataOptions) (*workflow.WorkflowMetadata, error)
	PurgeWorkflowState(ctx context.Context, id string, opts ...workflow.PurgeOptions) error

	CreateWorkflowSchedule(ctx context.Context, name, workflow, schedule string, opts ...workflow.CreateWorkflowScheduleOptions) (*workflow.CreateWorkflowScheduleResponse, error)
	ListWorkflowSchedules(ctx context.Context, opts ...workflow.ListWorkflowSchedulesOptions) (*workflow.ListWorkflowSchedulesResponse, error)
	DeleteWorkflowSchedule(ctx context.Context, name string) (*workflow.DeleteWorkflowScheduleResponse, error)
}

// Sync makes the App ID's workflow schedules those of jobs: one per job,
// created or replaced when it differs, and none besides.
//
// legacyID gives the instance of the Schedule workflow a job had before
// schedules were the runtime's own. One still there is ended before the
// job's schedule is created, so that no job is ever run by both.
func Sync(ctx context.Context, wf Client, jobs []job.Job, legacyID func(name string) string) error {
	// Asked first: with a runtime that has no schedules, the old instances
	// must be left as they are.
	have, err := schedules(ctx, wf)
	if err != nil {
		return err
	}

	for _, j := range jobs {
		if err := endLegacy(ctx, wf, legacyID(j.Name)); err != nil {
			return fmt.Errorf("job %s: ending its old Schedule instance: %w", j.Name, err)
		}
		if s, ok := have[j.Name]; ok && same(s, j) {
			log.Printf("%s: already scheduled", j.Name)
			continue
		}
		// One run for the times missed while this machine was off, not one
		// for each of them.
		_, err := wf.CreateWorkflowSchedule(ctx, j.Name, Run, j.Schedule(),
			workflow.WithScheduleInput(j),
			workflow.WithScheduleSkipMissed(),
			workflow.WithScheduleOverwrite(),
		)
		if err != nil {
			return fmt.Errorf("job %s: %w", j.Name, err)
		}
		log.Printf("%s: scheduled %q", j.Name, j.Schedule())
	}

	// A job taken out of the configuration no longer runs.
	for name := range have {
		if slices.ContainsFunc(jobs, func(j job.Job) bool { return j.Name == name }) {
			continue
		}
		if _, err := wf.DeleteWorkflowSchedule(ctx, name); err != nil && status.Code(err) != codes.NotFound {
			return fmt.Errorf("deleting the schedule %s, which is no job's: %w", name, err)
		}
		log.Printf("%s: schedule deleted, it is no job's", name)
	}
	return nil
}

// schedules lists every workflow schedule of the App ID, by name.
func schedules(ctx context.Context, wf Client) (map[string]*workflow.WorkflowSchedule, error) {
	out := map[string]*workflow.WorkflowSchedule{}
	var opts []workflow.ListWorkflowSchedulesOptions
	for {
		page, err := wf.ListWorkflowSchedules(ctx, opts...)
		if status.Code(err) == codes.Unimplemented {
			return nil, ErrNoSchedules
		}
		if err != nil {
			return nil, fmt.Errorf("listing workflow schedules: %w", err)
		}
		for _, s := range page.GetSchedules() {
			out[s.GetName()] = s
		}
		if page.ContinuationToken == nil || page.GetContinuationToken() == "" {
			return out, nil
		}
		opts = []workflow.ListWorkflowSchedulesOptions{workflow.WithListWorkflowSchedulesContinuationToken(page.GetContinuationToken())}
	}
}

// same reports whether a schedule is the one the job asks for, and still
// starting runs.
func same(s *workflow.WorkflowSchedule, j job.Job) bool {
	var input job.Job
	if json.Unmarshal([]byte(s.GetInput().GetValue()), &input) != nil {
		return false
	}
	return s.GetWorkflowName() == Run && s.GetSchedule() == j.Schedule() && input == j && s.GetSkipMissed() &&
		s.GetStatus().GetState() == workflow.WorkflowScheduleStateActive
}

// endLegacy terminates and purges an old Schedule instance, if there is one.
func endLegacy(ctx context.Context, wf Client, id string) error {
	md, err := wf.FetchWorkflowMetadata(ctx, id)
	if errors.Is(err, api.ErrInstanceNotFound) || status.Code(err) == codes.NotFound || (err == nil && md == nil) {
		return nil
	}
	if err != nil {
		return err
	}
	// Only the Schedule instance itself: a run it started and is waiting on
	// is a workflow of its own, which finishes (and retries, and reports)
	// as it would have.
	finished := slices.Contains([]api.OrchestrationStatus{workflow.StatusCompleted, workflow.StatusFailed, workflow.StatusTerminated, workflow.StatusCanceled}, md.RuntimeStatus)
	if !finished {
		if err := wf.TerminateWorkflow(ctx, id, workflow.WithRecursiveTerminate(false)); err != nil {
			return fmt.Errorf("terminating it: %w", err)
		}
		// It ends as soon as the runtime has taken the request; a wait
		// with no end would hold every job behind this one unscheduled.
		wait, cancel := context.WithTimeout(ctx, 2*time.Minute)
		_, err := wf.WaitForWorkflowCompletion(wait, id)
		cancel()
		if err != nil {
			return fmt.Errorf("waiting for it to end: %w", err)
		}
	}
	if err := wf.PurgeWorkflowState(ctx, id, workflow.WithRecursivePurge(false)); err != nil {
		return err
	}
	log.Printf("%s: old Schedule instance ended", id)
	return nil
}
