// Copyright 2021-2026 ALTESSA SOLUTIONS INC.
// Use of this source code is governed by the MIT license that can be found in
// the LICENSE file.

package control_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/altessa-s/go-horai"
	"github.com/altessa-s/go-horai/control"
	"github.com/altessa-s/go-horai/horaitest"
	"github.com/altessa-s/go-horai/schedule"
	"github.com/altessa-s/go-horai/storage/memory"
)

var epoch = time.Date(2026, time.March, 1, 12, 0, 0, 0, time.UTC)

// noFutureSpec parses but never activates: there is no 30th of February.
const noFutureSpec = "0 0 0 30 2 *"

// rig is a controller over a fault-injecting memory store, plus a second controller over the bare store for writes
// that must commit while the first one is between its read and its write.
type rig struct {
	t     *testing.T
	base  *memory.Store
	fault *horaitest.FaultControlStore
	clock *horaitest.Clock
	ctl   *control.Controller
	plain *control.Controller
}

func newRig(t *testing.T) *rig {
	t.Helper()

	base, err := memory.New()
	require.NoError(t, err)

	fault := &horaitest.FaultControlStore{ControlTestStore: base}
	clk := horaitest.NewClock(epoch)
	ctl, err := control.New(fault, control.WithClock(clk))
	require.NoError(t, err)
	plain, err := control.New(base, control.WithClock(clk))
	require.NoError(t, err)

	return &rig{t: t, base: base, fault: fault, clock: clk, ctl: ctl, plain: plain}
}

// add stores a periodic task that is active with the given revisions and returns the stored record.
func (r *rig) add(mutate ...func(*horai.TaskState)) *horai.TaskState {
	r.t.Helper()

	state := &horai.TaskState{
		ID:               "task",
		Status:           horai.TaskStatusActive,
		Schedule:         "@every 1h",
		NextRunAt:        epoch.Add(time.Hour).Unix(),
		DeclaredSchedule: "@every 1h",
		ConfigRevision:   1,
	}
	for _, m := range mutate {
		m(state)
	}

	created, err := r.base.CreateTask(r.t.Context(), state)
	require.NoError(r.t, err)
	require.True(r.t, created)

	return r.get()
}

func (r *rig) get() *horai.TaskState {
	r.t.Helper()

	state, err := r.base.GetTask(r.t.Context(), "task")
	require.NoError(r.t, err)
	require.NotNil(r.t, state)

	return state
}

func withStatus(status horai.TaskStatus) func(*horai.TaskState) {
	return func(s *horai.TaskState) {
		s.Status = status
		if status == horai.TaskStatusRunning {
			s.RunStartedAt = epoch.Unix() - 10
			s.LastRunID = "run"
			s.RunLeaseID = "run"
			s.RunLeaseUntil = epoch.Unix() + 600
		}
	}
}

func oneShot(s *horai.TaskState) {
	s.OneShot = true
	s.Schedule = ""
	s.DeclaredSchedule = ""
	s.RunAt = epoch.Add(time.Hour).Unix()
}

func unmanaged(s *horai.TaskState) { s.Unmanaged = true }

// bump rewrites the record without changing its configuration, which advances only Revision the way a claim does.
func (r *rig) bump() {
	r.t.Helper()

	state := r.get()
	replaced, err := r.base.ReplaceTaskIf(r.t.Context(), state, horai.FenceOf(state))
	require.NoError(r.t, err)
	require.True(r.t, replaced)
}

type operation struct {
	name string
	call func(*control.Controller, context.Context, string, int64) (*horai.TaskState, error)
}

func operations() []operation {
	return []operation{
		{"Pause", (*control.Controller).Pause},
		{"Resume", (*control.Controller).Resume},
		{"Disable", (*control.Controller).Disable},
		{"Enable", (*control.Controller).Enable},
		{"SkipNextRun", (*control.Controller).SkipNextRun},
		{"SetSchedule", func(c *control.Controller, ctx context.Context, id string, expected int64) (*horai.TaskState, error) {
			return c.SetSchedule(ctx, id, "@every 2h", expected)
		}},
		{"ResetSchedule", (*control.Controller).ResetSchedule},
		{"RequestRun", (*control.Controller).RequestRun},
	}
}

func operation1(name string) operation {
	for _, op := range operations() {
		if op.name == name {
			return op
		}
	}

	panic("unknown operation " + name)
}

var statuses = []horai.TaskStatus{
	horai.TaskStatusActive,
	horai.TaskStatusRunning,
	horai.TaskStatusPaused,
	horai.TaskStatusDisabled,
	horai.TaskStatusCompleted,
}

// refusals names, for every operation and periodic status, the sentinel that refuses it. A missing entry is accepted.
var refusals = map[string]map[horai.TaskStatus]error{
	"Pause": {
		horai.TaskStatusPaused:    horai.ErrTaskPaused,
		horai.TaskStatusDisabled:  horai.ErrTaskDisabled,
		horai.TaskStatusCompleted: horai.ErrTaskCompleted,
	},
	"Resume": {
		horai.TaskStatusActive:    horai.ErrTaskNotPaused,
		horai.TaskStatusRunning:   horai.ErrTaskNotPaused,
		horai.TaskStatusDisabled:  horai.ErrTaskNotPaused,
		horai.TaskStatusCompleted: horai.ErrTaskCompleted,
	},
	"Disable": {
		horai.TaskStatusCompleted: horai.ErrTaskCompleted,
	},
	"Enable": {
		horai.TaskStatusActive:    horai.ErrTaskNotDisabled,
		horai.TaskStatusRunning:   horai.ErrTaskNotDisabled,
		horai.TaskStatusPaused:    horai.ErrTaskNotDisabled,
		horai.TaskStatusCompleted: horai.ErrTaskCompleted,
	},
	"SkipNextRun": {
		horai.TaskStatusCompleted: horai.ErrTaskCompleted,
	},
	"SetSchedule": {
		horai.TaskStatusCompleted: horai.ErrTaskCompleted,
	},
	"ResetSchedule": {
		horai.TaskStatusCompleted: horai.ErrTaskCompleted,
	},
	"RequestRun": {
		horai.TaskStatusRunning:   horai.ErrTaskAlreadyDispatched,
		horai.TaskStatusDisabled:  horai.ErrTaskDisabled,
		horai.TaskStatusCompleted: horai.ErrTaskCompleted,
	},
}

func TestTransitionMatrix(t *testing.T) {
	t.Parallel()

	for _, op := range operations() {
		for _, status := range statuses {
			t.Run(fmt.Sprintf("%s/%s", op.name, status), func(t *testing.T) {
				t.Parallel()

				want := refusals[op.name][status]

				for _, expected := range []string{"zero", "matching"} {
					r := newRig(t)
					before := r.add(withStatus(status))

					var exp int64
					if expected == "matching" {
						exp = before.ConfigRevision
					}

					got, err := op.call(r.ctl, t.Context(), "task", exp)
					after := r.get()

					if want != nil {
						require.ErrorIs(t, err, horai.ErrInvalidTransition, expected)
						require.ErrorIs(t, err, want, expected)
						require.Nil(t, got)
						require.Equal(t, before, after, "a refusal writes nothing")

						continue
					}

					require.NoError(t, err, expected)
					require.Equal(t, after, got, "the snapshot equals the stored record")
					require.Equal(t, before.Revision+1, got.Revision)

					wantConfig := before.ConfigRevision + 1
					if op.name == "RequestRun" {
						wantConfig = before.ConfigRevision
					}

					require.Equal(t, wantConfig, got.ConfigRevision, op.name)
				}
			})
		}
	}
}

func TestTransitionMatrixStaleRevision(t *testing.T) {
	t.Parallel()

	for _, op := range operations() {
		for _, status := range statuses {
			t.Run(fmt.Sprintf("%s/%s", op.name, status), func(t *testing.T) {
				t.Parallel()

				r := newRig(t)
				before := r.add(withStatus(status))

				got, err := op.call(r.ctl, t.Context(), "task", before.ConfigRevision+1)
				require.ErrorIs(t, err, horai.ErrRevisionConflict, "the revision check precedes the state rule")
				require.NotErrorIs(t, err, horai.ErrInvalidTransition)
				require.Nil(t, got)
				require.Equal(t, before, r.get())
			})
		}
	}
}

func TestUnmanagedRefusesEveryOperation(t *testing.T) {
	t.Parallel()

	for _, op := range operations() {
		for _, status := range statuses {
			t.Run(fmt.Sprintf("%s/%s", op.name, status), func(t *testing.T) {
				t.Parallel()

				r := newRig(t)
				before := r.add(withStatus(status), unmanaged)

				for _, exp := range []int64{0, before.ConfigRevision} {
					got, err := op.call(r.ctl, t.Context(), "task", exp)
					require.ErrorIs(t, err, horai.ErrInvalidTransition)
					require.ErrorIs(t, err, horai.ErrTaskUnmanaged, "unmanaged is checked before the status")
					require.Nil(t, got)
					require.Equal(t, before, r.get())
				}

				_, err := op.call(r.ctl, t.Context(), "task", before.ConfigRevision+1)
				require.ErrorIs(t, err, horai.ErrRevisionConflict, "the revision check precedes the unmanaged check")
			})
		}
	}
}

func TestOneShotRefusesScheduleOperations(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"SetSchedule", "ResetSchedule"} {
		r := newRig(t)
		before := r.add(oneShot)

		_, err := operation1(name).call(r.ctl, t.Context(), "task", 0)
		require.ErrorIs(t, err, horai.ErrInvalidTransition, name)
		require.ErrorIs(t, err, horai.ErrTaskOneShot, name)
		require.Equal(t, before, r.get(), name)
	}

	r := newRig(t)
	r.add(oneShot, withStatus(horai.TaskStatusCompleted))

	_, err := r.ctl.SetSchedule(t.Context(), "task", "@every 1h", 0)
	require.ErrorIs(t, err, horai.ErrTaskCompleted, "completed is checked before one-shot")
	require.NotErrorIs(t, err, horai.ErrTaskOneShot)
}

func TestRequestRunRefusals(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name   string
		mutate func(*horai.TaskState)
		want   error
	}{
		{"stored request", func(s *horai.TaskState) { s.RunRequestID = "earlier"; s.RunRequestedAt = epoch.Unix() }, horai.ErrRunPending},
		{"scheduled run", func(s *horai.TaskState) { s.RunStartedAt = epoch.Unix() - 5; s.LastRunID = "run" }, horai.ErrRunInProgress},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			r := newRig(t)
			before := r.add(tt.mutate)

			got, err := r.ctl.RequestRun(t.Context(), "task", 0)
			require.ErrorIs(t, err, tt.want)
			require.ErrorIs(t, err, horai.ErrInvalidTransition)
			require.ErrorIs(t, err, horai.ErrTaskAlreadyDispatched)
			require.Nil(t, got)
			require.Equal(t, before, r.get())

			if tt.want == horai.ErrRunPending {
				var pending *horai.RunPendingError
				require.ErrorAs(t, err, &pending)
				require.Equal(t, before.RunRequestID, pending.RequestID)
			}
		})
	}
}

func TestRequestRunUsesTheStoredInFlightMarkers(t *testing.T) {
	t.Parallel()

	// A running status without an unfinished run or a stored request is a contradictory record. A request is
	// refused only for the markers the run protocol stores: RunStartedAt and RunRequestID.
	r := newRig(t)
	r.add(func(s *horai.TaskState) { s.Status = horai.TaskStatusRunning })

	got, err := r.ctl.RequestRun(t.Context(), "task", 0)
	require.NoError(t, err)
	require.NotEmpty(t, got.RunRequestID)
	require.Equal(t, horai.TaskStatusRunning, got.Status)
}

func TestRefusedRequestLeavesNothingBehind(t *testing.T) {
	t.Parallel()

	for _, status := range []horai.TaskStatus{horai.TaskStatusDisabled, horai.TaskStatusCompleted} {
		r := newRig(t)
		r.add(withStatus(status))

		_, err := r.ctl.RequestRun(t.Context(), "task", 0)
		require.ErrorIs(t, err, horai.ErrInvalidTransition)

		stored := r.get()
		require.Empty(t, stored.RunRequestID)
		require.Zero(t, stored.RunRequestedAt)
	}
}

func TestFailureClassesAreDistinct(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	r.add()

	_, err := r.ctl.Pause(t.Context(), "missing", 0)
	require.ErrorIs(t, err, horai.ErrTaskNotFound)
	require.NotErrorIs(t, err, horai.ErrInvalidTransition)

	_, err = r.ctl.SetSchedule(t.Context(), "task", "not a schedule", 0)
	require.ErrorIs(t, err, schedule.ErrInvalid)
	require.NotErrorIs(t, err, horai.ErrInvalidTransition)

	_, err = r.ctl.SetSchedule(t.Context(), "task", noFutureSpec, 0)
	require.ErrorIs(t, err, schedule.ErrInvalid)
	require.NotErrorIs(t, err, horai.ErrInvalidTransition)

	_, err = r.ctl.Pause(t.Context(), "task", 7)
	require.ErrorIs(t, err, horai.ErrRevisionConflict)
	require.NotErrorIs(t, err, horai.ErrInvalidTransition)
	require.NotErrorIs(t, err, horai.ErrConcurrentUpdate)
}

func TestInvalidScheduleIsRejectedBeforeAnyRead(t *testing.T) {
	t.Parallel()

	r := newRig(t)

	// The task does not exist: a read would report ErrTaskNotFound.
	_, err := r.ctl.SetSchedule(t.Context(), "missing", "bogus", 0)
	require.ErrorIs(t, err, schedule.ErrInvalid)
	require.NotErrorIs(t, err, horai.ErrTaskNotFound)
}

func TestSnapshotIsOwnAndFollowsFence(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	before := r.add()

	// A claim lands between the read and the write: the loop re-reads, and the snapshot is of the retried write.
	var once bool

	r.fault.BeforeReplaceTaskIf = func(context.Context, *horai.TaskState, horai.TaskFence) error {
		if !once {
			once = true

			r.bump()
		}

		return nil
	}

	got, err := r.ctl.Pause(t.Context(), "task", before.ConfigRevision)
	require.NoError(t, err)
	require.Equal(t, before.Revision+2, got.Revision, "fence plus one of the retried write")
	require.Equal(t, r.get(), got)
}

func TestSnapshotIsNotReadAgainAfterTheWrite(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	before := r.add()

	// Another writer commits right after the controller's compare-and-swap succeeded.
	var next *horai.TaskState

	r.fault.AfterReplaceTaskIf = func(_ context.Context, _ *horai.TaskState, _ horai.TaskFence, replaced bool, _ error) {
		if replaced && next == nil {
			var err error

			next, err = r.plain.Disable(t.Context(), "task", 0)
			require.NoError(t, err)
		}
	}

	got, err := r.ctl.Pause(t.Context(), "task", before.ConfigRevision)
	require.NoError(t, err)
	require.NotNil(t, next)
	require.Equal(t, horai.TaskStatusPaused, got.Status, "the snapshot is the call's own write")
	require.Equal(t, before.Revision+1, got.Revision)
	require.Equal(t, before.ConfigRevision+1, got.ConfigRevision)
	require.Equal(t, horai.TaskStatusDisabled, r.get().Status)
	require.Equal(t, got.Revision+1, next.Revision)
}

func TestConfigRevisionIsNeverZero(t *testing.T) {
	t.Parallel()

	r := newRig(t)

	created, err := r.base.CreateTask(t.Context(), &horai.TaskState{
		ID: "task", Status: horai.TaskStatusActive, Schedule: "@every 1h", NextRunAt: epoch.Add(time.Hour).Unix(),
	})
	require.NoError(t, err)
	require.True(t, created)

	// The first etag a reader can hold is 1, never the "no check" value.
	got, err := r.ctl.Pause(t.Context(), "task", 1)
	require.NoError(t, err)
	require.EqualValues(t, 2, got.ConfigRevision)

	// RequestRun does not touch the revision but still reports a positive one.
	r2 := newRig(t)
	r2.add(func(s *horai.TaskState) { s.ConfigRevision = 0 })

	got, err = r2.ctl.RequestRun(t.Context(), "task", 0)
	require.NoError(t, err)
	require.EqualValues(t, 1, got.ConfigRevision)
}

func TestEffects(t *testing.T) {
	t.Parallel()

	now := epoch.Unix()

	t.Run("pause keeps the run in flight", func(t *testing.T) {
		t.Parallel()

		r := newRig(t)
		before := r.add(withStatus(horai.TaskStatusRunning))

		got, err := r.ctl.Pause(t.Context(), "task", 0)
		require.NoError(t, err)
		require.Equal(t, horai.TaskStatusPaused, got.Status)
		require.Equal(t, before.RunStartedAt, got.RunStartedAt)
		require.Equal(t, before.LastRunID, got.LastRunID)
		require.Equal(t, now, got.UpdatedAt)
	})

	t.Run("resume computes the next activation", func(t *testing.T) {
		t.Parallel()

		r := newRig(t)
		r.add(withStatus(horai.TaskStatusPaused), func(s *horai.TaskState) { s.NextRunAt = now - 5000 })

		got, err := r.ctl.Resume(t.Context(), "task", 0)
		require.NoError(t, err)
		require.Equal(t, horai.TaskStatusActive, got.Status)
		require.Equal(t, epoch.Add(time.Hour).Unix(), got.NextRunAt)
	})

	t.Run("resume completes an exhausted schedule", func(t *testing.T) {
		t.Parallel()

		r := newRig(t)
		r.add(withStatus(horai.TaskStatusPaused), func(s *horai.TaskState) { s.Schedule = noFutureSpec })

		got, err := r.ctl.Resume(t.Context(), "task", 0)
		require.NoError(t, err)
		require.Equal(t, horai.TaskStatusCompleted, got.Status)
		require.Zero(t, got.NextRunAt)
	})

	t.Run("resume reports a stored schedule that does not parse", func(t *testing.T) {
		t.Parallel()

		r := newRig(t)
		before := r.add(withStatus(horai.TaskStatusPaused), func(s *horai.TaskState) { s.Schedule = "garbage" })

		_, err := r.ctl.Resume(t.Context(), "task", 0)
		require.ErrorIs(t, err, control.ErrStoredScheduleInvalid)
		require.NotErrorIs(t, err, schedule.ErrInvalid, "a stored schedule is not the caller's argument")
		require.NotErrorIs(t, err, horai.ErrInvalidTransition)
		require.Equal(t, before, r.get())

		enabled := newRig(t)
		disabled := enabled.add(withStatus(horai.TaskStatusDisabled), func(s *horai.TaskState) { s.Schedule = "garbage" })

		_, err = enabled.ctl.Enable(t.Context(), "task", 0)
		require.ErrorIs(t, err, control.ErrStoredScheduleInvalid)
		require.Equal(t, disabled, enabled.get())
	})

	t.Run("one-shot keeps a future run and clamps a past one", func(t *testing.T) {
		t.Parallel()

		r := newRig(t)
		future := r.add(oneShot, withStatus(horai.TaskStatusPaused))

		got, err := r.ctl.Resume(t.Context(), "task", 0)
		require.NoError(t, err)
		require.Equal(t, future.NextRunAt, got.NextRunAt)

		r = newRig(t)
		r.add(oneShot, withStatus(horai.TaskStatusDisabled), func(s *horai.TaskState) { s.NextRunAt = now - 100 })

		got, err = r.ctl.Enable(t.Context(), "task", 0)
		require.NoError(t, err)
		require.Equal(t, horai.TaskStatusActive, got.Status)
		require.Equal(t, now, got.NextRunAt)
	})

	t.Run("disable clears an unclaimed request and keeps a claimed one", func(t *testing.T) {
		t.Parallel()

		r := newRig(t)
		r.add(func(s *horai.TaskState) { s.RunRequestID = "req"; s.RunRequestedAt = now })

		got, err := r.ctl.Disable(t.Context(), "task", 0)
		require.NoError(t, err)
		require.Empty(t, got.RunRequestID)
		require.Zero(t, got.RunRequestedAt)

		r = newRig(t)
		r.add(withStatus(horai.TaskStatusRunning), func(s *horai.TaskState) { s.RunRequestID = "req"; s.RunRequestedAt = now })

		got, err = r.ctl.Disable(t.Context(), "task", 0)
		require.NoError(t, err)
		require.Equal(t, "req", got.RunRequestID)
	})

	t.Run("disabling a disabled task is a configuration write", func(t *testing.T) {
		t.Parallel()

		r := newRig(t)
		before := r.add(withStatus(horai.TaskStatusDisabled))

		got, err := r.ctl.Disable(t.Context(), "task", before.ConfigRevision)
		require.NoError(t, err)
		require.Equal(t, before.ConfigRevision+1, got.ConfigRevision)
	})

	t.Run("skip marks the next run", func(t *testing.T) {
		t.Parallel()

		r := newRig(t)
		r.add()

		got, err := r.ctl.SkipNextRun(t.Context(), "task", 0)
		require.NoError(t, err)
		require.True(t, got.SkipNextRun)
	})

	t.Run("request run stores the request on a paused task", func(t *testing.T) {
		t.Parallel()

		r := newRig(t)
		before := r.add(withStatus(horai.TaskStatusPaused))

		got, err := r.ctl.RequestRun(t.Context(), "task", before.ConfigRevision)
		require.NoError(t, err)
		require.NotEmpty(t, got.RunRequestID)
		require.Equal(t, now, got.RunRequestedAt)
		require.Equal(t, horai.TaskStatusPaused, got.Status)
		require.Equal(t, before.ConfigRevision, got.ConfigRevision)

		other := newRig(t)
		other.add()

		second, err := other.ctl.RequestRun(t.Context(), "task", 0)
		require.NoError(t, err)
		require.NotEqual(t, got.RunRequestID, second.RunRequestID, "request IDs are unique")
	})
}

func TestScheduleOverride(t *testing.T) {
	t.Parallel()

	now := epoch.Unix()

	t.Run("set overrides and resets", func(t *testing.T) {
		t.Parallel()

		r := newRig(t)
		before := r.add(withStatus(horai.TaskStatusPaused), func(s *horai.TaskState) { s.ScheduleRevision = 3 })

		got, err := r.ctl.SetSchedule(t.Context(), "task", "@every 30m", before.ConfigRevision)
		require.NoError(t, err)
		require.Equal(t, "@every 30m", got.Schedule)
		require.Equal(t, "@every 1h", got.DeclaredSchedule)
		require.True(t, got.ScheduleOverridden)
		require.EqualValues(t, 4, got.ScheduleRevision)
		require.Equal(t, epoch.Add(30*time.Minute).Unix(), got.NextRunAt)
		require.Equal(t, horai.TaskStatusPaused, got.Status, "the status is not changed")
		require.Equal(t, before.ConfigRevision+1, got.ConfigRevision)

		reset, err := r.ctl.ResetSchedule(t.Context(), "task", got.ConfigRevision)
		require.NoError(t, err)
		require.Equal(t, "@every 1h", reset.Schedule)
		require.False(t, reset.ScheduleOverridden)
		require.EqualValues(t, 5, reset.ScheduleRevision)
		require.Equal(t, epoch.Add(time.Hour).Unix(), reset.NextRunAt)
		require.Equal(t, got.ConfigRevision+1, reset.ConfigRevision)
	})

	t.Run("a legacy record copies the effective schedule to the declared one", func(t *testing.T) {
		t.Parallel()

		r := newRig(t)
		r.add(func(s *horai.TaskState) { s.DeclaredSchedule = "" })

		got, err := r.ctl.SetSchedule(t.Context(), "task", "@every 2h", 0)
		require.NoError(t, err)
		require.Equal(t, "@every 1h", got.DeclaredSchedule)
	})

	t.Run("the same text is a new decision", func(t *testing.T) {
		t.Parallel()

		r := newRig(t)
		before := r.add()

		got, err := r.ctl.SetSchedule(t.Context(), "task", "@every 1h", 0)
		require.NoError(t, err)
		require.True(t, got.ScheduleOverridden)
		require.Equal(t, before.ScheduleRevision+1, got.ScheduleRevision)
	})

	t.Run("reset of a task that is not overridden changes no schedule field", func(t *testing.T) {
		t.Parallel()

		r := newRig(t)
		before := r.add(func(s *horai.TaskState) { s.ScheduleRevision = 2 })

		got, err := r.ctl.ResetSchedule(t.Context(), "task", 0)
		require.NoError(t, err)
		require.Equal(t, before.Schedule, got.Schedule)
		require.Equal(t, before.NextRunAt, got.NextRunAt)
		require.Equal(t, before.ScheduleRevision, got.ScheduleRevision)
		require.Equal(t, before.ConfigRevision+1, got.ConfigRevision, "it is still an accepted configuration write")
		require.Equal(t, now, got.UpdatedAt)
	})

	t.Run("reset reports a declared schedule that does not parse and writes nothing", func(t *testing.T) {
		t.Parallel()

		for _, declared := range []string{"", "garbage"} {
			r := newRig(t)
			before := r.add(func(s *horai.TaskState) { s.ScheduleOverridden = true; s.DeclaredSchedule = declared })

			_, err := r.ctl.ResetSchedule(t.Context(), "task", 0)
			require.ErrorIs(t, err, control.ErrStoredScheduleInvalid, declared)
			require.NotErrorIs(t, err, schedule.ErrInvalid)
			require.NotErrorIs(t, err, horai.ErrInvalidTransition)
			require.Equal(t, before, r.get())
		}
	})

	t.Run("reset to an exhausted declared schedule completes the task", func(t *testing.T) {
		t.Parallel()

		r := newRig(t)
		before := r.add(func(s *horai.TaskState) { s.ScheduleOverridden = true; s.DeclaredSchedule = noFutureSpec })

		got, err := r.ctl.ResetSchedule(t.Context(), "task", 0)
		require.NoError(t, err)
		require.Equal(t, horai.TaskStatusCompleted, got.Status)
		require.Equal(t, noFutureSpec, got.Schedule)
		require.False(t, got.ScheduleOverridden)
		require.Zero(t, got.NextRunAt)
		require.Equal(t, before.ScheduleRevision+1, got.ScheduleRevision)
		require.Equal(t, r.get(), got)
	})

	t.Run("an invalid schedule writes nothing", func(t *testing.T) {
		t.Parallel()

		r := newRig(t)
		before := r.add()

		for _, spec := range []string{"", "* * *", "CRON_TZ=Nowhere/Land @daily", noFutureSpec} {
			_, err := r.ctl.SetSchedule(t.Context(), "task", spec, 0)
			require.ErrorIs(t, err, schedule.ErrInvalid, spec)
			require.Equal(t, before, r.get(), spec)
		}
	})
}

func TestNew(t *testing.T) {
	t.Parallel()

	_, err := control.New(nil)
	require.ErrorIs(t, err, horai.ErrInvalidArgument)

	var typedNil *horaitest.FaultControlStore

	_, err = control.New(typedNil)
	require.ErrorIs(t, err, horai.ErrInvalidArgument)

	base, err := memory.New()
	require.NoError(t, err)

	ctl, err := control.New(base, control.WithClock(nil), control.WithLogger(nil))
	require.NoError(t, err)

	created, err := base.CreateTask(t.Context(), &horai.TaskState{
		ID: "task", Status: horai.TaskStatusActive, Schedule: "@every 1h",
	})
	require.NoError(t, err)
	require.True(t, created)

	before := time.Now().Unix()
	got, err := ctl.Pause(t.Context(), "task", 0)
	require.NoError(t, err)
	require.GreaterOrEqual(t, got.UpdatedAt, before, "the default clock is the wall clock")
}

func TestStoreErrorsSurfaceUnchanged(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	r.add()

	fault := errors.New("storage down")
	r.fault.BeforeReplaceTaskIf = func(context.Context, *horai.TaskState, horai.TaskFence) error { return fault }

	_, err := r.ctl.Pause(t.Context(), "task", 0)
	require.ErrorIs(t, err, fault)
	require.NotErrorIs(t, err, horai.ErrInvalidTransition)
}

func TestCanceledContextStopsRetries(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	r.add()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	r.fault.BeforeReplaceTaskIf = func(context.Context, *horai.TaskState, horai.TaskFence) error {
		r.bump()
		cancel()

		return nil
	}

	_, err := r.ctl.Pause(ctx, "task", 0)
	require.ErrorIs(t, err, context.Canceled)
}
