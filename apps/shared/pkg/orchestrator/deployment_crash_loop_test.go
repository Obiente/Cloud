package orchestrator

import (
	"testing"

	deploymentsv1 "github.com/obiente/cloud/apps/shared/proto/obiente/cloud/deployments/v1"
)

func TestCrashLoopStopOnlyAppliesToDeploymentsMeantToRun(t *testing.T) {
	for _, tc := range []struct {
		desired string
		status  deploymentsv1.DeploymentStatus
		want    bool
	}{
		{"running", deploymentsv1.DeploymentStatus_RUNNING, true},
		{"running", deploymentsv1.DeploymentStatus_FAILED, true},
		// A rollout handles its own failures and may roll back.
		{"running", deploymentsv1.DeploymentStatus_DEPLOYING, false},
		{"running", deploymentsv1.DeploymentStatus_BUILDING, false},
		// The owner already stopped it.
		{"stopped", deploymentsv1.DeploymentStatus_RUNNING, false},
		{"", deploymentsv1.DeploymentStatus_RUNNING, false},
	} {
		if got := crashLoopStopAllowed(tc.desired, int32(tc.status)); got != tc.want {
			t.Fatalf("desired=%q status=%s: got %v", tc.desired, tc.status, got)
		}
	}
}
