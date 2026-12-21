package databases

import (
	"context"
	"sync"
	"time"

	"databases-service/internal/provisioner"
	"github.com/obiente/cloud/apps/shared/pkg/database"
	"github.com/obiente/cloud/apps/shared/pkg/logger"
	databasesv1 "github.com/obiente/cloud/apps/shared/proto/obiente/cloud/databases/v1"
)

const (
	limitEnforcementInitialDelay = 30 * time.Second
	limitEnforcementInterval     = 15 * time.Minute
	limitEnforcementTimeout      = 5 * time.Minute

	// Temporary files grow within seconds, so PostgreSQL is looked at far more
	// often than the container limits that only change with the plan, and
	// again after a few seconds while a database is using a good part of its
	// temporary file budget.
	postgresGuardInterval      = 30 * time.Second
	postgresGuardBusyInterval  = 5 * time.Second
	postgresGuardTimeout       = 20 * time.Second
	postgresGuardInitialDelay  = 5 * time.Second
	postgresInitialGuardWait   = 90 * time.Second
	postgresInitialGuardPeriod = 2 * time.Second
)

// postgresGuardFailures remembers the last failure reported per database.
var postgresGuardFailures sync.Map

// databasePlan is the resource allowance a database is entitled to.
type databasePlan struct {
	cpuCores       int32
	memoryBytes    int64
	diskBytes      int64
	maxConnections int64
}

// effectiveDatabasePlan resolves the allowance for an instance. The size is
// what the customer chose and pays for, so the catalogue entry for it wins over
// the figures stored on the row, which can predate the catalogue. It also
// reports whether the stored figures disagree and need repairing.
func effectiveDatabasePlan(inst *database.DatabaseInstance) (databasePlan, bool) {
	stored := databasePlan{
		cpuCores:       inst.CPUCores,
		memoryBytes:    inst.MemoryBytes,
		diskBytes:      inst.DiskBytes,
		maxConnections: inst.MaxConnections,
	}
	spec, ok := lookupDatabaseSize(databasesv1.DatabaseType(inst.Type), inst.Size)
	if !ok {
		return stored, false
	}
	plan := databasePlan{
		cpuCores:       spec.CpuCores,
		memoryBytes:    spec.MemoryBytes,
		diskBytes:      spec.DiskBytes,
		maxConnections: spec.MaxConnections,
	}
	return plan, plan != stored
}

// StartLimitEnforcer keeps every managed database container on this node
// within its plan. Limits set at creation do not cover containers that already
// existed, and a container without them can starve the whole node.
func (s *Service) StartLimitEnforcer(ctx context.Context) {
	if s.provisioner == nil {
		return
	}
	go func() {
		timer := time.NewTimer(limitEnforcementInitialDelay)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				s.enforceDatabaseLimits(ctx)
				timer.Reset(limitEnforcementInterval)
			}
		}
	}()
	go func() {
		timer := time.NewTimer(postgresGuardInitialDelay)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				if s.guardPostgresDatabases(ctx) {
					timer.Reset(postgresGuardBusyInterval)
				} else {
					timer.Reset(postgresGuardInterval)
				}
			}
		}
	}()
}

// applyInitialPostgresGuards gives a database that was just created its server
// settings before it is reported as running. The server needs a moment to
// initialise, so this keeps trying for a while. If it does not get through,
// the regular check applies the settings within its next pass.
func (s *Service) applyInitialPostgresGuards(ctx context.Context, databaseID, containerID string, diskBytes int64) {
	waitCtx, cancel := context.WithTimeout(ctx, postgresInitialGuardWait)
	defer cancel()
	var err error
	for {
		if _, err = s.provisioner.EnsurePostgresGuards(waitCtx, containerID, diskBytes); err == nil {
			return
		}
		select {
		case <-waitCtx.Done():
			logger.Warn("Database %s started before its server settings could be applied; the regular check will apply them: %v", databaseID, err)
			return
		case <-time.After(postgresInitialGuardPeriod):
		}
	}
}

// guardPostgresDatabases keeps every running PostgreSQL database on this node
// from exhausting it. It makes sure the server carries the plan's settings,
// which only costs a call when the database is new or its plan changed, and it
// keeps the temporary files of all sessions together within the plan's budget.
// The per-session limit cannot do that on its own: many sessions that each
// stay under it can still fill the disk. It reports whether any database is
// using enough of its budget to be looked at again soon.
func (s *Service) guardPostgresDatabases(ctx context.Context) bool {
	sweepCtx, cancel := context.WithTimeout(ctx, postgresGuardTimeout)
	defer cancel()

	localContainers, err := s.provisioner.LocalContainerStates(sweepCtx)
	if err != nil {
		logger.Debug("PostgreSQL guard check skipped: %v", err)
		return false
	}
	running := false
	for _, state := range localContainers {
		if state == "running" {
			running = true
			break
		}
	}
	if !running {
		return false
	}

	var instances []database.DatabaseInstance
	if err := database.DB.WithContext(sweepCtx).
		Where("deleted_at IS NULL AND type = ? AND instance_id IS NOT NULL AND instance_id <> ''", int32(provisioner.DatabaseType_POSTGRESQL)).
		Find(&instances).Error; err != nil {
		logger.Debug("PostgreSQL guard check skipped: %v", err)
		return false
	}

	busy := false
	for i := range instances {
		inst := &instances[i]
		if localContainers[*inst.InstanceID] != "running" {
			continue
		}
		plan, _ := effectiveDatabasePlan(inst)
		if changed, err := s.provisioner.EnsurePostgresGuards(sweepCtx, *inst.InstanceID, plan.diskBytes); err != nil {
			// The check repeats every half minute; report a failure once, not each time.
			if previous, _ := postgresGuardFailures.Swap(inst.ID, err.Error()); previous != err.Error() {
				logger.Warn("Failed to apply server settings to database %s: %v", inst.ID, err)
			}
		} else {
			postgresGuardFailures.Delete(inst.ID)
			if changed {
				logger.Info("Applied plan server settings to database %s (%s)", inst.ID, inst.Size)
			}
		}
		usage, err := s.provisioner.EnforcePostgresTempBudget(sweepCtx, *inst.InstanceID, plan.diskBytes)
		if err != nil {
			logger.Debug("Temporary file budget check failed for database %s: %v", inst.ID, err)
			continue
		}
		if usage.Ended > 0 {
			logger.Warn("Database %s held %d MiB of temporary files across its sessions (budget %d MiB); ended the %d largest to return it to its budget", inst.ID, usage.UsedBytes>>20, usage.BudgetBytes>>20, usage.Ended)
		}
		busy = busy || usage.Climbing()
	}
	return busy
}

func (s *Service) enforceDatabaseLimits(ctx context.Context) {
	sweepCtx, cancel := context.WithTimeout(ctx, limitEnforcementTimeout)
	defer cancel()

	localContainers, err := s.provisioner.LocalContainerStates(sweepCtx)
	if err != nil {
		logger.Warn("Database limit enforcement skipped: %v", err)
		return
	}
	if len(localContainers) == 0 {
		return
	}

	var instances []database.DatabaseInstance
	if err := database.DB.WithContext(sweepCtx).
		Where("deleted_at IS NULL AND instance_id IS NOT NULL AND instance_id <> ''").
		Find(&instances).Error; err != nil {
		logger.Warn("Database limit enforcement skipped: %v", err)
		return
	}

	for i := range instances {
		inst := &instances[i]
		if _, local := localContainers[*inst.InstanceID]; !local {
			continue
		}

		plan, stale := effectiveDatabasePlan(inst)
		if stale {
			if err := s.repairStoredDatabasePlan(sweepCtx, inst, plan); err != nil {
				logger.Warn("Failed to repair stored plan for database %s: %v", inst.ID, err)
			}
		}

		changed, err := s.provisioner.EnforceLimits(sweepCtx, *inst.InstanceID, &provisioner.DatabaseConfig{
			DatabaseID:  inst.ID,
			Type:        provisioner.DatabaseType(inst.Type),
			CPUCores:    float64(plan.cpuCores),
			MemoryBytes: plan.memoryBytes,
			DiskBytes:   plan.diskBytes,
		})
		if err != nil {
			logger.Warn("Failed to enforce limits for database %s: %v", inst.ID, err)
			continue
		}
		if changed {
			logger.Info("Applied plan limits to database %s (%s): %d CPU, %d MiB memory", inst.ID, inst.Size, plan.cpuCores, plan.memoryBytes>>20)
		}
	}
}

// repairStoredDatabasePlan rewrites only the plan columns, so a status change
// racing with the sweep is not overwritten.
func (s *Service) repairStoredDatabasePlan(ctx context.Context, inst *database.DatabaseInstance, plan databasePlan) error {
	logger.Info("Database %s is size %q but stored %d CPU / %d MiB; correcting the record to the plan", inst.ID, inst.Size, inst.CPUCores, inst.MemoryBytes>>20)
	if err := database.DB.WithContext(ctx).Model(&database.DatabaseInstance{}).
		Where("id = ? AND deleted_at IS NULL", inst.ID).
		Updates(map[string]interface{}{
			"cpu_cores":       plan.cpuCores,
			"memory_bytes":    plan.memoryBytes,
			"disk_bytes":      plan.diskBytes,
			"max_connections": plan.maxConnections,
		}).Error; err != nil {
		return err
	}
	if database.RedisClient != nil {
		database.RedisClient.Delete(ctx, "database:"+inst.ID)
	}
	return nil
}
