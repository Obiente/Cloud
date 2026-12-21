package databases

import (
	"context"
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

	// Temporary files grow within seconds, so their budget is checked far more
	// often than the limits that only change with the plan.
	tempBudgetInterval = 30 * time.Second
	tempBudgetTimeout  = 20 * time.Second
)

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
		ticker := time.NewTicker(tempBudgetInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.enforceTempBudgets(ctx)
			}
		}
	}()
}

// enforceTempBudgets keeps the temporary files of each PostgreSQL database on
// this node within its plan's budget. The per-session limit cannot do that on
// its own: many sessions that each stay under it can still fill the disk.
func (s *Service) enforceTempBudgets(ctx context.Context) {
	sweepCtx, cancel := context.WithTimeout(ctx, tempBudgetTimeout)
	defer cancel()

	localContainers, err := s.provisioner.LocalContainerStates(sweepCtx)
	if err != nil {
		logger.Debug("Temporary file budget check skipped: %v", err)
		return
	}
	running := false
	for _, state := range localContainers {
		if state == "running" {
			running = true
			break
		}
	}
	if !running {
		return
	}

	var instances []database.DatabaseInstance
	if err := database.DB.WithContext(sweepCtx).
		Where("deleted_at IS NULL AND type = ? AND instance_id IS NOT NULL AND instance_id <> ''", int32(provisioner.DatabaseType_POSTGRESQL)).
		Find(&instances).Error; err != nil {
		logger.Debug("Temporary file budget check skipped: %v", err)
		return
	}

	for i := range instances {
		inst := &instances[i]
		if localContainers[*inst.InstanceID] != "running" {
			continue
		}
		plan, _ := effectiveDatabasePlan(inst)
		ended, usedBytes, err := s.provisioner.EnforcePostgresTempBudget(sweepCtx, *inst.InstanceID, plan.diskBytes)
		if err != nil {
			logger.Debug("Temporary file budget check failed for database %s: %v", inst.ID, err)
			continue
		}
		if ended > 0 {
			logger.Warn("Database %s held %d MiB of temporary files across its sessions; ended the %d largest to return it to its budget", inst.ID, usedBytes>>20, ended)
		}
	}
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
