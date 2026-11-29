# scheduler

`Register` installs a handler on this scheduler instance and adopts any task already persisted under its ID.
A repeated registration on the same instance returns `horai.ErrTaskAlreadyRegistered`.
`RunOnStart` honors the same grace window for persisted periodic tasks, including runs that are still in flight.

Start the engine to dispatch tasks. Stop cancels and drains executions.
Run IDs combine instance identity and random bytes. Leases are renewed until finalization ends.
Recovery queries all unfinished runs, including paused and disabled tasks, and resets only abandoned runs using revision fences.

Static concurrency is bounded by `MaxConcurrentTasks` (1,048,576); zero means unlimited. Default reserved slots are clamped to max minus one,
leaving shared capacity for Normal and Low tasks. An explicitly reserved count at or above a positive maximum is invalid.
Unregister deletes the task first and treats history deletion as best effort: a history failure is logged and retention may clean it later.
Timing and multi-engine integration tests use `testing/synctest` in the unit suite; there is no separate in-process integration-tag suite.

## Stored run requests and instance status

With a store implementing `horai.ControlStore`, each eligible tick scans stored run requests before scheduled work.
A request takes precedence over that task's scheduled occurrence and pending skip. Requests can run paused tasks.
A request for a disabled or completed task is discarded. A request for a task without a matching local registration
stays available for another worker. If a claimed request is abandoned, recovery keeps its ID and retries it.
Use `Controller.RequestRun` to create a stored request and `task.RunFromContext` to read its stable request ID for idempotency.

`Trigger` requires a running, ready scheduler and a local registration. It dispatches locally with a `MANUAL`
trigger and an empty request ID. It refuses paused, disabled and completed tasks, and returns
`horai.ErrTaskAlreadyDispatched` when it reads a stored request or finds a local dispatch already queued or running.
Dynamic admission can return `horai.ErrConcurrencyLimit` immediately. A stored request accepted concurrently with
`Trigger` is separate from the local dispatch, and both can execute if their claims succeed.

For periodic tasks, registration updates `DeclaredSchedule`. A stored override keeps its effective schedule across
restarts. An existing task with an unchanged effective schedule can reattach its handler after the final
activation, including for recovery of a stored request. Registration preserves a pending skip. History stores that
support trigger and request ID fields record both. The task's `LastError` records its latest error even when history is disabled.

`Start` claims the instance ID before loading tasks. Give each live scheduler a distinct ID and wait for the previous
scheduler to drain before reusing it. The claim records `Running` as false during startup, and a successful
start prompts the heartbeat to refresh the record. `WithHeartbeatInterval` sets the publish interval (five seconds by default).
The heartbeat uses the latest completed leadership, readiness and dynamic limit samples. Both leaders and
followers sample readiness on ticks, independently of heartbeat publication.
The heartbeat continues during shutdown with `Running` false until the drain finishes. The scheduler then stops
publishing and deletes the record. `ExecutingTasks` counts functions currently being invoked, including critical tasks.
