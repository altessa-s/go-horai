// Copyright 2021-2026 ALTESSA SOLUTIONS INC.
// Use of this source code is governed by the MIT license that can be found in
// the LICENSE file.

package sqldb

import (
	"context"
	"database/sql"
	"errors"
	"iter"
	"slices"
	"strings"

	"github.com/altessa-s/go-horai"

	coreerrs "github.com/altessa-s/go-atlas-core/errors"
)

// RequestedRuns yields tasks with an accepted request and no unfinished run,
// ordered by ID regardless of task status.
func (s *Store) RequestedRuns(ctx context.Context) iter.Seq2[*horai.TaskState, error] {
	return queryIter(ctx, s.db, s.stmts.requestedRuns, nil, scanTask)
}

// ClaimRequestedRun claims an accepted request for the registered occurrence
// and acquires its first run lease, preserving a paused task's status.
func (s *Store) ClaimRequestedRun(ctx context.Context, id string, claim horai.RequestedRunClaim) (bool, error) {
	if err := claim.Validate(); err != nil {
		return false, err
	}

	if err := checkLength(MaxIDLength, claim.RequestID, claim.RunID); err != nil {
		return false, err
	}

	return s.affected(ctx, "claim scheduler run request", s.stmts.claimRequestedRun, claim.StartedAt, claim.RunID,
		claim.LeaseUntil, claim.RunID, claim.StartedAt, id, claim.RequestID, claim.OneShot, claim.RunAt)
}

const instanceColumns = "id, started_at, heartbeat_at, expires_at, running, leader, ready, executing_tasks, " +
	"available_slots, available_high_priority_slots, registered_tasks"

func (s *Store) buildInstanceStatements(stmts *statements) {
	t, bind := s.instancesTable, s.dialect.Bind

	values := "?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?"
	insert := "INSERT INTO " + t + " (" + instanceColumns + ") VALUES (" + values + ")"
	selectRows := "SELECT " + instanceColumns + " FROM " + t
	stmts.instance = bind(selectRows+" WHERE id = ?", 1)
	stmts.instances = selectRows + " ORDER BY id"
	stmts.deleteInstance = bind("DELETE FROM "+t+" WHERE id = ?", 1)
	stmts.deleteExpiredInstances = bind("DELETE FROM "+t+" WHERE expires_at < ?", 1)

	columns := strings.Split(instanceColumns, ", ")[1:]
	assign := make([]string, len(columns))

	if s.dialect.name == Postgres {
		for i, col := range columns {
			assign[i] = col + " = EXCLUDED." + col
		}

		upsert := strings.Replace(insert, "INSERT INTO "+t, "INSERT INTO "+t+" AS stored", 1) +
			" ON CONFLICT (id) DO UPDATE SET " + strings.Join(assign, ", ")
		stmts.putInstance = bind(upsert, 1)
		stmts.claimInstance = bind(upsert+" WHERE stored.expires_at < ?", 1)

		return
	}

	for i, col := range columns {
		assign[i] = col + " = ?"
	}

	set := strings.Join(assign, ", ")
	stmts.claimInstance = "UPDATE " + t + " SET " + set + " WHERE id = ? AND expires_at < ?"
	stmts.insertInstance = insert
	stmts.putInstance = insert + " ON DUPLICATE KEY UPDATE " + set
}

func instanceArgs(state *horai.InstanceState) []any {
	return []any{state.ID, state.StartedAt, state.HeartbeatAt, state.ExpiresAt, state.Running, state.Leader, state.Ready,
		state.ExecutingTasks, state.AvailableSlots, state.AvailableHighPrioritySlots, state.RegisteredTasks}
}

// ClaimInstance stores state if the ID is absent or its stored expiry is
// strictly before now.
func (s *Store) ClaimInstance(ctx context.Context, state *horai.InstanceState, now int64) (bool, error) {
	if err := checkLength(MaxIDLength, state.ID); err != nil {
		return false, err
	}

	const op = "claim scheduler instance"

	args := instanceArgs(state)
	if s.dialect.name == Postgres {
		return s.affected(ctx, op, s.stmts.claimInstance, append(args, now)...)
	}

	update := slices.Concat(args[1:], []any{state.ID, now})
	for {
		won, err := s.affected(ctx, op, s.stmts.claimInstance, update...)
		if err != nil || won {
			return won, err
		}

		won, err = s.affected(ctx, op, s.stmts.insertInstance, args...)
		if mysqlErrorNumber(err) != mysqlDuplicateEntry {
			return won, err
		}

		// The owner may have deleted the row since the duplicate was reported.
		existing, readErr := scanInstance(s.db.QueryRowContext(ctx, s.stmts.instance, state.ID))
		if errors.Is(readErr, sql.ErrNoRows) {
			continue
		}

		if readErr != nil {
			return false, coreerrs.WrapOperation(readErr, "read scheduler instance after duplicate claim")
		}

		if existing.ExpiresAt >= now {
			return false, nil
		}

		// MySQL can report zero affected rows for an identical, expired
		// record. If another expired record appeared, try the update again.
		if *existing == *state {
			return true, nil
		}
	}
}

// PutInstance creates or replaces the status record for an instance.
func (s *Store) PutInstance(ctx context.Context, state *horai.InstanceState) error {
	if err := checkLength(MaxIDLength, state.ID); err != nil {
		return err
	}

	args := instanceArgs(state)
	if s.dialect.name == MySQL {
		args = append(args, args[1:]...)
	}

	_, err := s.db.ExecContext(ctx, s.stmts.putInstance, args...)

	return coreerrs.WrapOperation(err, "put scheduler instance")
}

// Instances yields all recorded instance statuses ordered by ID.
func (s *Store) Instances(ctx context.Context) iter.Seq2[*horai.InstanceState, error] {
	return queryIter(ctx, s.db, s.stmts.instances, nil, scanInstance)
}

func scanInstance(row rowScanner) (*horai.InstanceState, error) {
	var state horai.InstanceState
	if err := row.Scan(&state.ID, &state.StartedAt, &state.HeartbeatAt, &state.ExpiresAt, &state.Running,
		&state.Leader, &state.Ready, &state.ExecutingTasks, &state.AvailableSlots, &state.AvailableHighPrioritySlots,
		&state.RegisteredTasks); err != nil {
		return nil, err
	}

	return &state, nil
}

// DeleteInstance removes the instance status under id, if present.
func (s *Store) DeleteInstance(ctx context.Context, id string) error {
	if err := checkLength(MaxIDLength, id); err != nil {
		return err
	}

	_, err := s.db.ExecContext(ctx, s.stmts.deleteInstance, id)

	return coreerrs.WrapOperation(err, "delete scheduler instance")
}

// DeleteExpiredInstances removes statuses expiring strictly before cutoff.
func (s *Store) DeleteExpiredInstances(ctx context.Context, cutoff int64) error {
	_, err := s.db.ExecContext(ctx, s.stmts.deleteExpiredInstances, cutoff)

	return coreerrs.WrapOperation(err, "delete expired scheduler instances")
}
