package orchestrator

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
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

// fakeCrashLoopingService puts a docker command on PATH that answers like a
// Swarm service whose container stops right after every start: one task had
// already failed before the rollout was watched, and each further look at the
// task list shows one more.
func fakeCrashLoopingService(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("needs a POSIX shell to stand in for docker")
	}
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
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestWaitForSwarmServiceConvergedGivesUpOnAContainerThatKeepsStopping(t *testing.T) {
	fakeCrashLoopingService(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	_, err := (&DeploymentManager{}).waitForSwarmServiceConverged(ctx, "deploy-test", "svc")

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
}

func TestWaitForSwarmServiceConvergedGivesUpAfterTheRolloutTimeout(t *testing.T) {
	fakeCrashLoopingService(t)
	t.Setenv(swarmRolloutTimeoutEnv, "1s")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	_, err := (&DeploymentManager{}).waitForSwarmServiceConverged(ctx, "deploy-test", "svc")

	var rolloutErr *SwarmRolloutError
	if !errors.As(err, &rolloutErr) || rolloutErr.State != "timeout" {
		t.Fatalf("expected the rollout to time out, got %v", err)
	}
}
