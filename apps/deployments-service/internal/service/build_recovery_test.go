package deployments

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/obiente/cloud/apps/shared/pkg/database"
	deploymentsv1 "github.com/obiente/cloud/apps/shared/proto/obiente/cloud/deployments/v1"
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

func TestFailAbandonedBuildClosesOnlyWhatTheLostBuildLeftOpen(t *testing.T) {
	db := newDeploymentServiceTestDB(t)
	service := NewService(context.Background(), database.NewDeploymentRepository(db, nil), nil, nil)
	started := time.Now().Add(-time.Hour)
	for _, row := range []any{
		&database.Deployment{ID: "lost", OrganizationID: "org", DesiredState: "running", Status: int32(deploymentsv1.DeploymentStatus_BUILDING)},
		&database.BuildHistory{ID: "lost-open", DeploymentID: "lost", OrganizationID: "org", BuildNumber: 2, Status: int32(deploymentsv1.BuildStatus_BUILD_BUILDING), StartedAt: started},
		&database.BuildHistory{ID: "lost-earlier", DeploymentID: "lost", OrganizationID: "org", BuildNumber: 1, Status: int32(deploymentsv1.BuildStatus_BUILD_SUCCESS), StartedAt: started},
		&database.BuildHistory{ID: "other-open", DeploymentID: "other", OrganizationID: "org", BuildNumber: 1, Status: int32(deploymentsv1.BuildStatus_BUILD_BUILDING), StartedAt: started},
	} {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}

	failed, err := service.failAbandonedBuild(context.Background(), "lost")
	if err != nil || !failed {
		t.Fatalf("failAbandonedBuild = %v, %v; want the deployment marked failed", failed, err)
	}

	var deployment database.Deployment
	if err := db.First(&deployment, "id = ?", "lost").Error; err != nil {
		t.Fatal(err)
	}
	if deployment.Status != int32(deploymentsv1.DeploymentStatus_FAILED) || deployment.DesiredState != "running" {
		t.Fatalf("deployment status %d, desired state %q; want failed with its intent kept", deployment.Status, deployment.DesiredState)
	}
	statuses := map[string]int32{}
	var builds []database.BuildHistory
	if err := db.Find(&builds).Error; err != nil {
		t.Fatal(err)
	}
	for _, build := range builds {
		statuses[build.ID] = build.Status
		if build.ID == "lost-open" && (build.CompletedAt == nil || build.Error == nil || !strings.Contains(*build.Error, "interrupted")) {
			t.Fatalf("the lost build record was not closed with a reason: %#v", build)
		}
	}
	want := map[string]int32{
		"lost-open":    int32(deploymentsv1.BuildStatus_BUILD_FAILED),
		"lost-earlier": int32(deploymentsv1.BuildStatus_BUILD_SUCCESS),
		"other-open":   int32(deploymentsv1.BuildStatus_BUILD_BUILDING),
	}
	if !reflect.DeepEqual(statuses, want) {
		t.Fatalf("build statuses = %v, want %v", statuses, want)
	}
}

func TestFailAbandonedBuildLeavesADeploymentWithALiveBuildAlone(t *testing.T) {
	db := newDeploymentServiceTestDB(t)
	service := NewService(context.Background(), database.NewDeploymentRepository(db, nil), nil, nil)
	now := time.Now()
	for _, row := range []any{
		&database.Deployment{ID: "building", OrganizationID: "org", DesiredState: "running", Status: int32(deploymentsv1.DeploymentStatus_BUILDING)},
		&database.DeploymentBuildControl{DeploymentID: "building", BuildToken: "token", HeartbeatAt: &now, CreatedAt: now, UpdatedAt: now},
		&database.BuildHistory{ID: "building-open", DeploymentID: "building", OrganizationID: "org", BuildNumber: 1, Status: int32(deploymentsv1.BuildStatus_BUILD_BUILDING), StartedAt: now},
	} {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}

	failed, err := service.failAbandonedBuild(context.Background(), "building")
	if err != nil || failed {
		t.Fatalf("failAbandonedBuild = %v, %v; a build that is alive must be left alone", failed, err)
	}
	var deployment database.Deployment
	var build database.BuildHistory
	if err := db.First(&deployment, "id = ?", "building").Error; err != nil {
		t.Fatal(err)
	}
	if err := db.First(&build, "id = ?", "building-open").Error; err != nil {
		t.Fatal(err)
	}
	if deployment.Status != int32(deploymentsv1.DeploymentStatus_BUILDING) || build.Status != int32(deploymentsv1.BuildStatus_BUILD_BUILDING) {
		t.Fatalf("a live build was touched: deployment status %d, build status %d", deployment.Status, build.Status)
	}
}

func TestRecoverAbandonedBuildsSkipsPullRequestPreviewsAndLiveBuilds(t *testing.T) {
	db := newDeploymentServiceTestDB(t)
	service := NewService(context.Background(), database.NewDeploymentRepository(db, nil), nil, nil)
	now := time.Now()
	building := int32(deploymentsv1.DeploymentStatus_BUILDING)
	for _, row := range []any{
		&database.Deployment{ID: "lost", OrganizationID: "org", Status: building},
		&database.Deployment{ID: "alive", OrganizationID: "org", Status: building},
		&database.Deployment{ID: "preview", OrganizationID: "org", Status: building, Environment: int32(deploymentsv1.Environment_PULL_REQUEST)},
		&database.DeploymentBuildControl{DeploymentID: "alive", BuildToken: "token", HeartbeatAt: &now, CreatedAt: now, UpdatedAt: now},
	} {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	// All three have been in their building state for longer than the grace period.
	longAgo := now.Add(-2 * abandonedBuildGrace)
	watch := &abandonedBuildWatch{since: map[string]time.Time{"lost": longAgo, "alive": longAgo, "preview": longAgo}}

	service.recoverAbandonedBuilds(context.Background(), watch)

	statuses := map[string]int32{}
	var deployments []database.Deployment
	if err := db.Find(&deployments).Error; err != nil {
		t.Fatal(err)
	}
	for _, deployment := range deployments {
		statuses[deployment.ID] = deployment.Status
	}
	want := map[string]int32{"lost": int32(deploymentsv1.DeploymentStatus_FAILED), "alive": building, "preview": building}
	if !reflect.DeepEqual(statuses, want) {
		t.Fatalf("deployment statuses = %v, want %v", statuses, want)
	}
}

func TestStopKeepsNewBuildsOutUntilItHasFinished(t *testing.T) {
	db := newDeploymentServiceTestDB(t)
	service := NewService(context.Background(), database.NewDeploymentRepository(db, nil), nil, nil)
	dep := database.Deployment{ID: "stopping", OrganizationID: "org", DesiredState: "stopped", Status: int32(deploymentsv1.DeploymentStatus_BUILDING)}
	if err := db.Create(&dep).Error; err != nil {
		t.Fatal(err)
	}

	// The stop has ended the build and is now removing the runtime.
	service.stopDeploymentBuild(dep.ID)

	var stopping database.Deployment
	if err := db.First(&stopping, "id = ?", dep.ID).Error; err != nil {
		t.Fatal(err)
	}
	if stopping.Status != int32(deploymentsv1.DeploymentStatus_STOPPED) {
		t.Fatalf("status %d after the build was stopped, want stopped", stopping.Status)
	}
	buildCtx, cancelBuild := context.WithCancel(context.Background())
	defer cancelBuild()
	if token, err := service.registerDeploymentBuild(buildCtx, dep.ID, func() {}); err == nil {
		service.unregisterDeploymentBuild(dep.ID, token)
		t.Fatal("a new build was accepted while the deployment was still being stopped")
	}

	// The stop has finished.
	service.clearDeploymentBuildCancellationAfterAbort(dep.ID)

	token, err := service.registerDeploymentBuild(buildCtx, dep.ID, func() {})
	if err != nil {
		t.Fatalf("a build was refused after the stop had finished: %v", err)
	}
	cancelBuild()
	if !service.unregisterDeploymentBuild(dep.ID, token) {
		t.Fatal("the build lease was not released")
	}
}
