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
