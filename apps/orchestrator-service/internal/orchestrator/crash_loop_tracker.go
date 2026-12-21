package orchestrator

import (
	"sort"
	"time"

	"github.com/moby/moby/api/types/swarm"
)

const (
	// A task that ends sooner than this after it was created failed to start.
	// A task that ran longer and then died is an outage, which a restart can
	// reasonably fix.
	crashLoopShortRun = 5 * time.Minute
	// A task that has been running this long ends the streak.
	crashLoopStableRun = 10 * time.Minute
)

// crashLoopTask is the part of a Swarm task the tracker needs.
type crashLoopTask struct {
	ID        string
	State     swarm.TaskState
	CreatedAt time.Time
	// StateAt is when the task entered State.
	StateAt time.Time
	Err     string
}

type crashLoopStreak struct {
	counted  map[string]bool
	failures int
	lastErr  string
}

// crashLoopTracker counts consecutive failed starts per Swarm service. Swarm
// keeps only a handful of finished tasks per slot, so the count has to be
// carried across observations.
type crashLoopTracker struct {
	threshold int
	services  map[string]*crashLoopStreak
}

func newCrashLoopTracker(threshold int) *crashLoopTracker {
	return &crashLoopTracker{threshold: threshold, services: map[string]*crashLoopStreak{}}
}

// observe records the current tasks of a service and reports its streak of
// failed starts. looping is true once the streak reaches the threshold.
func (t *crashLoopTracker) observe(serviceID string, tasks []crashLoopTask, now time.Time) (failures int, lastErr string, looping bool) {
	streak := t.services[serviceID]
	if streak == nil {
		streak = &crashLoopStreak{counted: map[string]bool{}}
		t.services[serviceID] = streak
	}

	ordered := append([]crashLoopTask(nil), tasks...)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].CreatedAt.Before(ordered[j].CreatedAt) })

	present := make(map[string]bool, len(ordered))
	for _, task := range ordered {
		present[task.ID] = true
		switch {
		case task.State == swarm.TaskStateRunning:
			if now.Sub(task.StateAt) >= crashLoopStableRun {
				streak.failures, streak.lastErr = 0, ""
			}
		case taskEndedByItself(task.State):
			if streak.counted[task.ID] {
				continue
			}
			streak.counted[task.ID] = true
			if task.StateAt.Sub(task.CreatedAt) >= crashLoopShortRun {
				streak.failures, streak.lastErr = 0, ""
				continue
			}
			streak.failures++
			if task.Err != "" {
				streak.lastErr = task.Err
			}
		}
	}
	// Swarm has dropped these tasks from its history, so they cannot be
	// counted twice any more.
	for id := range streak.counted {
		if !present[id] {
			delete(streak.counted, id)
		}
	}
	return streak.failures, streak.lastErr, t.threshold > 0 && streak.failures >= t.threshold
}

// taskEndedByItself reports states a task reaches because its container
// exited or could not be started. A task that Swarm stopped for an update, a
// scale-down or a removal ends as "shutdown" or "remove" instead. "complete"
// is an exit with status 0, which for a long-running service is still a
// failed start: Swarm restarts it just the same.
func taskEndedByItself(state swarm.TaskState) bool {
	switch state {
	case swarm.TaskStateFailed, swarm.TaskStateRejected, swarm.TaskStateComplete:
		return true
	}
	return false
}

// reset ends the streak of a service once it has been acted on. The tasks
// already counted stay counted, so the same history cannot trip it again.
func (t *crashLoopTracker) reset(serviceID string) {
	if streak := t.services[serviceID]; streak != nil {
		streak.failures, streak.lastErr = 0, ""
	}
}

// retain drops the streaks of services that no longer exist.
func (t *crashLoopTracker) retain(serviceIDs map[string]bool) {
	for id := range t.services {
		if !serviceIDs[id] {
			delete(t.services, id)
		}
	}
}
