// Copyright 2021-2026 ALTESSA SOLUTIONS INC.
// Use of this source code is governed by the MIT license that can be found in
// the LICENSE file.

package control_test

import (
	"context"
	"errors"
	"iter"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/altessa-s/go-horai"
	"github.com/altessa-s/go-horai/control"
	"github.com/altessa-s/go-horai/storage/memory"
)

func TestInstancesAreOrderedByIDAndIncludeExpired(t *testing.T) {
	t.Parallel()

	base, err := memory.New()
	require.NoError(t, err)

	ctl, err := control.New(base)
	require.NoError(t, err)

	empty, err := ctl.Instances(t.Context())
	require.NoError(t, err)
	require.Empty(t, empty)

	for _, state := range []*horai.InstanceState{
		{ID: "b", ExpiresAt: 100, Running: true, AvailableSlots: -1},
		{ID: "a", ExpiresAt: 1, Leader: true},
		{ID: "c", ExpiresAt: 50, Ready: true, ExecutingTasks: 2},
	} {
		require.NoError(t, base.PutInstance(t.Context(), state))
	}

	got, err := ctl.Instances(t.Context())
	require.NoError(t, err)
	require.Len(t, got, 3)
	require.Equal(t, []string{"a", "b", "c"}, []string{got[0].ID, got[1].ID, got[2].ID})
	require.EqualValues(t, -1, got[1].AvailableSlots, "the -1 meaning is passed through unchanged")
	require.EqualValues(t, 2, got[2].ExecutingTasks)
}

type failingInstances struct {
	horai.ControlStore
	err error
}

func (f failingInstances) Instances(context.Context) iter.Seq2[*horai.InstanceState, error] {
	return func(yield func(*horai.InstanceState, error) bool) {
		if !yield(&horai.InstanceState{ID: "x"}, nil) {
			return
		}

		yield(nil, f.err)
	}
}

func TestInstancesReportsIteratorError(t *testing.T) {
	t.Parallel()

	base, err := memory.New()
	require.NoError(t, err)

	fault := errors.New("read failed")
	ctl, err := control.New(failingInstances{ControlStore: base, err: fault})
	require.NoError(t, err)

	got, err := ctl.Instances(t.Context())
	require.ErrorIs(t, err, fault)
	require.Nil(t, got)
}
