// Copyright 2021-2026 ALTESSA SOLUTIONS INC.
// Use of this source code is governed by the MIT license that can be found in
// the LICENSE file.

package control_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/altessa-s/go-horai"
	"github.com/altessa-s/go-horai/control"
)

// gate holds the first n writes at the barrier until all n have read the record and reached it.
func (r *rig) gate(n int) {
	var (
		arrived atomic.Int32
		barrier sync.WaitGroup
	)

	barrier.Add(n)

	r.fault.BeforeReplaceTaskIf = func(context.Context, *horai.TaskState, horai.TaskFence) error {
		if int(arrived.Add(1)) <= n {
			barrier.Done()
			barrier.Wait()
		}

		return nil
	}
}

// before runs f once, immediately before the first fenced write, to commit another writer's change after the
// controller has read the record.
func (r *rig) before(f func()) {
	var once sync.Once

	r.fault.BeforeReplaceTaskIf = func(context.Context, *horai.TaskState, horai.TaskFence) error {
		once.Do(f)

		return nil
	}
}

// both runs the two calls concurrently and returns their errors.
func both(a, b func() error) (errA, errB error) {
	var wg sync.WaitGroup

	wg.Go(func() { errA = a() })
	wg.Go(func() { errB = b() })
	wg.Wait()

	return errA, errB
}

// statusesFor lists the statuses in which a configuration operation passes its state rule on a periodic task.
var statusesFor = map[string][]horai.TaskStatus{
	"Pause":         {horai.TaskStatusActive, horai.TaskStatusRunning},
	"Resume":        {horai.TaskStatusPaused},
	"Disable":       {horai.TaskStatusActive, horai.TaskStatusRunning, horai.TaskStatusPaused, horai.TaskStatusDisabled},
	"Enable":        {horai.TaskStatusDisabled},
	"SkipNextRun":   {horai.TaskStatusActive, horai.TaskStatusRunning, horai.TaskStatusPaused, horai.TaskStatusDisabled},
	"SetSchedule":   {horai.TaskStatusActive, horai.TaskStatusRunning, horai.TaskStatusPaused, horai.TaskStatusDisabled},
	"ResetSchedule": {horai.TaskStatusActive, horai.TaskStatusRunning, horai.TaskStatusPaused, horai.TaskStatusDisabled},
}

var configOperations = []string{"Pause", "Resume", "Disable", "Enable", "SkipNextRun", "SetSchedule", "ResetSchedule"}

func commonStatus(a, b string) (horai.TaskStatus, bool) {
	for _, status := range statusesFor[a] {
		if slices.Contains(statusesFor[b], status) {
			return status, true
		}
	}

	return 0, false
}

func TestTwoConfigurationWritesWithOneExpected(t *testing.T) {
	t.Parallel()

	pairs := 0

	for _, first := range configOperations {
		for _, second := range configOperations {
			status, ok := commonStatus(first, second)
			if !ok {
				continue
			}

			pairs++

			t.Run(fmt.Sprintf("%s+%s", first, second), func(t *testing.T) {
				t.Parallel()

				r := newRig(t)
				before := r.add(withStatus(status))
				r.gate(2)

				errA, errB := both(
					func() error {
						_, err := operation1(first).call(r.ctl, t.Context(), "task", before.ConfigRevision)

						return err
					},
					func() error {
						_, err := operation1(second).call(r.ctl, t.Context(), "task", before.ConfigRevision)

						return err
					},
				)

				var conflicts, successes int

				for _, err := range []error{errA, errB} {
					switch {
					case err == nil:
						successes++
					case errors.Is(err, horai.ErrRevisionConflict):
						conflicts++
					default:
						require.NoError(t, err, "unexpected failure class")
					}
				}

				require.Equal(t, 1, conflicts, "exactly one writer is refused")
				require.Equal(t, 1, successes)
				require.Equal(t, before.ConfigRevision+1, r.get().ConfigRevision)
			})
		}
	}

	require.Greater(t, pairs, 20, "the matrix of pairs is not empty")
}

func TestConfigurationWriteCommittedBeforeRequestRun(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	before := r.add()

	r.before(func() {
		_, err := r.plain.Pause(t.Context(), "task", before.ConfigRevision)
		require.NoError(t, err)
	})

	got, err := r.ctl.RequestRun(t.Context(), "task", before.ConfigRevision)
	require.ErrorIs(t, err, horai.ErrRevisionConflict)
	require.Nil(t, got)

	stored := r.get()
	require.Empty(t, stored.RunRequestID, "the refused request left nothing behind")
	require.Equal(t, before.ConfigRevision+1, stored.ConfigRevision)
}

func TestRequestRunCommittedBeforeConfigurationWrite(t *testing.T) {
	t.Parallel()

	t.Run("pause passes and keeps the request", func(t *testing.T) {
		t.Parallel()

		r := newRig(t)
		before := r.add()

		var requestID string

		r.before(func() {
			accepted, err := r.plain.RequestRun(t.Context(), "task", before.ConfigRevision)
			require.NoError(t, err)

			requestID = accepted.RunRequestID
		})

		got, err := r.ctl.Pause(t.Context(), "task", before.ConfigRevision)
		require.NoError(t, err, "the request left the configuration revision alone")
		require.Equal(t, requestID, got.RunRequestID)
		require.Equal(t, horai.TaskStatusPaused, got.Status)
		require.Equal(t, before.ConfigRevision+1, got.ConfigRevision)
	})

	t.Run("disable clears the request it found", func(t *testing.T) {
		t.Parallel()

		r := newRig(t)
		before := r.add()

		r.before(func() {
			_, err := r.plain.RequestRun(t.Context(), "task", before.ConfigRevision)
			require.NoError(t, err)
		})

		got, err := r.ctl.Disable(t.Context(), "task", before.ConfigRevision)
		require.NoError(t, err)
		require.Empty(t, got.RunRequestID)
		require.Zero(t, got.RunRequestedAt)
		require.Equal(t, r.get(), got)
	})
}

func TestSecondRequestRun(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	r.add()

	first, err := r.ctl.RequestRun(t.Context(), "task", 0)
	require.NoError(t, err)

	// The first request is held unfinished: accepted, then executing.
	_, err = r.ctl.RequestRun(t.Context(), "task", 0)
	require.ErrorIs(t, err, horai.ErrRunPending)
	require.ErrorIs(t, err, horai.ErrTaskAlreadyDispatched)
	require.ErrorIs(t, err, horai.ErrInvalidTransition)

	claim := horai.RequestedRunClaim{RequestID: first.RunRequestID, StartedAt: epoch.Unix(), RunID: "run-1", LeaseUntil: epoch.Unix() + 600}
	won, err := r.base.ClaimRequestedRun(t.Context(), "task", claim)
	require.NoError(t, err)
	require.True(t, won)

	_, err = r.ctl.RequestRun(t.Context(), "task", 0)
	require.ErrorIs(t, err, horai.ErrRunInProgress)
	require.NotErrorIs(t, err, horai.ErrRunPending)
	require.ErrorIs(t, err, horai.ErrTaskAlreadyDispatched, "an executing request still holds the task")

	stored := r.get()
	finished, err := r.base.FinishRun(t.Context(), "task", "run-1", horai.RunResult{
		StartedAt: claim.StartedAt, EndedAt: claim.StartedAt + 1, NextRunAt: stored.NextRunAt,
		Schedule: stored.Schedule, ScheduleRevision: stored.ScheduleRevision, Success: true,
	})
	require.NoError(t, err)
	require.True(t, finished)

	after := r.get()
	require.Equal(t, first.RunRequestID, after.LastRequestID)
	require.Empty(t, after.RunRequestID)

	second, err := r.ctl.RequestRun(t.Context(), "task", after.ConfigRevision)
	require.NoError(t, err, "the first request finished before the second call read the record")
	require.NotEqual(t, first.RunRequestID, second.RunRequestID)
}

func TestTwoRequestRunsWithOneBarrier(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	r.add()
	r.gate(2)

	var (
		mu  sync.Mutex
		ids []string
	)

	errA, errB := both(
		func() error { return collectRequest(r, &mu, &ids) },
		func() error { return collectRequest(r, &mu, &ids) },
	)

	require.Len(t, ids, 1)

	var refused int

	for _, err := range []error{errA, errB} {
		if err != nil {
			require.ErrorIs(t, err, horai.ErrTaskAlreadyDispatched)
			require.ErrorIs(t, err, horai.ErrRunPending)

			var pending *horai.RunPendingError
			require.ErrorAs(t, err, &pending)
			require.Equal(t, ids[0], pending.RequestID)

			refused++
		}
	}

	require.Equal(t, 1, refused)
	require.Equal(t, ids[0], r.get().RunRequestID)
}

func collectRequest(r *rig, mu *sync.Mutex, ids *[]string) error {
	got, err := r.ctl.RequestRun(context.Background(), "task", 0)
	if err != nil {
		return err
	}

	mu.Lock()

	*ids = append(*ids, got.RunRequestID)
	mu.Unlock()

	return nil
}

func TestTwoPausesWithoutExpected(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	before := r.add()
	r.gate(2)

	errA, errB := both(
		func() error { _, err := r.ctl.Pause(t.Context(), "task", 0); return err },
		func() error { _, err := r.ctl.Pause(t.Context(), "task", 0); return err },
	)

	var paused, succeeded int

	for _, err := range []error{errA, errB} {
		switch {
		case err == nil:
			succeeded++
		case errors.Is(err, horai.ErrTaskPaused):
			require.ErrorIs(t, err, horai.ErrInvalidTransition)

			paused++
		default:
			require.NoError(t, err)
		}
	}

	require.Equal(t, 1, succeeded)
	require.Equal(t, 1, paused)
	require.Equal(t, before.ConfigRevision+1, r.get().ConfigRevision)
}

func TestTwoSetSchedulesWithoutExpected(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	before := r.add()
	r.gate(2)

	var snapA, snapB *horai.TaskState

	errA, errB := both(
		func() (err error) { snapA, err = r.ctl.SetSchedule(t.Context(), "task", "@every 2h", 0); return err },
		func() (err error) { snapB, err = r.ctl.SetSchedule(t.Context(), "task", "@every 3h", 0); return err },
	)
	require.NoError(t, errA)
	require.NoError(t, errB)

	// Both apply: the snapshots carry fence plus one of consecutive commits, and the later one is the final record.
	first, last := snapA, snapB
	if snapA.Revision > snapB.Revision {
		first, last = snapB, snapA
	}

	require.Equal(t, before.Revision+1, first.Revision)
	require.Equal(t, before.Revision+2, last.Revision)
	require.Equal(t, before.ConfigRevision+1, first.ConfigRevision)
	require.Equal(t, before.ConfigRevision+2, last.ConfigRevision)
	require.Equal(t, before.ScheduleRevision+2, last.ScheduleRevision)
	require.Equal(t, "@every 1h", last.DeclaredSchedule)
	require.Equal(t, last, r.get())
}

func TestRetryKeepsTheRequestID(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	before := r.add()

	var (
		attempts   []string
		competitor string
		interfered bool
	)

	r.fault.BeforeReplaceTaskIf = func(_ context.Context, state *horai.TaskState, _ horai.TaskFence) error {
		attempts = append(attempts, state.RunRequestID)

		if interfered {
			return nil
		}

		interfered = true

		// A competing request is accepted, executed and finished between the first read and the write.
		accepted, err := r.plain.RequestRun(t.Context(), "task", before.ConfigRevision)
		require.NoError(t, err)

		competitor = accepted.RunRequestID
		claim := horai.RequestedRunClaim{RequestID: competitor, StartedAt: epoch.Unix(), RunID: "run-1", LeaseUntil: epoch.Unix() + 600}
		won, err := r.base.ClaimRequestedRun(t.Context(), "task", claim)
		require.NoError(t, err)
		require.True(t, won)

		stored := r.get()
		finished, err := r.base.FinishRun(t.Context(), "task", "run-1", horai.RunResult{
			StartedAt: claim.StartedAt, EndedAt: claim.StartedAt + 1, NextRunAt: stored.NextRunAt,
			Schedule: stored.Schedule, ScheduleRevision: stored.ScheduleRevision, Success: true,
		})
		require.NoError(t, err)
		require.True(t, finished)

		return nil
	}

	got, err := r.ctl.RequestRun(t.Context(), "task", 0)
	require.NoError(t, err, "the retry re-read the record and found the competing request finished")
	require.Len(t, attempts, 2)
	require.NotEmpty(t, attempts[0])
	require.Equal(t, attempts[0], attempts[1], "the ID is generated once per call")
	require.Equal(t, attempts[0], got.RunRequestID)
	require.NotEqual(t, competitor, got.RunRequestID)
	require.Equal(t, competitor, got.LastRequestID)
}

func TestRetryExhaustion(t *testing.T) {
	t.Parallel()

	for _, expected := range []int64{0, 1} {
		t.Run(fmt.Sprintf("expected %d", expected), func(t *testing.T) {
			t.Parallel()

			r := newRig(t)
			before := r.add()

			var attempts atomic.Int32

			// Every write loses to a run-protocol style change that advances only Revision.
			r.fault.BeforeReplaceTaskIf = func(context.Context, *horai.TaskState, horai.TaskFence) error {
				attempts.Add(1)
				r.bump()

				return nil
			}

			got, err := r.ctl.Pause(t.Context(), "task", expected)
			require.ErrorIs(t, err, horai.ErrConcurrentUpdate)
			require.NotErrorIs(t, err, horai.ErrRevisionConflict)
			require.NotErrorIs(t, err, horai.ErrInvalidTransition)
			require.Nil(t, got)
			require.EqualValues(t, control.MaxUpdateAttempts, attempts.Load())
			require.Equal(t, before.ConfigRevision, r.get().ConfigRevision)
			require.Equal(t, horai.TaskStatusActive, r.get().Status)
		})
	}
}

func TestStateRuleSeesTheRunProtocol(t *testing.T) {
	t.Parallel()

	t.Run("a claim between read and write turns pause into a pause of a running task", func(t *testing.T) {
		t.Parallel()

		r := newRig(t)
		before := r.add()

		r.before(func() {
			won, err := r.base.ClaimRun(t.Context(), "task", horai.RunClaim{
				NextRunAt: before.NextRunAt, StartedAt: epoch.Unix(), RunID: "run", LeaseUntil: epoch.Unix() + 600,
			})
			require.NoError(t, err)
			require.True(t, won)
		})

		got, err := r.ctl.Pause(t.Context(), "task", before.ConfigRevision)
		require.NoError(t, err, "the claim advanced only Revision")
		require.Equal(t, horai.TaskStatusPaused, got.Status)
		require.Equal(t, "run", got.LastRunID)
		require.NotZero(t, got.RunStartedAt)
	})

	t.Run("a claim between read and write refuses a request", func(t *testing.T) {
		t.Parallel()

		r := newRig(t)
		before := r.add()

		r.before(func() {
			won, err := r.base.ClaimRun(t.Context(), "task", horai.RunClaim{
				NextRunAt: before.NextRunAt, StartedAt: epoch.Unix(), RunID: "run", LeaseUntil: epoch.Unix() + 600,
			})
			require.NoError(t, err)
			require.True(t, won)
		})

		_, err := r.ctl.RequestRun(t.Context(), "task", before.ConfigRevision)
		require.ErrorIs(t, err, horai.ErrTaskAlreadyDispatched)
		require.ErrorIs(t, err, horai.ErrRunInProgress)
		require.Empty(t, r.get().RunRequestID)
	})

	t.Run("a request between read and scheduled claim wins the occurrence", func(t *testing.T) {
		t.Parallel()

		r := newRig(t)
		before := r.add()

		_, err := r.ctl.RequestRun(t.Context(), "task", before.ConfigRevision)
		require.NoError(t, err)

		won, err := r.base.ClaimRun(t.Context(), "task", horai.RunClaim{
			NextRunAt: before.NextRunAt, StartedAt: epoch.Unix(), RunID: "run", LeaseUntil: epoch.Unix() + 600,
		})
		require.NoError(t, err)
		require.False(t, won)
	})
}
