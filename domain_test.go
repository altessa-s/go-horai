// Copyright 2021-2026 ALTESSA SOLUTIONS INC.
// Use of this source code is governed by the MIT license that can be found in
// the LICENSE file.

package horai_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/altessa-s/go-horai"
)

func TestDomain(t *testing.T) {
	t.Parallel()

	var absent *horai.TaskState
	require.True(t, absent.NextRun().IsZero())

	for _, status := range []horai.TaskStatus{horai.TaskStatusActive, horai.TaskStatusRunning, horai.TaskStatusPaused, horai.TaskStatusDisabled, horai.TaskStatusCompleted, horai.TaskStatusUnspecified} {
		s := &horai.TaskState{ID: "task", Status: status, NextRunAt: 10, Revision: 3}
		require.NotEmpty(t, status.String())
		require.Equal(t, status, horai.FenceOf(s).Status)

		if status == horai.TaskStatusActive {
			require.Equal(t, time.Unix(10, 0).UTC(), s.NextRun())
		} else {
			require.True(t, s.NextRun().IsZero())
		}

		require.Equal(t, "task", s.QueryRecord()["id"])
	}

	for _, c := range []horai.RunClaim{{}, {StartedAt: 1}, {StartedAt: 1, RunID: "run", LeaseUntil: -1}} {
		require.ErrorIs(t, c.Validate(), horai.ErrInvalidRunClaim)
	}

	require.NoError(t, (horai.RunClaim{StartedAt: 1, RunID: "run"}).Validate())
	require.Equal(t, "task", (&horai.TaskHistory{TaskID: "task"}).QueryRecord()["taskId"])
}

func TestRequestedRunClaimValidation(t *testing.T) {
	t.Parallel()

	claim := horai.RequestedRunClaim{RequestID: "request", OneShot: true, RunAt: 10, StartedAt: 1, RunID: "run"}
	require.NoError(t, claim.Validate())

	for _, mutate := range []func(*horai.RequestedRunClaim){
		func(c *horai.RequestedRunClaim) { c.RequestID = "" },
		func(c *horai.RequestedRunClaim) { c.StartedAt = -1 },
		func(c *horai.RequestedRunClaim) { c.RunID = "" },
		func(c *horai.RequestedRunClaim) { c.LeaseUntil = -1 },
	} {
		invalid := claim
		mutate(&invalid)
		require.ErrorIs(t, invalid.Validate(), horai.ErrInvalidRunClaim)
	}
}

func TestInstanceAliveThroughExpiry(t *testing.T) {
	t.Parallel()

	state := &horai.InstanceState{ExpiresAt: 10}
	require.True(t, state.Alive(time.Unix(9, 0)))
	require.True(t, state.Alive(time.Unix(10, 999_999_999)))
	require.False(t, state.Alive(time.Unix(11, 0)))
}
