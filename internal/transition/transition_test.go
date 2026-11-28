// Copyright 2021-2026 ALTESSA SOLUTIONS INC.
// Use of this source code is governed by the MIT license that can be found in
// the LICENSE file.

package transition_test

import (
	"maps"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/altessa-s/go-horai"
	"github.com/altessa-s/go-horai/internal/transition"
	"github.com/altessa-s/go-horai/task"
)

func TestStatusEffects(t *testing.T) {
	t.Parallel()

	now := time.Unix(100, 0)
	state := &horai.TaskState{
		Status: horai.TaskStatusRunning, ConfigRevision: 1, ScheduleRevision: 5, Revision: 3, RunStartedAt: 99, LastRunID: "run",
	}
	transition.Pause(state, now)
	require.Equal(t, horai.TaskStatusPaused, state.Status)
	require.EqualValues(t, 2, state.ConfigRevision)
	require.EqualValues(t, 99, state.RunStartedAt)
	require.Equal(t, "run", state.LastRunID)

	transition.Disable(state, now)
	require.Equal(t, horai.TaskStatusDisabled, state.Status)
	require.EqualValues(t, 3, state.ConfigRevision)

	transition.SkipNextRun(state, now)
	transition.SkipNextRun(state, now)
	require.True(t, state.SkipNextRun)
	require.EqualValues(t, 5, state.ConfigRevision)
	require.EqualValues(t, 5, state.ScheduleRevision)
	require.EqualValues(t, 3, state.Revision)
	require.Equal(t, now.Unix(), state.UpdatedAt)
}

func TestActivate(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		oneShot  bool
		previous int64
		next     time.Time
		want     int64
		status   horai.TaskStatus
	}{
		{"future one-shot", true, 150, time.Time{}, 150, horai.TaskStatusActive},
		{"past one-shot", true, 90, time.Time{}, 100, horai.TaskStatusActive},
		{"periodic", false, 90, time.Unix(200, 0), 200, horai.TaskStatusActive},
		{"exhausted periodic", false, 90, time.Time{}, 0, horai.TaskStatusCompleted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			state := &horai.TaskState{Status: horai.TaskStatusPaused, OneShot: tc.oneShot, NextRunAt: tc.previous, ScheduleRevision: 8}
			transition.Activate(state, time.Unix(100, 0), func() time.Time {
				require.False(t, tc.oneShot)
				return tc.next
			})
			require.Equal(t, tc.status, state.Status)
			require.Equal(t, tc.want, state.NextRunAt)
			require.EqualValues(t, 2, state.ConfigRevision)
			require.EqualValues(t, 8, state.ScheduleRevision)
		})
	}
}

func TestScheduleDecisions(t *testing.T) {
	t.Parallel()

	now := time.Unix(100, 0)
	state := &horai.TaskState{Status: horai.TaskStatusPaused, Schedule: "@every 1h", ConfigRevision: 1, NextRunAt: 200}
	transition.ResetSchedule(state, now, time.Unix(300, 0))
	require.Equal(t, "@every 1h", state.Schedule)
	require.Empty(t, state.DeclaredSchedule)
	require.EqualValues(t, 200, state.NextRunAt)
	require.Zero(t, state.ScheduleRevision)
	require.EqualValues(t, 2, state.ConfigRevision)

	transition.SetSchedule(state, "@every 1h", now, time.Unix(400, 0))
	require.Equal(t, "@every 1h", state.DeclaredSchedule)
	require.Equal(t, state.DeclaredSchedule, state.Schedule)
	require.True(t, state.ScheduleOverridden)
	require.EqualValues(t, 400, state.NextRunAt)
	require.EqualValues(t, 1, state.ScheduleRevision)
	require.EqualValues(t, 3, state.ConfigRevision)

	transition.SetSchedule(state, "@every 1m", now, time.Unix(160, 0))
	require.Equal(t, "@every 1h", state.DeclaredSchedule)
	require.Equal(t, "@every 1m", state.Schedule)
	require.EqualValues(t, 2, state.ScheduleRevision)

	transition.ResetSchedule(state, now, time.Unix(3700, 0))
	require.Equal(t, state.DeclaredSchedule, state.Schedule)
	require.False(t, state.ScheduleOverridden)
	require.EqualValues(t, 3700, state.NextRunAt)
	require.EqualValues(t, 3, state.ScheduleRevision)
	require.EqualValues(t, 5, state.ConfigRevision)
	require.Equal(t, horai.TaskStatusPaused, state.Status)
}

func TestRequestEffects(t *testing.T) {
	t.Parallel()

	now := time.Unix(200, 0)
	state := &horai.TaskState{ConfigRevision: 3, ScheduleRevision: 4, LastRequestID: "finished"}
	transition.RequestRun(state, "pending", now)
	require.Equal(t, "pending", state.RunRequestID)
	require.Equal(t, now.Unix(), state.RunRequestedAt)
	require.Equal(t, now.Unix(), state.UpdatedAt)
	require.EqualValues(t, 3, state.ConfigRevision)
	require.EqualValues(t, 4, state.ScheduleRevision)

	state.RunStartedAt = 201
	transition.Disable(state, now)
	require.Equal(t, "pending", state.RunRequestID)
	require.Equal(t, now.Unix(), state.RunRequestedAt)

	state.RunStartedAt = 0
	transition.Disable(state, now)
	require.Empty(t, state.RunRequestID)
	require.Zero(t, state.RunRequestedAt)

	transition.RequestRun(state, "discarded", now)
	transition.ClearRequest(state)
	require.Empty(t, state.RunRequestID)
	require.Zero(t, state.RunRequestedAt)
	require.Equal(t, "finished", state.LastRequestID)
	require.EqualValues(t, 5, state.ConfigRevision)
	require.EqualValues(t, 4, state.ScheduleRevision)

	transition.RequestRun(state, "epoch", time.Unix(0, 0))
	require.Equal(t, "epoch", state.RunRequestID)
	require.Zero(t, state.RunRequestedAt)
	require.Zero(t, state.UpdatedAt)
}

func TestRegistrationRevisions(t *testing.T) {
	t.Parallel()

	state := &horai.TaskState{Schedule: "@every 1h", Status: horai.TaskStatusActive}
	transition.RegisterRevisions(state, nil)
	require.EqualValues(t, 1, state.ConfigRevision)
	require.Zero(t, state.ScheduleRevision)

	previous := *state
	previous.ConfigRevision, previous.ScheduleRevision = 4, 5
	previous.Meta = map[string]string{"key": "value"}

	for _, tc := range []struct {
		name   string
		change func(*horai.TaskState)
		config int64
		sched  int64
	}{
		{"execution", func(s *horai.TaskState) { s.NextRunAt, s.LastRunAt, s.Failures, s.UpdatedAt = 20, 10, 1, 10 }, 4, 5},
		{"description", func(s *horai.TaskState) { s.Description = "description" }, 5, 5},
		{"priority", func(s *horai.TaskState) { s.Priority = task.PriorityHigh }, 5, 5},
		{"effective schedule", func(s *horai.TaskState) { s.Schedule = "@every 5m" }, 5, 6},
		{"declared schedule", func(s *horai.TaskState) { s.DeclaredSchedule = "@every 5m" }, 5, 5},
		{"override", func(s *horai.TaskState) { s.ScheduleOverridden = true }, 5, 5},
		{"history", func(s *horai.TaskState) { s.DisableHistory = true }, 5, 5},
		{"unmanaged", func(s *horai.TaskState) { s.Unmanaged = true }, 5, 5},
		{"kind", func(s *horai.TaskState) { s.OneShot = true }, 5, 5},
		{"occurrence", func(s *horai.TaskState) { s.RunAt = 10 }, 5, 5},
		{"meta", func(s *horai.TaskState) { s.Meta["key"] = "changed" }, 5, 5},
		{"status", func(s *horai.TaskState) { s.Status = horai.TaskStatusPaused }, 5, 5},
		{"skip", func(s *horai.TaskState) { s.SkipNextRun = true }, 5, 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			merged := previous
			merged.Meta = maps.Clone(previous.Meta)
			tc.change(&merged)
			transition.RegisterRevisions(&merged, &previous)
			require.Equal(t, tc.config, merged.ConfigRevision)
			require.Equal(t, tc.sched, merged.ScheduleRevision)
		})
	}
}
