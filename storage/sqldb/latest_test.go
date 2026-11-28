// Copyright 2021-2026 ALTESSA SOLUTIONS INC.
// Use of this source code is governed by the MIT license that can be found in
// the LICENSE file.

package sqldb_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/altessa-s/go-horai"
	"github.com/altessa-s/go-horai/internal/testhelpers"
	"github.com/altessa-s/go-horai/storage/sqldb"
)

func TestLatestHistorySingleStatement(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		dialect sqldb.Dialect
		filter  string
	}{
		{sqldb.Postgres, "WHERE task_id IN ($1, $2, $3)"},
		{sqldb.MySQL, "WHERE task_id IN (?, ?, ?)"},
	} {
		t.Run(string(tc.dialect), func(t *testing.T) {
			t.Parallel()

			db, fake := testhelpers.NewFakeSQL(t, nil)
			store, err := sqldb.New(db, tc.dialect)
			require.NoError(t, err)

			ctx := t.Context()
			got, err := store.LatestHistory(ctx, nil)
			require.NoError(t, err)
			require.Empty(t, got)

			_, err = store.LatestHistory(ctx, make([]string, horai.MaxStorePageLimit+1))
			require.ErrorIs(t, err, horai.ErrInvalidArgument)
			require.Empty(t, fake.Calls())

			got, err = store.LatestHistory(ctx, []string{"task-a", "task-b", "task-c"})
			require.NoError(t, err)
			require.Empty(t, got)

			calls := fake.Calls()
			require.Len(t, calls, 1)
			require.Contains(t, calls[0].Query, tc.filter)
			require.Equal(t, []any{"task-a", "task-b", "task-c"}, calls[0].Args)
		})
	}
}
