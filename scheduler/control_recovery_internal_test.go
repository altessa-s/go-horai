// Copyright 2021-2026 ALTESSA SOLUTIONS INC.
// Use of this source code is governed by the MIT license that can be found in
// the LICENSE file.

package scheduler

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/altessa-s/go-horai"
	"github.com/altessa-s/go-horai/horaitest"
	"github.com/altessa-s/go-horai/storage/storagetest"
	"github.com/altessa-s/go-horai/task"
)

type failedOwnershipStore struct {
	storagetest.ControlTestStore
}

func (*failedOwnershipStore) RenewRun(context.Context, string, string, int64) (bool, error) {
	return false, errors.New("renewal unavailable")
}

func TestControlRecoversAbandonedRequests(t *testing.T) {
	t.Parallel()

	for _, mode := range []string{"active", "paused", "last activation", "slow claim"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				testAbandonedRequest(t, mode)
			})
		})
	}
}

func testAbandonedRequest(t *testing.T, mode string) {
	t.Helper()

	store := controlMemory(t)
	clock := horaitest.NewClock(lastActivation.Add(-time.Second))
	runs := make(chan task.Run, 1)
	cfg := task.Config{ID: controlTaskID, Schedule: "@every 1h", Func: observeRun(runs, nil)}

	switch mode {
	case "last activation":
		cfg.Schedule = "0 0 0 29 2 *"
	case "slow claim":
		cfg.DisableHistory = true
	}

	fault := &horaitest.FaultControlStore{
		ControlTestStore: store,
		BeforeAddHistory: func(context.Context, *horai.TaskHistory) error {
			if mode == "last activation" {
				return errors.New("history unavailable")
			}

			return nil
		},
	}
	if mode == "slow claim" {
		fault.ControlTestStore = &failedOwnershipStore{store}
		fault.AfterClaimRequestedRun = func(_ context.Context, _ string, _ horai.RequestedRunClaim, won bool, err error) {
			if won && err == nil {
				clock.Advance(2 * time.Second)
			}
		}
	}

	const abandonedID = "abandoning-worker"

	first := controlEngine(t, fault, WithClock(clock), WithInstanceID(abandonedID), WithStaleTaskTimeout(time.Second))
	require.NoError(t, first.Register(t.Context(), cfg))

	if mode == "paused" {
		require.NoError(t, first.Pause(t.Context(), cfg.ID))
	}

	changeControlState(t, store, cfg.ID, func(state *horai.TaskState) { state.LastError = "previous result" })
	requestControlRun(t, store, cfg.ID)

	var retryStore horai.Store = fault
	if mode == "slow claim" {
		retryStore = store
	}

	clock.Advance(time.Second)

	pending := controlState(t, store, cfg.ID)

	if mode == "slow claim" {
		require.NoError(t, first.Start(t.Context()))
		first.tick()
		synctest.Wait()
		require.Empty(t, runs)
		require.NoError(t, first.Stop(t.Context()))
	} else {
		// Model an abandoned worker at the point its claim committed, before
		// invoking the function or recording a result.
		ok, err := store.ClaimRequestedRun(t.Context(), cfg.ID, horai.RequestedRunClaim{
			RequestID: pending.RunRequestID, RunID: abandonedID + "/attempt",
			StartedAt: clock.Now().Unix(), LeaseUntil: clock.Now().Add(time.Hour).Unix(),
		})
		require.NoError(t, err)
		require.True(t, ok)
	}

	claimed := controlState(t, store, cfg.ID)
	require.NotZero(t, claimed.RunStartedAt)
	require.Equal(t, pending.ConfigRevision, claimed.ConfigRevision)

	clock.Advance(time.Second)
	second := controlEngine(t, retryStore, WithClock(clock), WithInstanceID(abandonedID))
	require.NoError(t, second.Start(t.Context()))
	require.NoError(t, second.Register(t.Context(), cfg))

	recovered := controlState(t, store, cfg.ID)
	require.Equal(t, pending.Status, recovered.Status)
	require.Zero(t, recovered.RunStartedAt)
	require.Zero(t, recovered.RunLeaseUntil)
	require.Empty(t, recovered.RunLeaseID)
	require.Equal(t, pending.NextRunAt, recovered.NextRunAt)
	require.Equal(t, pending.RunRequestID, recovered.RunRequestID)
	require.Equal(t, pending.RunRequestedAt, recovered.RunRequestedAt)
	require.Empty(t, recovered.LastRequestID)
	require.Equal(t, pending.LastError, recovered.LastError)
	require.EqualValues(t, 1, recovered.Failures)

	second.tick()
	synctest.Wait()
	require.Len(t, runs, 1)

	run := <-runs
	require.Equal(t, pending.RunRequestID, run.RequestID)
	require.Equal(t, task.RunTriggerManual, run.Trigger)
	require.NotEqual(t, claimed.LastRunID, run.ID)

	finished := controlState(t, store, cfg.ID)
	require.Equal(t, pending.ConfigRevision, finished.ConfigRevision)
	require.Equal(t, pending.RunRequestID, finished.LastRequestID)
	require.Empty(t, finished.LastError)
	require.Empty(t, finished.RunRequestID)

	if mode == "last activation" {
		require.Equal(t, horai.TaskStatusCompleted, finished.Status)
		require.Empty(t, controlHistory(t, store, cfg.ID))
	} else {
		require.Equal(t, pending.Status, finished.Status)
	}
}

func TestControlStaticSlotAdmitsManualFirst(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		store := controlMemory(t)
		s := controlEngine(t, store, WithMaxConcurrentTasks(1))
		require.NoError(t, s.Start(t.Context()))

		entered := make(chan string, 2)
		release := make(chan struct{})

		for _, id := range []string{"scheduled", "manual"} {
			require.NoError(t, s.Register(t.Context(), task.Config{
				ID: id, Schedule: "@every 1h", RunOnStart: id == "scheduled",
				Func: func(context.Context) error { entered <- id; <-release; return nil },
			}))
		}

		require.NoError(t, s.Trigger(t.Context(), "manual"))
		s.tick()
		synctest.Wait()
		require.Len(t, entered, 1)
		require.Equal(t, "manual", <-entered)

		close(release)
		synctest.Wait()
		s.tick()
		synctest.Wait()
		require.Len(t, entered, 1)
		require.Equal(t, "scheduled", <-entered)
	})
}

type controlLeader struct {
	leader atomic.Bool
}

func (l *controlLeader) IsLeader() bool { return l.leader.Load() }

func TestControlRequestAdmissionAndDiscard(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		store := controlMemory(t)
		leader := &controlLeader{}

		var ready atomic.Bool

		s := controlEngine(t, store, WithLeaderElector(leader), WithReadiness(ready.Load), WithConcurrencyLimit(func() int { return 1 }))
		require.NoError(t, s.Start(t.Context()))

		for _, status := range []horai.TaskStatus{horai.TaskStatusActive, horai.TaskStatusDisabled, horai.TaskStatusCompleted} {
			ok, err := store.CreateTask(t.Context(), &horai.TaskState{
				ID: status.String(), Status: status, RunRequestID: "request", LastRequestID: "previous",
			})
			require.NoError(t, err)
			require.True(t, ok)
		}

		entered, release := make(chan struct{}), make(chan struct{})
		runs := make(chan task.Run, 1)

		require.NoError(t, s.Register(t.Context(), task.Config{
			ID: "a", Schedule: "@every 1h", Func: func(context.Context) error { close(entered); <-release; return nil },
		}))
		require.NoError(t, s.Register(t.Context(), task.Config{
			ID: "b", Schedule: "@every 1h", RunOnStart: true, Func: observeRun(runs, nil),
		}))
		requestControlRun(t, store, "a")

		s.tick()
		synctest.Wait()
		require.Empty(t, runs)
		require.Equal(t, "request", controlState(t, store, "a").RunRequestID)

		leader.leader.Store(true)
		s.tick()
		synctest.Wait()
		require.Empty(t, runs)
		require.Equal(t, "request", controlState(t, store, "a").RunRequestID)

		ready.Store(true)
		s.tick()
		<-entered
		require.Empty(t, runs)
		require.Equal(t, "request", controlState(t, store, "a").RunRequestID)

		for _, status := range []horai.TaskStatus{horai.TaskStatusActive, horai.TaskStatusDisabled, horai.TaskStatusCompleted} {
			state := controlState(t, store, status.String())
			require.EqualValues(t, 1, state.ConfigRevision)
			require.Equal(t, "previous", state.LastRequestID)

			if status == horai.TaskStatusActive {
				require.Equal(t, "request", state.RunRequestID)
			} else {
				require.Empty(t, state.RunRequestID)
				require.Zero(t, state.RunRequestedAt)
			}
		}

		close(release)
		synctest.Wait()
		s.tick()
		synctest.Wait()
		require.Len(t, runs, 1)
		require.Equal(t, task.RunTriggerSchedule, (<-runs).Trigger)
	})
}

func TestControlRunProtocolKeepsConfigRevision(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		store := controlMemory(t)
		clock := horaitest.NewClock(time.Now())
		entered, release := make(chan struct{}), make(chan struct{})
		s := controlEngine(t, store, WithClock(clock), WithStaleTaskTimeout(6*time.Second))
		require.NoError(t, s.Register(t.Context(), task.Config{
			ID: controlTaskID, Schedule: "@every 1m", RunOnStart: true,
			Func: func(context.Context) error { close(entered); <-release; return nil },
		}))
		require.NoError(t, s.Start(t.Context()))
		require.NoError(t, s.SkipNextRun(t.Context(), controlTaskID))
		s.tick()

		skipped := controlState(t, store, controlTaskID)
		require.False(t, skipped.SkipNextRun)
		require.EqualValues(t, 2, skipped.ConfigRevision)

		clock.Advance(time.Minute)
		s.tick()
		<-entered

		claimed := controlState(t, store, controlTaskID)
		require.EqualValues(t, 2, claimed.ConfigRevision)

		clock.Advance(3 * time.Second)
		time.Sleep(3 * time.Second)
		synctest.Wait()

		renewed := controlState(t, store, controlTaskID)
		require.Greater(t, renewed.RunLeaseUntil, claimed.RunLeaseUntil)
		require.Equal(t, claimed.ConfigRevision, renewed.ConfigRevision)

		close(release)
		synctest.Wait()

		state := controlState(t, store, controlTaskID)
		require.Zero(t, state.RunStartedAt)
		require.Equal(t, claimed.ConfigRevision, state.ConfigRevision)
	})
}
