# control

```go
import "github.com/altessa-s/go-horai/control"
```

Manages stored tasks and reads scheduler instance status from a process that runs no scheduler. A `Controller` works over a
`horai.ControlStore`, so a backend without that port cannot be passed. It holds no task functions, starts no goroutines and has no
lifecycle.

```go
ctl, err := control.New(store, control.WithClock(clock), control.WithLogger(logger))

state, err := ctl.Pause(ctx, "report", expected) // expected is the ConfigRevision the caller read; zero skips the check
```

`New` accepts `WithClock(horai.Clock)` and `WithLogger(*slog.Logger)`; both are generated from a private options struct.

## Operations

`Pause`, `Resume`, `Disable`, `Enable`, `SkipNextRun`, `SetSchedule`, `ResetSchedule` and `RequestRun` take a task ID and `expected`.
`Instances` takes none. Each operation returns its own snapshot of the record it wrote, with `Revision` set to the fenced revision
plus one; the record is not read again, so another writer's later change never shows up in it.

Every operation is a read-modify-write loop over `GetTask` and `ReplaceTaskIf` fenced on the state it read, retried up to
`MaxUpdateAttempts` times:

1. A missing task is `horai.ErrTaskNotFound`.
2. A nonzero `expected` that differs from the stored `ConfigRevision` is `horai.ErrRevisionConflict`.
3. The state rule of the operation runs on the record just read, whether or not `expected` is zero. A refusal writes nothing.
4. The fenced write commits the revision check, the state rule and the change against one record version.

The run protocol changes a task's status without changing `ConfigRevision`, so a check made by the caller before the call would race
with it, even one guarded by `expected`.

## Failure classes

| Error | Meaning |
| --- | --- |
| `horai.ErrTaskNotFound` | No such task. |
| `horai.ErrRevisionConflict` | The precondition is false. Retrying with the same `expected` cannot succeed. |
| `horai.ErrInvalidTransition` | The task state refuses the operation. The error also matches the specific sentinel below. |
| `schedule.ErrInvalid` | `SetSchedule` got a spec that does not parse or has no future activation. It is checked before any read. |
| `control.ErrStoredScheduleInvalid` | The schedule stored on the task (effective, for `Resume` and `Enable`; declared, for `ResetSchedule`) does not parse. A fault of the stored data, not of the argument; nothing is written. |
| `horai.ErrConcurrentUpdate` | Other writes kept winning for `MaxUpdateAttempts` rounds. Nothing was decided about the precondition; a retry is safe. |

A backend limit such as `sqldb.ErrValueTooLong` surfaces from the write unchanged.

## Transition rules

Checks apply in the order listed, after the revision check. Every operation first refuses an unmanaged task with
`horai.ErrTaskUnmanaged`.

| Operation | Refused when | Effect |
| --- | --- | --- |
| `Pause` | completed, disabled, paused; allowed from active and running | Status paused. A run in flight finishes and keeps the status. |
| `Resume` | completed; not paused | Status active. Periodic: next activation after now, and a schedule with none completes the task. One-shot: `NextRunAt` kept, or now when it has passed. |
| `Disable` | completed; allowed from active, running, paused and disabled | Status disabled. A request that is accepted and not yet claimed is cleared. |
| `Enable` | completed; not disabled | As `Resume`. |
| `SkipNextRun` | completed | `SkipNextRun` set. |
| `SetSchedule` | completed; one-shot | Overrides the schedule, sets `NextRunAt` to the next activation, advances `ScheduleRevision`. Status unchanged. |
| `ResetSchedule` | completed; one-shot | Restores the declared schedule when overridden, completing the task when it has no future activation; otherwise changes no schedule field. |
| `RequestRun` | completed, disabled, unfinished run (`horai.ErrRunInProgress`), waiting request (`horai.ErrRunPending`), in that order | Returns the accepted ID in `RunRequestID`. A paused task accepts it. |

Use `errors.As` to read the waiting request's ID from `*horai.RunPendingError`. Both run refusals match
`horai.ErrTaskAlreadyDispatched` through `errors.Is`. Match the accepted or waiting ID against `horai.TaskHistory.RequestID`
to find the run in a history store that records request IDs.

The specific sentinels are `ErrTaskUnmanaged`, `ErrTaskCompleted`, `ErrTaskDisabled`, `ErrTaskPaused`, `ErrTaskNotPaused`,
`ErrTaskNotDisabled`, `ErrTaskOneShot`, `ErrRunInProgress` and `ErrRunPending`. Disabling a disabled task is accepted and counts as a
configuration write; every other repeated status transition (`Pause`, `Resume`, `Enable`) is refused. `SkipNextRun`, `SetSchedule` with
the text already effective and `ResetSchedule` on a task that is not overridden are accepted again and still advance `ConfigRevision`.

Every accepted operation except `RequestRun` advances `ConfigRevision` by one, whether or not the stored values change. `RequestRun`
leaves it alone, because a request to run is not configuration. `ConfigRevision` is never zero on read, so an etag derived from it is
never the "no check" value.

## Concurrency

- Two configuration writes with the same positive `expected`: when both pass their state rule on the record they read and neither
  exhausts its retries, exactly one is refused with `ErrRevisionConflict`, whether or not the changes carry equal values.
- Any other combination is decided by commit order: the call that commits second is evaluated against the record the first one wrote.
  A `RequestRun` committed before a configuration write with the same `expected` does not invalidate it, and a `Disable` then clears
  the request; a configuration write committed first makes `RequestRun` fail with `ErrRevisionConflict`.
- With `expected` zero there is no revision check: two `Pause` calls end with one success and one `ErrTaskPaused`, and two
  `SetSchedule` calls both apply, the later commit winning.

## Instance status

`Instances` returns every stored instance record ordered by ID, expired records included. Several live instances, each a leader, are
normal when no leader elector is configured, so the library returns the list and does not reduce it.

Recommended reduction for a reader that must show one status. It is deterministic and total:

1. Keep the records that are alive at the reader's clock (`InstanceState.Alive`).
2. If none is alive, the answer is "not running": every flag false, `ExecutingTasks` 0, both slot values 0.
3. Otherwise prefer records with `Leader` true; if none has it, keep all live records.
4. Among those, take the latest `HeartbeatAt`; break a tie by the smallest `ID`.
5. Report that record's flags and slot values unchanged, `-1` included. For the number of executing tasks, report the sum of
   `ExecutingTasks` over all live records.

`Example_instanceStatus` in this package implements the reduction.

Run unit tests with `go test ./control/`. They use the in-memory store and `horaitest.FaultControlStore` hooks to force the commit
order of concurrent writes.
