// Copyright 2021-2026 ALTESSA SOLUTIONS INC.
// Use of this source code is governed by the MIT license that can be found in
// the LICENSE file.

package memory

import (
	"cmp"
	"context"
	"iter"
	"maps"
	"slices"

	"github.com/altessa-s/go-horai"
)

// RequestedRuns snapshots tasks with a stored request and no unfinished run.
func (m *Store) RequestedRuns(_ context.Context) iter.Seq2[*horai.TaskState, error] {
	return m.taskSnapshot(func(state *horai.TaskState) bool {
		return state.RunRequestID != "" && state.RunStartedAt == 0
	})
}

// ClaimRequestedRun atomically starts a run for the matching request and occurrence.
func (m *Store) ClaimRequestedRun(_ context.Context, id string, claim horai.RequestedRunClaim) (bool, error) {
	if err := claim.Validate(); err != nil {
		return false, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	state := m.tasks[id]
	if state == nil || state.RunRequestID != claim.RequestID || state.RunStartedAt != 0 ||
		state.OneShot != claim.OneShot || state.RunAt != claim.RunAt {
		return false, nil
	}

	switch state.Status {
	case horai.TaskStatusActive:
		state.Status = horai.TaskStatusRunning
	case horai.TaskStatusPaused:
		// Keep the task paused while its manual run executes.
	default:
		return false, nil
	}

	startRun(state, claim.StartedAt, claim.RunID, claim.LeaseUntil)

	return true, nil
}

func startRun(state *horai.TaskState, startedAt int64, runID string, leaseUntil int64) {
	state.RunStartedAt = startedAt
	state.LastRunID = runID
	state.RunLeaseUntil = leaseUntil
	state.RunLeaseID = runID
	state.UpdatedAt = startedAt
	state.Revision++
}

// ClaimInstance stores state only when the ID is absent or strictly expired.
func (m *Store) ClaimInstance(_ context.Context, state *horai.InstanceState, now int64) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if old := m.instances[state.ID]; old != nil && old.ExpiresAt >= now {
		return false, nil
	}

	clone := *state
	m.instances[state.ID] = &clone

	return true, nil
}

// PutInstance upserts a copy of state.
func (m *Store) PutInstance(_ context.Context, state *horai.InstanceState) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	clone := *state
	m.instances[state.ID] = &clone

	return nil
}

// Instances snapshots all instance records ordered by ID.
func (m *Store) Instances(_ context.Context) iter.Seq2[*horai.InstanceState, error] {
	return func(yield func(*horai.InstanceState, error) bool) {
		m.mu.RLock()

		states := make([]*horai.InstanceState, 0, len(m.instances))
		for _, state := range m.instances {
			clone := *state
			states = append(states, &clone)
		}

		m.mu.RUnlock()
		slices.SortFunc(states, func(a, b *horai.InstanceState) int { return cmp.Compare(a.ID, b.ID) })

		for _, state := range states {
			if !yield(state, nil) {
				return
			}
		}
	}
}

// DeleteInstance deletes the record for id, if present.
func (m *Store) DeleteInstance(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	delete(m.instances, id)

	return nil
}

// DeleteExpiredInstances deletes instances that expired strictly before cutoff.
func (m *Store) DeleteExpiredInstances(_ context.Context, cutoff int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	maps.DeleteFunc(m.instances, func(_ string, state *horai.InstanceState) bool { return state.ExpiresAt < cutoff })

	return nil
}
