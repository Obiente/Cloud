package orchestrator

import (
	"context"

	"github.com/obiente/cloud/apps/shared/pkg/database"
	"github.com/obiente/cloud/apps/shared/pkg/logger"
	deploymentsv1 "github.com/obiente/cloud/apps/shared/proto/obiente/cloud/deployments/v1"
)

// StopCrashLoopingDeployment takes a deployment that keeps failing to start
// out of service: it records that the deployment should stay stopped, marks it
// failed and removes its runtime. It reports false, without touching anything,
// when the deployment is no longer meant to be running or is being deployed,
// so a stop or redeploy that raced with the detection wins.
//
// swarmServiceName names the failing service, whose last logs are saved first
// because they disappear with the service.
func (dm *DeploymentManager) StopCrashLoopingDeployment(ctx context.Context, deploymentID, swarmServiceName string) (bool, error) {
	stopped := false
	err := withDeploymentRuntimeLock(ctx, deploymentID, func(locked context.Context) error {
		var dep database.Deployment
		if err := database.DB.WithContext(locked).Where("id = ? AND deleted_at IS NULL", deploymentID).First(&dep).Error; err != nil {
			return err
		}
		if !crashLoopStopAllowed(dep.DesiredState, dep.Status) {
			return nil
		}
		if swarmServiceName != "" {
			dm.collectSwarmRolloutDiagnostics(locked, deploymentID, swarmServiceName)
		}

		// Claim the transition. Several orchestrator replicas watch the same
		// services, and only the one whose update lands may stop and notify.
		claim := database.DB.WithContext(locked).Model(&database.Deployment{}).
			Where("id = ? AND deleted_at IS NULL AND desired_state = ? AND status = ?", deploymentID, "running", dep.Status).
			Updates(map[string]interface{}{
				"desired_state": "stopped",
				"status":        int32(deploymentsv1.DeploymentStatus_FAILED),
			})
		if claim.Error != nil {
			return claim.Error
		}
		if claim.RowsAffected == 0 {
			return nil
		}
		if database.RedisClient != nil {
			database.RedisClient.Delete(locked, "deployment:"+deploymentID)
		}
		stopped = true
		logger.Info("[DeploymentManager] Stopping deployment %s: it keeps failing to start", deploymentID)

		// If this fails the stopped intent is already recorded, and intent
		// reconciliation finishes the removal.
		if dep.ComposeYaml != "" {
			return dm.StopComposeDeployment(locked, deploymentID)
		}
		return dm.StopDeployment(locked, deploymentID)
	})
	return stopped, err
}

// crashLoopStopAllowed reports whether a deployment in this state may be
// stopped for crash-looping. Only a deployment that is meant to be running and
// is not in the middle of a build or rollout qualifies: a rollout has its own
// failure handling and rollback.
func crashLoopStopAllowed(desiredState string, status int32) bool {
	if desiredState != "running" {
		return false
	}
	switch deploymentsv1.DeploymentStatus(status) {
	case deploymentsv1.DeploymentStatus_BUILDING, deploymentsv1.DeploymentStatus_DEPLOYING:
		return false
	}
	return true
}
