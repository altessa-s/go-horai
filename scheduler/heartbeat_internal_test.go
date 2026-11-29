// Copyright 2021-2026 ALTESSA SOLUTIONS INC.
// Use of this source code is governed by the MIT license that can be found in
// the LICENSE file.

package scheduler

import (
	"context"
	"errors"
	"iter"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/altessa-s/go-horai"
	"github.com/altessa-s/go-horai/control"
	"github.com/altessa-s/go-horai/horaitest"
	"github.com/altessa-s/go-horai/storage/storagetest"
	"github.com/altessa-s/go-horai/task"
)

type instanceProbeStore struct {
	storagetest.ControlTestStore
	taskReads      atomic.Int32
	beforeTasks    func()
	beforeRecovery func()
}

func (s *instanceProbeStore) Tasks(ctx context.Context) iter.Seq2[*horai.TaskState, error] {
	s.taskReads.Add(1)

	if s.beforeTasks != nil {
		s.beforeTasks()
	}

	return s.ControlTestStore.Tasks(ctx)
}

func (s *instanceProbeStore) UnfinishedRuns(ctx context.Context) iter.Seq2[*horai.TaskState, error] {
	s.taskReads.Add(1)

	if s.beforeRecovery != nil {
		s.beforeRecovery()
	}

	return s.ControlTestStore.UnfinishedRuns(ctx)
}

func controlInstances(t *testing.T, store horai.InstanceStore) []*horai.InstanceState {
	t.Helper()

	var instances []*horai.InstanceState

	for instance, err := range store.Instances(t.Context()) {
		require.NoError(t, err)

		instances = append(instances, instance)
	}

	return instances
}

func singleControlInstance(t *testing.T, store horai.InstanceStore) *horai.InstanceState {
	t.Helper()

	instances := controlInstances(t, store)
	require.Len(t, instances, 1)

	return instances[0]
}

func TestControlInstanceIDClaim(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		store := controlMemory(t)
		clock := horaitest.NewClock(time.Now())
		probe := &instanceProbeStore{ControlTestStore: store}
		opts := []Option{WithInstanceID("shared"), WithClock(clock)}
		first, second := controlEngine(t, probe, opts...), controlEngine(t, probe, opts...)

		results := make(chan error, 2)

		for _, s := range []*Scheduler{first, second} {
			go func() { results <- s.Start(t.Context()) }()
		}

		got := 0

		for range 2 {
			if err := <-results; err != nil {
				require.ErrorIs(t, err, horai.ErrInstanceIDInUse)

				got++
			}
		}

		require.Equal(t, 1, got)
		require.EqualValues(t, 2, probe.taskReads.Load())

		synctest.Wait()

		state := singleControlInstance(t, store)
		require.Equal(t, "shared", state.ID)
		require.Equal(t, clock.Now().Unix(), state.StartedAt)
		require.Equal(t, state.StartedAt, state.HeartbeatAt)
		require.Equal(t, clock.Now().Add(3*DefaultHeartbeatInterval).Unix(), state.ExpiresAt)
		require.True(t, state.Running && state.Leader && state.Ready)
		require.EqualValues(t, -1, state.AvailableSlots)
		require.EqualValues(t, -1, state.AvailableHighPrioritySlots)
		require.True(t, state.Alive(time.Unix(state.ExpiresAt, 0)))
		require.False(t, state.Alive(time.Unix(state.ExpiresAt+1, 0)))

		require.NoError(t, first.Stop(t.Context()))
		require.NoError(t, second.Stop(t.Context()))
		require.Empty(t, controlInstances(t, store))

		// Simulate a crashed process by leaving a claim through its expiry.
		claimed, err := store.ClaimInstance(t.Context(), state, clock.Now().Unix())
		require.NoError(t, err)
		require.True(t, claimed)

		replacement := controlEngine(t, probe, opts...)

		clock.Advance(3 * DefaultHeartbeatInterval)
		require.ErrorIs(t, replacement.Start(t.Context()), horai.ErrInstanceIDInUse)
		require.EqualValues(t, 2, probe.taskReads.Load())
		clock.Advance(time.Second)
		require.NoError(t, replacement.Start(t.Context()))
		require.Equal(t, clock.Now().Unix(), singleControlInstance(t, store).StartedAt)
	})
}

func TestControlHeartbeatIndependentOfDispatch(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		store := controlMemory(t)
		put, releasePut := make(chan struct{}), make(chan struct{})
		recovery, releaseRecovery := make(chan struct{}), make(chan struct{})

		var (
			putOnce       sync.Once
			recoveryCount atomic.Int32
		)

		probe := &instanceProbeStore{
			ControlTestStore: store,
			beforeRecovery: func() {
				if recoveryCount.Add(1) == 2 {
					close(recovery)

					<-releaseRecovery
				}
			},
		}
		fault := &horaitest.FaultControlStore{
			ControlTestStore: probe,
			BeforePutInstance: func(context.Context, *horai.InstanceState) error {
				putOnce.Do(func() { close(put); <-releasePut })

				return nil
			},
		}

		s := controlEngine(t, fault, WithTickInterval(time.Second), WithHeartbeatInterval(time.Second),
			WithStaleTaskTimeout(3*time.Second))
		require.NoError(t, s.Start(t.Context()))

		<-put

		first := singleControlInstance(t, store)

		ran := make(chan struct{})

		require.NoError(t, s.Register(t.Context(), task.Config{
			ID: controlTaskID, Schedule: "@every 1h", RunOnStart: true,
			Func: func(context.Context) error { close(ran); return nil },
		}))
		<-ran
		require.Equal(t, first.HeartbeatAt, singleControlInstance(t, store).HeartbeatAt)

		close(releasePut)
		<-recovery

		time.Sleep(4 * time.Second)
		synctest.Wait()

		state := singleControlInstance(t, store)
		require.Greater(t, state.HeartbeatAt, first.HeartbeatAt+3)
		require.True(t, state.Alive(time.Now()))
		close(releaseRecovery)
	})
}

func TestControlHeartbeatDrainsAfterEarlyStop(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		store := controlMemory(t)
		invoked, releaseRun := make(chan struct{}), make(chan struct{})
		inHistory, releaseHistory := make(chan struct{}), make(chan struct{})
		fault := &horaitest.FaultControlStore{
			ControlTestStore: store,
			BeforeAddHistory: func(context.Context, *horai.TaskHistory) error {
				close(inHistory)
				<-releaseHistory

				return nil
			},
		}
		s := controlEngine(t, fault, WithInstanceID("worker"), WithHeartbeatInterval(time.Second),
			WithMaxConcurrentTasks(1))
		require.NoError(t, s.Register(t.Context(), task.Config{
			ID: controlTaskID, Schedule: "@every 1h", Priority: task.PriorityCritical,
			Func: func(context.Context) error { close(invoked); <-releaseRun; return nil },
		}))
		require.NoError(t, s.Start(t.Context()))
		requestControlRun(t, store, controlTaskID)
		requestID := controlState(t, store, controlTaskID).RunRequestID
		require.NotEmpty(t, requestID)
		s.tick()
		<-invoked

		time.Sleep(time.Second)
		synctest.Wait()

		running := singleControlInstance(t, store)
		require.True(t, running.Running)
		require.EqualValues(t, 1, running.RegisteredTasks)
		require.EqualValues(t, 1, running.ExecutingTasks)
		require.EqualValues(t, 1, running.AvailableSlots)
		require.EqualValues(t, -1, running.AvailableHighPrioritySlots)

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		require.ErrorIs(t, s.Stop(ctx), context.Canceled)

		time.Sleep(5 * time.Second)
		synctest.Wait()

		draining := singleControlInstance(t, store)
		require.False(t, draining.Running)
		require.True(t, draining.Alive(time.Now()))
		require.Greater(t, draining.HeartbeatAt, running.ExpiresAt)
		require.EqualValues(t, 1, draining.ExecutingTasks)

		replacement := controlEngine(t, store, WithInstanceID("worker"))
		require.ErrorIs(t, replacement.Start(t.Context()), horai.ErrInstanceIDInUse)

		close(releaseRun)
		<-inHistory
		time.Sleep(time.Second)
		synctest.Wait()
		require.Zero(t, singleControlInstance(t, store).ExecutingTasks)

		close(releaseHistory)
		synctest.Wait()
		require.Empty(t, controlInstances(t, store))

		entries := controlHistory(t, store, controlTaskID)
		require.Len(t, entries, 1)
		require.Equal(t, task.RunTriggerManual, entries[0].Trigger)
		require.Equal(t, requestID, entries[0].RequestID)

		require.NoError(t, replacement.Start(t.Context()))
	})
}

func TestControlHeartbeatPublishesRunningAfterStartup(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		store := controlMemory(t)
		loading, release := make(chan struct{}), make(chan struct{})
		probe := &instanceProbeStore{ControlTestStore: store, beforeTasks: func() {
			close(loading)
			<-release
		}}
		s := controlEngine(t, probe)

		started := make(chan error, 1)
		go func() { started <- s.Start(t.Context()) }()

		<-loading
		require.False(t, s.Status().Running)
		require.False(t, singleControlInstance(t, store).Running)

		close(release)
		require.NoError(t, <-started)
		synctest.Wait()
		require.True(t, s.Status().Running)
		require.True(t, singleControlInstance(t, store).Running)
	})
}

func TestControlConcurrencyCallbackCanStop(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		store := controlMemory(t)

		var s *Scheduler

		stopOnSample := false
		s = controlEngine(t, store, WithHeartbeatInterval(time.Second), WithConcurrencyLimit(func() int {
			if stopOnSample {
				require.NoError(t, s.Stop(context.Background()))
			}

			return 1
		}))
		require.NoError(t, s.Start(t.Context()))
		synctest.Wait()

		stopOnSample = true

		time.Sleep(2 * time.Second)
		synctest.Wait()
		require.True(t, singleControlInstance(t, store).Running)
		require.EqualValues(t, 1, singleControlInstance(t, store).AvailableSlots)

		s.Status()
		require.Empty(t, controlInstances(t, store))
	})
}

func TestControlHeartbeatReportsFollowerReadiness(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		store := controlMemory(t)
		controller, err := control.New(store)
		require.NoError(t, err)
		s := controlEngine(t, store, WithLeaderElector(&controlLeader{}),
			WithReadiness(func() bool { return true }), WithTickInterval(time.Second), WithHeartbeatInterval(time.Second))
		require.NoError(t, s.Start(t.Context()))
		synctest.Wait()
		time.Sleep(2 * time.Second)
		synctest.Wait()

		instances, err := controller.Instances(t.Context())
		require.NoError(t, err)
		require.Len(t, instances, 1)
		require.True(t, instances[0].Alive(time.Now()))
		require.True(t, instances[0].Running)
		require.False(t, instances[0].Leader)
		require.True(t, instances[0].Ready)
	})
}

func TestControlHeartbeatReportsReadinessWithoutSampling(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		store := controlMemory(t)
		entered, release := make(chan struct{}, 1), make(chan struct{})

		var ready atomic.Bool

		ready.Store(true)

		s := controlEngine(t, store, WithTickInterval(4*time.Second), WithHeartbeatInterval(time.Second), WithReadiness(func() bool {
			if ready.Load() {
				return true
			}

			entered <- struct{}{}

			<-release

			return false
		}))
		require.NoError(t, s.Start(t.Context()))
		synctest.Wait()
		time.Sleep(5 * time.Second)
		synctest.Wait()
		require.True(t, singleControlInstance(t, store).Ready)

		ready.Store(false)

		runs := make(chan task.Run, 1)
		require.NoError(t, s.Register(t.Context(), task.Config{
			ID: controlTaskID, Schedule: "@every 1h", RunOnStart: true, Func: observeRun(runs, nil),
		}))

		time.Sleep(2 * time.Second)
		synctest.Wait()
		require.Empty(t, entered)

		<-entered
		time.Sleep(2 * time.Second)
		synctest.Wait()
		require.True(t, singleControlInstance(t, store).Ready)
		require.Empty(t, runs)

		close(release)
		time.Sleep(time.Second)
		synctest.Wait()
		require.False(t, singleControlInstance(t, store).Ready)
		require.Empty(t, runs)
	})
}

func TestControlHeartbeatReportsWriteFailureAndCleansExpiredIDs(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		store := controlMemory(t)
		first := true
		fault := &horaitest.FaultControlStore{
			ControlTestStore: store,
			BeforePutInstance: func(context.Context, *horai.InstanceState) error {
				if first {
					first = false
					return errors.New("heartbeat unavailable")
				}

				return nil
			},
		}
		expired, err := store.ClaimInstance(t.Context(), &horai.InstanceState{ID: "expired"}, time.Now().Unix())
		require.NoError(t, err)
		require.True(t, expired)

		metrics := &horaitest.Metrics{}
		worker := controlEngine(t, fault, WithInstanceID("worker"), WithHeartbeatInterval(time.Second),
			WithCleanupInterval(time.Second), WithMetrics(metrics))
		require.NoError(t, worker.Start(t.Context()))

		time.Sleep(2 * time.Second)
		synctest.Wait()

		require.Contains(t, metrics.Events(), horaitest.Event{Kind: "storage-error", ID: "heartbeat"})
		require.Equal(t, time.Now().Unix(), singleControlInstance(t, store).HeartbeatAt)
	})
}

func TestControlOptionalStore(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		store := controlMemory(t)
		fault := &horaitest.FaultControlStore{
			ControlTestStore: store,
			BeforePutInstance: func(context.Context, *horai.InstanceState) error {
				panic("unexpected heartbeat")
			},
			BeforeClaimRequestedRun: func(context.Context, string, horai.RequestedRunClaim) error {
				panic("unexpected requested claim")
			},
		}
		legacy := struct{ horai.Store }{fault}
		s := controlEngine(t, legacy, WithHeartbeatInterval(time.Second), WithCleanupInterval(time.Second))
		require.Nil(t, s.control)
		require.NoError(t, s.Start(t.Context()))

		runs := make(chan task.Run, 1)
		require.NoError(t, s.Register(t.Context(), task.Config{
			ID: controlTaskID, Schedule: "@every 1h", RunOnStart: true, Func: observeRun(runs, nil),
		}))
		s.tick()
		time.Sleep(2 * time.Second)
		synctest.Wait()

		require.Len(t, runs, 1)
		require.Equal(t, task.RunTriggerSchedule, (<-runs).Trigger)
		require.Empty(t, controlInstances(t, store))
	})
}

type failedStartupStore struct {
	storagetest.ControlTestStore
}

func (*failedStartupStore) Tasks(context.Context) iter.Seq2[*horai.TaskState, error] {
	return func(yield func(*horai.TaskState, error) bool) {
		yield(nil, errors.New("tasks unavailable"))
	}
}

func TestControlFailedStartupReleasesInstanceID(t *testing.T) {
	t.Parallel()

	store := controlMemory(t)
	opts := []Option{WithInstanceID("startup")}
	failed := controlEngine(t, &failedStartupStore{store}, opts...)
	require.ErrorContains(t, failed.Start(t.Context()), "tasks unavailable")
	require.Empty(t, controlInstances(t, store))

	replacement := controlEngine(t, store, opts...)
	require.NoError(t, replacement.Start(t.Context()))
}
