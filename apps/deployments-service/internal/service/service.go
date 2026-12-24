package deployments

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/obiente/cloud/apps/shared/pkg/auth"
	"github.com/obiente/cloud/apps/shared/pkg/database"
	"github.com/obiente/cloud/apps/shared/pkg/logger"
	"github.com/obiente/cloud/apps/shared/pkg/orchestrator"
	"github.com/obiente/cloud/apps/shared/pkg/quota"
	"github.com/obiente/cloud/apps/shared/pkg/services/common"

	deploymentsv1 "github.com/obiente/cloud/apps/shared/proto/obiente/cloud/deployments/v1"
	deploymentsv1connect "github.com/obiente/cloud/apps/shared/proto/obiente/cloud/deployments/v1/deploymentsv1connect"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type activeDeploymentBuild struct {
	token  string
	cancel context.CancelFunc
}

// stopBuildCancellationWait is how long stopping a deployment waits for its
// build to end before carrying on with the stop.
var stopBuildCancellationWait = 5 * time.Second

const (
	deploymentBuildHeartbeatInterval  = 15 * time.Second
	deploymentBuildHeartbeatTimeout   = 2 * time.Minute
	deploymentBuildLegacyOwnerTimeout = 6 * time.Hour
	deploymentBuildReleaseRetryDelay  = 250 * time.Millisecond
)

func deploymentBuildControlIsStale(control *database.DeploymentBuildControl, now time.Time) bool {
	if control == nil || control.BuildToken == "" {
		return false
	}
	if control.HeartbeatAt == nil {
		lastSeen := control.UpdatedAt
		if lastSeen.IsZero() {
			lastSeen = control.CreatedAt
		}
		// Replicas from before heartbeat support only updated this row when the
		// build began. Keep those owners for a rolling-upgrade grace period so a
		// new replica cannot steal a long-running build after two minutes.
		return !lastSeen.IsZero() && now.Sub(lastSeen) > deploymentBuildLegacyOwnerTimeout
	}
	return now.Sub(*control.HeartbeatAt) > deploymentBuildHeartbeatTimeout
}

type Service struct {
	deploymentsv1connect.UnimplementedDeploymentServiceHandler
	repo              *database.DeploymentRepository
	buildHistoryRepo  *database.BuildHistoryRepository
	runtimeLogsRepo   *database.DeploymentRuntimeLogsRepository
	permissionChecker *auth.PermissionChecker
	manager           *orchestrator.DeploymentManager
	quotaChecker      *quota.Checker
	buildRegistry     *BuildStrategyRegistry
	forwarder         *orchestrator.NodeForwarder
	backgroundCtx     context.Context
	activeBuildsMu    sync.Mutex
	activeBuilds      map[string]activeDeploymentBuild
}

func NewService(backgroundCtx context.Context, repo *database.DeploymentRepository, manager *orchestrator.DeploymentManager, qc *quota.Checker) *Service {
	forwarder := orchestrator.NewNodeForwarder()
	return &Service{
		repo:              repo,
		buildHistoryRepo:  database.NewBuildHistoryRepository(database.DB),
		runtimeLogsRepo:   database.NewDeploymentRuntimeLogsRepository(database.MetricsDB),
		permissionChecker: auth.NewPermissionChecker(),
		manager:           manager,
		quotaChecker:      qc,
		buildRegistry:     NewBuildStrategyRegistry(),
		forwarder:         forwarder,
		backgroundCtx:     backgroundCtx,
		activeBuilds:      make(map[string]activeDeploymentBuild),
	}
}

func (s *Service) registerDeploymentBuild(ctx context.Context, deploymentID string, cancel context.CancelFunc) (string, error) {
	token := uuid.NewString()
	ownerNodeID := ""
	if s.manager != nil {
		ownerNodeID = s.manager.GetNodeID()
	}
	registered := false
	err := withDistributedLock(ctx, "deployment-build:"+deploymentID, func() error {
		var deployment database.Deployment
		if err := database.DB.WithContext(ctx).Select("id").Where("id = ? AND deleted_at IS NULL", deploymentID).First(&deployment).Error; err != nil {
			return err
		}
		var existing database.DeploymentBuildControl
		err := database.DB.WithContext(ctx).Where("deployment_id = ?", deploymentID).First(&existing).Error
		now := time.Now()
		if err == nil && existing.BuildToken != "" && !deploymentBuildControlIsStale(&existing, now) {
			return nil
		}
		if err == nil && existing.CancelRequestedAt != nil {
			// A live build token must acknowledge cancellation before another
			// build starts. An idle marker older than the abort-cleanup window is
			// stale (for example after a replica crashed on an error return), and
			// the deployment existence check above proves deletion did not finish.
			if (existing.BuildToken != "" && !deploymentBuildControlIsStale(&existing, now)) || now.Sub(*existing.CancelRequestedAt) < 2*time.Minute {
				return nil
			}
		}
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		control := database.DeploymentBuildControl{DeploymentID: deploymentID, BuildToken: token, OwnerNodeID: ownerNodeID, HeartbeatAt: &now, CreatedAt: now, UpdatedAt: now}
		if err := database.DB.WithContext(ctx).Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "deployment_id"}},
			DoUpdates: clause.Assignments(map[string]interface{}{
				"build_token": token, "owner_node_id": ownerNodeID, "heartbeat_at": now, "cancel_requested_at": nil, "updated_at": now,
			}),
		}).Create(&control).Error; err != nil {
			return err
		}
		registered = true
		return nil
	})
	if err != nil || !registered {
		cancel()
		if err != nil {
			return "", err
		}
		return "", fmt.Errorf("deployment already has an active build or pending cancellation request")
	}
	s.activeBuildsMu.Lock()
	if s.activeBuilds == nil {
		s.activeBuilds = make(map[string]activeDeploymentBuild)
	}
	s.activeBuilds[deploymentID] = activeDeploymentBuild{token: token, cancel: cancel}
	s.activeBuildsMu.Unlock()
	go s.monitorDeploymentBuild(ctx, deploymentID, token, cancel)
	return token, nil
}

func (s *Service) unregisterDeploymentBuild(deploymentID, token string) bool {
	s.activeBuildsMu.Lock()
	if current, ok := s.activeBuilds[deploymentID]; ok && current.token == token {
		delete(s.activeBuilds, deploymentID)
	}
	s.activeBuildsMu.Unlock()
	if token == "" {
		return true
	}

	ctx, cancel := s.detachedContext(10 * time.Second)
	defer cancel()
	released := false
	err := withDistributedLock(ctx, "deployment-build:"+deploymentID, func() error {
		var control database.DeploymentBuildControl
		if err := database.DB.WithContext(ctx).Where("deployment_id = ? AND build_token = ?", deploymentID, token).First(&control).Error; errors.Is(err, gorm.ErrRecordNotFound) {
			released = true
			return nil
		} else if err != nil {
			return err
		}
		var result *gorm.DB
		if control.CancelRequestedAt != nil {
			result = database.DB.WithContext(ctx).Model(&control).Updates(map[string]interface{}{
				"build_token": "", "owner_node_id": "", "heartbeat_at": nil, "updated_at": time.Now(),
			})
		} else {
			result = database.DB.WithContext(ctx).Delete(&control)
		}
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return fmt.Errorf("build lease release changed %d rows", result.RowsAffected)
		}
		released = true
		return nil
	})
	if err != nil {
		logger.Debug("[Deployments] Build lease release for %s will be retried: %v", deploymentID, err)
	}
	return err == nil && released
}

func (s *Service) waitForDeploymentBuildRelease(ctx context.Context, deploymentID, token string) bool {
	for {
		if s.unregisterDeploymentBuild(deploymentID, token) {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(deploymentBuildReleaseRetryDelay):
		}
	}
}

func (s *Service) cancelDeploymentBuild(deploymentID string) error {
	return s.cancelDeploymentBuildWithin(deploymentID, 10*time.Second)
}

// cancelDeploymentBuildWithin asks the build of a deployment to stop and waits
// up to the given time for its owner to let go of it. The request stays
// recorded when the wait runs out, so the build still cannot deploy.
func (s *Service) cancelDeploymentBuildWithin(deploymentID string, wait time.Duration) error {
	ctx, cancel := s.detachedContext(wait)
	defer cancel()
	buildToken := ""
	persistErr := withDistributedLock(ctx, "deployment-build:"+deploymentID, func() error {
		now := time.Now()
		var existing database.DeploymentBuildControl
		if err := database.DB.WithContext(ctx).Where("deployment_id = ?", deploymentID).First(&existing).Error; err == nil {
			if deploymentBuildControlIsStale(&existing, now) {
				if err := database.DB.WithContext(ctx).Model(&existing).Updates(map[string]interface{}{"build_token": "", "owner_node_id": "", "heartbeat_at": nil, "updated_at": now}).Error; err != nil {
					return err
				}
			} else {
				buildToken = existing.BuildToken
			}
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		control := database.DeploymentBuildControl{DeploymentID: deploymentID, BuildToken: "", CancelRequestedAt: &now, CreatedAt: now, UpdatedAt: now}
		return database.DB.WithContext(ctx).Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "deployment_id"}},
			DoUpdates: clause.Assignments(map[string]interface{}{
				"cancel_requested_at": now, "updated_at": now,
			}),
		}).Create(&control).Error
	})
	s.activeBuildsMu.Lock()
	current := s.activeBuilds[deploymentID]
	if current.cancel != nil {
		delete(s.activeBuilds, deploymentID)
	}
	s.activeBuildsMu.Unlock()
	if current.cancel != nil {
		current.cancel()
	}
	if persistErr != nil || buildToken == "" {
		return persistErr
	}

	// Do not delete the deployment until the replica which owns the build has
	// observed the durable cancellation request and released the build token.
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		var control database.DeploymentBuildControl
		err := database.DB.WithContext(ctx).Where("deployment_id = ?", deploymentID).First(&control).Error
		if errors.Is(err, gorm.ErrRecordNotFound) || (err == nil && control.BuildToken == "") {
			return nil
		}
		if err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("timed out waiting for build owner to acknowledge cancellation: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

// stopDeploymentBuild ends the build of a deployment that is being stopped.
// A build left running would hold the deployment in its building state, keep
// a new build from starting and bring the runtime back once it finishes.
//
// The cancellation it records also keeps a new build from being accepted. The
// caller holds that gate until the stop is complete and then releases it with
// clearDeploymentBuildCancellationAfterAbort: a redeploy accepted while the
// runtime is still being removed would have its rollout stopped, or its status
// overwritten, by that stop.
//
// The build owner may need longer than this call waits to let go, for example
// while a build step is being killed. The cancellation stays recorded until it
// does, so the build cannot deploy.
func (s *Service) stopDeploymentBuild(deploymentID string) {
	if err := s.cancelDeploymentBuildWithin(deploymentID, stopBuildCancellationWait); err != nil {
		logger.Warn("[StopDeployment] Build of %s has not confirmed its cancellation yet: %v", deploymentID, err)
	}

	// The cancelled build can no longer record how it ended. Take the
	// deployment out of its building state here, so it is not left there if
	// removing the runtime fails afterwards; intent reconciliation skips
	// deployments that are building and would never finish that removal.
	ctx, cancel := s.detachedContext(10 * time.Second)
	defer cancel()
	result := database.DB.WithContext(ctx).Model(&database.Deployment{}).
		Where("id = ? AND deleted_at IS NULL AND status IN ?", deploymentID, buildingDeploymentStatuses()).
		Update("status", int32(deploymentsv1.DeploymentStatus_STOPPED))
	if result.Error != nil {
		logger.Warn("[StopDeployment] Failed to take %s out of its building state: %v", deploymentID, result.Error)
		return
	}
	if result.RowsAffected > 0 && database.RedisClient != nil {
		database.RedisClient.Delete(ctx, "deployment:"+deploymentID)
	}
}

func (s *Service) clearDeploymentBuildCancellationAfterAbort(deploymentID string) {
	clear := func(ctx context.Context) (bool, error) {
		cleared := false
		err := withDistributedLock(ctx, "deployment-build:"+deploymentID, func() error {
			var control database.DeploymentBuildControl
			err := database.DB.WithContext(ctx).Where("deployment_id = ?", deploymentID).First(&control).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				cleared = true
				return nil
			}
			if err != nil {
				return err
			}
			if control.BuildToken != "" {
				if !deploymentBuildControlIsStale(&control, time.Now()) {
					return nil
				}
				if err := database.DB.WithContext(ctx).Model(&control).Updates(map[string]interface{}{"build_token": "", "owner_node_id": "", "heartbeat_at": nil, "updated_at": time.Now()}).Error; err != nil {
					return err
				}
			}
			if err := database.DB.WithContext(ctx).Delete(&control).Error; err != nil {
				return err
			}
			cleared = true
			return nil
		})
		return cleared, err
	}

	ctx, cancel := s.detachedContext(5 * time.Second)
	cleared, err := clear(ctx)
	cancel()
	if cleared {
		return
	}
	if err != nil {
		logger.Warn("[Deployments] Failed to clear aborted deletion marker for %s: %v", deploymentID, err)
	}

	// A remote build owner can acknowledge cancellation just after the delete
	// request times out. Keep retrying in the background so that an aborted
	// deletion cannot permanently block future deploys, but never clear the
	// marker while the old build token is still active.
	go func() {
		ctx, cancel := s.detachedContext(2 * time.Minute)
		defer cancel()
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			cleared, err := clear(ctx)
			if cleared {
				return
			}
			if err != nil {
				logger.Warn("[Deployments] Failed to retry aborted deletion cleanup for %s: %v", deploymentID, err)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

func (s *Service) monitorDeploymentBuild(ctx context.Context, deploymentID, token string, cancel context.CancelFunc) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	lastHeartbeat := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			var control database.DeploymentBuildControl
			err := database.DB.WithContext(ctx).Where("deployment_id = ?", deploymentID).First(&control).Error
			if err != nil || control.BuildToken != token || control.CancelRequestedAt != nil {
				cancel()
				return
			}
			if time.Since(lastHeartbeat) >= deploymentBuildHeartbeatInterval {
				now := time.Now()
				result := database.DB.WithContext(ctx).Model(&database.DeploymentBuildControl{}).
					Where("deployment_id = ? AND build_token = ? AND cancel_requested_at IS NULL", deploymentID, token).
					Updates(map[string]interface{}{"heartbeat_at": now, "updated_at": now})
				if result.Error != nil || result.RowsAffected != 1 {
					cancel()
					return
				}
				lastHeartbeat = now
			}
			var count int64
			if err := database.DB.WithContext(ctx).Model(&database.Deployment{}).Where("id = ? AND deleted_at IS NULL", deploymentID).Count(&count).Error; err != nil || count != 1 {
				cancel()
				return
			}
		}
	}
}

func deploymentBuildIsCurrent(ctx context.Context, deploymentID, token string) bool {
	var control database.DeploymentBuildControl
	if err := database.DB.WithContext(ctx).Where("deployment_id = ?", deploymentID).First(&control).Error; err != nil {
		return false
	}
	if control.BuildToken != token || control.CancelRequestedAt != nil {
		return false
	}
	var count int64
	return database.DB.WithContext(ctx).Model(&database.Deployment{}).Where("id = ? AND deleted_at IS NULL", deploymentID).Count(&count).Error == nil && count == 1
}

func (s *Service) detachedContext(timeout time.Duration) (context.Context, context.CancelFunc) {
	baseCtx := s.backgroundCtx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	if timeout <= 0 {
		return context.WithCancel(baseCtx)
	}
	return context.WithTimeout(baseCtx, timeout)
}

// ensureAuthenticated ensures the user is authenticated for streaming RPCs.
// This is needed because unary interceptors may not run for streaming RPCs.
func (s *Service) ensureAuthenticated(ctx context.Context, req connect.AnyRequest) (context.Context, error) {
	return common.EnsureAuthenticated(ctx, req)
}

// checkDeploymentPermission is a helper to verify user permissions
// checkDeploymentPermission verifies user permissions for a deployment
// Uses the reusable CheckResourcePermissionWithError helper
func (s *Service) checkDeploymentPermission(ctx context.Context, deploymentID string, permission string) error {
	return auth.CheckResourcePermissionWithError(ctx, s.permissionChecker, "deployment", deploymentID, permission)
}

// shouldForwardToNode checks if a container location is on a different node and forwarding is possible
func (s *Service) shouldForwardToNode(location *database.DeploymentLocation) (bool, string) {
	if s.manager == nil {
		return false, ""
	}
	currentNodeID := s.manager.GetNodeID()
	if location.NodeID == currentNodeID {
		return false, ""
	}
	// Check if forwarding is possible
	if s.forwarder != nil && s.forwarder.CanForward(location.NodeID) {
		return true, location.NodeID
	}
	return false, ""
}

// Config operations (GetDeploymentEnvVars, UpdateDeploymentEnvVars, parseEnvVars, parseEnvFileToMap)
// are now in config.go
// Compose operations (GetDeploymentCompose, ValidateDeploymentCompose, UpdateDeploymentCompose)
// are now in compose.go
// Routing operations (GetDeploymentRoutings, UpdateDeploymentRoutings, GetDeploymentServiceNames)
// are now in routing.go

// createSystemContext creates a context with a system user that has admin permissions
// This is used for internal operations that need to bypass permission checks
func (s *Service) createSystemContext() context.Context {
	return auth.WithSystemUser(context.Background())
}

func getStatusName(status int32) string {
	switch deploymentsv1.DeploymentStatus(status) {
	case deploymentsv1.DeploymentStatus_CREATED:
		return "CREATED"
	case deploymentsv1.DeploymentStatus_BUILDING:
		return "BUILDING"
	case deploymentsv1.DeploymentStatus_RUNNING:
		return "RUNNING"
	case deploymentsv1.DeploymentStatus_STOPPED:
		return "STOPPED"
	case deploymentsv1.DeploymentStatus_FAILED:
		return "FAILED"
	case deploymentsv1.DeploymentStatus_DEPLOYING:
		return "DEPLOYING"
	default:
		return "UNSPECIFIED"
	}
}
