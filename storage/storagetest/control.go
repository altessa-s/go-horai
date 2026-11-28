// Copyright 2021-2026 ALTESSA SOLUTIONS INC.
// Use of this source code is governed by the MIT license that can be found in
// the LICENSE file.

//nolint:goconst,lll,mnd // Contract fixtures keep their inputs and expected values explicit.
package storagetest

import (
	"context"
	"fmt"
	"iter"
	"strings"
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
	{"LastErrorNormalization", lastErrorNormalization},
	{"ConfigRevision", configRevision},
	{"RequestedRuns", requestedRuns},
	{"RequestedClaimFences", requestedClaimFences},
	{"InvalidRequestedClaim", invalidRequestedClaim},
	{"ConcurrentRequestedClaim", concurrentRequestedClaim},
	{"RequestedOneShot", requestedOneShot},
	{"FinishScheduleDecision", finishScheduleDecision},
	{"RequestAcceptance", requestAcceptance},
	{"ConcurrentRequestAcceptance", concurrentRequestAcceptance},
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

	if want.RunStartedAt == 0 {
		require.Equal(t, []*horai.TaskState{want}, collectRecords(t, store.RequestedRuns(ctx)))
		require.Empty(t, collectRecords(t, store.UnfinishedRuns(ctx)))
	} else {
		require.Equal(t, []*horai.TaskState{want}, collectRecords(t, store.UnfinishedRuns(ctx)))
		require.Empty(t, collectRecords(t, store.RequestedRuns(ctx)))
	}
}

func configRevision(t *testing.T, store ControlTestStore) {
	for _, rev := range []int64{0, -1} {
		state := controlTask(fmt.Sprintf("config-%d", rev))
		state.ConfigRevision = rev
		createControlTask(t, store, state)
		require.Equal(t, rev, state.ConfigRevision)

		want := *state
		want.ConfigRevision, want.Revision = 1, 1
		checkControlReads(t, store, &want)

		fence := horai.FenceOf(&want)
		state.RunStartedAt, state.LastRunID = 95, "unfinished"
		require.True(t, replaceControlTask(t, store, state, fence))
		want.RunStartedAt, want.LastRunID = state.RunStartedAt, state.LastRunID
		want.Revision++
		checkControlReads(t, store, &want)

		require.NoError(t, store.DeleteTask(t.Context(), state.ID))
	}
}

func requestedRuns(t *testing.T, store ControlTestStore) {
	statuses := []horai.TaskStatus{horai.TaskStatusDisabled, horai.TaskStatusCompleted, horai.TaskStatusPaused, horai.TaskStatusActive}
	want := make([]*horai.TaskState, len(statuses))

	for i := len(statuses) - 1; i >= 0; i-- {
		state := controlTask(fmt.Sprintf("request-%d", i))
		state.Status = statuses[i]
		state.NextRunAt = 1000

		if state.Status == horai.TaskStatusActive {
			state.RunRequestedAt = 0
		}

		expected := *state
		expected.Revision = 1
		want[i] = &expected
		require.Equal(t, want[i], createControlTask(t, store, state))
	}

	inFlight := controlTask("request-in-flight")
	inFlight.RunStartedAt = 91
	createControlTask(t, store, inFlight)

	withoutRequest := controlTask("no-request")
	withoutRequest.RunRequestID = ""
	expected := *withoutRequest
	expected.Revision = 1
	require.Equal(t, &expected, createControlTask(t, store, withoutRequest))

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
		{"no-request", func(s *horai.TaskState) { s.RunRequestID = "" }},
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

func checkSingleWinner(t *testing.T, attempt func(int) (bool, error)) int {
	t.Helper()

	var (
		wg      sync.WaitGroup
		results [controlRacers]controlRaceResult
	)

	start := make(chan struct{})

	for i := range controlRacers {
		wg.Go(func() {
			<-start

			results[i].won, results[i].err = attempt(i)
		})
	}

	close(start)
	wg.Wait()

	winner := -1

	for i, result := range results {
		require.NoError(t, result.err)

		if result.won {
			require.Equal(t, -1, winner, "attempts %d and %d both won", winner, i)
			winner = i
		}
	}

	require.NotEqual(t, -1, winner, "no attempt won")

	return winner
}

func concurrentRequestedClaim(t *testing.T, store ControlTestStore) {
	for _, status := range []horai.TaskStatus{horai.TaskStatusActive, horai.TaskStatusPaused} {
		t.Run(status.String(), func(t *testing.T) {
			state := controlTask(status.String())
			state.Status = status
			state.NextRunAt = 1000
			before := createControlTask(t, store, state)

			ctx := t.Context()

			var claims [controlRacers]horai.RequestedRunClaim
			for i := range claims {
				claims[i] = controlClaim()
				claims[i].RunID = fmt.Sprintf("manual-run-%d", i)
				claims[i].StartedAt += int64(i)
				claims[i].LeaseUntil += int64(i)
			}

			winner := checkSingleWinner(t, func(i int) (bool, error) {
				return store.ClaimRequestedRun(ctx, state.ID, claims[i])
			})

			loser := (winner + 1) % len(claims)
			checkRequestedRunLifecycle(t, store, before, claims[winner], claims[loser].RunID)
		})
	}
}

func checkRequestedRunLifecycle(t *testing.T, store ControlTestStore, before *horai.TaskState, claim horai.RequestedRunClaim, loserID string) {
	t.Helper()

	ctx := t.Context()
	want := *before

	if want.Status == horai.TaskStatusActive {
		want.Status = horai.TaskStatusRunning
	}

	want.Revision++
	want.RunStartedAt, want.UpdatedAt = claim.StartedAt, claim.StartedAt
	want.LastRunID, want.RunLeaseID, want.RunLeaseUntil = claim.RunID, claim.RunID, claim.LeaseUntil
	require.Equal(t, &want, readControlTask(t, store, before.ID))

	leaseUntil := claim.LeaseUntil + 10
	renewed, err := store.RenewRun(ctx, before.ID, claim.RunID, leaseUntil)
	require.NoError(t, err)
	require.True(t, renewed)

	want.Revision++
	want.RunLeaseUntil = leaseUntil
	renewedState := readControlTask(t, store, before.ID)
	require.Equal(t, &want, renewedState)

	result := horai.RunResult{
		StartedAt: claim.StartedAt, EndedAt: claim.StartedAt + 10, NextRunAt: 160,
		Schedule: before.Schedule, ScheduleRevision: before.ScheduleRevision, Error: "manual failure",
	}
	finished, err := store.FinishRun(ctx, before.ID, loserID, result)
	require.NoError(t, err)
	require.False(t, finished)
	require.Equal(t, renewedState, readControlTask(t, store, before.ID))

	requireFinishControlRun(t, store, before.ID, claim.RunID, result)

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

func lastErrorNormalization(t *testing.T, store ControlTestStore) {
	prefix := strings.Repeat("🌱", horai.MaxLastErrorLength-4)
	raw := prefix + "\x00\xff\xfeé🌱"
	want := prefix + "���é"
	state := controlTask("last-error")
	state.LastError = raw
	saved := createControlTask(t, store, state)
	require.Equal(t, want, saved.LastError)

	fence := horai.FenceOf(saved)
	saved.LastError = "a" + raw
	require.True(t, replaceControlTask(t, store, saved, fence))
	require.Equal(t, "a"+prefix+"���", readControlTask(t, store, state.ID).LastError)

	claim := horai.RequestedRunClaim{RequestID: state.RunRequestID, RunID: "run", StartedAt: 100, LeaseUntil: 120}
	claimed, err := store.ClaimRequestedRun(t.Context(), state.ID, claim)
	require.NoError(t, err)
	require.True(t, claimed)
	requireFinishControlRun(t, store, state.ID, claim.RunID, horai.RunResult{
		StartedAt: claim.StartedAt, EndedAt: 110, Error: raw,
	})
	require.Equal(t, want, readControlTask(t, store, state.ID).LastError)
}

func requestedOneShot(t *testing.T, store ControlTestStore) {
	state := controlTask("one-shot")
	state.OneShot, state.RunAt, state.Schedule = true, 200, ""
	state.NextRunAt = state.RunAt
	state.RunRequestedAt = 0
	before := createControlTask(t, store, state)
	require.Equal(t, "request", before.RunRequestID)
	require.Zero(t, before.RunRequestedAt)

	scheduled, err := store.ClaimRun(t.Context(), state.ID, horai.RunClaim{
		NextRunAt: state.NextRunAt, RunAt: state.RunAt, StartedAt: 200, RunID: "scheduled", LeaseUntil: 220,
	})
	require.NoError(t, err)
	require.False(t, scheduled)
	require.Equal(t, before, readControlTask(t, store, state.ID))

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
			state.RunRequestID = ""
			before := createControlTask(t, store, state)
			require.Empty(t, before.RunRequestID)
			require.EqualValues(t, 90, before.RunRequestedAt)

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
			require.Empty(t, done.RunRequestID)
			require.Zero(t, done.RunRequestedAt)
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

var acceptanceOperations = []string{"disable", "scheduled-claim", "registration", "skip-one-shot"}

func requestAcceptance(t *testing.T, store ControlTestStore) {
	for _, operation := range acceptanceOperations {
		for _, requestFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/request-first=%t", operation, requestFirst), func(t *testing.T) {
				checkAcceptanceOrder(t, store, operation, requestFirst)
			})
		}
	}
}

func createAcceptanceTask(t *testing.T, store ControlTestStore, operation string) *horai.TaskState {
	t.Helper()

	state := controlTask(t.Name())
	state.RunRequestID, state.RunRequestedAt = "", 0

	if operation == "skip-one-shot" {
		state.OneShot, state.RunAt, state.Schedule = true, state.NextRunAt, ""
		state.DeclaredSchedule, state.ScheduleOverridden = "", false
		state.SkipNextRun = true
	}

	want := *state
	want.Revision = 1
	snapshot := createControlTask(t, store, state)
	require.Equal(t, &want, snapshot)

	return snapshot
}

func checkAcceptanceOrder(t *testing.T, store ControlTestStore, operation string, requestFirst bool) {
	t.Helper()

	snapshot := createAcceptanceTask(t, store, operation)
	requested := acceptedRequest(snapshot)
	ctx := t.Context()

	if !requestFirst {
		next, write := acceptanceCompetitor(ctx, store, operation, snapshot)
		matched, err := write()
		require.NoError(t, err)
		require.True(t, matched)
		beforeRefusal := readControlTask(t, store, snapshot.ID)
		require.Equal(t, &next, beforeRefusal)
		require.False(t, replaceControlTask(t, store, &requested, horai.FenceOf(snapshot)))
		require.Equal(t, beforeRefusal, readControlTask(t, store, snapshot.ID))

		return
	}

	require.True(t, replaceControlTask(t, store, &requested, horai.FenceOf(snapshot)))
	beforeRefusal := readControlTask(t, store, snapshot.ID)
	require.Equal(t, &requested, beforeRefusal)

	_, write := acceptanceCompetitor(ctx, store, operation, snapshot)
	matched, err := write()
	require.NoError(t, err)
	require.False(t, matched)
	require.Equal(t, beforeRefusal, readControlTask(t, store, snapshot.ID))

	if operation == "disable" || operation == "registration" {
		next, retry := acceptanceCompetitor(ctx, store, operation, beforeRefusal)
		matched, err := retry()
		require.NoError(t, err)
		require.True(t, matched)
		require.Equal(t, &next, readControlTask(t, store, snapshot.ID))
	}
}

func acceptedRequest(snapshot *horai.TaskState) horai.TaskState {
	next := *snapshot
	next.RunRequestID, next.RunRequestedAt = "accepted", 105
	next.UpdatedAt = 105
	next.Revision++

	return next
}

func acceptanceCompetitor(ctx context.Context, store ControlTestStore, operation string, snapshot *horai.TaskState) (horai.TaskState, func() (bool, error)) {
	next := *snapshot
	next.Revision++
	next.UpdatedAt = 110

	switch operation {
	case "disable":
		next.Status = horai.TaskStatusDisabled
		next.RunRequestID, next.RunRequestedAt = "", 0
		next.ConfigRevision++
	case "registration":
		next.Description = "new registration"
		next.ConfigRevision++
	case "skip-one-shot":
		next.Status = horai.TaskStatusCompleted
		next.SkipNextRun = false
		next.NextRunAt = 0
	case "scheduled-claim":
		claim := horai.RunClaim{
			NextRunAt: snapshot.NextRunAt, StartedAt: 110, RunID: "scheduled", LeaseUntil: 140,
		}
		next.Status = horai.TaskStatusRunning
		next.RunStartedAt, next.LastRunID = claim.StartedAt, claim.RunID
		next.RunLeaseID, next.RunLeaseUntil = claim.RunID, claim.LeaseUntil

		return next, func() (bool, error) { return store.ClaimRun(ctx, snapshot.ID, claim) }
	}

	fence := horai.FenceOf(snapshot)
	candidate := next

	return next, func() (bool, error) { return store.ReplaceTaskIf(ctx, &candidate, fence) }
}

func concurrentRequestAcceptance(t *testing.T, store ControlTestStore) {
	for _, operation := range acceptanceOperations {
		t.Run(operation, func(t *testing.T) {
			checkConcurrentAcceptance(t, store, operation)
		})
	}
}

func checkConcurrentAcceptance(t *testing.T, store ControlTestStore, operation string) {
	t.Helper()

	snapshot := createAcceptanceTask(t, store, operation)
	ctx := t.Context()
	requested := acceptedRequest(snapshot)
	competing, _ := acceptanceCompetitor(ctx, store, operation, snapshot)

	attempts := [...]func(*horai.TaskState) (bool, error){
		func(before *horai.TaskState) (bool, error) {
			next := acceptedRequest(before)

			return store.ReplaceTaskIf(ctx, &next, horai.FenceOf(before))
		},
		func(before *horai.TaskState) (bool, error) {
			_, write := acceptanceCompetitor(ctx, store, operation, before)

			return write()
		},
	}

	var (
		ready, done sync.WaitGroup
		reads       [len(attempts)]struct {
			snapshot *horai.TaskState
			err      error
		}
		results [len(attempts)]controlRaceResult
	)

	start := make(chan struct{})

	ready.Add(len(attempts))

	for i, attempt := range attempts {
		done.Go(func() {
			before, err := store.GetTask(ctx, snapshot.ID)
			reads[i].snapshot, reads[i].err = before, err

			ready.Done()
			<-start

			if err == nil && before != nil {
				results[i].won, results[i].err = attempt(before)
			}
		})
	}

	ready.Wait()
	close(start)
	done.Wait()

	for i, read := range reads {
		require.NoError(t, read.err)
		require.Equal(t, snapshot, read.snapshot, "attempt %d must read the shared snapshot", i)
		require.NoError(t, results[i].err)
	}

	require.NotEqual(t, results[0].won, results[1].won, "exactly one acceptance race attempt must win")

	want := &competing
	if results[0].won {
		want = &requested
	}

	require.Equal(t, want, readControlTask(t, store, snapshot.ID))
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

	var candidates [controlRacers]horai.InstanceState
	for i := range candidates {
		candidates[i] = horai.InstanceState{
			ID: "shared", StartedAt: int64(i + 1), HeartbeatAt: 20, ExpiresAt: 30,
		}
	}

	winner := checkSingleWinner(t, func(i int) (bool, error) {
		return store.ClaimInstance(ctx, &candidates[i], 20)
	})

	require.Equal(t, []*horai.InstanceState{&candidates[winner]}, collectRecords(t, store.Instances(ctx)))
}
