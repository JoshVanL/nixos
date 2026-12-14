package workflows

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"slices"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/dapr/durabletask-go/workflow"

	"github.com/joshvanl/catalyst-cron/internal/job"
)

// Each job is a workflow schedule of the runtime's own, named after the
// job, that starts Run with the job as its input. The runtime keeps the
// time, starts each run as an instance of its own, and reports how the
// last one went: none of that is this program's to do.

// Client is what Sync needs of the workflow client.
type Client interface {
	CreateWorkflowSchedule(ctx context.Context, name, workflow, schedule string, opts ...workflow.CreateWorkflowScheduleOptions) (*workflow.CreateWorkflowScheduleResponse, error)
	ListWorkflowSchedules(ctx context.Context, opts ...workflow.ListWorkflowSchedulesOptions) (*workflow.ListWorkflowSchedulesResponse, error)
	DeleteWorkflowSchedule(ctx context.Context, name string) (*workflow.DeleteWorkflowScheduleResponse, error)
}

// Sync makes the App ID's workflow schedules those of jobs: one per job,
// created or replaced when it differs, and none besides.
func Sync(ctx context.Context, wf Client, jobs []job.Job) error {
	have, err := schedules(ctx, wf)
	if err != nil {
		return err
	}

	for _, j := range jobs {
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
