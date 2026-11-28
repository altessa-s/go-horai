// Copyright 2021-2026 ALTESSA SOLUTIONS INC.
// Use of this source code is governed by the MIT license that can be found in
// the LICENSE file.

//nolint:goconst,lll,mnd // Contract fixtures keep their inputs and expected values explicit.
package storagetest

import (
	"fmt"
	"iter"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/altessa-s/go-horai"
	"github.com/altessa-s/go-horai/task"
)

var controlContracts = []struct {
	name  string
	check func(*testing.T, ControlTestStore)
}{
	{"ControlFields", controlFields},
	{"ConfigRevision", configRevision},
	{"RequestedRuns", requestedRuns},
	{"RequestedClaimFences", requestedClaimFences},
	{"InvalidRequestedClaim", invalidRequestedClaim},
	{"ConcurrentRequestedClaim", concurrentRequestedClaim},
	{"RequestedOneShot", requestedOneShot},
	{"FinishScheduleDecision", finishScheduleDecision},
	{"RequestAcceptance", requestAcceptance},
	{"ControlHistory", controlHistory},
	{"InstanceRecords", instanceRecords},
	{"ConcurrentInstanceClaim", concurrentInstanceClaim},
}

func controlTask(id string) *horai.TaskState {
	return &horai.TaskState{
		ID: id, Status: horai.TaskStatusActive, Schedule: "@every 1h", NextRunAt: 100,
		ConfigRevision: 3, ScheduleRevision: 4, DeclaredSchedule: "@every 5m", ScheduleOverridden: true,
		LastError: "previous failure", RunRequestID: "request", RunRequestedAt: 90, LastRequestID: "previous",
	}
}

func createControlTask(t *testing.T, store ControlTestStore, state *horai.TaskState) *horai.TaskState {
	t.Helper()

	created, err := store.CreateTask(t.Context(), state)
	require.NoError(t, err)
	require.True(t, created)

	return readControlTask(t, store, state.ID)
}

func readControlTask(t *testing.T, store ControlTestStore, id string) *horai.TaskState {
	t.Helper()

	state, err := store.GetTask(t.Context(), id)
	require.NoError(t, err)
	require.NotNil(t, state)

	return state
}

func replaceControlTask(t *testing.T, store ControlTestStore, state *horai.TaskState, fence horai.TaskFence) bool {
	t.Helper()

	matched, err := store.ReplaceTaskIf(t.Context(), state, fence)
	require.NoError(t, err)

	return matched
}

func collectRecords[T any](t *testing.T, seq iter.Seq2[*T, error]) []*T {
	t.Helper()

	var records []*T

	for record, err := range seq {
		require.NoError(t, err)

		records = append(records, record)
	}

	return records
}

func controlFields(t *testing.T, store ControlTestStore) {
	state := controlTask("control-fields")
	state.RunStartedAt = 95
	state.LastRunID = "unfinished"
	createControlTask(t, store, state)

	want := *state
	want.Revision = 1
	checkControlReads(t, store, &want)

	fence := horai.FenceOf(&want)
	want.ConfigRevision++
	want.ScheduleRevision++
	want.DeclaredSchedule = "@daily"
	want.ScheduleOverridden = false
	want.LastError = "new failure"
	want.RunRequestID = "new-request"
	want.RunRequestedAt++
	want.LastRequestID = "finished"
	require.True(t, replaceControlTask(t, store, &want, fence))
	want.Revision++

	checkControlReads(t, store, &want)
}

func checkControlReads(t *testing.T, store ControlTestStore, want *horai.TaskState) {
	t.Helper()

	ctx := t.Context()
	listed, err := store.ListTasks(ctx, horai.TaskPage{Limit: 10}, nil)
	require.NoError(t, err)
	require.Equal(t, []*horai.TaskState{want}, listed)
	require.Equal(t, want, readControlTask(t, store, want.ID))
	require.Equal(t, []*horai.TaskState{want}, collectRecords(t, store.Tasks(ctx)))
	require.Equal(t, []*horai.TaskState{want}, collectRecords(t, store.DueTasks(ctx, want.NextRunAt)))
	require.Equal(t, []*horai.TaskState{want}, collectRecords(t, store.UnfinishedRuns(ctx)))
}

func configRevision(t *testing.T, store ControlTestStore) {
	for _, rev := range []int64{0, -1} {
		state := controlTask(fmt.Sprintf("config-%d", rev))
		state.ConfigRevision = rev
		stored := createControlTask(t, store, state)
		require.EqualValues(t, 1, stored.ConfigRevision)
		require.Equal(t, rev, state.ConfigRevision)

		fence := horai.FenceOf(stored)
		stored.ConfigRevision = rev
		require.True(t, replaceControlTask(t, store, stored, fence))
		require.EqualValues(t, 1, readControlTask(t, store, state.ID).ConfigRevision)
	}
}

func requestedRuns(t *testing.T, store ControlTestStore) {
	statuses := []horai.TaskStatus{horai.TaskStatusDisabled, horai.TaskStatusCompleted, horai.TaskStatusPaused, horai.TaskStatusActive}
	want := make([]*horai.TaskState, len(statuses))

	for i := len(statuses) - 1; i >= 0; i-- {
		state := controlTask(fmt.Sprintf("request-%d", i))
		state.Status = statuses[i]
		state.NextRunAt = 1000
		want[i] = createControlTask(t, store, state)
	}

	inFlight := controlTask("request-in-flight")
	inFlight.RunStartedAt = 91
	createControlTask(t, store, inFlight)

	withoutRequest := controlTask("no-request")
	withoutRequest.RunRequestID, withoutRequest.RunRequestedAt = "", 0
	createControlTask(t, store, withoutRequest)

	require.Equal(t, want, collectRecords(t, store.RequestedRuns(t.Context())))
}

func controlClaim() horai.RequestedRunClaim {
	return horai.RequestedRunClaim{RequestID: "request", StartedAt: 120, RunID: "manual-run", LeaseUntil: 140}
}

func requestedClaimFences(t *testing.T, store ControlTestStore) {
	for _, tc := range []struct {
		id     string
		change func(*horai.TaskState)
	}{
		{"stale-request", func(s *horai.TaskState) { s.RunRequestID = "other" }},
		{"no-request", func(s *horai.TaskState) { s.RunRequestID, s.RunRequestedAt = "", 0 }},
		{"unfinished", func(s *horai.TaskState) { s.RunStartedAt = 90 }},
		{"disabled", func(s *horai.TaskState) { s.Status = horai.TaskStatusDisabled }},
		{"completed", func(s *horai.TaskState) { s.Status = horai.TaskStatusCompleted }},
		{"kind", func(s *horai.TaskState) { s.OneShot = true }},
	} {
		state := controlTask(tc.id)
		tc.change(state)
		checkRequestedClaimRefused(t, store, state, controlClaim())
	}

	state := controlTask("occurrence")
	state.OneShot, state.RunAt = true, 200
	claim := controlClaim()
	claim.OneShot, claim.RunAt = true, 100

	checkRequestedClaimRefused(t, store, state, claim)
}

func checkRequestedClaimRefused(t *testing.T, store ControlTestStore, state *horai.TaskState, claim horai.RequestedRunClaim) {
	t.Helper()

	want := createControlTask(t, store, state)
	won, err := store.ClaimRequestedRun(t.Context(), state.ID, claim)
	require.NoError(t, err)
	require.False(t, won)
	require.Equal(t, want, readControlTask(t, store, state.ID))
}

func invalidRequestedClaim(t *testing.T, store ControlTestStore) {
	want := createControlTask(t, store, controlTask("invalid-claim"))

	for _, change := range []func(*horai.RequestedRunClaim){
		func(c *horai.RequestedRunClaim) { c.RequestID = "" },
		func(c *horai.RequestedRunClaim) { c.StartedAt = 0 },
		func(c *horai.RequestedRunClaim) { c.RunID = "" },
		func(c *horai.RequestedRunClaim) { c.LeaseUntil = -1 },
	} {
		claim := controlClaim()
		change(&claim)

		won, err := store.ClaimRequestedRun(t.Context(), want.ID, claim)
		require.ErrorIs(t, err, horai.ErrInvalidRunClaim)
		require.False(t, won)
		require.Equal(t, want, readControlTask(t, store, want.ID))
	}
}

const controlRacers = 16

type controlRaceResult struct {
	won bool
	err error
}

func checkSingleWinner(t *testing.T, attempt func(int) (bool, error)) {
	t.Helper()

	var wg sync.WaitGroup

	start := make(chan struct{})
	results := make(chan controlRaceResult, controlRacers)

	for i := range controlRacers {
		wg.Go(func() {
			<-start

			won, err := attempt(i)
			results <- controlRaceResult{won: won, err: err}
		})
	}

	close(start)
	wg.Wait()
	close(results)

	winners := 0

	for result := range results {
		require.NoError(t, result.err)

		if result.won {
			winners++
		}
	}

	require.Equal(t, 1, winners)
}

func concurrentRequestedClaim(t *testing.T, store ControlTestStore) {
	for _, status := range []horai.TaskStatus{horai.TaskStatusActive, horai.TaskStatusPaused} {
		t.Run(status.String(), func(t *testing.T) {
			state := controlTask(status.String())
			state.Status = status
			state.NextRunAt = 1000
			before := createControlTask(t, store, state)

			ctx := t.Context()
			claim := controlClaim()

			checkSingleWinner(t, func(i int) (bool, error) {
				c := claim
				c.RunID = fmt.Sprintf("manual-run-%d", i)

				return store.ClaimRequestedRun(ctx, state.ID, c)
			})

			checkRequestedRunLifecycle(t, store, before, claim)
		})
	}
}

func checkRequestedRunLifecycle(t *testing.T, store ControlTestStore, before *horai.TaskState, claim horai.RequestedRunClaim) {
	t.Helper()

	ctx := t.Context()
	claimed := readControlTask(t, store, before.ID)
	require.NotEmpty(t, claimed.LastRunID)

	want := *before
	if want.Status == horai.TaskStatusActive {
		want.Status = horai.TaskStatusRunning
	}

	want.Revision++
	want.RunStartedAt, want.UpdatedAt = claim.StartedAt, claim.StartedAt
	want.LastRunID, want.RunLeaseID, want.RunLeaseUntil = claimed.LastRunID, claimed.LastRunID, claim.LeaseUntil
	require.Equal(t, &want, claimed)

	renewed, err := store.RenewRun(ctx, before.ID, claimed.LastRunID, 150)
	require.NoError(t, err)
	require.True(t, renewed)

	want.Revision++
	want.RunLeaseUntil = 150
	require.Equal(t, &want, readControlTask(t, store, before.ID))

	result := horai.RunResult{
		StartedAt: claim.StartedAt, EndedAt: 130, NextRunAt: 160,
		Schedule: before.Schedule, ScheduleRevision: before.ScheduleRevision, Error: "manual failure",
	}
	requireFinishControlRun(t, store, before.ID, claimed.LastRunID, result)

	want.Revision++
	want.RunStartedAt, want.RunLeaseUntil, want.RunLeaseID = 0, 0, ""
	want.RunRequestID, want.RunRequestedAt, want.LastRequestID = "", 0, before.RunRequestID
	want.Status = before.Status
	want.LastError, want.Failures = result.Error, 1
	want.NextRunAt, want.UpdatedAt, want.LastRunAt = result.NextRunAt, result.EndedAt, result.StartedAt
	require.Equal(t, &want, readControlTask(t, store, before.ID))
}

func requireFinishControlRun(t *testing.T, store ControlTestStore, id, runID string, result horai.RunResult) {
	t.Helper()

	finished, err := store.FinishRun(t.Context(), id, runID, result)
	require.NoError(t, err)
	require.True(t, finished)
}

func requestedOneShot(t *testing.T, store ControlTestStore) {
	state := controlTask("one-shot")
	state.OneShot, state.RunAt, state.Schedule = true, 200, ""
	state.NextRunAt = state.RunAt
	before := createControlTask(t, store, state)

	claim := controlClaim()
	claim.OneShot, claim.RunAt = true, state.RunAt
	won, err := store.ClaimRequestedRun(t.Context(), state.ID, claim)
	require.NoError(t, err)
	require.True(t, won)

	requireFinishControlRun(t, store, state.ID, claim.RunID, horai.RunResult{
		StartedAt: claim.StartedAt, EndedAt: 130, RunAt: claim.RunAt, Success: true,
	})
	finished := readControlTask(t, store, state.ID)
	require.Equal(t, horai.TaskStatusCompleted, finished.Status)
	require.Zero(t, finished.NextRunAt)
	require.Equal(t, before.RunRequestID, finished.LastRequestID)
	require.Empty(t, finished.RunRequestID)
	require.Zero(t, finished.RunRequestedAt)
	require.Equal(t, before.ConfigRevision, finished.ConfigRevision)
	require.Equal(t, before.ScheduleRevision, finished.ScheduleRevision)
}

func finishScheduleDecision(t *testing.T, store ControlTestStore) {
	for _, tc := range []struct {
		name     string
		revision int64
		next     int64
		wantNext int64
		want     horai.TaskStatus
	}{
		{"matching", 4, 200, 200, horai.TaskStatusActive},
		{"matching-exhausted", 4, 0, 0, horai.TaskStatusCompleted},
		{"changed", 3, 200, 100, horai.TaskStatusActive},
		{"changed-exhausted", 3, 0, 100, horai.TaskStatusActive},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := controlTask(tc.name)
			state.RunRequestID, state.RunRequestedAt = "", 0
			before := createControlTask(t, store, state)
			claim := horai.RunClaim{NextRunAt: state.NextRunAt, StartedAt: 120, RunID: "scheduled", LeaseUntil: 140}
			won, err := store.ClaimRun(t.Context(), state.ID, claim)
			require.NoError(t, err)
			require.True(t, won)

			result := horai.RunResult{
				StartedAt: claim.StartedAt, EndedAt: 130, NextRunAt: tc.next,
				Schedule: state.Schedule, ScheduleRevision: tc.revision, Success: true,
			}
			requireFinishControlRun(t, store, state.ID, claim.RunID, result)

			done := readControlTask(t, store, state.ID)
			require.Equal(t, tc.want, done.Status)
			require.Equal(t, tc.wantNext, done.NextRunAt)
			require.Empty(t, done.LastError)
			require.Equal(t, before.LastRequestID, done.LastRequestID)
			require.Equal(t, before.ConfigRevision, done.ConfigRevision)
			require.Equal(t, before.ScheduleRevision, done.ScheduleRevision)
			require.Equal(t, before.Revision+2, done.Revision)
		})
	}
}

func controlHistory(t *testing.T, store ControlTestStore) {
	entry := &horai.TaskHistory{
		ID: "history", TaskID: "task", RunID: "run", Trigger: task.RunTriggerManual, RequestID: "request", StartedAt: 100,
	}
	ctx := t.Context()
	require.NoError(t, store.AddHistory(ctx, entry))
	require.Equal(t, []*horai.TaskHistory{entry}, collectRecords(t, store.History(ctx, entry.TaskID)))

	listed, err := store.ListHistory(ctx, entry.TaskID, horai.HistoryPage{Limit: 10}, nil)
	require.NoError(t, err)
	require.Equal(t, []*horai.TaskHistory{entry}, listed)
}

func requestAcceptance(t *testing.T, store ControlTestStore) {
	for _, operation := range []string{"disable", "scheduled-claim", "registration"} {
		for _, requestFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/request-first=%t", operation, requestFirst), func(t *testing.T) {
				checkAcceptanceOrder(t, store, operation, requestFirst)
			})
		}
	}
}

func checkAcceptanceOrder(t *testing.T, store ControlTestStore, operation string, requestFirst bool) {
	t.Helper()

	state := controlTask(t.Name())
	state.RunRequestID, state.RunRequestedAt = "", 0
	snapshot := createControlTask(t, store, state)
	fence := horai.FenceOf(snapshot)

	requested := *snapshot
	requested.RunRequestID, requested.RunRequestedAt = "accepted", 105
	requested.UpdatedAt = 105

	if requestFirst {
		require.True(t, replaceControlTask(t, store, &requested, fence))
		require.False(t, writeAgainstRequest(t, store, operation, snapshot))
		current := readControlTask(t, store, state.ID)
		require.Equal(t, requested.RunRequestID, current.RunRequestID)
		require.Equal(t, requested.RunRequestedAt, current.RunRequestedAt)

		if operation != "scheduled-claim" {
			require.True(t, writeAgainstRequest(t, store, operation, current))
		}
	} else {
		require.True(t, writeAgainstRequest(t, store, operation, snapshot))
		require.False(t, replaceControlTask(t, store, &requested, fence))
		current := readControlTask(t, store, state.ID)
		require.Empty(t, current.RunRequestID)
		require.Zero(t, current.RunRequestedAt)
	}

	final := readControlTask(t, store, state.ID)
	if requestFirst && operation != "disable" {
		require.Equal(t, requested.RunRequestID, final.RunRequestID)
		require.Equal(t, requested.RunRequestedAt, final.RunRequestedAt)
	} else {
		require.Empty(t, final.RunRequestID)
		require.Zero(t, final.RunRequestedAt)
	}

	checkAcceptanceWinner(t, operation, requestFirst, final)
}

func writeAgainstRequest(t *testing.T, store ControlTestStore, operation string, snapshot *horai.TaskState) bool {
	t.Helper()

	next := *snapshot

	switch operation {
	case "disable":
		next.Status = horai.TaskStatusDisabled
		next.RunRequestID, next.RunRequestedAt = "", 0
	case "registration":
		next.Description = "new registration"
	case "scheduled-claim":
		won, err := store.ClaimRun(t.Context(), next.ID, horai.RunClaim{
			NextRunAt: next.NextRunAt, StartedAt: 110, RunID: "scheduled", LeaseUntil: 140,
		})
		require.NoError(t, err)

		return won
	}

	next.ConfigRevision++

	return replaceControlTask(t, store, &next, horai.FenceOf(snapshot))
}

func checkAcceptanceWinner(t *testing.T, operation string, requestFirst bool, final *horai.TaskState) {
	t.Helper()

	switch operation {
	case "disable":
		require.Equal(t, horai.TaskStatusDisabled, final.Status)
	case "registration":
		require.Equal(t, "new registration", final.Description)
	case "scheduled-claim":
		if requestFirst {
			require.Zero(t, final.RunStartedAt)
			require.Equal(t, horai.TaskStatusActive, final.Status)
		} else {
			require.EqualValues(t, 110, final.RunStartedAt)
			require.Equal(t, horai.TaskStatusRunning, final.Status)
		}
	}
}

func instanceRecords(t *testing.T, store ControlTestStore) {
	ctx := t.Context()
	initial := &horai.InstanceState{
		ID: "node", StartedAt: 10, HeartbeatAt: 20, ExpiresAt: 30,
		Running: true, Leader: true, Ready: true, ExecutingTasks: 3,
		AvailableSlots: -1, AvailableHighPrioritySlots: -1, RegisteredTasks: 5,
	}
	won, err := store.ClaimInstance(ctx, initial, 20)
	require.NoError(t, err)
	require.True(t, won)

	next := *initial
	next.StartedAt, next.HeartbeatAt, next.ExpiresAt = 31, 31, 41
	won, err = store.ClaimInstance(ctx, &next, 30)
	require.NoError(t, err)
	require.False(t, won)
	require.Equal(t, []*horai.InstanceState{initial}, collectRecords(t, store.Instances(ctx)))

	won, err = store.ClaimInstance(ctx, &next, 31)
	require.NoError(t, err)
	require.True(t, won)
	require.Equal(t, []*horai.InstanceState{&next}, collectRecords(t, store.Instances(ctx)))

	checkInstanceUpsertAndCleanup(t, store, &next)
}

func checkInstanceUpsertAndCleanup(t *testing.T, store ControlTestStore, claimed *horai.InstanceState) {
	t.Helper()

	ctx := t.Context()
	updated := *claimed
	updated.Running, updated.HeartbeatAt, updated.ExpiresAt = false, 32, 42
	require.NoError(t, store.PutInstance(ctx, &updated))

	upper := &horai.InstanceState{ID: "Node", ExpiresAt: 41}
	spaced := &horai.InstanceState{ID: "node ", ExpiresAt: 43}
	require.NoError(t, store.PutInstance(ctx, spaced))
	require.NoError(t, store.PutInstance(ctx, upper))

	require.Equal(t, []*horai.InstanceState{upper, &updated, spaced}, collectRecords(t, store.Instances(ctx)))
	require.NoError(t, store.DeleteExpiredInstances(ctx, 42))
	require.Equal(t, []*horai.InstanceState{&updated, spaced}, collectRecords(t, store.Instances(ctx)))
	require.NoError(t, store.DeleteInstance(ctx, updated.ID))
	require.NoError(t, store.DeleteInstance(ctx, upper.ID))
	require.Equal(t, []*horai.InstanceState{spaced}, collectRecords(t, store.Instances(ctx)))
}

func concurrentInstanceClaim(t *testing.T, store ControlTestStore) {
	ctx := t.Context()
	checkSingleWinner(t, func(i int) (bool, error) {
		return store.ClaimInstance(ctx, &horai.InstanceState{
			ID: "shared", StartedAt: int64(i + 1), HeartbeatAt: 20, ExpiresAt: 30,
		}, 20)
	})

	instances := collectRecords(t, store.Instances(ctx))
	require.Len(t, instances, 1)
	require.Equal(t, "shared", instances[0].ID)
	require.EqualValues(t, 30, instances[0].ExpiresAt)
}
