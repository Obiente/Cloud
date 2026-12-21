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
// returns how many sessions were ended and the space in use before that,
// whether or not it exceeded the budget.
//
// Sessions are terminated, not cancelled: a cancel does nothing to a session
// that sits idle with an open cursor, and its files would stay. The CASE keeps
// the terminate call from being evaluated for sessions the budget has room for.
//
// pg_ls_tmpdir() is not used: it lists one tablespace and leaves out the
// directories parallel queries share their temporary files in. The query walks
// the temporary directory of every tablespace instead, one level deep, which is
// where those shared files are. A file that disappears while it is being read
// is left out.
const postgresTempOverageSQL = `WITH dirs AS (
  SELECT 'base/pgsql_tmp' AS dir
  UNION ALL
  SELECT 'pg_tblspc/' || t.oid || '/' || v || '/pgsql_tmp'
  FROM pg_tablespace t, LATERAL pg_ls_dir('pg_tblspc/' || t.oid, true, false) v
  WHERE t.spcname NOT IN ('pg_default', 'pg_global')
), entries AS (
  SELECT d.dir || '/' || e AS path, e AS name, s.size, s.isdir
  FROM dirs d, LATERAL pg_ls_dir(d.dir, true, false) e, LATERAL pg_stat_file(d.dir || '/' || e, true) s
  WHERE e ~ '^pgsql_tmp[0-9]+\.'
), files AS (
  SELECT name, size FROM entries WHERE NOT isdir
  UNION ALL
  SELECT en.name, s.size
  FROM entries en, LATERAL pg_ls_dir(en.path, true, false) f, LATERAL pg_stat_file(en.path || '/' || f, true) s
  WHERE en.isdir
), spill AS (
  SELECT substring(name from '^pgsql_tmp([0-9]+)\.')::int AS pid, sum(size) AS bytes
  FROM files WHERE size IS NOT NULL GROUP BY 1
), ranked AS (
  SELECT pid, bytes, sum(bytes) OVER () AS total,
         coalesce(sum(bytes) OVER (ORDER BY bytes DESC, pid ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING), 0) AS larger
  FROM spill
)
SELECT count(*) FILTER (WHERE CASE WHEN total - larger > %d THEN pg_terminate_backend(pid) ELSE false END),
       coalesce(max(total), 0)
FROM ranked`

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

// PostgresTempUsage is one reading of a database's temporary files.
type PostgresTempUsage struct {
	UsedBytes   int64 // held by all sessions together when the reading was taken
	BudgetBytes int64 // what the plan allows them together
	Ended       int   // sessions ended to get back under the budget
}

// Climbing reports that the database is using enough of its budget to be worth
// looking at again soon, before it can run far past it.
func (u PostgresTempUsage) Climbing() bool {
	return u.BudgetBytes > 0 && u.UsedBytes >= u.BudgetBytes/4
}

// EnforcePostgresTempBudget reads the temporary file space all sessions of a
// running PostgreSQL container hold together, and ends the sessions holding
// the most when that exceeds the plan's budget.
func (p *DockerProvisioner) EnforcePostgresTempBudget(ctx context.Context, containerID string, diskBytes int64) (PostgresTempUsage, error) {
	usage := PostgresTempUsage{BudgetBytes: postgresTempBudgetBytes(diskBytes)}
	session, err := p.postgresSession(ctx, containerID)
	if err != nil {
		return usage, err
	}
	output, err := session(ctx, fmt.Sprintf(postgresTempOverageSQL, usage.BudgetBytes))
	if err != nil {
		return usage, fmt.Errorf("failed to read temporary file usage: %w", err)
	}
	usage.Ended, usage.UsedBytes, err = parsePostgresTempOverage(output)
	return usage, err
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
