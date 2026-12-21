package provisioner

import (
	"testing"

	"github.com/moby/moby/api/types/container"
)

func TestDatabaseLimitsFollowPlanWithSafeDefaults(t *testing.T) {
	if got := databaseNanoCPUs(2); got != 2_000_000_000 {
		t.Fatalf("2 cores = %d nano CPUs", got)
	}
	if got := databaseNanoCPUs(0); got != 1_000_000_000 {
		t.Fatalf("a plan without CPU must still be capped, got %d", got)
	}
	if got := databaseMemoryLimit(4 << 30); got != 4<<30 {
		t.Fatalf("memory limit = %d", got)
	}
	if got := databaseMemoryLimit(0); got != defaultDatabaseMemoryBytes {
		t.Fatalf("a plan without memory must still be capped, got %d", got)
	}
}

func TestPostgresTempFileLimitScalesWithDiskWithinBounds(t *testing.T) {
	for disk, want := range map[int64]int64{
		0:         256 << 10, // unknown plan: minimum
		10 << 30:  512 << 10, // 10 GiB plan: 512 MiB
		100 << 30: 4 << 20,   // large plans: capped at 4 GiB
		1 << 30:   256 << 10, // tiny plan: minimum
	} {
		if got := postgresTempFileLimitKB(disk); got != want {
			t.Fatalf("disk %d: temp_file_limit %d kB, want %d kB", disk, got, want)
		}
	}
}

func TestResourceLimitsMatchDetectsContainersWithoutCeilings(t *testing.T) {
	want := desiredResourceLimits(&DatabaseConfig{CPUCores: 4, MemoryBytes: 8 << 30})
	pids := int64(databasePidsLimit)

	if resourceLimitsMatch(container.Resources{}, want) {
		t.Fatal("a container without limits must be corrected")
	}
	enforced := container.Resources{NanoCPUs: 4_000_000_000, Memory: 8 << 30, MemorySwap: 8 << 30, PidsLimit: &pids}
	if !resourceLimitsMatch(enforced, want) {
		t.Fatal("a container already on its plan must be left alone")
	}

	for name, drift := range map[string]func(*container.Resources){
		"cpu":    func(r *container.Resources) { r.NanoCPUs = 1_000_000_000 },
		"memory": func(r *container.Resources) { r.Memory = 2 << 30 },
		"swap":   func(r *container.Resources) { r.MemorySwap = -1 },
		"pids":   func(r *container.Resources) { r.PidsLimit = nil },
	} {
		drifted := enforced
		drift(&drifted)
		if resourceLimitsMatch(drifted, want) {
			t.Fatalf("%s drift must be corrected", name)
		}
	}
}

func TestCommandSetsTempFileLimit(t *testing.T) {
	if !commandSetsTempFileLimit([]string{"postgres", "-c", "temp_file_limit=524288kB"}) {
		t.Fatal("limit on the command line was not recognised")
	}
	if commandSetsTempFileLimit([]string{"postgres"}) || commandSetsTempFileLimit(nil) {
		t.Fatal("a plain postgres command has no temp file limit")
	}
}

func TestContainerEnvValue(t *testing.T) {
	env := []string{"POSTGRES_USER_FILE=/run/x", "POSTGRES_USER=owner", "POSTGRES_DB=app"}
	if got := containerEnvValue(env, "POSTGRES_USER"); got != "owner" {
		t.Fatalf("POSTGRES_USER = %q", got)
	}
	if got := containerEnvValue(env, "MISSING"); got != "" {
		t.Fatalf("missing key = %q", got)
	}
}
