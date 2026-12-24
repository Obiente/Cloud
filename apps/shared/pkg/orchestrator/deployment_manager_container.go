package orchestrator

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	containerpath "path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/containerd/errdefs"
	"github.com/mattn/go-shellwords"

	"github.com/obiente/cloud/apps/shared/pkg/database"
	"github.com/obiente/cloud/apps/shared/pkg/logger"
	"github.com/obiente/cloud/apps/shared/pkg/platform"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
	"golang.org/x/sys/unix"
)

type swarmConvergedTask struct {
	ServiceID   string
	TaskID      string
	ContainerID string
}

type swarmServiceRunPolicy struct {
	desiredReplicas    int64
	desiredCompletions int64
	job                bool
	global             bool
	restartNone        bool
	restartOnFailure   bool
	restartAny         bool
	restartMaxAttempts int64
	restartDelay       time.Duration
	restartWindow      time.Duration
}

type swarmTaskSummary struct {
	active         bool
	progressing    bool
	running        int64
	completed      bool
	completedCount int64
	failed         bool
	failedAttempts int64
}

// Container operations for deployments

const (
	swarmMemoryReservationDivisor = int64(20)                // 5% of the memory limit
	swarmMinMemoryReservation     = int64(32 * 1024 * 1024)  // 32MiB
	swarmMaxMemoryReservation     = int64(128 * 1024 * 1024) // 128MiB

	swarmCPUReservationFraction = 0.025 // 2.5% of the CPU limit
	swarmMinCPUReservation      = 0.01
	swarmMaxCPUReservation      = 0.10
)

const deploymentVolumeRoot = "/var/lib/obiente/volumes"

type volumeRootState struct {
	existed bool
	mode    os.FileMode
}

type volumeRootPreparation struct {
	states           map[string]volumeRootState
	paths            []string
	deferredReadOnly []string
	releaseLock      func()
	releaseOnce      sync.Once
}

func (preparation *volumeRootPreparation) Rollback() error {
	return preparation.rollbackAndFinalize(nil)
}

// rollbackAndFinalize keeps the per-deployment lock held while finalize runs.
// Callers use this when cleanup changes durable ownership state that a waiting
// deployment must not observe between filesystem rollback and lock release.
func (preparation *volumeRootPreparation) rollbackAndFinalize(finalize func() error) error {
	if preparation == nil {
		if finalize != nil {
			return finalize()
		}
		return nil
	}
	defer preparation.release()
	rollbackErr := rollbackVolumeRootStates(preparation.states, preparation.paths)
	var finalizeErr error
	if finalize != nil {
		finalizeErr = finalize()
	}
	return errors.Join(rollbackErr, finalizeErr)
}

func (preparation *volumeRootPreparation) ApplyDeferredReadOnly() error {
	if preparation == nil {
		return nil
	}
	defer preparation.release()
	for _, path := range preparation.deferredReadOnly {
		if err := ensureReadOnlyBindDir(path); err != nil {
			return fmt.Errorf("restrict read-only volume directory %s: %w", path, err)
		}
	}
	preparation.deferredReadOnly = nil
	return nil
}

func (preparation *volumeRootPreparation) Commit() {
	if preparation != nil {
		preparation.release()
	}
}

func (preparation *volumeRootPreparation) HasExistingRoots() bool {
	if preparation == nil {
		return false
	}
	for _, state := range preparation.states {
		if state.existed {
			return true
		}
	}
	return false
}

func (preparation *volumeRootPreparation) release() {
	if preparation == nil || preparation.releaseLock == nil {
		return
	}
	preparation.releaseOnce.Do(preparation.releaseLock)
}

var deploymentVolumeLockRoot = "/var/lib/obiente/volume-locks"
var deploymentVolumeLockFallbackRoots = []string{
	"/var/obiente/tmp/volume-locks",
	filepath.Join(os.TempDir(), "obiente-volume-locks"),
}

func openDeploymentVolumeLock(deploymentID string) (int, error) {
	lockRoots := make([]string, 0, 1+len(deploymentVolumeLockFallbackRoots))
	lockRoots = append(lockRoots, deploymentVolumeLockRoot)
	lockRoots = append(lockRoots, deploymentVolumeLockFallbackRoots...)

	var openErrors []error
	for _, lockRoot := range lockRoots {
		if err := os.MkdirAll(lockRoot, 0o755); err != nil {
			openErrors = append(openErrors, fmt.Errorf("create %s: %w", lockRoot, err))
			continue
		}
		lockPath := filepath.Join(lockRoot, deploymentID+".lock")
		fd, err := unix.Open(lockPath, unix.O_RDWR|unix.O_CREAT|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0o600)
		if err != nil {
			openErrors = append(openErrors, fmt.Errorf("open %s: %w", lockPath, err))
			continue
		}
		return fd, nil
	}

	return -1, errors.Join(openErrors...)
}

func acquireDeploymentVolumeLock(ctx context.Context, deploymentID string) (func(), error) {
	if deploymentID == "" || sanitizeVolumeName(deploymentID) != deploymentID {
		return nil, fmt.Errorf("invalid deployment ID for volume lock")
	}
	fd, err := openDeploymentVolumeLock(deploymentID)
	if err != nil {
		return nil, fmt.Errorf("open deployment volume lock in a writable root: %w", err)
	}

	for {
		err = unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EAGAIN) {
			_ = unix.Close(fd)
			return nil, fmt.Errorf("lock deployment volumes: %w", err)
		}
		timer := time.NewTimer(50 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			_ = unix.Close(fd)
			return nil, ctx.Err()
		case <-timer.C:
		}
	}

	var once sync.Once
	return func() {
		once.Do(func() {
			_ = unix.Flock(fd, unix.LOCK_UN)
			_ = unix.Close(fd)
		})
	}, nil
}

func snapshotVolumeRootState(path string) (volumeRootState, error) {
	mode, err := secureDirectoryMode(path)
	if err == nil {
		return volumeRootState{
			existed: true,
			mode:    mode,
		}, nil
	}
	if !errors.Is(err, unix.ENOENT) {
		return volumeRootState{}, err
	}
	return volumeRootState{}, nil
}

func secureOpenDirectory(path string, create bool) (int, error) {
	cleaned := filepath.Clean(path)
	if !filepath.IsAbs(cleaned) {
		return -1, fmt.Errorf("directory path %q is not absolute", path)
	}
	currentFD, err := unix.Open(string(filepath.Separator), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	if cleaned == string(filepath.Separator) {
		return currentFD, nil
	}

	for _, component := range strings.Split(strings.TrimPrefix(cleaned, string(filepath.Separator)), string(filepath.Separator)) {
		if component == "" || component == "." || component == ".." {
			unix.Close(currentFD)
			return -1, fmt.Errorf("directory path %q contains an unsafe component", path)
		}
		nextFD, openErr := unix.Openat(currentFD, component, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		if errors.Is(openErr, unix.ENOENT) && create {
			if mkdirErr := unix.Mkdirat(currentFD, component, 0o755); mkdirErr != nil && !errors.Is(mkdirErr, unix.EEXIST) {
				unix.Close(currentFD)
				return -1, mkdirErr
			}
			nextFD, openErr = unix.Openat(currentFD, component, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		}
		if openErr != nil {
			unix.Close(currentFD)
			return -1, fmt.Errorf("open directory component %q without following symlinks: %w", component, openErr)
		}
		unix.Close(currentFD)
		currentFD = nextFD
	}
	return currentFD, nil
}

func fileModeFromUnix(mode uint32) os.FileMode {
	result := os.FileMode(mode & 0o777)
	if mode&unix.S_ISUID != 0 {
		result |= os.ModeSetuid
	}
	if mode&unix.S_ISGID != 0 {
		result |= os.ModeSetgid
	}
	if mode&unix.S_ISVTX != 0 {
		result |= os.ModeSticky
	}
	return result
}

func unixModeFromFileMode(mode os.FileMode) uint32 {
	result := uint32(mode.Perm())
	if mode&os.ModeSetuid != 0 {
		result |= unix.S_ISUID
	}
	if mode&os.ModeSetgid != 0 {
		result |= unix.S_ISGID
	}
	if mode&os.ModeSticky != 0 {
		result |= unix.S_ISVTX
	}
	return result
}

func secureDirectoryMode(path string) (os.FileMode, error) {
	fd, err := secureOpenDirectory(path, false)
	if err != nil {
		return 0, err
	}
	defer unix.Close(fd)
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return 0, err
	}
	return fileModeFromUnix(stat.Mode), nil
}

func secureChmodDirectory(path string, mode os.FileMode, create bool) error {
	fd, err := secureOpenDirectory(path, create)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	return unix.Fchmod(fd, unixModeFromFileMode(mode))
}

func secureEnsureDirectory(path string) error {
	fd, err := secureOpenDirectory(path, true)
	if err != nil {
		return err
	}
	return unix.Close(fd)
}

func secureRemoveEmptyDirectory(path string) error {
	cleaned := filepath.Clean(path)
	parentFD, err := secureOpenDirectory(filepath.Dir(cleaned), false)
	if err != nil {
		return err
	}
	defer unix.Close(parentFD)
	return unix.Unlinkat(parentFD, filepath.Base(cleaned), unix.AT_REMOVEDIR)
}

func sanitizedVolumeMounts(deploymentID string, volumes []DeploymentVolume) ([]string, []string, error) {
	return sanitizedVolumeMountsAt(deploymentVolumeRoot, deploymentID, volumes)
}

func preparedSanitizedVolumeMounts(ctx context.Context, deploymentID string, volumes []DeploymentVolume) ([]string, []string, *volumeRootPreparation, error) {
	release, err := acquireDeploymentVolumeLock(ctx, deploymentID)
	if err != nil {
		return nil, nil, nil, err
	}
	binds, mountFlags, preparation, err := preparedSanitizedVolumeMountsAt(deploymentVolumeRoot, deploymentID, volumes)
	if err != nil {
		release()
		return nil, nil, nil, err
	}
	if len(preparation.paths) == 0 {
		release()
	} else {
		preparation.releaseLock = release
	}
	return binds, mountFlags, preparation, nil
}

func sanitizedVolumeMountsAt(volumeRoot, deploymentID string, volumes []DeploymentVolume) ([]string, []string, error) {
	binds, mountFlags, preparation, err := preparedSanitizedVolumeMountsAt(volumeRoot, deploymentID, volumes)
	if err != nil {
		return nil, nil, err
	}
	if err := preparation.ApplyDeferredReadOnly(); err != nil {
		if rollbackErr := preparation.Rollback(); rollbackErr != nil {
			return nil, nil, fmt.Errorf("%w; restore previous volume permissions: %v", err, rollbackErr)
		}
		return nil, nil, err
	}
	return binds, mountFlags, nil
}

func preparedSanitizedVolumeMountsAt(volumeRoot, deploymentID string, volumes []DeploymentVolume) ([]string, []string, *volumeRootPreparation, error) {
	binds := make([]string, 0, len(volumes))
	mountFlags := make([]string, 0, len(volumes))
	writablePaths := make(map[string]bool, len(volumes))
	for _, volume := range volumes {
		name := sanitizeVolumeName(volume.Name)
		if name == "" || sanitizeContainerMountPath(volume.MountPath) == "" {
			continue
		}
		hostPath := filepath.Join(volumeRoot, deploymentID, name)
		if !volume.ReadOnly {
			writablePaths[hostPath] = true
		} else if _, exists := writablePaths[hostPath]; !exists {
			writablePaths[hostPath] = false
		}
	}

	originalStates := make(map[string]volumeRootState, len(writablePaths))
	for hostPath := range writablePaths {
		state, err := snapshotVolumeRootState(hostPath)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("inspect volume directory %s: %w", hostPath, err)
		}
		originalStates[hostPath] = state
	}

	preparedPaths := make(map[string]struct{}, len(writablePaths))
	preparedOrder := make([]string, 0, len(writablePaths))
	deferredReadOnly := make([]string, 0, len(writablePaths))
	for _, volume := range volumes {
		name := sanitizeVolumeName(volume.Name)
		mountPath := sanitizeContainerMountPath(volume.MountPath)
		if name == "" || mountPath == "" {
			continue
		}

		hostPath := filepath.Join(volumeRoot, deploymentID, name)
		if _, prepared := preparedPaths[hostPath]; !prepared {
			preparedOrder = append(preparedOrder, hostPath)
			var err error
			if writablePaths[hostPath] {
				err = ensureWritableBindDir(hostPath)
			} else {
				err = secureEnsureDirectory(hostPath)
				deferredReadOnly = append(deferredReadOnly, hostPath)
			}
			if err != nil {
				if rollbackErr := rollbackVolumeRootStates(originalStates, preparedOrder); rollbackErr != nil {
					return nil, nil, nil, fmt.Errorf("prepare volume directory %s: %w; restore previous volume permissions: %v", hostPath, err, rollbackErr)
				}
				return nil, nil, nil, fmt.Errorf("prepare volume directory %s: %w", hostPath, err)
			}
			preparedPaths[hostPath] = struct{}{}
		}

		bind := fmt.Sprintf("%s:%s", hostPath, mountPath)
		mountFlag := fmt.Sprintf("type=bind,src=%s,dst=%s", hostPath, mountPath)
		if volume.ReadOnly {
			bind += ":ro"
			mountFlag += ",readonly"
		}
		binds = append(binds, bind)
		mountFlags = append(mountFlags, mountFlag)
	}
	return binds, mountFlags, &volumeRootPreparation{
		states:           originalStates,
		paths:            preparedOrder,
		deferredReadOnly: deferredReadOnly,
	}, nil
}

func rollbackVolumeRootStates(states map[string]volumeRootState, paths []string) error {
	rollbackErrors := make([]error, 0)
	for i := len(paths) - 1; i >= 0; i-- {
		path := paths[i]
		state := states[path]
		if state.existed {
			if err := secureChmodDirectory(path, state.mode, false); err != nil {
				rollbackErrors = append(rollbackErrors, fmt.Errorf("restore mode for %s: %w", path, err))
			}
			continue
		}
		// A path created by this preflight has not been mounted yet. Remove it
		// only if it is still empty, preserving any concurrently created data.
		if err := secureRemoveEmptyDirectory(path); err != nil && !errors.Is(err, unix.ENOENT) {
			rollbackErrors = append(rollbackErrors, fmt.Errorf("remove newly created root %s: %w", path, err))
		}
	}
	return errors.Join(rollbackErrors...)
}

func sanitizeVolumeName(name string) string {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 64 || name == "." || name == ".." {
		return ""
	}
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			continue
		}
		return ""
	}
	return name
}

func sanitizeContainerMountPath(mountPath string) string {
	mountPath = strings.TrimSpace(mountPath)
	if mountPath == "" || !strings.HasPrefix(mountPath, "/") || strings.Contains(mountPath, "\x00") || strings.Contains(mountPath, ":") {
		return ""
	}
	cleaned := containerpath.Clean(mountPath)
	if cleaned == "/" || cleaned == "." ||
		cleaned == "/proc" || strings.HasPrefix(cleaned, "/proc/") ||
		cleaned == "/sys" || strings.HasPrefix(cleaned, "/sys/") ||
		cleaned == "/dev" || strings.HasPrefix(cleaned, "/dev/") ||
		cleaned == "/var/run/docker.sock" || cleaned == "/run/docker.sock" {
		return ""
	}
	return cleaned
}

func existingSwarmServiceMountTargets(ctx context.Context, serviceName string) []string {
	cmd := exec.CommandContext(ctx, "docker", "service", "inspect", "--format", "{{json .Spec.TaskTemplate.ContainerSpec.Mounts}}", serviceName)
	output, err := cmd.Output()
	if err != nil {
		logger.Debug("[DeploymentManager] Failed to inspect mounts for service %s: %v", serviceName, err)
		return nil
	}
	var mounts []struct {
		Target string `json:"Target"`
		Source string `json:"Source"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(output), &mounts); err != nil {
		logger.Debug("[DeploymentManager] Failed to parse mounts for service %s: %v", serviceName, err)
		return nil
	}
	obienteVolumePrefix := filepath.Join("/var/lib/obiente/volumes")
	targets := make([]string, 0, len(mounts))
	for _, mount := range mounts {
		if mount.Target != "" && strings.HasPrefix(mount.Source, obienteVolumePrefix) {
			targets = append(targets, mount.Target)
		}
	}
	return targets
}

func existingSwarmServiceEnvNames(ctx context.Context, serviceName string) []string {
	cmd := exec.CommandContext(ctx, "docker", "service", "inspect", "--format", "{{json .Spec.TaskTemplate.ContainerSpec.Env}}", serviceName)
	output, err := cmd.Output()
	if err != nil {
		logger.Debug("[DeploymentManager] Failed to inspect env for service %s: %v", serviceName, err)
		return nil
	}
	return parseSwarmServiceEnvNames(output)
}

func existingSwarmServiceLabels(ctx context.Context, serviceName string) (map[string]string, error) {
	cmd := exec.CommandContext(ctx, "docker", "service", "inspect", "--format", "{{json .Spec.Labels}}", serviceName)
	output, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("inspect service labels: %w", err)
	}
	labels := make(map[string]string)
	if err := json.Unmarshal(bytes.TrimSpace(output), &labels); err != nil {
		return nil, fmt.Errorf("decode service labels: %w", err)
	}
	return labels, nil
}

func existingSwarmServiceNetworkNames(ctx context.Context, serviceName string) ([]string, error) {
	cmd := exec.CommandContext(ctx, "docker", "service", "inspect", "--format", "{{json .Spec.TaskTemplate.Networks}}", serviceName)
	output, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("inspect service networks: %w", err)
	}
	var attachments []struct {
		Target string `json:"Target"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(output), &attachments); err != nil {
		return nil, fmt.Errorf("decode service networks: %w", err)
	}
	names := make([]string, 0, len(attachments))
	for _, attachment := range attachments {
		if strings.TrimSpace(attachment.Target) == "" {
			return nil, fmt.Errorf("service network attachment has no target")
		}
		inspect := exec.CommandContext(ctx, "docker", "network", "inspect", "--format", "{{.Name}}", attachment.Target)
		name, inspectErr := inspect.Output()
		if inspectErr != nil {
			return nil, fmt.Errorf("inspect service network %s: %w", attachment.Target, inspectErr)
		}
		networkName := strings.TrimSpace(string(name))
		if networkName == "" {
			return nil, fmt.Errorf("service network %s has no name", attachment.Target)
		}
		names = append(names, networkName)
	}
	return names, nil
}

func existingSwarmServiceConstraints(ctx context.Context, serviceName string) ([]string, error) {
	cmd := exec.CommandContext(ctx, "docker", "service", "inspect", "--format", "{{json .Spec.TaskTemplate.Placement.Constraints}}", serviceName)
	output, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("inspect service placement constraints: %w", err)
	}
	var constraints []string
	if err := json.Unmarshal(bytes.TrimSpace(output), &constraints); err != nil {
		return nil, fmt.Errorf("decode service placement constraints: %w", err)
	}
	return constraints, nil
}

func isMissingSwarmServiceOutput(output string) bool {
	normalized := strings.ToLower(strings.TrimSpace(output))
	return strings.Contains(normalized, "no such service") || strings.Contains(normalized, "service not found")
}

func swarmServiceRuntimeFingerprint(ctx context.Context, serviceName string, allowMissing bool) (string, error) {
	cmd := exec.CommandContext(ctx, "docker", "service", "inspect", serviceName, "--format", "{{.ID}}\t{{.Version.Index}}")
	output, err := cmd.CombinedOutput()
	if err != nil {
		if allowMissing && isMissingSwarmServiceOutput(string(output)) {
			return "", nil
		}
		return "", fmt.Errorf("inspect Swarm service runtime: %w (%s)", err, strings.TrimSpace(string(output)))
	}
	return strings.TrimSpace(string(output)), nil
}

func isSwarmNodeIDConstraint(constraint string) bool {
	normalized := strings.ReplaceAll(strings.TrimSpace(constraint), " ", "")
	return strings.HasPrefix(normalized, "node.id==")
}

func excludesSwarmNodeID(constraint, nodeID string) bool {
	key, operator, value, ok := parseSwarmPlacementConstraint(constraint)
	if !ok || key != "node.id" {
		return false
	}
	nodeID = strings.TrimSpace(nodeID)
	return (operator == "==" && value != nodeID) || (operator == "!=" && value == nodeID)
}

func parseSwarmPlacementConstraint(constraint string) (key, operator, value string, ok bool) {
	constraint = strings.TrimSpace(constraint)
	for _, candidate := range []string{"==", "!="} {
		before, after, found := strings.Cut(constraint, candidate)
		if found && strings.TrimSpace(before) != "" && strings.TrimSpace(after) != "" {
			return strings.TrimSpace(before), candidate, strings.TrimSpace(after), true
		}
	}
	return "", "", "", false
}

func validateSwarmConstraintForPinnedNode(constraint, nodeID string) error {
	key, _, _, ok := parseSwarmPlacementConstraint(constraint)
	if !ok {
		return fmt.Errorf("cannot validate placement constraint %q against required local-volume node %s", constraint, strings.TrimSpace(nodeID))
	}
	if key != "node.id" {
		return fmt.Errorf("cannot validate placement constraint %q against required local-volume node %s", constraint, strings.TrimSpace(nodeID))
	}
	if excludesSwarmNodeID(constraint, nodeID) {
		return fmt.Errorf("placement constraint %q excludes required local-volume node %s", constraint, strings.TrimSpace(nodeID))
	}
	return nil
}

func swarmNodePlacementUpdateArgs(existing []string, nodeID string, hasLocalBinds bool) ([]string, error) {
	args := make([]string, 0, 4)
	for _, constraint := range existing {
		if hasLocalBinds {
			if err := validateSwarmConstraintForPinnedNode(constraint, nodeID); err != nil {
				return nil, err
			}
		}
		if isSwarmNodeIDConstraint(constraint) {
			args = append(args, "--constraint-rm", constraint)
		}
	}
	if hasLocalBinds && strings.TrimSpace(nodeID) != "" {
		args = append(args, "--constraint-add", fmt.Sprintf("node.id==%s", strings.TrimSpace(nodeID)))
	}
	return args, nil
}

func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func swarmServiceNetworkUpdateArgs(existingNetworks []string, desiredNetwork string) []string {
	args := make([]string, 0, 2+2*len(existingNetworks))
	if !containsString(existingNetworks, desiredNetwork) {
		args = append(args, "--network-add", desiredNetwork)
	}
	removed := make(map[string]struct{}, len(existingNetworks))
	for _, existingNetwork := range existingNetworks {
		if existingNetwork == desiredNetwork {
			continue
		}
		if _, exists := removed[existingNetwork]; exists {
			continue
		}
		removed[existingNetwork] = struct{}{}
		args = append(args, "--network-rm", existingNetwork)
	}
	return args
}

func existingSwarmServiceUsesPlatformHealthcheck(ctx context.Context, serviceName string) bool {
	cmd := exec.CommandContext(ctx, "docker", "service", "inspect", "--format", `{{index .Spec.Labels "cloud.obiente.healthcheck_source"}}	{{json .Spec.TaskTemplate.ContainerSpec.Healthcheck.Test}}`, serviceName)
	output, err := cmd.Output()
	if err != nil {
		logger.Debug("[DeploymentManager] Failed to inspect health check for service %s: %v", serviceName, err)
		return false
	}
	parts := strings.SplitN(strings.TrimSpace(string(output)), "\t", 2)
	if len(parts) < 2 {
		return false
	}
	var test []string
	if err := json.Unmarshal([]byte(parts[1]), &test); err != nil {
		return false
	}
	return isPlatformManagedHealthcheck(strings.TrimSpace(parts[0]), test)
}

func isPlatformManagedHealthcheck(source string, test []string) bool {
	if source == "platform" {
		return true
	}
	command := strings.ToLower(strings.Join(test, " "))
	legacyOrGeneratedMarkers := []string{
		"healthcheck_port=",
		"healthcheck_url=",
		"apk add --no-cache netcat",
		"apt-get install -y -qq netcat",
		"nc -z localhost",
	}
	for _, marker := range legacyOrGeneratedMarkers {
		if strings.Contains(command, marker) {
			return true
		}
	}
	return false
}

func parseSwarmServiceEnvNames(output []byte) []string {
	var env []string
	if err := json.Unmarshal(bytes.TrimSpace(output), &env); err != nil {
		return nil
	}
	names := make([]string, 0, len(env))
	seen := make(map[string]struct{}, len(env))
	for _, entry := range env {
		name, _, ok := strings.Cut(entry, "=")
		name = strings.TrimSpace(name)
		if !ok || name == "" {
			continue
		}
		if _, exists := seen[name]; exists {
			continue
		}
		seen[name] = struct{}{}
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func swarmEnvUpdateArgs(existingEnvNames []string, desiredEnv []string) []string {
	desiredNames := make(map[string]struct{}, len(desiredEnv))
	for _, entry := range desiredEnv {
		name, _, ok := strings.Cut(entry, "=")
		if ok && name != "" {
			desiredNames[name] = struct{}{}
		}
	}

	args := make([]string, 0, len(existingEnvNames)*2+len(desiredEnv)*2)
	for _, name := range existingEnvNames {
		if _, keep := desiredNames[name]; !keep {
			args = append(args, "--env-rm", name)
		}
	}
	for _, entry := range desiredEnv {
		args = append(args, "--env-add", entry)
	}
	return args
}

func swarmServiceLabelUpdateArgs(existingLabels, desiredLabels map[string]string) []string {
	staleKeys := make([]string, 0)
	for key := range existingLabels {
		if !isPlatformManagedServiceLabel(key) {
			continue
		}
		if _, keep := desiredLabels[key]; !keep {
			staleKeys = append(staleKeys, key)
		}
	}
	sort.Strings(staleKeys)

	desiredKeys := make([]string, 0, len(desiredLabels))
	for key := range desiredLabels {
		desiredKeys = append(desiredKeys, key)
	}
	sort.Strings(desiredKeys)

	args := make([]string, 0, 2*(len(staleKeys)+len(desiredKeys)))
	for _, key := range staleKeys {
		args = append(args, "--label-rm", key)
	}
	for _, key := range desiredKeys {
		args = append(args, "--label-add", fmt.Sprintf("%s=%s", key, desiredLabels[key]))
	}
	return args
}

func isPlatformManagedServiceLabel(key string) bool {
	// Health-check ownership has its own state machine later in the update and
	// may intentionally be preserved when the image supplies the check.
	if key == "cloud.obiente.healthcheck_source" {
		return false
	}
	return strings.HasPrefix(key, "cloud.obiente.") || strings.HasPrefix(key, "traefik.")
}

func swarmMemoryReservation(limitBytes int64) int64 {
	if limitBytes <= 0 {
		return 0
	}

	reservation := limitBytes / swarmMemoryReservationDivisor
	if reservation < swarmMinMemoryReservation {
		return swarmMinMemoryReservation
	}
	if reservation > swarmMaxMemoryReservation {
		return swarmMaxMemoryReservation
	}
	return reservation
}

func swarmCPUReservation(limitCores float64) float64 {
	if limitCores <= 0 {
		return 0
	}

	reservation := limitCores * swarmCPUReservationFraction
	if reservation < swarmMinCPUReservation {
		return swarmMinCPUReservation
	}
	if reservation > swarmMaxCPUReservation {
		return swarmMaxCPUReservation
	}
	return reservation
}

func swarmDisableHealthcheckArgs() []string {
	// Docker service health checks are disabled with a flag, not with
	// "--health-cmd NONE". The latter becomes CMD-SHELL "NONE" and fails at
	// runtime with "/bin/sh: NONE: not found".
	return []string{"--no-healthcheck"}
}

func swarmRestoreImageHealthcheckArgs() []string {
	// An empty command and zero-valued timing fields remove the service-level
	// override. The engine can then inherit the health check from the image.
	return []string{
		"--health-cmd", "",
		"--health-interval", "0s",
		"--health-timeout", "0s",
		"--health-retries", "0",
		"--health-start-period", "0s",
	}
}

func safeHealthcheckPath(rawPath string) string {
	rawPath = strings.TrimSpace(rawPath)
	if rawPath == "" || len(rawPath) > 2048 || !strings.HasPrefix(rawPath, "/") || strings.Contains(rawPath, "\x00") {
		return "/"
	}
	for _, r := range rawPath {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			r == '/' || r == '.' || r == '-' || r == '_' || r == '~' || r == '%' {
			continue
		}
		return "/"
	}
	return rawPath
}

func httpHealthcheckCommand(port int, rawPath string, expectedStatus int) string {
	path := safeHealthcheckPath(rawPath)
	return fmt.Sprintf(`sh -c 'url=http://127.0.0.1:%d%s; expected=%d; if command -v curl >/dev/null 2>&1; then status=$(curl -sS -o /dev/null -w "%%{http_code}" "$url") || exit 1; [ "$status" -eq "$expected" ]; elif command -v wget >/dev/null 2>&1; then status=$(wget --server-response --spider "$url" 2>&1 | awk "/HTTP\\//{print \$2; exit}"); [ "$status" -eq "$expected" ]; elif command -v node >/dev/null 2>&1; then HEALTHCHECK_URL="$url" HEALTHCHECK_STATUS="$expected" node -e "const http=require(\"http\"),u=process.env.HEALTHCHECK_URL,w=Number(process.env.HEALTHCHECK_STATUS);const r=http.get(u,x=>{x.resume();process.exit(x.statusCode===w?0:1)});r.setTimeout(5000,()=>r.destroy());r.on(\"error\",()=>process.exit(1))"; elif command -v python3 >/dev/null 2>&1; then HEALTHCHECK_URL="$url" HEALTHCHECK_STATUS="$expected" python3 -c "import http.client,os,sys,urllib.parse;u=urllib.parse.urlsplit(os.environ[\"HEALTHCHECK_URL\"]);c=http.client.HTTPConnection(u.hostname,u.port,timeout=5);c.request(\"GET\",u.path or \"/\");r=c.getresponse();sys.exit(0 if r.status==int(os.environ[\"HEALTHCHECK_STATUS\"]) else 1)"; else echo "health check requires curl, wget, node, or python3" >&2; exit 1; fi'`, port, path, expectedStatus)
}

func tcpHealthcheckCommand(port int, allowMissingProbe bool) string {
	missingProbeExit := 1
	if allowMissingProbe {
		// Auto-inferred checks must not terminate an otherwise healthy image just
		// because the image deliberately contains no diagnostic utilities.
		missingProbeExit = 0
	}
	return fmt.Sprintf(`sh -c 'if command -v nc >/dev/null 2>&1 && nc -h 2>&1 | grep -q -- "-z"; then nc -z 127.0.0.1 %d; elif command -v node >/dev/null 2>&1; then HEALTHCHECK_PORT=%d node -e "const net=require(\"net\"),s=net.connect({host:\"127.0.0.1\",port:Number(process.env.HEALTHCHECK_PORT)});s.setTimeout(5000);s.on(\"connect\",()=>{s.destroy();process.exit(0)});s.on(\"timeout\",()=>{s.destroy();process.exit(1)});s.on(\"error\",()=>process.exit(1))"; elif command -v python3 >/dev/null 2>&1; then HEALTHCHECK_PORT=%d python3 -c "import os,socket; s=socket.create_connection((\"127.0.0.1\",int(os.environ[\"HEALTHCHECK_PORT\"])),5); s.close()"; else echo "health check requires nc with -z support, node, or python3" >&2; exit %d; fi'`, port, port, port, missingProbeExit)
}

func normalizeStartCommand(raw string) string {
	cmd := strings.TrimSpace(raw)
	for range 4 {
		inner, ok := unwrapShellC(cmd)
		if !ok {
			break
		}
		cmd = inner
	}
	return cmd
}

func unwrapShellC(cmd string) (string, bool) {
	trimmed := strings.TrimSpace(cmd)
	prefixes := []string{"sh -c ", "bash -c ", "/bin/sh -c ", "/bin/bash -c "}
	for _, prefix := range prefixes {
		if strings.HasPrefix(trimmed, prefix) {
			inner := strings.TrimSpace(strings.TrimPrefix(trimmed, prefix))
			if len(inner) >= 2 {
				if (inner[0] == '\'' && inner[len(inner)-1] == '\'') || (inner[0] == '"' && inner[len(inner)-1] == '"') {
					inner = strings.TrimSpace(inner[1 : len(inner)-1])
				}
			}
			return inner, true
		}
	}
	return "", false
}

func hasShellMetacharacters(cmd string) bool {
	return strings.ContainsAny(cmd, "|&;<>()$`\n")
}

func buildStartCommandParts(raw string) (entrypoint []string, args []string) {
	startCommand := normalizeStartCommand(raw)
	if startCommand == "" {
		return nil, nil
	}

	if !hasShellMetacharacters(startCommand) {
		// Parse quoting without evaluating environment variables or commands on
		// the deployment host. Keep the image entrypoint for ordinary commands.
		parser := &shellwords.Parser{ParseEnv: false, ParseBacktick: false}
		fields, err := parser.Parse(startCommand)
		if err == nil && len(fields) > 0 {
			return nil, fields
		}
	}

	return []string{"sh"}, []string{"-c", startCommand}
}

func swarmStartCommandUpdateArgs(startCommand *string) []string {
	if startCommand == nil || strings.TrimSpace(*startCommand) == "" {
		return []string{"--entrypoint", "", "--args", ""}
	}

	entrypoint, startArgs := buildStartCommandParts(*startCommand)
	args := make([]string, 0, 4)
	if len(entrypoint) > 0 {
		args = append(args, "--entrypoint", entrypoint[0])
	} else {
		args = append(args, "--entrypoint", "")
	}
	if len(startArgs) > 0 {
		// Docker parses --args as a shell-style command string. Preserve each
		// argument boundary, especially the complete script following sh -c.
		quoted := make([]string, len(startArgs))
		for i, arg := range startArgs {
			quoted[i] = "'" + strings.ReplaceAll(arg, "'", "'\"'\"'") + "'"
		}
		args = append(args, "--args", strings.Join(quoted, " "))
	} else {
		args = append(args, "--args", "")
	}
	return args
}

func (dm *DeploymentManager) createContainer(ctx context.Context, config *DeploymentConfig, name string, replicaIndex int, serviceName string, binds []string) (containerID string, runtimeChanged bool, retErr error) {
	if config.RecoveryOnly {
		existing, err := dm.dockerClient.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
		if err == nil {
			c := existing.Container
			if c.Config == nil || c.Config.Labels["cloud.obiente.managed"] != "true" || c.Config.Labels["cloud.obiente.deployment_id"] != config.DeploymentID {
				return "", false, fmt.Errorf("recovery name belongs to an unmanaged or different deployment")
			}
			return c.ID, false, nil
		}
		if !errdefs.IsNotFound(err) {
			return "", false, fmt.Errorf("inspect existing recovery container: %w", err)
		}
	}

	// Get routing rules for this deployment
	routings, _ := database.GetDeploymentRoutings(config.DeploymentID)

	// Prepare labels
	labels := map[string]string{
		"cloud.obiente.managed":       "true",
		"cloud.obiente.deployment_id": config.DeploymentID,
		"cloud.obiente.domain":        config.Domain,
		"cloud.obiente.service_name":  serviceName,
		"cloud.obiente.replica":       strconv.Itoa(replicaIndex),
	}

	// Traefik must discover the runtime on the same network the container joins.
	runtimeNetworkName := strings.TrimSpace(config.NetworkName)
	if runtimeNetworkName == "" {
		runtimeNetworkName = dm.networkName
	}
	swarmNetworkName := runtimeNetworkName
	if config.NetworkName == "" {
		var err error
		swarmNetworkName, err = dm.getSwarmNetworkName(ctx)
		if err != nil {
			logger.Warn("[DeploymentManager] Failed to get Swarm network name, using fallback: %v", err)
			swarmNetworkName = "obiente_obiente-network"
		}
	}

	// Generate Traefik labels from routing rules
	// Use config.Port for service port (which should be from routing target port if available)
	servicePort := config.Port
	traefikLabels := generateTraefikLabels(config.DeploymentID, serviceName, routings, &servicePort, swarmNetworkName)
	for k, v := range traefikLabels {
		labels[k] = v
	}
	// Only set cloud.obiente.traefik if we actually generated Traefik labels (i.e., routing rules exist)
	if len(traefikLabels) > 0 {
		labels["cloud.obiente.traefik"] = "true" // Required for Traefik discovery
	}

	// Determine health check port from routing rules only.
	// Priority: 1) Matching service routing, 2) First routing (if routings exist)
	healthCheckPort := 0
	if len(routings) > 0 {
		// First, try to find a routing that matches the service name
		for _, routing := range routings {
			serviceMatches := routing.ServiceName == serviceName ||
				(serviceName == "default" && (routing.ServiceName == "" || routing.ServiceName == "default")) ||
				(routing.ServiceName == "default" && serviceName == "")

			if serviceMatches && routing.TargetPort > 0 {
				healthCheckPort = routing.TargetPort
				logger.Info("[DeploymentManager] Using routing target port %d for health check (service: %s, routing service: %s)", healthCheckPort, serviceName, routing.ServiceName)
				break
			}
		}

		// If no exact match found but routings exist, use the first routing's target port
		// This ensures we always use routing port over config.Port when routings are available
		if healthCheckPort == 0 {
			for _, routing := range routings {
				if routing.TargetPort > 0 {
					healthCheckPort = routing.TargetPort
					logger.Info("[DeploymentManager] Using first available routing target port %d for health check (service: %s, routing service: %s) - no exact service match found", healthCheckPort, serviceName, routing.ServiceName)
					break
				}
			}
		}
	}

	// If no routing-based port, we will not add the default nc-based healthcheck.
	// (Custom healthcheck command does not require a port.)

	// Add custom labels
	for k, v := range config.Labels {
		labels[k] = v
	}

	// Prepare environment variables
	env := []string{}
	for k, v := range config.EnvVars {
		env = append(env, fmt.Sprintf("%s=%s", k, v))
	}

	// Determine container port - use routing target port if available, otherwise config.Port
	containerPortNum := config.Port
	if len(routings) > 0 {
		// Find routing for this service
		for _, routing := range routings {
			if routing.ServiceName == serviceName || (serviceName == "default" && (routing.ServiceName == "" || routing.ServiceName == "default")) {
				if routing.TargetPort > 0 {
					containerPortNum = routing.TargetPort
					logger.Debug("[DeploymentManager] Using routing target port %d for container port (service: %s)", containerPortNum, serviceName)
					break
				}
			}
		}
		// If no exact match, use first routing's target port
		if containerPortNum == config.Port && len(routings) > 0 && routings[0].TargetPort > 0 {
			containerPortNum = routings[0].TargetPort
			logger.Debug("[DeploymentManager] Using first routing target port %d for container port (service: %s)", containerPortNum, serviceName)
		}
	}

	// Prepare port bindings
	// When Traefik handles routing, we should NOT expose ports to the host
	// Only expose ports internally (no host binding) when Traefik labels are present
	exposedPorts := network.PortSet{}
	portBindings := network.PortMap{}

	if containerPortNum > 0 {
		containerPort, err := network.ParsePort(fmt.Sprintf("%d/tcp", containerPortNum))
		if err != nil {
			return "", false, fmt.Errorf("invalid port %d: %w", containerPortNum, err)
		}
		exposedPorts[containerPort] = struct{}{}

		// Only bind to host if Traefik is NOT handling routing
		// If Traefik labels exist, don't expose to host (Traefik will route internally)
		if len(traefikLabels) == 0 {
			// No Traefik routing - expose to host with random port for security
			hostIP, _ := netip.ParseAddr("0.0.0.0")
			portBindings[containerPort] = []network.PortBinding{
				{
					HostIP:   hostIP,
					HostPort: "0", // SECURITY: Docker assigns random port - users cannot bind to specific host ports
				},
			}
			logger.Debug("[DeploymentManager] Exposing container port %d to host (random port) - no Traefik routing", containerPortNum)
		} else {
			// Traefik handles routing - don't expose to host, only expose internally
			logger.Info("[DeploymentManager] Not exposing container port %d to host - Traefik will handle routing", containerPortNum)
		}
	}

	// Generate health check based on type
	var healthcheck *container.HealthConfig

	// Determine healthcheck port: use override if set, otherwise use detected port
	effectiveHealthCheckPort := healthCheckPort
	if config.HealthcheckPort != nil && *config.HealthcheckPort > 0 {
		effectiveHealthCheckPort = int(*config.HealthcheckPort)
	}

	// Check healthcheck type (default to DISABLED/UNSPECIFIED if not set)
	healthcheckType := int32(0) // HEALTHCHECK_TYPE_UNSPECIFIED
	if config.HealthcheckType != nil {
		healthcheckType = *config.HealthcheckType
		logger.Info("[DeploymentManager] Healthcheck type explicitly set to %d for container %s", healthcheckType, name)
	} else {
		logger.Info("[DeploymentManager] Healthcheck type not set (nil), defaulting to %d (UNSPECIFIED) for container %s", healthcheckType, name)
	}

	switch healthcheckType {
	case 1: // HEALTHCHECK_DISABLED
		// Explicitly disabled - disable healthcheck even if image has one
		logger.Info("[DeploymentManager] Health check explicitly disabled for container %s", name)
		healthcheck = &container.HealthConfig{
			Test: []string{"NONE"},
		}

	case 2: // HEALTHCHECK_TCP
		if effectiveHealthCheckPort > 0 {
			healthCheckCmd := tcpHealthcheckCommand(effectiveHealthCheckPort, false)
			healthcheck = &container.HealthConfig{
				Test:        []string{"CMD-SHELL", healthCheckCmd},
				Interval:    30 * time.Second,
				Timeout:     10 * time.Second,
				Retries:     3,
				StartPeriod: 40 * time.Second,
			}
			logger.Info("[DeploymentManager] Added TCP health check for container %s on port %d", name, effectiveHealthCheckPort)
		} else {
			logger.Warn("[DeploymentManager] TCP health check requested but no port available for container %s", name)
		}

	case 3: // HEALTHCHECK_HTTP
		if effectiveHealthCheckPort > 0 {
			// HTTP endpoint check using curl
			path := "/"
			if config.HealthcheckPath != nil && *config.HealthcheckPath != "" {
				path = *config.HealthcheckPath
			}
			expectedStatus := 200
			if config.HealthcheckExpectedStatus != nil && *config.HealthcheckExpectedStatus > 0 {
				expectedStatus = int(*config.HealthcheckExpectedStatus)
			}
			// HTTP check: curl the endpoint and check status code
			healthCheckCmd := httpHealthcheckCommand(effectiveHealthCheckPort, path, expectedStatus)
			healthcheck = &container.HealthConfig{
				Test:        []string{"CMD-SHELL", healthCheckCmd},
				Interval:    30 * time.Second,
				Timeout:     10 * time.Second,
				Retries:     3,
				StartPeriod: 40 * time.Second,
			}
			logger.Info("[DeploymentManager] Added HTTP health check for container %s on port %d%s (expecting %d)", name, effectiveHealthCheckPort, path, expectedStatus)
		} else {
			logger.Warn("[DeploymentManager] HTTP health check requested but no port available for container %s", name)
		}

	case 4: // HEALTHCHECK_CUSTOM
		if config.HealthcheckCustomCommand != nil && *config.HealthcheckCustomCommand != "" {
			// Use custom command (already sanitized in CRUD layer)
			healthcheck = &container.HealthConfig{
				Test:        []string{"CMD-SHELL", *config.HealthcheckCustomCommand},
				Interval:    30 * time.Second,
				Timeout:     10 * time.Second,
				Retries:     3,
				StartPeriod: 40 * time.Second,
			}
			logger.Info("[DeploymentManager] Added custom health check for container %s: %s", name, *config.HealthcheckCustomCommand)
		} else {
			logger.Warn("[DeploymentManager] Custom health check requested but no command provided for container %s", name)
		}

	default: // HEALTHCHECK_TYPE_UNSPECIFIED (0) or unknown
		// Auto-detect: Use TCP check if routing exists
		if effectiveHealthCheckPort > 0 && len(routings) > 0 {
			healthCheckCmd := tcpHealthcheckCommand(effectiveHealthCheckPort, true)
			healthcheck = &container.HealthConfig{
				Test:        []string{"CMD-SHELL", healthCheckCmd},
				Interval:    30 * time.Second,
				Timeout:     10 * time.Second,
				Retries:     3,
				StartPeriod: 40 * time.Second,
			}
			logger.Info("[DeploymentManager] Added auto TCP health check for container %s on port %d (routing exists)", name, effectiveHealthCheckPort)
		} else {
			logger.Info("[DeploymentManager] No health check for container %s - type unspecified and no routing rules", name)
		}
	}

	// Container configuration
	containerConfig := &container.Config{
		Image:        config.Image,
		Env:          env,
		Labels:       labels,
		ExposedPorts: exposedPorts,
		// Clear ENTRYPOINT to avoid conflicts when overriding CMD
		Entrypoint:  []string{},
		Healthcheck: healthcheck, // Only set if we have a valid port from routing
	}

	// Log environment variables for debugging (only curl-related ones to avoid spam)
	if healthCheckPort > 0 {
		curlEnvVars := []string{}
		for _, e := range env {
			if strings.Contains(e, "NIXPACKS") || strings.Contains(e, "RAILPACK") {
				curlEnvVars = append(curlEnvVars, e)
			}
		}
		if len(curlEnvVars) > 0 {
			logger.Debug("[DeploymentManager] Container %s will have these curl-related env vars: %v", name, curlEnvVars)
		}
	}

	// Override container CMD if start command is provided
	if config.StartCommand != nil && *config.StartCommand != "" {
		_, startArgs := buildStartCommandParts(*config.StartCommand)
		containerConfig.Cmd = append([]string{}, startArgs...)
	}

	// Convert CPU shares to NanoCPUs for hard CPU limit
	// CPUShares is in units where 1024 = 1 CPU core
	// NanoCPUs: 1 CPU = 1,000,000,000 nanoseconds (1e9)
	// This sets an absolute CPU limit, not just relative priority
	cpuCores := float64(config.CPUShares) / 1024.0
	nanoCPUs := int64(cpuCores * 1e9)

	// Host configuration
	hostConfig := &container.HostConfig{
		PortBindings: portBindings,
		Binds:        binds,
		RestartPolicy: container.RestartPolicy{
			Name: "unless-stopped",
		},
		Resources: container.Resources{
			Memory:    config.Memory,
			CPUShares: config.CPUShares, // Relative priority (for scheduling)
			NanoCPUs:  nanoCPUs,         // Hard CPU limit (prevents exceeding allocated CPUs)
		},
		// SECURITY: Explicitly set network mode to bridge (default) to prevent host network access
		NetworkMode: container.NetworkMode(runtimeNetworkName),
		// SECURITY: Disable privileged mode to prevent container from gaining host access
		Privileged: false,
	}

	// Network configuration
	networkConfig := &network.NetworkingConfig{
		EndpointsConfig: map[string]*network.EndpointSettings{
			runtimeNetworkName: {},
		},
	}

	// Preserve known storage through preflight. Once creation is attempted a
	// lost response cannot prove that Docker left the deployment empty.
	if err := database.MarkStorageMaterializing(ctx, database.DB, &database.Deployment{}, config.DeploymentID); err != nil {
		return "", false, err
	}
	// Create container
	createResp, err := dm.dockerClient.ContainerCreate(ctx, client.ContainerCreateOptions{
		Config:           containerConfig,
		HostConfig:       hostConfig,
		NetworkingConfig: networkConfig,
		Name:             name,
	})
	if err != nil {
		// Check for name conflict error - if container was created by another process
		if strings.Contains(err.Error(), "is already in use") || strings.Contains(err.Error(), "already exists") {
			if config.RecoveryOnly {
				return "", false, fmt.Errorf("recovery container appeared concurrently; retry: %w", err)
			}
			logger.Info("[DeploymentManager] Container name conflict for %s: %v. Attempting to remove and retry...", name, err)

			// Try to remove the conflicting container
			removed, removeErr := dm.removeContainerByName(ctx, config.DeploymentID, name)
			runtimeChanged = runtimeChanged || removed
			if removeErr != nil {
				logger.Info("[DeploymentManager] Failed to remove conflicting container %s: %v", name, removeErr)
				return "", runtimeChanged, fmt.Errorf("container name %s is in use and could not be removed: %w (original error: %v)", name, removeErr, err)
			}

			// Retry container creation once
			logger.Info("[DeploymentManager] Retrying container creation for %s after removing conflicting container", name)
			createResp, err = dm.dockerClient.ContainerCreate(ctx, client.ContainerCreateOptions{
				Config:           containerConfig,
				HostConfig:       hostConfig,
				NetworkingConfig: networkConfig,
				Name:             name,
			})
			if err != nil {
				return "", runtimeChanged, fmt.Errorf("failed to create container after removing conflicting container: %w", err)
			}
		} else {
			return "", false, fmt.Errorf("failed to create container: %w", err)
		}
	}

	return createResp.ID, true, nil
}

func persistDeploymentServiceLogSnapshot(ctx context.Context, deploymentID, serviceName, nodeID, output string) {
	if database.MetricsDB == nil || strings.TrimSpace(output) == "" {
		return
	}

	lines := strings.Split(strings.ReplaceAll(output, "\r\n", "\n"), "\n")
	entries := make([]database.DeploymentRuntimeLog, 0, len(lines))
	now := time.Now()
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		entries = append(entries, database.DeploymentRuntimeLog{
			DeploymentID: deploymentID,
			ServiceName:  serviceName,
			NodeID:       nodeID,
			Source:       "swarm_rollout",
			Line:         line,
			Timestamp:    now,
			Stderr:       false,
		})
	}
	if len(entries) == 0 {
		return
	}

	repo := database.NewDeploymentRuntimeLogsRepository(database.MetricsDB)
	if err := repo.AddLogsBatch(ctx, entries); err != nil {
		logger.Debug("[DeploymentManager] Failed to persist runtime log snapshot for %s: %v", deploymentID, err)
	}
}

func (dm *DeploymentManager) createSwarmService(ctx context.Context, config *DeploymentConfig, serviceName string, replicaIndex int, mountFlags []string, markMutationAttempted func()) (serviceID string, containerID string, retErr error) {
	// Get routing rules for this deployment
	routings, _ := database.GetDeploymentRoutings(config.DeploymentID)

	// Prepare labels
	labels := map[string]string{
		"cloud.obiente.managed":       "true",
		"cloud.obiente.deployment_id": config.DeploymentID,
		"cloud.obiente.domain":        config.Domain,
		"cloud.obiente.service_name":  serviceName,
		"cloud.obiente.replica":       strconv.Itoa(replicaIndex),
	}

	// Get the actual Swarm network name unless the caller selected an isolated
	// runtime network explicitly.
	swarmNetworkName := strings.TrimSpace(config.NetworkName)
	if swarmNetworkName == "" {
		var err error
		swarmNetworkName, err = dm.getSwarmNetworkName(ctx)
		if err != nil {
			logger.Warn("[DeploymentManager] Failed to get Swarm network name, using fallback: %v", err)
			swarmNetworkName = "obiente_obiente-network"
		}
	}

	// Generate Traefik labels from routing rules
	servicePort := config.Port
	traefikLabels := generateTraefikLabels(config.DeploymentID, serviceName, routings, &servicePort, swarmNetworkName)
	for k, v := range traefikLabels {
		labels[k] = v
	}
	// Only set cloud.obiente.traefik if we actually generated Traefik labels
	if len(traefikLabels) > 0 {
		labels["cloud.obiente.traefik"] = "true" // Required for Traefik discovery
	}

	// Determine health check port - ALWAYS use routing target port if available
	// Priority: 1) Matching service routing, 2) First routing (if routings exist), 3) config.Port (only if no routings)
	healthCheckPort := 0
	if len(routings) > 0 {
		// First, try to find a routing that matches the service name
		for _, routing := range routings {
			serviceMatches := routing.ServiceName == serviceName ||
				(serviceName == "default" && (routing.ServiceName == "" || routing.ServiceName == "default")) ||
				(routing.ServiceName == "default" && serviceName == "")

			if serviceMatches && routing.TargetPort > 0 {
				healthCheckPort = routing.TargetPort
				logger.Info("[DeploymentManager] Using routing target port %d for health check (service: %s, routing service: %s)", healthCheckPort, serviceName, routing.ServiceName)
				break
			}
		}

		// If no exact match found but routings exist, use the first routing's target port
		// This ensures we always use routing port over config.Port when routings are available
		if healthCheckPort == 0 {
			for _, routing := range routings {
				if routing.TargetPort > 0 {
					healthCheckPort = routing.TargetPort
					logger.Info("[DeploymentManager] Using first available routing target port %d for health check (service: %s, routing service: %s) - no exact service match found", healthCheckPort, serviceName, routing.ServiceName)
					break
				}
			}
		}
	}

	// Only fall back to config.Port if NO routings exist at all
	// This prevents using a default port (like 8080) when routing is configured
	if healthCheckPort == 0 {
		if config.Port > 0 {
			healthCheckPort = config.Port
			logger.Warn("[DeploymentManager] No routing found, using config port %d for health check (service: %s) - this may be incorrect if routing should exist", healthCheckPort, serviceName)
		} else {
			logger.Warn("[DeploymentManager] Cannot determine health check port for service %s - no routing target port or config port available", serviceName)
		}
	}

	// Note: For Swarm services, we don't need to determine container port for port bindings
	// as Swarm handles networking internally. The health check port is determined above.

	// Add custom labels
	for k, v := range config.Labels {
		labels[k] = v
	}

	// Prepare environment variables
	env := []string{}
	for k, v := range config.EnvVars {
		env = append(env, fmt.Sprintf("%s=%s", k, v))
	}

	// Service name format: deploy-{deploymentID}-{serviceName}
	swarmServiceName := fmt.Sprintf("deploy-%s-%s", config.DeploymentID, serviceName)
	if replicaIndex > 0 {
		swarmServiceName = fmt.Sprintf("deploy-%s-%s-replica-%d", config.DeploymentID, serviceName, replicaIndex)
	}

	// Build docker service create command
	args := []string{"service", "create",
		"--name", swarmServiceName,
		"--network", swarmNetworkName, // Use the dynamically determined Swarm network name
		"--replicas", "1",
		"--detach=true",
		"--with-registry-auth=true", // Enable registry auth for private images
	}

	// Add labels
	for k, v := range labels {
		args = append(args, "--label", fmt.Sprintf("%s=%s", k, v))
	}

	// Add environment variables
	for _, e := range env {
		args = append(args, "--env", e)
	}

	serviceCreated := false
	defer func() {
		if retErr == nil || !serviceCreated || !terminalSwarmRolloutFailure(retErr) {
			return
		}
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cleanupCancel()
		cleanupCmd := exec.CommandContext(cleanupCtx, "docker", "service", "rm", swarmServiceName)
		if cleanupOutput, cleanupErr := cleanupCmd.CombinedOutput(); cleanupErr != nil {
			retErr = fmt.Errorf("%w; remove failed Swarm service: %v (%s)", retErr, cleanupErr, strings.TrimSpace(string(cleanupOutput)))
		}
	}()
	for _, mountFlag := range mountFlags {
		args = append(args, "--mount", mountFlag)
	}
	if len(mountFlags) > 0 {
		if strings.TrimSpace(config.TargetNodeID) == "" {
			return "", "", fmt.Errorf("target node is required for Swarm services with local bind volumes")
		}
		args = append(args, "--constraint", fmt.Sprintf("node.id==%s", strings.TrimSpace(config.TargetNodeID)))
	}

	// Add health check based on configuration
	// Check healthcheck type (default to UNSPECIFIED if not set)
	healthcheckType := int32(0) // HEALTHCHECK_TYPE_UNSPECIFIED
	if config.HealthcheckType != nil {
		healthcheckType = *config.HealthcheckType
		logger.Info("[createSwarmService] Healthcheck type set to %d for service %s", healthcheckType, swarmServiceName)
	} else {
		logger.Info("[createSwarmService] Healthcheck type is nil, defaulting to 0 for service %s", swarmServiceName)
	}

	// Only add healthcheck if not explicitly disabled
	if healthcheckType != 1 { // 1 = HEALTHCHECK_DISABLED
		// Determine effective health check port
		effectiveHealthCheckPort := healthCheckPort
		if config.HealthcheckPort != nil && *config.HealthcheckPort > 0 {
			effectiveHealthCheckPort = int(*config.HealthcheckPort)
		}

		switch healthcheckType {
		case 2: // HEALTHCHECK_TCP
			if effectiveHealthCheckPort > 0 {
				healthCheckCmd := tcpHealthcheckCommand(effectiveHealthCheckPort, false)
				args = append(args,
					"--health-cmd", healthCheckCmd,
					"--health-interval", "30s",
					"--health-timeout", "10s",
					"--health-retries", "3",
					"--health-start-period", "40s",
				)
				args = append(args, "--label", "cloud.obiente.healthcheck_source=platform")
				logger.Info("[DeploymentManager] Added TCP health check for Swarm service %s on port %d", swarmServiceName, effectiveHealthCheckPort)
			}

		case 3: // HEALTHCHECK_HTTP
			if effectiveHealthCheckPort > 0 {
				path := "/"
				if config.HealthcheckPath != nil && *config.HealthcheckPath != "" {
					path = *config.HealthcheckPath
				}
				expectedStatus := 200
				if config.HealthcheckExpectedStatus != nil && *config.HealthcheckExpectedStatus > 0 {
					expectedStatus = int(*config.HealthcheckExpectedStatus)
				}
				healthCheckCmd := httpHealthcheckCommand(effectiveHealthCheckPort, path, expectedStatus)
				args = append(args,
					"--health-cmd", healthCheckCmd,
					"--health-interval", "30s",
					"--health-timeout", "10s",
					"--health-retries", "3",
					"--health-start-period", "40s",
				)
				args = append(args, "--label", "cloud.obiente.healthcheck_source=platform")
				logger.Info("[DeploymentManager] Added HTTP health check for Swarm service %s on port %d%s (expecting %d)", swarmServiceName, effectiveHealthCheckPort, path, expectedStatus)
			}

		case 4: // HEALTHCHECK_CUSTOM
			if config.HealthcheckCustomCommand != nil && *config.HealthcheckCustomCommand != "" {
				args = append(args,
					"--health-cmd", *config.HealthcheckCustomCommand,
					"--health-interval", "30s",
					"--health-timeout", "10s",
					"--health-retries", "3",
					"--health-start-period", "40s",
				)
				args = append(args, "--label", "cloud.obiente.healthcheck_source=platform")
				logger.Info("[DeploymentManager] Added custom health check for Swarm service %s: %s", swarmServiceName, *config.HealthcheckCustomCommand)
			}

		default: // HEALTHCHECK_TYPE_UNSPECIFIED (0) - auto-detect
			if effectiveHealthCheckPort > 0 && len(routings) > 0 {
				healthCheckCmd := tcpHealthcheckCommand(effectiveHealthCheckPort, true)
				args = append(args,
					"--health-cmd", healthCheckCmd,
					"--health-interval", "30s",
					"--health-timeout", "10s",
					"--health-retries", "3",
					"--health-start-period", "40s",
				)
				args = append(args, "--label", "cloud.obiente.healthcheck_source=platform")
				logger.Info("[DeploymentManager] Added auto TCP health check for Swarm service %s on port %d (routing exists)", swarmServiceName, effectiveHealthCheckPort)
			} else {
				logger.Info("[DeploymentManager] No health check for Swarm service %s - type unspecified and no routing rules", swarmServiceName)
			}
		}
	} else {
		logger.Info("[DeploymentManager] Health check explicitly disabled for Swarm service %s", swarmServiceName)
		args = append(args, swarmDisableHealthcheckArgs()...)
	}

	// Add resource limits
	// Memory is in bytes (correct for Swarm)
	args = append(args, "--limit-memory", fmt.Sprintf("%d", config.Memory))

	// CPU: Docker Swarm expects CPU cores, not CPU shares
	// Convert CPU shares to cores (1024 shares = 1 core)
	// Use float64 to support fractional cores (e.g., 0.5, 0.25)
	cpuCores := float64(config.CPUShares) / 1024.0
	args = append(args, "--limit-cpu", fmt.Sprintf("%.2f", cpuCores))

	// Add small placement reservations for idle workloads. Limits still enforce
	// runtime ceilings, but reservations should not consume the whole node.
	reserveMemory := swarmMemoryReservation(config.Memory)
	args = append(args, "--reserve-memory", fmt.Sprintf("%d", reserveMemory))

	reserveCPU := swarmCPUReservation(cpuCores)
	args = append(args, "--reserve-cpu", fmt.Sprintf("%.2f", reserveCPU))

	// Add restart policy
	// For Swarm services, valid conditions are: none, on-failure, any
	// Use "any" to always restart (closest to "unless-stopped" behavior)
	args = append(args, swarmRestartPolicyArgs()...)

	// Add update config with auto-rollback on failure
	// This ensures that if a deployment update fails, Swarm automatically rolls back
	args = append(args,
		"--update-failure-action", "rollback",
		"--update-monitor", "60s",
		"--update-parallelism", "1",
		"--update-delay", "10s",
		"--update-order", "start-first",
	)

	// Add rollback config
	// Controls how rollback is performed when triggered
	args = append(args,
		"--rollback-parallelism", "1",
		"--rollback-delay", "10s",
		"--rollback-order", "start-first",
	)

	// For multi-node Swarm deployments, we need to ensure registry authentication
	// is set up on the manager node so credentials can be passed to worker nodes
	// via --with-registry-auth=true. Worker nodes will pull the image automatically.
	registryURL := platform.RegistryURL()

	// Strip protocol from registry URL for comparison (Docker image names don't include protocols)
	registryHost := strings.TrimPrefix(registryURL, "https://")
	registryHost = strings.TrimPrefix(registryHost, "http://")

	// Check if this image is from our registry or a known registry
	isRegistryImage := strings.HasPrefix(config.Image, registryHost+"/") ||
		strings.Contains(config.Image, "/obiente/deploy-") ||
		strings.Contains(config.Image, "ghcr.io/") ||
		strings.Contains(config.Image, "docker.io/")

	// Always authenticate with registry if this is a registry image
	// This ensures credentials are available for --with-registry-auth=true
	if isRegistryImage {
		registryUsername := os.Getenv("REGISTRY_USERNAME")
		registryPassword := os.Getenv("REGISTRY_PASSWORD")
		if registryUsername == "" {
			registryUsername = "obiente"
		}

		// Determine which registry to authenticate with based on image name
		// docker login needs just the hostname, not the full URL with protocol
		imageRegistryHost := registryHost
		if strings.Contains(config.Image, "ghcr.io/") {
			imageRegistryHost = "ghcr.io"
		} else if strings.Contains(config.Image, "docker.io/") || (!strings.Contains(config.Image, "/") && !strings.Contains(config.Image, ":")) {
			// Docker Hub images (docker.io is implicit)
			imageRegistryHost = "docker.io"
		}

		if registryPassword != "" {
			logger.Info("[DeploymentManager] Authenticating with registry %s to enable multi-node image pulls...", imageRegistryHost)
			loginCmd := exec.CommandContext(ctx, "docker", "login", imageRegistryHost, "-u", registryUsername, "--password-stdin")
			loginCmd.Stdin = strings.NewReader(registryPassword)
			var loginStderr bytes.Buffer
			loginCmd.Stderr = &loginStderr
			if loginErr := loginCmd.Run(); loginErr != nil {
				logger.Warn("[DeploymentManager] Failed to authenticate with registry %s: %v (stderr: %s). Worker nodes may fail to pull image.", imageRegistryHost, loginErr, loginStderr.String())
				// Don't fail here - the service creation might still work if credentials are cached
			} else {
				logger.Info("[DeploymentManager] Successfully authenticated with registry %s. Credentials will be passed to worker nodes.", imageRegistryHost)
			}
		} else {
			logger.Warn("[DeploymentManager] REGISTRY_PASSWORD not set - worker nodes may fail to pull private images")
		}
	}

	// Note: We don't pull the image locally here because:
	// 1. In multi-node Swarm, worker nodes need to pull the image themselves
	// 2. Docker Swarm will automatically pull the image on worker nodes when --with-registry-auth=true is set
	// 3. The manager node doesn't need the image locally unless it's also running tasks
	logger.Debug("[DeploymentManager] Service will use image %s. Swarm will pull on worker nodes automatically.", config.Image)

	// Override entrypoint if start command is provided (must come BEFORE image)
	// docker service create format: [OPTIONS] IMAGE [COMMAND] [ARG...]
	if config.StartCommand != nil && *config.StartCommand != "" {
		entrypoint, _ := buildStartCommandParts(*config.StartCommand)
		if len(entrypoint) > 0 {
			// Override image entrypoint to avoid inheriting shell wrappers like
			// /bin/bash -c from build images, then run exactly one shell layer.
			args = append(args, "--entrypoint", entrypoint[0])
		}
	}

	// Add image
	args = append(args, config.Image)

	// Add start command if provided (must come after image as COMMAND args)
	if config.StartCommand != nil && *config.StartCommand != "" {
		_, startArgs := buildStartCommandParts(*config.StartCommand)
		args = append(args, startArgs...)
	}

	// Execute docker service create
	// Use a longer timeout context for Docker operations to prevent cancellation
	// Docker service create can take time, especially when pulling images on worker nodes
	dockerCtx, dockerCancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer dockerCancel()

	cmd := exec.CommandContext(dockerCtx, "docker", args...)
	var stderr bytes.Buffer
	var stdout bytes.Buffer
	cmd.Stderr = &stderr
	cmd.Stdout = &stdout
	beforeRuntime, err := swarmServiceRuntimeFingerprint(dockerCtx, swarmServiceName, true)
	if err != nil {
		return "", "", fmt.Errorf("inspect service before creation: %w", err)
	}

	if err := database.MarkStorageMaterializing(ctx, database.DB, &database.Deployment{}, config.DeploymentID); err != nil {
		return "", "", err
	}
	if markMutationAttempted != nil {
		markMutationAttempted()
	}
	if err := cmd.Run(); err != nil {
		serviceCreated = deploymentRuntimeChangedAfterFailure(beforeRuntime, func(inspectCtx context.Context) (string, error) {
			return swarmServiceRuntimeFingerprint(inspectCtx, swarmServiceName, true)
		})
		errorOutput := stderr.String()
		stdOutput := stdout.String()
		// Check if the error is due to context cancellation
		if dockerCtx.Err() == context.DeadlineExceeded {
			logger.Error("[DeploymentManager] Docker service create timed out after 5 minutes for %s", swarmServiceName)
			return "", "", fmt.Errorf("failed to create Swarm service: operation timed out after 5 minutes. This may indicate slow image pulls or Swarm cluster issues")
		} else if dockerCtx.Err() == context.Canceled {
			logger.Error("[DeploymentManager] Docker service create was canceled for %s", swarmServiceName)
			return "", "", fmt.Errorf("failed to create Swarm service: operation was canceled")
		}
		logger.Error("[DeploymentManager] Failed to create Swarm service %s: %v\nStderr: %s\nStdout: %s", swarmServiceName, err, errorOutput, stdOutput)
		return "", "", fmt.Errorf("failed to create Swarm service: %w\nStderr: %s\nStdout: %s", err, errorOutput, stdOutput)
	}

	serviceCreated = true
	serviceID = strings.TrimSpace(stdout.String())
	logger.Info("[DeploymentManager] Created Swarm service %s (ID: %s)", swarmServiceName, serviceID)
	logger.Info("[DeploymentManager] Service image: %s, start command: %v", config.Image, config.StartCommand)

	// Verify the service exists immediately (before rollback can remove it)
	// Use the same extended timeout context for verification
	verifyArgs := []string{"service", "inspect", swarmServiceName, "--format", "{{.ID}}"}
	verifyCmd := exec.CommandContext(dockerCtx, "docker", verifyArgs...)
	var verifyStderr bytes.Buffer
	verifyCmd.Stderr = &verifyStderr
	if err := verifyCmd.Run(); err != nil {
		errorMsg := verifyStderr.String()
		logger.Error("[DeploymentManager] Service %s was created (ID: %s) but cannot be found immediately - may have been rolled back", swarmServiceName, serviceID)
		logger.Error("[DeploymentManager] Error details: %s", errorMsg)
		logger.Error("[DeploymentManager] This usually means the task failed immediately and rollback removed the service")
		logger.Error("[DeploymentManager] Check: Start command '%v', Health check port: %d", config.StartCommand, healthCheckPort)
		return "", "", fmt.Errorf("service %s was created but immediately removed (likely rolled back due to immediate task failure). Start command: %v, Health check port: %d. Error: %s", swarmServiceName, config.StartCommand, healthCheckPort, errorMsg)
	}

	// Wait a moment for the service to create a task
	time.Sleep(2 * time.Second)

	// Immediately try to get logs to see what's happening
	logsArgs := []string{"service", "logs", "--tail", "50", "--raw", swarmServiceName}
	logsCmd := exec.CommandContext(ctx, "docker", logsArgs...)
	var initialLogsStdout bytes.Buffer
	var initialLogsStderr bytes.Buffer
	logsCmd.Stdout = &initialLogsStdout
	logsCmd.Stderr = &initialLogsStderr
	if err := logsCmd.Run(); err == nil {
		initialLogs := strings.TrimSpace(initialLogsStdout.String())
		if initialLogs != "" {
			logger.Info("[DeploymentManager] Initial service logs for %s:\n%s", swarmServiceName, initialLogs)
			persistDeploymentServiceLogSnapshot(ctx, config.DeploymentID, swarmServiceName, dm.nodeID, initialLogs)
		}
	}

	// Check task status and log any errors - do this multiple times to catch failures
	maxChecks := 5
	checkInterval := 2 * time.Second
	var lastTaskStatus string
	for i := 0; i < maxChecks; i++ {
		taskStatusArgs := []string{"service", "ps", swarmServiceName, "--format", "{{.ID}}\t{{.Name}}\t{{.CurrentState}}\t{{.Error}}", "--no-trunc"}
		taskStatusCmd := exec.CommandContext(ctx, "docker", taskStatusArgs...)
		var taskStatusStdout bytes.Buffer
		var taskStatusStderr bytes.Buffer
		taskStatusCmd.Stdout = &taskStatusStdout
		taskStatusCmd.Stderr = &taskStatusStderr
		if err := taskStatusCmd.Run(); err == nil {
			taskStatus := strings.TrimSpace(taskStatusStdout.String())
			if taskStatus != "" {
				lastTaskStatus = taskStatus
				logger.Info("[DeploymentManager] Service %s task status (check %d/%d):\n%s", swarmServiceName, i+1, maxChecks, taskStatus)

				// Check if there are any errors
				if strings.Contains(taskStatus, "Error") || strings.Contains(taskStatus, "Failed") || strings.Contains(taskStatus, "Rejected") {
					logger.Error("[DeploymentManager] Service %s has task errors detected!", swarmServiceName)
					// Extract and log the error message
					lines := strings.Split(taskStatus, "\n")
					for _, line := range lines {
						if strings.Contains(line, "Error") || strings.Contains(line, "Failed") || strings.Contains(line, "Rejected") {
							logger.Error("[DeploymentManager] Task error: %s", line)
						}
					}
					// Try to get detailed task error - get the most recent task (first line)
					taskIDArgs := []string{"service", "ps", swarmServiceName, "--format", "{{.ID}}", "--no-trunc"}
					taskIDCmd := exec.CommandContext(ctx, "docker", taskIDArgs...)
					var taskIDStdout bytes.Buffer
					taskIDCmd.Stdout = &taskIDStdout
					if taskIDCmd.Run() == nil {
						taskIDLines := strings.Split(strings.TrimSpace(taskIDStdout.String()), "\n")
						taskID := ""
						if len(taskIDLines) > 0 {
							taskID = strings.TrimSpace(taskIDLines[0])
						}
						if taskID != "" {
							// Get detailed error from task
							taskErrArgs := []string{"inspect", taskID, "--format", "{{.Status.Err}}"}
							taskErrCmd := exec.CommandContext(ctx, "docker", taskErrArgs...)
							var taskErrStdout bytes.Buffer
							if taskErrCmd.Run() == nil {
								taskErr := strings.TrimSpace(taskErrStdout.String())
								if taskErr != "" && taskErr != "<no value>" {
									logger.Error("[DeploymentManager] Detailed task error: %s", taskErr)
								}
							}
							// Get container exit code if available
							exitCodeArgs := []string{"inspect", taskID, "--format", "{{.Status.ContainerStatus.ExitCode}}"}
							exitCodeCmd := exec.CommandContext(ctx, "docker", exitCodeArgs...)
							var exitCodeStdout bytes.Buffer
							exitCodeCmd.Stdout = &exitCodeStdout
							if exitCodeCmd.Run() == nil {
								exitCode := strings.TrimSpace(exitCodeStdout.String())
								if exitCode != "" && exitCode != "<no value>" {
									if exitCode == "0" {
										logger.Error("[DeploymentManager] Container exited with code 0 (success) - command completed instead of running as a server. Start command may be incorrect: %v", config.StartCommand)
									} else {
										logger.Error("[DeploymentManager] Container exit code: %s", exitCode)
									}
								}
							}
						}
					}
					// Try to get service logs - get more lines and also try to get from all tasks
					logsArgs := []string{"service", "logs", "--tail", "200", "--raw", swarmServiceName}
					logsCmd := exec.CommandContext(ctx, "docker", logsArgs...)
					var logsStdout bytes.Buffer
					var logsStderr bytes.Buffer
					logsCmd.Stdout = &logsStdout
					logsCmd.Stderr = &logsStderr
					if err := logsCmd.Run(); err == nil {
						logs := strings.TrimSpace(logsStdout.String())
						if logs != "" {
							logger.Error("[DeploymentManager] Service %s logs (last 200 lines):\n%s", swarmServiceName, logs)
							persistDeploymentServiceLogSnapshot(ctx, config.DeploymentID, swarmServiceName, dm.nodeID, logs)
						} else {
							logger.Warn("[DeploymentManager] Service %s has no logs yet - container may have exited before producing output", swarmServiceName)
						}
					} else {
						logger.Warn("[DeploymentManager] Failed to get service logs: %v (stderr: %s)", err, logsStderr.String())
					}

					// Also try to get logs from the specific task/container if we can find it
					// Get task ID again for container log retrieval
					taskIDForLogsArgs := []string{"service", "ps", swarmServiceName, "--format", "{{.ID}}", "--no-trunc"}
					taskIDForLogsCmd := exec.CommandContext(ctx, "docker", taskIDForLogsArgs...)
					var taskIDForLogsStdout bytes.Buffer
					if taskIDForLogsCmd.Run() == nil {
						taskIDForLogsLines := strings.Split(strings.TrimSpace(taskIDForLogsStdout.String()), "\n")
						if len(taskIDForLogsLines) > 0 {
							taskIDForLogs := strings.TrimSpace(taskIDForLogsLines[0])
							if taskIDForLogs != "" {
								// Try to get container ID from task
								containerIDArgs := []string{"inspect", taskIDForLogs, "--format", "{{.Status.ContainerStatus.ContainerID}}"}
								containerIDCmd := exec.CommandContext(ctx, "docker", containerIDArgs...)
								var containerIDStdout bytes.Buffer
								containerIDCmd.Stdout = &containerIDStdout
								if containerIDCmd.Run() == nil {
									containerID := strings.TrimSpace(containerIDStdout.String())
									if containerID != "" && containerID != "<no value>" {
										// Try to get container logs directly
										containerLogsArgs := []string{"logs", "--tail", "200", containerID}
										containerLogsCmd := exec.CommandContext(ctx, "docker", containerLogsArgs...)
										var containerLogsStdout bytes.Buffer
										var containerLogsStderr bytes.Buffer
										containerLogsCmd.Stdout = &containerLogsStdout
										containerLogsCmd.Stderr = &containerLogsStderr
										if err := containerLogsCmd.Run(); err == nil {
											containerLogs := strings.TrimSpace(containerLogsStdout.String())
											if containerLogs != "" {
												logger.Error("[DeploymentManager] Container %s logs (last 200 lines):\n%s", containerID[:12], containerLogs)
											}
											containerErrLogs := strings.TrimSpace(containerLogsStderr.String())
											if containerErrLogs != "" {
												logger.Error("[DeploymentManager] Container %s stderr (last 200 lines):\n%s", containerID[:12], containerErrLogs)
											}
										}
									}
								}
							}
						}
					}
				} else if strings.Contains(taskStatus, "Running") || strings.Contains(taskStatus, "Starting") {
					// Task is running or starting, that's good - we can break early
					status := "starting"
					if strings.Contains(taskStatus, "Running") {
						status = "running"
					}
					logger.Info("[DeploymentManager] Service %s task is %s - deployment appears successful", swarmServiceName, status)
					break
				}
			} else {
				if i == 0 {
					logger.Warn("[DeploymentManager] Service %s has no tasks yet - waiting...", swarmServiceName)
				}
			}
		} else {
			logger.Warn("[DeploymentManager] Failed to check task status for service %s: %v (stderr: %s)", swarmServiceName, err, taskStatusStderr.String())
		}

		// Get logs on each check to see what's happening in real-time
		if i > 0 { // Skip first check since we already got initial logs
			logsArgs := []string{"service", "logs", "--tail", "20", "--raw", swarmServiceName}
			logsCmd := exec.CommandContext(ctx, "docker", logsArgs...)
			var checkLogsStdout bytes.Buffer
			logsCmd.Stdout = &checkLogsStdout
			if logsCmd.Run() == nil {
				checkLogs := strings.TrimSpace(checkLogsStdout.String())
				if checkLogs != "" {
					logger.Info("[DeploymentManager] Service %s logs (check %d/%d, last 20 lines):\n%s", swarmServiceName, i+1, maxChecks, checkLogs)
					persistDeploymentServiceLogSnapshot(ctx, config.DeploymentID, swarmServiceName, dm.nodeID, checkLogs)
				}
			}
		}

		// Wait before next check (except on last iteration)
		if i < maxChecks-1 {
			time.Sleep(checkInterval)
		}
	}

	// Final status summary
	if lastTaskStatus != "" {
		logger.Info("[DeploymentManager] Final task status for service %s:\n%s", swarmServiceName, lastTaskStatus)
	}

	// Get container ID from service tasks
	// In Swarm, we need to inspect the service and get the task's container ID
	inspectArgs := []string{"service", "inspect", swarmServiceName, "--format", "{{.ID}}"}
	inspectCmd := exec.CommandContext(ctx, "docker", inspectArgs...)
	var inspectStdout bytes.Buffer
	inspectCmd.Stdout = &inspectStdout
	if err := inspectCmd.Run(); err == nil {
		serviceID = strings.TrimSpace(inspectStdout.String())
	}

	// Get tasks for this service to find the container ID
	taskArgs := []string{"service", "ps", swarmServiceName, "--format", "{{.ID}}", "--no-trunc"}
	taskCmd := exec.CommandContext(ctx, "docker", taskArgs...)
	var taskStdout bytes.Buffer
	taskCmd.Stdout = &taskStdout
	containerID = ""
	if err := taskCmd.Run(); err == nil {
		taskIDs := strings.TrimSpace(taskStdout.String())
		if taskIDs != "" {
			taskIDList := strings.Split(taskIDs, "\n")
			if len(taskIDList) > 0 {
				// Get container ID from the first task
				taskID := strings.TrimSpace(taskIDList[0])
				if taskID != "" {
					// Inspect the task to get container ID and check for errors
					taskInspectArgs := []string{"inspect", taskID, "--format", "{{.Status.ContainerStatus.ContainerID}}"}
					taskInspectCmd := exec.CommandContext(ctx, "docker", taskInspectArgs...)
					var taskInspectStdout bytes.Buffer
					taskInspectCmd.Stdout = &taskInspectStdout
					if err := taskInspectCmd.Run(); err == nil {
						containerID = strings.TrimSpace(taskInspectStdout.String())
					}

					// Also check task error message and state
					taskErrorArgs := []string{"inspect", taskID, "--format", "{{.Status.Err}}"}
					taskErrorCmd := exec.CommandContext(ctx, "docker", taskErrorArgs...)
					var taskErrorStdout bytes.Buffer
					taskErrorCmd.Stdout = &taskErrorStdout
					if err := taskErrorCmd.Run(); err == nil {
						taskError := strings.TrimSpace(taskErrorStdout.String())
						if taskError != "" && taskError != "<no value>" {
							logger.Error("[DeploymentManager] Task %s for service %s has error: %s", taskID[:12], swarmServiceName, taskError)
						}
					}

					// Check task state and exit code
					taskStateArgs := []string{"inspect", taskID, "--format", "{{.Status.State}}\t{{.Status.ContainerStatus.ExitCode}}"}
					taskStateCmd := exec.CommandContext(ctx, "docker", taskStateArgs...)
					var taskStateStdout bytes.Buffer
					taskStateCmd.Stdout = &taskStateStdout
					if err := taskStateCmd.Run(); err == nil {
						taskState := strings.TrimSpace(taskStateStdout.String())
						if taskState != "" {
							logger.Info("[DeploymentManager] Task %s state: %s", taskID[:12], taskState)
							// If task exited, try to get service logs (Swarm services log differently)
							if strings.Contains(taskState, "complete") || strings.Contains(taskState, "shutdown") {
								// Try to get service logs (Swarm aggregates logs from all tasks)
								logsArgs := []string{"service", "logs", "--tail", "50", "--raw", swarmServiceName}
								logsCmd := exec.CommandContext(ctx, "docker", logsArgs...)
								var logsStdout bytes.Buffer
								var logsStderr bytes.Buffer
								logsCmd.Stdout = &logsStdout
								logsCmd.Stderr = &logsStderr
								if err := logsCmd.Run(); err == nil {
									logs := strings.TrimSpace(logsStdout.String())
									if logs != "" {
										logger.Error("[DeploymentManager] Service %s logs (last 50 lines):\n%s", swarmServiceName, logs)
										persistDeploymentServiceLogSnapshot(ctx, config.DeploymentID, swarmServiceName, dm.nodeID, logs)
									}
								} else {
									// Fallback: try container logs if we have container ID
									if containerID != "" {
										containerLogsArgs := []string{"logs", "--tail", "50", containerID}
										containerLogsCmd := exec.CommandContext(ctx, "docker", containerLogsArgs...)
										var containerLogsStdout bytes.Buffer
										var containerLogsStderr bytes.Buffer
										containerLogsCmd.Stdout = &containerLogsStdout
										containerLogsCmd.Stderr = &containerLogsStderr
										if err := containerLogsCmd.Run(); err == nil {
											logs := strings.TrimSpace(containerLogsStdout.String())
											if logs != "" {
												logger.Error("[DeploymentManager] Container %s logs (last 50 lines):\n%s", containerID[:12], logs)
											}
											errLogs := strings.TrimSpace(containerLogsStderr.String())
											if errLogs != "" {
												logger.Error("[DeploymentManager] Container %s stderr (last 50 lines):\n%s", containerID[:12], errLogs)
											}
										}
									}
								}
							}
						}
					}
				}
			}
		} else {
			logger.Warn("[DeploymentManager] Service %s has no tasks - service may be failing to start. Check: docker service ps %s", swarmServiceName, swarmServiceName)
		}
	}

	// If we couldn't get container ID from task, we'll use the service ID as a placeholder
	// The container will be created by Swarm and we can look it up later
	if containerID == "" {
		logger.Warn("[DeploymentManager] Could not get container ID from Swarm service %s tasks - will look up later", swarmServiceName)
		// Try to find container by service label
		filterArgs := make(client.Filters)
		filterArgs.Add("label", fmt.Sprintf("com.docker.swarm.service.name=%s", swarmServiceName))
		containersResult, _ := dm.dockerClient.ContainerList(ctx, client.ContainerListOptions{
			All:     true,
			Filters: filterArgs,
		})
		if len(containersResult.Items) > 0 {
			containerID = containersResult.Items[0].ID
		}
	}

	// The service was created above, so every task it has had belongs to this
	// rollout, including the ones that stopped while it was being inspected.
	convergedTask, err := dm.waitForSwarmServiceConverged(ctx, config.DeploymentID, swarmServiceName, newSwarmRolloutWatch(swarmServiceName, nil))
	if err != nil {
		return "", "", err
	}
	if convergedTask.ServiceID != "" {
		serviceID = convergedTask.ServiceID
	}
	containerID = convergedTask.ContainerID
	return serviceID, containerID, nil
}

// updateSwarmService updates an existing Swarm service with new configuration
// This enables zero-downtime deployments by using docker service update with start-first strategy
func (dm *DeploymentManager) updateSwarmService(ctx context.Context, config *DeploymentConfig, serviceName string, replicaIndex int, swarmServiceName string, mountFlags []string, markMutationAttempted func()) (serviceID string, containerID string, retErr error) {
	// Get routing rules for this deployment
	routings, _ := database.GetDeploymentRoutings(config.DeploymentID)

	// Prepare labels
	labels := map[string]string{
		"cloud.obiente.managed":       "true",
		"cloud.obiente.deployment_id": config.DeploymentID,
		"cloud.obiente.domain":        config.Domain,
		"cloud.obiente.service_name":  serviceName,
		"cloud.obiente.replica":       strconv.Itoa(replicaIndex),
	}

	// Get the actual Swarm network name unless the caller selected an isolated
	// runtime network explicitly.
	sharedNetworkName, sharedNetworkErr := dm.getSwarmNetworkName(ctx)
	if sharedNetworkErr != nil {
		logger.Warn("[DeploymentManager] Failed to get Swarm network name, using fallback: %v", sharedNetworkErr)
		sharedNetworkName = "obiente_obiente-network"
	}
	swarmNetworkName := strings.TrimSpace(config.NetworkName)
	if swarmNetworkName == "" {
		swarmNetworkName = sharedNetworkName
	}

	// Generate Traefik labels from routing rules
	servicePort := config.Port
	traefikLabels := generateTraefikLabels(config.DeploymentID, serviceName, routings, &servicePort, swarmNetworkName)
	for k, v := range traefikLabels {
		labels[k] = v
	}
	// Only set cloud.obiente.traefik if we actually generated Traefik labels
	if len(traefikLabels) > 0 {
		labels["cloud.obiente.traefik"] = "true" // Required for Traefik discovery
	}

	// Determine health check port - same logic as createSwarmService
	healthCheckPort := 0
	if len(routings) > 0 {
		for _, routing := range routings {
			serviceMatches := routing.ServiceName == serviceName ||
				(serviceName == "default" && (routing.ServiceName == "" || routing.ServiceName == "default")) ||
				(routing.ServiceName == "default" && serviceName == "")

			if serviceMatches && routing.TargetPort > 0 {
				healthCheckPort = routing.TargetPort
				break
			}
		}
		if healthCheckPort == 0 {
			for _, routing := range routings {
				if routing.TargetPort > 0 {
					healthCheckPort = routing.TargetPort
					break
				}
			}
		}
	}
	if healthCheckPort == 0 && config.Port > 0 {
		healthCheckPort = config.Port
	}

	// Add custom labels
	for k, v := range config.Labels {
		labels[k] = v
	}

	// Prepare environment variables
	env := []string{}
	for k, v := range config.EnvVars {
		env = append(env, fmt.Sprintf("%s=%s", k, v))
	}

	// Build docker service update command
	args := []string{"service", "update",
		"--detach=true",
		"--with-registry-auth=true", // Enable registry auth for private images
	}
	if config.NetworkName != "" && swarmNetworkName != sharedNetworkName {
		existingNetworks, err := existingSwarmServiceNetworkNames(ctx, swarmServiceName)
		if err != nil {
			return "", "", fmt.Errorf("inspect existing service networks before isolation migration: %w", err)
		}
		// Network inspection is authoritative here. A previous stack name or
		// control-plane network selection may differ from today's resolved shared
		// name, so remove every inspected attachment except the isolated target.
		args = append(args, swarmServiceNetworkUpdateArgs(existingNetworks, swarmNetworkName)...)
	}

	// Reconcile platform-owned labels as desired state. Swarm's --label-add only
	// merges keys, so obsolete routers, middleware, or provider network labels
	// must be removed explicitly while unrelated external labels are preserved.
	existingLabels, err := existingSwarmServiceLabels(ctx, swarmServiceName)
	if err != nil {
		return "", "", fmt.Errorf("inspect existing service labels before update: %w", err)
	}
	args = append(args, swarmServiceLabelUpdateArgs(existingLabels, labels)...)

	// Update environment variables. Swarm retains keys that are not explicitly
	// removed, so remove stale keys before applying the desired set.
	args = append(args, swarmEnvUpdateArgs(existingSwarmServiceEnvNames(ctx, swarmServiceName), env)...)

	for _, target := range existingSwarmServiceMountTargets(ctx, swarmServiceName) {
		args = append(args, "--mount-rm", target)
	}
	for _, mountFlag := range mountFlags {
		args = append(args, "--mount-add", mountFlag)
	}
	existingConstraints, err := existingSwarmServiceConstraints(ctx, swarmServiceName)
	if err != nil {
		return "", "", err
	}
	if len(mountFlags) > 0 && strings.TrimSpace(config.TargetNodeID) == "" {
		return "", "", fmt.Errorf("target node is required for Swarm services with local bind volumes")
	}
	placementArgs, err := swarmNodePlacementUpdateArgs(existingConstraints, config.TargetNodeID, len(mountFlags) > 0)
	if err != nil {
		return "", "", err
	}
	args = append(args, placementArgs...)

	// Update health check based on configuration
	// Check healthcheck type (default to UNSPECIFIED if not set)
	healthcheckType := int32(0) // HEALTHCHECK_TYPE_UNSPECIFIED
	if config.HealthcheckType != nil {
		healthcheckType = *config.HealthcheckType
	}

	healthcheckConfigured := false
	// Only add healthcheck if not explicitly disabled
	if healthcheckType != 1 { // 1 = HEALTHCHECK_DISABLED
		// Determine effective health check port
		effectiveHealthCheckPort := healthCheckPort
		if config.HealthcheckPort != nil && *config.HealthcheckPort > 0 {
			effectiveHealthCheckPort = int(*config.HealthcheckPort)
		}

		switch healthcheckType {
		case 2: // HEALTHCHECK_TCP
			if effectiveHealthCheckPort > 0 {
				healthCheckCmd := tcpHealthcheckCommand(effectiveHealthCheckPort, false)
				args = append(args,
					"--health-cmd", healthCheckCmd,
					"--health-interval", "30s",
					"--health-timeout", "10s",
					"--health-retries", "3",
					"--health-start-period", "40s",
				)
				healthcheckConfigured = true
				args = append(args, "--label-add", "cloud.obiente.healthcheck_source=platform")
				logger.Info("[DeploymentManager] Updated TCP health check for Swarm service %s on port %d", swarmServiceName, effectiveHealthCheckPort)
			}

		case 3: // HEALTHCHECK_HTTP
			if effectiveHealthCheckPort > 0 {
				path := "/"
				if config.HealthcheckPath != nil && *config.HealthcheckPath != "" {
					path = *config.HealthcheckPath
				}
				expectedStatus := 200
				if config.HealthcheckExpectedStatus != nil && *config.HealthcheckExpectedStatus > 0 {
					expectedStatus = int(*config.HealthcheckExpectedStatus)
				}
				healthCheckCmd := httpHealthcheckCommand(effectiveHealthCheckPort, path, expectedStatus)
				args = append(args,
					"--health-cmd", healthCheckCmd,
					"--health-interval", "30s",
					"--health-timeout", "10s",
					"--health-retries", "3",
					"--health-start-period", "40s",
				)
				healthcheckConfigured = true
				args = append(args, "--label-add", "cloud.obiente.healthcheck_source=platform")
				logger.Info("[DeploymentManager] Updated HTTP health check for Swarm service %s on port %d%s (expecting %d)", swarmServiceName, effectiveHealthCheckPort, path, expectedStatus)
			}

		case 4: // HEALTHCHECK_CUSTOM
			if config.HealthcheckCustomCommand != nil && *config.HealthcheckCustomCommand != "" {
				args = append(args,
					"--health-cmd", *config.HealthcheckCustomCommand,
					"--health-interval", "30s",
					"--health-timeout", "10s",
					"--health-retries", "3",
					"--health-start-period", "40s",
				)
				healthcheckConfigured = true
				args = append(args, "--label-add", "cloud.obiente.healthcheck_source=platform")
				logger.Info("[DeploymentManager] Updated custom health check for Swarm service %s: %s", swarmServiceName, *config.HealthcheckCustomCommand)
			}

		default: // HEALTHCHECK_TYPE_UNSPECIFIED (0) - auto-detect
			if effectiveHealthCheckPort > 0 && len(routings) > 0 {
				healthCheckCmd := tcpHealthcheckCommand(effectiveHealthCheckPort, true)
				args = append(args,
					"--health-cmd", healthCheckCmd,
					"--health-interval", "30s",
					"--health-timeout", "10s",
					"--health-retries", "3",
					"--health-start-period", "40s",
				)
				healthcheckConfigured = true
				args = append(args, "--label-add", "cloud.obiente.healthcheck_source=platform")
				logger.Info("[DeploymentManager] Updated auto TCP health check for Swarm service %s on port %d (routing exists)", swarmServiceName, effectiveHealthCheckPort)
			} else {
				logger.Info("[DeploymentManager] No health check for Swarm service %s - type unspecified and no routing rules", swarmServiceName)
			}
		}
	}
	if !healthcheckConfigured {
		if healthcheckType != 0 {
			logger.Info("[DeploymentManager] Disabling health check for Swarm service %s because it is explicitly disabled or invalid", swarmServiceName)
			args = append(args, swarmDisableHealthcheckArgs()...)
			args = append(args, "--label-add", "cloud.obiente.healthcheck_source=disabled")
		} else if existingSwarmServiceUsesPlatformHealthcheck(ctx, swarmServiceName) {
			logger.Info("[DeploymentManager] Removing platform health check override for Swarm service %s and restoring the image-defined check", swarmServiceName)
			args = append(args, swarmRestoreImageHealthcheckArgs()...)
			args = append(args, "--label-add", "cloud.obiente.healthcheck_source=image")
		} else {
			logger.Info("[DeploymentManager] Preserving image-defined health check for Swarm service %s", swarmServiceName)
		}
	}

	// Update resource limits
	args = append(args, "--limit-memory", fmt.Sprintf("%d", config.Memory))

	// CPU: Docker Swarm expects CPU cores, not CPU shares
	cpuCores := float64(config.CPUShares) / 1024.0
	args = append(args, "--limit-cpu", fmt.Sprintf("%.2f", cpuCores))

	// Update small placement reservations for idle workloads. Limits still
	// enforce runtime ceilings, but reservations should not consume the whole node.
	reserveMemory := swarmMemoryReservation(config.Memory)
	args = append(args, "--reserve-memory", fmt.Sprintf("%d", reserveMemory))

	reserveCPU := swarmCPUReservation(cpuCores)
	args = append(args, "--reserve-cpu", fmt.Sprintf("%.2f", reserveCPU))

	// Update restart policy
	args = append(args, swarmRestartPolicyArgs()...)

	// Update config with start-first strategy (ensures zero-downtime)
	args = append(args,
		"--update-failure-action", "rollback",
		"--update-monitor", "60s",
		"--update-parallelism", "1",
		"--update-delay", "10s",
		"--update-order", "start-first",
	)

	// Update rollback config
	args = append(args,
		"--rollback-parallelism", "1",
		"--rollback-delay", "10s",
		"--rollback-order", "start-first",
	)

	// Update image
	args = append(args, "--image", config.Image)

	args = append(args, swarmStartCommandUpdateArgs(config.StartCommand)...)

	// Add service name
	args = append(args, swarmServiceName)

	// Execute docker service update
	// Use a longer timeout context for Docker operations
	dockerCtx, dockerCancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer dockerCancel()

	cmd := exec.CommandContext(dockerCtx, "docker", args...)
	var stderr bytes.Buffer
	var stdout bytes.Buffer
	cmd.Stderr = &stderr
	cmd.Stdout = &stdout
	logger.Info("[DeploymentManager] Updating Swarm service %s with zero-downtime strategy (start-first)", swarmServiceName)
	if err := database.MarkStorageMaterializing(ctx, database.DB, &database.Deployment{}, config.DeploymentID); err != nil {
		return "", "", err
	}
	// Listed before the update, so that only tasks of the previous revision
	// are left out of the count of failed starts. If the tasks cannot be
	// listed now the update still goes ahead, and the wait starts its own
	// watch afterwards.
	endedBeforeUpdate, baselineErr := inspectEndedSwarmTasks(ctx, swarmServiceName)
	if baselineErr != nil {
		logger.Debug("[DeploymentManager] Could not list the tasks of %s before its update: %v", swarmServiceName, baselineErr)
	}
	if markMutationAttempted != nil {
		markMutationAttempted()
	}
	if err := cmd.Run(); err != nil {
		errorOutput := stderr.String()
		stdOutput := stdout.String()
		if dockerCtx.Err() == context.DeadlineExceeded {
			logger.Error("[DeploymentManager] Docker service update timed out after 5 minutes for %s", swarmServiceName)
			return "", "", fmt.Errorf("failed to update Swarm service: operation timed out after 5 minutes")
		} else if dockerCtx.Err() == context.Canceled {
			logger.Error("[DeploymentManager] Docker service update was canceled for %s", swarmServiceName)
			return "", "", fmt.Errorf("failed to update Swarm service: operation was canceled")
		}
		logger.Error("[DeploymentManager] Failed to update Swarm service %s: %v\nStderr: %s\nStdout: %s", swarmServiceName, err, errorOutput, stdOutput)
		return "", "", fmt.Errorf("failed to update Swarm service: %w\nStderr: %s\nStdout: %s", err, errorOutput, stdOutput)
	}
	serviceID = strings.TrimSpace(stdout.String())
	logger.Info("[DeploymentManager] Updated Swarm service %s (ID: %s) - new tasks will start before old ones stop", swarmServiceName, serviceID)

	// The time allowed for the rollout starts now: the update command itself
	// may have taken a while, and that must not count against the service.
	var rollout *swarmRolloutWatch
	if baselineErr == nil {
		rollout = newSwarmRolloutWatch(swarmServiceName, endedBeforeUpdate)
	}
	task, err := dm.waitForSwarmServiceConverged(ctx, config.DeploymentID, swarmServiceName, rollout)
	if err != nil {
		return serviceID, "", err
	}
	if task.ServiceID != "" {
		serviceID = task.ServiceID
	}
	return serviceID, task.ContainerID, nil
}

func terminalSwarmRolloutFailure(err error) bool {
	var rolloutErr *SwarmRolloutError
	return errors.As(err, &rolloutErr)
}

// waitForSwarmServiceConverged waits for a service to reach its running state.
// rollout is the watch that bounds the wait. The caller builds it from the
// tasks that had stopped before it changed the service, so that every task of
// the new revision is counted; nil starts one here, for a service that is only
// being waited on. The service is always inspected before the wait is given
// up, so one that is already running is never reported as timed out.
func (dm *DeploymentManager) waitForSwarmServiceConverged(ctx context.Context, deploymentID, swarmServiceName string, rollout *swarmRolloutWatch) (*swarmConvergedTask, error) {
	policy, err := inspectSwarmServiceRunPolicy(ctx, swarmServiceName)
	if err != nil {
		return nil, err
	}
	requiredRunning := int64(1)
	if policy.desiredReplicas > 0 {
		requiredRunning = policy.desiredReplicas
	}
	// A deployment restarts after any exit, so Swarm never calls a service
	// whose container keeps stopping failed, and a task nothing can schedule
	// stays pending for good. Both must end the wait: the caller holds the
	// deployment in its building state until this returns.
	if rollout == nil {
		rollout, err = watchSwarmRollout(ctx, swarmServiceName)
		if err != nil {
			return nil, err
		}
	}
	rollbackDiagnostics := ""
	for {
		if policy.global {
			policy, err = inspectSwarmServiceRunPolicy(ctx, swarmServiceName)
			if err != nil {
				return nil, err
			}
			requiredRunning = policy.desiredReplicas
		}
		serviceID, updateState, updateMessage, err := dm.inspectSwarmServiceUpdate(ctx, swarmServiceName)
		if err != nil {
			return nil, err
		}

		switch updateState {
		case "", "completed":
			tasks, taskErr := dm.currentRunningSwarmTasks(ctx, swarmServiceName)
			if taskErr == nil && requiredRunning > 0 && int64(len(tasks)) >= requiredRunning {
				task := tasks[0]
				if task.ServiceID == "" {
					task.ServiceID = serviceID
				}
				return task, nil
			}
			summary, summaryErr := inspectSwarmTaskSummary(ctx, swarmServiceName)
			if summaryErr != nil {
				return nil, summaryErr
			}
			if policy.global && requiredRunning == 0 && !summary.active {
				return nil, nil
			}
			if summary.failed && summary.running < requiredRunning && !summary.progressing {
				// Confirming can wait as long as the restart delay of the
				// service, so it gets only the time the rollout has left.
				confirmCtx, stopConfirming := rollout.bound(ctx)
				terminal, confirmErr := confirmSwarmTaskFailureTerminal(confirmCtx, swarmServiceName, policy, summary)
				ranOut := rollout.ranOut(ctx, confirmCtx)
				stopConfirming()
				if confirmErr != nil && !ranOut {
					return nil, confirmErr
				}
				if terminal {
					return nil, &SwarmRolloutError{
						ServiceName: swarmServiceName,
						State:       "failed",
						Message:     "current Swarm task generation failed before reaching the desired replica count",
						Diagnostics: dm.collectSwarmRolloutDiagnostics(ctx, deploymentID, swarmServiceName),
					}
				}
			}
			if !policy.job && summary.running < requiredRunning {
				if givenUp := dm.swarmRolloutGivenUp(ctx, deploymentID, rollout, true); givenUp != nil {
					return nil, givenUp
				}
			}
		case "rollback_started":
			// A start-first update can still be serving the previous task while
			// Docker restores it. Wait for a terminal rollback state before
			// deciding whether availability was preserved.
			if rollbackDiagnostics == "" {
				rollbackDiagnostics = dm.collectSwarmRolloutDiagnostics(ctx, deploymentID, swarmServiceName)
			}
		case "rollback_completed", "rollback_paused", "paused":
			if updateMessage == "" {
				updateMessage = updateState
			}
			diagnostics := dm.collectSwarmRolloutDiagnostics(ctx, deploymentID, swarmServiceName)
			if rollbackDiagnostics != "" {
				diagnostics = truncateSwarmDiagnostic(rollbackDiagnostics + "\n" + diagnostics)
			}
			rolloutErr := &SwarmRolloutError{
				ServiceName: swarmServiceName,
				State:       updateState,
				Message:     updateMessage,
				Diagnostics: diagnostics,
			}
			if updateState == "rollback_completed" {
				if restoredTask, taskErr := dm.currentRunningSwarmTask(ctx, swarmServiceName); taskErr == nil && restoredTask != nil && restoredTask.ContainerID != "" {
					rolloutErr.PreviousRevisionRunning = true
					rolloutErr.ServiceID = restoredTask.ServiceID
					rolloutErr.TaskID = restoredTask.TaskID
					rolloutErr.ContainerID = restoredTask.ContainerID
				}
			}
			return nil, rolloutErr
		}

		if givenUp := dm.swarmRolloutGivenUp(ctx, deploymentID, rollout, false); givenUp != nil {
			return nil, givenUp
		}
		if err := waitForNextSwarmPoll(ctx); err != nil {
			return nil, fmt.Errorf("wait for service %s convergence: %w", swarmServiceName, err)
		}
	}
}

func waitForNextSwarmPoll(ctx context.Context) error {
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func inspectSwarmServiceRunPolicy(ctx context.Context, swarmServiceName string) (swarmServiceRunPolicy, error) {
	cmd := exec.CommandContext(ctx, "docker", "service", "inspect", swarmServiceName, "--format", "{{json .}}")
	output, err := cmd.Output()
	if err != nil {
		return swarmServiceRunPolicy{}, fmt.Errorf("inspect service run policy: %w", err)
	}
	return parseSwarmServiceRunPolicy(output)
}

func parseSwarmServiceRunPolicy(output []byte) (swarmServiceRunPolicy, error) {
	var service struct {
		Spec struct {
			Mode struct {
				Replicated *struct {
					Replicas *uint64 `json:"Replicas"`
				} `json:"Replicated"`
				Global        *struct{} `json:"Global"`
				ReplicatedJob *struct {
					MaxConcurrent    *uint64 `json:"MaxConcurrent"`
					TotalCompletions *uint64 `json:"TotalCompletions"`
				} `json:"ReplicatedJob"`
				GlobalJob *struct{} `json:"GlobalJob"`
			} `json:"Mode"`
			TaskTemplate struct {
				RestartPolicy *struct {
					Condition   string  `json:"Condition"`
					Delay       *int64  `json:"Delay"`
					MaxAttempts *uint64 `json:"MaxAttempts"`
					Window      *int64  `json:"Window"`
				} `json:"RestartPolicy"`
			} `json:"TaskTemplate"`
		} `json:"Spec"`
		ServiceStatus *struct {
			DesiredTasks   uint64 `json:"DesiredTasks"`
			CompletedTasks uint64 `json:"CompletedTasks"`
		} `json:"ServiceStatus"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(output), &service); err != nil {
		return swarmServiceRunPolicy{}, fmt.Errorf("decode service run policy: %w", err)
	}
	policy := swarmServiceRunPolicy{desiredReplicas: -1, desiredCompletions: -1, restartMaxAttempts: -1}
	if service.Spec.Mode.Replicated != nil {
		policy.desiredReplicas = 1
		if service.Spec.Mode.Replicated.Replicas != nil {
			count, err := swarmTaskCount(*service.Spec.Mode.Replicated.Replicas)
			if err != nil {
				return swarmServiceRunPolicy{}, fmt.Errorf("inspect service run policy: replicated task count: %w", err)
			}
			policy.desiredReplicas = count
		}
	} else if service.Spec.Mode.Global != nil {
		policy.global = true
		if service.ServiceStatus == nil {
			return swarmServiceRunPolicy{}, fmt.Errorf("inspect service run policy: global service is missing desired task status")
		}
		count, err := swarmTaskCount(service.ServiceStatus.DesiredTasks)
		if err != nil {
			return swarmServiceRunPolicy{}, fmt.Errorf("inspect service run policy: global task count: %w", err)
		}
		policy.desiredReplicas = count
	} else if service.Spec.Mode.ReplicatedJob != nil {
		policy.job = true
		desired := uint64(1)
		if service.Spec.Mode.ReplicatedJob.MaxConcurrent != nil {
			desired = *service.Spec.Mode.ReplicatedJob.MaxConcurrent
		}
		if service.Spec.Mode.ReplicatedJob.TotalCompletions != nil {
			desired = *service.Spec.Mode.ReplicatedJob.TotalCompletions
		}
		count, err := swarmTaskCount(desired)
		if err != nil {
			return swarmServiceRunPolicy{}, fmt.Errorf("inspect service run policy: replicated job completion count: %w", err)
		}
		policy.desiredCompletions = count
	} else if service.Spec.Mode.GlobalJob != nil {
		policy.job = true
		policy.global = true
		if service.ServiceStatus == nil {
			return swarmServiceRunPolicy{}, fmt.Errorf("inspect service run policy: global job is missing desired task status")
		}
		desired, err := swarmTaskCount(service.ServiceStatus.DesiredTasks)
		if err != nil {
			return swarmServiceRunPolicy{}, fmt.Errorf("inspect service run policy: global job desired task count: %w", err)
		}
		completed, err := swarmTaskCount(service.ServiceStatus.CompletedTasks)
		if err != nil {
			return swarmServiceRunPolicy{}, fmt.Errorf("inspect service run policy: global job completed task count: %w", err)
		}
		if desired > int64(1<<63-1)-completed {
			return swarmServiceRunPolicy{}, fmt.Errorf("inspect service run policy: global job task count exceeds int64")
		}
		policy.desiredCompletions = desired + completed
	}
	if service.Spec.TaskTemplate.RestartPolicy != nil {
		condition := strings.ToLower(strings.TrimSpace(service.Spec.TaskTemplate.RestartPolicy.Condition))
		policy.restartNone = condition == "none"
		policy.restartOnFailure = condition == "on-failure"
		policy.restartAny = condition == "any"
		if service.Spec.TaskTemplate.RestartPolicy.MaxAttempts != nil && *service.Spec.TaskTemplate.RestartPolicy.MaxAttempts > 0 {
			attempts, err := swarmTaskCount(*service.Spec.TaskTemplate.RestartPolicy.MaxAttempts)
			if err != nil {
				return swarmServiceRunPolicy{}, fmt.Errorf("inspect service run policy: restart attempt count: %w", err)
			}
			policy.restartMaxAttempts = attempts
		}
		if service.Spec.TaskTemplate.RestartPolicy.Delay != nil {
			if *service.Spec.TaskTemplate.RestartPolicy.Delay < 0 {
				return swarmServiceRunPolicy{}, fmt.Errorf("inspect service run policy: restart delay cannot be negative")
			}
			policy.restartDelay = time.Duration(*service.Spec.TaskTemplate.RestartPolicy.Delay)
		}
		if service.Spec.TaskTemplate.RestartPolicy.Window != nil {
			if *service.Spec.TaskTemplate.RestartPolicy.Window < 0 {
				return swarmServiceRunPolicy{}, fmt.Errorf("inspect service run policy: restart window cannot be negative")
			}
			policy.restartWindow = time.Duration(*service.Spec.TaskTemplate.RestartPolicy.Window)
		}
	}
	return policy, nil
}

func swarmTaskCount(value uint64) (int64, error) {
	if value > uint64(1<<63-1) {
		return 0, fmt.Errorf("%d exceeds int64", value)
	}
	return int64(value), nil
}

func parseSwarmTaskSummary(output string) swarmTaskSummary {
	var summary swarmTaskSummary
	currentFailed := false
	countingFailedAttempts := false
	currentFailedAttempts := int64(0)
	flushFailedAttempts := func() {
		if currentFailed && currentFailedAttempts > summary.failedAttempts {
			summary.failedAttempts = currentFailedAttempts
		}
	}
	for _, line := range strings.Split(strings.TrimSpace(output), "\n") {
		parts := strings.SplitN(strings.TrimSpace(line), "\t", 4)
		if len(parts) < 3 {
			continue
		}
		name := strings.TrimSpace(parts[0])
		historical := strings.HasPrefix(name, "\\_") || strings.HasPrefix(name, "_")
		current := strings.ToLower(strings.TrimSpace(parts[1]))
		desired := strings.ToLower(strings.TrimSpace(parts[2]))
		taskErr := ""
		if len(parts) == 4 {
			taskErr = strings.TrimSpace(parts[3])
		}
		isFailed := strings.HasPrefix(current, "failed") || strings.HasPrefix(current, "rejected") || taskErr != ""
		if !historical {
			flushFailedAttempts()
			currentFailed = isFailed
			countingFailedAttempts = isFailed
			currentFailedAttempts = 0
		}
		if countingFailedAttempts {
			if isFailed {
				currentFailedAttempts++
			} else {
				countingFailedAttempts = false
			}
		}
		if historical {
			continue
		}
		isRunning := desired == "running" && strings.HasPrefix(current, "running") && !isFailed
		isProgressing := desired == "running" && !isRunning && !isFailed
		if isRunning {
			summary.running++
		}
		if isProgressing {
			summary.progressing = true
		}
		if isRunning || isProgressing {
			summary.active = true
		}
		if strings.HasPrefix(current, "complete") && taskErr == "" {
			summary.completed = true
			summary.completedCount++
		}
		if isFailed {
			summary.failed = true
		}
	}
	flushFailedAttempts()
	return summary
}

func inspectSwarmTaskSummary(ctx context.Context, swarmServiceName string) (swarmTaskSummary, error) {
	cmd := exec.CommandContext(ctx, "docker", "service", "ps", swarmServiceName, "--no-trunc", "--format", "{{.Name}}\t{{.CurrentState}}\t{{.DesiredState}}\t{{.Error}}")
	output, err := cmd.CombinedOutput()
	if err != nil {
		return swarmTaskSummary{}, fmt.Errorf("inspect service tasks: %w (%s)", err, strings.TrimSpace(string(output)))
	}
	return parseSwarmTaskSummary(string(output)), nil
}

// deploymentRestartDelay spaces out restarts of a tenant container. Swarm has
// no restart backoff, so a container that exits immediately is otherwise
// recreated every few seconds forever. Each cycle allocates a network
// endpoint, a snapshot and a task record, and sustained churn of that kind
// degrades the Docker daemon for every other workload on the node.
const deploymentRestartDelay = 30 * time.Second

func swarmRestartPolicyArgs() []string {
	return []string{
		"--restart-condition", "any",
		"--restart-delay", deploymentRestartDelay.String(),
	}
}

func swarmTaskFailureIsTerminal(policy swarmServiceRunPolicy, summary swarmTaskSummary) bool {
	if !summary.failed {
		return false
	}
	if !policy.restartOnFailure && !policy.restartAny {
		return true
	}
	// When Window is configured, Docker only counts failures within that
	// interval. The aggregate task history does not reveal when the scheduler
	// reset its attempt counter, so it cannot prove exhaustion on its own.
	if policy.restartWindow > 0 {
		return false
	}
	// MaxAttempts counts retries after the initial execution, while
	// failedAttempts counts every failed task generation including the first.
	return policy.restartMaxAttempts >= 0 && summary.failedAttempts > policy.restartMaxAttempts
}

func confirmSwarmTaskFailureTerminal(ctx context.Context, swarmServiceName string, policy swarmServiceRunPolicy, summary swarmTaskSummary) (bool, error) {
	if swarmTaskFailureIsTerminal(policy, summary) {
		return true, nil
	}
	if !summary.failed || policy.restartWindow <= 0 || policy.restartMaxAttempts < 0 || summary.failedAttempts <= policy.restartMaxAttempts {
		return false, nil
	}

	// With a restart window, rely on the scheduler rather than historical
	// failure arithmetic. Wait beyond the configured retry delay, then require
	// the complete task summary to remain unchanged before treating it as final.
	stabilityDelay := policy.restartDelay + 2*time.Second
	if stabilityDelay < policy.restartDelay {
		stabilityDelay = time.Duration(1<<63 - 1)
	}
	timer := time.NewTimer(stabilityDelay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case <-timer.C:
	}

	after, err := inspectSwarmTaskSummary(ctx, swarmServiceName)
	if err != nil {
		return false, err
	}
	return after == summary, nil
}

func successfulSwarmTaskCount(policy swarmServiceRunPolicy, summary swarmTaskSummary) int64 {
	if policy.job {
		return summary.completedCount
	}
	return summary.running
}

func (dm *DeploymentManager) inspectSwarmStackServiceConverged(ctx context.Context, deploymentID, swarmServiceName, ignoredRollbackFingerprint string) (bool, error) {
	policy, err := inspectSwarmServiceRunPolicy(ctx, swarmServiceName)
	if err != nil {
		return false, err
	}

	_, updateState, updateMessage, err := dm.inspectSwarmServiceUpdate(ctx, swarmServiceName)
	if err != nil {
		return false, err
	}
	if ignoredRollbackFingerprint != "" && updateState == "rollback_completed" {
		currentFingerprint, fingerprintErr := swarmServiceUpdateFingerprint(ctx, swarmServiceName)
		if fingerprintErr != nil {
			return false, fingerprintErr
		}
		if currentFingerprint == ignoredRollbackFingerprint {
			updateState = ""
		}
	}
	switch updateState {
	case "paused", "rollback_completed", "rollback_paused":
		return false, &SwarmRolloutError{
			ServiceName: swarmServiceName,
			State:       updateState,
			Message:     updateMessage,
			Diagnostics: dm.collectSwarmRolloutDiagnostics(ctx, deploymentID, swarmServiceName),
		}
	case "rollback_started":
		return false, nil
	}
	if updateState != "" && updateState != "completed" {
		return false, nil
	}

	summary, err := inspectSwarmTaskSummary(ctx, swarmServiceName)
	if err != nil {
		return false, err
	}
	if !policy.job && policy.desiredReplicas == 0 && !summary.active {
		return true, nil
	}
	terminalFailure := false
	if summary.failed && !summary.progressing {
		terminalFailure, err = confirmSwarmTaskFailureTerminal(ctx, swarmServiceName, policy, summary)
		if err != nil {
			return false, err
		}
	}
	if terminalFailure {
		return false, &SwarmRolloutError{
			ServiceName: swarmServiceName,
			State:       "failed",
			Message:     "Swarm service did not reach its desired task state",
			Diagnostics: dm.collectSwarmRolloutDiagnostics(ctx, deploymentID, swarmServiceName),
		}
	}
	requiredSuccessful := policy.desiredReplicas
	if policy.job {
		requiredSuccessful = policy.desiredCompletions
	}
	if !policy.job && requiredSuccessful < 1 {
		requiredSuccessful = 1
	}
	successfulTasks := successfulSwarmTaskCount(policy, summary)
	return !summary.failed && !summary.progressing && successfulTasks >= requiredSuccessful, nil
}

func (dm *DeploymentManager) waitForSwarmStackServiceConverged(ctx context.Context, deploymentID, swarmServiceName, ignoredRollbackFingerprint string) error {
	rollout, countStops, err := watchSwarmStackServiceRollout(ctx, swarmServiceName)
	if err != nil {
		return err
	}
	for {
		converged, err := dm.inspectSwarmStackServiceWithinRollout(ctx, deploymentID, swarmServiceName, ignoredRollbackFingerprint, rollout)
		if err != nil {
			return err
		}
		if converged {
			return nil
		}
		if givenUp := dm.swarmRolloutGivenUp(ctx, deploymentID, rollout, countStops); givenUp != nil {
			return givenUp
		}
		if err := waitForNextSwarmPoll(ctx); err != nil {
			return fmt.Errorf("wait for service %s convergence: %w", swarmServiceName, err)
		}
	}
}

// inspectSwarmStackServiceWithinRollout inspects a service of a stack without
// outlasting its rollout. Confirming that a failure is final can wait as long
// as the restart delay of the service; when the rollout runs out of time in
// the meantime the service is reported as not converged, and the caller gives
// the rollout up as timed out.
func (dm *DeploymentManager) inspectSwarmStackServiceWithinRollout(ctx context.Context, deploymentID, swarmServiceName, ignoredRollbackFingerprint string, rollout *swarmRolloutWatch) (bool, error) {
	inspectCtx, stopInspecting := rollout.bound(ctx)
	defer stopInspecting()
	converged, err := dm.inspectSwarmStackServiceConverged(inspectCtx, deploymentID, swarmServiceName, ignoredRollbackFingerprint)
	if err != nil && !terminalSwarmRolloutFailure(err) && rollout.ranOut(ctx, inspectCtx) {
		return false, nil
	}
	return converged, err
}

// watchSwarmStackServiceRollout starts the watch that bounds the wait for one
// service of a stack. It also reports whether stopped tasks count against the
// rollout: the tasks of a job are meant to end.
func watchSwarmStackServiceRollout(ctx context.Context, swarmServiceName string) (*swarmRolloutWatch, bool, error) {
	policy, err := inspectSwarmServiceRunPolicy(ctx, swarmServiceName)
	if err != nil {
		return nil, false, err
	}
	rollout, err := watchSwarmRollout(ctx, swarmServiceName)
	if err != nil {
		return nil, false, err
	}
	return rollout, !policy.job, nil
}

func (dm *DeploymentManager) collectSwarmRolloutDiagnostics(ctx context.Context, deploymentID, swarmServiceName string) string {
	diagnosticCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	psArgs := []string{"service", "ps", swarmServiceName, "--no-trunc", "--format", "{{.ID}}\t{{.Name}}\t{{.Image}}\t{{.CurrentState}}\t{{.Error}}"}
	psCmd := exec.CommandContext(diagnosticCtx, "docker", psArgs...)
	var psOutput bytes.Buffer
	var psStderr bytes.Buffer
	psCmd.Stdout = &psOutput
	psCmd.Stderr = &psStderr
	if err := psCmd.Run(); err != nil {
		return truncateSwarmDiagnostic(fmt.Sprintf("unable to inspect tasks: %v (%s)", err, strings.TrimSpace(psStderr.String())))
	}

	diagnostics := strings.TrimSpace(psOutput.String())
	for _, line := range strings.Split(diagnostics, "\n") {
		parts := strings.SplitN(line, "\t", 5)
		if len(parts) < 5 || strings.TrimSpace(parts[4]) == "" {
			continue
		}
		taskID := strings.TrimSpace(parts[0])
		inspectCmd := exec.CommandContext(diagnosticCtx, "docker", "inspect", taskID, "--format", "{{.Status.Err}}\t{{if .Status.ContainerStatus}}{{.Status.ContainerStatus.ExitCode}}\t{{.Status.ContainerStatus.ContainerID}}{{end}}")
		if inspectOutput, err := inspectCmd.Output(); err == nil {
			inspectParts := strings.SplitN(strings.TrimSpace(string(inspectOutput)), "\t", 3)
			diagnostics += "\nfailed task: " + strings.TrimSpace(string(inspectOutput))
			if len(inspectParts) == 3 && strings.TrimSpace(inspectParts[2]) != "" {
				containerID := strings.TrimSpace(inspectParts[2])
				healthCmd := exec.CommandContext(diagnosticCtx, "docker", "inspect", containerID, "--format", "{{if .State.Health}}{{range .State.Health.Log}}{{.Output}}{{end}}{{end}}")
				if healthOutput, healthErr := healthCmd.Output(); healthErr == nil && strings.TrimSpace(string(healthOutput)) != "" {
					diagnostics += "\nhealth check: " + strings.TrimSpace(string(healthOutput))
				}
			}
		}
		break
	}

	logsCmd := exec.CommandContext(diagnosticCtx, "docker", "service", "logs", "--tail", "100", swarmServiceName)
	if logs, err := logsCmd.CombinedOutput(); err == nil && strings.TrimSpace(string(logs)) != "" {
		persistDeploymentServiceLogSnapshot(ctx, deploymentID, swarmServiceName, dm.nodeID, string(logs))
	}

	return truncateSwarmDiagnostic(diagnostics)
}

func truncateSwarmDiagnostic(value string) string {
	const maxDiagnosticBytes = 6000
	value = strings.TrimSpace(value)
	if len(value) <= maxDiagnosticBytes {
		return value
	}
	return strings.TrimSpace(value[:maxDiagnosticBytes]) + "..."
}

func (dm *DeploymentManager) inspectSwarmServiceUpdate(ctx context.Context, swarmServiceName string) (serviceID string, state string, message string, err error) {
	inspectArgs := []string{"service", "inspect", swarmServiceName, "--format", "{{.ID}}\t{{if .UpdateStatus}}{{.UpdateStatus.State}}\t{{.UpdateStatus.Message}}{{end}}"}
	cmd := exec.CommandContext(ctx, "docker", inspectArgs...)
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", "", "", fmt.Errorf("failed to inspect swarm service %s: %w (stderr: %s)", swarmServiceName, err, stderr.String())
	}

	parts := strings.SplitN(strings.TrimSpace(stdout.String()), "\t", 3)
	if len(parts) > 0 {
		serviceID = strings.TrimSpace(parts[0])
	}
	if len(parts) > 1 {
		state = strings.TrimSpace(parts[1])
	}
	if len(parts) > 2 {
		message = strings.TrimSpace(parts[2])
	}
	return serviceID, state, message, nil
}

func (dm *DeploymentManager) currentRunningSwarmTask(ctx context.Context, swarmServiceName string) (*swarmConvergedTask, error) {
	tasks, err := dm.currentRunningSwarmTasks(ctx, swarmServiceName)
	if err != nil {
		return nil, err
	}
	if len(tasks) == 0 {
		return nil, fmt.Errorf("no converged running task found for swarm service %s", swarmServiceName)
	}
	return tasks[0], nil
}

func (dm *DeploymentManager) currentRunningSwarmTasks(ctx context.Context, swarmServiceName string) ([]*swarmConvergedTask, error) {
	taskArgs := []string{"service", "ps", swarmServiceName, "--format", "{{.ID}}\t{{.CurrentState}}\t{{.DesiredState}}\t{{.Error}}", "--no-trunc"}
	cmd := exec.CommandContext(ctx, "docker", taskArgs...)
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("failed to inspect swarm tasks for %s: %w (stderr: %s)", swarmServiceName, err, stderr.String())
	}

	var tasks []*swarmConvergedTask
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 4)
		if len(parts) < 3 {
			continue
		}
		taskID := strings.TrimSpace(parts[0])
		currentState := strings.ToLower(strings.TrimSpace(parts[1]))
		desiredState := strings.ToLower(strings.TrimSpace(parts[2]))
		taskError := ""
		if len(parts) >= 4 {
			taskError = strings.TrimSpace(parts[3])
		}
		if desiredState != "running" || !strings.Contains(currentState, "running") || taskError != "" {
			continue
		}

		inspectArgs := []string{"inspect", taskID, "--format", "{{.ServiceID}}\t{{.Status.ContainerStatus.ContainerID}}"}
		inspectCmd := exec.CommandContext(ctx, "docker", inspectArgs...)
		var inspectStdout bytes.Buffer
		var inspectStderr bytes.Buffer
		inspectCmd.Stdout = &inspectStdout
		inspectCmd.Stderr = &inspectStderr
		if err := inspectCmd.Run(); err != nil {
			return nil, fmt.Errorf("failed to inspect swarm task %s: %w (stderr: %s)", taskID, err, inspectStderr.String())
		}

		taskParts := strings.SplitN(strings.TrimSpace(inspectStdout.String()), "\t", 2)
		task := &swarmConvergedTask{TaskID: taskID}
		if len(taskParts) > 0 {
			task.ServiceID = strings.TrimSpace(taskParts[0])
		}
		if len(taskParts) > 1 {
			task.ContainerID = strings.TrimSpace(taskParts[1])
		}
		if task.ContainerID != "" {
			tasks = append(tasks, task)
		}
	}
	return tasks, nil
}

// removeContainerByName removes a container by name (used for cleanup before creating new containers)
func (dm *DeploymentManager) removeContainerByName(ctx context.Context, deploymentID, containerName string) (runtimeChanged bool, retErr error) {
	// Try to find container by name
	containersResult, err := dm.dockerClient.ContainerList(ctx, client.ContainerListOptions{
		All:     true,
		Filters: func() client.Filters { f := make(client.Filters); f.Add("name", containerName); return f }(),
	})
	containers := containersResult.Items
	if err != nil {
		return false, fmt.Errorf("failed to list containers: %w", err)
	}

	// Remove all containers with this name (should only be one, but handle multiple)
	for _, container := range containers {
		// Check if any of the container names match
		for _, name := range container.Names {
			if strings.TrimPrefix(name, "/") == containerName {
				// Removing a previous writable layer also changes the inventory,
				// even when creation of its replacement subsequently fails.
				if err := database.MarkStorageMaterializing(ctx, database.DB, &database.Deployment{}, deploymentID); err != nil {
					return runtimeChanged, err
				}
				// Stop container first if running
				if container.State == "running" {
					if err := dm.dockerHelper.StopContainer(ctx, container.ID, 10*time.Second); err != nil {
						logger.Warn("[DeploymentManager] Failed to stop container %s: %v", container.ID[:12], err)
					} else {
						runtimeChanged = true
					}
				}

				// Remove container
				if err := dm.dockerHelper.RemoveContainer(ctx, container.ID, true); err != nil {
					return runtimeChanged, fmt.Errorf("failed to remove container %s: %w", container.ID[:12], err)
				}

				logger.Info("[DeploymentManager] Removed existing container %s (%s)", containerName, container.ID[:12])
				return true, nil
			}
		}
	}

	// Container not found - that's OK, just return
	return false, nil
}
