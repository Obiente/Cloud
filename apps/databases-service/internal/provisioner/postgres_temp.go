package provisioner

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

// minPostgresTempBudgetBytes keeps small plans from having sessions ended over
// a few ordinary sorts.
const minPostgresTempBudgetBytes = 2 << 30

// postgresTempBudgetBytes is the temporary file space all sessions of one
// database may hold together: a quarter of the plan's disk.
//
// temp_file_limit bounds a single session. A hundred sessions that each stay
// under it can still fill the node's disk between them, which is what a burst
// of identical sort queries does.
func postgresTempBudgetBytes(diskBytes int64) int64 {
	budget := diskBytes / 4
	if budget < minPostgresTempBudgetBytes {
		return minPostgresTempBudgetBytes
	}
	return budget
}

// postgresTempOverageSQL ends the sessions holding the most temporary file
// space, largest first, until what remains fits the budget (%d, in bytes). It
// returns how many sessions were ended and the space in use before that.
//
// Sessions are terminated, not cancelled: a cancel does nothing to a session
// that sits idle with an open cursor, and its files would stay.
const postgresTempOverageSQL = `WITH spill AS (
  SELECT substring(name from '^pgsql_tmp([0-9]+)\.')::int AS pid, sum(size) AS bytes
  FROM pg_ls_tmpdir() GROUP BY 1
), ranked AS (
  SELECT pid, bytes, sum(bytes) OVER () AS total,
         coalesce(sum(bytes) OVER (ORDER BY bytes DESC, pid ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING), 0) AS larger
  FROM spill WHERE pid IS NOT NULL
)
SELECT count(*) FILTER (WHERE pg_terminate_backend(pid)), coalesce(max(total), 0)
FROM ranked WHERE total - larger > %d`

// parsePostgresTempOverage reads the "ended|bytes" row the query returns.
func parsePostgresTempOverage(output string) (int, int64, error) {
	ended, total, ok := strings.Cut(strings.TrimSpace(output), "|")
	if !ok {
		return 0, 0, fmt.Errorf("unexpected temp usage result %q", output)
	}
	endedCount, err := strconv.Atoi(ended)
	if err != nil {
		return 0, 0, fmt.Errorf("unexpected temp usage result %q", output)
	}
	totalBytes, err := strconv.ParseInt(total, 10, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("unexpected temp usage result %q", output)
	}
	return endedCount, totalBytes, nil
}

// EnforcePostgresTempBudget ends the sessions of a running PostgreSQL container
// that hold the most temporary file space when all sessions together exceed the
// plan's budget. It reports how many sessions were ended and how much space was
// in use at that moment; both are zero while the database is within its budget.
func (p *DockerProvisioner) EnforcePostgresTempBudget(ctx context.Context, containerID string, diskBytes int64) (int, int64, error) {
	superuser, err := p.postgresSuperuser(ctx, containerID)
	if err != nil {
		return 0, 0, err
	}
	query := fmt.Sprintf(postgresTempOverageSQL, postgresTempBudgetBytes(diskBytes))
	output, err := p.client.ContainerExecRun(ctx, containerID, []string{
		"psql", "-X", "-At", "-v", "ON_ERROR_STOP=1", "-U", superuser, "-d", "postgres", "-c", query,
	})
	if err != nil {
		return 0, 0, fmt.Errorf("failed to read temporary file usage: %w", err)
	}
	return parsePostgresTempOverage(output)
}

// postgresSuperuser returns the role the container was initialised with. It is
// fixed for the life of the container, so it is looked up once.
func (p *DockerProvisioner) postgresSuperuser(ctx context.Context, containerID string) (string, error) {
	if cached, ok := p.postgresSuperusers.Load(containerID); ok {
		return cached.(string), nil
	}
	inspect, err := p.client.ContainerInspect(ctx, containerID)
	if err != nil {
		return "", fmt.Errorf("failed to inspect container %s: %w", containerID, err)
	}
	superuser := "postgres"
	if inspect.Config != nil {
		if configured := containerEnvValue(inspect.Config.Env, "POSTGRES_USER"); configured != "" {
			superuser = configured
		}
	}
	p.postgresSuperusers.Store(containerID, superuser)
	return superuser, nil
}
