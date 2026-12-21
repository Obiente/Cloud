package databases

import (
	"testing"

	"github.com/obiente/cloud/apps/shared/pkg/database"
	databasesv1 "github.com/obiente/cloud/apps/shared/proto/obiente/cloud/databases/v1"
)

func TestEffectiveDatabasePlanPrefersCatalogueOverStaleRecord(t *testing.T) {
	inst := &database.DatabaseInstance{
		Type:           int32(databasesv1.DatabaseType_POSTGRESQL),
		Size:           "large",
		CPUCores:       1,
		MemoryBytes:    2 << 30,
		DiskBytes:      10 << 30,
		MaxConnections: 100,
	}

	plan, stale := effectiveDatabasePlan(inst)
	if !stale {
		t.Fatal("a record that disagrees with its size must be reported as stale")
	}
	want := databasePlan{cpuCores: 4, memoryBytes: 8 << 30, diskBytes: 100 << 30, maxConnections: 500}
	if plan != want {
		t.Fatalf("plan = %+v, want %+v", plan, want)
	}
}

func TestEffectiveDatabasePlanKeepsMatchingRecord(t *testing.T) {
	inst := &database.DatabaseInstance{
		Type:           int32(databasesv1.DatabaseType_POSTGRESQL),
		Size:           "medium",
		CPUCores:       2,
		MemoryBytes:    4 << 30,
		DiskBytes:      50 << 30,
		MaxConnections: 200,
	}

	plan, stale := effectiveDatabasePlan(inst)
	if stale {
		t.Fatal("a record that matches its size is not stale")
	}
	if plan.cpuCores != 2 || plan.memoryBytes != 4<<30 {
		t.Fatalf("plan = %+v", plan)
	}
}

func TestEffectiveDatabasePlanFallsBackToRecordForUnknownSize(t *testing.T) {
	inst := &database.DatabaseInstance{
		Type:        int32(databasesv1.DatabaseType_POSTGRESQL),
		Size:        "custom",
		CPUCores:    3,
		MemoryBytes: 6 << 30,
		DiskBytes:   20 << 30,
	}

	plan, stale := effectiveDatabasePlan(inst)
	if stale {
		t.Fatal("a size outside the catalogue has nothing to be repaired against")
	}
	if plan.cpuCores != 3 || plan.memoryBytes != 6<<30 || plan.diskBytes != 20<<30 {
		t.Fatalf("plan = %+v", plan)
	}
}
