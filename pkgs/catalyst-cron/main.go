// catalyst-cron runs systemd units, or workflows of other Catalyst App IDs, on
// a cron schedule, in place of systemd timers. Each job is a workflow
// schedule on Diagrid Catalyst, which keeps the time; this program keeps the
// schedules those of its configuration, and is the worker that runs them.
//
// To see how the jobs stand, or to run one now, use the diagrid CLI:
// `diagrid workflow schedule list` and `diagrid workflow schedule trigger`.
package main

import (
	"os"
	"os/signal"
	"syscall"

	"github.com/dapr/durabletask-go/workflow"
	"github.com/dapr/go-sdk/client"
	"github.com/spf13/cobra"

	"github.com/joshvanl/catalyst-cron/internal/job"
	"github.com/joshvanl/catalyst-cron/internal/workflows"
)

func main() {
	var config, notifyUser string
	root := &cobra.Command{
		Use:          "catalyst-cron",
		Short:        "Run systemd units on a cron schedule using workflow schedules on Diagrid Catalyst",
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			jobs, err := job.Load(config)
			if err != nil {
				return err
			}

			ctx, cancel := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer cancel()

			wf, err := client.NewWorkflowClient()
			if err != nil {
				return err
			}

			r := workflow.NewRegistry()
			if err := workflows.Register(r, notifyUser); err != nil {
				return err
			}
			if err := wf.StartWorker(ctx, r); err != nil {
				return err
			}
			if err := workflows.Sync(ctx, wf, jobs); err != nil {
				return err
			}
			<-ctx.Done()
			return nil
		},
	}
	root.Flags().StringVar(&config, "config", "/etc/catalyst-cron/jobs.json", "path to JSON list of jobs")
	root.Flags().StringVar(&notifyUser, "notify-user", "", "user to show failures and results to as desktop notifications")
	if err := root.Execute(); err != nil {
		os.Exit(1)
	}
}
