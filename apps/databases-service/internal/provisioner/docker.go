package provisioner

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/moby/moby/api/types/container"

	"github.com/obiente/cloud/apps/shared/pkg/database"
	"github.com/obiente/cloud/apps/shared/pkg/docker"
	"github.com/obiente/cloud/apps/shared/pkg/logger"
)

// DockerProvisioner handles database provisioning using Docker
type DockerProvisioner struct {
	client *docker.Client

	// postgresSettled records containers whose PostgreSQL server settings have
	// been confirmed, so the periodic sweep does not exec into them again.
	postgresSettled sync.Map
	// postgresSuperusers caches the role each PostgreSQL container was
	// initialised with.
	postgresSuperusers sync.Map
}

// DatabaseConfig contains configuration for a new database
type DatabaseConfig struct {
	DatabaseID  string            // Unique database ID
	Type        DatabaseType      // PostgreSQL, MySQL, MongoDB, etc.
	Version     string            // Database engine version
	Username    string            // Admin username
	Password    string            // Admin password
	Port        int               // Internal port
	CPUCores    float64           // CPU cores
	MemoryBytes int64             // Memory in bytes
	DiskBytes   int64             // Disk space in bytes
	Metadata    map[string]string // Custom metadata/labels
}

// ProvisioningResult contains result information
type ProvisioningResult struct {
	ContainerID  string // Docker container ID
	Host         string // Internal hostname
	Port         int    // Exposed port
	Status       string // Current status
	NodeID       string // Docker node ID that owns the container
	NodeHostname string // Docker node hostname
	NodeIP       string // Public/reachable address reported by Docker
}

// DatabaseType enum
type DatabaseType int32

const (
	DatabaseType_UNSPECIFIED DatabaseType = 0
	DatabaseType_POSTGRESQL  DatabaseType = 1
	DatabaseType_MYSQL       DatabaseType = 2
	DatabaseType_MONGODB     DatabaseType = 3
	DatabaseType_REDIS       DatabaseType = 4
	DatabaseType_MARIADB     DatabaseType = 5
)

func (dt DatabaseType) String() string {
	switch dt {
	case DatabaseType_POSTGRESQL:
		return "postgresql"
	case DatabaseType_MYSQL:
		return "mysql"
	case DatabaseType_MONGODB:
		return "mongodb"
	case DatabaseType_REDIS:
		return "redis"
	case DatabaseType_MARIADB:
		return "mariadb"
	default:
		return "unknown"
	}
}

// NewDockerProvisioner creates a new Docker provisioner
func NewDockerProvisioner() (*DockerProvisioner, error) {
	dcli, err := docker.New()
	if err != nil {
		return nil, fmt.Errorf("failed to create docker client: %w", err)
	}

	return &DockerProvisioner{
		client: dcli,
	}, nil
}

// ProvisionDatabase creates and starts a new database container
func (p *DockerProvisioner) ProvisionDatabase(ctx context.Context, cfg *DatabaseConfig) (*ProvisioningResult, error) {
	logger.Info("Provisioning database: %s (type: %s)", cfg.DatabaseID, cfg.Type.String())

	node, err := p.client.CurrentNodeIdentity(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to determine database host node: %w", err)
	}

	// Get image and config for database type
	image := p.getImageForType(cfg.Type, cfg.Version)
	containerName := fmt.Sprintf("obiente-%s", cfg.DatabaseID)

	hostname := database.DefaultMyObienteCloudDomain(cfg.DatabaseID)

	// Get standard port for database type
	var standardPort int
	var entrypoint string
	switch cfg.Type {
	case DatabaseType_POSTGRESQL:
		standardPort = 5432
		entrypoint = "postgres"
	case DatabaseType_MYSQL, DatabaseType_MARIADB:
		standardPort = 3306
		entrypoint = "mysql"
	case DatabaseType_MONGODB:
		standardPort = 27017
		entrypoint = "mongodb"
	case DatabaseType_REDIS:
		standardPort = 6379
		entrypoint = "redis"
	default:
		standardPort = cfg.Port
		entrypoint = "database"
	}

	// Container labels for identification (proxy handles routing, not Traefik)
	labels := map[string]string{
		"cloud.obiente.service":     "database",
		"cloud.obiente.database_id": cfg.DatabaseID,
	}

	_ = entrypoint // No longer used for Traefik routing

	// Build environment variables for database initialization
	env := []string{}
	var cmd []string

	switch cfg.Type {
	case DatabaseType_POSTGRESQL:
		env = append(env,
			fmt.Sprintf("POSTGRES_USER=%s", cfg.Username),
			fmt.Sprintf("POSTGRES_PASSWORD=%s", cfg.Password),
			fmt.Sprintf("POSTGRES_DB=%s", cfg.DatabaseID),
		)
		cmd = []string{"postgres", "-c", fmt.Sprintf("temp_file_limit=%dkB", postgresTempFileLimitKB(cfg.DiskBytes))}
	case DatabaseType_MYSQL, DatabaseType_MARIADB:
		env = append(env,
			fmt.Sprintf("MYSQL_USER=%s", cfg.Username),
			fmt.Sprintf("MYSQL_PASSWORD=%s", cfg.Password),
			fmt.Sprintf("MYSQL_DATABASE=%s", cfg.DatabaseID),
			fmt.Sprintf("MYSQL_ROOT_PASSWORD=%s", cfg.Password),
		)
	case DatabaseType_MONGODB:
		env = append(env,
			fmt.Sprintf("MONGO_INITDB_ROOT_USERNAME=%s", cfg.Username),
			fmt.Sprintf("MONGO_INITDB_ROOT_PASSWORD=%s", cfg.Password),
			fmt.Sprintf("MONGO_INITDB_DATABASE=%s", cfg.DatabaseID),
		)
	case DatabaseType_REDIS:
		cmd = []string{"redis-server", "--requirepass", cfg.Password}
	}

	// Create container using docker client
	containerID, err := p.client.CreateContainer(ctx, &docker.ContainerConfig{
		Name:   containerName,
		Image:  image,
		Env:    env,
		Labels: labels,
		Cmd:    cmd,
		// Don't expose ports - Traefik will handle routing
		// PortBindings: nil,
		Networks:      []string{"obiente-databases"},
		RestartPolicy: "unless-stopped",
		NanoCPUs:      databaseNanoCPUs(cfg.CPUCores),
		MemoryBytes:   databaseMemoryLimit(cfg.MemoryBytes),
		PidsLimit:     databasePidsLimit,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create database container: %w", err)
	}

	// Start the container
	if err := p.client.StartContainer(ctx, containerID); err != nil {
		return nil, fmt.Errorf("failed to start database container: %w", err)
	}

	logger.Info("Database container provisioned: %s (ID: %s)", containerName, containerID)

	return &ProvisioningResult{
		ContainerID:  containerID,
		Host:         hostname,
		Port:         standardPort,
		Status:       "running",
		NodeID:       node.ID,
		NodeHostname: node.Hostname,
		NodeIP:       node.IP,
	}, nil
}

// Managed databases share a node with the control plane and with every other
// tenant. Without ceilings, a single runaway query can take all CPUs and fill
// the node's disk with sort spill files, which stalls the Docker daemon and
// takes unrelated services down with it.
const (
	defaultDatabaseCPUCores    = 1.0
	defaultDatabaseMemoryBytes = 2 << 30
	databasePidsLimit          = 2048

	minPostgresTempFileLimitKB = 256 << 10 // 256 MiB
	maxPostgresTempFileLimitKB = 4 << 20   // 4 GiB
)

func databaseNanoCPUs(cores float64) int64 {
	if cores <= 0 {
		cores = defaultDatabaseCPUCores
	}
	return int64(cores * 1e9)
}

func databaseMemoryLimit(bytes int64) int64 {
	if bytes <= 0 {
		return defaultDatabaseMemoryBytes
	}
	return bytes
}

// postgresTempFileLimitKB bounds the temporary files one backend may hold to a
// twentieth of the plan's disk. PostgreSQL has no limit by default, and temp
// files are not counted in the database size the platform bills and enforces.
func postgresTempFileLimitKB(diskBytes int64) int64 {
	limit := diskBytes / 20 / 1024
	if limit < minPostgresTempFileLimitKB {
		return minPostgresTempFileLimitKB
	}
	if limit > maxPostgresTempFileLimitKB {
		return maxPostgresTempFileLimitKB
	}
	return limit
}

// DeprovisionDatabase stops and removes a database container
func (p *DockerProvisioner) DeprovisionDatabase(ctx context.Context, containerID string) error {
	logger.Info("Deprovisioning database container: %s", containerID)

	// Stop container with timeout
	if err := p.client.StopContainer(ctx, containerID, 30*time.Second); err != nil {
		logger.Warn("Failed to stop container: %v", err)
		// Continue anyway
	}

	// Remove container
	if err := p.client.RemoveContainer(ctx, containerID, true); err != nil {
		return fmt.Errorf("failed to remove container: %w", err)
	}

	logger.Info("Database container removed: %s", containerID)
	return nil
}

// StartDatabase starts a stopped database container
func (p *DockerProvisioner) StartDatabase(ctx context.Context, containerID string) error {
	logger.Info("Starting database container: %s", containerID)
	if err := p.client.EnsureContainerNetwork(ctx, containerID, "obiente-databases"); err != nil {
		return err
	}
	return p.client.StartContainer(ctx, containerID)
}

// StopDatabase stops a running database container
func (p *DockerProvisioner) StopDatabase(ctx context.Context, containerID string) error {
	logger.Info("Stopping database container: %s", containerID)
	return p.client.StopContainer(ctx, containerID, 30*time.Second)
}

// RestartDatabase restarts a database container
func (p *DockerProvisioner) RestartDatabase(ctx context.Context, containerID string) error {
	logger.Info("Restarting database container: %s", containerID)
	if err := p.client.EnsureContainerNetwork(ctx, containerID, "obiente-databases"); err != nil {
		return err
	}
	return p.client.RestartContainer(ctx, containerID, 30*time.Second)
}

// ExecInDatabase runs a command inside a database container.
func (p *DockerProvisioner) ExecInDatabase(ctx context.Context, containerID string, cmd []string) (string, error) {
	return p.client.ContainerExecRun(ctx, containerID, cmd)
}

// ExecInDatabaseWithInput runs a command inside a database container and writes
// input to the command's stdin.
func (p *DockerProvisioner) ExecInDatabaseWithInput(ctx context.Context, containerID string, cmd []string, input []byte) (string, error) {
	return p.client.ContainerExecRunInput(ctx, containerID, cmd, input)
}

// ExecInDatabaseWithInputEnv runs a command inside a database container with
// stdin and environment variables.
func (p *DockerProvisioner) ExecInDatabaseWithInputEnv(ctx context.Context, containerID string, cmd []string, input []byte, env []string) (string, error) {
	return p.client.ContainerExecRunInputEnv(ctx, containerID, cmd, input, env)
}

// getImageForType returns the Docker image for a database type
func (p *DockerProvisioner) getImageForType(dbType DatabaseType, version string) string {
	if version == "" {
		version = "latest"
	}

	switch dbType {
	case DatabaseType_POSTGRESQL:
		return fmt.Sprintf("postgres:%s", version)
	case DatabaseType_MYSQL:
		return fmt.Sprintf("mysql:%s", version)
	case DatabaseType_MARIADB:
		return fmt.Sprintf("mariadb:%s", version)
	case DatabaseType_MONGODB:
		return fmt.Sprintf("mongo:%s", version)
	case DatabaseType_REDIS:
		return fmt.Sprintf("redis:%s", version)
	default:
		return "postgres:latest"
	}
}

// ReconcileContainer ensures an existing database container matches current config.
// This handles containers created before config changes (e.g. network migration).
func (p *DockerProvisioner) ReconcileContainer(ctx context.Context, containerID string, cfg *DatabaseConfig) error {
	inspect, err := p.client.ContainerInspect(ctx, containerID)
	if err != nil {
		return fmt.Errorf("failed to inspect container %s: %w", containerID, err)
	}

	desiredNetwork := "obiente-databases"
	desiredLabels := map[string]string{
		"cloud.obiente.service":     "database",
		"cloud.obiente.database_id": cfg.DatabaseID,
	}

	if err := p.client.EnsureContainerNetwork(ctx, containerID, desiredNetwork); err != nil {
		return err
	}

	// Check labels: log mismatches (labels can't be updated without recreating)
	if inspect.Config != nil {
		for k, desired := range desiredLabels {
			actual, exists := inspect.Config.Labels[k]
			if !exists || actual != desired {
				logger.Debug("Reconcile: container %s has stale label %s=%q (want %q) — will apply on next recreate", containerID, k, actual, desired)
			}
		}

		// Warn about old Traefik labels that should be removed
		for k := range inspect.Config.Labels {
			if len(k) > 8 && k[:8] == "traefik." {
				logger.Debug("Reconcile: container %s has obsolete Traefik label %s — will be removed on next recreate", containerID, k)
			}
		}
	}

	return nil
}

// EnforceLimits brings an existing database container in line with its plan.
// A container keeps the ceilings it was created with, so a database that was
// provisioned before limits existed, or whose plan changed since, has to be
// corrected in place. It reports whether anything was changed.
func (p *DockerProvisioner) EnforceLimits(ctx context.Context, containerID string, cfg *DatabaseConfig) (bool, error) {
	inspect, err := p.client.ContainerInspect(ctx, containerID)
	if err != nil {
		return false, fmt.Errorf("failed to inspect container %s: %w", containerID, err)
	}

	want := desiredResourceLimits(cfg)
	changed := false
	if inspect.HostConfig == nil || !resourceLimitsMatch(inspect.HostConfig.Resources, want) {
		if err := p.client.UpdateContainerResources(ctx, containerID, want.nanoCPUs, want.memoryBytes, want.pidsLimit); err != nil {
			return false, err
		}
		changed = true
	}

	if cfg.Type != DatabaseType_POSTGRESQL || inspect.Config == nil {
		return changed, nil
	}
	if inspect.State == nil || !inspect.State.Running {
		// The settings live in the data directory and need a running server.
		// The next sweep after the database starts applies them.
		return changed, nil
	}
	if _, settled := p.postgresSettled.Load(containerID); settled {
		return changed, nil
	}
	tempLimitKB := int64(0)
	if !commandSetsTempFileLimit(inspect.Config.Cmd) {
		tempLimitKB = postgresTempFileLimitKB(cfg.DiskBytes)
	}
	set, err := p.ensurePostgresGuards(ctx, containerID, containerEnvValue(inspect.Config.Env, "POSTGRES_USER"), tempLimitKB)
	if err != nil {
		return changed, err
	}
	p.postgresSettled.Store(containerID, struct{}{})
	return changed || set, nil
}

// postgresClientCheckInterval is how often a busy backend checks that its
// client is still connected. PostgreSQL does not check by default, so a query
// whose client timed out and disconnected keeps running to completion while
// the client retries on a new connection.
const postgresClientCheckInterval = "10s"

// ensurePostgresGuards applies server settings that keep one database from
// exhausting the node. Only PostgreSQL's unguarded defaults are replaced; a
// value that is already set, for example a tighter one chosen by an operator,
// is left alone. A tempLimitKB of zero leaves the temp file limit untouched.
func (p *DockerProvisioner) ensurePostgresGuards(ctx context.Context, containerID, superuser string, tempLimitKB int64) (bool, error) {
	if superuser == "" {
		superuser = "postgres"
	}
	psql := []string{"psql", "-X", "-At", "-v", "ON_ERROR_STOP=1", "-U", superuser, "-d", "postgres"}
	show := func(setting string) (string, error) {
		value, err := p.client.ContainerExecRun(ctx, containerID, append(append([]string{}, psql...), "-c", "SHOW "+setting))
		return strings.TrimSpace(value), err
	}

	var statements []string
	setTempLimit, setClientCheck := false, false
	if tempLimitKB > 0 {
		current, err := show("temp_file_limit")
		if err != nil {
			return false, fmt.Errorf("failed to read temp_file_limit: %w", err)
		}
		if current == "-1" {
			statements = append(statements, fmt.Sprintf("ALTER SYSTEM SET temp_file_limit = '%dkB'", tempLimitKB))
			setTempLimit = true
		}
	}
	// Servers before PostgreSQL 14 do not have the setting and report an error.
	if current, err := show("client_connection_check_interval"); err == nil && current == "0" {
		statements = append(statements, fmt.Sprintf("ALTER SYSTEM SET client_connection_check_interval = '%s'", postgresClientCheckInterval))
		setClientCheck = true
	}
	if len(statements) == 0 {
		return false, nil
	}

	args := append([]string{}, psql...)
	for _, statement := range append(statements, "SELECT pg_reload_conf()") {
		args = append(args, "-c", statement)
	}
	if _, err := p.client.ContainerExecRun(ctx, containerID, args); err != nil {
		return false, fmt.Errorf("failed to apply server settings: %w", err)
	}
	// pg_reload_conf only reports that the reload signal was sent. The caller
	// stops revisiting a container once this returns without error, so the
	// settings are read back first.
	if err := awaitPostgresGuards(ctx, show, setTempLimit, setClientCheck, postgresReloadCheckDelay); err != nil {
		return true, err
	}
	return true, nil
}

const (
	postgresReloadChecks     = 6
	postgresReloadCheckDelay = 500 * time.Millisecond
)

// awaitPostgresGuards waits for a configuration reload to reach new sessions
// and fails when a guard that was just written is still at its unguarded default.
func awaitPostgresGuards(ctx context.Context, show func(string) (string, error), tempLimit, clientCheck bool, delay time.Duration) error {
	pending := ""
	for attempt := 0; attempt < postgresReloadChecks; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(delay):
			}
		}
		if pending = postgresGuardPending(show, tempLimit, clientCheck); pending == "" {
			return nil
		}
	}
	return fmt.Errorf("%s was written but is not in effect", pending)
}

// postgresGuardPending names a guard that is still at its unguarded default.
func postgresGuardPending(show func(string) (string, error), tempLimit, clientCheck bool) string {
	if tempLimit {
		if value, err := show("temp_file_limit"); err != nil || value == "-1" {
			return "temp_file_limit"
		}
	}
	if clientCheck {
		if value, err := show("client_connection_check_interval"); err != nil || value == "0" {
			return "client_connection_check_interval"
		}
	}
	return ""
}

// LocalContainerStates returns the runtime state of every managed database
// container on this node, keyed by container ID.
func (p *DockerProvisioner) LocalContainerStates(ctx context.Context) (map[string]string, error) {
	return p.client.ManagedDatabaseContainerStates(ctx)
}

type resourceLimits struct {
	nanoCPUs    int64
	memoryBytes int64
	pidsLimit   int64
}

func desiredResourceLimits(cfg *DatabaseConfig) resourceLimits {
	return resourceLimits{
		nanoCPUs:    databaseNanoCPUs(cfg.CPUCores),
		memoryBytes: databaseMemoryLimit(cfg.MemoryBytes),
		pidsLimit:   databasePidsLimit,
	}
}

func resourceLimitsMatch(current container.Resources, want resourceLimits) bool {
	if current.NanoCPUs != want.nanoCPUs {
		return false
	}
	if current.Memory != want.memoryBytes || current.MemorySwap != want.memoryBytes {
		return false
	}
	return current.PidsLimit != nil && *current.PidsLimit == want.pidsLimit
}

// commandSetsTempFileLimit reports whether the container was started with the
// limit on its command line, which is how new databases get it.
func commandSetsTempFileLimit(cmd []string) bool {
	for _, arg := range cmd {
		if strings.HasPrefix(strings.TrimSpace(arg), "temp_file_limit=") {
			return true
		}
	}
	return false
}

func containerEnvValue(env []string, key string) string {
	prefix := key + "="
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			return strings.TrimPrefix(entry, prefix)
		}
	}
	return ""
}

// Close closes the Docker client
func (p *DockerProvisioner) Close() error {
	if p.client != nil {
		return p.client.Close()
	}
	return nil
}

// ExecStream transfers backup data without buffering the dump in service memory.
func (p *DockerProvisioner) ExecStream(ctx context.Context, id string, cmd []string, input io.Reader, output io.Writer, env []string) error {
	return p.client.ContainerExecStream(ctx, id, cmd, input, output, env)
}
