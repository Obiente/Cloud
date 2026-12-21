package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client"
)

var crashLoopEpoch = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// crashedTask is a task that died a few seconds after it was created.
func crashedTask(id string, createdAfter time.Duration) crashLoopTask {
	created := crashLoopEpoch.Add(createdAfter)
	return crashLoopTask{ID: id, State: swarm.TaskStateFailed, CreatedAt: created, StateAt: created.Add(4 * time.Second), Err: "task: non-zero exit (1)"}
}

func TestCrashLoopTrackerCountsAcrossSwarmsShortHistory(t *testing.T) {
	tracker := newCrashLoopTracker(10)
	var failures int
	var looping bool
	// Swarm only ever shows the last few tasks; older ones fall out.
	for i := 0; i < 10; i++ {
		var visible []crashLoopTask
		for j := max(0, i-4); j <= i; j++ {
			visible = append(visible, crashedTask(fmt.Sprintf("task-%d", j), time.Duration(j)*35*time.Second))
		}
		now := crashLoopEpoch.Add(time.Duration(i)*35*time.Second + 10*time.Second)
		failures, _, looping = tracker.observe("svc", visible, now)
		if i < 9 && looping {
			t.Fatalf("reported a crash loop after %d failures", failures)
		}
	}
	if failures != 10 || !looping {
		t.Fatalf("10 failed starts in a row: failures=%d looping=%v", failures, looping)
	}
}

func TestCrashLoopTrackerDoesNotCountATaskTwice(t *testing.T) {
	tracker := newCrashLoopTracker(3)
	tasks := []crashLoopTask{crashedTask("a", 0), crashedTask("b", time.Minute)}
	for i := 0; i < 20; i++ {
		if failures, _, looping := tracker.observe("svc", tasks, crashLoopEpoch.Add(time.Hour)); failures != 2 || looping {
			t.Fatalf("observation %d: failures=%d looping=%v", i, failures, looping)
		}
	}
}

func TestCrashLoopTrackerCountsCleanExitsAndRejectedStarts(t *testing.T) {
	tracker := newCrashLoopTracker(2)
	exited := crashedTask("exited", 0)
	exited.State, exited.Err = swarm.TaskStateComplete, "the container exited with status 0"
	rejected := crashedTask("rejected", time.Minute)
	rejected.State, rejected.Err = swarm.TaskStateRejected, "No such image"
	failures, lastErr, looping := tracker.observe("svc", []crashLoopTask{exited, rejected}, crashLoopEpoch.Add(time.Hour))
	if failures != 2 || !looping || lastErr != "No such image" {
		t.Fatalf("failures=%d looping=%v lastErr=%q", failures, looping, lastErr)
	}
}

func TestCrashLoopTrackerIgnoresTasksSwarmStopped(t *testing.T) {
	tracker := newCrashLoopTracker(2)
	var tasks []crashLoopTask
	for i, state := range []swarm.TaskState{swarm.TaskStateShutdown, swarm.TaskStateRemove, swarm.TaskStateOrphaned, swarm.TaskStatePending, swarm.TaskStatePreparing} {
		task := crashedTask(fmt.Sprintf("t%d", i), time.Duration(i)*time.Minute)
		task.State = state
		tasks = append(tasks, task)
	}
	if failures, _, looping := tracker.observe("svc", tasks, crashLoopEpoch.Add(time.Hour)); failures != 0 || looping {
		t.Fatalf("updates and scale-downs counted as crashes: failures=%d", failures)
	}
}

func TestCrashLoopTrackerStreakEndsWhenATaskStaysUp(t *testing.T) {
	tracker := newCrashLoopTracker(10)
	tasks := []crashLoopTask{}
	for i := 0; i < 9; i++ {
		tasks = append(tasks, crashedTask(fmt.Sprintf("t%d", i), time.Duration(i)*time.Minute))
	}
	startedAt := crashLoopEpoch.Add(10 * time.Minute)
	running := crashLoopTask{ID: "up", State: swarm.TaskStateRunning, CreatedAt: startedAt, StateAt: startedAt}

	// Just started: the streak stands.
	if failures, _, _ := tracker.observe("svc", append(tasks, running), startedAt.Add(time.Minute)); failures != 9 {
		t.Fatalf("a task that only just started cleared the streak: %d", failures)
	}
	if failures, _, _ := tracker.observe("svc", append(tasks, running), startedAt.Add(crashLoopStableRun)); failures != 0 {
		t.Fatalf("a stable task did not clear the streak: %d", failures)
	}
	// One later crash is one failure, not the tenth.
	later := crashedTask("later", time.Hour)
	if failures, _, looping := tracker.observe("svc", []crashLoopTask{later}, crashLoopEpoch.Add(2*time.Hour)); failures != 1 || looping {
		t.Fatalf("failures=%d looping=%v", failures, looping)
	}
}

func TestCrashLoopTrackerDoesNotCountOutagesOfLongRunningTasks(t *testing.T) {
	tracker := newCrashLoopTracker(3)
	var tasks []crashLoopTask
	// Killed after days of uptime, the way an unhealthy node takes tasks down.
	for i := 0; i < 5; i++ {
		created := crashLoopEpoch.Add(time.Duration(i) * 24 * time.Hour)
		tasks = append(tasks, crashLoopTask{ID: fmt.Sprintf("t%d", i), State: swarm.TaskStateFailed, CreatedAt: created, StateAt: created.Add(20 * time.Hour), Err: "task: non-zero exit (143)"})
	}
	if failures, _, looping := tracker.observe("svc", tasks, crashLoopEpoch.Add(200*time.Hour)); failures != 0 || looping {
		t.Fatalf("long-running tasks counted as failed starts: %d", failures)
	}
}

func TestCrashLoopTrackerForgetsRemovedServices(t *testing.T) {
	tracker := newCrashLoopTracker(5)
	tracker.observe("gone", []crashLoopTask{crashedTask("a", 0)}, crashLoopEpoch.Add(time.Hour))
	tracker.observe("kept", []crashLoopTask{crashedTask("b", 0)}, crashLoopEpoch.Add(time.Hour))
	tracker.retain(map[string]bool{"kept": true})
	if _, tracked := tracker.services["gone"]; tracked || len(tracker.services) != 1 {
		t.Fatalf("stale streaks kept: %v", tracker.services)
	}
}

type fakeSwarm struct {
	services []swarm.Service
	tasks    []swarm.Task
	err      error
}

func (f *fakeSwarm) ServiceList(context.Context, client.ServiceListOptions) (client.ServiceListResult, error) {
	return client.ServiceListResult{Items: f.services}, f.err
}

func (f *fakeSwarm) TaskList(context.Context, client.TaskListOptions) (client.TaskListResult, error) {
	return client.TaskListResult{Items: f.tasks}, f.err
}

func (f *fakeSwarm) addDeployment(deploymentID string, managed bool, crashes int) {
	serviceID := "svc-" + deploymentID
	service := swarm.Service{ID: serviceID}
	service.Spec.Name = "deploy-" + deploymentID + "-default"
	service.Spec.Labels = map[string]string{"cloud.obiente.deployment_id": deploymentID, "cloud.obiente.service_name": "default"}
	if managed {
		service.Spec.Labels["cloud.obiente.managed"] = "true"
	}
	f.services = append(f.services, service)
	for i := 0; i < crashes; i++ {
		created := crashLoopEpoch.Add(time.Duration(i) * 35 * time.Second)
		task := swarm.Task{ID: fmt.Sprintf("%s-task-%d", deploymentID, i), ServiceID: serviceID}
		task.CreatedAt = created
		task.Status = swarm.TaskStatus{State: swarm.TaskStateFailed, Timestamp: created.Add(3 * time.Second), Err: "task: non-zero exit (127)"}
		f.tasks = append(f.tasks, task)
	}
}

type fakeStopper struct {
	stopped  []string
	services []string
	refuse   map[string]bool
	err      error
}

func (f *fakeStopper) StopCrashLoopingDeployment(_ context.Context, deploymentID, swarmServiceName string) (bool, error) {
	f.stopped = append(f.stopped, deploymentID)
	f.services = append(f.services, swarmServiceName)
	if f.err != nil {
		return false, f.err
	}
	return !f.refuse[deploymentID], nil
}

func testCrashLoopMonitor(docker *fakeSwarm, stopper *fakeStopper, notified *[]crashLoop) *CrashLoopMonitor {
	ctx, cancel := context.WithCancel(context.Background())
	return &CrashLoopMonitor{
		docker:  docker,
		stopper: stopper,
		tracker: newCrashLoopTracker(5),
		notify:  func(_ context.Context, loop crashLoop) { *notified = append(*notified, loop) },
		now:     func() time.Time { return crashLoopEpoch.Add(time.Hour) },
		ctx:     ctx,
		cancel:  cancel,
	}
}

func TestCrashLoopMonitorStopsAndNotifiesOnlyTheLoopingDeployment(t *testing.T) {
	docker := &fakeSwarm{}
	docker.addDeployment("looping", true, 5)
	docker.addDeployment("flaky", true, 4)
	docker.addDeployment("healthy", true, 0)
	docker.addDeployment("foreign", false, 9)
	stopper := &fakeStopper{}
	var notified []crashLoop
	monitor := testCrashLoopMonitor(docker, stopper, &notified)

	monitor.sweep()
	if len(stopper.stopped) != 1 || stopper.stopped[0] != "looping" || stopper.services[0] != "deploy-looping-default" {
		t.Fatalf("stopped %v (%v)", stopper.stopped, stopper.services)
	}
	if len(notified) != 1 || notified[0].DeploymentID != "looping" || notified[0].Failures != 5 || notified[0].LastErr != "task: non-zero exit (127)" {
		t.Fatalf("notified %+v", notified)
	}

	// The streak restarts after a stop, so the same history does not stop it twice.
	monitor.sweep()
	if len(stopper.stopped) != 1 || len(notified) != 1 {
		t.Fatalf("stopped again from the same task history: %v", stopper.stopped)
	}
}

func TestCrashLoopMonitorLeavesJobsAlone(t *testing.T) {
	docker := &fakeSwarm{}
	docker.addDeployment("batch", true, 9)
	docker.addDeployment("everywhere", true, 9)
	docker.services[0].Spec.Mode.ReplicatedJob = &swarm.ReplicatedJob{}
	docker.services[1].Spec.Mode.GlobalJob = &swarm.GlobalJob{}
	for i := range docker.tasks {
		docker.tasks[i].Status.State = swarm.TaskStateComplete
		docker.tasks[i].Status.Err = ""
	}
	stopper := &fakeStopper{}
	var notified []crashLoop
	testCrashLoopMonitor(docker, stopper, &notified).sweep()
	if len(stopper.stopped) != 0 || len(notified) != 0 {
		t.Fatalf("a job that ran to completion was treated as a crash loop: stopped=%v", stopper.stopped)
	}
}

func TestCrashLoopMonitorDoesNotNotifyWhenTheStopWasRefused(t *testing.T) {
	docker := &fakeSwarm{}
	docker.addDeployment("redeploying", true, 5)
	stopper := &fakeStopper{refuse: map[string]bool{"redeploying": true}}
	var notified []crashLoop
	testCrashLoopMonitor(docker, stopper, &notified).sweep()
	if len(stopper.stopped) != 1 || len(notified) != 0 {
		t.Fatalf("stopped=%v notified=%v", stopper.stopped, notified)
	}
}

func TestCrashLoopMonitorHoldsBackWhenManyDeploymentsFailTogether(t *testing.T) {
	docker := &fakeSwarm{}
	for i := 0; i < 4; i++ {
		docker.addDeployment(fmt.Sprintf("victim-%d", i), true, 5)
	}
	for i := 0; i < 6; i++ {
		docker.addDeployment(fmt.Sprintf("fine-%d", i), true, 0)
	}
	stopper := &fakeStopper{}
	var notified []crashLoop
	testCrashLoopMonitor(docker, stopper, &notified).sweep()
	if len(stopper.stopped) != 0 || len(notified) != 0 {
		t.Fatalf("stopped deployments during what looks like a node failure: %v", stopper.stopped)
	}
}

func TestCrashLoopMonitorSurvivesDockerAndStopErrors(t *testing.T) {
	var notified []crashLoop
	failing := &fakeSwarm{err: errors.New("this node is not a swarm manager")}
	stopper := &fakeStopper{}
	testCrashLoopMonitor(failing, stopper, &notified).sweep()
	if len(stopper.stopped) != 0 {
		t.Fatal("acted without task data")
	}

	docker := &fakeSwarm{}
	docker.addDeployment("looping", true, 5)
	stopper = &fakeStopper{err: errors.New("docker timed out")}
	testCrashLoopMonitor(docker, stopper, &notified).sweep()
	if len(stopper.stopped) != 1 || len(notified) != 0 {
		t.Fatalf("stopped=%v notified=%v", stopper.stopped, notified)
	}
}

func TestCrashLoopsLookLikeNodeTrouble(t *testing.T) {
	for _, tc := range []struct {
		looping, monitored int
		want               bool
	}{
		{1, 1, false}, {2, 2, false}, {2, 40, false}, {3, 40, false}, {3, 14, true}, {9, 44, true}, {8, 44, false},
	} {
		if got := crashLoopsLookLikeNodeTrouble(tc.looping, tc.monitored); got != tc.want {
			t.Fatalf("%d of %d: got %v", tc.looping, tc.monitored, got)
		}
	}
}

func TestCrashLoopThresholdFromEnvironment(t *testing.T) {
	for value, want := range map[string]int{"": defaultCrashLoopThreshold, "25": 25, "0": 0, "-3": defaultCrashLoopThreshold, "many": defaultCrashLoopThreshold} {
		t.Setenv(crashLoopThresholdEnv, value)
		if got := crashLoopThreshold(); got != want {
			t.Fatalf("%s=%q: threshold %d, want %d", crashLoopThresholdEnv, value, got, want)
		}
	}
	t.Setenv(crashLoopThresholdEnv, "0")
	if NewCrashLoopMonitor(&fakeSwarm{}, &fakeStopper{}) != nil {
		t.Fatal("a threshold of 0 must disable the monitor")
	}
}

func TestCrashLoopNoticeNamesTheDeploymentAndTheError(t *testing.T) {
	title, message := crashLoopNotice("Storefront", crashLoop{DeploymentID: "deploy-1", Failures: 10, LastErr: "task: non-zero exit (127)"})
	if title != "Deployment stopped: Storefront keeps crashing" {
		t.Fatal(title)
	}
	for _, want := range []string{"'Storefront'", "10 times in a row", "marked as failed", "task: non-zero exit (127).", "start the deployment again"} {
		if !strings.Contains(message, want) {
			t.Fatalf("message lacks %q: %s", want, message)
		}
	}
	if title, _ := crashLoopNotice("", crashLoop{DeploymentID: "deploy-1"}); !strings.Contains(title, "deploy-1") {
		t.Fatal(title)
	}
}
