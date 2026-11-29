# docker

Run `make test-integration-docker` from the root. Docker tests fail on unavailable infrastructure; they never silently skip.
Each contract receives an isolated database, key prefix, or table namespace. Containers are test-owned and terminated on cleanup.

`TestControlProcesses` uses PostgreSQL 17 and MySQL 8.4. It re-executes the test binary to run two scheduler workers with
distinct instance IDs and dispatch enabled, plus a process that uses `control.Controller` over the same `horai.ControlStore`.
File barriers in `horaitest.FaultControlStore` place writes on either side of claims and registration changes. Injected clocks
move workers past lease and heartbeat boundaries. The tests count task function invocations separately from history.

Coverage includes the `RequestRun` lifecycle and `MANUAL` history, request priority over scheduled dispatch and skip, one-shot
re-registration during a claim, recovery after a worker is killed before it calls the function, duplicate instance IDs, and
conflicting schedule overrides. The instance status test reads heartbeat fields with `Controller.Instances` and checks the
[combined status rules](../../control/README.md#instance-status) as workers expire.

Run these scenarios serially with the following command to limit concurrent database containers.

```sh
GOFLAGS=-parallel=1 go -C integration/docker test -tags integration_docker -count=1 -run '^TestControlProcesses$' ./...
```

Set `HORAI_POSTGRES_DSN` and `HORAI_MYSQL_DSN` to use existing test servers. The tests create and drop their own SQL tables.
When deploying the control plane, use a distinct ID for each worker and fully drain a worker before reusing its ID.
Upgrade the schema first, then every task-record writer, and enable controller writes last.
