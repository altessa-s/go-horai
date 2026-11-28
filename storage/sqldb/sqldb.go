// Copyright 2021-2026 ALTESSA SOLUTIONS INC.
// Use of this source code is governed by the MIT license that can be found in
// the LICENSE file.

package sqldb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"reflect"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/altessa-s/go-horai"
	"github.com/altessa-s/go-horai/query"
	"github.com/altessa-s/go-horai/task"

	coreerrs "github.com/altessa-s/go-atlas-core/errors"
	sqldialect "github.com/altessa-s/go-horai/storage/sqldb/internal/dialect"
)

const taskBaseColumns = "id, description, status, priority, schedule, last_run_at, next_run_at, last_run_id, run_started_at, " +
	"run_lease_until, run_lease_id, run_at, failures, skip_next_run, disable_history, unmanaged, one_shot, meta, created_at, updated_at, "
const taskControlTail = ", schedule_revision, declared_schedule, schedule_overridden, last_error, " +
	"run_request_id, run_requested_at, last_request_id, revision"

// taskColumns and taskReadColumns use the same order for writes and scans.
const taskColumns = taskBaseColumns + "config_revision" + taskControlTail
const taskReadColumns = taskBaseColumns + "GREATEST(config_revision, 1)" + taskControlTail

// historyColumns is the column list of the history table in scan order.
const historyColumns = "id, task_id, run_id, error, started_at, ended_at, duration_ms, success, run_trigger, run_request_id"

// Store implements [horai.Store] and [horai.ControlStore] on a SQL database through the
// standard database/sql package. The caller owns the *sql.DB and chooses the
// driver; the storage only needs the matching [Dialect].
//
// Task mutations use single statements and conditional writes enforce the run
// and revision fences. Methods are safe for concurrent use.
type Store struct {
	db      *sql.DB
	dialect dialect

	tasksTable, historyTable, instancesTable    string // quoted
	tasksName, historyName                      string // unqualified, for index names
	tasksSchema, historySchema, instancesSchema string // schema qualifiers, if any
	instancesName                               string // unqualified, for the advisory lock

	stmts statements

	taskFilter, historyFilter filterSource
}

// statements are the fixed queries, rendered once for the dialect.
type statements struct {
	getTask, createTask, replaceTask           string
	claim, renew, finish                       string
	requestedRuns, claimRequestedRun           string
	instance, instances, claimInstance         string
	insertInstance, putInstance                string
	deleteInstance, deleteExpiredInstances     string
	deleteHistory, deleteTask, tasks, dueTasks string
	addHistory, history, cleanupHistory        string
}

var (
	_ horai.Store        = (*Store)(nil)
	_ horai.ControlStore = (*Store)(nil)
)

// New creates a [Store] over db for the given dialect. It performs no I/O;
// call [Store.EnsureSchema] once at startup to create the tables, or apply
// the equivalent DDL through a migration tool.
//
// Example:
//
//	db, _ := sql.Open("pgx", dsn)
//	storage, err := sqldb.New(db, sqldb.Postgres)
//	if err != nil {
//		return err
//	}
//	if err := storage.EnsureSchema(ctx); err != nil {
//		return err
//	}
//	s := horai.New(storage)
func New(db *sql.DB, d Dialect, opts ...Option) (*Store, error) {
	if db == nil {
		return nil, errors.New("sqldb: database is required")
	}

	dl, err := dialectFor(d)
	if err != nil {
		return nil, err
	}

	o := newOptions(opts...)

	s := &Store{db: db, dialect: dl}
	if s.tasksTable, err = dl.Table(o.tasksTable); err != nil {
		return nil, fmt.Errorf("tasksTable: %w: %v", ErrInvalidTableName, err)
	}

	if s.historyTable, err = dl.Table(o.historyTable); err != nil {
		return nil, fmt.Errorf("historyTable: %w: %v", ErrInvalidTableName, err)
	}

	if s.instancesTable, err = dl.Table(o.instancesTable); err != nil {
		return nil, fmt.Errorf("instancesTable: %w: %v", ErrInvalidTableName, err)
	}

	if s.instancesTable == s.tasksTable || s.instancesTable == s.historyTable {
		return nil, instanceTableConflict(s.instancesTable)
	}

	s.instancesName = sqldialect.Unqualified(o.instancesTable)
	s.instancesSchema = sqldialect.Qualifier(o.instancesTable)
	s.tasksName = sqldialect.Unqualified(o.tasksTable)
	s.tasksSchema = sqldialect.Qualifier(o.tasksTable)
	s.historyName = sqldialect.Unqualified(o.historyTable)
	s.historySchema = sqldialect.Qualifier(o.historyTable)
	s.stmts = s.buildStatements()
	s.taskFilter, s.historyFilter = s.filterSources()

	return s, nil
}

func (s *Store) buildStatements() statements {
	t, h, b := s.tasksTable, s.historyTable, s.dialect.Bind
	values := "?" + strings.Repeat(", ?", strings.Count(taskColumns, ",")-1) + ", 1"

	// assign renders "c = <value of c>" for every mutable column, joined.
	mutable := mutableTaskColumns()
	assign := func(value func(col string) string) string {
		set := make([]string, len(mutable))
		for i, c := range mutable {
			set[i] = c + " = " + value(c)
		}

		return strings.Join(set, ", ")
	}

	insert := "INSERT INTO " + t + " (" + taskColumns + ") VALUES (" + values + ")"

	var create string

	switch s.dialect.name {
	case Postgres:
		create = insert + " ON CONFLICT (id) DO NOTHING"
	case MySQL:
		// MySQL has no portable insert-if-absent whose affected-rows count is
		// unambiguous under every client flag (INSERT IGNORE also downgrades
		// other errors); CreateTask runs a plain INSERT and resolves a failure by
		// checking whether the row exists.
		create = insert
	}

	replaceSet := assign(func(string) string { return "?" })

	// Status constants are inlined in FinishRun: a bare parameter as a CASE
	// result has no type PostgreSQL can infer.
	running := strconv.Itoa(int(horai.TaskStatusRunning))
	completed := strconv.Itoa(int(horai.TaskStatusCompleted))
	active := strconv.Itoa(int(horai.TaskStatusActive))
	paused := strconv.Itoa(int(horai.TaskStatusPaused))

	// claimSet stamps the run and its first lease. The claimable predicate:
	// active and no unfinished run (run_started_at = 0), optionally fenced on
	// the occurrence (next_run_at and run_at).
	const claimSet = ", run_started_at = ?, last_run_id = ?, run_lease_until = ?, run_lease_id = ?, updated_at = ?, revision = revision + 1"
	// owned is the ownership predicate shared by RenewRun and FinishRun.
	const owned = " WHERE id = ? AND last_run_id = ? AND run_started_at <> 0"
	// executed: a one-shot task still registered for the occurrence the run
	// executed (re-registration may have moved it to another run_at meanwhile).
	const executed = "(one_shot AND run_at = ?)"

	const sameSchedule = "schedule = ? AND schedule_revision = ?"

	stmts := statements{
		getTask:    b("SELECT "+taskReadColumns+" FROM "+t+" WHERE id = ?", 1),
		createTask: b(create, 1),
		replaceTask: b("UPDATE "+t+" SET "+replaceSet+", revision = ?"+
			" WHERE id = ? AND status = ? AND next_run_at = ? AND last_run_id = ? AND run_started_at = ? AND revision = ?", 1),
		claim: b("UPDATE "+t+" SET status = ?"+claimSet+
			" WHERE id = ? AND status = ? AND run_started_at = 0 AND run_request_id = '' AND next_run_at = ? AND run_at = ?", 1),
		requestedRuns: "SELECT " + taskReadColumns + " FROM " + t + " WHERE run_request_id <> '' AND run_started_at = 0 ORDER BY id",
		claimRequestedRun: b("UPDATE "+t+" SET status = CASE WHEN status = "+active+" THEN "+running+" ELSE status END"+claimSet+
			" WHERE id = ? AND run_request_id = ? AND run_request_id <> '' AND run_started_at = 0"+
			" AND status IN ("+active+", "+paused+") AND one_shot = ? AND run_at = ?", 1),
		renew: b("UPDATE "+t+" SET run_lease_until = ?, run_lease_id = ?, revision = revision + 1"+owned, 1),
		// MySQL applies SET assignments left to right and later ones see the
		// new values. Copy the request ID before clearing it.
		finish: b("UPDATE "+t+" SET"+
			" next_run_at = CASE WHEN "+executed+" THEN 0 WHEN one_shot THEN next_run_at WHEN "+sameSchedule+" THEN ? ELSE next_run_at END,"+
			" status = CASE WHEN ("+executed+" OR (NOT one_shot AND "+sameSchedule+" AND ?)) THEN "+completed+
			" WHEN status = "+running+" THEN "+active+" ELSE status END,"+
			" last_run_at = ?, updated_at = ?, run_started_at = 0, run_lease_until = 0, run_lease_id = '',"+
			" failures = CASE WHEN ? THEN 0 ELSE failures + 1 END, last_error = ?,"+
			" last_request_id = CASE WHEN run_request_id <> '' THEN run_request_id ELSE last_request_id END,"+
			" run_request_id = '', run_requested_at = 0,"+
			" revision = revision + 1"+owned, 1),
		deleteHistory:  b("DELETE FROM "+h+" WHERE task_id = ?", 1),
		deleteTask:     b("DELETE FROM "+t+" WHERE id = ?", 1),
		tasks:          "SELECT " + taskReadColumns + " FROM " + t + " ORDER BY id",
		dueTasks:       b("SELECT "+taskReadColumns+" FROM "+t+" WHERE status = ? AND next_run_at <= ? ORDER BY id", 1),
		addHistory:     b("INSERT INTO "+h+" ("+historyColumns+") VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)", 1),
		history:        b("SELECT "+historyColumns+" FROM "+h+" WHERE task_id = ? ORDER BY started_at DESC, id DESC", 1),
		cleanupHistory: b("DELETE FROM "+h+" WHERE ended_at < ?", 1),
	}

	s.buildInstanceStatements(&stmts)

	return stmts
}

// mutableTaskColumns lists every task column except the key and the revision.
func mutableTaskColumns() []string {
	cols := strings.Split(taskColumns, ", ")
	return cols[1 : len(cols)-1]
}

// GetTask returns the task with the given id, or (nil, nil) when it does not
// exist.
func (s *Store) GetTask(ctx context.Context, id string) (*horai.TaskState, error) {
	state, err := scanTask(s.db.QueryRowContext(ctx, s.stmts.getTask, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil //nolint:nilnil // nil state with nil error indicates "not found"
	}

	if err != nil {
		return nil, coreerrs.WrapOperation(err, "get scheduler task")
	}

	return state, nil
}

// CreateTask inserts the task with revision one only when no task with its ID
// exists. On PostgreSQL the insert is ON CONFLICT DO NOTHING; on MySQL a
// failed INSERT is reported as (false, nil) when the task exists — a duplicate
// key — and as the error otherwise.
func (s *Store) CreateTask(ctx context.Context, state *horai.TaskState) (bool, error) {
	if err := checkTask(state); err != nil {
		return false, err
	}

	args, err := taskArgs(state)
	if err != nil {
		return false, err
	}

	res, err := s.execConditional(ctx, s.stmts.createTask, append([]any{state.ID}, args...)...)
	if err != nil {
		if s.dialect.name == MySQL && !isRetryableWrite(err) && ctx.Err() == nil {
			if existing, getErr := s.GetTask(ctx, state.ID); getErr == nil && existing != nil {
				return false, nil
			}
		}

		return false, coreerrs.WrapOperation(err, "create scheduler task")
	}

	n, err := res.RowsAffected()
	if err != nil {
		return false, coreerrs.WrapOperation(err, "create scheduler task")
	}

	return n == 1, nil
}

// ClaimRun transitions the task from active to running while it is claimable —
// no accepted request or unfinished run, and the claimed occurrence
// (next_run_at and run_at) still stored. It also stores the first run lease.
func (s *Store) ClaimRun(ctx context.Context, id string, claim horai.RunClaim) (bool, error) {
	if err := claim.Validate(); err != nil {
		return false, err
	}

	if err := checkLength(MaxIDLength, claim.RunID); err != nil {
		return false, err
	}

	args := []any{int32(horai.TaskStatusRunning), claim.StartedAt, claim.RunID, claim.LeaseUntil, claim.RunID, claim.StartedAt,
		id, int32(horai.TaskStatusActive), claim.NextRunAt, claim.RunAt}

	return s.affected(ctx, "claim scheduler task", s.stmts.claim, args...)
}

// RenewRun extends the lease of the unfinished run runID and binds it to the
// run, in one conditional UPDATE.
func (s *Store) RenewRun(ctx context.Context, id, runID string, leaseUntil int64) (bool, error) {
	if runID == "" {
		return false, nil
	}

	return s.affected(ctx, "renew scheduler run", s.stmts.renew, leaseUntil, runID, id, runID)
}

// FinishRun applies the finish transition only while runID still owns an
// unfinished run, preserving concurrent pause/disable, schedule and metadata
// changes and clearing the run's lease.
func (s *Store) FinishRun(ctx context.Context, id, runID string, result horai.RunResult) (bool, error) {
	if runID == "" {
		return false, nil
	}

	return s.affected(ctx, "finish scheduler run", s.stmts.finish,
		result.RunAt, result.Schedule, result.ScheduleRevision, result.NextRunAt,
		result.RunAt, result.Schedule, result.ScheduleRevision, result.NextRunAt == 0,
		result.StartedAt, result.EndedAt,
		result.Success, sanitizeLastError(result.Error),
		id, runID,
	)
}

// affected runs a conditional write and reports whether it updated one row.
// Task mutations increment revision, so MySQL counts a matched task as changed.
func (s *Store) affected(ctx context.Context, op, query string, args ...any) (bool, error) {
	res, err := s.execConditional(ctx, query, args...)
	if err != nil {
		return false, coreerrs.WrapOperation(err, op)
	}

	n, err := res.RowsAffected()
	if err != nil {
		return false, coreerrs.WrapOperation(err, op)
	}

	return n == 1, nil
}

// execConditional repeats only writes the server aborted. Every ExecContext
// runs in a new implicit transaction, so it rechecks the original predicate.
func (s *Store) execConditional(ctx context.Context, query string, args ...any) (sql.Result, error) {
	const maxAttempts = 8

	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		res, err := s.db.ExecContext(ctx, query, args...)
		if attempt == maxAttempts || !isRetryableWrite(err) {
			return res, err
		}
	}
}

func isRetryableWrite(err error) bool {
	if state, ok := errors.AsType[interface {
		error
		SQLState() string
	}](err); ok {
		switch state.SQLState() {
		case "40001", "40P01": // serialization failure, deadlock
			return true
		}
	}

	number := mysqlErrorNumber(err)

	return number == mysqlLockDeadlock || number == mysqlRecordChanged
}

const (
	mysqlDuplicateEntry = 1062 // ER_DUP_ENTRY
	mysqlLockDeadlock   = 1213 // ER_LOCK_DEADLOCK
	mysqlRecordChanged  = 1020 // ER_CHECKREAD, a MariaDB snapshot conflict
)

func mysqlErrorNumber(err error) uint64 {
	// go-sql-driver/mysql exposes the server number as a field. Inspect
	// only its concrete error type to keep the driver a caller dependency.
	const maxErrorNodes = 32

	var number uint64

	_ = coreerrs.Walk(err, maxErrorNodes, func(err error) bool {
		v := reflect.ValueOf(err)
		if v.Kind() != reflect.Pointer || v.IsNil() {
			return true
		}

		t := v.Type().Elem()
		if t.PkgPath() != "github.com/go-sql-driver/mysql" || t.Name() != "MySQLError" {
			return true
		}

		code := v.Elem().FieldByName("Number")
		if code.Kind() != reflect.Uint16 {
			return true
		}

		number = code.Uint()

		return false
	})

	return number
}

// DeleteTask removes the task and its history in one transaction. Deleting a
// missing task is not an error.
func (s *Store) DeleteTask(ctx context.Context, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return coreerrs.WrapOperation(err, "delete scheduler task")
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, s.stmts.deleteHistory, id); err != nil {
		return coreerrs.WrapOperation(err, "delete scheduler task history")
	}

	if _, err := tx.ExecContext(ctx, s.stmts.deleteTask, id); err != nil {
		return coreerrs.WrapOperation(err, "delete scheduler task")
	}

	return coreerrs.WrapOperation(tx.Commit(), "delete scheduler task")
}

// Tasks yields every task ordered by ID. The query runs on first iteration and
// its rows are closed on exhaustion or early break.
func (s *Store) Tasks(ctx context.Context) iter.Seq2[*horai.TaskState, error] {
	return queryIter(ctx, s.db, s.stmts.tasks, nil, scanTask)
}

// DueTasks yields the active tasks with next_run_at <= now ordered by ID; the
// predicate is served by the (status, next_run_at) index.
func (s *Store) DueTasks(ctx context.Context, now int64) iter.Seq2[*horai.TaskState, error] {
	return queryIter(ctx, s.db, s.stmts.dueTasks, []any{int32(horai.TaskStatusActive), now}, scanTask)
}

// AddHistory inserts one history entry.
func (s *Store) AddHistory(ctx context.Context, h *horai.TaskHistory) error {
	if err := checkLength(MaxIDLength, h.ID, h.TaskID, h.RunID, h.RequestID); err != nil {
		return err
	}

	if _, err := s.db.ExecContext(ctx, s.stmts.addHistory,
		h.ID, h.TaskID, h.RunID, h.Error, h.StartedAt, h.EndedAt, h.DurationMs, h.Success, int32(h.Trigger), h.RequestID); err != nil {
		return coreerrs.WrapOperation(err, "add scheduler history")
	}

	return nil
}

// History yields the task's history ordered by StartedAt descending, ID
// descending as tie-breaker — the order [Store.ListHistory] uses.
func (s *Store) History(ctx context.Context, id string) iter.Seq2[*horai.TaskHistory, error] {
	return queryIter(ctx, s.db, s.stmts.history, []any{id}, scanHistory)
}

// CleanupHistory deletes history entries that ended before now minus
// retention (Unix seconds, like every scheduler timestamp).
func (s *Store) CleanupHistory(ctx context.Context, endedBefore int64) error {
	if _, err := s.db.ExecContext(ctx, s.stmts.cleanupHistory, endedBefore); err != nil {
		return coreerrs.WrapOperation(err, "clean up scheduler history")
	}

	return nil
}

// ListTasks returns up to pg.Limit+1 tasks with ID greater than
// pg.AfterID, ordered by ID. A non-nil f is translated to a parameterized SQL
// predicate and evaluated by the database.
func (s *Store) ListTasks(ctx context.Context, pg horai.TaskPage, f query.Expr) ([]*horai.TaskState, error) {
	if err := horai.ValidatePageLimit(pg.Limit); err != nil {
		return nil, err
	}

	from, where, args, err := s.filterClause(f, query.TaskFields(), s.tasksTable, s.taskFilter)
	if err != nil {
		return nil, err
	}

	next := len(args) + 1 // the filter owns placeholders 1..len(args)

	own := ""
	if pg.AfterID != "" {
		own = " AND id > ?"

		args = append(args, pg.AfterID)
	}

	query := "SELECT " + taskReadColumns + " FROM " + from + " WHERE " + where +
		s.dialect.Bind(own+" ORDER BY id LIMIT ?", next)

	return collect(queryIter(ctx, s.db, query, append(args, pg.Limit+1), scanTask))
}

// ListHistory returns up to pg.Limit+1 history entries of taskID after the
// cursor, ordered by StartedAt descending and ID descending. A non-nil f is
// evaluated by the database.
func (s *Store) ListHistory(ctx context.Context, taskID string, pg horai.HistoryPage, f query.Expr) ([]*horai.TaskHistory, error) {
	if err := horai.ValidatePageLimit(pg.Limit); err != nil {
		return nil, err
	}

	from, where, args, err := s.filterClause(f, query.HistoryFields(), s.historyTable, s.historyFilter)
	if err != nil {
		return nil, err
	}

	next := len(args) + 1 // the filter owns placeholders 1..len(args)
	own := " AND task_id = ?"

	args = append(args, taskID)

	if pg.AfterID != "" {
		own += " AND (started_at < ? OR (started_at = ? AND id < ?))"

		args = append(args, pg.AfterStartedAt, pg.AfterStartedAt, pg.AfterID)
	}

	query := "SELECT " + historyColumns + " FROM " + from + " WHERE " + where +
		s.dialect.Bind(own+" ORDER BY started_at DESC, id DESC LIMIT ?", next)

	return collect(queryIter(ctx, s.db, query, append(args, pg.Limit+1), scanHistory))
}

// filterClause renders f as a parenthesized predicate whose placeholders start
// at 1, so the caller's own predicates follow it textually and numerically,
// and returns the relation to read from: table when f is nil (the predicate is
// then always true), src.from otherwise. Translators are not safe for
// concurrent use, so one is built per call.
func (s *Store) filterClause(f query.Expr, fields []query.Field, table string, src filterSource) (string, string, []any, error) {
	where, args, err := translate(f, fields, s.dialect.name)
	return table, where, args, err
}

type filterSource struct{}

func (s *Store) filterSources() (filterSource, filterSource) { return filterSource{}, filterSource{} }

// checkTask rejects a task whose ID-like fields exceed their columns.
func checkTask(state *horai.TaskState) error {
	if err := checkLength(MaxIDLength, state.ID, state.LastRunID, state.RunLeaseID, state.RunRequestID, state.LastRequestID); err != nil {
		return err
	}

	return checkLength(MaxScheduleLength, state.Schedule, state.DeclaredSchedule)
}

// checkLength reports [ErrValueTooLong] when any value has more than limit
// characters.
func checkLength(limit int, values ...string) error {
	for _, v := range values {
		if n := utf8.RuneCountInString(v); n > limit {
			return fmt.Errorf("%w: %d characters, limit %d", ErrValueTooLong, n, limit)
		}
	}

	return nil
}

// taskArgs returns the mutable column values of state in taskColumns order.
func taskArgs(state *horai.TaskState) ([]any, error) {
	meta := []byte("{}")

	if len(state.Meta) > 0 {
		var err error
		if meta, err = json.Marshal(state.Meta); err != nil {
			return nil, coreerrs.WrapOperation(err, "encode scheduler task meta")
		}
	}

	return []any{
		state.Description, int32(state.Status), int32(state.Priority), state.Schedule,
		state.LastRunAt, state.NextRunAt, state.LastRunID, state.RunStartedAt,
		state.RunLeaseUntil, state.RunLeaseID, state.RunAt, state.Failures,
		state.SkipNextRun, state.DisableHistory, state.Unmanaged, state.OneShot,
		string(meta), state.CreatedAt, state.UpdatedAt,
		max(state.ConfigRevision, 1), state.ScheduleRevision, state.DeclaredSchedule, state.ScheduleOverridden,
		sanitizeLastError(state.LastError), state.RunRequestID, state.RunRequestedAt, state.LastRequestID,
	}, nil
}

// sanitizeLastError replaces NUL and each invalid UTF-8 byte with U+FFFD and
// keeps at most MaxLastErrorLength characters.
func sanitizeLastError(value string) string {
	var b strings.Builder

	count := 0
	for _, r := range value {
		if count == horai.MaxLastErrorLength {
			break
		}

		if r == 0 {
			r = utf8.RuneError
		}

		count++

		b.WriteRune(r)
	}

	return b.String()
}

// rowScanner is the common part of *sql.Row and *sql.Rows.
type rowScanner interface {
	Scan(dest ...any) error
}

func scanTask(r rowScanner) (*horai.TaskState, error) {
	var (
		t                horai.TaskState
		status, priority int32
		meta             string
	)
	if err := r.Scan(&t.ID, &t.Description, &status, &priority, &t.Schedule, &t.LastRunAt, &t.NextRunAt, &t.LastRunID,
		&t.RunStartedAt, &t.RunLeaseUntil, &t.RunLeaseID, &t.RunAt, &t.Failures, &t.SkipNextRun, &t.DisableHistory,
		&t.Unmanaged, &t.OneShot, &meta, &t.CreatedAt, &t.UpdatedAt,
		&t.ConfigRevision, &t.ScheduleRevision, &t.DeclaredSchedule, &t.ScheduleOverridden,
		&t.LastError, &t.RunRequestID, &t.RunRequestedAt, &t.LastRequestID, &t.Revision); err != nil {
		return nil, err
	}

	t.Status = horai.TaskStatus(status)

	t.Priority = task.Priority(priority)
	if meta != "" && meta != "{}" {
		if err := json.Unmarshal([]byte(meta), &t.Meta); err != nil {
			return nil, coreerrs.WrapOperation(err, "decode scheduler task meta")
		}
	}

	return &t, nil
}

func scanHistory(r rowScanner) (*horai.TaskHistory, error) {
	var h horai.TaskHistory
	if err := r.Scan(&h.ID, &h.TaskID, &h.RunID, &h.Error, &h.StartedAt, &h.EndedAt, &h.DurationMs, &h.Success, &h.Trigger, &h.RequestID); err != nil {
		return nil, err
	}

	return &h, nil
}

// queryIter runs query lazily on first iteration and yields scanned rows. Rows
// are closed on exhaustion, error or early break; errors are yielded inline and
// end the iteration.
func queryIter[T any](ctx context.Context, db *sql.DB, query string, args []any, scan func(rowScanner) (*T, error)) iter.Seq2[*T, error] {
	return func(yield func(*T, error) bool) {
		rows, err := db.QueryContext(ctx, query, args...)
		if err != nil {
			yield(nil, coreerrs.WrapOperation(err, "query scheduler storage"))
			return
		}
		defer func() { _ = rows.Close() }()

		for rows.Next() {
			v, err := scan(rows)
			if err != nil {
				yield(nil, coreerrs.WrapOperation(err, "scan scheduler row"))
				return
			}

			if !yield(v, nil) {
				return
			}
		}

		if err := rows.Err(); err != nil {
			yield(nil, coreerrs.WrapOperation(err, "read scheduler rows"))
		}
	}
}

func collect[T any](seq iter.Seq2[*T, error]) ([]*T, error) {
	var out []*T

	for v, err := range seq {
		if err != nil {
			return nil, err
		}

		out = append(out, v)
	}

	return out, nil
}

// UnfinishedRuns selects unfinished executions through the run-start index, independent of status.
func (s *Store) UnfinishedRuns(ctx context.Context) iter.Seq2[*horai.TaskState, error] {
	return queryIter(ctx, s.db, "SELECT "+taskReadColumns+" FROM "+s.tasksTable+" WHERE run_started_at <> 0 ORDER BY id", nil, scanTask)
}

// DeleteHistory removes every history entry of one task.
func (s *Store) DeleteHistory(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, s.stmts.deleteHistory, id)
	return err
}

// ReplaceTaskIf replaces the task only while every fenced column still equals
// expect, in one conditional UPDATE that stores expect.Revision+1.
func (s *Store) ReplaceTaskIf(ctx context.Context, state *horai.TaskState, expect horai.TaskFence) (bool, error) {
	if err := checkTask(state); err != nil {
		return false, err
	}

	args, err := taskArgs(state)
	if err != nil {
		return false, err
	}

	args = append(args, expect.Revision+1, state.ID,
		int32(expect.Status), expect.NextRunAt, expect.LastRunID, expect.RunStartedAt, expect.Revision)

	return s.affected(ctx, "replace scheduler task", s.stmts.replaceTask, args...)
}
