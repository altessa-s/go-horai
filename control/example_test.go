// Copyright 2021-2026 ALTESSA SOLUTIONS INC.
// Use of this source code is governed by the MIT license that can be found in
// the LICENSE file.

package control_test

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/altessa-s/go-horai"
	"github.com/altessa-s/go-horai/control"
	"github.com/altessa-s/go-horai/storage/memory"
)

// reduce is the recommended reduction of instance records to one status. It is deterministic and total.
func reduce(instances []*horai.InstanceState, now time.Time) horai.InstanceState {
	var live []*horai.InstanceState

	for _, state := range instances {
		if state.Alive(now) {
			live = append(live, state)
		}
	}

	if len(live) == 0 {
		return horai.InstanceState{} // not running: every flag false, no executing tasks, both slot values 0
	}

	var executing int32

	for _, state := range live {
		executing += state.ExecutingTasks
	}

	if leaders := slices.DeleteFunc(slices.Clone(live), func(s *horai.InstanceState) bool { return !s.Leader }); len(leaders) > 0 {
		live = leaders
	}

	best := slices.MinFunc(live, func(a, b *horai.InstanceState) int {
		return cmp.Or(cmp.Compare(b.HeartbeatAt, a.HeartbeatAt), strings.Compare(a.ID, b.ID))
	})

	status := *best
	status.ExecutingTasks = executing

	return status
}

func Example_instanceStatus() {
	store, _ := memory.New()
	ctl, _ := control.New(store)
	ctx := context.Background()
	now := time.Unix(1000, 0)

	for _, state := range []*horai.InstanceState{
		{ID: "worker-a", HeartbeatAt: 998, ExpiresAt: 1013, Running: true, Ready: true, Leader: true, ExecutingTasks: 1, AvailableSlots: 3},
		{ID: "worker-b", HeartbeatAt: 999, ExpiresAt: 1014, Running: true, Ready: true, Leader: true, ExecutingTasks: 2, AvailableSlots: -1},
		{ID: "worker-c", HeartbeatAt: 400, ExpiresAt: 415, Running: true, Ready: true, Leader: true, ExecutingTasks: 9},
	} {
		_ = store.PutInstance(ctx, state)
	}

	instances, _ := ctl.Instances(ctx)
	status := reduce(instances, now)

	fmt.Println(status.ID, status.Leader, status.ExecutingTasks, status.AvailableSlots)

	// Output: worker-b true 3 -1
}
