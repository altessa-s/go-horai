// Copyright 2021-2026 ALTESSA SOLUTIONS INC.
// Use of this source code is governed by the MIT license that can be found in
// the LICENSE file.

package task_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/altessa-s/go-horai/task"
)

func TestRunFromContext(t *testing.T) {
	t.Parallel()

	absent, ok := task.RunFromContext(t.Context())
	require.False(t, ok)
	require.Empty(t, absent)

	run := task.Run{ID: "attempt", Trigger: task.RunTriggerManual, RequestID: "request"}

	ctx, cancel := context.WithCancel(task.ContextWithRun(t.Context(), run))
	defer cancel()

	got, ok := task.RunFromContext(ctx)
	require.True(t, ok)
	require.Equal(t, run, got)

	got.ID = "changed"
	again, ok := task.RunFromContext(ctx)
	require.True(t, ok)
	require.Equal(t, run, again)
}

func TestRunTriggerString(t *testing.T) {
	t.Parallel()

	require.Equal(t, "unspecified", task.RunTriggerUnspecified.String())
	require.Equal(t, "schedule", task.RunTriggerSchedule.String())
	require.Equal(t, "manual", task.RunTriggerManual.String())
	require.Equal(t, "unspecified", task.RunTrigger(10).String())
}
