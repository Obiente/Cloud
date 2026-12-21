package provisioner

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func TestPostgresGuardStatementsFollowThePlanButNotAnOperator(t *testing.T) {
	const plan = 524288
	for name, tc := range map[string]struct {
		state    postgresGuardState
		wantTemp bool
		wantConn bool
	}{
		"fresh server":                      {postgresGuardState{"-1", "", "0"}, true, true},
		"already on the plan":               {postgresGuardState{"524288", "524288", "10000"}, false, false},
		"platform limit from an older plan": {postgresGuardState{"262144", "262144", "10000"}, true, false},
		"operator chose a tighter limit":    {postgresGuardState{"131072", "", "10000"}, false, false},
		"operator changed a platform limit": {postgresGuardState{"131072", "262144", "10000"}, false, false},
		"operator removed the limit":        {postgresGuardState{"-1", "262144", "10000"}, true, false},
		"server without the client check":   {postgresGuardState{"-1", "", ""}, true, false},
		"operator chose a check interval":   {postgresGuardState{"524288", "524288", "5000"}, false, false},
	} {
		statements := strings.Join(postgresGuardStatements(tc.state, plan), "; ")
		if got := strings.Contains(statements, "ALTER SYSTEM SET temp_file_limit = '524288kB'"); got != tc.wantTemp {
			t.Errorf("%s: sets temp_file_limit = %v, want %v (%s)", name, got, tc.wantTemp, statements)
		}
		// The limit and the record of who set it always change together.
		if got := strings.Contains(statements, "ALTER SYSTEM SET "+postgresManagedLimitSetting+" = '524288'"); got != tc.wantTemp {
			t.Errorf("%s: records the applied limit = %v, want %v (%s)", name, got, tc.wantTemp, statements)
		}
		if got := strings.Contains(statements, "client_connection_check_interval"); got != tc.wantConn {
			t.Errorf("%s: sets the client check = %v, want %v (%s)", name, got, tc.wantConn, statements)
		}
	}
	if statements := postgresGuardStatements(postgresGuardState{"-1", "", "10000"}, 0); len(statements) != 0 {
		t.Fatalf("a plan without a limit changed the server: %v", statements)
	}
}

func TestParsePostgresGuardState(t *testing.T) {
	state, err := parsePostgresGuardState("524288|524288|10000\n")
	if err != nil || state != (postgresGuardState{"524288", "524288", "10000"}) {
		t.Fatalf("got %+v, %v", state, err)
	}
	if state, err := parsePostgresGuardState("-1||"); err != nil || state != (postgresGuardState{"-1", "", ""}) {
		t.Fatalf("fresh server before PostgreSQL 14: got %+v, %v", state, err)
	}
	for _, bad := range []string{"", "524288", "|a|b", "1|2|3|4"} {
		if _, err := parsePostgresGuardState(bad); err == nil {
			t.Fatalf("%q was accepted", bad)
		}
	}
}

// fakePostgres answers the state query from its fields and applies ALTER SYSTEM
// statements only after a number of further reads, like a reload that takes a
// moment, or never.
type fakePostgres struct {
	state      postgresGuardState
	pending    *postgresGuardState
	readsUntil int
	applied    []string
	failApply  error
}

func (f *fakePostgres) run(_ context.Context, statements ...string) (string, error) {
	if len(statements) == 1 && statements[0] == postgresGuardStateSQL {
		if f.pending != nil {
			if f.readsUntil <= 0 {
				f.state, f.pending = *f.pending, nil
			}
			f.readsUntil--
		}
		return f.state.tempLimitKB + "|" + f.state.managedLimitKB + "|" + f.state.clientCheck, nil
	}
	if f.failApply != nil {
		return "", f.failApply
	}
	f.applied = append(f.applied, statements...)
	return "t", nil
}

func TestEnsurePostgresGuardsWaitsForTheReloadToTakeEffect(t *testing.T) {
	server := &fakePostgres{
		state:      postgresGuardState{"-1", "", "0"},
		pending:    &postgresGuardState{"524288", "524288", "10000"},
		readsUntil: 2,
	}
	changed, err := ensurePostgresGuards(context.Background(), server.run, 524288, time.Millisecond)
	if err != nil || !changed {
		t.Fatalf("changed %v, err %v", changed, err)
	}
	if last := server.applied[len(server.applied)-1]; last != "SELECT pg_reload_conf()" {
		t.Fatalf("settings were not reloaded, last statement %q", last)
	}

	// A second pass finds nothing to do and leaves the server alone.
	server.applied = nil
	changed, err = ensurePostgresGuards(context.Background(), server.run, 524288, time.Millisecond)
	if err != nil || changed || len(server.applied) != 0 {
		t.Fatalf("settled server was changed again: changed %v, err %v, %v", changed, err, server.applied)
	}
}

func TestEnsurePostgresGuardsFailsWhenTheSettingsNeverTakeEffect(t *testing.T) {
	// The reload signal was "sent" but the server keeps its old values.
	server := &fakePostgres{state: postgresGuardState{"-1", "", "0"}}
	if _, err := ensurePostgresGuards(context.Background(), server.run, 524288, time.Millisecond); err == nil {
		t.Fatal("an unlimited server was accepted as settled")
	}
	failing := &fakePostgres{state: postgresGuardState{"-1", "", "0"}, failApply: errors.New("server is shutting down")}
	if changed, err := ensurePostgresGuards(context.Background(), failing.run, 524288, time.Millisecond); err == nil || changed {
		t.Fatalf("a failed write was reported as changed %v, err %v", changed, err)
	}
}

// sqlSession runs statements over a database/sql connection the way the psql
// session does: one session, the last statement's row joined with "|".
func sqlSession(db *sql.DB) postgresSession {
	return func(ctx context.Context, statements ...string) (string, error) {
		conn, err := db.Conn(ctx)
		if err != nil {
			return "", err
		}
		defer conn.Close()
		for _, statement := range statements[:len(statements)-1] {
			if _, err := conn.ExecContext(ctx, statement); err != nil {
				return "", err
			}
		}
		rows, err := conn.QueryContext(ctx, statements[len(statements)-1])
		if err != nil {
			return "", err
		}
		defer rows.Close()
		columns, err := rows.Columns()
		if err != nil || !rows.Next() {
			return "", err
		}
		values := make([]sql.NullString, len(columns))
		targets := make([]any, len(columns))
		for i := range values {
			targets[i] = &values[i]
		}
		if err := rows.Scan(targets...); err != nil {
			return "", err
		}
		fields := make([]string, len(values))
		for i, value := range values {
			fields[i] = value.String
		}
		return strings.Join(fields, "|"), rows.Err()
	}
}

func TestEnsurePostgresGuardsOnARealServer(t *testing.T) {
	dsn := os.Getenv("OBIENTE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("requires an isolated PostgreSQL database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	// Registered first, so it runs after the settings have been reset.
	t.Cleanup(func() { _ = db.Close() })
	// Every statement gets a new session, as it does through psql.
	db.SetMaxIdleConns(0)
	session := sqlSession(db)

	reset := func() {
		// One session: the server only accepts the platform's setting name
		// once the session has defined it.
		if _, err := session(ctx,
			"ALTER SYSTEM RESET temp_file_limit",
			"SET "+postgresManagedLimitSetting+" = ''",
			"ALTER SYSTEM RESET "+postgresManagedLimitSetting,
			"ALTER SYSTEM RESET client_connection_check_interval",
			"SELECT pg_reload_conf()",
		); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
	}
	reset()
	t.Cleanup(reset)

	limit := func() string {
		t.Helper()
		value, err := session(ctx, "SELECT setting FROM pg_settings WHERE name = 'temp_file_limit'")
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	ensure := func(tempLimitKB int64) bool {
		t.Helper()
		changed, err := ensurePostgresGuards(ctx, session, tempLimitKB, 200*time.Millisecond)
		if err != nil {
			t.Fatal(err)
		}
		return changed
	}

	if !ensure(524288) || limit() != "524288" {
		t.Fatalf("a fresh server did not get the plan's limit, has %s", limit())
	}
	if check, _ := session(ctx, "SHOW client_connection_check_interval"); check != postgresClientCheckInterval {
		t.Fatalf("client connection check is %q, want %q", check, postgresClientCheckInterval)
	}
	if ensure(524288) {
		t.Fatal("a server already on its plan was changed again")
	}
	if !ensure(2621440) || limit() != "2621440" {
		t.Fatalf("the limit did not follow a larger plan, has %s", limit())
	}
	if !ensure(262144) || limit() != "262144" {
		t.Fatalf("the limit did not follow a smaller plan, has %s", limit())
	}

	// A value an operator chose by hand is not the platform's to replace.
	if _, err := session(ctx, "ALTER SYSTEM SET temp_file_limit = '128MB'", "SELECT pg_reload_conf()"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	if ensure(2621440) || limit() != "131072" {
		t.Fatalf("an operator's limit was replaced, server has %s", limit())
	}
}
