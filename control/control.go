// Copyright 2021-2026 ALTESSA SOLUTIONS INC.
// Use of this source code is governed by the MIT license that can be found in
// the LICENSE file.

package control

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/altessa-s/go-atlas-core/types/nilcheck"

	"github.com/altessa-s/go-horai"
	"github.com/altessa-s/go-horai/internal/transition"
	"github.com/altessa-s/go-horai/schedule"
)

// MaxUpdateAttempts bounds the read-modify-write loop of an operation before it gives up with
// [horai.ErrConcurrentUpdate].
const MaxUpdateAttempts = transition.MaxUpdateAttempts

// ErrStoredScheduleInvalid reports that the schedule stored on a task, effective or declared, does not parse. It is a
// fault of the stored data, not of the caller's argument, and does not match [schedule.ErrInvalid]. The operation
// writes nothing.
var ErrStoredScheduleInvalid = errors.New("stored task schedule is invalid")

// Controller applies fenced management operations to stored tasks and reads scheduler instance status.
// It is safe for concurrent use.
type Controller struct {
	store  horai.ControlStore
	clock  horai.Clock
	logger *slog.Logger
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

// New returns a controller over store. A nil store is an error.
func New(store horai.ControlStore, opts ...Option) (*Controller, error) {
	if nilcheck.IsNil(store) {
		return nil, fmt.Errorf("control store: %w", horai.ErrInvalidArgument)
	}

	o := newOptions(opts...)
	if nilcheck.IsNil(o.clock) {
		o.clock = realClock{}
	}

	if o.logger == nil {
		o.logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}

	return &Controller{store: store, clock: o.clock, logger: o.logger}, nil
}

// rule decides whether the task may change and applies the effect to state, which is a private copy of the record.
// A refusal leaves nothing written.
type rule func(state *horai.TaskState, now time.Time) error

// Pause moves an active or running task to paused. A run in flight finishes and keeps the paused status.
// It is refused for a completed, disabled or paused task.
func (c *Controller) Pause(ctx context.Context, id string, expected int64) (*horai.TaskState, error) {
	return c.update(ctx, id, expected, func(state *horai.TaskState, now time.Time) error {
		switch state.Status {
		case horai.TaskStatusCompleted:
			return refuse(horai.ErrTaskCompleted)
		case horai.TaskStatusDisabled:
			return refuse(horai.ErrTaskDisabled)
		case horai.TaskStatusPaused:
			return refuse(horai.ErrTaskPaused)
		default:
			transition.Pause(state, now)

			return nil
		}
	})
}

// Resume moves a paused task to active and computes its next run. It is refused for a completed task and for a task
// that is not paused.
func (c *Controller) Resume(ctx context.Context, id string, expected int64) (*horai.TaskState, error) {
	return c.update(ctx, id, expected, func(state *horai.TaskState, now time.Time) error {
		switch state.Status {
		case horai.TaskStatusCompleted:
			return refuse(horai.ErrTaskCompleted)
		case horai.TaskStatusPaused:
			return activate(state, now)
		default:
			return refuse(horai.ErrTaskNotPaused)
		}
	})
}

// Disable stops scheduled and manual runs and clears an accepted run request that is not yet claimed. Disabling a
// disabled task is accepted; a completed task is refused.
func (c *Controller) Disable(ctx context.Context, id string, expected int64) (*horai.TaskState, error) {
	return c.update(ctx, id, expected, func(state *horai.TaskState, now time.Time) error {
		if state.Status == horai.TaskStatusCompleted {
			return refuse(horai.ErrTaskCompleted)
		}

		transition.Disable(state, now)

		return nil
	})
}

// Enable moves a disabled task to active and computes its next run. It is refused for a completed task and for a task
// that is not disabled.
func (c *Controller) Enable(ctx context.Context, id string, expected int64) (*horai.TaskState, error) {
	return c.update(ctx, id, expected, func(state *horai.TaskState, now time.Time) error {
		switch state.Status {
		case horai.TaskStatusCompleted:
			return refuse(horai.ErrTaskCompleted)
		case horai.TaskStatusDisabled:
			return activate(state, now)
		default:
			return refuse(horai.ErrTaskNotDisabled)
		}
	})
}

// SkipNextRun marks the next scheduled occurrence to be skipped. It is refused for a completed task.
func (c *Controller) SkipNextRun(ctx context.Context, id string, expected int64) (*horai.TaskState, error) {
	return c.update(ctx, id, expected, func(state *horai.TaskState, now time.Time) error {
		if state.Status == horai.TaskStatusCompleted {
			return refuse(horai.ErrTaskCompleted)
		}

		transition.SkipNextRun(state, now)

		return nil
	})
}

// SetSchedule overrides the effective schedule of a periodic task and sets its next run to the next activation after
// now. The status is not changed. A spec that does not parse or has no future activation fails with
// [schedule.ErrInvalid] before the task is read. A completed task fails with [horai.ErrTaskCompleted] and a one-shot
// task with [horai.ErrTaskOneShot].
func (c *Controller) SetSchedule(ctx context.Context, id, spec string, expected int64) (*horai.TaskState, error) {
	parsed, err := schedule.Parse(spec)
	if err != nil {
		return nil, err
	}

	if parsed.Next(c.clock.Now()).IsZero() {
		return nil, noActivation(spec)
	}

	return c.update(ctx, id, expected, func(state *horai.TaskState, now time.Time) error {
		if err := scheduleRule(state); err != nil {
			return err
		}

		next := parsed.Next(now)
		if next.IsZero() {
			return noActivation(spec)
		}

		transition.SetSchedule(state, spec, now, next)

		return nil
	})
}

// ResetSchedule restores the schedule declared in code and recomputes the next run; a declared schedule with no future
// activation completes the task, as for [Controller.Resume]. A declared schedule that does not parse fails with
// [ErrStoredScheduleInvalid]. On a task whose schedule is not overridden it changes no schedule field. A completed task fails with
// [horai.ErrTaskCompleted] and a one-shot task with [horai.ErrTaskOneShot].
func (c *Controller) ResetSchedule(ctx context.Context, id string, expected int64) (*horai.TaskState, error) {
	return c.update(ctx, id, expected, func(state *horai.TaskState, now time.Time) error {
		if err := scheduleRule(state); err != nil {
			return err
		}

		var next time.Time

		if state.ScheduleOverridden {
			parsed, err := schedule.Parse(state.DeclaredSchedule)
			if err != nil {
				return storedInvalid(err)
			}

			next = parsed.Next(now)
		}

		overridden := state.ScheduleOverridden

		transition.ResetSchedule(state, now, next)

		if overridden && next.IsZero() {
			state.Status = horai.TaskStatusCompleted
		}

		return nil
	})
}

// RequestRun stores a manual run request and returns its ID in the snapshot's RunRequestID.
// It leaves ConfigRevision unchanged and accepts requests for paused tasks.
// It refuses completed and disabled tasks, then checks for an unfinished run ([horai.ErrRunInProgress])
// before a waiting request ([horai.ErrRunPending]). Use errors.As to read the waiting request's ID
// from [*horai.RunPendingError]. Both outcomes match [horai.ErrTaskAlreadyDispatched].
func (c *Controller) RequestRun(ctx context.Context, id string, expected int64) (*horai.TaskState, error) {
	requestID := rand.Text()

	return c.update(ctx, id, expected, func(state *horai.TaskState, now time.Time) error {
		switch {
		case state.Status == horai.TaskStatusCompleted:
			return refuse(horai.ErrTaskCompleted)
		case state.Status == horai.TaskStatusDisabled:
			return refuse(horai.ErrTaskDisabled)
		case state.RunStartedAt != 0:
			return refuse(horai.ErrRunInProgress)
		case state.RunRequestID != "":
			return refuse(&horai.RunPendingError{RequestID: state.RunRequestID})
		}

		transition.RequestRun(state, requestID, now)

		return nil
	})
}

// Instances returns every stored scheduler instance record ordered by ID, expired records included. Use
// [horai.InstanceState.Alive] with the reader's clock to filter them; the README describes the recommended reduction to
// one status.
func (c *Controller) Instances(ctx context.Context) ([]*horai.InstanceState, error) {
	var out []*horai.InstanceState

	for state, err := range c.store.Instances(ctx) {
		if err != nil {
			return nil, err
		}

		out = append(out, state)
	}

	slices.SortFunc(out, func(a, b *horai.InstanceState) int { return strings.Compare(a.ID, b.ID) })

	return out, nil
}

// update runs the fenced loop: read, revision check, unmanaged check, rule, fenced write. The rule is evaluated on
// the record version the write then replaces, whether or not expected is zero.
func (c *Controller) update(ctx context.Context, id string, expected int64, apply rule) (*horai.TaskState, error) {
	for range MaxUpdateAttempts {
		state, err := c.store.GetTask(ctx, id)
		if err != nil {
			return nil, err
		}

		if state == nil {
			return nil, horai.ErrTaskNotFound
		}

		stored := max(state.ConfigRevision, 1)
		if expected != 0 && expected != stored {
			return nil, fmt.Errorf("%w: expected %d, stored %d", horai.ErrRevisionConflict, expected, stored)
		}

		if state.Unmanaged {
			return nil, refuse(horai.ErrTaskUnmanaged)
		}

		fence := horai.FenceOf(state)
		state.ConfigRevision = stored

		if err = apply(state, c.clock.Now()); err != nil {
			return nil, err
		}

		replaced, err := c.store.ReplaceTaskIf(ctx, state, fence)
		if err != nil {
			return nil, err
		}

		if replaced {
			state.Revision = fence.Revision + 1

			return state, nil
		}

		if err = ctx.Err(); err != nil {
			return nil, err
		}

		c.logger.DebugContext(ctx, "task update lost a concurrent write", slog.String("task_id", id))
	}

	c.logger.WarnContext(ctx, "task update gave up after concurrent writes", slog.String("task_id", id))

	return nil, horai.ErrConcurrentUpdate
}

// refuse marks reason as a state refusal: the result matches both [horai.ErrInvalidTransition] and reason.
func refuse(reason error) error {
	return fmt.Errorf("%w: %w", horai.ErrInvalidTransition, reason)
}

// scheduleRule is the admission rule shared by the schedule operations.
func scheduleRule(state *horai.TaskState) error {
	switch {
	case state.Status == horai.TaskStatusCompleted:
		return refuse(horai.ErrTaskCompleted)
	case state.OneShot:
		return refuse(horai.ErrTaskOneShot)
	}

	return nil
}

// activate applies the effect shared by Resume and Enable. A periodic task whose stored schedule does not parse is
// reported with [ErrStoredScheduleInvalid] rather than completed.
func activate(state *horai.TaskState, now time.Time) error {
	var next func() time.Time

	if !state.OneShot {
		parsed, err := schedule.Parse(state.Schedule)
		if err != nil {
			return storedInvalid(err)
		}

		next = func() time.Time { return parsed.Next(now) }
	}

	transition.Activate(state, now, next)

	return nil
}

func storedInvalid(cause error) error {
	return fmt.Errorf("%w: %v", ErrStoredScheduleInvalid, cause)
}

func noActivation(spec string) error {
	return errors.Join(schedule.ErrInvalid, fmt.Errorf("schedule %q has no future activation", spec))
}
