# sqldb

`github.com/altessa-s/go-horai/storage/sqldb`

`Store` implements `horai.Store` and `horai.ControlStore` through `database/sql` on PostgreSQL, MySQL and MariaDB. The application supplies and owns the driver and database handle. `New(db, dialect, options...)` validates configuration without I/O. Typed filters compile to bound SQL parameters.

Call `EnsureSchema` at startup to create or upgrade the tasks, history and instances tables. Use `WithTasksTable`, `WithHistoryTable` and `WithInstancesTable` to select table names. The instances table defaults to `scheduler_instances`. Processes sharing scheduler state should use the same table names.

`EnsureSchema` is idempotent and safe to run concurrently. Older task rows read with configuration revision 1 and empty run request and schedule override fields. Older history rows read with an unspecified trigger. An upgrade can rebuild a table on MySQL or MariaDB. Upgrade the schema first, then upgrade every process that writes task records before enabling control writes.

The caller owns connections and lifecycle. Operations accept contexts. History cleanup uses an exclusive Unix-second cutoff supplied by the scheduler. Cursors and filters are typed; the library has no query text parser or signed page tokens.

Run unit tests with `go test ./...`. Live backend contracts are in `integration/docker` under the `integration_docker` build tag. They fail when a required server cannot start; they do not silently skip.
