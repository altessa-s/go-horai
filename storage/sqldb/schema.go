// Copyright 2021-2026 ALTESSA SOLUTIONS INC.
// Use of this source code is governed by the MIT license that can be found in
// the LICENSE file.

package sqldb

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	coreerrs "github.com/altessa-s/go-atlas-core/errors"
	sqldialect "github.com/altessa-s/go-horai/storage/sqldb/internal/dialect"
)

// EnsureSchema creates the tasks, history and instances tables and their
// indexes, and adds missing columns to tasks and history tables from earlier
// releases. It is idempotent and safe to run concurrently. Call it at startup
// or apply the equivalent DDL through a migration tool.
//
// On MySQL/MariaDB every string column is a binary type (VARBINARY, MEDIUMBLOB,
// LONGBLOB), so IDs and run-ownership fences compare exactly — byte-wise, no
// trailing space padding, no case folding — on every supported server and
// whatever the database defaults are. Tables created by an earlier release
// with NO PAD binary collations compare exactly too and are left as they are.
//
// On PostgreSQL the DDL runs in one transaction under advisory locks on the
// table names, so instances creating the same absent tables at once take
// turns instead of colliding in the catalog. MySQL serializes concurrent
// CREATE TABLE IF NOT EXISTS itself.
func (s *Store) EnsureSchema(ctx context.Context) error {
	if err := s.checkInstanceTable(ctx, s.tasksTable, s.tasksName, s.tasksSchema); err != nil {
		return err
	}

	if err := s.checkInstanceTable(ctx, s.historyTable, s.historyName, s.historySchema); err != nil {
		return err
	}

	if s.dialect.name == Postgres {
		return coreerrs.WrapOperation(sqldialect.ExecPostgresDDL(ctx, s.db, []string{s.tasksName, s.historyName, s.instancesName}, s.postgresSchema()),
			"create scheduler schema")
	}

	for _, stmt := range s.mysqlSchema() {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return coreerrs.WrapOperation(err, "create scheduler schema")
		}
	}

	if err := s.mysqlAddColumns(ctx, s.historyTable, s.historySchema, s.historyName, addedHistoryColumns); err != nil {
		return err
	}

	if err := s.mysqlAddColumns(ctx, s.tasksTable, s.tasksSchema, s.tasksName, addedTaskColumns); err != nil {
		return err
	}

	if err := s.mysqlEnsureTaskIndex(ctx, "unfinished", "run_started_at"); err != nil {
		return err
	}

	return s.mysqlEnsureTaskIndex(ctx, "requested", "run_request_id")
}

func instanceTableConflict(table string) error {
	return fmt.Errorf("%w: instances table %s also names the tasks or history table; configure a distinct instances table",
		ErrInvalidTableName, table)
}

func (s *Store) checkInstanceTable(ctx context.Context, table, name, schema string) error {
	// Only names that can match need a server round trip.
	instancesName := s.instancesName
	if name != instancesName && (s.dialect.name == Postgres || !strings.EqualFold(name, instancesName)) {
		return nil
	}

	instancesSchema := s.instancesSchema

	var same bool

	if s.dialect.name == Postgres {
		// Existing relations follow the search path. An unqualified
		// CREATE TABLE targets current_schema() even if a later schema
		// already contains a table with that name.
		const query = "SELECT COALESCE(to_regclass($1) = to_regclass($2), FALSE)" +
			" OR COALESCE(COALESCE(NULLIF($3, ''), current_schema()::text) =" +
			" COALESCE(NULLIF($4, ''), current_schema()::text), FALSE)"
		if err := s.db.QueryRowContext(ctx, query, s.instancesTable, table, instancesSchema, schema).Scan(&same); err != nil {
			return coreerrs.WrapOperation(err, "resolve scheduler table names")
		}
	} else {
		var (
			database sql.NullString
			foldCase int
		)

		const query = "SELECT DATABASE(), @@lower_case_table_names"
		if err := s.db.QueryRowContext(ctx, query).Scan(&database, &foldCase); err != nil {
			return coreerrs.WrapOperation(err, "resolve scheduler table names")
		}

		if schema == "" {
			schema = database.String
		}

		if instancesSchema == "" {
			instancesSchema = database.String
		}

		same = name == instancesName && schema == instancesSchema
		if foldCase != 0 {
			same = strings.EqualFold(name, instancesName) && strings.EqualFold(schema, instancesSchema)
		}
	}

	if same {
		return instanceTableConflict(s.instancesTable)
	}

	return nil
}

// addedColumn describes a column EnsureSchema adds to an existing table.
type addedColumn struct {
	name     string
	postgres string // type and constraints on PostgreSQL
	mysql    string // type and constraints on MySQL
}

const (
	bigintZero    = "BIGINT NOT NULL DEFAULT 0"
	textEmpty     = "TEXT NOT NULL DEFAULT ''"
	binaryIDEmpty = "VARBINARY(1020) NOT NULL DEFAULT ''"
	boolFalse     = "BOOLEAN NOT NULL DEFAULT FALSE"
)

var addedTaskColumns = append([]addedColumn{
	{"run_lease_until", bigintZero, bigintZero},
	{"run_lease_id", textEmpty, binaryIDEmpty},
	{"run_at", bigintZero, bigintZero},
}, taskControlColumns...)

var taskControlColumns = []addedColumn{
	{"config_revision", "BIGINT NOT NULL DEFAULT 1", "BIGINT NOT NULL DEFAULT 1"},
	{"schedule_revision", bigintZero, bigintZero},
	{"declared_schedule", textEmpty, "VARBINARY(4096) NOT NULL DEFAULT ''"},
	{"schedule_overridden", boolFalse, boolFalse},
	{"last_error", textEmpty, "VARBINARY(8192) NOT NULL DEFAULT ''"},
	{"run_request_id", textEmpty, binaryIDEmpty},
	{"run_requested_at", bigintZero, bigintZero},
	{"last_request_id", textEmpty, binaryIDEmpty},
}

var addedHistoryColumns = []addedColumn{
	{"run_trigger", "INTEGER NOT NULL DEFAULT 0", "INT NOT NULL DEFAULT 0"},
	{"run_request_id", textEmpty, binaryIDEmpty},
}

// mysqlAddColumns probes information_schema before adding missing columns.
// After a failed ALTER, it probes again in case a concurrent upgrade added
// the same column.
func (s *Store) mysqlAddColumns(ctx context.Context, table, schema, name string, columns []addedColumn) error {
	existing, err := s.mysqlColumns(ctx, schema, name)
	if err != nil {
		return err
	}

	for _, c := range columns {
		if existing[c.name] {
			continue
		}

		if _, err := s.db.ExecContext(ctx, "ALTER TABLE "+table+" ADD COLUMN "+c.name+" "+c.mysql); err != nil {
			if now, checkErr := s.mysqlColumns(ctx, schema, name); checkErr == nil && now[c.name] {
				continue
			}

			return coreerrs.WrapOperation(err, "upgrade scheduler schema")
		}
	}

	return nil
}

// mysqlColumns lists columns in the specified schema or the connection's database.
func (s *Store) mysqlColumns(ctx context.Context, qualifier, table string) (map[string]bool, error) {
	const query = "SELECT COLUMN_NAME FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = COALESCE(?, DATABASE()) AND TABLE_NAME = ?"

	var schema any // NULL selects the connection's database
	if qualifier != "" {
		schema = qualifier
	}

	rows, err := s.db.QueryContext(ctx, query, schema, table)
	if err != nil {
		return nil, coreerrs.WrapOperation(err, "read scheduler schema")
	}

	defer func() { _ = rows.Close() }()

	cols := make(map[string]bool)

	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, coreerrs.WrapOperation(err, "read scheduler schema")
		}

		cols[strings.ToLower(name)] = true
	}

	if err := rows.Err(); err != nil {
		return nil, coreerrs.WrapOperation(err, "read scheduler schema")
	}

	return cols, nil
}

// postgresSchema lists the PostgreSQL DDL with every history statement before
// every tasks statement. EnsureSchema runs it in one transaction, which holds
// each table lock until commit (CREATE INDEX IF NOT EXISTS locks an existing
// table too), so it must lock the tables in DeleteTask's order — history, then
// tasks — or the two can deadlock.
func (s *Store) postgresSchema() []string {
	tasks, history := s.tasksTable, s.historyTable

	return []string{
		`CREATE TABLE IF NOT EXISTS ` + history + ` (
  id          VARCHAR(255) COLLATE "C" PRIMARY KEY,
  task_id     VARCHAR(255) COLLATE "C" NOT NULL,
  run_id      TEXT    NOT NULL DEFAULT '',
  error       TEXT    NOT NULL DEFAULT '',
  started_at  BIGINT  NOT NULL,
  ended_at    BIGINT  NOT NULL,
  duration_ms BIGINT  NOT NULL DEFAULT 0,
  success     BOOLEAN NOT NULL` + createAddedColumns(addedHistoryColumns, Postgres) + `
)`,
		`CREATE INDEX IF NOT EXISTS ` + s.dialect.IndexName(s.historyName, "task") + ` ON ` + history + ` (task_id, started_at DESC, id DESC)`,
		`CREATE INDEX IF NOT EXISTS ` + s.dialect.IndexName(s.historyName, "ended") + ` ON ` + history + ` (ended_at)`,
		postgresAddColumns(history, addedHistoryColumns),
		`CREATE TABLE IF NOT EXISTS ` + tasks + ` (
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
  revision        BIGINT  NOT NULL DEFAULT 0` + createAddedColumns(taskControlColumns, Postgres) + `
)`,
		postgresAddColumns(tasks, addedTaskColumns),
		`CREATE INDEX IF NOT EXISTS ` + s.dialect.IndexName(s.tasksName, "due") + ` ON ` + tasks + ` (status, next_run_at)`,
		`CREATE INDEX IF NOT EXISTS ` + s.dialect.IndexName(s.tasksName, "unfinished") + ` ON ` + tasks + ` (run_started_at) WHERE run_started_at <> 0`,
		`CREATE INDEX IF NOT EXISTS ` + s.dialect.IndexName(s.tasksName, "requested") + ` ON ` + tasks + ` (run_request_id) WHERE run_request_id <> ''`,
		s.createInstancesTable(),
	}
}

// postgresAddColumns renders one idempotent ALTER TABLE for the given columns.
func postgresAddColumns(table string, columns []addedColumn) string {
	adds := make([]string, len(columns))
	for i, c := range columns {
		adds[i] = "ADD COLUMN IF NOT EXISTS " + c.name + " " + c.postgres
	}

	return "ALTER TABLE " + table + " " + strings.Join(adds, ", ")
}

// mysqlSchema declares every string column as a binary type. Widths are in
// bytes: four per character of [MaxIDLength] and [MaxScheduleLength], the most
// a utf8mb4 character takes, so any value within the character limits fits.
// The original indexes are inline. Indexes added by later releases are
// ensured separately so existing tables get them too.
func (s *Store) mysqlSchema() []string {
	return []string{
		`CREATE TABLE IF NOT EXISTS ` + s.tasksTable + ` (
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
  revision        BIGINT          NOT NULL DEFAULT 0` + createAddedColumns(taskControlColumns, MySQL) + `,
  INDEX ` + s.dialect.IndexName(s.tasksName, "due") + ` (status, next_run_at)
) ENGINE=InnoDB`,
		`CREATE TABLE IF NOT EXISTS ` + s.historyTable + ` (
  id          VARBINARY(1020) NOT NULL PRIMARY KEY,
  task_id     VARBINARY(1020) NOT NULL,
  run_id      VARBINARY(1020) NOT NULL DEFAULT '',
  error       LONGBLOB        NOT NULL,
  started_at  BIGINT          NOT NULL,
  ended_at    BIGINT          NOT NULL,
  duration_ms BIGINT          NOT NULL DEFAULT 0,
  success     BOOLEAN         NOT NULL` + createAddedColumns(addedHistoryColumns, MySQL) + `,
  INDEX ` + s.dialect.IndexName(s.historyName, "task") + ` (task_id, started_at DESC, id DESC),
  INDEX ` + s.dialect.IndexName(s.historyName, "ended") + ` (ended_at)
) ENGINE=InnoDB`,
		s.createInstancesTable(),
	}
}

func createAddedColumns(columns []addedColumn, dialect Dialect) string {
	var defs strings.Builder

	for _, c := range columns {
		definition := c.postgres
		if dialect == MySQL {
			definition = c.mysql
		}

		defs.WriteString(",\n  " + c.name + " " + definition)
	}

	return defs.String()
}

func (s *Store) createInstancesTable() string {
	id, engine := `VARCHAR(255) COLLATE "C"`, ""
	if s.dialect.name == MySQL {
		id, engine = "VARBINARY(1020) NOT NULL", " ENGINE=InnoDB"
	}

	return `CREATE TABLE IF NOT EXISTS ` + s.instancesTable + ` (
  id                            ` + id + ` PRIMARY KEY,
  started_at                    BIGINT NOT NULL DEFAULT 0,
  heartbeat_at                  BIGINT NOT NULL DEFAULT 0,
  expires_at                    BIGINT NOT NULL DEFAULT 0,
  running                       BOOLEAN NOT NULL DEFAULT FALSE,
  leader                        BOOLEAN NOT NULL DEFAULT FALSE,
  ready                         BOOLEAN NOT NULL DEFAULT FALSE,
  executing_tasks               INTEGER NOT NULL DEFAULT 0,
  available_slots               INTEGER NOT NULL DEFAULT 0,
  available_high_priority_slots INTEGER NOT NULL DEFAULT 0,
  registered_tasks              INTEGER NOT NULL DEFAULT 0
)` + engine
}

// MySQL lacks CREATE INDEX IF NOT EXISTS. Probe before creating and recheck
// after an error to tolerate a concurrent EnsureSchema creating the index.
func (s *Store) mysqlEnsureTaskIndex(ctx context.Context, suffix, column string) error {
	index := s.dialect.IndexName(s.tasksName, suffix)

	exists := func() (bool, error) {
		var schema any
		if s.tasksSchema != "" {
			schema = s.tasksSchema
		}

		const query = "SELECT INDEX_NAME FROM information_schema.STATISTICS WHERE TABLE_SCHEMA = COALESCE(?, DATABASE())" +
			" AND TABLE_NAME = ? AND INDEX_NAME = ?"

		rows, err := s.db.QueryContext(ctx, query, schema, s.tasksName, strings.Trim(index, "`"))
		if err != nil {
			return false, err
		}

		defer func() { _ = rows.Close() }()

		found := rows.Next()

		return found, rows.Err()
	}

	found, err := exists()
	if err != nil {
		return coreerrs.WrapOperation(err, "read "+suffix+" index")
	}

	if found {
		return nil
	}

	_, err = s.db.ExecContext(ctx, "CREATE INDEX "+index+" ON "+s.tasksTable+" ("+column+")")
	if err != nil {
		if found, checkErr := exists(); checkErr == nil && found {
			return nil
		}
	}

	return coreerrs.WrapOperation(err, "create "+suffix+" index")
}
