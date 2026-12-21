package deployments

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	containerpath "path"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/obiente/cloud/apps/shared/pkg/auth"
	"github.com/obiente/cloud/apps/shared/pkg/database"
	"github.com/obiente/cloud/apps/shared/pkg/orchestrator"
	"github.com/obiente/cloud/apps/shared/pkg/quota"
	"github.com/obiente/cloud/apps/shared/pkg/services/common"

	commonv1 "github.com/obiente/cloud/apps/shared/proto/obiente/cloud/common/v1"
	deploymentsv1 "github.com/obiente/cloud/apps/shared/proto/obiente/cloud/deployments/v1"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
	"gorm.io/gorm"
)

// ListDeployments lists all deployments for an organization
func (s *Service) ListDeployments(ctx context.Context, req *connect.Request[deploymentsv1.ListDeploymentsRequest]) (*connect.Response[deploymentsv1.ListDeploymentsResponse], error) {
	orgID := req.Msg.GetOrganizationId()
	if orgID == "" {
		// Resolve to a real organization the user belongs to
		if eff, ok := resolveUserDefaultOrgID(ctx); ok {
			orgID = eff
		}
	}

	// Get authenticated user from context
	userInfo, err := auth.GetUserFromContext(ctx)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnauthenticated, fmt.Errorf("user authentication required: %w", err))
	}

	// Check if user has organization-wide read permission for deployments
	if err := auth.CheckOrganizationAccess(ctx, orgID, auth.PermissionDeploymentRead); err != nil {
		return nil, err
	}
	// This allows users with custom roles (like "system admin") to see all deployments
	hasOrgWideRead := false
	permErr := s.permissionChecker.CheckScopedPermission(ctx, orgID, auth.ScopedPermission{
		Permission:   auth.PermissionDeploymentRead,
		ResourceType: "deployment",
		ResourceID:   "", // Empty resource ID means org-wide permission
	})
	if permErr == nil {
		hasOrgWideRead = true
	} else {
		if err := common.VerifyOrgAccess(ctx, orgID, userInfo); err != nil {
			return nil, err
		}
		// Log permission check failure for debugging (but don't fail the request yet)
		// User might still have permission to see their own deployments
		log.Printf("[ListDeployments] User %s does not have org-wide deployment.read permission in org %s: %v", userInfo.Id, orgID, permErr)
	}

	// Create filters with user ID
	filters := &database.DeploymentFilters{
		UserID: userInfo.Id,
		// Admin users or users with org-wide read permission can see all deployments
		IncludeAll: hasOrgWideRead,
	}

	log.Printf("[ListDeployments] User %s, Org %s, IncludeAll: %v, hasOrgWideRead: %v", userInfo.Id, orgID, filters.IncludeAll, hasOrgWideRead)

	// Add status filter if provided
	if status := req.Msg.Status; status != nil {
		statusVal := int32(*status)
		filters.Status = &statusVal
	}

	// Get deployments filtered by organization and user ID
	dbDeployments, err := s.repo.GetAll(ctx, orgID, filters)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to list deployments: %w", err))
	}

	log.Printf("[ListDeployments] Found %d deployments for user %s in org %s (IncludeAll: %v)", len(dbDeployments), userInfo.Id, orgID, filters.IncludeAll)

	buildTimeIDs := make([]string, 0, len(dbDeployments))
	composeDeploymentIDs := make([]string, 0, len(dbDeployments))
	for _, dbDep := range dbDeployments {
		if dbDep.BuildTime == 0 {
			buildTimeIDs = append(buildTimeIDs, dbDep.ID)
		}
		if dbDep.BuildStrategy == int32(deploymentsv1.BuildStrategy_PLAIN_COMPOSE) ||
			dbDep.BuildStrategy == int32(deploymentsv1.BuildStrategy_COMPOSE_REPO) {
			composeDeploymentIDs = append(composeDeploymentIDs, dbDep.ID)
		}
	}

	latestBuilds := map[string]*database.BuildHistory{}
	if len(buildTimeIDs) > 0 {
		if builds, err := s.buildHistoryRepo.GetLatestSuccessfulBuilds(ctx, buildTimeIDs); err == nil {
			latestBuilds = builds
		} else {
			log.Printf("[ListDeployments] Failed to batch load latest builds: %v", err)
		}
	}

	containerStatuses := map[string]deploymentContainerStatus{}
	if len(composeDeploymentIDs) > 0 {
		if statuses, err := s.getDeploymentContainerStatuses(ctx, composeDeploymentIDs); err == nil {
			containerStatuses = statuses
		} else {
			log.Printf("[ListDeployments] Failed to batch load container statuses: %v", err)
		}
	}

	// Preview deployments are materialized as ordinary deployment records, but
	// they are children of a source deployment. Load that relationship in one
	// query so the dashboard can present them under their parent instead of as
	// unrelated top-level deployments.
	previewDeploymentIDs := make([]string, 0)
	for _, dbDep := range dbDeployments {
		if dbDep.Environment == int32(deploymentsv1.Environment_PULL_REQUEST) {
			previewDeploymentIDs = append(previewDeploymentIDs, dbDep.ID)
		}
	}
	previewLinks := make(map[string]database.PullRequestDeployment, len(previewDeploymentIDs))
	if len(previewDeploymentIDs) > 0 {
		var records []database.PullRequestDeployment
		if err := database.DB.WithContext(ctx).Where("preview_deployment_id IN ?", previewDeploymentIDs).Find(&records).Error; err != nil {
			log.Printf("[ListDeployments] Failed to batch load preview parent links: %v", err)
		} else {
			for _, record := range records {
				if record.PreviewDeploymentID != nil {
					previewLinks[*record.PreviewDeploymentID] = record
				}
			}
		}
	}

	// Convert DB models to proto models and enrich with actual container status
	items := make([]*deploymentsv1.Deployment, 0, len(dbDeployments))
	for _, dbDep := range dbDeployments {
		deployment := dbDeploymentToProto(dbDep)
		if preview, ok := previewLinks[dbDep.ID]; ok {
			deployment.ParentDeploymentId = proto.String(preview.SourceDeploymentID)
			deployment.PullRequestRepository = proto.String(preview.Repository)
			deployment.PullRequestNumber = proto.Int64(preview.PullRequestNumber)
			deployment.PullRequestStatus = proto.Int32(preview.Status)
		}

		if deployment.BuildTime == 0 {
			if latestBuild := latestBuilds[dbDep.ID]; latestBuild != nil && latestBuild.BuildTime > 0 {
				deployment.BuildTime = latestBuild.BuildTime
			}
		}

		if status, ok := containerStatuses[dbDep.ID]; ok {
			deployment.ContainersRunning = proto.Int32(status.running)
			deployment.ContainersTotal = proto.Int32(status.total)
		}

		items = append(items, deployment)
	}

	// Get total count with same filters
	total, err := s.repo.Count(ctx, orgID, filters)
	if err != nil {
		total = int64(len(dbDeployments))
	}

	// Create response with pagination
	res := connect.NewResponse(&deploymentsv1.ListDeploymentsResponse{
		Deployments: items,
		Pagination: &commonv1.Pagination{
			Page:       1,
			PerPage:    int32(len(items)),
			Total:      int32(total),
			TotalPages: 1,
		},
	})
	return res, nil
}

func validateUserManagedEnvironment(environment deploymentsv1.Environment) error {
	switch environment {
	case deploymentsv1.Environment_PRODUCTION, deploymentsv1.Environment_STAGING, deploymentsv1.Environment_DEVELOPMENT:
		return nil
	case deploymentsv1.Environment_PULL_REQUEST:
		return errors.New("pull request preview environments are managed automatically")
	default:
		return fmt.Errorf("invalid deployment environment %d", environment)
	}
}

// CreateDeployment creates a new deployment
func (s *Service) CreateDeployment(ctx context.Context, req *connect.Request[deploymentsv1.CreateDeploymentRequest]) (*connect.Response[deploymentsv1.CreateDeploymentResponse], error) {
	orgID := req.Msg.GetOrganizationId()
	if orgID == "" {
		if eff, ok := resolveUserDefaultOrgID(ctx); ok {
			orgID = eff
		}
	}
	userInfo, err := auth.GetUserFromContext(ctx)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnauthenticated, fmt.Errorf("user authentication required: %w", err))
	}

	// Permission: org-level
	if err := s.permissionChecker.CheckScopedPermission(ctx, orgID, auth.ScopedPermission{Permission: auth.PermissionDeploymentCreate}); err != nil {
		return nil, connect.NewError(connect.CodePermissionDenied, err)
	}

	// Check quota: verify organization hasn't exceeded max deployments limit
	// This checks if creating a new deployment (1 replica) would exceed the limit
	if err := s.quotaChecker.CanAllocate(ctx, orgID, quota.RequestedResources{
		Replicas:    1, // Creating a new deployment counts as 1 replica
		MemoryBytes: 0, // Memory/CPU will be checked when deployment is actually started
		CPUshares:   0,
	}); err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("quota check failed: %w", err))
	}

	id := fmt.Sprintf("deploy-%s", uuid.NewString())

	// Get environment from request, default to PRODUCTION
	environment := req.Msg.GetEnvironment()
	if environment == deploymentsv1.Environment_ENVIRONMENT_UNSPECIFIED {
		environment = deploymentsv1.Environment_PRODUCTION
	}
	if err := validateUserManagedEnvironment(environment); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	// Get groups from request (optional)
	groups := req.Msg.GetGroups()

	// Create deployment with minimal configuration
	// Type and build strategy will be auto-detected when repository is configured
	healthcheckTypeUnspecified := deploymentsv1.HealthCheckType_HEALTHCHECK_TYPE_UNSPECIFIED
	autoDeploy := true
	deployment := &deploymentsv1.Deployment{
		Id:              id,
		Name:            req.Msg.GetName(),
		Domain:          database.DefaultMyObienteCloudDomain(id),
		CustomDomains:   []string{},
		Type:            deploymentsv1.DeploymentType_DEPLOYMENT_TYPE_UNSPECIFIED, // Will be auto-detected
		BuildStrategy:   deploymentsv1.BuildStrategy_BUILD_STRATEGY_UNSPECIFIED,   // Will be auto-detected
		Status:          deploymentsv1.DeploymentStatus_STOPPED,                   // Start as STOPPED
		HealthStatus:    "pending",
		Environment:     environment,
		Groups:          groups,                      // Set groups from request
		Branch:          "main",                      // Default branch
		HealthcheckType: &healthcheckTypeUnspecified, // Default to auto-detection
		AutoDeploy:      &autoDeploy,
		LastDeployedAt:  timestamppb.Now(),
		BandwidthUsage:  0,
		StorageUsage:    0,
		BuildTime:       0,
		Size:            "--",
		CreatedAt:       timestamppb.Now(),
		EnvVars:         map[string]string{},
	}

	dbDeployment := protoToDBDeployment(deployment, orgID, userInfo.Id)
	if err := s.repo.Create(ctx, dbDeployment); err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to create deployment: %w", err))
	}

	// Fetch the latest deployment from database to ensure all fields are included in response
	updatedDeployment, err := s.repo.GetByID(ctx, id)
	if err != nil {
		log.Printf("[CreateDeployment] Warning: Failed to fetch updated deployment: %v", err)
		// Fallback to the deployment object we created
	} else {
		deployment = dbDeploymentToProto(updatedDeployment)
	}

	res := connect.NewResponse(&deploymentsv1.CreateDeploymentResponse{Deployment: deployment})
	return res, nil
}

// GetDeployment retrieves a deployment by ID
func (s *Service) GetDeployment(ctx context.Context, req *connect.Request[deploymentsv1.GetDeploymentRequest]) (*connect.Response[deploymentsv1.GetDeploymentResponse], error) {
	// Check if user has view permission for this deployment
	deploymentID := req.Msg.GetDeploymentId()
	if err := s.checkDeploymentPermission(ctx, deploymentID, "read"); err != nil {
		return nil, err
	}

	// Get deployment by ID
	dbDeployment, err := s.repo.GetByID(ctx, deploymentID)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("deployment %s not found", deploymentID))
	}
	// Convert to proto and enrich with actual container status
	deployment := dbDeploymentToProto(dbDeployment)

	// If deployment's build time is 0, get it from the latest successful build
	if deployment.BuildTime == 0 {
		latestBuild, err := s.buildHistoryRepo.GetLatestSuccessfulBuild(ctx, deploymentID)
		if err == nil && latestBuild != nil && latestBuild.BuildTime > 0 {
			deployment.BuildTime = latestBuild.BuildTime
		}
	}

	// Get actual container status from Docker (not DB)
	// Only for compose deployments (when BuildStrategy is PLAIN_COMPOSE or COMPOSE_REPO)
	if dbDeployment.BuildStrategy == int32(deploymentsv1.BuildStrategy_PLAIN_COMPOSE) ||
		dbDeployment.BuildStrategy == int32(deploymentsv1.BuildStrategy_COMPOSE_REPO) {
		running, total, err := s.getDeploymentContainerStatus(ctx, deploymentID)
		if err == nil {
			deployment.ContainersRunning = proto.Int32(running)
			deployment.ContainersTotal = proto.Int32(total)

			// Sync deployment status with actual container status
			// IMPORTANT: Don't sync status if deployment is currently BUILDING or DEPLOYING
			// During builds, containers might not exist yet or be in transitional states
			currentStatus := deploymentsv1.DeploymentStatus(dbDeployment.Status)
			isBuildingOrDeploying := currentStatus == deploymentsv1.DeploymentStatus_BUILDING ||
				currentStatus == deploymentsv1.DeploymentStatus_DEPLOYING

			if !isBuildingOrDeploying {
				// If deployment has containers but none are running, it should be STOPPED
				// If some containers are running, it should be RUNNING
				if total > 0 {
					if running == 0 {
						// Surface live status in the response without mutating state during reads.
						// A deployment that was stopped because it failed keeps saying so.
						if currentStatus != deploymentsv1.DeploymentStatus_FAILED {
							deployment.Status = deploymentsv1.DeploymentStatus_STOPPED
						}
					} else if running > 0 && dbDeployment.Status == int32(deploymentsv1.DeploymentStatus_STOPPED) {
						// Surface live status in the response without mutating state during reads.
						deployment.Status = deploymentsv1.DeploymentStatus_RUNNING
					}
				}
			}
		}

		// Get health status from Docker containers
		healthStatus, err := s.getDeploymentHealthStatus(ctx, deploymentID)
		if err == nil && healthStatus != "" {
			deployment.HealthStatus = healthStatus
		}
	} else {
		// For image-based deployments, also check health status
		healthStatus, err := s.getDeploymentHealthStatus(ctx, deploymentID)
		if err == nil && healthStatus != "" {
			deployment.HealthStatus = healthStatus
		}
	}

	res := connect.NewResponse(&deploymentsv1.GetDeploymentResponse{Deployment: deployment})
	return res, nil
}

// UpdateDeployment updates a deployment's configuration
func (s *Service) UpdateDeployment(ctx context.Context, req *connect.Request[deploymentsv1.UpdateDeploymentRequest]) (*connect.Response[deploymentsv1.UpdateDeploymentResponse], error) {
	ctx = orchestrator.WithTargetNode(ctx, req.Header().Get(orchestrator.ForwardTargetNodeHeader))
	// Check if user has edit permission for this deployment
	deploymentID := req.Msg.GetDeploymentId()
	if err := s.checkDeploymentPermission(ctx, deploymentID, "edit"); err != nil {
		return nil, err
	}

	targetNodeID, err := s.deploymentDeletionForwardTarget(ctx, deploymentID)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	if targetNodeID != "" {
		reqBody, _ := json.Marshal(req.Msg)
		headers := map[string]string{
			"Authorization":                      req.Header().Get("Authorization"),
			orchestrator.ForwardTargetNodeHeader: targetNodeID,
		}
		bodyBytes, err := s.forwardUnaryRequest(ctx, reqBody, targetNodeID, "/obiente.cloud.deployments.v1.DeploymentService/UpdateDeployment", headers, &deploymentsv1.UpdateDeploymentResponse{})
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to forward request: %w", err))
		}

		var response deploymentsv1.UpdateDeploymentResponse
		if err := json.Unmarshal(bodyBytes, &response); err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to decode response: %w", err))
		}
		return connect.NewResponse(&response), nil
	}

	// Get deployment by ID
	dbDeployment, err := s.repo.GetByID(ctx, deploymentID)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("deployment %s not found", deploymentID))
	}
	originalRepository := normalizeGitHubRepoFullName(stringValue(dbDeployment.RepositoryURL))
	originalIntegrationID := stringValue(dbDeployment.GitHubIntegrationID)

	// Update deployment fields (only update if provided)
	if req.Msg.Name != nil {
		dbDeployment.Name = req.Msg.GetName()
	}
	if req.Msg.RepositoryUrl != nil {
		repoURL := req.Msg.GetRepositoryUrl()
		if repoURL != "" {
			dbDeployment.RepositoryURL = &repoURL
		} else {
			dbDeployment.RepositoryURL = nil
		}
	}
	if req.Msg.GithubIntegrationId != nil {
		integrationID := strings.TrimSpace(req.Msg.GetGithubIntegrationId())
		if integrationID != "" {
			dbDeployment.GitHubIntegrationID = &integrationID
		} else {
			dbDeployment.GitHubIntegrationID = nil
		}
	}
	if req.Msg.AutoDeploy != nil {
		autoDeploy := req.Msg.GetAutoDeploy()
		dbDeployment.AutoDeploy = &autoDeploy
	}
	if req.Msg.Branch != nil {
		branch := req.Msg.GetBranch()
		dbDeployment.Branch = branch
	}
	if req.Msg.BuildCommand != nil {
		build := req.Msg.GetBuildCommand()
		if build != "" {
			dbDeployment.BuildCommand = &build
		} else {
			dbDeployment.BuildCommand = nil
		}
	}
	if req.Msg.InstallCommand != nil {
		install := req.Msg.GetInstallCommand()
		if install != "" {
			dbDeployment.InstallCommand = &install
		} else {
			dbDeployment.InstallCommand = nil
		}
	}
	if req.Msg.StartCommand != nil {
		start := req.Msg.GetStartCommand()
		if start != "" {
			dbDeployment.StartCommand = &start
		} else {
			dbDeployment.StartCommand = nil
		}
	}
	if req.Msg.DockerfilePath != nil {
		dockerfilePath := req.Msg.GetDockerfilePath()
		if dockerfilePath != "" {
			dbDeployment.DockerfilePath = &dockerfilePath
		} else {
			dbDeployment.DockerfilePath = nil
		}
	}
	if req.Msg.ComposeFilePath != nil {
		composeFilePath := req.Msg.GetComposeFilePath()
		if composeFilePath != "" {
			dbDeployment.ComposeFilePath = &composeFilePath
		} else {
			dbDeployment.ComposeFilePath = nil
		}
	}
	if req.Msg.BuildPath != nil {
		buildPath := req.Msg.GetBuildPath()
		if buildPath != "" {
			dbDeployment.BuildPath = &buildPath
		} else {
			dbDeployment.BuildPath = nil
		}
	}
	if req.Msg.BuildOutputPath != nil {
		buildOutputPath := req.Msg.GetBuildOutputPath()
		if buildOutputPath != "" {
			dbDeployment.BuildOutputPath = &buildOutputPath
		} else {
			dbDeployment.BuildOutputPath = nil
		}
	}
	if req.Msg.UseNginx != nil {
		useNginx := req.Msg.GetUseNginx()
		dbDeployment.UseNginx = &useNginx
	}
	if req.Msg.NginxConfig != nil {
		nginxConfig := req.Msg.GetNginxConfig()
		if nginxConfig != "" {
			dbDeployment.NginxConfig = &nginxConfig
		} else {
			dbDeployment.NginxConfig = nil
		}
	}

	// Health check configuration
	if req.Msg.HealthcheckType != nil {
		hcType := int32(req.Msg.GetHealthcheckType())
		dbDeployment.HealthcheckType = &hcType
	}
	if req.Msg.HealthcheckPort != nil {
		hcPort := req.Msg.GetHealthcheckPort()
		if hcPort > 0 {
			dbDeployment.HealthcheckPort = &hcPort
		} else {
			dbDeployment.HealthcheckPort = nil
		}
	}
	if req.Msg.HealthcheckPath != nil {
		hcPath, ok := cleanHealthcheckPath(req.Msg.GetHealthcheckPath())
		if !ok {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid healthcheck path %q: use an absolute path with only letters, numbers, slash, dot, dash, underscore, tilde, or percent", req.Msg.GetHealthcheckPath()))
		}
		if hcPath != "" {
			dbDeployment.HealthcheckPath = &hcPath
		} else {
			dbDeployment.HealthcheckPath = nil
		}
	}
	if req.Msg.HealthcheckExpectedStatus != nil {
		hcStatus := req.Msg.GetHealthcheckExpectedStatus()
		if hcStatus > 0 {
			dbDeployment.HealthcheckExpectedStatus = &hcStatus
		} else {
			dbDeployment.HealthcheckExpectedStatus = nil
		}
	}
	if req.Msg.HealthcheckCustomCommand != nil {
		hcCmd := req.Msg.GetHealthcheckCustomCommand()
		if hcCmd != "" {
			// Sanitize custom healthcheck command to prevent injection
			sanitized := sanitizeHealthcheckCommand(hcCmd)
			if sanitized != "" {
				dbDeployment.HealthcheckCustomCommand = &sanitized
			} else {
				dbDeployment.HealthcheckCustomCommand = nil
			}
		} else {
			dbDeployment.HealthcheckCustomCommand = nil
		}
	}
	if req.Msg.BuildArgs != nil {
		buildArgs, err := sanitizeBuildArgs(req.Msg.GetBuildArgs())
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		data, _ := json.Marshal(buildArgs)
		dbDeployment.BuildArgs = string(data)
	}
	if req.Msg.DockerfileVolumes != nil {
		volumes, err := sanitizeDockerfileVolumes(req.Msg.GetDockerfileVolumes())
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		data, _ := json.Marshal(volumes)
		dbDeployment.DockerfileVolumes = string(data)
	}
	if req.Msg.DockerfileBuildOptions != nil {
		buildOptions, err := sanitizeProtoDockerfileBuildOptions(req.Msg.GetDockerfileBuildOptions())
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		data, _ := json.Marshal(buildOptions)
		dbDeployment.DockerfileBuildOptions = string(data)
	}

	if req.Msg.Port != nil {
		port := req.Msg.GetPort()
		dbDeployment.Port = &port
	}
	if req.Msg.BuildStrategy != nil {
		buildStrategy := int32(req.Msg.GetBuildStrategy())
		dbDeployment.BuildStrategy = buildStrategy
	}
	if req.Msg.Environment != nil {
		environment := req.Msg.GetEnvironment()
		if dbDeployment.Environment == int32(deploymentsv1.Environment_PULL_REQUEST) {
			if environment != deploymentsv1.Environment_PULL_REQUEST {
				return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("pull request preview environments are managed automatically"))
			}
		} else if err := validateUserManagedEnvironment(environment); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		dbDeployment.Environment = int32(environment)
	}

	// Per-deployment resource limits (overrides)
	// Stored in DB as cpu_shares + memory_bytes for Docker.
	// Clearing semantics: if client sends 0, clear the override (set NULL) to fall back to defaults.
	// Cap values to organization plan limits before storing.
	if req.Msg.CpuLimit != nil || req.Msg.MemoryLimit != nil {
		// Get organization plan limits
		maxMemoryBytes, maxCPUCores, planErr := quota.GetEffectiveLimits(dbDeployment.OrganizationID)
		if planErr != nil {
			return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("organization resource limits unavailable: %w", planErr))
		}

		if req.Msg.CpuLimit != nil {
			cpuLimit := req.Msg.GetCpuLimit()
			if cpuLimit <= 0 {
				dbDeployment.CPUShares = nil
			} else {
				// Cap to plan limit if set
				if planErr == nil && maxCPUCores > 0 && cpuLimit > float64(maxCPUCores) {
					cpuLimit = float64(maxCPUCores)
					log.Printf("[UpdateDeployment] Capping CPU limit for deployment %s from %.2f to plan limit %d cores", deploymentID, req.Msg.GetCpuLimit(), maxCPUCores)
				}
				shares := int64(math.Round(cpuLimit * 1024.0))
				if shares < 1 {
					shares = 1
				}
				dbDeployment.CPUShares = &shares
			}
		}
		if req.Msg.MemoryLimit != nil {
			memMB := req.Msg.GetMemoryLimit()
			if memMB <= 0 {
				dbDeployment.MemoryBytes = nil
			} else {
				bytes := memMB * 1024 * 1024
				// Cap to plan limit if set
				if planErr == nil && maxMemoryBytes > 0 && bytes > maxMemoryBytes {
					bytes = maxMemoryBytes
					log.Printf("[UpdateDeployment] Capping memory limit for deployment %s from %d MB to plan limit %d bytes (%d MB)",
						deploymentID, memMB, maxMemoryBytes, maxMemoryBytes/(1024*1024))
				}
				dbDeployment.MemoryBytes = &bytes
			}
		}
	}
	// Handle groups (repeated string -> JSON array)
	if len(req.Msg.GetGroups()) > 0 {
		groupsJSON, err := json.Marshal(req.Msg.GetGroups())
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to marshal groups: %w", err))
		}
		dbDeployment.Groups = string(groupsJSON)
	} else if req.Msg.Groups != nil {
		// Empty array was explicitly set
		dbDeployment.Groups = "[]"
	}
	// Get deployment before making changes (to preserve original domain for validation)
	originalDomain := dbDeployment.Domain

	// Handle custom_domains before domain validation so the new primary domain can
	// be checked against the updated set. Repeated protobuf fields have no presence
	// information, so ordinary partial updates must never infer that an omitted
	// empty slice means "remove every domain". A non-empty list remains backward
	// compatible with older clients; removing the final domain requires the
	// explicit replacement marker.
	customDomains := req.Msg.GetCustomDomains()
	if req.Msg.GetReplaceCustomDomains() || len(customDomains) > 0 {
		if len(customDomains) == 0 {
			dbDeployment.CustomDomains = "[]"
		} else {
			// Preserve existing tokens for domains that already have them
			// Get current deployment state to preserve existing tokens
			var currentCustomDomains []string
			if dbDeployment.CustomDomains != "" {
				if err := json.Unmarshal([]byte(dbDeployment.CustomDomains), &currentCustomDomains); err != nil {
					currentCustomDomains = []string{}
				}
			}

			// Map to preserve tokens: domain -> token entry
			tokenMap := make(map[string]string)
			for _, entry := range currentCustomDomains {
				parts := strings.Split(entry, ":")
				if len(parts) >= 3 && parts[1] == "token" {
					domainName := parts[0] // Extract domain from entry
					tokenMap[strings.ToLower(domainName)] = entry
				}
			}

			// Process new domains and preserve existing tokens
			processedDomains := []string{}
			for _, domain := range customDomains {
				parts := strings.Split(domain, ":")
				domainName := parts[0] // Extract domain from entry
				domainLower := strings.ToLower(domainName)

				// If this domain already has a token, preserve it
				if tokenEntry, exists := tokenMap[domainLower]; exists {
					processedDomains = append(processedDomains, tokenEntry)
					delete(tokenMap, domainLower) // Remove from map so we don't add it twice
				} else {
					// New domain or plain entry - add as-is (token will be created on first verification request)
					processedDomains = append(processedDomains, domain)
				}
			}

			// Deduplicate domains (case-insensitive) before validating
			customDomains = DeduplicateCustomDomains(processedDomains)

			// Validate custom domains before saving (check conflicts and verify ownership)
			if err := s.ValidateCustomDomains(ctx, deploymentID, customDomains); err != nil {
				return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("custom domain validation failed: %w", err))
			}

			customDomainsJSON, err := json.Marshal(customDomains)
			if err != nil {
				return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to marshal custom domains: %w", err))
			}
			dbDeployment.CustomDomains = string(customDomainsJSON)
		}
	}

	// Validate domain AFTER custom domains are updated (so we can check against newly verified custom domains)
	// Note: Users can only set the domain to the original default domain or a verified custom domain
	if req.Msg.Domain != nil {
		newDomain := req.Msg.GetDomain()
		// Validate that the domain is either the original default domain or a verified custom domain
		if newDomain != "" {
			// Get available domains (will include newly updated custom domains)
			availableDomains := s.getAvailableDomainsForDeployment(dbDeployment)
			// Also include the original default domain in case it's being changed
			domainAllowed := false
			if newDomain == originalDomain {
				domainAllowed = true
			} else {
				for _, allowedDomain := range availableDomains {
					if allowedDomain == newDomain {
						domainAllowed = true
						break
					}
				}
			}

			if !domainAllowed {
				return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("domain %s is not available for this deployment. You can only use the default domain (%s) or verified custom domains", newDomain, originalDomain))
			}
		}
		dbDeployment.Domain = newDomain
	}

	// NOTE: Do NOT update status fields on config save
	// Status changes should only happen via explicit deploy/start/stop actions
	// This allows users to save settings without triggering a build
	if dbDeployment.GitHubIntegrationID != nil {
		if err := s.ensureGitHubWebhookForDeployment(ctx, dbDeployment); err != nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("failed to configure GitHub auto-deploy webhook: %w", err))
		}
	}

	nextRepository := normalizeGitHubRepoFullName(stringValue(dbDeployment.RepositoryURL))
	nextIntegrationID := stringValue(dbDeployment.GitHubIntegrationID)
	sourceChanged := originalRepository != nextRepository || originalIntegrationID != nextIntegrationID
	persistDeployment := func() error {
		if sourceChanged {
			if err := s.retirePullRequestDeploymentsForRepositoryChange(ctx, deploymentID, originalRepository); err != nil {
				return fmt.Errorf("retire pull request previews for the previous repository: %w", err)
			}
		}
		if err := s.repo.Update(ctx, dbDeployment); err != nil {
			return fmt.Errorf("update deployment: %w", err)
		}
		if sourceChanged {
			if err := database.DB.WithContext(ctx).Model(&database.PullRequestDeploymentConfig{}).
				Where("deployment_id = ? AND enabled = ?", deploymentID, true).
				Updates(map[string]interface{}{"open_pull_requests_synced_at": nil, "updated_at": time.Now()}).Error; err != nil {
				return fmt.Errorf("schedule existing pull requests for discovery: %w", err)
			}
		}
		return nil
	}
	if sourceChanged {
		err = withDistributedLock(ctx, "pull-request-source:"+deploymentID, persistDeployment)
	} else {
		err = persistDeployment()
	}
	if err != nil {
		code := connect.CodeInternal
		if sourceChanged {
			code = connect.CodeUnavailable
		}
		return nil, connect.NewError(code, fmt.Errorf("failed to persist deployment changes: %w", err))
	}

	// Return updated deployment
	protoDeployment := dbDeploymentToProto(dbDeployment)
	res := connect.NewResponse(&deploymentsv1.UpdateDeploymentResponse{Deployment: protoDeployment})
	return res, nil
}

func (s *Service) retirePullRequestDeploymentsForRepositoryChange(ctx context.Context, sourceDeploymentID, previousRepository string) error {
	if previousRepository == "" {
		return nil
	}
	var records []database.PullRequestDeployment
	if err := database.DB.WithContext(ctx).
		Where("source_deployment_id = ? AND repository = ? AND closed_at IS NULL", sourceDeploymentID, previousRepository).
		Order("id ASC").
		Find(&records).Error; err != nil {
		return err
	}
	for i := range records {
		record := records[i]
		lockKey := fmt.Sprintf("pull-request:%s:%s:%d", sourceDeploymentID, record.Repository, record.PullRequestNumber)
		if err := withDistributedLock(ctx, lockKey, func() error {
			if err := database.DB.WithContext(ctx).Where("id = ? AND closed_at IS NULL", record.ID).First(&record).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return nil
				}
				return err
			}
			return s.cleanupPullRequestDeployment(ctx, &record, "The source repository connected to this deployment changed.")
		}); err != nil {
			return fmt.Errorf("retire %s#%d: %w", record.Repository, record.PullRequestNumber, err)
		}
		s.reportPullRequestDeployment(record.ID)
	}
	return nil
}

func sanitizeBuildArgs(args map[string]string) (map[string]string, error) {
	sanitized := make(map[string]string)
	for key, value := range args {
		key = strings.TrimSpace(key)
		if !isSafeBuildArgName(key) {
			return nil, fmt.Errorf("invalid build arg name %q: use letters, numbers, and underscores, and start with a letter or underscore", key)
		}
		if strings.ContainsAny(value, "\x00\r\n") {
			return nil, fmt.Errorf("invalid value for build arg %q: values cannot contain null bytes or newlines", key)
		}
		sanitized[key] = value
	}
	return sanitized, nil
}

func isSafeBuildArgName(name string) bool {
	if name == "" {
		return false
	}
	for i, r := range name {
		if r == '_' || (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (i > 0 && r >= '0' && r <= '9') {
			continue
		}
		return false
	}
	return true
}

func sanitizeProtoDockerfileBuildOptions(options *deploymentsv1.DockerfileBuildOptions) (DockerfileBuildOptions, error) {
	if options == nil {
		return DockerfileBuildOptions{}, nil
	}
	return sanitizeDockerfileBuildOptions(DockerfileBuildOptions{
		Target:   options.GetTarget(),
		Platform: options.GetPlatform(),
		NoCache:  options.GetNoCache(),
		Pull:     options.GetPull(),
		Labels:   options.GetLabels(),
	})
}

func sanitizeDockerfileBuildOptions(options DockerfileBuildOptions) (DockerfileBuildOptions, error) {
	sanitized := DockerfileBuildOptions{
		Target:   strings.TrimSpace(options.Target),
		Platform: strings.TrimSpace(options.Platform),
		NoCache:  options.NoCache,
		Pull:     options.Pull,
		Labels:   make(map[string]string),
	}
	if sanitized.Target != "" && !isSafeDockerfileBuildTarget(sanitized.Target) {
		return DockerfileBuildOptions{}, fmt.Errorf("invalid Dockerfile target %q: use letters, numbers, dots, dashes, and underscores", sanitized.Target)
	}
	if sanitized.Platform != "" && !isSafeDockerPlatform(sanitized.Platform) {
		return DockerfileBuildOptions{}, fmt.Errorf("invalid Docker platform %q: use values like linux/amd64 or linux/arm64/v8", sanitized.Platform)
	}
	for key, value := range options.Labels {
		key = strings.TrimSpace(key)
		if !isSafeDockerLabelName(key) {
			return DockerfileBuildOptions{}, fmt.Errorf("invalid Docker image label %q", key)
		}
		if strings.ContainsAny(value, "\x00\r\n") {
			return DockerfileBuildOptions{}, fmt.Errorf("invalid value for Docker image label %q: values cannot contain null bytes or newlines", key)
		}
		sanitized.Labels[key] = value
	}
	return sanitized, nil
}

func isSafeDockerfileBuildTarget(target string) bool {
	if target == "" || len(target) > 128 || strings.HasPrefix(target, "-") || strings.HasPrefix(target, ".") {
		return false
	}
	for _, r := range target {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			continue
		}
		return false
	}
	return true
}

func isSafeDockerPlatform(platform string) bool {
	if platform == "" || len(platform) > 64 || strings.HasPrefix(platform, "/") || strings.Contains(platform, "//") {
		return false
	}
	for _, r := range platform {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' || r == '/' {
			continue
		}
		return false
	}
	return true
}

func isSafeDockerLabelName(name string) bool {
	if name == "" || len(name) > 128 || strings.HasPrefix(name, "-") || strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".") {
		return false
	}
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' || r == '/' {
			continue
		}
		return false
	}
	return true
}

func sanitizeDockerfileVolumes(volumes []*deploymentsv1.DockerfileVolume) ([]map[string]interface{}, error) {
	sanitized := make([]map[string]interface{}, 0, len(volumes))
	seenMounts := make(map[string]struct{})
	for _, volume := range volumes {
		if volume == nil {
			continue
		}
		name := strings.TrimSpace(volume.GetName())
		mountPath, ok := cleanDockerfileMountPath(volume.GetMountPath())
		if !isSafeDockerfileVolumeName(name) {
			return nil, fmt.Errorf("invalid volume name %q: use letters, numbers, dots, dashes, or underscores", name)
		}
		if !ok {
			return nil, fmt.Errorf("invalid mount path %q: use an absolute container path outside /proc, /sys, /dev, and the Docker socket", volume.GetMountPath())
		}
		if _, exists := seenMounts[mountPath]; exists {
			return nil, fmt.Errorf("duplicate mount path %q", mountPath)
		}
		seenMounts[mountPath] = struct{}{}
		sanitized = append(sanitized, map[string]interface{}{
			"name":       name,
			"mount_path": mountPath,
			"read_only":  volume.GetReadOnly(),
		})
	}
	return sanitized, nil
}

func isSafeDockerfileVolumeName(name string) bool {
	if name == "" || len(name) > 64 || name == "." || name == ".." {
		return false
	}
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			continue
		}
		return false
	}
	return true
}

func isSafeContainerMountPath(path string) bool {
	_, ok := cleanDockerfileMountPath(path)
	return ok
}

func cleanDockerfileMountPath(mountPath string) (string, bool) {
	mountPath = strings.TrimSpace(mountPath)
	if mountPath == "" || !strings.HasPrefix(mountPath, "/") || strings.Contains(mountPath, "\x00") || strings.Contains(mountPath, ":") {
		return "", false
	}
	cleaned := containerpath.Clean(mountPath)
	if cleaned == "/" || cleaned == "." ||
		cleaned == "/proc" || strings.HasPrefix(cleaned, "/proc/") ||
		cleaned == "/sys" || strings.HasPrefix(cleaned, "/sys/") ||
		cleaned == "/dev" || strings.HasPrefix(cleaned, "/dev/") ||
		cleaned == "/var/run/docker.sock" || cleaned == "/run/docker.sock" {
		return "", false
	}
	if strings.Contains(cleaned, "\x00") || strings.Contains(cleaned, ":") {
		return "", false
	}
	return cleaned, true
}

func cleanHealthcheckPath(rawPath string) (string, bool) {
	rawPath = strings.TrimSpace(rawPath)
	if rawPath == "" {
		return "", true
	}
	if len(rawPath) > 2048 || !strings.HasPrefix(rawPath, "/") || strings.Contains(rawPath, "\x00") {
		return "", false
	}
	for _, r := range rawPath {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			r == '/' || r == '.' || r == '-' || r == '_' || r == '~' || r == '%' {
			continue
		}
		return "", false
	}
	return rawPath, true
}

// DeleteDeployment deletes a deployment
func (s *Service) DeleteDeployment(ctx context.Context, req *connect.Request[deploymentsv1.DeleteDeploymentRequest]) (*connect.Response[deploymentsv1.DeleteDeploymentResponse], error) {
	ctx = orchestrator.WithTargetNode(ctx, req.Header().Get(orchestrator.ForwardTargetNodeHeader))
	// Check if user has delete permission for this deployment
	deploymentID := req.Msg.GetDeploymentId()
	if err := s.checkDeploymentPermission(ctx, deploymentID, "delete"); err != nil {
		return nil, err
	}
	if err := s.repo.SetDesiredState(ctx, deploymentID, "stopped"); err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	targetNodeID, err := s.deploymentDeletionForwardTarget(ctx, deploymentID)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	if targetNodeID != "" {
		reqBody, _ := json.Marshal(req.Msg)
		headers, err := deleteDeploymentForwardHeaders(ctx, req, targetNodeID)
		if err != nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, err)
		}
		bodyBytes, err := s.forwardUnaryRequest(ctx, reqBody, targetNodeID, "/obiente.cloud.deployments.v1.DeploymentService/DeleteDeployment", headers, &deploymentsv1.DeleteDeploymentResponse{})
		if err != nil {
			return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("failed to forward deployment deletion: %w", err))
		}
		var response deploymentsv1.DeleteDeploymentResponse
		if err := json.Unmarshal(bodyBytes, &response); err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to decode deletion response: %w", err))
		}
		return connect.NewResponse(&response), nil
	}
	deleted := false
	defer func() {
		if !deleted {
			s.clearDeploymentBuildCancellationAfterAbort(deploymentID)
		}
	}()
	if err := s.cancelDeploymentBuild(deploymentID); err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to coordinate build cancellation: %w", err))
	}

	// Get deployment before deleting to check if it's compose-based
	dbDep, err := s.repo.GetByID(ctx, deploymentID)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("deployment %s not found", deploymentID))
	}
	if err := s.cleanupPullRequestDeploymentsForSource(ctx, deploymentID); err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to remove pull request previews: %w", err))
	}

	// Do not remove the database row until the orchestrator confirms that the
	// runtime is gone. Preview cleanup relies on an error here to retain its
	// retryable parent record instead of orphaning publicly reachable code.
	if s.manager != nil {
		if dbDep.ComposeYaml != "" || dbDep.BuildStrategy == int32(deploymentsv1.BuildStrategy_COMPOSE_REPO) || dbDep.BuildStrategy == int32(deploymentsv1.BuildStrategy_PLAIN_COMPOSE) {
			if err := s.manager.RemoveComposeDeployment(ctx, deploymentID); err != nil {
				return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("failed to remove compose runtime: %w", err))
			}
		} else if err := s.manager.DeleteDeployment(ctx, deploymentID); err != nil {
			return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("failed to remove deployment runtime: %w", err))
		}
		if deploymentIsPullRequestPreview(dbDep) {
			if err := s.manager.RemovePreviewIngressNetwork(ctx, deploymentID); err != nil {
				return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("failed to remove preview ingress network: %w", err))
			}
		}
	}

	// Delete all build logs and build history for this deployment
	// Get all build IDs for this deployment before deleting
	buildIDs, deletedCount, err := s.buildHistoryRepo.DeleteBuildsByDeployment(ctx, deploymentID)
	if err != nil {
		log.Printf("[DeleteDeployment] Failed to get builds for deployment %s: %v", deploymentID, err)
		// Continue with deletion even if we can't get builds
	} else if deletedCount > 0 {
		// Delete build logs from TimescaleDB for each build
		buildLogsRepo := database.NewBuildLogsRepository(database.MetricsDB)
		for _, buildID := range buildIDs {
			if err := buildLogsRepo.DeleteBuildLogs(ctx, buildID); err != nil {
				log.Printf("[DeleteDeployment] Failed to delete logs for build %s: %v", buildID, err)
				// Continue deleting other build logs
			}
		}
		log.Printf("[DeleteDeployment] Deleted %d builds and their logs for deployment %s", deletedCount, deploymentID)
	}

	if err := s.repo.Delete(ctx, deploymentID); err != nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("deployment %s not found", deploymentID))
	}
	deleted = true
	_ = database.DB.WithContext(ctx).Where("deployment_id = ?", deploymentID).Delete(&database.DeploymentBuildControl{}).Error

	res := connect.NewResponse(&deploymentsv1.DeleteDeploymentResponse{Success: true})
	return res, nil
}

func (s *Service) deploymentDeletionForwardTarget(ctx context.Context, deploymentID string) (string, error) {
	volumeNodeID, err := database.GetDeploymentVolumeNode(ctx, deploymentID)
	if err != nil {
		return "", fmt.Errorf("failed to resolve deployment volume owner: %w", err)
	}
	if volumeNodeID != "" {
		if s.manager == nil {
			return "", fmt.Errorf("deployment volumes are owned by node %s, but the local orchestrator is unavailable", volumeNodeID)
		}
		if volumeNodeID == s.manager.GetNodeID() {
			return "", nil
		}
		if s.forwarder == nil || !s.forwarder.CanForward(volumeNodeID) {
			return "", fmt.Errorf("deployment volumes are owned by node %s, but deletion cannot be forwarded", volumeNodeID)
		}
		return volumeNodeID, nil
	}

	var location database.DeploymentLocation
	if err := database.DB.WithContext(ctx).
		Where("deployment_id = ?", deploymentID).
		Order("updated_at DESC").
		First(&location).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", nil
		}
		return "", fmt.Errorf("failed to locate deployment runtime: %w", err)
	}
	if s.manager == nil {
		return "", fmt.Errorf("deployment runtime is tracked on node %s, but the local orchestrator is unavailable", location.NodeID)
	}
	if location.NodeID == s.manager.GetNodeID() {
		return "", nil
	}
	if s.forwarder == nil || !s.forwarder.CanForward(location.NodeID) {
		return "", fmt.Errorf("deployment runtime is owned by node %s, but deletion cannot be forwarded", location.NodeID)
	}
	return location.NodeID, nil
}

// resolveUserDefaultOrgID returns a membership org id for the authenticated user, if any
func resolveUserDefaultOrgID(ctx context.Context) (string, bool) {
	userInfo, err := auth.GetUserFromContext(ctx)
	if err != nil || userInfo == nil {
		return "", false
	}
	// Pick any organization the user belongs to (first by created_at desc)
	type row struct{ OrganizationID string }
	var r row
	if err := database.DB.Raw(`
        SELECT m.organization_id
        FROM organization_members m
        JOIN organizations o ON o.id = m.organization_id
        WHERE m.user_id = ?
        ORDER BY o.created_at DESC
        LIMIT 1
    `, userInfo.Id).Scan(&r).Error; err != nil {
		return "", false
	}
	if r.OrganizationID == "" {
		// No membership found; ensure a personal org exists, then retry lookup
		if id, ok := ensurePersonalOrgForUser(ctx, userInfo.Id); ok {
			return id, true
		}
		return "", false
	}
	return r.OrganizationID, true
}

// ensurePersonalOrgForUser creates a personal org and membership if user has none
func ensurePersonalOrgForUser(ctx context.Context, userID string) (string, bool) {
	// Double-check if any membership exists
	var cnt int64
	if err := database.DB.Model(&database.OrganizationMember{}).Where("user_id = ?", userID).Count(&cnt).Error; err != nil {
		return "", false
	}
	if cnt > 0 {
		// Race: someone created in between; fetch latest
		type row struct{ OrganizationID string }
		var r row
		_ = database.DB.Raw(`
            SELECT m.organization_id FROM organization_members m
            JOIN organizations o ON o.id = m.organization_id
            WHERE m.user_id = ? ORDER BY o.created_at DESC LIMIT 1
        `, userID).Scan(&r).Error
		if r.OrganizationID != "" {
			return r.OrganizationID, true
		}
		return "", false
	}
	now := time.Now()
	orgID := fmt.Sprintf("org-%s", uuid.NewString())
	org := &database.Organization{ID: orgID, Name: "Personal", Slug: "personal-" + userID, Plan: "personal", Status: "active", CreatedAt: now}
	if err := database.DB.Create(org).Error; err != nil {
		return "", false
	}
	mem := &database.OrganizationMember{ID: fmt.Sprintf("mem-%s", uuid.NewString()), OrganizationID: orgID, UserID: userID, Role: "owner", Status: "active", JoinedAt: now}
	if err := database.DB.Create(mem).Error; err != nil {
		return "", false
	}
	return orgID, true
}
