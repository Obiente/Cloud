package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/obiente/cloud/apps/shared/pkg/logger"
)

const (
	// swarmRolloutStartFailureLimit is how many times a container may stop
	// right after starting before the rollout is given up. Deployments restart
	// after any exit, so Swarm itself never reports such a service as failed.
	swarmRolloutStartFailureLimit = 3

	// defaultSwarmRolloutTimeout bounds a rollout that neither starts nor
	// fails, such as a task that stays pending because no node can take it.
	defaultSwarmRolloutTimeout = 15 * time.Minute

	swarmRolloutTimeoutEnv = "DEPLOYMENT_ROLLOUT_TIMEOUT"
)

// swarmRolloutTimeout returns how long a rollout may take to reach its running
// state. Zero means no limit.
func swarmRolloutTimeout() time.Duration {
	value := strings.TrimSpace(os.Getenv(swarmRolloutTimeoutEnv))
	if value == "" {
		return defaultSwarmRolloutTimeout
	}
	timeout, err := time.ParseDuration(value)
	if err != nil || timeout < 0 {
		logger.Warn("[DeploymentManager] Ignoring %s=%q: expected a duration such as 15m, or 0 for no limit", swarmRolloutTimeoutEnv, value)
		return defaultSwarmRolloutTimeout
	}
	return timeout
}

// endedSwarmTaskIDs returns the tasks in `docker service ps` output (ID,
// current state, desired state and error, tab separated) that stopped on their
// own: they failed, were rejected or exited. Tasks Swarm shut down itself, as
// it does with the old revision during an update, are not included.
func endedSwarmTaskIDs(output string) []string {
	var ended []string
	for _, line := range strings.Split(output, "\n") {
		parts := strings.SplitN(strings.TrimSpace(line), "\t", 4)
		if len(parts) < 3 {
			continue
		}
		id := strings.TrimSpace(parts[0])
		state := strings.ToLower(strings.TrimSpace(parts[1]))
		taskErr := ""
		if len(parts) == 4 {
			taskErr = strings.TrimSpace(parts[3])
		}
		if id == "" || strings.HasPrefix(state, "shutdown") {
			continue
		}
		if strings.HasPrefix(state, "failed") || strings.HasPrefix(state, "rejected") || strings.HasPrefix(state, "complete") || taskErr != "" {
			ended = append(ended, id)
		}
	}
	return ended
}

func inspectEndedSwarmTasks(ctx context.Context, swarmServiceName string) ([]string, error) {
	cmd := exec.CommandContext(ctx, "docker", "service", "ps", swarmServiceName, "--no-trunc", "--format", "{{.ID}}\t{{.CurrentState}}\t{{.DesiredState}}\t{{.Error}}")
	output, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("inspect service tasks: %w (%s)", err, strings.TrimSpace(string(output)))
	}
	return endedSwarmTaskIDs(string(output)), nil
}

// swarmStartFailureWatch counts the tasks of one service that stop while a
// rollout is being watched. Tasks that had already stopped when the watch
// began belong to an earlier revision and are not counted.
type swarmStartFailureWatch struct {
	earlier map[string]struct{}
	stopped map[string]struct{}
}

func newSwarmStartFailureWatch(alreadyEnded []string) *swarmStartFailureWatch {
	watch := &swarmStartFailureWatch{earlier: make(map[string]struct{}, len(alreadyEnded)), stopped: make(map[string]struct{})}
	for _, id := range alreadyEnded {
		watch.earlier[id] = struct{}{}
	}
	return watch
}

// observe records the tasks that have stopped by now and returns how many
// stopped since the watch began.
func (w *swarmStartFailureWatch) observe(ended []string) int {
	for _, id := range ended {
		if _, earlier := w.earlier[id]; !earlier {
			w.stopped[id] = struct{}{}
		}
	}
	return len(w.stopped)
}

// swarmRolloutWatch bounds how long the rollout of one service is waited for.
type swarmRolloutWatch struct {
	serviceName string
	started     time.Time
	timeout     time.Duration
	stops       *swarmStartFailureWatch
}

// newSwarmRolloutWatch starts a watch. alreadyEnded names the tasks of an
// earlier revision that had stopped before this rollout; a service that was
// just created has none.
func newSwarmRolloutWatch(serviceName string, alreadyEnded []string) *swarmRolloutWatch {
	return &swarmRolloutWatch{
		serviceName: serviceName,
		started:     time.Now(),
		timeout:     swarmRolloutTimeout(),
		stops:       newSwarmStartFailureWatch(alreadyEnded),
	}
}

// watchSwarmRollout starts a watch on a service that may have run before: the
// tasks that have stopped so far are left out of the count.
func watchSwarmRollout(ctx context.Context, serviceName string) (*swarmRolloutWatch, error) {
	alreadyEnded, err := inspectEndedSwarmTasks(ctx, serviceName)
	if err != nil {
		return nil, err
	}
	return newSwarmRolloutWatch(serviceName, alreadyEnded), nil
}

// giveUp reports whether a rollout that has not reached its running state
// should no longer be waited for, as the state and message of the failure. An
// empty state means keep waiting. countStops is false while stopped tasks say
// nothing about the rollout, as for a job, whose tasks are meant to end.
func (w *swarmRolloutWatch) giveUp(ctx context.Context, countStops bool) (state, message string, err error) {
	if w.timeout > 0 && time.Since(w.started) >= w.timeout {
		return "timeout", fmt.Sprintf("the service was still not running %s after the rollout began", w.timeout), nil
	}
	if !countStops {
		return "", "", nil
	}
	ended, err := inspectEndedSwarmTasks(ctx, w.serviceName)
	if err != nil {
		return "", "", err
	}
	if stops := w.stops.observe(ended); stops >= swarmRolloutStartFailureLimit {
		return "failed", fmt.Sprintf("the container stopped %d times shortly after starting and never stayed up", stops), nil
	}
	return "", "", nil
}

// bound limits ctx to the time the rollout has left, for a step that could
// otherwise outlast it.
func (w *swarmRolloutWatch) bound(ctx context.Context) (context.Context, context.CancelFunc) {
	if w == nil || w.timeout <= 0 {
		return context.WithCancel(ctx)
	}
	return context.WithDeadline(ctx, w.started.Add(w.timeout))
}

// ranOut reports whether a step run under bound was cut short because the
// rollout ran out of time, and not because the caller stopped waiting.
func (w *swarmRolloutWatch) ranOut(ctx, bounded context.Context) bool {
	return ctx.Err() == nil && errors.Is(bounded.Err(), context.DeadlineExceeded)
}

// swarmRolloutGivenUp returns the error that ends the wait for a rollout, or
// nil to keep waiting.
func (dm *DeploymentManager) swarmRolloutGivenUp(ctx context.Context, deploymentID string, watch *swarmRolloutWatch, countStops bool) error {
	state, message, err := watch.giveUp(ctx, countStops)
	if err != nil || state == "" {
		return err
	}
	return &SwarmRolloutError{
		ServiceName: watch.serviceName,
		State:       state,
		Message:     message,
		Diagnostics: dm.collectSwarmRolloutDiagnostics(ctx, deploymentID, watch.serviceName),
	}
}
