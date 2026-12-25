package orchestrator

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestEndedSwarmTaskIDsListsTasksThatStoppedOnTheirOwn(t *testing.T) {
	output := "pending1\tPending 2 seconds ago\tRunning\t\n" +
		"ready1\tReady 3 seconds ago\tReady\t\n" +
		"failed1\tFailed 11 seconds ago\tShutdown\t\"task: non-zero exit (1)\"\n" +
		"rejected1\tRejected 1 minute ago\tShutdown\t\"No such image\"\n" +
		"exited1\tComplete 2 minutes ago\tShutdown\t\n" +
		"replaced1\tShutdown 3 minutes ago\tShutdown\t\n" +
		"running1\tRunning 4 minutes ago\tRunning\t\n" +
		"\n"
	want := []string{"failed1", "rejected1", "exited1"}
	if got := endedSwarmTaskIDs(output); !reflect.DeepEqual(got, want) {
		t.Fatalf("ended tasks = %v, want %v", got, want)
	}
}

func TestSwarmStartFailureWatchCountsOnlyTasksThatStopAfterItBegan(t *testing.T) {
	watch := newSwarmStartFailureWatch([]string{"old1", "old2"})
	if got := watch.observe([]string{"old1", "old2"}); got != 0 {
		t.Fatalf("tasks of the earlier revision counted as %d failed starts", got)
	}
	if got := watch.observe([]string{"new1", "old1", "old2"}); got != 1 {
		t.Fatalf("after one failed start: %d", got)
	}
	// Swarm drops old tasks from its history; a failed start stays counted.
	if got := watch.observe([]string{"new2", "new1"}); got != 2 {
		t.Fatalf("after two failed starts: %d", got)
	}
	if got := watch.observe([]string{"new3", "new2"}); got != swarmRolloutStartFailureLimit {
		t.Fatalf("after three failed starts: %d, want the limit %d", got, swarmRolloutStartFailureLimit)
	}
}

func TestSwarmRolloutTimeoutCanBeConfigured(t *testing.T) {
	for value, want := range map[string]time.Duration{
		"":       defaultSwarmRolloutTimeout,
		"5m":     5 * time.Minute,
		"0":      0,
		"-1m":    defaultSwarmRolloutTimeout,
		"sooner": defaultSwarmRolloutTimeout,
	} {
		t.Setenv(swarmRolloutTimeoutEnv, value)
		if got := swarmRolloutTimeout(); got != want {
			t.Fatalf("%s=%q: timeout %s, want %s", swarmRolloutTimeoutEnv, value, got, want)
		}
	}
}

// putFakeDockerOnPath makes script the docker command for the rest of the test.
func putFakeDockerOnPath(t *testing.T, dir, script string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("needs a POSIX shell to stand in for docker")
	}
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// fakeRunningService puts a docker command on PATH that answers like a Swarm
// service whose one task is running.
func fakeRunningService(t *testing.T) {
	t.Helper()
	putFakeDockerOnPath(t, t.TempDir(), `#!/bin/sh
case "$*" in
  *"{{json .}}"*)
    echo '{"Spec":{"Mode":{"Replicated":{"Replicas":1}},"TaskTemplate":{"RestartPolicy":{"Condition":"any","Delay":30000000000}}}}' ;;
  "service inspect"*)
    printf 'svc1\t\n' ;;
  "service ps svc --format {{.ID}}"*)
    printf 'cur\tRunning 5 seconds ago\tRunning\t\n' ;;
  "service ps svc --no-trunc --format {{.Name}}"*)
    printf 'svc.1\tRunning 5 seconds ago\tRunning\t\n' ;;
  "inspect cur"*)
    printf 'svc1\tcontainer1\n' ;;
  *) echo "unexpected docker call: $*" >&2; exit 1 ;;
esac
`)
}

// fakeServiceOutOfRestarts puts a docker command on PATH that answers like a
// Swarm service that has used up its restarts within the restart window, and
// that waits an hour between restarts. Whether such a failure is final can
// only be told by looking again after that hour.
func fakeServiceOutOfRestarts(t *testing.T) {
	t.Helper()
	putFakeDockerOnPath(t, t.TempDir(), `#!/bin/sh
case "$*" in
  *"{{json .}}"*)
    echo '{"Spec":{"Mode":{"Replicated":{"Replicas":1}},"TaskTemplate":{"RestartPolicy":{"Condition":"on-failure","Delay":3600000000000,"MaxAttempts":1,"Window":60000000000}}}}' ;;
  "service inspect"*)
    printf 'svc1\t\n' ;;
  "service ps svc --no-trunc --format {{.ID}}"*"{{.Name}}"*)
    printf 'new2\tsvc.1\timage\tFailed 5 seconds ago\t"task: non-zero exit (1)"\n' ;;
  "service ps svc --no-trunc --format {{.ID}}"*)
    printf 'new2\tFailed 5 seconds ago\tShutdown\t"task: non-zero exit (1)"\n'
    printf 'new1\tFailed 9 seconds ago\tShutdown\t"task: non-zero exit (1)"\n' ;;
  "service ps svc --format {{.ID}}"*)
    printf 'new2\tFailed 5 seconds ago\tShutdown\t"task: non-zero exit (1)"\n' ;;
  "service ps svc --no-trunc --format {{.Name}}"*)
    printf 'svc.1\tFailed 5 seconds ago\tShutdown\t"task: non-zero exit (1)"\n'
    printf ' \\_ svc.1\tFailed 9 seconds ago\tShutdown\t"task: non-zero exit (1)"\n' ;;
  "service logs"*) ;;
  *) echo "unexpected docker call: $*" >&2; exit 1 ;;
esac
`)
}

// fakeCrashLoopingService puts a docker command on PATH that answers like a
// Swarm service whose container stops right after every start: one task had
// already failed before the rollout was watched, and each further look at the
// task list shows one more.
//
// It returns a function that reports how often the task list was looked at.
func fakeCrashLoopingService(t *testing.T) func() int {
	t.Helper()
	dir := t.TempDir()
	script := `#!/bin/sh
case "$*" in
  *"{{json .}}"*)
    echo '{"Spec":{"Mode":{"Replicated":{"Replicas":1}},"TaskTemplate":{"RestartPolicy":{"Condition":"any","Delay":30000000000}}}}' ;;
  "service inspect"*)
    printf 'svc1\t\n' ;;
  "service ps svc --no-trunc --format {{.ID}}"*"{{.Name}}"*)
    printf 'cur\tsvc.1\timage\tReady 1 second ago\t\n' ;;
  "service ps svc --no-trunc --format {{.ID}}"*)
    count=$(cat "` + dir + `/looks" 2>/dev/null || echo 0)
    echo $((count + 1)) > "` + dir + `/looks"
    printf 'cur\tReady 1 second ago\tReady\t\n'
    i=1
    while [ "$i" -le "$count" ]; do
      printf 'new%s\tFailed 5 seconds ago\tShutdown\t"task: non-zero exit (1)"\n' "$i"
      i=$((i + 1))
    done
    printf 'old1\tFailed 2 minutes ago\tShutdown\t"task: non-zero exit (1)"\n' ;;
  "service ps svc --format {{.ID}}"*)
    printf 'cur\tReady 1 second ago\tReady\t\n' ;;
  "service ps svc --no-trunc --format {{.Name}}"*)
    printf 'svc.1\tReady 1 second ago\tReady\t\n' ;;
  "service logs"*) ;;
  *) echo "unexpected docker call: $*" >&2; exit 1 ;;
esac
`
	putFakeDockerOnPath(t, dir, script)
	return func() int {
		t.Helper()
		looks, err := os.ReadFile(filepath.Join(dir, "looks"))
		if err != nil {
			t.Fatal(err)
		}
		count, err := strconv.Atoi(strings.TrimSpace(string(looks)))
		if err != nil {
			t.Fatal(err)
		}
		return count
	}
}

func TestWaitForSwarmServiceConvergedGivesUpOnAContainerThatKeepsStopping(t *testing.T) {
	looks := fakeCrashLoopingService(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	_, err := (&DeploymentManager{}).waitForSwarmServiceConverged(ctx, "deploy-test", "svc", nil)

	var rolloutErr *SwarmRolloutError
	if !errors.As(err, &rolloutErr) {
		t.Fatalf("expected the rollout to be given up, got %v", err)
	}
	if rolloutErr.State != "failed" || !strings.Contains(rolloutErr.Message, "stopped 3 times") {
		t.Fatalf("unexpected rollout error: state %q, message %q", rolloutErr.State, rolloutErr.Message)
	}
	if rolloutErr.PreviousRevisionRunning {
		t.Fatal("nothing was running, yet the previous revision is reported as online")
	}
	// The task that had stopped before the wait began belongs to an earlier
	// revision: one look records it, three more see the three failed starts.
	if got := looks(); got != 4 {
		t.Fatalf("gave up after %d looks at the task list, want 4", got)
	}
}

func TestWaitForSwarmServiceConvergedCountsEveryStopOfANewService(t *testing.T) {
	looks := fakeCrashLoopingService(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	// A service that was just created has no earlier revision, so the task
	// that stopped before the wait began is a failed start of this rollout.
	_, err := (&DeploymentManager{}).waitForSwarmServiceConverged(ctx, "deploy-test", "svc", newSwarmRolloutWatch("svc", nil))

	var rolloutErr *SwarmRolloutError
	if !errors.As(err, &rolloutErr) || rolloutErr.State != "failed" {
		t.Fatalf("expected the rollout to be given up, got %v", err)
	}
	if got := looks(); got != 3 {
		t.Fatalf("gave up after %d looks at the task list, want 3", got)
	}
}

func TestWaitForSwarmStackServiceConvergedGivesUpOnAContainerThatKeepsStopping(t *testing.T) {
	fakeCrashLoopingService(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	err := (&DeploymentManager{}).waitForSwarmStackServiceConverged(ctx, "deploy-test", "svc", "")

	var rolloutErr *SwarmRolloutError
	if !errors.As(err, &rolloutErr) || rolloutErr.State != "failed" || !strings.Contains(rolloutErr.Message, "stopped 3 times") {
		t.Fatalf("expected the stack service rollout to be given up, got %v", err)
	}
}

func TestWaitForSwarmStackServiceConvergedGivesUpAfterTheRolloutTimeout(t *testing.T) {
	fakeCrashLoopingService(t)
	t.Setenv(swarmRolloutTimeoutEnv, "1s")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	err := (&DeploymentManager{}).waitForSwarmStackServiceConverged(ctx, "deploy-test", "svc", "")

	var rolloutErr *SwarmRolloutError
	if !errors.As(err, &rolloutErr) || rolloutErr.State != "timeout" {
		t.Fatalf("expected the stack service rollout to time out, got %v", err)
	}
}

func TestSwarmRolloutWatchLeavesTheStoppedTasksOfAJobAlone(t *testing.T) {
	fakeCrashLoopingService(t)
	watch := newSwarmRolloutWatch("svc", nil)
	for i := 0; i < swarmRolloutStartFailureLimit+2; i++ {
		state, _, err := watch.giveUp(context.Background(), false)
		if err != nil || state != "" {
			t.Fatalf("a rollout whose stopped tasks do not count was given up: state %q, error %v", state, err)
		}
	}
}

func TestWaitForSwarmServiceConvergedGivesUpAfterTheRolloutTimeout(t *testing.T) {
	fakeCrashLoopingService(t)
	t.Setenv(swarmRolloutTimeoutEnv, "1s")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	_, err := (&DeploymentManager{}).waitForSwarmServiceConverged(ctx, "deploy-test", "svc", nil)

	var rolloutErr *SwarmRolloutError
	if !errors.As(err, &rolloutErr) || rolloutErr.State != "timeout" {
		t.Fatalf("expected the rollout to time out, got %v", err)
	}
}

// spentSwarmRolloutWatch is a watch whose time ran out long ago, as after a
// step before the wait that was slow to return.
func spentSwarmRolloutWatch() *swarmRolloutWatch {
	return &swarmRolloutWatch{
		serviceName: "svc",
		started:     time.Now().Add(-time.Hour),
		timeout:     time.Second,
		stops:       newSwarmStartFailureWatch(nil),
	}
}

func TestWaitForSwarmServiceConvergedLooksAtTheServiceBeforeItGivesUp(t *testing.T) {
	fakeRunningService(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	task, err := (&DeploymentManager{}).waitForSwarmServiceConverged(ctx, "deploy-test", "svc", spentSwarmRolloutWatch())

	if err != nil {
		t.Fatalf("a running service was not accepted: %v", err)
	}
	if task == nil || task.ContainerID != "container1" {
		t.Fatalf("unexpected running task: %+v", task)
	}
}

func TestRolloutTimeoutIsNotOutlastedByALongRestartDelay(t *testing.T) {
	waits := map[string]func(context.Context) error{
		"service": func(ctx context.Context) error {
			_, err := (&DeploymentManager{}).waitForSwarmServiceConverged(ctx, "deploy-test", "svc", nil)
			return err
		},
		"stack service": func(ctx context.Context) error {
			return (&DeploymentManager{}).waitForSwarmStackServiceConverged(ctx, "deploy-test", "svc", "")
		},
	}
	for name, wait := range waits {
		t.Run(name, func(t *testing.T) {
			fakeServiceOutOfRestarts(t)
			t.Setenv(swarmRolloutTimeoutEnv, "2s")
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			err := wait(ctx)

			var rolloutErr *SwarmRolloutError
			if !errors.As(err, &rolloutErr) || rolloutErr.State != "timeout" {
				t.Fatalf("expected the rollout to time out, got %v", err)
			}
		})
	}
}

func TestStackServiceIsInspectedEvenAfterItsRolloutRanOutOfTime(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	t.Run("a running service has converged", func(t *testing.T) {
		fakeRunningService(t)
		converged, err := (&DeploymentManager{}).inspectSwarmStackServiceConverged(ctx, "deploy-test", "svc", "", spentSwarmRolloutWatch())
		if err != nil || !converged {
			t.Fatalf("a running service was not accepted: converged %v, error %v", converged, err)
		}
	})

	t.Run("a failure that cannot be confirmed in time is left to the timeout", func(t *testing.T) {
		fakeServiceOutOfRestarts(t)
		converged, err := (&DeploymentManager{}).inspectSwarmStackServiceConverged(ctx, "deploy-test", "svc", "", spentSwarmRolloutWatch())
		if err != nil || converged {
			t.Fatalf("converged %v, error %v; want a service that has not converged and no error", converged, err)
		}
	})
}
