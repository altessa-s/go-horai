// Copyright 2021-2026 ALTESSA SOLUTIONS INC.
// Use of this source code is governed by the MIT license that can be found in
// the LICENSE file.

package horaitest_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/altessa-s/go-horai"
	"github.com/altessa-s/go-horai/horaitest"
	"github.com/altessa-s/go-horai/storage/memory"
)

func TestFaultControlStoreClaims(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	base, err := memory.New()
	require.NoError(t, err)

	st := &horaitest.FaultControlStore{ControlTestStore: base}
	state := &horai.TaskState{ID: "task", Status: horai.TaskStatusActive, NextRunAt: 10}
	created, err := st.CreateTask(ctx, state)
	require.NoError(t, err)
	require.True(t, created)

	fault := errors.New("injected")
	scheduled := horai.RunClaim{NextRunAt: 10, StartedAt: 11, RunID: "scheduled"}
	st.BeforeClaimRun = func(_ context.Context, id string, claim horai.RunClaim) error {
		require.Equal(t, state.ID, id)
		require.Equal(t, scheduled, claim)

		return fault
	}
	st.AfterClaimRun = func(context.Context, string, horai.RunClaim, bool, error) {
		t.Fatal("after-hook called for a blocked claim")
	}
	won, err := st.ClaimRun(ctx, state.ID, scheduled)
	require.ErrorIs(t, err, fault)
	require.False(t, won)

	stored, err := st.GetTask(ctx, state.ID)
	require.NoError(t, err)
	require.Zero(t, stored.RunStartedAt)

	fence := horai.FenceOf(stored)
	stored.RunRequestID, stored.RunRequestedAt = "request", 10
	replaced, err := st.ReplaceTaskIf(ctx, stored, fence)
	require.NoError(t, err)
	require.True(t, replaced)

	st.BeforeClaimRun = nil
	called := false
	st.AfterClaimRun = func(_ context.Context, id string, claim horai.RunClaim, won bool, err error) {
		require.Equal(t, state.ID, id)
		require.Equal(t, scheduled, claim)
		require.NoError(t, err)
		require.False(t, won)

		called = true
	}
	won, err = st.ClaimRun(ctx, state.ID, scheduled)
	require.NoError(t, err)
	require.False(t, won)
	require.True(t, called)

	checkFaultRequestedClaim(t, st, state.ID, fault)
}

func checkFaultRequestedClaim(t *testing.T, st *horaitest.FaultControlStore, id string, fault error) {
	t.Helper()

	ctx := t.Context()
	manual := horai.RequestedRunClaim{RequestID: "request", StartedAt: 12, RunID: "manual"}
	st.BeforeClaimRequestedRun = func(context.Context, string, horai.RequestedRunClaim) error { return fault }

	won, err := st.ClaimRequestedRun(ctx, id, manual)
	require.ErrorIs(t, err, fault)
	require.False(t, won)

	st.BeforeClaimRequestedRun = nil
	called := false
	st.AfterClaimRequestedRun = func(ctx context.Context, id string, claim horai.RequestedRunClaim, won bool, err error) {
		require.NoError(t, err)
		require.True(t, won)

		state, err := st.GetTask(ctx, id)
		require.NoError(t, err)
		require.Equal(t, claim.RunID, state.LastRunID)

		called = true
	}
	won, err = st.ClaimRequestedRun(ctx, id, manual)
	require.NoError(t, err)
	require.True(t, won)
	require.True(t, called)
}

func TestFaultControlStoreWrites(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	base, err := memory.New()
	require.NoError(t, err)

	st := &horaitest.FaultControlStore{ControlTestStore: base}
	fault := errors.New("injected")
	history := &horai.TaskHistory{ID: "entry", TaskID: "task"}
	instance := &horai.InstanceState{ID: "instance"}
	state := &horai.TaskState{ID: history.TaskID}
	created, err := st.CreateTask(ctx, state)
	require.NoError(t, err)
	require.True(t, created)

	state, err = st.GetTask(ctx, state.ID)
	require.NoError(t, err)

	fence := horai.FenceOf(state)
	state.Description = "changed"

	st.BeforeAddHistory = func(context.Context, *horai.TaskHistory) error { return fault }
	st.BeforePutInstance = func(context.Context, *horai.InstanceState) error { return fault }
	st.BeforeReplaceTaskIf = func(context.Context, *horai.TaskState, horai.TaskFence) error { return fault }
	require.ErrorIs(t, st.AddHistory(ctx, history), fault)
	require.ErrorIs(t, st.PutInstance(ctx, instance), fault)
	replaced, err := st.ReplaceTaskIf(ctx, state, fence)
	require.ErrorIs(t, err, fault)
	require.False(t, replaced)

	st.BeforeAddHistory, st.BeforePutInstance, st.BeforeReplaceTaskIf = nil, nil, nil
	checkFaultWriteHooks(t, st, history, instance, state, fence)
}

func checkFaultWriteHooks(t *testing.T, st *horaitest.FaultControlStore, history *horai.TaskHistory,
	instance *horai.InstanceState, state *horai.TaskState, fence horai.TaskFence,
) {
	t.Helper()

	var observed []string

	st.AfterAddHistory = func(_ context.Context, h *horai.TaskHistory, err error) {
		require.NoError(t, err)

		observed = append(observed, h.ID)
	}
	st.AfterPutInstance = func(_ context.Context, s *horai.InstanceState, err error) {
		require.NoError(t, err)

		observed = append(observed, s.ID)
	}
	st.AfterReplaceTaskIf = func(_ context.Context, s *horai.TaskState, f horai.TaskFence, replaced bool, err error) {
		require.NoError(t, err)
		require.True(t, replaced)
		require.Equal(t, fence, f)

		observed = append(observed, s.Description)
	}

	ctx := t.Context()
	require.NoError(t, st.AddHistory(ctx, history))
	require.NoError(t, st.PutInstance(ctx, instance))
	replaced, err := st.ReplaceTaskIf(ctx, state, fence)
	require.NoError(t, err)
	require.True(t, replaced)
	require.Equal(t, []string{history.ID, instance.ID, state.Description}, observed)
}
