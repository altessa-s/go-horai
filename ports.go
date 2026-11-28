// Copyright 2021-2026 ALTESSA SOLUTIONS INC.
// Use of this source code is governed by the MIT license that can be found in
// the LICENSE file.

package horai

import (
	"context"
	"iter"
	"time"

	"github.com/altessa-s/go-horai/query"
	"github.com/altessa-s/go-horai/task"
)

// TaskStore owns registration and fenced management writes. Reads return independent copies.
// DeleteTask deletes history before the task, leaving the task retryable on cleanup failure.
type TaskStore interface {
	GetTask(context.Context, string) (*TaskState, error)
	// CreateTask atomically inserts state if its ID is absent. It returns
	// (false, nil) when that ID exists and leaves the existing task unchanged.
	CreateTask(context.Context, *TaskState) (bool, error)
	ReplaceTaskIf(context.Context, *TaskState, TaskFence) (bool, error)
	DeleteTask(context.Context, string) error
	Tasks(context.Context) iter.Seq2[*TaskState, error]
}

// RunStore atomically owns execution transitions. Every write increments Revision.
// ClaimRun requires an active task with no unfinished run and matching NextRunAt and RunAt.
// Claims must pass RunClaim.Validate before any write. RenewRun and FinishRun require a
// nonempty matching LastRunID and nonzero RunStartedAt, regardless of status.
// FinishRun preserves concurrent configuration and management changes. A matching one-shot
// occurrence completes regardless of status; otherwise running becomes active. NextRunAt
// changes only for an unchanged periodic schedule; a zero result completes that schedule.
// Finishing clears the lease and start,
// updates LastRunAt and UpdatedAt, and resets failures on success or increments on failure.
type RunStore interface {
	DueTasks(context.Context, int64) iter.Seq2[*TaskState, error]
	// UnfinishedRuns returns every claimed unfinished run, including paused and disabled
	// tasks. Persistent backends must use an index independent of status. The engine alone
	// decides whether the lease and process-local ownership allow a fenced reset.
	UnfinishedRuns(context.Context) iter.Seq2[*TaskState, error]
	ClaimRun(context.Context, string, RunClaim) (bool, error)
	RenewRun(context.Context, string, string, int64) (bool, error)
	FinishRun(context.Context, string, string, RunResult) (bool, error)
}

// TaskLister returns ID-ascending pages with one lookahead item.
type TaskLister interface {
	ListTasks(context.Context, TaskPage, query.Expr) ([]*TaskState, error)
}

// HistoryStore persists execution records. Cleanup uses a strict ended-before cutoff.
type HistoryStore interface {
	AddHistory(context.Context, *TaskHistory) error
	History(context.Context, string) iter.Seq2[*TaskHistory, error]
	ListHistory(context.Context, string, HistoryPage, query.Expr) ([]*TaskHistory, error)
	CleanupHistory(context.Context, int64) error
	DeleteHistory(context.Context, string) error
}

// Store is the complete task persistence contract.
type Store interface {
	TaskStore
	RunStore
	TaskLister
	HistoryStore
}

// RunRequestStore finds and claims stored run requests.
type RunRequestStore interface {
	// RequestedRuns returns tasks with a nonempty RunRequestID and no unfinished run,
	// ordered by ID regardless of status.
	RequestedRuns(context.Context) iter.Seq2[*TaskState, error]
	// ClaimRequestedRun validates the claim and atomically checks the request ID, task kind and occurrence.
	// Only active or paused tasks without an unfinished run qualify. An active task becomes running,
	// a paused task stays paused, and the request remains stored until finish.
	ClaimRequestedRun(context.Context, string, RequestedRunClaim) (bool, error)
}

// InstanceStore persists scheduler instance status. Reads return independent copies.
type InstanceStore interface {
	// ClaimInstance stores state atomically if its ID is absent or its stored expiry is strictly before now.
	// It returns false and leaves the existing record unchanged while that record is live.
	ClaimInstance(ctx context.Context, state *InstanceState, now int64) (bool, error)
	// PutInstance upserts the record of an instance that claimed its ID.
	PutInstance(context.Context, *InstanceState) error
	// Instances returns all stored records ordered by ID, including expired records.
	Instances(context.Context) iter.Seq2[*InstanceState, error]
	// DeleteInstance deletes the record for an ID, if present.
	DeleteInstance(context.Context, string) error
	// DeleteExpiredInstances deletes records whose expiry is strictly before the cutoff.
	DeleteExpiredInstances(context.Context, int64) error
}

// ControlStore is the optional storage port for runtime configuration, stored run requests and instance status.
//
// A control backend persists the control fields of [TaskState] and [TaskHistory] and normalizes
// ConfigRevision to at least one on reads, creates and replacements. Scheduled claims refuse tasks
// with a nonempty RunRequestID. Finish stores the last error, copies a nonempty RunRequestID to
// LastRequestID and clears RunRequestID and RunRequestedAt. It advances or exhausts a periodic
// schedule only when both the schedule text and revision still match. Claims, renewals and finishes
// leave both configuration revisions intact.
type ControlStore interface {
	TaskStore
	RunRequestStore
	InstanceStore
}

// LatestHistoryReader optionally reads the latest entry for each task in one call.
// Latest means greatest StartedAt, with greatest ID breaking ties. Tasks without entries
// are absent from the result. More than [MaxStorePageLimit] IDs returns [ErrInvalidArgument].
type LatestHistoryReader interface {
	LatestHistory(ctx context.Context, taskIDs []string) (map[string]*TaskHistory, error)
}

// TaskCursor identifies the last task returned.
type TaskCursor struct{ AfterID string }

// HistoryCursor identifies the last history item in descending timestamp and ID order.
type HistoryCursor struct {
	AfterStartedAt int64
	AfterID        string
}

// TaskPage selects an ID-ascending page, plus one lookahead item.
// Limit must be in [1, MaxStorePageLimit]; stores otherwise return ErrInvalidArgument.
type TaskPage struct {
	AfterID string
	Limit   int64
}

// HistoryPage selects a descending history page, plus one lookahead item.
// Limit must be in [1, MaxStorePageLimit]; stores otherwise return ErrInvalidArgument.
type HistoryPage struct {
	AfterStartedAt int64
	AfterID        string
	Limit          int64
}

// Clock supplies the engine's timestamps. It must advance with real time:
// scheduler waits use standard timers. Tests may virtualize both with testing/synctest.
type Clock interface{ Now() time.Time }

// ReadinessFunc gates execution without stopping lifecycle processing.
type ReadinessFunc func() bool

// Metrics receives execution observations. Implementations must be concurrency safe.
type Metrics interface {
	TaskDispatched(string, task.Priority)
	TaskFinished(string, task.Priority, time.Duration, error)
	TaskSkipped(string)
	DispatchLag(string, time.Duration)
	StaleRecovered()
	TickDone(time.Duration)
	RunningChanged(int)
	RegisteredChanged(int)
	StorageError(string)
}
