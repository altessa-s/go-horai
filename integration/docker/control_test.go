// Copyright 2021-2026 ALTESSA SOLUTIONS INC.
// Use of this source code is governed by the MIT license that can be found in
// the LICENSE file.

//go:build integration_docker

package docker_test

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/altessa-s/go-horai"
	"github.com/altessa-s/go-horai/control"
	"github.com/altessa-s/go-horai/horaitest"
	"github.com/altessa-s/go-horai/scheduler"
	"github.com/altessa-s/go-horai/storage/sqldb"
	"github.com/altessa-s/go-horai/storage/storagetest"
	"github.com/altessa-s/go-horai/task"
)

const (
	controlJob        = "job"
	controlTimeout    = 15 * time.Second
	controlLease      = 2 * time.Second
	controlHeartbeat  = time.Second
	controlChildEnv   = "HORAI_CONTROL_CHILD"
	controlLastCron   = "0 0 0 29 2 *"
	controlHourly     = "@every 1h"
	controlBeforeDue  = "before-write"
	controlAfterWrite = "after-write"
)

// The cron parser cannot find another leap day within its search horizon after
// this activation. Both workers use UTC and the same fixed schedule origin.
var controlLastActivation = time.Date(2096, time.February, 29, 0, 0, 0, 0, time.UTC)

type controlChildSpec struct {
	Kind, DSN, Namespace, Dir  string
	WorkerID, TaskID, Schedule string
	Hook, Override             string
	Expected                   int64
	Now, RunAt, AdvanceTo      time.Time
	HoldStart, Duplicate       bool
}

type controlCommand struct {
	Operation, ID, Schedule string
	Expected                int64
}

type controlReply struct {
	State     *horai.TaskState
	Instances []*horai.InstanceState
	Conflict  bool
	Error     string
}

// TestControlChild is the entry point for subprocesses started by TestControlProcesses.
func TestControlChild(t *testing.T) {
	data := os.Getenv(controlChildEnv)
	if data == "" {
		return
	}

	var spec controlChildSpec
	require.NoError(t, json.Unmarshal([]byte(data), &spec))
	st := openStore(t, spec.Kind, spec.DSN, spec.Namespace).(storagetest.ControlTestStore)
	clock := horaitest.NewClock(spec.Now)
	fault := &horaitest.FaultControlStore{ControlTestStore: st}
	spec.installHooks(fault)

	if spec.WorkerID == "" {
		ctl, err := control.New(fault, control.WithClock(clock))
		require.NoError(t, err)

		input, output := json.NewDecoder(os.Stdin), json.NewEncoder(os.Stdout)

		for {
			var command controlCommand

			err := input.Decode(&command)
			if errors.Is(err, io.EOF) {
				return
			}

			require.NoError(t, err)
			require.NoError(t, output.Encode(command.apply(t.Context(), ctl)))
		}
	}

	spec.runWorker(t, fault, clock)
}

func (c controlCommand) apply(ctx context.Context, ctl *control.Controller) controlReply {
	var result controlReply

	var err error

	switch c.Operation {
	case "request":
		result.State, err = ctl.RequestRun(ctx, c.ID, c.Expected)
	case "pause":
		result.State, err = ctl.Pause(ctx, c.ID, c.Expected)
	case "skip":
		result.State, err = ctl.SkipNextRun(ctx, c.ID, c.Expected)
	case "schedule":
		result.State, err = ctl.SetSchedule(ctx, c.ID, c.Schedule, c.Expected)
	case "instances":
		result.Instances, err = ctl.Instances(ctx)
	default:
		err = fmt.Errorf("unknown operation %q", c.Operation)
	}

	result.Conflict = errors.Is(err, horai.ErrRevisionConflict)
	if err != nil {
		result.Error = err.Error()
	}

	return result
}

func (s controlChildSpec) installHooks(st *horaitest.FaultControlStore) {
	before := func(ctx context.Context) error {
		if err := controlSignal(s.Dir, controlBeforeDue); err != nil {
			return err
		}

		return controlAwait(ctx, s.Dir, "write")
	}
	after := func(won bool, err error) {
		result := controlReply{Conflict: !won}
		if err != nil {
			result.Error = err.Error()
		}
		// A missing report times out the parent with the child's logs.
		if err := controlWrite(s.Dir, controlAfterWrite, result); err != nil {
			panic(err)
		}
	}

	switch s.Hook {
	case "scheduled":
		st.BeforeClaimRun = func(ctx context.Context, _ string, _ horai.RunClaim) error { return before(ctx) }
		st.AfterClaimRun = func(ctx context.Context, _ string, _ horai.RunClaim, won bool, err error) {
			after(won, err)

			_ = controlAwait(ctx, s.Dir, "resume-dispatch")
		}
	case "requested":
		st.BeforeClaimRequestedRun = func(ctx context.Context, _ string, _ horai.RequestedRunClaim) error { return before(ctx) }
		st.AfterClaimRequestedRun = func(_ context.Context, _ string, _ horai.RequestedRunClaim, won bool, err error) { after(won, err) }
	case "claimed":
		st.AfterClaimRequestedRun = func(ctx context.Context, _ string, _ horai.RequestedRunClaim, won bool, err error) {
			after(won, err)

			if won && err == nil {
				// The parent sends SIGKILL while the claim is committed and
				// the scheduler is still inside ClaimRequestedRun.
				<-ctx.Done()
			}
		}
	case "skip", "schedule":
		st.BeforeReplaceTaskIf = func(ctx context.Context, state *horai.TaskState, _ horai.TaskFence) error {
			if s.Hook == "skip" && state.Status == horai.TaskStatusCompleted ||
				s.Hook == "schedule" && state.Schedule == s.Override {
				return before(ctx)
			}

			return nil
		}
		if s.Hook == "skip" {
			st.AfterReplaceTaskIf = func(ctx context.Context, state *horai.TaskState, _ horai.TaskFence, won bool, err error) {
				if state.Status == horai.TaskStatusCompleted {
					after(won, err)

					_ = controlAwait(ctx, s.Dir, "resume-dispatch")
				}
			}
		}
	}
}

func (s controlChildSpec) runWorker(t *testing.T, st *horaitest.FaultControlStore, clock *horaitest.Clock) {
	t.Helper()

	ctx := t.Context()
	engine, err := scheduler.New(st, scheduler.WithInstanceID(s.WorkerID), scheduler.WithClock(clock),
		scheduler.WithTickInterval(25*time.Millisecond), scheduler.WithStaleTaskTimeout(controlLease),
		scheduler.WithHeartbeatInterval(controlHeartbeat), scheduler.WithStorageTimeout(30*time.Second))
	require.NoError(t, err)

	if s.Duplicate {
		require.ErrorIs(t, engine.Start(ctx), horai.ErrInstanceIDInUse)
		return
	}

	require.NoError(t, engine.Register(ctx, task.Config{
		ID: s.TaskID, RunAt: s.RunAt, Schedule: s.Schedule,
		Func: func(ctx context.Context) error {
			run, _ := task.RunFromContext(ctx)
			if err := controlRecordInvocation(s.Dir, run); err != nil {
				return err
			}

			if err := controlSignal(s.Dir, "invoked"); err != nil {
				return err
			}

			return controlAwait(ctx, s.Dir, "finish")
		},
	}))
	require.NoError(t, controlSignal(s.Dir, "registered"))

	if !s.AdvanceTo.IsZero() {
		go func() {
			if controlAwait(ctx, s.Dir, "advance") == nil {
				clock.Advance(s.AdvanceTo.Sub(s.Now))

				if err := controlSignal(s.Dir, "advanced"); err != nil {
					panic(err)
				}
			}
		}()
	}

	if s.HoldStart {
		require.NoError(t, controlAwait(ctx, s.Dir, "start"))
	}

	require.NoError(t, engine.Start(ctx))
	require.NoError(t, controlSignal(s.Dir, "running"))

	if s.Override != "" {
		require.NoError(t, controlAwait(ctx, s.Dir, "set-schedule"))

		ctl, err := control.New(st, control.WithClock(clock))
		require.NoError(t, err)

		result := (controlCommand{Operation: "schedule", ID: s.TaskID, Schedule: s.Override, Expected: s.Expected}).apply(ctx, ctl)
		require.NoError(t, controlWrite(s.Dir, "schedule-result", result))
	}

	require.NoError(t, controlAwait(ctx, s.Dir, "stop"))
	require.NoError(t, engine.Stop(ctx))
}

// Hooks rendezvous on files inside the subprocess's private directory. The
// ticker only checks for a signal. Ordering comes from the signal itself.
func controlAwait(ctx context.Context, dir, name string) error {
	ctx, cancel := context.WithTimeout(ctx, controlTimeout)
	defer cancel()

	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()

	for {
		if _, err := os.Stat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			return err
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for %s: %w", name, ctx.Err())
		case <-ticker.C:
		}
	}
}

func controlSignal(dir, name string) error {
	return os.WriteFile(filepath.Join(dir, name), nil, 0o600)
}

func controlWrite(dir, name string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}

	file, err := os.CreateTemp(dir, ".result-*")
	if err != nil {
		return err
	}

	_, writeErr := file.Write(data)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}

	return os.Rename(file.Name(), filepath.Join(dir, name))
}

// Append a line for every function entry, including entries with no run
// metadata. The parent counts the lines after both workers have exited.
func controlRecordInvocation(dir string, run task.Run) error {
	data, err := json.Marshal(run)
	if err != nil {
		return err
	}

	file, err := os.OpenFile(filepath.Join(dir, "invocations"), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}

	_, writeErr := file.Write(append(data, '\n'))

	return errors.Join(writeErr, file.Close())
}

type controlProcess struct {
	dir     string
	cmd     *exec.Cmd
	logPath string
	done    chan struct{}
	err     error
}

func startControlProcess(t *testing.T, spec controlChildSpec, pipe bool) (*controlProcess, io.WriteCloser, io.Reader) {
	t.Helper()

	spec.Dir = t.TempDir()
	data, err := json.Marshal(spec)
	require.NoError(t, err)
	binary, err := os.Executable()
	require.NoError(t, err)
	cmd := exec.CommandContext(context.WithoutCancel(t.Context()), binary, "-test.run=^TestControlChild$", "-test.timeout=90s")

	cmd.Env = append(os.Environ(), controlChildEnv+"="+string(data))

	log, err := os.CreateTemp(spec.Dir, "log-")

	require.NoError(t, err)
	defer func() { require.NoError(t, log.Close()) }()

	cmd.Stderr = log

	var stdin io.WriteCloser

	var stdout io.Reader

	if pipe {
		stdin, err = cmd.StdinPipe()
		require.NoError(t, err)
		stdout, err = cmd.StdoutPipe()
		require.NoError(t, err)
	} else {
		cmd.Stdout = log
	}

	require.NoError(t, cmd.Start())

	p := &controlProcess{dir: spec.Dir, cmd: cmd, logPath: log.Name(), done: make(chan struct{})}
	go func() {
		p.err = cmd.Wait()
		close(p.done)
	}()

	t.Cleanup(func() {
		select {
		case <-p.done:
		default:
			_ = cmd.Process.Kill()

			<-p.done
		}

		if t.Failed() {
			t.Logf("control child %q: %v\n%s", spec.WorkerID, p.err, p.logs())
		}
	})

	return p, stdin, stdout
}

func (p *controlProcess) logs() string {
	data, _ := os.ReadFile(p.logPath)
	return string(data)
}

func (p *controlProcess) wait(t *testing.T, signal string) {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	go func() {
		select {
		case <-ctx.Done():
		case <-p.done:
			cancel()
		}
	}()

	require.NoError(t, controlAwait(ctx, p.dir, signal), "%s", p.logs())
}

func (p *controlProcess) signal(t *testing.T, name string) {
	t.Helper()
	require.NoError(t, controlSignal(p.dir, name))
}

func (p *controlProcess) result(t *testing.T, name string) controlReply {
	t.Helper()
	p.wait(t, name)
	data, err := os.ReadFile(filepath.Join(p.dir, name))
	require.NoError(t, err)

	var reply controlReply
	require.NoError(t, json.Unmarshal(data, &reply))

	return reply
}

func (p *controlProcess) waitExit(t *testing.T) {
	t.Helper()

	select {
	case <-p.done:
	case <-time.After(controlTimeout):
		t.Fatalf("child did not exit\n%s", p.logs())
	}
}

func (p *controlProcess) stop(t *testing.T) {
	t.Helper()
	p.signal(t, "stop")
	p.waitExit(t)
	require.NoError(t, p.err, "%s", p.logs())
}

func (p *controlProcess) kill(t *testing.T) {
	t.Helper()
	require.NoError(t, p.cmd.Process.Kill())
	p.waitExit(t)
	require.Error(t, p.err)
}

func (p *controlProcess) invocations(t *testing.T) []task.Run {
	t.Helper()

	file, err := os.Open(filepath.Join(p.dir, "invocations"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	require.NoError(t, err)
	defer func() { require.NoError(t, file.Close()) }()

	var runs []task.Run

	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		var run task.Run
		require.NoError(t, json.Unmarshal(scanner.Bytes(), &run))
		runs = append(runs, run)
	}

	require.NoError(t, scanner.Err())

	return runs
}

type controlClient struct {
	input  *json.Encoder
	output *json.Decoder
}

func (c controlClient) receive(t *testing.T) controlReply {
	t.Helper()

	var reply controlReply
	require.NoError(t, c.output.Decode(&reply))

	return reply
}

func (c controlClient) call(t *testing.T, op, id string) controlReply {
	t.Helper()
	require.NoError(t, c.input.Encode(controlCommand{Operation: op, ID: id}))
	reply := c.receive(t)
	require.Empty(t, reply.Error)

	return reply
}

func (c controlClient) awaitInstances(t *testing.T, check func([]*horai.InstanceState) bool) []*horai.InstanceState {
	t.Helper()

	deadline := time.NewTimer(controlTimeout)
	defer deadline.Stop()

	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()

	for {
		states := c.call(t, "instances", "").Instances
		if check(states) {
			return states
		}

		select {
		case <-deadline.C:
			t.Fatalf("instance status did not converge: %+v", states)
		case <-ticker.C:
		}
	}
}

type controlFixture struct {
	store  storagetest.ControlTestStore
	client controlClient
	base   controlChildSpec
}

func newControlFixture(t *testing.T, db *sql.DB, dialect sqldb.Dialect, dsn string, now time.Time) controlFixture {
	t.Helper()

	base := controlChildSpec{Kind: string(dialect), DSN: dsn, Namespace: namespace(), Now: now, TaskID: controlJob}
	store := sqlStore(t, db, dialect, base.Namespace)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), controlTimeout)
		defer cancel()

		for _, suffix := range []string{"_instances", "_history", "_tasks"} {
			_, err := db.ExecContext(ctx, "DROP TABLE IF EXISTS "+base.Namespace+suffix)
			require.NoError(t, err)
		}
	})
	require.NoError(t, store.EnsureSchema(t.Context()))

	p, stdin, stdout := startControlProcess(t, base, true)
	t.Cleanup(func() {
		require.NoError(t, stdin.Close())
		p.waitExit(t)
		require.NoError(t, p.err, "%s", p.logs())
	})

	return controlFixture{store: store, base: base, client: controlClient{json.NewEncoder(stdin), json.NewDecoder(stdout)}}
}

func (f controlFixture) worker(t *testing.T, spec controlChildSpec) *controlProcess {
	t.Helper()

	spec.Kind, spec.DSN, spec.Namespace = f.base.Kind, f.base.DSN, f.base.Namespace
	if spec.Now.IsZero() {
		spec.Now = f.base.Now
	}

	if spec.TaskID == "" {
		spec.TaskID = f.base.TaskID
	}

	p, _, _ := startControlProcess(t, spec, false)

	return p
}

func (f controlFixture) state(t *testing.T, id string) *horai.TaskState {
	t.Helper()
	state, err := f.store.GetTask(t.Context(), id)
	require.NoError(t, err)
	require.NotNil(t, state)

	return state
}

func (f controlFixture) awaitState(t *testing.T, id string, check func(*horai.TaskState) bool) *horai.TaskState {
	t.Helper()

	var state *horai.TaskState

	require.Eventually(t, func() bool {
		current, err := f.store.GetTask(t.Context(), id)
		if err != nil || current == nil || !check(current) {
			return false
		}

		state = current

		return true
	}, controlTimeout, 15*time.Millisecond, "task %q did not reach the expected state", id)

	return state
}

func TestControlProcesses(t *testing.T) {
	t.Parallel()

	for _, backend := range []struct {
		dialect            sqldb.Dialect
		image, driver, env string
	}{
		{sqldb.Postgres, "postgres:17", "pgx", "HORAI_POSTGRES_DSN"},
		{sqldb.MySQL, "mysql:8.4", "mysql", "HORAI_MYSQL_DSN"},
	} {
		t.Run(backend.image, func(t *testing.T) {
			t.Parallel()

			dsn := os.Getenv(backend.env)
			if dsn == "" {
				if backend.dialect == sqldb.Postgres {
					addr := endpoint(t, backend.image, "5432/tcp", map[string]string{"POSTGRES_PASSWORD": "horai-test", "POSTGRES_DB": "horai"})
					dsn = "postgres://postgres:horai-test@" + addr + "/horai?sslmode=disable"
				} else {
					addr := endpoint(t, backend.image, "3306/tcp", map[string]string{"MYSQL_ROOT_PASSWORD": "horai-test", "MYSQL_DATABASE": "horai"})
					dsn = "root:horai-test@tcp(" + addr + ")/horai"
				}
			}

			db, err := sql.Open(backend.driver, dsn)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			require.Eventually(t, func() bool { return db.PingContext(t.Context()) == nil }, time.Minute, 100*time.Millisecond)

			for _, scenario := range []struct {
				name string
				run  func(*testing.T, controlFixture)
			}{
				{"request_to_history", controlRequestToHistory},
				{"changed_occurrence", controlChangedOccurrence},
				{"kill_after_claim_active", func(t *testing.T, f controlFixture) {
					controlRecover(t, f, controlHourly, false, horai.TaskStatusActive)
				}},
				{"kill_after_claim_paused", func(t *testing.T, f controlFixture) {
					controlRecover(t, f, controlHourly, true, horai.TaskStatusPaused)
				}},
				{"kill_on_last_activation", func(t *testing.T, f controlFixture) {
					controlRecover(t, f, controlLastCron, false, horai.TaskStatusCompleted)
				}},
				{"duplicate_instance_id", controlDuplicateID},
				{"schedule_revision", controlScheduleRevision},
				{"instance_status", controlInstanceStatus},
			} {
				t.Run(scenario.name, func(t *testing.T) {
					f := newControlFixture(t, db, backend.dialect, dsn, controlLastActivation.Add(-time.Second))
					scenario.run(t, f)
				})
			}

			for _, scenario := range []struct {
				name, schedule, hook string
				runAt                time.Time
				status               horai.TaskStatus
			}{
				{"priority_periodic", controlHourly, "scheduled", time.Time{}, horai.TaskStatusActive},
				{"priority_one_shot", "", "scheduled", controlLastActivation, horai.TaskStatusCompleted},
				{"priority_last_activation", controlLastCron, "scheduled", time.Time{}, horai.TaskStatusCompleted},
				{"priority_over_skip", "", "skip", controlLastActivation, horai.TaskStatusCompleted},
			} {
				t.Run(scenario.name, func(t *testing.T) {
					for _, order := range []struct {
						name          string
						claimedBefore bool
					}{
						{"accepted_before_stale_write", false},
						{"claimed_before_stale_write", true},
					} {
						t.Run(order.name, func(t *testing.T) {
							f := newControlFixture(t, db, backend.dialect, dsn, controlLastActivation.Add(-time.Second))
							controlPriority(t, f, scenario.schedule, scenario.runAt, scenario.hook, scenario.status, order.claimedBefore)
						})
					}
				})
			}
		})
	}
}

func controlRequestToHistory(t *testing.T, f controlFixture) {
	t.Helper()
	a := f.worker(t, controlChildSpec{WorkerID: "a", Schedule: controlHourly, HoldStart: true})
	a.wait(t, "registered")
	b := f.worker(t, controlChildSpec{WorkerID: "b", Schedule: controlHourly, HoldStart: true})
	b.wait(t, "registered")

	ctl, err := control.New(f.store)
	require.NoError(t, err)

	request := f.request(t, controlJob)

	_, err = ctl.RequestRun(t.Context(), controlJob, request.ConfigRevision)
	require.ErrorIs(t, err, horai.ErrRunPending)

	var pending *horai.RunPendingError
	require.ErrorAs(t, err, &pending)
	require.Equal(t, request.RunRequestID, pending.RequestID)

	a.signal(t, "start")
	b.signal(t, "start")

	executing := f.awaitState(t, controlJob, func(s *horai.TaskState) bool { return s.RunStartedAt != 0 })
	require.Equal(t, request.RunRequestID, executing.RunRequestID)
	require.Empty(t, executing.LastRequestID)
	require.Equal(t, horai.TaskStatusRunning, executing.Status)

	_, err = ctl.RequestRun(t.Context(), controlJob, request.ConfigRevision)
	require.ErrorIs(t, err, horai.ErrRunInProgress)
	require.NotErrorIs(t, err, horai.ErrRunPending)

	f.finish(t, pending.RequestID, horai.TaskStatusActive, a, b)
}

func (f controlFixture) request(t *testing.T, id string) *horai.TaskState {
	t.Helper()

	state := f.client.call(t, "request", id).State
	require.NotNil(t, state)
	require.NotEmpty(t, state.RunRequestID)
	require.NotZero(t, state.RunRequestedAt)
	require.Zero(t, state.RunStartedAt)
	require.Empty(t, state.LastRequestID)

	return state
}

func (f controlFixture) finish(t *testing.T, requestID string, status horai.TaskStatus, workers ...*controlProcess) *horai.TaskState {
	t.Helper()

	for _, worker := range workers {
		worker.signal(t, "finish")
	}

	state := f.awaitState(t, controlJob, func(s *horai.TaskState) bool { return s.LastRequestID == requestID })
	require.Equal(t, status, state.Status)
	require.Zero(t, state.RunStartedAt)
	require.Empty(t, state.RunRequestID)
	require.Zero(t, state.RunRequestedAt)

	var runs []task.Run

	for _, worker := range workers {
		worker.stop(t)
		runs = append(runs, worker.invocations(t)...)
	}

	require.Len(t, runs, 1)
	run := runs[0]
	require.Equal(t, requestID, run.RequestID)
	require.Equal(t, task.RunTriggerManual, run.Trigger)
	require.Equal(t, state.LastRunID, run.ID)

	var history []*horai.TaskHistory

	for entry, err := range f.store.History(t.Context(), controlJob) {
		require.NoError(t, err)

		history = append(history, entry)
	}

	require.Len(t, history, 1)
	require.True(t, history[0].Success)
	require.Equal(t, run.ID, history[0].RunID)
	require.Equal(t, task.RunTriggerManual, history[0].Trigger)
	require.Equal(t, requestID, history[0].RequestID)

	return state
}

func controlPriority(t *testing.T, f controlFixture, schedule string, runAt time.Time, hook string, status horai.TaskStatus, claimedBefore bool) {
	t.Helper()

	// Register both workers before the occurrence becomes due. Hold a's
	// stale write while the controller accepts the request. Keep a in the
	// hook until the stale write has lost and b has entered the function.
	due := controlLastActivation
	if schedule == controlHourly {
		due = f.base.Now.Add(time.Hour)
	}

	a := f.worker(t, controlChildSpec{WorkerID: "a", Schedule: schedule, RunAt: runAt, Hook: hook, AdvanceTo: due})
	a.wait(t, "running")
	b := f.worker(t, controlChildSpec{WorkerID: "b", Schedule: schedule, RunAt: runAt, HoldStart: true, AdvanceTo: due})
	b.wait(t, "registered")

	if hook == "skip" {
		require.True(t, f.client.call(t, "skip", controlJob).State.SkipNextRun)
	}

	a.signal(t, "advance")
	a.wait(t, controlBeforeDue)
	request := f.request(t, controlJob)

	startRequest := func() {
		b.signal(t, "advance")
		b.wait(t, "advanced")
		b.signal(t, "start")
		b.wait(t, "invoked")
	}
	if claimedBefore {
		startRequest()
	}

	a.signal(t, "write")
	lost := a.result(t, controlAfterWrite)
	require.Empty(t, lost.Error)
	require.True(t, lost.Conflict, "the stale scheduled write won")
	pending := f.state(t, controlJob)
	require.Equal(t, request.RunRequestID, pending.RunRequestID)
	require.Equal(t, hook == "skip", pending.SkipNextRun)

	if claimedBefore {
		require.NotZero(t, pending.RunStartedAt)
	} else {
		require.Zero(t, pending.RunStartedAt)
		startRequest()
	}

	a.signal(t, "resume-dispatch")

	state := f.finish(t, request.RunRequestID, status, a, b)
	require.Empty(t, a.invocations(t))
	require.Equal(t, hook == "skip", state.SkipNextRun)
}

func controlChangedOccurrence(t *testing.T, f controlFixture) {
	t.Helper()

	old := f.base.Now.Add(time.Hour)
	changed := old.Add(time.Hour)

	a := f.worker(t, controlChildSpec{WorkerID: "a", RunAt: old, Hook: "requested"})
	a.wait(t, "running")
	request := f.request(t, controlJob)
	a.wait(t, controlBeforeDue)

	b := f.worker(t, controlChildSpec{WorkerID: "b", RunAt: changed, HoldStart: true})
	b.wait(t, "registered")
	pending := f.state(t, controlJob)
	require.Equal(t, changed.Unix(), pending.RunAt)
	require.Equal(t, request.RunRequestID, pending.RunRequestID)
	require.Zero(t, pending.RunStartedAt)

	// Release the old claim with the new occurrence still unclaimed, so
	// occurrence identity is what prevents the write.
	a.signal(t, "write")
	lost := a.result(t, controlAfterWrite)
	require.Empty(t, lost.Error)
	require.True(t, lost.Conflict, "the old occurrence was claimed")
	b.signal(t, "start")
	b.wait(t, "invoked")

	state := f.finish(t, request.RunRequestID, horai.TaskStatusCompleted, a, b)
	require.Empty(t, a.invocations(t))
	require.Equal(t, changed.Unix(), state.RunAt)
}

func controlRecover(t *testing.T, f controlFixture, schedule string, paused bool, final horai.TaskStatus) {
	t.Helper()

	a := f.worker(t, controlChildSpec{
		WorkerID: "a", Schedule: schedule, Hook: "claimed", HoldStart: true, AdvanceTo: controlLastActivation,
	})
	a.wait(t, "registered")

	want := horai.TaskStatusActive
	if paused {
		want = horai.TaskStatusPaused
		require.Equal(t, want, f.client.call(t, "pause", controlJob).State.Status)
	}

	request := f.request(t, controlJob)
	if schedule == controlLastCron {
		require.Equal(t, controlLastActivation.Unix(), request.NextRunAt)
	}

	a.signal(t, "advance")
	a.wait(t, "advanced")
	a.signal(t, "start")
	claim := a.result(t, controlAfterWrite)
	require.Empty(t, claim.Error)
	require.False(t, claim.Conflict)

	claimed := f.state(t, controlJob)
	require.Equal(t, controlLastActivation.Unix(), claimed.RunStartedAt)
	require.Greater(t, claimed.RunLeaseUntil, claimed.RunStartedAt)
	require.Equal(t, claimed.LastRunID, claimed.RunLeaseID)
	require.Equal(t, request.RunRequestID, claimed.RunRequestID)
	require.Empty(t, claimed.LastRequestID)

	if paused {
		require.Equal(t, want, claimed.Status)
	} else {
		require.Equal(t, horai.TaskStatusRunning, claimed.Status)
	}

	leaseEnd := time.Unix(claimed.RunLeaseUntil, 0).UTC()
	b := f.worker(t, controlChildSpec{
		WorkerID: "b", Schedule: schedule, Hook: "requested", Now: leaseEnd, AdvanceTo: leaseEnd.Add(time.Second),
	})
	b.wait(t, "running")
	a.kill(t)
	require.Empty(t, a.invocations(t))
	atExpiry := f.state(t, controlJob)
	require.Equal(t, claimed.LastRunID, atExpiry.LastRunID)
	require.Equal(t, claimed.RunStartedAt, atExpiry.RunStartedAt)
	require.Empty(t, atExpiry.LastRequestID)

	b.signal(t, "advance")
	b.wait(t, controlBeforeDue)
	recovered := f.state(t, controlJob)
	require.Equal(t, want, recovered.Status)
	require.Equal(t, request.RunRequestID, recovered.RunRequestID)
	require.Equal(t, request.RunRequestedAt, recovered.RunRequestedAt)
	require.Equal(t, request.NextRunAt, recovered.NextRunAt)
	require.Zero(t, recovered.RunStartedAt)
	require.Zero(t, recovered.RunLeaseUntil)
	require.Empty(t, recovered.RunLeaseID)
	require.Empty(t, recovered.LastRequestID)
	require.EqualValues(t, 1, recovered.Failures)

	b.signal(t, "write")
	b.wait(t, "invoked")
	retried := f.state(t, controlJob)
	require.Greater(t, retried.RunStartedAt, claimed.RunLeaseUntil)
	require.NotEqual(t, claimed.LastRunID, retried.LastRunID)
	require.Equal(t, request.RunRequestID, retried.RunRequestID)
	require.Empty(t, retried.LastRequestID)
	f.finish(t, request.RunRequestID, final, b)
}

func controlDuplicateID(t *testing.T, f controlFixture) {
	t.Helper()
	a := f.worker(t, controlChildSpec{WorkerID: "a", Schedule: controlHourly})
	a.wait(t, "running")
	request := f.request(t, controlJob)
	a.wait(t, "invoked")
	inFlight := f.state(t, controlJob)

	b := f.worker(t, controlChildSpec{WorkerID: "b", Schedule: controlHourly})
	b.wait(t, "running")
	duplicate := f.worker(t, controlChildSpec{WorkerID: "a", Duplicate: true})
	duplicate.waitExit(t)
	require.NoError(t, duplicate.err)
	require.Empty(t, duplicate.invocations(t))

	state := f.state(t, controlJob)
	require.Equal(t, inFlight.LastRunID, state.LastRunID)
	require.Equal(t, inFlight.RunStartedAt, state.RunStartedAt)
	require.Equal(t, inFlight.RunLeaseID, state.RunLeaseID)
	require.Equal(t, request.RunRequestID, state.RunRequestID)
	require.Empty(t, state.LastRequestID)
	f.finish(t, request.RunRequestID, horai.TaskStatusActive, a, b)
}

func controlScheduleRevision(t *testing.T, f controlFixture) {
	t.Helper()

	const overrideA = "@every 2h"

	const overrideB = "@every 3h"

	a := f.worker(t, controlChildSpec{WorkerID: "a", Schedule: controlHourly})
	a.wait(t, "running")
	before := f.state(t, controlJob)
	require.Positive(t, before.ConfigRevision)
	b := f.worker(t, controlChildSpec{
		WorkerID: "b", Schedule: controlHourly, Hook: "schedule", Override: overrideB, Expected: before.ConfigRevision,
	})
	b.wait(t, "running")

	b.signal(t, "set-schedule")
	b.wait(t, controlBeforeDue)

	// The worker has already read the same revision and is poised to
	// write. Commit the controller call, then let the worker try its CAS.
	require.NoError(t, f.client.input.Encode(controlCommand{
		Operation: "schedule", ID: controlJob, Schedule: overrideA, Expected: before.ConfigRevision,
	}))
	winner := f.client.receive(t)
	require.Empty(t, winner.Error)
	require.False(t, winner.Conflict)
	require.Equal(t, overrideA, winner.State.Schedule)
	b.signal(t, "write")
	loser := b.result(t, "schedule-result")
	require.True(t, loser.Conflict, "second SetSchedule error: %s", loser.Error)
	require.Nil(t, loser.State)

	for _, worker := range []*controlProcess{a, b} {
		worker.stop(t)
		require.Empty(t, worker.invocations(t))
	}

	for _, id := range []string{"a", "b"} {
		worker := f.worker(t, controlChildSpec{WorkerID: id, Schedule: controlHourly})
		worker.wait(t, "running")
		worker.stop(t)
		require.Empty(t, worker.invocations(t))
	}

	state := f.state(t, controlJob)
	require.Equal(t, winner.State.Schedule, state.Schedule)
	require.Equal(t, controlHourly, state.DeclaredSchedule)
	require.Equal(t, before.ConfigRevision+1, state.ConfigRevision)
	require.Equal(t, winner.State.NextRunAt, state.NextRunAt)
}

func controlInstanceStatus(t *testing.T, f controlFixture) {
	t.Helper()

	a := f.worker(t, controlChildSpec{WorkerID: "a", TaskID: "a-job", Schedule: controlHourly})
	a.wait(t, "running")

	later := f.base.Now.Add(2 * time.Second)
	b := f.worker(t, controlChildSpec{
		WorkerID: "b", TaskID: "b-job", Schedule: controlHourly, AdvanceTo: later,
	})
	b.wait(t, "running")
	requestA := f.request(t, "a-job")
	requestB := f.request(t, "b-job")
	a.wait(t, "invoked")
	b.wait(t, "invoked")

	states := f.client.awaitInstances(t, func(states []*horai.InstanceState) bool {
		return len(states) == 2 && states[0].ExecutingTasks == 1 && states[1].ExecutingTasks == 1
	})
	require.Equal(t, []string{"a", "b"}, []string{states[0].ID, states[1].ID})

	for _, state := range states {
		require.True(t, state.Alive(f.base.Now))
		require.True(t, state.Running)
		require.True(t, state.Leader)
		require.True(t, state.Ready)
		require.EqualValues(t, 1, state.RegisteredTasks)
		require.EqualValues(t, -1, state.AvailableSlots)
		require.EqualValues(t, -1, state.AvailableHighPrioritySlots)
		require.Equal(t, f.base.Now.Add(3*controlHeartbeat).Unix(), state.ExpiresAt)
	}

	best := *states[0]
	best.ExecutingTasks = 2
	require.Equal(t, best, reduceControlStatus(states, f.base.Now), "heartbeat ties select the smaller ID")

	a.kill(t)
	require.Len(t, a.invocations(t), 1)
	require.Equal(t, requestA.RunRequestID, a.invocations(t)[0].RequestID)
	b.signal(t, "advance")
	states = f.client.awaitInstances(t, func(states []*horai.InstanceState) bool {
		return len(states) == 2 && states[1].HeartbeatAt == later.Unix()
	})

	best = *states[1]
	best.ExecutingTasks = 2
	expiry := time.Unix(states[0].ExpiresAt, 0)
	require.Equal(t, best, reduceControlStatus(states, expiry), "the newer heartbeat wins while both records are alive")
	// Use the same status records to exercise the leader preference and
	// fallback for a deployment with leader election.
	follower := *states[1]
	follower.Leader = false
	leader := *states[0]
	leader.ExecutingTasks = 2
	require.Equal(t, leader, reduceControlStatus([]*horai.InstanceState{states[0], &follower}, expiry))
	nonLeader := *states[0]
	nonLeader.Leader = false
	reducedFollower := follower
	reducedFollower.ExecutingTasks = 2
	require.Equal(t, reducedFollower, reduceControlStatus([]*horai.InstanceState{&nonLeader, &follower}, expiry))

	require.Equal(t, *states[1], reduceControlStatus(states, expiry.Add(time.Second)))
	b.kill(t)
	require.Len(t, b.invocations(t), 1)
	require.Equal(t, requestB.RunRequestID, b.invocations(t)[0].RequestID)
	states = f.client.call(t, "instances", "").Instances
	require.Len(t, states, 2)
	require.Equal(t, horai.InstanceState{}, reduceControlStatus(states, time.Unix(states[1].ExpiresAt+1, 0)))
}

func reduceControlStatus(states []*horai.InstanceState, now time.Time) horai.InstanceState {
	var (
		winner    *horai.InstanceState
		executing int32
	)

	for _, state := range states {
		if !state.Alive(now) {
			continue
		}

		executing += state.ExecutingTasks
		if winner == nil || state.Leader && !winner.Leader ||
			state.Leader == winner.Leader && (state.HeartbeatAt > winner.HeartbeatAt ||
				state.HeartbeatAt == winner.HeartbeatAt && state.ID < winner.ID) {
			winner = state
		}
	}

	if winner == nil {
		return horai.InstanceState{}
	}

	reduced := *winner
	reduced.ExecutingTasks = executing

	return reduced
}
