// Copyright 2021-2026 ALTESSA SOLUTIONS INC.
// Use of this source code is governed by the MIT license that can be found in
// the LICENSE file.

//nolint:goconst,mnd // Contract fixtures keep their inputs and expected values explicit.
package storagetest

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/altessa-s/go-horai"
	"github.com/altessa-s/go-horai/task"
)

// LatestHistory checks that a batch read matches the first ListHistory entry
// for each requested task and enforces the task ID limit.
func LatestHistory(t *testing.T, store ControlTestStore) {
	t.Helper()

	reader, ok := store.(horai.LatestHistoryReader)
	require.True(t, ok, "store must implement LatestHistoryReader")

	ctx := t.Context()
	newest := &horai.TaskHistory{
		ID: "h3", TaskID: "many", RunID: "run", StartedAt: 20, EndedAt: 21,
		DurationMs: 1000, Error: "run failed", Trigger: task.RunTriggerManual, RequestID: "request",
	}
	single := &horai.TaskHistory{ID: "h1", TaskID: "one", StartedAt: 5, EndedAt: 6, Success: true}

	for _, entry := range []*horai.TaskHistory{
		newest,
		single,
		{ID: "h2", TaskID: "many", StartedAt: 20, EndedAt: 21},
		{ID: "h4", TaskID: "many", StartedAt: 10, EndedAt: 11},
		{ID: "h5", TaskID: "unrequested", StartedAt: 30, EndedAt: 31},
	} {
		require.NoError(t, store.AddHistory(ctx, entry))
	}

	ids := []string{"one", "missing", "many", "many"}
	want := map[string]*horai.TaskHistory{"one": single, "many": newest}
	got, err := reader.LatestHistory(ctx, ids)
	require.NoError(t, err)
	require.Equal(t, want, got)

	for _, id := range ids[:3] {
		page, listErr := store.ListHistory(ctx, id, horai.HistoryPage{Limit: 1}, nil)
		require.NoError(t, listErr)

		if len(page) == 0 {
			require.NotContains(t, got, id)
			continue
		}

		require.Equal(t, page[0], got[id])
	}

	got["many"].Error = "modified"

	got, err = reader.LatestHistory(ctx, nil)
	require.NoError(t, err)
	require.Empty(t, got)

	ids = make([]string, horai.MaxStorePageLimit+1)
	ids[0], ids[1] = "one", "many"
	got, err = reader.LatestHistory(ctx, ids[:horai.MaxStorePageLimit])
	require.NoError(t, err)
	require.Equal(t, want, got)

	_, err = reader.LatestHistory(ctx, ids)
	require.ErrorIs(t, err, horai.ErrInvalidArgument)
}
