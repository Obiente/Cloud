package deployments

import (
	"reflect"
	"testing"
	"time"
)

func TestAbandonedBuildWatchWaitsOutTheGracePeriod(t *testing.T) {
	watch := &abandonedBuildWatch{}
	start := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

	if due := watch.due(start, []string{"lost"}, nil); len(due) != 0 {
		t.Fatalf("a deployment seen once without a build is already due: %v", due)
	}
	if due := watch.due(start.Add(abandonedBuildGrace-time.Second), []string{"lost"}, nil); len(due) != 0 {
		t.Fatalf("due before the grace period ended: %v", due)
	}
	if due := watch.due(start.Add(abandonedBuildGrace), []string{"lost"}, nil); !reflect.DeepEqual(due, []string{"lost"}) {
		t.Fatalf("due = %v after the grace period, want [lost]", due)
	}
}

func TestAbandonedBuildWatchLeavesDeploymentsWithALiveBuildAlone(t *testing.T) {
	watch := &abandonedBuildWatch{}
	start := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	building := []string{"building"}
	alive := map[string]bool{"building": true}

	for _, elapsed := range []time.Duration{0, abandonedBuildGrace, 3 * abandonedBuildGrace} {
		if due := watch.due(start.Add(elapsed), building, alive); len(due) != 0 {
			t.Fatalf("a deployment with a live build is due after %s: %v", elapsed, due)
		}
	}
}

func TestAbandonedBuildWatchStartsOverWhenABuildComesBack(t *testing.T) {
	watch := &abandonedBuildWatch{}
	start := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	building := []string{"deployment"}

	watch.due(start, building, nil)
	// A new build claims the deployment, then is lost as well.
	watch.due(start.Add(5*time.Minute), building, map[string]bool{"deployment": true})
	watch.due(start.Add(6*time.Minute), building, nil)
	if due := watch.due(start.Add(abandonedBuildGrace+time.Minute), building, nil); len(due) != 0 {
		t.Fatalf("the grace period did not start over with the second build: %v", due)
	}
	if due := watch.due(start.Add(6*time.Minute+abandonedBuildGrace), building, nil); len(due) != 1 {
		t.Fatalf("the second lost build was never due: %v", due)
	}
}

func TestAbandonedBuildWatchForgetsDeploymentsThatLeftTheBuildingState(t *testing.T) {
	watch := &abandonedBuildWatch{}
	start := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

	watch.due(start, []string{"deployment"}, nil)
	watch.due(start.Add(time.Minute), nil, nil)
	if due := watch.due(start.Add(abandonedBuildGrace), []string{"deployment"}, nil); len(due) != 0 {
		t.Fatalf("time before the deployment finished counted against its next build: %v", due)
	}
}
