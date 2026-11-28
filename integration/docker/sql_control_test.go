// Copyright 2021-2026 ALTESSA SOLUTIONS INC.
// Use of this source code is governed by the MIT license that can be found in
// the LICENSE file.

//go:build integration_docker

package docker_test

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"github.com/altessa-s/go-horai"
	"github.com/altessa-s/go-horai/internal/testhelpers"
	"github.com/altessa-s/go-horai/storage/sqldb"
	"github.com/altessa-s/go-horai/storage/storagetest"
)

func sqlControlFactory(db *sql.DB, dialect sqldb.Dialect) func(testing.TB) storagetest.ControlTestStore {
	return func(t testing.TB) storagetest.ControlTestStore {
		t.Helper()

		s := sqlStore(t, db, dialect, namespace())
		require.NoError(t, s.EnsureSchema(t.Context()))
		require.NoError(t, s.EnsureSchema(t.Context()))

		return s
	}
}

func postgresControlIsolation(t *testing.T, dsn string) {
	t.Helper()

	for _, mode := range []string{"repeatable read", "serializable"} {
		t.Run(mode, func(t *testing.T) {
			cfg, err := pgx.ParseConfig(dsn)
			require.NoError(t, err)

			cfg.RuntimeParams["default_transaction_isolation"] = mode
			db := stdlib.OpenDB(*cfg)

			t.Cleanup(func() { require.NoError(t, db.Close()) })

			var isolation string

			require.NoError(t, db.QueryRowContext(t.Context(), "SHOW transaction_isolation").Scan(&isolation))
			require.Equal(t, mode, isolation)
			storagetest.RunControl(t, sqlControlFactory(db, sqldb.Postgres))
		})
	}
}

func postgresFinishRunDiagnostic(t *testing.T, s storagetest.ControlTestStore) {
	t.Helper()

	ctx := t.Context()
	ok, err := s.CreateTask(ctx, &horai.TaskState{
		ID: "diagnostic", Status: horai.TaskStatusActive, RunRequestID: "request", RunRequestedAt: 10,
	})
	require.NoError(t, err)
	require.True(t, ok)
	ok, err = s.ClaimRequestedRun(ctx, "diagnostic", horai.RequestedRunClaim{
		RequestID: "request", RunID: "run", StartedAt: 20, LeaseUntil: 30,
	})
	require.NoError(t, err)
	require.True(t, ok)

	prefix := strings.Repeat("🌱", horai.MaxLastErrorLength-3)
	ok, err = s.FinishRun(ctx, "diagnostic", "run", horai.RunResult{
		StartedAt: 20, EndedAt: 22, Error: prefix + "\x00\xff\xfeextra",
	})
	require.NoError(t, err)
	require.True(t, ok)

	got, err := s.GetTask(ctx, "diagnostic")
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, prefix+"���", got.LastError)
	require.Zero(t, got.RunStartedAt)
	require.Zero(t, got.RunLeaseUntil)
	require.Empty(t, got.RunRequestID)
	require.Zero(t, got.RunRequestedAt)
	require.Equal(t, "request", got.LastRequestID)
}

func postgresLegacyInstancesTableName(t *testing.T, db *sql.DB, dsn string) {
	t.Helper()

	ctx := t.Context()
	schema := namespace()
	_, err := db.ExecContext(ctx, "CREATE SCHEMA "+schema)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := db.ExecContext(context.WithoutCancel(ctx), "DROP SCHEMA "+schema+" CASCADE")
		require.NoError(t, err)
	})

	cfg, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)

	cfg.RuntimeParams["search_path"] = schema
	legacyDB := stdlib.OpenDB(*cfg)

	t.Cleanup(func() { require.NoError(t, legacyDB.Close()) })

	run := legacySQL(t, legacyDB, sqldb.Postgres, "legacy")
	createLegacySchema(run, sqldb.Postgres)
	legacyCreate(run, sqldb.Postgres)
	run("ALTER TABLE legacy_tasks RENAME TO scheduler_instances")

	tasks := sqldb.WithTasksTable("scheduler_instances")
	history := sqldb.WithHistoryTable("legacy_history")
	_, err = sqldb.New(legacyDB, sqldb.Postgres, tasks, history)
	require.ErrorIs(t, err, sqldb.ErrInvalidTableName)

	st, err := sqldb.New(legacyDB, sqldb.Postgres, tasks, history, sqldb.WithInstancesTable(schema+".scheduler_instances"))
	require.NoError(t, err)
	require.ErrorIs(t, st.EnsureSchema(ctx), sqldb.ErrInvalidTableName)

	st, err = sqldb.New(legacyDB, sqldb.Postgres, tasks, history, sqldb.WithInstancesTable("instance_status"))
	require.NoError(t, err)
	require.NoError(t, st.EnsureSchema(ctx))
	task, err := st.GetTask(ctx, "preserved")
	require.NoError(t, err)
	require.NotNil(t, task)
	require.Equal(t, "legacy description", task.Description)
}

func sqlStore(t testing.TB, db *sql.DB, dialect sqldb.Dialect, ns string) *sqldb.Store {
	t.Helper()

	st, err := sqldb.New(db, dialect, sqldb.WithTasksTable(ns+"_tasks"),
		sqldb.WithHistoryTable(ns+"_history"), sqldb.WithInstancesTable(ns+"_instances"))
	require.NoError(t, err)

	return st
}

// TestSchemaWorker runs in a child process released with the other upgrader.
func TestSchemaWorker(t *testing.T) {
	kind := os.Getenv("HORAI_SCHEMA_KIND")
	if kind == "" {
		return
	}

	gate, ready := os.Getenv("HORAI_SCHEMA_GATE"), os.Getenv("HORAI_SCHEMA_READY")
	require.NoError(t, os.WriteFile(ready, nil, 0600))
	require.Eventually(t, func() bool {
		_, err := os.Stat(gate)
		return err == nil
	}, 30*time.Second, 5*time.Millisecond)

	_ = openStore(t, kind, os.Getenv("HORAI_SCHEMA_ADDR"), os.Getenv("HORAI_SCHEMA_NS"))
}

func schemaUpgrade(t *testing.T, db *sql.DB, dialect sqldb.Dialect, addr string) {
	t.Helper()

	modes := []string{"previous", "before_run_leases"}
	if dialect == sqldb.MySQL {
		modes = append(modes, "partial")
	}

	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) {
			ns := namespace()
			tasks, history := ns+"_tasks", ns+"_history"
			run := legacySQL(t, db, dialect, ns)
			createLegacySchema(run, dialect)
			legacyCreate(run, dialect)
			legacyAddHistory(run)

			if mode == "previous" && dialect == sqldb.MySQL {
				var database string

				require.NoError(t, db.QueryRowContext(t.Context(), "SELECT DATABASE()").Scan(&database))
				collision, err := sqldb.New(db, dialect, sqldb.WithTasksTable(tasks), sqldb.WithHistoryTable(history),
					sqldb.WithInstancesTable(database+"."+tasks))
				require.NoError(t, err)
				require.ErrorIs(t, collision.EnsureSchema(t.Context()), sqldb.ErrInvalidTableName)
			}

			index := tasks + "_unfinished_idx"

			switch mode {
			case "before_run_leases":
				drop := "DROP INDEX " + index
				if dialect == sqldb.MySQL {
					drop += " ON " + tasks
				}

				run(drop)

				for _, col := range []string{"run_lease_until", "run_lease_id", "run_at"} {
					run("ALTER TABLE " + tasks + " DROP COLUMN " + col)
				}
			case "partial":
				run("ALTER TABLE " + tasks + " ADD COLUMN config_revision BIGINT NOT NULL DEFAULT 1")
				run("ALTER TABLE " + tasks + " ADD COLUMN run_request_id VARBINARY(1020) NOT NULL DEFAULT ''")
				run("CREATE INDEX " + tasks + "_requested_idx ON " + tasks + " (run_request_id)")
				run("ALTER TABLE " + history + " ADD COLUMN run_trigger INT NOT NULL DEFAULT 0")
			}

			runSchemaWorkers(t, dialect, addr, ns)
			st := sqlStore(t, db, dialect, ns)
			checkLegacyRows(t, st, 1)
			checkSQLIndex(t, db, dialect, tasks, index, "run_started_at")
			checkSQLIndex(t, db, dialect, tasks, tasks+"_requested_idx", "run_request_id")

			for state, err := range st.Instances(t.Context()) {
				require.NoError(t, err)
				t.Fatalf("unexpected migrated instance: %+v", state)
			}
		})
	}
}

func runSchemaWorkers(t *testing.T, dialect sqldb.Dialect, addr, ns string) {
	t.Helper()

	binary, err := os.Executable()
	require.NoError(t, err)

	dir := t.TempDir()
	gate := filepath.Join(dir, "start")

	var commands [2]*exec.Cmd

	var output [2]bytes.Buffer

	var ready [2]string

	for i := range commands {
		ready[i] = filepath.Join(dir, fmt.Sprintf("ready-%d", i))
		cmd := exec.CommandContext(t.Context(), binary, "-test.run=^TestSchemaWorker$", "-test.timeout=60s")

		cmd.Env = append(os.Environ(), "HORAI_SCHEMA_KIND="+string(dialect), "HORAI_SCHEMA_ADDR="+addr,
			"HORAI_SCHEMA_NS="+ns, "HORAI_SCHEMA_GATE="+gate, "HORAI_SCHEMA_READY="+ready[i])
		cmd.Stdout, cmd.Stderr = &output[i], &output[i]
		require.NoError(t, cmd.Start())
		commands[i] = cmd

		t.Cleanup(func() {
			if cmd.ProcessState == nil {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}
		})
	}

	for _, path := range ready {
		require.Eventually(t, func() bool {
			_, err := os.Stat(path)
			return err == nil
		}, 15*time.Second, 5*time.Millisecond)
	}

	require.NoError(t, os.WriteFile(gate, nil, 0600))

	for i, cmd := range commands {
		err := cmd.Wait()
		require.NoError(t, err, "%s", output[i].String())
	}
}

func checkSQLIndex(t *testing.T, db *sql.DB, dialect sqldb.Dialect, table, index, column string) {
	t.Helper()

	var count int

	if dialect == sqldb.MySQL {
		const query = "SELECT COUNT(*) FROM information_schema.STATISTICS WHERE TABLE_SCHEMA = DATABASE() " +
			"AND TABLE_NAME = ? AND INDEX_NAME = ? AND COLUMN_NAME = ? AND SEQ_IN_INDEX = 1"
		require.NoError(t, db.QueryRowContext(t.Context(), query, table, index, column).Scan(&count))
	} else {
		const query = "SELECT COUNT(*) FROM pg_indexes WHERE schemaname = current_schema() AND tablename = $1 AND indexname = $2 AND indexdef LIKE $3"
		require.NoError(t, db.QueryRowContext(t.Context(), query, table, index, "%("+column+")%").Scan(&count))
	}

	require.Equal(t, 1, count, "%s on %s", index, column)
}

func oldWriter(t *testing.T, db *sql.DB, dialect sqldb.Dialect) {
	t.Helper()

	ns := namespace()
	createLegacySchema(legacySQL(t, db, dialect, ns), dialect)
	st := sqlStore(t, db, dialect, ns)
	require.NoError(t, st.EnsureSchema(t.Context()))

	conn, err := db.Conn(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })

	if dialect == sqldb.MySQL {
		var mode string
		require.NoError(t, conn.QueryRowContext(t.Context(), "SELECT @@SESSION.sql_mode").Scan(&mode))
		t.Cleanup(func() {
			_, err := conn.ExecContext(context.WithoutCancel(t.Context()), "SET SESSION sql_mode = ?", mode)
			require.NoError(t, err)
		})
		_, err := conn.ExecContext(t.Context(), "SET SESSION sql_mode = 'STRICT_ALL_TABLES'")
		require.NoError(t, err)
	}

	run := legacySQL(t, conn, dialect, ns)
	legacyCreate(run, dialect)
	legacyReplace(run)
	legacyClaim(run)
	legacyFinish(run)
	legacyAddHistory(run)
	checkLegacyRows(t, st, 4)

	run("UPDATE legacy_tasks SET config_revision = -1")
	checkLegacyRows(t, st, 4)
}

func checkLegacyRows(t *testing.T, st *sqldb.Store, revision int64) {
	t.Helper()

	want := &horai.TaskState{ID: "preserved", Description: "legacy description", Status: horai.TaskStatusActive,
		Schedule: "@every 1m", NextRunAt: 20, CreatedAt: 10, UpdatedAt: 10, ConfigRevision: 1, Revision: revision}
	if revision == 4 {
		want.Description, want.LastRunID = "legacy replacement", "legacy/run"
		want.LastRunAt, want.NextRunAt, want.UpdatedAt = 20, 80, 22
	}

	got, err := st.GetTask(t.Context(), want.ID)
	require.NoError(t, err)
	require.Equal(t, want, got)

	history, err := st.ListHistory(t.Context(), want.ID, horai.HistoryPage{Limit: 1}, nil)
	require.NoError(t, err)
	require.Equal(t, []*horai.TaskHistory{{
		ID: "legacy-history", TaskID: want.ID, RunID: "legacy/run", Success: true, StartedAt: 20, EndedAt: 22, DurationMs: 2000,
	}}, history)
}

type sqlExecer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

// legacySQL binds the fixtures to their test namespace and dialect.
func legacySQL(t *testing.T, db sqlExecer, dialect sqldb.Dialect, ns string) func(string, ...any) {
	t.Helper()

	names := strings.NewReplacer("legacy_tasks", ns+"_tasks", "legacy_history", ns+"_history")

	return func(query string, args ...any) {
		t.Helper()

		query = names.Replace(query)
		if dialect == sqldb.Postgres {
			parts := strings.Split(query, "?")
			for i := 1; i < len(parts); i++ {
				parts[i] = fmt.Sprintf("$%d%s", i, parts[i])
			}

			query = strings.Join(parts, "")
		}

		result, err := db.ExecContext(t.Context(), query, args...)
		require.NoError(t, err, "%s", query)

		if len(args) != 0 {
			n, err := result.RowsAffected()
			require.NoError(t, err)
			require.EqualValues(t, 1, n, "%s", query)
		}
	}
}

func legacyCreate(run func(string, ...any), dialect sqldb.Dialect) {
	query := `INSERT INTO legacy_tasks (id, description, status, priority, schedule, last_run_at, next_run_at, last_run_id, run_started_at,
run_lease_until, run_lease_id, run_at, failures, skip_next_run, disable_history, unmanaged, one_shot, meta, created_at, updated_at, revision)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1)`
	if dialect == sqldb.Postgres {
		query += " ON CONFLICT (id) DO NOTHING"
	}

	run(query, "preserved", "legacy description", horai.TaskStatusActive, 0, "@every 1m", 0, 20, "", 0, 0, "", 0, 0,
		false, false, false, false, "{}", 10, 10)
}

func legacyReplace(run func(string, ...any)) {
	run(`UPDATE legacy_tasks SET description = ?, status = ?, priority = ?, schedule = ?, last_run_at = ?, next_run_at = ?, last_run_id = ?,
run_started_at = ?, run_lease_until = ?, run_lease_id = ?, run_at = ?, failures = ?, skip_next_run = ?, disable_history = ?, unmanaged = ?,
one_shot = ?, meta = ?, created_at = ?, updated_at = ?, revision = ?
WHERE id = ? AND status = ? AND next_run_at = ? AND last_run_id = ? AND run_started_at = ? AND revision = ?`,
		"legacy replacement", horai.TaskStatusActive, 0, "@every 1m", 0, 20, "", 0, 0, "", 0, 0,
		false, false, false, false, "{}", 10, 12, 2, "preserved", horai.TaskStatusActive, 20, "", 0, 1)
}

func legacyClaim(run func(string, ...any)) {
	run(`UPDATE legacy_tasks SET status = ?, run_started_at = ?, last_run_id = ?, run_lease_until = ?, run_lease_id = ?, updated_at = ?,
revision = revision + 1 WHERE id = ? AND status = ? AND run_started_at = 0 AND next_run_at = ? AND run_at = ?`,
		horai.TaskStatusRunning, 20, "legacy/run", 40, "legacy/run", 20, "preserved", horai.TaskStatusActive, 20, 0)
}

func legacyFinish(run func(string, ...any)) {
	run(fmt.Sprintf(`UPDATE legacy_tasks SET
next_run_at = CASE WHEN (one_shot AND run_at = ?) THEN 0 WHEN one_shot THEN next_run_at WHEN schedule = ? THEN ? ELSE next_run_at END,
status = CASE WHEN ((one_shot AND run_at = ?) OR (NOT one_shot AND schedule = ? AND ? = 0)) THEN %d WHEN status = %d THEN %d ELSE status END,
last_run_at = ?, updated_at = ?, run_started_at = 0, run_lease_until = 0, run_lease_id = '',
failures = CASE WHEN ? THEN 0 ELSE failures + 1 END, revision = revision + 1
WHERE id = ? AND last_run_id = ? AND run_started_at <> 0`, horai.TaskStatusCompleted, horai.TaskStatusRunning, horai.TaskStatusActive),
		0, "@every 1m", 80, 0, "@every 1m", 80, 20, 22, true, "preserved", "legacy/run")
}

func legacyAddHistory(run func(string, ...any)) {
	run(`INSERT INTO legacy_history (id, task_id, run_id, error, started_at, ended_at, duration_ms, success) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		"legacy-history", "preserved", "legacy/run", "", 20, 22, 2000, true)
}

func createLegacySchema(run func(string, ...any), dialect sqldb.Dialect) {
	if dialect == sqldb.MySQL {
		run(`CREATE TABLE legacy_history (
  id          VARBINARY(1020) NOT NULL PRIMARY KEY,
  task_id     VARBINARY(1020) NOT NULL,
  run_id      VARBINARY(1020) NOT NULL DEFAULT '',
  error       LONGBLOB        NOT NULL,
  started_at  BIGINT          NOT NULL,
  ended_at    BIGINT          NOT NULL,
  duration_ms BIGINT          NOT NULL DEFAULT 0,
  success     BOOLEAN         NOT NULL,
  INDEX legacy_history_task_idx (task_id, started_at DESC, id DESC),
  INDEX legacy_history_ended_idx (ended_at)
) ENGINE=InnoDB`)
		run(`CREATE TABLE legacy_tasks (
  id              VARBINARY(1020) NOT NULL PRIMARY KEY,
  description     MEDIUMBLOB      NOT NULL,
  status          INT             NOT NULL,
  priority        INT             NOT NULL DEFAULT 0,
  schedule        VARBINARY(4096) NOT NULL DEFAULT '',
  last_run_at     BIGINT          NOT NULL DEFAULT 0,
  next_run_at     BIGINT          NOT NULL DEFAULT 0,
  last_run_id     VARBINARY(1020) NOT NULL DEFAULT '',
  run_started_at  BIGINT          NOT NULL DEFAULT 0,
  run_lease_until BIGINT          NOT NULL DEFAULT 0,
  run_lease_id    VARBINARY(1020) NOT NULL DEFAULT '',
  run_at          BIGINT          NOT NULL DEFAULT 0,
  failures        INT             NOT NULL DEFAULT 0,
  skip_next_run   BOOLEAN         NOT NULL DEFAULT FALSE,
  disable_history BOOLEAN         NOT NULL DEFAULT FALSE,
  unmanaged       BOOLEAN         NOT NULL DEFAULT FALSE,
  one_shot        BOOLEAN         NOT NULL DEFAULT FALSE,
  meta            MEDIUMBLOB      NOT NULL,
  created_at      BIGINT          NOT NULL DEFAULT 0,
  updated_at      BIGINT          NOT NULL DEFAULT 0,
  revision        BIGINT          NOT NULL DEFAULT 0,
  INDEX legacy_tasks_due_idx (status, next_run_at)
) ENGINE=InnoDB`)
		run("CREATE INDEX legacy_tasks_unfinished_idx ON legacy_tasks (run_started_at)")

		return
	}

	run(`CREATE TABLE legacy_history (
  id          VARCHAR(255) COLLATE "C" PRIMARY KEY,
  task_id     VARCHAR(255) COLLATE "C" NOT NULL,
  run_id      TEXT    NOT NULL DEFAULT '',
  error       TEXT    NOT NULL DEFAULT '',
  started_at  BIGINT  NOT NULL,
  ended_at    BIGINT  NOT NULL,
  duration_ms BIGINT  NOT NULL DEFAULT 0,
  success     BOOLEAN NOT NULL
)`)
	run("CREATE INDEX legacy_history_task_idx ON legacy_history (task_id, started_at DESC, id DESC)")
	run("CREATE INDEX legacy_history_ended_idx ON legacy_history (ended_at)")
	run(`CREATE TABLE legacy_tasks (
  id              VARCHAR(255) COLLATE "C" PRIMARY KEY,
  description     TEXT    NOT NULL DEFAULT '',
  status          INTEGER NOT NULL,
  priority        INTEGER NOT NULL DEFAULT 0,
  schedule        TEXT    NOT NULL DEFAULT '',
  last_run_at     BIGINT  NOT NULL DEFAULT 0,
  next_run_at     BIGINT  NOT NULL DEFAULT 0,
  last_run_id     TEXT    NOT NULL DEFAULT '',
  run_started_at  BIGINT  NOT NULL DEFAULT 0,
  run_lease_until BIGINT  NOT NULL DEFAULT 0,
  run_lease_id    TEXT    NOT NULL DEFAULT '',
  run_at          BIGINT  NOT NULL DEFAULT 0,
  failures        INTEGER NOT NULL DEFAULT 0,
  skip_next_run   BOOLEAN NOT NULL DEFAULT FALSE,
  disable_history BOOLEAN NOT NULL DEFAULT FALSE,
  unmanaged       BOOLEAN NOT NULL DEFAULT FALSE,
  one_shot        BOOLEAN NOT NULL DEFAULT FALSE,
  meta            TEXT    NOT NULL DEFAULT '{}',
  created_at      BIGINT  NOT NULL DEFAULT 0,
  updated_at      BIGINT  NOT NULL DEFAULT 0,
  revision        BIGINT  NOT NULL DEFAULT 0
)`)
	run("CREATE INDEX legacy_tasks_due_idx ON legacy_tasks (status, next_run_at)")
	run("CREATE INDEX legacy_tasks_unfinished_idx ON legacy_tasks (run_started_at) WHERE run_started_at <> 0")
}

func TestMySQLClaimInstanceErrors(t *testing.T) {
	t.Parallel()

	errBoom := errors.New("insert failed")
	state := horai.InstanceState{ID: "owner", ExpiresAt: 20}
	columns := []string{"id", "started_at", "heartbeat_at", "expires_at", "running", "leader", "ready", "executing_tasks",
		"available_slots", "available_high_priority_slots", "registered_tasks"}

	for _, tc := range []struct {
		name      string
		now       int64
		insertErr error
		exists    bool
		want      bool
	}{
		{name: "expired_identical", now: 21, insertErr: &mysql.MySQLError{Number: 1062}, exists: true, want: true},
		{name: "live_at_boundary", now: 20, insertErr: &mysql.MySQLError{Number: 1062}, exists: true},
		{name: "deleted_after_duplicate", now: 21, insertErr: &mysql.MySQLError{Number: 1062}, want: true},
		{name: "insert_failure", now: 20, insertErr: errBoom, exists: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			inserts := 0
			db, fake := testhelpers.NewFakeSQL(t, func(q string, _ []any) testhelpers.FakeSQLReply {
				switch {
				case strings.HasPrefix(q, "INSERT"):
					inserts++
					if inserts == 1 {
						return testhelpers.FakeSQLReply{Err: tc.insertErr}
					}

					return testhelpers.FakeSQLReply{Affected: 1}
				case strings.HasPrefix(q, "SELECT"):
					reply := testhelpers.FakeSQLReply{Columns: columns}
					if tc.exists {
						reply.Rows = [][]driver.Value{{state.ID, int64(0), int64(0), state.ExpiresAt, false, false, false,
							int64(0), int64(0), int64(0), int64(0)}}
					}

					return reply
				default:
					return testhelpers.FakeSQLReply{}
				}
			})
			store, err := sqldb.New(db, sqldb.MySQL)
			require.NoError(t, err)

			won, err := store.ClaimInstance(t.Context(), &state, tc.now)
			require.Equal(t, tc.want, won)

			if tc.insertErr == errBoom {
				require.ErrorIs(t, err, errBoom)
				require.Len(t, fake.Calls(), 2)

				return
			}

			require.NoError(t, err)

			if !tc.exists {
				require.Equal(t, 2, inserts)
			}
		})
	}
}

func TestMySQLConditionalWriteRetries(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		number uint16
	}{
		{"deadlock", 1213},
		{"snapshot_conflict", 1020},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			calls := 0
			db, fake := testhelpers.NewFakeSQL(t, func(string, []any) testhelpers.FakeSQLReply {
				calls++
				if calls == 1 {
					return testhelpers.FakeSQLReply{Err: &mysql.MySQLError{Number: tc.number}}
				}

				return testhelpers.FakeSQLReply{}
			})
			s, err := sqldb.New(db, sqldb.MySQL)
			require.NoError(t, err)
			ok, err := s.RenewRun(t.Context(), "task", "run", 20)
			require.NoError(t, err)
			require.False(t, ok)

			queries := fake.Calls()
			require.Len(t, queries, 2)
			require.Equal(t, queries[0], queries[1])
		})
	}
}
