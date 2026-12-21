package provisioner

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"

	_ "github.com/lib/pq"
)

func TestPostgresTempBudgetIsAQuarterOfTheDiskWithAFloor(t *testing.T) {
	for disk, want := range map[int64]int64{
		0:         2 << 30,  // unknown plan: floor
		1 << 30:   2 << 30,  // tiny plan: floor
		10 << 30:  5 << 29,  // 10 GiB plan: 2.5 GiB
		100 << 30: 25 << 30, // 100 GiB plan: 25 GiB
	} {
		if got := postgresTempBudgetBytes(disk); got != want {
			t.Fatalf("disk %d: budget %d, want %d", disk, got, want)
		}
	}
}

// One session at its own limit must never be enough to exceed the budget, or
// the budget would end single queries the per-session limit allows.
func TestPostgresTempBudgetLeavesRoomForSeveralSessionsAtTheirLimit(t *testing.T) {
	for _, disk := range []int64{0, 1 << 30, 10 << 30, 50 << 30, 100 << 30, 1 << 40} {
		perSession := postgresTempFileLimitKB(disk) * 1024
		if budget := postgresTempBudgetBytes(disk); budget < 4*perSession {
			t.Fatalf("disk %d: budget %d holds fewer than four sessions at %d", disk, budget, perSession)
		}
	}
}

func TestPostgresTempUsageIsClimbingFromAQuarterOfTheBudget(t *testing.T) {
	budget := int64(8 << 30)
	for used, want := range map[int64]bool{0: false, 1 << 30: false, 2 << 30: true, 9 << 30: true} {
		if got := (PostgresTempUsage{UsedBytes: used, BudgetBytes: budget}).Climbing(); got != want {
			t.Fatalf("%d of %d bytes: climbing = %v, want %v", used, budget, got, want)
		}
	}
	if (PostgresTempUsage{}).Climbing() {
		t.Fatal("a reading without a budget counts as climbing")
	}
}

func TestParsePostgresTempOverage(t *testing.T) {
	ended, total, err := parsePostgresTempOverage("3|26843545600\n")
	if err != nil || ended != 3 || total != 26843545600 {
		t.Fatalf("got %d, %d, %v", ended, total, err)
	}
	if ended, total, err := parsePostgresTempOverage("0|0"); err != nil || ended != 0 || total != 0 {
		t.Fatalf("within budget: got %d, %d, %v", ended, total, err)
	}
	for _, bad := range []string{"", "3", "x|1", "1|y"} {
		if _, _, err := parsePostgresTempOverage(bad); err == nil {
			t.Fatalf("%q was accepted", bad)
		}
	}
}

// The budget query runs against a real server: three sessions hold sorted
// cursors of different sizes, and only the largest may be ended.
func TestPostgresTempOverageEndsOnlyTheLargestSessions(t *testing.T) {
	dsn := os.Getenv("OBIENTE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("requires an isolated PostgreSQL database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	hold := func(rows int) *sql.Conn {
		t.Helper()
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		for _, statement := range []string{
			"SET work_mem = '64kB'",
			"BEGIN",
			fmt.Sprintf("DECLARE spill CURSOR FOR SELECT g FROM generate_series(1, %d) g ORDER BY g DESC", rows),
			"FETCH 1 FROM spill",
		} {
			if _, err := conn.ExecContext(ctx, statement); err != nil {
				t.Fatalf("%s: %v", statement, err)
			}
		}
		return conn
	}
	large, medium, small := hold(1500000), hold(700000), hold(200000)

	var sizes []int64
	rows, err := db.QueryContext(ctx, `SELECT sum(size)::bigint FROM pg_ls_tmpdir() GROUP BY substring(name from '^pgsql_tmp([0-9]+)\.') ORDER BY 1 DESC`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var size int64
		if err := rows.Scan(&size); err != nil {
			t.Fatal(err)
		}
		sizes = append(sizes, size)
	}
	rows.Close()
	if len(sizes) != 3 || sizes[0] <= sizes[1] || sizes[1] <= sizes[2] {
		t.Fatalf("expected three sessions with distinct temp usage, got %v", sizes)
	}
	total := sizes[0] + sizes[1] + sizes[2]

	enforce := func(budget int64) (int, int64) {
		t.Helper()
		var ended int
		var used int64
		if err := db.QueryRowContext(ctx, fmt.Sprintf(postgresTempOverageSQL, budget)).Scan(&ended, &used); err != nil {
			t.Fatal(err)
		}
		return ended, used
	}

	if ended, used := enforce(total); ended != 0 || used != total {
		t.Fatalf("within budget: ended %d sessions, reported %d bytes of %d", ended, used, total)
	}
	for name, conn := range map[string]*sql.Conn{"large": large, "medium": medium, "small": small} {
		if _, err := conn.ExecContext(ctx, "FETCH 1 FROM spill"); err != nil {
			t.Fatalf("the %s session was ended while the database was within its budget: %v", name, err)
		}
	}
	// Room for the two smaller sessions, but not for all three.
	if ended, used := enforce(total - 1); ended != 1 || used != total {
		t.Fatalf("just over budget: ended %d sessions, reported %d bytes of %d", ended, used, total)
	}
	if err := large.PingContext(ctx); err == nil {
		t.Fatal("the session holding the most temporary space survived")
	}
	for name, conn := range map[string]*sql.Conn{"medium": medium, "small": small} {
		if _, err := conn.ExecContext(ctx, "FETCH 1 FROM spill"); err != nil {
			t.Fatalf("the %s session was ended although the budget had room for it: %v", name, err)
		}
	}
}

// TestPostgresTempOverageCountsFilesOutsideTheDefaultDirectory covers the two
// places temporary files live that pg_ls_tmpdir() does not list: another
// tablespace, and the directory a parallel query shares between its workers.
// It creates a tablespace inside the server's data directory, so it needs a
// throwaway server and a superuser.
func TestPostgresTempOverageCountsFilesOutsideTheDefaultDirectory(t *testing.T) {
	dsn := os.Getenv("OBIENTE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("requires an isolated PostgreSQL database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	used := func() int64 {
		t.Helper()
		var ended int
		var bytes int64
		if err := db.QueryRowContext(ctx, fmt.Sprintf(postgresTempOverageSQL, int64(1)<<60)).Scan(&ended, &bytes); err != nil {
			t.Fatal(err)
		}
		if ended != 0 {
			t.Fatalf("ended %d sessions under a budget nothing can reach", ended)
		}
		return bytes
	}
	listed := func(tablespace string) int64 {
		t.Helper()
		var bytes int64
		query := "SELECT coalesce(sum(size), 0)::bigint FROM pg_ls_tmpdir()"
		if tablespace != "" {
			query = fmt.Sprintf("SELECT coalesce(sum(size), 0)::bigint FROM pg_ls_tmpdir((SELECT oid FROM pg_tablespace WHERE spcname = '%s'))", tablespace)
		}
		if err := db.QueryRowContext(ctx, query).Scan(&bytes); err != nil {
			t.Fatal(err)
		}
		return bytes
	}
	// Sessions of an earlier test may still be shutting down.
	for deadline := time.Now().Add(10 * time.Second); used() != 0; time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the server still holds temporary files from something else")
		}
	}

	t.Run("another tablespace", func(t *testing.T) {
		const tablespace = "obiente_temp_budget_test"
		var dataDir string
		if err := db.QueryRowContext(ctx, "SHOW data_directory").Scan(&dataDir); err != nil {
			t.Fatal(err)
		}
		location := dataDir + "/" + tablespace
		if _, err := db.ExecContext(ctx, fmt.Sprintf("COPY (SELECT 1) TO PROGRAM 'mkdir -p \"%s\"'", location)); err != nil {
			t.Skipf("cannot create a directory on the server: %v", err)
		}
		t.Cleanup(func() {
			_, _ = db.ExecContext(context.Background(), "DROP TABLESPACE IF EXISTS "+tablespace)
			_, _ = db.ExecContext(context.Background(), fmt.Sprintf("COPY (SELECT 1) TO PROGRAM 'rm -rf \"%s\"'", location))
		})
		if _, err := db.ExecContext(ctx, "DROP TABLESPACE IF EXISTS "+tablespace); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, fmt.Sprintf("CREATE TABLESPACE %s LOCATION '%s'", tablespace, location)); err != nil {
			t.Fatal(err)
		}

		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		// The connection goes back to the pool, so it must not stay inside
		// the transaction that holds the cursor or keep pointing at the
		// tablespace.
		defer func() {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
			_, _ = conn.ExecContext(context.Background(), "DISCARD ALL")
			_ = conn.Close()
		}()
		for _, statement := range []string{
			"SET work_mem = '64kB'",
			"SET temp_tablespaces = " + tablespace,
			"BEGIN",
			"DECLARE spill CURSOR FOR SELECT g FROM generate_series(1, 500000) g ORDER BY g DESC",
			"FETCH 1 FROM spill",
		} {
			if _, err := conn.ExecContext(ctx, statement); err != nil {
				t.Fatalf("%s: %v", statement, err)
			}
		}

		want := listed(tablespace)
		if want == 0 || listed("") != 0 {
			t.Fatalf("expected the cursor to spill into the tablespace only, found %d bytes there and %d in the default one", want, listed(""))
		}
		if got := used(); got != want {
			t.Fatalf("reported %d bytes, the tablespace holds %d", got, want)
		}
	})

	t.Run("files shared by a parallel query", func(t *testing.T) {
		const table = "obiente_temp_budget_rows"
		for _, statement := range []string{
			"DROP TABLE IF EXISTS " + table,
			"CREATE TABLE " + table + " AS SELECT g AS x, repeat('y', 50) AS pad FROM generate_series(1, 1500000) g",
			"ANALYZE " + table,
		} {
			if _, err := db.ExecContext(ctx, statement); err != nil {
				t.Fatalf("%s: %v", statement, err)
			}
		}
		t.Cleanup(func() { _, _ = db.ExecContext(context.Background(), "DROP TABLE IF EXISTS "+table) })

		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			_, _ = conn.ExecContext(context.Background(), "DISCARD ALL")
			_ = conn.Close()
		}()
		for _, statement := range []string{
			"SET work_mem = '64kB'",
			"SET max_parallel_workers_per_gather = 2",
			"SET parallel_setup_cost = 0",
			"SET parallel_tuple_cost = 0",
			"SET min_parallel_table_scan_size = 0",
			"SET enable_mergejoin = off",
			"SET enable_nestloop = off",
		} {
			if _, err := conn.ExecContext(ctx, statement); err != nil {
				t.Fatalf("%s: %v", statement, err)
			}
		}
		done := make(chan error, 1)
		go func() {
			_, err := conn.ExecContext(ctx, fmt.Sprintf("SELECT count(*) FROM %[1]s a JOIN %[1]s b USING (x) JOIN %[1]s c USING (x)", table))
			done <- err
		}()

		// The shared files are in a directory, which pg_ls_tmpdir() skips, so
		// the query has seen them once it reports more than that function.
		for {
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("the join failed: %v", err)
				}
				t.Skip("the join finished before it was seen sharing temporary files")
			case <-time.After(20 * time.Millisecond):
			}
			plain := listed("")
			if got := used(); got > plain {
				var shared int
				if err := db.QueryRowContext(ctx, "SELECT count(*) FROM pg_ls_dir('base/pgsql_tmp', true, false) e WHERE e ~ 'fileset$'").Scan(&shared); err != nil {
					t.Fatal(err)
				}
				t.Logf("reported %d bytes while pg_ls_tmpdir() listed %d (%d shared directories)", got, plain, shared)
				break
			}
		}
		<-done
	})
}
