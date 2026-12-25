package deployments

import (
	"context"
	"errors"
	"time"

	"github.com/obiente/cloud/apps/shared/pkg/database"
	"github.com/obiente/cloud/apps/shared/pkg/logger"

	deploymentsv1 "github.com/obiente/cloud/apps/shared/proto/obiente/cloud/deployments/v1"

	"gorm.io/gorm"
)

const (
	// A build claims its lease before the deployment is marked as building and
	// releases it after the final status is written, so a deployment that is
	// building without a lease has lost its build: the replica running it
	// stopped or was replaced. The grace period covers the moments around a
	// build's start and end and the time a lease takes to be recognised as
	// abandoned.
	abandonedBuildGrace         = 10 * time.Minute
	abandonedBuildCheckInterval = time.Minute

	abandonedBuildMessage = "The build was interrupted before it finished, most likely because the platform restarted. Redeploy to try again."
)

// abandonedBuildWatch remembers since when each deployment has been building
// without anything building it.
type abandonedBuildWatch struct {
	since map[string]time.Time
}

// due takes the deployments that are in a building state and the subset whose
// build is still alive, and returns those that have been without a build for
// longer than the grace period.
func (w *abandonedBuildWatch) due(now time.Time, building []string, alive map[string]bool) []string {
	if w.since == nil {
		w.since = make(map[string]time.Time)
	}
	seen := make(map[string]bool, len(building))
	var due []string
	for _, id := range building {
		seen[id] = true
		if alive[id] {
			delete(w.since, id)
			continue
		}
		first, known := w.since[id]
		if !known {
			w.since[id] = now
			continue
		}
		if now.Sub(first) >= abandonedBuildGrace {
			due = append(due, id)
		}
	}
	for id := range w.since {
		if !seen[id] {
			delete(w.since, id)
		}
	}
	return due
}

// StartAbandonedBuildRecovery marks deployments as failed when they are still
// shown as building although no build is running for them any more. Without
// it such a deployment stays in its building state for good, and the dashboard
// offers neither a stop nor a redeploy for it.
func (s *Service) StartAbandonedBuildRecovery(ctx context.Context) {
	go func() {
		watch := &abandonedBuildWatch{}
		ticker := time.NewTicker(abandonedBuildCheckInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.recoverAbandonedBuilds(ctx, watch)
			}
		}
	}()
}

func buildingDeploymentStatuses() []int32 {
	return []int32{int32(deploymentsv1.DeploymentStatus_BUILDING), int32(deploymentsv1.DeploymentStatus_DEPLOYING)}
}

func (s *Service) recoverAbandonedBuilds(parent context.Context, watch *abandonedBuildWatch) {
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()

	// Pull request previews queue their builds and recover them on their own.
	var building []string
	if err := database.DB.WithContext(ctx).Model(&database.Deployment{}).
		Where("deleted_at IS NULL AND status IN ? AND environment <> ?", buildingDeploymentStatuses(), int32(deploymentsv1.Environment_PULL_REQUEST)).
		Pluck("id", &building).Error; err != nil {
		logger.Debug("[Deployments] Abandoned build check skipped: %v", err)
		return
	}
	alive := make(map[string]bool, len(building))
	if len(building) > 0 {
		var controls []database.DeploymentBuildControl
		if err := database.DB.WithContext(ctx).Where("deployment_id IN ?", building).Find(&controls).Error; err != nil {
			logger.Debug("[Deployments] Abandoned build check skipped: %v", err)
			return
		}
		now := time.Now()
		for i := range controls {
			if controls[i].BuildToken != "" && !deploymentBuildControlIsStale(&controls[i], now) {
				alive[controls[i].DeploymentID] = true
			}
		}
	}

	for _, deploymentID := range watch.due(time.Now(), building, alive) {
		failed, err := s.failAbandonedBuild(ctx, deploymentID)
		if err != nil {
			logger.Warn("[Deployments] Failed to recover the abandoned build of %s: %v", deploymentID, err)
			continue
		}
		if failed {
			logger.Warn("[Deployments] Deployment %s was still marked as building with no build running; marked it failed", deploymentID)
		}
	}
}

// failAbandonedBuild marks one deployment failed, unless a build has claimed it
// in the meantime. The check and the update run under the lock builds take to
// claim a deployment, so a build that is just starting is never overwritten.
func (s *Service) failAbandonedBuild(ctx context.Context, deploymentID string) (bool, error) {
	failed := false
	var openBuilds []database.BuildHistory
	err := withDistributedLock(ctx, "deployment-build:"+deploymentID, func() error {
		var control database.DeploymentBuildControl
		err := database.DB.WithContext(ctx).Where("deployment_id = ?", deploymentID).First(&control).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if err == nil && control.BuildToken != "" && !deploymentBuildControlIsStale(&control, time.Now()) {
			return nil
		}
		result := database.DB.WithContext(ctx).Model(&database.Deployment{}).
			Where("id = ? AND deleted_at IS NULL AND status IN ?", deploymentID, buildingDeploymentStatuses()).
			Update("status", int32(deploymentsv1.DeploymentStatus_FAILED))
		if result.Error != nil {
			return result.Error
		}
		failed = result.RowsAffected == 1
		if !failed {
			return nil
		}
		// The build records the lost build left open are picked out here, under
		// the lock: once it is released a new build can claim the deployment
		// and open a record of its own, which must not be closed.
		if err := database.DB.WithContext(ctx).Select("id", "started_at").
			Where("deployment_id = ? AND status IN ?", deploymentID, []int32{int32(deploymentsv1.BuildStatus_BUILD_PENDING), int32(deploymentsv1.BuildStatus_BUILD_BUILDING)}).
			Find(&openBuilds).Error; err != nil {
			logger.Warn("[Deployments] Failed to find the open build records of %s: %v", deploymentID, err)
		}
		return nil
	})
	if err != nil || !failed {
		return false, err
	}
	if database.RedisClient != nil {
		database.RedisClient.Delete(ctx, "deployment:"+deploymentID)
	}

	// Close those records, so the build list does not keep showing them as
	// running.
	message := abandonedBuildMessage
	for i := range openBuilds {
		buildTime := int32(time.Since(openBuilds[i].StartedAt).Seconds())
		if err := s.buildHistoryRepo.UpdateBuildStatus(ctx, openBuilds[i].ID, int32(deploymentsv1.BuildStatus_BUILD_FAILED), buildTime, &message); err != nil {
			logger.Warn("[Deployments] Failed to close build record %s of %s: %v", openBuilds[i].ID, deploymentID, err)
		}
	}
	return true, nil
}
