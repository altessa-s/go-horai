// Copyright 2021-2026 ALTESSA SOLUTIONS INC.
// Use of this source code is governed by the MIT license that can be found in
// the LICENSE file.

package transition

import (
	"maps"
	"time"

	"github.com/altessa-s/go-horai"
)

// MaxUpdateAttempts bounds a fenced task update's read-modify-write loop.
const MaxUpdateAttempts = 10

// Pause pauses scheduled dispatch without disturbing an unfinished run.
func Pause(state *horai.TaskState, now time.Time) {
	state.Status = horai.TaskStatusPaused
	configured(state, now)
}

// Activate enables scheduled dispatch and computes its next occurrence. For
// periodic tasks next computes the next activation after now, with a zero time
// indicating an exhausted schedule. One-shot tasks keep or clamp NextRunAt.
func Activate(state *horai.TaskState, now time.Time, next func() time.Time) {
	state.Status = horai.TaskStatusActive
	if state.OneShot {
		state.NextRunAt = max(state.NextRunAt, now.Unix())
	} else {
		activation := next()
		state.NextRunAt = unixOrZero(activation)

		if activation.IsZero() {
			state.Status = horai.TaskStatusCompleted
		}
	}

	configured(state, now)
}

// Disable stops new dispatches and discards any request that has not been claimed.
func Disable(state *horai.TaskState, now time.Time) {
	state.Status = horai.TaskStatusDisabled
	if state.RunStartedAt == 0 {
		ClearRequest(state)
	}

	configured(state, now)
}

// SkipNextRun marks the next scheduled occurrence to be skipped.
func SkipNextRun(state *horai.TaskState, now time.Time) {
	state.SkipNextRun = true
	configured(state, now)
}

// SetSchedule applies an override with a precomputed next activation.
func SetSchedule(state *horai.TaskState, schedule string, now, next time.Time) {
	if state.DeclaredSchedule == "" {
		state.DeclaredSchedule = state.Schedule
	}

	state.Schedule = schedule
	state.ScheduleOverridden = true
	state.NextRunAt = unixOrZero(next)
	state.ScheduleRevision++
	configured(state, now)
}

// ResetSchedule restores the declared schedule when an override is present.
// next is the precomputed next activation of the declared schedule.
func ResetSchedule(state *horai.TaskState, now, next time.Time) {
	if state.ScheduleOverridden {
		state.Schedule = state.DeclaredSchedule
		state.ScheduleOverridden = false
		state.NextRunAt = unixOrZero(next)
		state.ScheduleRevision++
	}

	configured(state, now)
}

// RequestRun records an acceptance with a nonempty id without changing configuration.
// The timestamp is informational and can be zero at the Unix epoch.
func RequestRun(state *horai.TaskState, id string, now time.Time) {
	state.RunRequestID = id
	state.RunRequestedAt = now.Unix()
	state.UpdatedAt = now.Unix()
}

// ClearRequest clears a pending request without recording a finish.
func ClearRequest(state *horai.TaskState) {
	state.RunRequestID = ""
	state.RunRequestedAt = 0
}

// RegisterRevisions sets the revisions on a merged registration. previous is
// nil for a new task. The merge supplies the effective schedule and status.
func RegisterRevisions(state, previous *horai.TaskState) {
	if previous == nil {
		state.ConfigRevision = 1
		state.ScheduleRevision = 0

		return
	}

	state.ConfigRevision = max(previous.ConfigRevision, 1)
	state.ScheduleRevision = previous.ScheduleRevision

	if state.Schedule != previous.Schedule {
		state.ScheduleRevision++
	}

	if configChanged(state, previous) {
		state.ConfigRevision++
	}
}

func configured(state *horai.TaskState, now time.Time) {
	state.ConfigRevision = max(state.ConfigRevision, 1) + 1
	state.UpdatedAt = now.Unix()
}

func unixOrZero(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}

	return t.Unix()
}

func configChanged(a, b *horai.TaskState) bool {
	return a.Description != b.Description ||
		a.Priority != b.Priority ||
		a.Schedule != b.Schedule ||
		a.DeclaredSchedule != b.DeclaredSchedule ||
		a.ScheduleOverridden != b.ScheduleOverridden ||
		a.DisableHistory != b.DisableHistory ||
		a.Unmanaged != b.Unmanaged ||
		a.OneShot != b.OneShot ||
		a.RunAt != b.RunAt ||
		!maps.Equal(a.Meta, b.Meta) ||
		a.Status != b.Status ||
		a.SkipNextRun != b.SkipNextRun
}
