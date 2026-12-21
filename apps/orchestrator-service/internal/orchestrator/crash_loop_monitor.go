package orchestrator

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client"

	"github.com/obiente/cloud/apps/shared/pkg/database"
	"github.com/obiente/cloud/apps/shared/pkg/logger"
	"github.com/obiente/cloud/apps/shared/pkg/notifications"
	notificationsv1 "github.com/obiente/cloud/apps/shared/proto/obiente/cloud/notifications/v1"
)

const (
	crashLoopPollInterval = 30 * time.Second
	// Failed starts in a row before a deployment is stopped. With the restart
	// delay between attempts this is several minutes of trying.
	defaultCrashLoopThreshold = 10
	crashLoopThresholdEnv     = "DEPLOYMENT_CRASH_LOOP_THRESHOLD"
)

// swarmTaskLister is the part of the Docker client the monitor reads from.
type swarmTaskLister interface {
	ServiceList(ctx context.Context, options client.ServiceListOptions) (client.ServiceListResult, error)
	TaskList(ctx context.Context, options client.TaskListOptions) (client.TaskListResult, error)
}

// crashLoopStopper takes a crash-looping deployment out of service. It reports
// false when the deployment was left alone, for example because it was
// stopped or redeployed in the meantime.
type crashLoopStopper interface {
	StopCrashLoopingDeployment(ctx context.Context, deploymentID, swarmServiceName string) (bool, error)
}

// CrashLoopMonitor stops deployments whose containers keep dying right after
// they start. Swarm restarts such a container forever. Nobody is told, the
// deployment still reads as running, and every attempt costs the node a
// network endpoint, a filesystem snapshot and a task record.
type CrashLoopMonitor struct {
	docker  swarmTaskLister
	stopper crashLoopStopper
	tracker *crashLoopTracker
	notify  func(ctx context.Context, loop crashLoop)
	now     func() time.Time
	ctx     context.Context
	cancel  context.CancelFunc
}

// crashLoop describes one deployment that reached the threshold.
type crashLoop struct {
	DeploymentID     string
	ServiceID        string
	SwarmServiceName string
	ServiceName      string
	Failures         int
	LastErr          string
}

// crashLoopThreshold reads the configured threshold. Zero disables the monitor.
func crashLoopThreshold() int {
	raw := strings.TrimSpace(os.Getenv(crashLoopThresholdEnv))
	if raw == "" {
		return defaultCrashLoopThreshold
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < 0 {
		logger.Warn("[CrashLoopMonitor] Ignoring invalid %s=%q", crashLoopThresholdEnv, raw)
		return defaultCrashLoopThreshold
	}
	return value
}

// NewCrashLoopMonitor returns nil when the monitor is disabled.
func NewCrashLoopMonitor(docker swarmTaskLister, stopper crashLoopStopper) *CrashLoopMonitor {
	threshold := crashLoopThreshold()
	if threshold == 0 || docker == nil || stopper == nil {
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &CrashLoopMonitor{
		docker:  docker,
		stopper: stopper,
		tracker: newCrashLoopTracker(threshold),
		notify:  notifyCrashLoop,
		now:     time.Now,
		ctx:     ctx,
		cancel:  cancel,
	}
}

func (m *CrashLoopMonitor) Start() {
	go func() {
		ticker := time.NewTicker(crashLoopPollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-m.ctx.Done():
				return
			case <-ticker.C:
				m.sweep()
			}
		}
	}()
}

func (m *CrashLoopMonitor) Stop() {
	m.cancel()
}

func (m *CrashLoopMonitor) sweep() {
	ctx, cancel := context.WithTimeout(m.ctx, 5*time.Minute)
	defer cancel()

	loops, monitored, err := m.detect(ctx)
	if err != nil {
		// Workers cannot list tasks, and a manager that is briefly without
		// quorum will be asked again on the next tick.
		logger.Debug("[CrashLoopMonitor] Skipping sweep: %v", err)
		return
	}
	if crashLoopsLookLikeNodeTrouble(len(loops), monitored) {
		logger.Warn("[CrashLoopMonitor] %d of %d deployments are failing to start at once; treating it as a node problem and stopping none", len(loops), monitored)
		return
	}
	for _, loop := range loops {
		stopped, err := m.stopper.StopCrashLoopingDeployment(ctx, loop.DeploymentID, loop.SwarmServiceName)
		// Start counting afresh either way: the services are gone, or the
		// deployment was changed underneath us.
		m.tracker.reset(loop.ServiceID)
		if err != nil {
			logger.Warn("[CrashLoopMonitor] Failed to stop crash-looping deployment %s: %v", loop.DeploymentID, err)
		}
		if !stopped {
			continue
		}
		logger.Info("[CrashLoopMonitor] Stopped deployment %s after %d failed starts in a row (%s)", loop.DeploymentID, loop.Failures, loop.LastErr)
		m.notify(ctx, loop)
	}
}

// detect observes every managed deployment service and returns the
// deployments that reached the threshold, one entry per deployment.
func (m *CrashLoopMonitor) detect(ctx context.Context) ([]crashLoop, int, error) {
	services, err := m.docker.ServiceList(ctx, client.ServiceListOptions{})
	if err != nil {
		return nil, 0, fmt.Errorf("list services: %w", err)
	}
	tasks, err := m.docker.TaskList(ctx, client.TaskListOptions{})
	if err != nil {
		return nil, 0, fmt.Errorf("list tasks: %w", err)
	}

	byService := map[string][]crashLoopTask{}
	for _, task := range tasks.Items {
		byService[task.ServiceID] = append(byService[task.ServiceID], crashLoopTask{
			ID:        task.ID,
			State:     task.Status.State,
			CreatedAt: task.CreatedAt,
			StateAt:   task.Status.Timestamp,
			Err:       crashLoopTaskError(task),
		})
	}

	now := m.now()
	existing := map[string]bool{}
	deployments := map[string]bool{}
	found := map[string]crashLoop{}
	for _, service := range services.Items {
		deploymentID := service.Spec.Labels["cloud.obiente.deployment_id"]
		if service.Spec.Labels["cloud.obiente.managed"] != "true" || deploymentID == "" {
			continue
		}
		// A job is meant to run to completion, so its finished tasks are not failed starts.
		if service.Spec.Mode.ReplicatedJob != nil || service.Spec.Mode.GlobalJob != nil {
			continue
		}
		existing[service.ID] = true
		deployments[deploymentID] = true
		failures, lastErr, looping := m.tracker.observe(service.ID, byService[service.ID], now)
		if !looping {
			continue
		}
		if _, reported := found[deploymentID]; reported {
			continue
		}
		serviceName := service.Spec.Labels["cloud.obiente.service_name"]
		if serviceName == "" {
			serviceName = "default"
		}
		found[deploymentID] = crashLoop{
			DeploymentID:     deploymentID,
			ServiceID:        service.ID,
			SwarmServiceName: service.Spec.Name,
			ServiceName:      serviceName,
			Failures:         failures,
			LastErr:          lastErr,
		}
	}
	m.tracker.retain(existing)

	loops := make([]crashLoop, 0, len(found))
	for _, loop := range found {
		loops = append(loops, loop)
	}
	sort.Slice(loops, func(i, j int) bool { return loops[i].DeploymentID < loops[j].DeploymentID })
	return loops, len(deployments), nil
}

// crashLoopsLookLikeNodeTrouble guards against blaming deployments for a
// failing node. Independent deployments rarely reach the threshold in the same
// half minute; when several do, the node or the registry is the likelier cause
// and stopping customer workloads would make the outage worse.
func crashLoopsLookLikeNodeTrouble(looping, monitored int) bool {
	return looping >= 3 && looping*5 > monitored
}

func crashLoopTaskError(task swarm.Task) string {
	if err := strings.TrimSpace(task.Status.Err); err != "" {
		return err
	}
	if task.Status.State == swarm.TaskStateComplete {
		return "the container exited with status 0"
	}
	return strings.TrimSpace(task.Status.Message)
}

// notifyCrashLoop tells the organization that its deployment was stopped. The
// notifications service also emails each member according to their settings.
func notifyCrashLoop(ctx context.Context, loop crashLoop) {
	var deployment database.Deployment
	if err := database.DB.WithContext(ctx).Where("id = ?", loop.DeploymentID).First(&deployment).Error; err != nil {
		logger.Warn("[CrashLoopMonitor] Failed to load deployment %s for notification: %v", loop.DeploymentID, err)
		return
	}
	title, message := crashLoopNotice(deployment.Name, loop)
	actionURL := fmt.Sprintf("/deployments/%s?tab=logs", loop.DeploymentID)
	actionLabel := "View Logs"
	metadata := map[string]string{
		"deployment_id": loop.DeploymentID,
		"service_name":  loop.ServiceName,
		"failed_starts": strconv.Itoa(loop.Failures),
		"reason":        "crash_loop",
	}
	if loop.LastErr != "" {
		metadata["error"] = loop.LastErr
	}

	err := notifications.CreateNotificationForOrganization(
		ctx,
		deployment.OrganizationID,
		notificationsv1.NotificationType_NOTIFICATION_TYPE_DEPLOYMENT,
		notificationsv1.NotificationSeverity_NOTIFICATION_SEVERITY_HIGH,
		title,
		message,
		&actionURL,
		&actionLabel,
		metadata,
		nil,
	)
	if err == nil {
		return
	}
	// Without the notifications service there is no email, but the stop must
	// still be visible in the dashboard.
	logger.Warn("[CrashLoopMonitor] Notifications service unavailable for deployment %s, storing the notification directly: %v", loop.DeploymentID, err)
	if err := createNotificationForOrganization(
		ctx,
		deployment.OrganizationID,
		notificationsv1.NotificationType_NOTIFICATION_TYPE_DEPLOYMENT,
		notificationsv1.NotificationSeverity_NOTIFICATION_SEVERITY_HIGH,
		title,
		message,
		&actionURL,
		&actionLabel,
		metadata,
		nil,
	); err != nil {
		logger.Warn("[CrashLoopMonitor] Failed to store notification for deployment %s: %v", loop.DeploymentID, err)
	}
}

func crashLoopNotice(deploymentName string, loop crashLoop) (title, message string) {
	name := strings.TrimSpace(deploymentName)
	if name == "" {
		name = loop.DeploymentID
	}
	title = fmt.Sprintf("Deployment stopped: %s keeps crashing", name)
	message = fmt.Sprintf("Your deployment '%s' failed to start %d times in a row, so it was stopped and marked as failed.", name, loop.Failures)
	if loop.LastErr != "" {
		message += fmt.Sprintf(" Last error: %s.", strings.TrimRight(loop.LastErr, "."))
	}
	message += " Check the logs, fix the start command, image or configuration, then start the deployment again."
	return title, message
}
