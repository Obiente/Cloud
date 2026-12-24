package orchestrator

import (
	"context"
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
