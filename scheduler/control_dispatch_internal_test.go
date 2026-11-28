// Copyright 2021-2026 ALTESSA SOLUTIONS INC.
// Use of this source code is governed by the MIT license that can be found in
// the LICENSE file.

package scheduler

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/altessa-s/go-horai"
	"github.com/altessa-s/go-horai/horaitest"
	"github.com/altessa-s/go-horai/internal/transition"
	"github.com/altessa-s/go-horai/schedule"
	"github.com/altessa-s/go-horai/storage/memory"
	"github.com/altessa-s/go-horai/task"
)

const controlTaskID = "controlled"

var lastActivation = time.Date(2096, time.February, 29, 0, 0, 0, 0, time.UTC)

func controlMemory(t *testing.T) *memory.Store {
	t.Helper()

	store, err := memory.New()
	require.NoError(t, err)

	return store
}

func controlEngine(t *testing.T, store horai.Store, opts ...Option) *Scheduler {
	t.Helper()

	s, err := New(store, append([]Option{WithTickInterval(time.Hour)}, opts...)...)
	require.NoError(t, err)

	t.Cleanup(func() { require.NoError(t, s.Stop(context.Background())) })

	return s
}

func controlState(t *testing.T, store horai.TaskStore, id string) *horai.TaskState {
	t.Helper()

	state, err := store.GetTask(t.Context(), id)
	require.NoError(t, err)
	require.NotNil(t, state)

	return state
}

func changeControlState(t *testing.T, store horai.TaskStore, id string, change func(*horai.TaskState)) *horai.TaskState {
	t.Helper()

	state := controlState(t, store, id)
	fence := horai.FenceOf(state)
	change(state)

	ok, err := store.ReplaceTaskIf(t.Context(), state, fence)
	require.NoError(t, err)
	require.True(t, ok)

	return state
}

func requestControlRun(t *testing.T, store horai.TaskStore, id string) {
	t.Helper()

	changeControlState(t, store, id, func(state *horai.TaskState) {
		require.Zero(t, state.RunStartedAt)
		require.Empty(t, state.RunRequestID)
		transition.RequestRun(state, "request", time.Unix(0, 0))
	})
}

func controlHistory(t *testing.T, store horai.HistoryStore, id string) []*horai.TaskHistory {
	t.Helper()

	var entries []*horai.TaskHistory

	for entry, err := range store.History(t.Context(), id) {
		require.NoError(t, err)

		entries = append(entries, entry)
	}

	return entries
}

func observeRun(runs chan<- task.Run, err error) task.Func {
	return func(ctx context.Context) error {
		run, _ := task.RunFromContext(ctx)
		runs <- run

		return err
	}
}

func TestControlRegistrationPrecedence(t *testing.T) {
	t.Parallel()

	store := controlMemory(t)
	now := time.Unix(10_000, 0)
	clock := horaitest.NewClock(now)
	cfg := task.Config{ID: controlTaskID, Schedule: "@every 1h", Func: func(context.Context) error { return nil }}
	register := func(cfg task.Config) {
		s := controlEngine(t, store, WithClock(clock))
		require.NoError(t, s.Register(t.Context(), cfg))
	}

	created, err := store.CreateTask(t.Context(), &horai.TaskState{
		ID: cfg.ID, Schedule: cfg.Schedule, Status: horai.TaskStatusActive, NextRunAt: now.Add(time.Hour).Unix(),
	})
	require.NoError(t, err)
	require.True(t, created)
	require.EqualValues(t, 1, controlState(t, store, cfg.ID).ConfigRevision)

	invalid := cfg
	invalid.Schedule = "invalid"
	require.ErrorIs(t, controlEngine(t, store, WithClock(clock)).Register(t.Context(), invalid), schedule.ErrInvalid)
	require.Empty(t, controlState(t, store, cfg.ID).DeclaredSchedule)

	register(cfg)

	declared := controlState(t, store, cfg.ID)
	require.Equal(t, cfg.Schedule, declared.DeclaredSchedule)
	require.EqualValues(t, 2, declared.ConfigRevision)
	require.Zero(t, declared.ScheduleRevision)

	overridden := changeControlState(t, store, cfg.ID, func(state *horai.TaskState) {
		transition.SetSchedule(state, "@every 10m", now, now.Add(10*time.Minute))
		transition.SkipNextRun(state, now)
		transition.RequestRun(state, "request", now)
		state.LastError = "previous error"
		state.LastRequestID = "previous request"
	})

	register(cfg)
	require.Equal(t, overridden.ConfigRevision, controlState(t, store, cfg.ID).ConfigRevision)

	cfg.Schedule = "@every 2h"
	register(cfg)

	changed := controlState(t, store, cfg.ID)
	require.Equal(t, cfg.Schedule, changed.DeclaredSchedule)
	require.Equal(t, overridden.Schedule, changed.Schedule)
	require.True(t, changed.ScheduleOverridden)
	require.Equal(t, overridden.ScheduleRevision, changed.ScheduleRevision)
	require.Equal(t, overridden.NextRunAt, changed.NextRunAt)
	require.Equal(t, overridden.ConfigRevision+1, changed.ConfigRevision)
	require.True(t, changed.SkipNextRun)
	require.Equal(t, overridden.LastError, changed.LastError)
	require.Equal(t, overridden.LastRequestID, changed.LastRequestID)
	require.Equal(t, overridden.RunRequestID, changed.RunRequestID)
	require.Equal(t, overridden.RunRequestedAt, changed.RunRequestedAt)

	cfg.RunOnStart = true
	register(cfg)

	pulled := controlState(t, store, cfg.ID)
	require.Equal(t, now.Unix(), pulled.NextRunAt)
	require.Equal(t, changed.ScheduleRevision, pulled.ScheduleRevision)
	require.Equal(t, changed.ConfigRevision, pulled.ConfigRevision)

	cfg.RunOnStart = false
	reset := changeControlState(t, store, cfg.ID, func(state *horai.TaskState) {
		transition.ResetSchedule(state, now, now.Add(2*time.Hour))
	})

	register(cfg)

	actual := controlState(t, store, cfg.ID)
	require.Equal(t, reset.NextRunAt, actual.NextRunAt)
	require.Equal(t, cfg.Schedule, actual.Schedule)
	require.False(t, actual.ScheduleOverridden)
	require.Equal(t, reset.ConfigRevision, actual.ConfigRevision)

	changeControlState(t, store, cfg.ID, func(state *horai.TaskState) {
		transition.SetSchedule(state, "@every 10m", now, now.Add(10*time.Minute))
	})

	cfg.Schedule = ""
	cfg.RunAt = now.Add(time.Hour)
	register(cfg)

	oneShot := controlState(t, store, cfg.ID)
	require.Empty(t, oneShot.Schedule)
	require.Empty(t, oneShot.DeclaredSchedule)
	require.False(t, oneShot.ScheduleOverridden)
	require.Equal(t, reset.ScheduleRevision+2, oneShot.ScheduleRevision)
	require.True(t, oneShot.SkipNextRun)
	require.Equal(t, "request", oneShot.RunRequestID)
}

func TestControlFinishUsesDispatchSchedule(t *testing.T) {
	t.Parallel()

	for _, mode := range []string{"scheduled claim", "requested claim", "in function"} {
		for _, decision := range []string{"same text", "change back", "reset"} {
			t.Run(mode+"/"+decision, func(t *testing.T) {
				t.Parallel()
				synctest.Test(t, func(t *testing.T) {
					testControlFinishSchedule(t, mode, decision)
				})
			})
		}
	}
}

func testControlFinishSchedule(t *testing.T, mode, decision string) {
	t.Helper()

	store := controlMemory(t)
	now := time.Now()
	entered, release := make(chan struct{}), make(chan struct{})
	barrier := func() { close(entered); <-release }
	fault := &horaitest.FaultControlStore{ControlTestStore: store}
	work := func(context.Context) error { return nil }

	switch mode {
	case "scheduled claim":
		fault.BeforeClaimRun = func(context.Context, string, horai.RunClaim) error { barrier(); return nil }
	case "requested claim":
		fault.BeforeClaimRequestedRun = func(context.Context, string, horai.RequestedRunClaim) error { barrier(); return nil }
	case "in function":
		work = func(context.Context) error { barrier(); return nil }
	}

	s := controlEngine(t, fault)
	require.NoError(t, s.Register(t.Context(), task.Config{ID: controlTaskID, Schedule: "@every 1h", RunOnStart: true, Func: work}))

	if decision == "reset" {
		changeControlState(t, store, controlTaskID, func(state *horai.TaskState) {
			transition.SetSchedule(state, state.Schedule, now, now)
		})
	}

	if mode == "requested claim" {
		requestControlRun(t, store, controlTaskID)
	}

	require.NoError(t, s.Start(t.Context()))
	s.tick()
	<-entered

	changed := changeControlState(t, store, controlTaskID, func(state *horai.TaskState) {
		if decision == "change back" {
			transition.SetSchedule(state, "@every 10m", now, now)
		}
		// Keep NextRunAt equal for the scheduled claim, which fences on it.
		next := now
		if mode != "scheduled claim" {
			next = now.Add(3 * time.Hour)
		}

		if decision == "reset" {
			transition.ResetSchedule(state, now, next)
		} else {
			transition.SetSchedule(state, "@every 1h", now, next)
		}
	})

	close(release)
	synctest.Wait()

	state := controlState(t, store, controlTaskID)
	require.NotZero(t, state.LastRunAt)
	require.Zero(t, state.RunStartedAt)
	require.Equal(t, changed.ScheduleRevision, state.ScheduleRevision)
	require.Equal(t, changed.ConfigRevision, state.ConfigRevision)
	require.Equal(t, changed.NextRunAt, state.NextRunAt)
}

func TestControlRequestPriority(t *testing.T) {
	t.Parallel()

	for _, kind := range []string{"periodic", "one shot", "last activation", "skip one shot"} {
		for _, twoWorkers := range []bool{false, true} {
			name := kind
			if twoWorkers {
				name += "/two workers"
			}

			t.Run(name, func(t *testing.T) {
				t.Parallel()
				synctest.Test(t, func(t *testing.T) {
					testControlRequestPriority(t, kind, twoWorkers)
				})
			})
		}
	}
}

func testControlRequestPriority(t *testing.T, kind string, twoWorkers bool) {
	t.Helper()

	store := controlMemory(t)
	clock := horaitest.NewClock(lastActivation.Add(-time.Second))
	runs := make(chan task.Run, 3)
	releaseManual := make(chan struct{})
	cfg := task.Config{
		ID: controlTaskID, Schedule: "@every 1h", RunOnStart: true,
		Func: func(ctx context.Context) error {
			run, _ := task.RunFromContext(ctx)
			runs <- run

			if twoWorkers && run.RequestID != "" {
				<-releaseManual
			}

			return nil
		},
	}

	switch kind {
	case "last activation":
		cfg.Schedule = "0 0 0 29 2 *"
		cfg.RunOnStart = false
	case "one shot", "skip one shot":
		cfg.Schedule = ""
		cfg.RunAt = lastActivation
	}

	entered, release := make(chan struct{}), make(chan struct{})
	fault := &horaitest.FaultControlStore{ControlTestStore: store}

	if kind == "skip one shot" {
		fault.BeforeReplaceTaskIf = func(_ context.Context, state *horai.TaskState, _ horai.TaskFence) error {
			if state.Status == horai.TaskStatusCompleted && !state.SkipNextRun {
				close(entered)
				<-release
			}

			return nil
		}
	} else {
		fault.BeforeClaimRun = func(context.Context, string, horai.RunClaim) error {
			close(entered)
			<-release

			return nil
		}
	}

	first := controlEngine(t, fault, WithClock(clock))
	require.NoError(t, first.Register(t.Context(), cfg))
	require.NoError(t, first.Start(t.Context()))

	worker := first
	if twoWorkers {
		worker = controlEngine(t, store, WithClock(clock))
		require.NoError(t, worker.Register(t.Context(), cfg))
		require.NoError(t, worker.Start(t.Context()))
	}

	if kind == "skip one shot" {
		require.NoError(t, first.SkipNextRun(t.Context(), cfg.ID))
	}

	clock.Advance(time.Second)

	go first.tick()

	<-entered
	requestControlRun(t, store, cfg.ID)

	before := controlState(t, store, cfg.ID)

	if twoWorkers {
		// Keep the request in flight on another worker until the old
		// scheduled write has used its fence.
		worker.tick()
		synctest.Wait()
	}

	close(release)
	synctest.Wait()
	close(releaseManual)
	first.tick()

	if twoWorkers {
		worker.tick()
	}

	synctest.Wait()

	require.Len(t, runs, 1)
	run := <-runs
	require.Equal(t, task.RunTriggerManual, run.Trigger)
	require.Equal(t, "request", run.RequestID)

	entries := controlHistory(t, store, cfg.ID)
	require.Len(t, entries, 1)
	require.Equal(t, run.ID, entries[0].RunID)
	require.Equal(t, run.Trigger, entries[0].Trigger)
	require.Equal(t, run.RequestID, entries[0].RequestID)

	state := controlState(t, store, cfg.ID)
	require.Empty(t, state.RunRequestID)
	require.Zero(t, state.RunRequestedAt)
	require.Equal(t, run.RequestID, state.LastRequestID)
	require.Equal(t, before.ConfigRevision, state.ConfigRevision)
	require.Equal(t, kind == "skip one shot", state.SkipNextRun)

	if kind == "one shot" || kind == "last activation" || kind == "skip one shot" {
		require.Equal(t, horai.TaskStatusCompleted, state.Status)
	}
}

func TestControlTriggerRejectsVisibleRequest(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		store := controlMemory(t)
		runs := make(chan task.Run, 1)
		s := controlEngine(t, store)
		require.NoError(t, s.Register(t.Context(), task.Config{
			ID: controlTaskID, Schedule: "@hourly", Func: observeRun(runs, nil),
		}))
		require.NoError(t, s.Start(t.Context()))
		requestControlRun(t, store, controlTaskID)
		before := controlState(t, store, controlTaskID)

		require.ErrorIs(t, s.Trigger(t.Context(), controlTaskID), horai.ErrTaskAlreadyDispatched)
		synctest.Wait()
		require.Empty(t, runs)
		require.Equal(t, before, controlState(t, store, controlTaskID))
	})
}

func TestControlTriggerAndStoredRequestRunSeparately(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		store := controlMemory(t)
		clock := horaitest.NewClock(time.Now().Truncate(time.Hour).Add(5 * time.Minute))
		localRuns, requestedRuns := make(chan task.Run, 1), make(chan task.Run, 1)

		entered, release := make(chan struct{}), make(chan struct{})
		defer close(release)

		fault := &horaitest.FaultControlStore{
			ControlTestStore: store,
			BeforeClaimRun: func(context.Context, string, horai.RunClaim) error {
				close(entered)
				<-release

				return nil
			},
		}
		first, second := controlEngine(t, fault, WithClock(clock)), controlEngine(t, store, WithClock(clock))
		cfg := task.Config{ID: controlTaskID, Schedule: "@hourly", Func: observeRun(localRuns, nil)}
		require.NoError(t, first.Register(t.Context(), cfg))
		cfg.Func = observeRun(requestedRuns, nil)
		require.NoError(t, second.Register(t.Context(), cfg))
		require.NoError(t, first.Start(t.Context()))
		require.NoError(t, second.Start(t.Context()))

		before := controlState(t, store, cfg.ID)
		require.NoError(t, first.Trigger(t.Context(), cfg.ID))
		synctest.Wait()

		select {
		case <-entered:
		default:
			t.Fatal("local claim did not start")
		}

		require.Equal(t, before, controlState(t, store, cfg.ID))

		requestControlRun(t, store, cfg.ID)
		second.tick()
		synctest.Wait()
		require.Len(t, requestedRuns, 1)
		requested := <-requestedRuns
		require.Equal(t, task.RunTriggerManual, requested.Trigger)
		require.Equal(t, "request", requested.RequestID)

		release <- struct{}{}

		synctest.Wait()
		require.Len(t, localRuns, 1)
		local := <-localRuns
		require.Equal(t, task.RunTriggerManual, local.Trigger)
		require.Empty(t, local.RequestID)
		state := controlState(t, store, cfg.ID)
		require.Equal(t, requested.RequestID, state.LastRequestID)
		require.Equal(t, before.NextRunAt, state.NextRunAt)
		require.Len(t, controlHistory(t, store, cfg.ID), 2)
	})
}

func TestScheduledStaticSlotsWaitWithoutControlStore(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		// Expose only the baseline store port.
		store := struct{ horai.Store }{Store: controlMemory(t)}
		s := controlEngine(t, store, WithMaxConcurrentTasks(1))
		runs := make(chan string, 2)

		release := make(chan struct{})
		defer close(release)

		for _, id := range []string{"first", "second"} {
			require.NoError(t, s.Register(t.Context(), task.Config{
				ID: id, Schedule: "@hourly", RunOnStart: true, Priority: task.PriorityNormal,
				Func: func(context.Context) error {
					runs <- id

					<-release

					return nil
				},
			}))
		}

		require.NoError(t, s.Start(t.Context()))

		s.tick()
		synctest.Wait()
		require.Len(t, runs, 1)
		first := <-runs

		release <- struct{}{}

		synctest.Wait()
		require.Len(t, runs, 1)
		require.NotEqual(t, first, <-runs)
	})
}

func TestControlRequestFencesOccurrence(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		store := controlMemory(t)
		entered, release := make(chan struct{}), make(chan struct{})
		fault := &horaitest.FaultControlStore{
			ControlTestStore: store,
			BeforeClaimRequestedRun: func(context.Context, string, horai.RequestedRunClaim) error {
				close(entered)
				<-release

				return nil
			},
		}
		oldRuns, newRuns := make(chan task.Run, 1), make(chan task.Run, 1)
		oldWorker := controlEngine(t, fault)
		cfg := task.Config{ID: controlTaskID, RunAt: time.Now().Add(time.Hour), Func: observeRun(oldRuns, nil)}
		require.NoError(t, oldWorker.Register(t.Context(), cfg))
		require.NoError(t, oldWorker.Start(t.Context()))
		requestControlRun(t, store, cfg.ID)

		oldWorker.tick()
		<-entered

		newWorker := controlEngine(t, store)
		cfg.RunAt = cfg.RunAt.Add(time.Hour)
		cfg.Func = observeRun(newRuns, nil)
		require.NoError(t, newWorker.Register(t.Context(), cfg))
		require.NoError(t, newWorker.Start(t.Context()))

		close(release)
		synctest.Wait()

		require.Empty(t, oldRuns)
		require.Equal(t, "request", controlState(t, store, cfg.ID).RunRequestID)
		newWorker.tick()
		synctest.Wait()

		require.Len(t, newRuns, 1)
		require.Equal(t, "request", (<-newRuns).RequestID)
		require.Equal(t, horai.TaskStatusCompleted, controlState(t, store, cfg.ID).Status)
	})
}

func TestControlRunOutcomes(t *testing.T) {
	t.Parallel()

	for _, disableHistory := range []bool{false, true} {
		t.Run(map[bool]string{false: "history", true: "history disabled"}[disableHistory], func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				store := controlMemory(t)
				now := time.Now()
				clock := horaitest.NewClock(now)
				runs := make(chan task.Run, 2)
				message := strings.Repeat("é", horai.MaxLastErrorLength+1)
				s := controlEngine(t, store, WithClock(clock))
				require.NoError(t, s.Register(t.Context(), task.Config{
					ID: controlTaskID, Schedule: "@every 1m", DisableHistory: disableHistory,
					Func: func(ctx context.Context) error {
						run, _ := task.RunFromContext(ctx)
						runs <- run

						if run.Trigger == task.RunTriggerManual {
							return errors.New(message)
						}

						return nil
					},
				}))
				require.NoError(t, s.Start(t.Context()))
				require.NoError(t, s.Pause(t.Context(), controlTaskID))
				require.ErrorIs(t, s.Trigger(t.Context(), controlTaskID), horai.ErrTaskPaused)
				requestControlRun(t, store, controlTaskID)

				s.tick()
				synctest.Wait()
				require.Len(t, runs, 1)

				manual := <-runs
				failed := controlState(t, store, controlTaskID)
				require.Equal(t, task.RunTriggerManual, manual.Trigger)
				require.Equal(t, "request", manual.RequestID)
				require.Equal(t, horai.TaskStatusPaused, failed.Status)
				require.Equal(t, strings.Repeat("é", horai.MaxLastErrorLength), failed.LastError)
				require.EqualValues(t, 1, failed.Failures)
				require.EqualValues(t, 2, failed.ConfigRevision)

				require.NoError(t, s.Resume(t.Context(), controlTaskID))
				clock.Advance(time.Minute)
				s.tick()
				synctest.Wait()
				require.Len(t, runs, 1)

				scheduled := <-runs
				state := controlState(t, store, controlTaskID)
				require.Equal(t, task.RunTriggerSchedule, scheduled.Trigger)
				require.Empty(t, scheduled.RequestID)
				require.Empty(t, state.LastError)
				require.Equal(t, manual.RequestID, state.LastRequestID)
				require.Equal(t, clock.Now().Unix(), state.LastRunAt)
				require.Zero(t, state.Failures)
				require.EqualValues(t, 3, state.ConfigRevision)

				entries := controlHistory(t, store, controlTaskID)
				if disableHistory {
					require.Empty(t, entries)
					return
				}

				require.Len(t, entries, 2)
				require.Equal(t, scheduled.ID, entries[0].RunID)
				require.Equal(t, scheduled.Trigger, entries[0].Trigger)
				require.Equal(t, manual.ID, entries[1].RunID)
				require.Equal(t, manual.RequestID, entries[1].RequestID)
				require.Equal(t, message, entries[1].Error)
			})
		})
	}
}

func TestControlTwoWorkersClaimOneRequest(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		store := controlMemory(t)

		var both sync.WaitGroup
		both.Add(2)

		release := make(chan struct{})
		fault := &horaitest.FaultControlStore{
			ControlTestStore: store,
			BeforeClaimRequestedRun: func(context.Context, string, horai.RequestedRunClaim) error {
				both.Done()
				<-release

				return nil
			},
		}
		runs := make(chan task.Run, 2)
		cfg := task.Config{ID: controlTaskID, Schedule: "@every 1h", Func: observeRun(runs, nil)}
		first, second := controlEngine(t, fault), controlEngine(t, fault)

		for _, s := range []*Scheduler{first, second} {
			require.NoError(t, s.Register(t.Context(), cfg))
			require.NoError(t, s.Start(t.Context()))
		}

		requestControlRun(t, store, cfg.ID)

		first.tick()
		second.tick()
		both.Wait()
		close(release)
		synctest.Wait()

		require.Len(t, runs, 1)
		require.Len(t, controlHistory(t, store, cfg.ID), 1)
	})
}

func TestControlRunOnStartUsesOverride(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		store := controlMemory(t)
		now := time.Now()
		clock := horaitest.NewClock(now)
		runs := make(chan task.Run, 1)
		cfg := task.Config{ID: controlTaskID, Schedule: "@every 1h", Func: observeRun(runs, nil)}
		first := controlEngine(t, store, WithClock(clock))
		require.NoError(t, first.Register(t.Context(), cfg))

		override := changeControlState(t, store, cfg.ID, func(state *horai.TaskState) {
			transition.SetSchedule(state, "@every 10m", now, now.Add(10*time.Minute))
		})

		worker := controlEngine(t, store, WithClock(clock))
		cfg.RunOnStart = true
		cfg.Schedule = "@every 2h"
		require.NoError(t, worker.Register(t.Context(), cfg))
		require.NoError(t, worker.Start(t.Context()))
		worker.tick()
		synctest.Wait()

		require.Len(t, runs, 1)
		require.Equal(t, task.RunTriggerSchedule, (<-runs).Trigger)

		state := controlState(t, store, cfg.ID)
		require.Equal(t, override.Schedule, state.Schedule)
		require.Equal(t, override.ScheduleRevision, state.ScheduleRevision)
		require.Equal(t, override.NextRunAt, state.NextRunAt)
	})
}
