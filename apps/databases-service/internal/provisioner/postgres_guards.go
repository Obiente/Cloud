package provisioner

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// postgresClientCheckInterval is how often a busy backend checks that its
// client is still connected. PostgreSQL does not check by default, so a query
// whose client timed out and disconnected keeps running to completion while
// the client retries on a new connection.
const postgresClientCheckInterval = "10s"

// postgresManagedLimitSetting records, on the server itself, the temp file
// limit the platform last applied. It is what tells a limit the platform set
// for an earlier plan, which has to follow the plan, from one an operator
// chose by hand, which is left alone. It lives in the data directory, so it
// survives restarts of both the database and the control plane.
const postgresManagedLimitSetting = "obiente.temp_file_limit_kb"

const (
	postgresReloadChecks     = 6
	postgresReloadCheckDelay = 500 * time.Millisecond
)

// postgresSession runs statements in one session on a database server and
// returns what the last one printed, columns separated by "|".
type postgresSession func(ctx context.Context, statements ...string) (string, error)

// postgresGuardState is what a server currently runs with.
type postgresGuardState struct {
	tempLimitKB    string // "-1" while unlimited
	managedLimitKB string // the limit the platform last applied; empty if it never did
	clientCheck    string // "0" while off; empty on servers without the setting
}

const postgresGuardStateSQL = `SELECT (SELECT setting FROM pg_settings WHERE name = 'temp_file_limit'), ` +
	`coalesce(current_setting('` + postgresManagedLimitSetting + `', true), ''), ` +
	`coalesce((SELECT setting FROM pg_settings WHERE name = 'client_connection_check_interval'), '')`

func parsePostgresGuardState(output string) (postgresGuardState, error) {
	fields := strings.Split(strings.TrimSpace(output), "|")
	if len(fields) != 3 || fields[0] == "" {
		return postgresGuardState{}, fmt.Errorf("unexpected server settings %q", output)
	}
	return postgresGuardState{tempLimitKB: fields[0], managedLimitKB: fields[1], clientCheck: fields[2]}, nil
}

// postgresGuardStatements lists what has to change for a server to carry the
// plan's guards. An empty list means the server is where it should be.
//
// The temp file limit is set while the server is unlimited, and replaced when
// it still holds the value the platform applied for a different plan. Any
// other value was chosen by an operator and stays.
func postgresGuardStatements(state postgresGuardState, tempLimitKB int64) []string {
	var statements []string
	desired := strconv.FormatInt(tempLimitKB, 10)
	unlimited := state.tempLimitKB == "-1"
	outdated := state.managedLimitKB != "" && state.managedLimitKB == state.tempLimitKB && state.managedLimitKB != desired
	if tempLimitKB > 0 && (unlimited || outdated) {
		statements = append(statements,
			fmt.Sprintf("ALTER SYSTEM SET temp_file_limit = '%skB'", desired),
			// Defining the setting in the session first lets ALTER SYSTEM accept
			// a name the server has not seen before.
			fmt.Sprintf("SET %s = '%s'", postgresManagedLimitSetting, desired),
			fmt.Sprintf("ALTER SYSTEM SET %s = '%s'", postgresManagedLimitSetting, desired),
		)
	}
	if state.clientCheck == "0" {
		statements = append(statements, fmt.Sprintf("ALTER SYSTEM SET client_connection_check_interval = '%s'", postgresClientCheckInterval))
	}
	return statements
}

// ensurePostgresGuards brings a server's settings in line with the plan and
// confirms they are in effect. It reports whether anything was changed.
func ensurePostgresGuards(ctx context.Context, run postgresSession, tempLimitKB int64, reloadDelay time.Duration) (bool, error) {
	read := func() (postgresGuardState, error) {
		output, err := run(ctx, postgresGuardStateSQL)
		if err != nil {
			return postgresGuardState{}, fmt.Errorf("failed to read server settings: %w", err)
		}
		return parsePostgresGuardState(output)
	}

	state, err := read()
	if err != nil {
		return false, err
	}
	statements := postgresGuardStatements(state, tempLimitKB)
	if len(statements) == 0 {
		return false, nil
	}
	if _, err := run(ctx, append(statements, "SELECT pg_reload_conf()")...); err != nil {
		return false, fmt.Errorf("failed to apply server settings: %w", err)
	}

	// pg_reload_conf only reports that the reload signal was sent, and new
	// sessions pick the values up a moment later. The server counts as settled
	// once reading it back leaves nothing to change.
	for attempt := 0; attempt < postgresReloadChecks; attempt++ {
		select {
		case <-ctx.Done():
			return true, ctx.Err()
		case <-time.After(reloadDelay):
		}
		state, err = read()
		if err == nil && len(postgresGuardStatements(state, tempLimitKB)) == 0 {
			return true, nil
		}
	}
	if err != nil {
		return true, err
	}
	return true, fmt.Errorf("server settings were written but are not in effect (temp_file_limit=%s, client_connection_check_interval=%s)", state.tempLimitKB, state.clientCheck)
}

// EnsurePostgresGuards applies the server settings that keep one PostgreSQL
// database from exhausting the node: a temp file limit per session, sized from
// the plan's disk, and a check that ends queries whose client has gone. It
// reports whether anything was changed. A container that has been confirmed
// for its current plan is not contacted again.
func (p *DockerProvisioner) EnsurePostgresGuards(ctx context.Context, containerID string, diskBytes int64) (bool, error) {
	tempLimitKB := postgresTempFileLimitKB(diskBytes)
	if settled, ok := p.postgresSettled.Load(containerID); ok && settled.(int64) == tempLimitKB {
		return false, nil
	}
	session, err := p.postgresSession(ctx, containerID)
	if err != nil {
		return false, err
	}
	changed, err := ensurePostgresGuards(ctx, session, tempLimitKB, postgresReloadCheckDelay)
	if err != nil {
		return changed, err
	}
	p.postgresSettled.Store(containerID, tempLimitKB)
	return changed, nil
}

// postgresSession returns a session runner that execs psql in the container as
// the role the database was initialised with.
func (p *DockerProvisioner) postgresSession(ctx context.Context, containerID string) (postgresSession, error) {
	superuser, err := p.postgresSuperuser(ctx, containerID)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context, statements ...string) (string, error) {
		args := []string{"psql", "-X", "-At", "-q", "-v", "ON_ERROR_STOP=1", "-U", superuser, "-d", "postgres"}
		for _, statement := range statements {
			args = append(args, "-c", statement)
		}
		output, err := p.client.ContainerExecRun(ctx, containerID, args)
		if err != nil {
			return "", err
		}
		// Each statement prints its own result; the caller wants the last one.
		lines := strings.Split(strings.TrimSpace(output), "\n")
		return strings.TrimSpace(lines[len(lines)-1]), nil
	}, nil
}
