# go-horai

```go
import "github.com/altessa-s/go-horai/scheduler"
```

Durable periodic and one-shot scheduling with atomic occurrence claims, renewable leases, fenced management, and execution history.
The application owns backend clients and lifecycle. Register tasks before or after starting the scheduler. Call Stop to cancel and drain runs.

```go
store, err := memory.New()
if err != nil { return err }
engine, err := scheduler.New(store)
if err != nil { return err }
err = engine.Register(ctx, task.Config{
    ID: "refresh", Schedule: "@every 5m",
    Func: func(ctx context.Context) error { return refresh(ctx) },
})
if err != nil { return err }
return engine.Start(ctx)
```

## Registration

`Register` returns an error matching `horai.ErrTaskAlreadyRegistered` via `errors.Is` when the ID is already registered on that scheduler
instance. The original handler and persisted task are preserved.

Call `Register` with the same task ID on each replica and after restarts. Each scheduler installs its local handler and adopts the stored
task, preserving run history and any in-flight run. For periodic tasks, `RunOnStart` makes the task due immediately unless a run started
within the grace window. Configure the window with `scheduler.WithRunOnStartGrace`. The default is five minutes.

## Packages and modules

| Path | Responsibility | Module |
|---|---|---|
| horai | Entities, ownership contracts, clock and metrics ports | root |
| task | Registration contract and priorities | root |
| schedule | Six-field cron, descriptors and time zones | root |
| query | Typed filters; no text parser | root |
| scheduler | Lifecycle, dispatch, management, leases and recovery | root |
| control | Fenced task management, stored run requests and instance status | root |
| storage/memory | In-process reference persistence | root |
| storage/sqldb | PostgreSQL and MySQL/MariaDB over caller-owned database/sql | root |
| storage/redis | RedisJSON and RediSearch; Redis Stack required | storage/redis |
| storage/mongo | MongoDB atomic document operations | storage/mongo |
| storage/clickhouse | History-only persistence | storage/clickhouse |
| storage/storagetest, horaitest | Test contracts and fixtures | root |
| integration/docker | Server-backed contracts and end-to-end tests | integration/docker, test-only |

## Ownership

ClaimRun atomically verifies status, unfinished-run state, and occurrence identity. Renew and finish require the owning run ID.
Management and registration use revision fences, preserving concurrent execution. Recovery includes paused and disabled unfinished runs.
A restarted process with the same instance ID recovers its own abandoned runs before lease expiry; active local runs remain protected.
An abandoned run may execute again: task functions should tolerate retries after process failure. Stored data formats are not compatibility APIs.

## Control plane

Use [`control.Controller`](control/README.md) to manage persisted tasks from a process with no scheduler or task functions.
It requires the optional `horai.ControlStore` port, implemented by `storage/sqldb` and `storage/memory`. For separate processes,
use a shared SQL database. The controller supports pause, resume, disable, enable, skip-next-run, schedule overrides and run requests.
Pass the task's `ConfigRevision` to make a management write conditional. A stale revision returns `horai.ErrRevisionConflict`.
Pass zero to omit the revision check. A schedule override survives worker restarts and registration until reset.

`RequestRun` accepts one pending request per active or paused task with no unfinished run. The accepted snapshot exposes
the ID in `RunRequestID`. A repeat call returns a `*horai.RunPendingError` carrying the waiting request's ID, or
`horai.ErrRunInProgress` if a run has started and is unfinished. An eligible worker that registered the task gives the request
priority over scheduled dispatch and skip. The ID stays in `RunRequestID` until the worker confirms the finish and moves it
to `LastRequestID`.
A worker that dies before confirming the finish can leave the request to be retried after its run lease expires. Task functions
can read the stable request ID with `task.RunFromContext` and use it to deduplicate effects across attempts.

When history recording succeeds, `storage/memory` and `storage/sqldb` preserve the `MANUAL` trigger and the corresponding
`TaskHistory.RequestID`. The selected history store determines which fields are available, including when task state and history use
separate stores. ClickHouse, MongoDB and Redis history entries return an unspecified trigger and an empty request ID.
To read the latest run for each task on a page, type-assert the selected history store to `horai.LatestHistoryReader` and pass
the page's task IDs to `LatestHistory`. If the store lacks that port, call `ListHistory` for each task with
`horai.HistoryPage{Limit: 1}`.

`Controller.Instances` returns scheduler heartbeat records ordered by ID, including records that have expired. Each record
reports running, leadership and readiness flags, registered and executing task counts, and available slots. For one combined
status, keep the records for which `InstanceState.Alive` is true. Prefer a leader, then the latest heartbeat, then the smallest
ID. Use that instance's flags and slot values unchanged, including `-1`, and sum executing tasks across all live instances.
With no live instance, all flags are false and counts and slots are zero.

Give each scheduler process a distinct instance ID. Reuse an ID only after its predecessor has stopped and drained. A live
heartbeat record causes a duplicate start to fail with `horai.ErrInstanceIDInUse`. After a crash, the record remains live
until its expiry, which is three heartbeat intervals from its last update.

Roll out the control plane in this order.

1. Upgrade the database schema with `EnsureSchema`.
2. Upgrade every task-record writer, including all schedulers and any process using scheduler management methods.
3. Enable controller writes only after every writer has been upgraded. The library cannot detect older writers.

## Queries and observability

Filters use a bounded AST with string, int64 and boolean values. Lists return typed cursors. The application handles transport signing.
SQL and MongoDB translate filters to backend predicates. Redis pushes exact numeric conjuncts and evaluates the complete filter for parity.
Clock and Metrics are owned ports. Factories, gRPC, CEL, OpenTelemetry, health integration, and environment configuration stay outside the library.

## Development

Dependencies point inward: the domain owns ports, the scheduler orchestrates them,
and storage adapters implement them. The application owns configuration and startup.
See [Docker tests](integration/docker/README.md) for backend verification.
The proof command is `make vet && make lint && make test-all && make test-integration && make test-integration-docker && make generate`.
