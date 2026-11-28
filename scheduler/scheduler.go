// Copyright 2021-2026 ALTESSA SOLUTIONS INC.
// Use of this source code is governed by the MIT license that can be found in
// the LICENSE file.

package scheduler

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/altessa-s/go-atlas-core/types/nilcheck"

	"github.com/altessa-s/go-horai/schedule"

	coreerrs "github.com/altessa-s/go-atlas-core/errors"
	horai "github.com/altessa-s/go-horai"
	schedtask "github.com/altessa-s/go-horai/task"
)

// Scheduler manages periodic and one-shot task execution with persistent state.
// It provides task registration, status tracking, pause/resume/disable
// capabilities, execution history recording, and stale-task recovery.
//
// Each registered task runs in its own goroutine; the number of concurrent
// executions is governed by either a static limit ([WithMaxConcurrentTasks])
// or a dynamic limit function ([WithConcurrencyLimit]). Long-running tasks
// do not block other tasks from being dispatched.
//
// Priority levels control dispatch order when concurrency is contended:
//   - [schedtask.PriorityCritical]: bypass all concurrency limits, execute immediately
//   - [schedtask.PriorityHigh]: use reserved slots + shared pool
//   - [schedtask.PriorityNormal]: use shared pool only (default)
//   - [schedtask.PriorityLow]: execute only when no higher-priority tasks are waiting
//
// For distributed environments, use [WithLeaderElector] to ensure only the
// leader node executes tasks.
//
// All exported methods are safe for concurrent use.
type Scheduler struct {
	storage horai.Store
	control horai.ControlStore
	history horai.HistoryStore // storage unless WithHistoryStore is set
	opts    *options
	logger  *slog.Logger

	mu    sync.RWMutex
	tasks map[string]*registeredTask

	isRunning     atomic.Bool
	stopCtx       context.Context
	stopCtxCancel context.CancelFunc
	wg            sync.WaitGroup

	// leaderElector provides distributed leader election support.
	// If set, tasks only execute when this node is the leader.
	leaderElector horai.LeaderElector

	// readiness is evaluated at the start of each tick. When non-nil and
	// returning false, the tick is skipped — the loop keeps running but no
	// tasks are dispatched. See [WithReadiness].
	readiness         func() bool
	readinessSampling atomic.Bool
	ready             atomic.Bool

	// metrics observes scheduler activity through the consumer-owned port.
	metrics       horai.Metrics
	registration  [64]sync.Mutex
	lifecycle     sync.Mutex
	starting      bool
	stopping      bool
	stopped       chan struct{}
	stopHeartbeat func()
	executions    atomic.Int32
	invocations   atomic.Int32

	// liveRuns holds the IDs of the runs this instance is executing right now,
	// from just before the claim until executeTask returns. Stale recovery uses
	// it to tell a live run of this instance from one it abandoned.
	slots    slotStrategy
	liveRuns sync.Map // map[string]struct{}
}

// registeredTask holds the runtime state of a registered task.
type registeredTask struct {
	config schedtask.Config
	parsed schedule.Schedule

	// dispatched is true from the moment a dispatch goroutine is spawned until
	// that goroutine returns. It covers the queued-but-not-yet-started window
	// that running does not: in static semaphore mode a dispatched goroutine
	// blocks on the semaphore before reaching executeTask, so without this flag
	// every subsequent tick would spawn another goroutine for the same task and
	// the blocked set would grow without bound.
	dispatched atomic.Bool

	// running guards the claim, invocation and result writes.
	running atomic.Bool
}

// claim reserves the single in-flight dispatch slot for the task. It returns
// false when a dispatch is already queued or running, in which case the caller
// must not spawn a goroutine.
func (t *registeredTask) claim() bool { return t.dispatched.CompareAndSwap(false, true) }

// matches reports whether state is the occurrence this registration was made
// for: the same kind of task and, for a one-shot task, the same RunAt. Another
// scheduler instance can register the same ID for a different occurrence.
// The locally registered function must only run for its own occurrence.
func (t *registeredTask) matches(state *horai.TaskState) bool {
	oneShot := !t.config.RunAt.IsZero()
	if oneShot != state.OneShot {
		return false
	}

	return !oneShot || t.config.RunAt.Unix() == state.RunAt
}

// release frees the dispatch slot reserved by claim.
func (t *registeredTask) release() { t.dispatched.Store(false) }

// pendingTask holds task info for priority sorting.
type pendingTask struct {
	task    *registeredTask
	state   *horai.TaskState
	trigger schedtask.RunTrigger
}

// New creates a new [Scheduler] backed by the provided [horai.Store] implementation.
// The scheduler is created in a stopped state; call [Scheduler.Start] to begin
// the main loop and [Scheduler.Stop] to shut it down gracefully.
//
// When [WithConcurrencyLimit] is provided, the scheduler operates in dynamic
// concurrency mode and does not allocate semaphores. Otherwise, if
// [WithMaxConcurrentTasks] is positive, static semaphore-based concurrency
// limiting is used.
//
// Example:
//
//	s, err := scheduler.New(storage, scheduler.WithTickInterval(time.Second))
//	if err != nil { return err }
//	if err := s.Start(ctx); err != nil {
//	    log.Fatal(err)
//	}
func New(storage horai.Store, opts ...Option) (*Scheduler, error) {
	o := newOptions(opts...)
	if o.instanceID == "" {
		o.instanceID = generateID()
	}
	// Apply options over a default that preserves one shared slot at small limits.
	defaults := newOptions()
	if o.maxConcurrentTasks > 0 {
		defaults.reservedHighPrioritySlots = min(DefaultReservedHighPrioritySlots, o.maxConcurrentTasks-1)
	}

	for _, opt := range opts {
		opt(defaults)
	}

	o = defaults
	if o.instanceID == "" {
		o.instanceID = generateID()
	}

	if nilcheck.IsNil(storage) {
		return nil, fmt.Errorf("store: %w", coreerrs.ErrInvalidArgument)
	}

	if err := validateOptions(o); err != nil {
		return nil, err
	}

	if nilcheck.IsNil(o.clock) {
		o.clock = realClock{}
	}

	if nilcheck.IsNil(o.metrics) {
		o.metrics = noopMetrics{}
	}

	if o.logger == nil {
		o.logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}

	if nilcheck.IsNil(o.historyStore) {
		o.historyStore = storage
	}

	control, _ := storage.(horai.ControlStore)
	s := &Scheduler{
		storage:       storage,
		control:       control,
		history:       o.historyStore,
		opts:          o,
		logger:        o.logger,
		tasks:         make(map[string]*registeredTask),
		leaderElector: o.leaderElector,
		readiness:     o.readiness,
	}

	s.metrics = o.metrics
	s.slots = newSlots(o)

	return s, nil
}

// Start begins the scheduler's main loop. It loads existing task states from
// storage, recovers runs left unfinished by a previous crash — those owned by
// this instance ID ([WithInstanceID]) that are not executing, and those whose
// lease has expired — and starts the tick, cleanup, and stale-recovery
// loop. Runs still held by other live instances are left alone. With a
// [horai.ControlStore], Start claims the instance ID before reading any tasks
// and returns [horai.ErrInstanceIDInUse] if that ID has a live record.
//
// Start must be called exactly once. Calling Start on an already-running
// scheduler returns an error. The provided context bounds only the start (the
// initial load and recovery): a start whose context ends fails without
// starting, and its cancellation or deadline never stops a started scheduler,
// whose lifecycle keeps only the context's values and is ended by
// [Scheduler.Stop].
func (s *Scheduler) Start(ctx context.Context) error {
	if err := s.start(ctx); err != nil {
		return err
	}

	logAttrs := []any{
		slog.Duration("tick_interval", s.opts.tickInterval),
		slog.Duration("stale_task_timeout", s.opts.staleTaskTimeout),
	}
	switch {
	case s.opts.concurrencyLimit != nil:
		logAttrs = append(logAttrs,
			slog.String("concurrency_mode", "dynamic"),
			slog.Int("current_limit", s.opts.concurrencyLimit()),
			slog.Int("reserved_high_priority_slots", s.opts.reservedHighPrioritySlots))
	case s.opts.maxConcurrentTasks > 0:
		logAttrs = append(logAttrs,
			slog.Int("max_concurrent_tasks", s.opts.maxConcurrentTasks),
			slog.Int("reserved_high_priority_slots", s.opts.reservedHighPrioritySlots))
	default:
		logAttrs = append(logAttrs, slog.String("max_concurrent_tasks", "unlimited"))
	}

	if nilcheck.IsNotNil(s.leaderElector) {
		logAttrs = append(logAttrs, slog.String("leader_election", "enabled"))
	}

	if s.readiness != nil {
		logAttrs = append(logAttrs, slog.String("readiness_probe", "enabled"))
	}

	s.logger.InfoContext(ctx, "scheduler started", logAttrs...)

	return nil
}

func (s *Scheduler) start(ctx context.Context) error {
	s.lifecycle.Lock()
	if s.stopping {
		s.lifecycle.Unlock()
		return errors.New("scheduler has stopped")
	}

	if s.starting || s.isRunning.Load() {
		s.lifecycle.Unlock()
		return errors.New("scheduler already running")
	}

	// The lifecycle keeps ctx's values but not its cancellation or deadline:
	// ctx bounds only the start, and Stop ends the scheduler.
	s.stopCtx, s.stopCtxCancel = context.WithCancel(context.WithoutCancel(ctx))
	s.starting = true
	s.wg.Add(1)

	s.lifecycle.Unlock()
	defer s.wg.Done()

	var stopHeartbeat func()

	started := false
	defer func() {
		if !started {
			s.stopCtxCancel()

			if stopHeartbeat != nil {
				stopHeartbeat()
			}
		}

		s.lifecycle.Lock()
		s.starting = false
		s.lifecycle.Unlock()
	}()

	startCtx, startCancel := context.WithCancel(ctx)

	stopStart := context.AfterFunc(s.stopCtx, startCancel) //nolint:contextcheck // Bridge Stop cancellation into the caller-bounded startup context.
	defer stopStart()
	defer startCancel()

	if s.control != nil {
		var err error

		stopHeartbeat, err = s.startInstanceHeartbeat(startCtx, s.stopCtx)
		if err != nil {
			return coreerrs.WrapOperation(err, "claim scheduler instance")
		}
	}

	// Load existing tasks from storage
	if err := s.loadTasks(startCtx); err != nil {
		return coreerrs.WrapOperation(err, "load tasks")
	}

	// Recover any tasks left in Running status from a previous crash
	s.recoverStaleTasks(startCtx, true)

	// A start whose context ended (canceled or past its budget) does not
	// start the loops, whatever the storage made of the context.
	if err := startCtx.Err(); err != nil {
		return coreerrs.WrapOperation(err, "start scheduler")
	}

	s.lifecycle.Lock()
	if s.stopping {
		s.lifecycle.Unlock()
		return horai.ErrNotReady
	}

	s.stopHeartbeat = stopHeartbeat
	s.isRunning.Store(true)
	s.wg.Go(s.run)

	started = true
	s.lifecycle.Unlock()

	return nil
}

// Stop gracefully stops the scheduler by canceling the internal context and
// waiting for all in-flight task goroutines to finish. If the provided context
// expires before all tasks complete, Stop returns the context error and some
// tasks may still be running in the background. With a [horai.ControlStore],
// the heartbeat keeps the instance ID claimed until the drain ends, then
// stops before the instance record is deleted.
//
// Calling Stop on an already-stopped scheduler is a no-op and returns nil.
// Stop must be called after [Scheduler.Start].
func (s *Scheduler) Stop(ctx context.Context) error {
	s.lifecycle.Lock()
	if !s.starting && !s.isRunning.Load() && !s.stopping {
		s.lifecycle.Unlock()
		return nil
	}

	if !s.stopping {
		s.stopping = true
		s.isRunning.Store(false)
		s.stopCtxCancel()

		s.stopped = make(chan struct{})
		stopHeartbeat := s.stopHeartbeat

		go func() {
			s.wg.Wait()

			if stopHeartbeat != nil {
				stopHeartbeat()
			}

			close(s.stopped)
		}()
	}

	done := s.stopped
	s.lifecycle.Unlock()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// isLeader reports whether this scheduler instance is the elected leader.
// Always returns true when no [WithLeaderElector] option was provided.
// Safe for concurrent use.
func (s *Scheduler) isLeader() bool {
	if nilcheck.IsNil(s.leaderElector) {
		return true
	}

	return s.leaderElector.IsLeader()
}

// isReady reports whether the scheduler's readiness probe (if configured)
// returns true. When no [WithReadiness] was provided, isReady always
// returns true. Safe for concurrent use.
func (s *Scheduler) isReady() bool {
	if s.readiness == nil {
		return true
	}
	// Reentrant and concurrent observations use the last completed sample.
	// A readiness callback may inspect Status without recursively invoking itself.
	if !s.readinessSampling.CompareAndSwap(false, true) {
		return s.ready.Load()
	}
	defer s.readinessSampling.Store(false)

	ready := s.readiness()
	s.ready.Store(ready)

	return ready
}

// Status is one observation of lifecycle, readiness, leadership and slot availability.
type Status struct {
	Running, Leader, Ready                                   bool
	RunningTasks, AvailableSlots, AvailableHighPrioritySlots int
}

// Status reports current state. Consumer callbacks run without scheduler locks.
// Reentrant readiness observations use the last completed readiness sample.
func (s *Scheduler) Status() Status {
	running := s.isRunning.Load()
	count, available, high := s.slots.status()

	return Status{running, s.isLeader(), s.isReady(), count, available, high}
}
func (s *Scheduler) since(t time.Time) time.Duration { return s.opts.clock.Now().Sub(t) }
func (s *Scheduler) registrationLock(id string) *sync.Mutex {
	h := fnv.New32a()
	_, _ = h.Write([]byte(id))

	return &s.registration[h.Sum32()%uint32(len(s.registration))]
}
func generateID() string { b := make([]byte, 16); _, _ = rand.Read(b); return hex.EncodeToString(b) }
