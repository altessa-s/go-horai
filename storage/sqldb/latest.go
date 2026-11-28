// Copyright 2021-2026 ALTESSA SOLUTIONS INC.
// Use of this source code is governed by the MIT license that can be found in
// the LICENSE file.

package sqldb

import (
	"context"
	"fmt"
	"strings"

	"github.com/altessa-s/go-horai"
)

var _ horai.LatestHistoryReader = (*Store)(nil)

// LatestHistory selects the latest entry for each requested task with history
// in one query, breaking ties on StartedAt by the greatest ID.
func (s *Store) LatestHistory(ctx context.Context, taskIDs []string) (map[string]*horai.TaskHistory, error) {
	if int64(len(taskIDs)) > horai.MaxStorePageLimit {
		return nil, fmt.Errorf("%w: at most %d task IDs", horai.ErrInvalidArgument, horai.MaxStorePageLimit)
	}

	latest := make(map[string]*horai.TaskHistory)
	if len(taskIDs) == 0 {
		return latest, nil
	}

	args := make([]any, len(taskIDs))
	for i, id := range taskIDs {
		args[i] = id
	}

	where := s.dialect.Bind(" WHERE task_id IN (?"+strings.Repeat(", ?", len(taskIDs)-1)+")", 1)

	const order = "started_at DESC, id DESC"

	var statement string
	if s.dialect.name == Postgres {
		statement = "SELECT DISTINCT ON (task_id) " + historyColumns + " FROM " + s.historyTable +
			where + " ORDER BY task_id, " + order
	} else {
		// Rank using the history index columns and fetch full rows by primary key.
		statement = "SELECT " + historyColumns + " FROM " + s.historyTable + " AS h JOIN (" +
			"SELECT id AS history_id, ROW_NUMBER() OVER (PARTITION BY task_id ORDER BY " + order + ") AS row_num" +
			" FROM " + s.historyTable + where + ") AS ranked ON h.id = ranked.history_id WHERE ranked.row_num = 1"
	}

	for entry, err := range queryIter(ctx, s.db, statement, args, scanHistory) {
		if err != nil {
			return nil, err
		}

		latest[entry.TaskID] = entry
	}

	return latest, nil
}
