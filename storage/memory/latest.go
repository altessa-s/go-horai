// Copyright 2021-2026 ALTESSA SOLUTIONS INC.
// Use of this source code is governed by the MIT license that can be found in
// the LICENSE file.

package memory

import (
	"context"
	"fmt"

	"github.com/altessa-s/go-horai"
)

var _ horai.LatestHistoryReader = (*Store)(nil)

// LatestHistory returns an independent copy of the latest entry for each
// requested task with history, ordered by StartedAt and then ID for selection.
func (m *Store) LatestHistory(_ context.Context, taskIDs []string) (map[string]*horai.TaskHistory, error) {
	if int64(len(taskIDs)) > horai.MaxStorePageLimit {
		return nil, fmt.Errorf("%w: at most %d task IDs", horai.ErrInvalidArgument, horai.MaxStorePageLimit)
	}

	m.mu.RLock()
	defer m.mu.RUnlock()

	latest := make(map[string]*horai.TaskHistory)

	for _, id := range taskIDs {
		history := m.history[id]
		if len(history) == 0 || latest[id] != nil {
			continue
		}

		newest := history[0]
		for _, entry := range history[1:] {
			if entry.StartedAt > newest.StartedAt || (entry.StartedAt == newest.StartedAt && entry.ID > newest.ID) {
				newest = entry
			}
		}

		clone := *newest
		latest[id] = &clone
	}

	return latest, nil
}
