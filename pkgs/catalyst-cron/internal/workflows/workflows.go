// Package workflows holds the workflow that runs a job, and keeps the
// workflow schedules that start it.
//
// Run is registered under a canonical name with one implementation per
// version. New runs use the latest version, and each instance replays with
// the version recorded in its history. To change its behaviour, add a new
// version (e.g. RunV3) marked latest, and keep the old ones registered until
// no instance still uses them.
//
// Activities carry their version in their name (e.g. RunUnitV1), as the SDK
// does not version them. To change an activity's input, output or behaviour,
// register it under a new name, call that from a new workflow version, and
// keep the old name registered alongside the workflow versions that call it.
package workflows

import (
	"github.com/dapr/durabletask-go/workflow"
)

const (
	// Run is the canonical workflow name, which schedules start.
	Run = "Run"

	// Activity names, versioned.
	RunUnitV1 = "RunUnitV1"
	NotifyV1  = "NotifyV1"
)

// Register adds every workflow version and activity to r. Notify sends
// desktop notifications to notifyUser.
func Register(r *workflow.Registry, notifyUser string) error {
	if err := r.AddVersionedWorkflowN(Run, "RunV2", true, RunV2); err != nil {
		return err
	}
	for name, a := range map[string]workflow.Activity{
		RunUnitV1: RunUnit,
		NotifyV1:  Notify(notifyUser),
	} {
		if err := r.AddActivityN(name, a); err != nil {
			return err
		}
	}
	return nil
}
