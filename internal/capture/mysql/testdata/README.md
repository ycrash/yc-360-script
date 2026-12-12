# MySQL capture matrix — spike results

`my_matrix_init.sql` and `my_replica_init.sql` are not fixtures: they are the
roles, tables and replication setup `compose.mysql.yaml` mounts into each
container for the opt-in matrix (`-tags mysqlintegration`), and they live here
because they are test input the package owns. The `my_*.txt` files and the
`my84_*.json` recordings they are made from are the goldens; see *Goldens*, at
the end.

This file is step 1 of `mysql-capture-plan.md`'s order of work: what the spec's
queries do on real servers, recorded so the code that depends on them does not
rest on belief. Measured 2026-10-27 on the two 8.0 servers, and 2026-10-30 on
all five of that time. `my26` joined on 2026-12-11; see *MySQL 26.10*.

## What was run

| Server | Image | Version |
|---|---|---|
| `my80` | `mysql:8.0` | 8.0.46 |
| `my80old` | `mysql:8.0.27` (amd64, emulated on Apple Silicon) | 8.0.27 |
| `my84` | `mysql:8.4` | 8.4.13 |
| `my9` | `mysql:9.7` | 9.7.4 |
| `my26` | `mysql:26` | 26.10.0 |
| `percona84` | `percona/percona-server:8.4` | 8.4.11-11 |

`go test -tags mysqlintegration` passes on all six, every role:
`TestMatrixWindow` (every file, all three roles), `TestMatrixScenarios` (the
staged cases below), `TestMatrixPlaintextLoginNeverRequestsTheServersKey`, and
`TestMatrixVerifiedTLS` on `my84`. A finding marked *8.0 only* was probed by
hand on the two 8.0 servers; the matrix asserts the parts of it that the
recommended roles depend on everywhere.

The `replica`, `perms` and `mariadb` profiles ran on 2026-10-30; see their
sections below.

## The plan's *(verify)* statements

- **The 8.0.27 image is amd64-only.** Confirmed: compose needs
  `platform: linux/amd64` for it on Apple Silicon. It runs under emulation.
- **`UMASK: "0644"` makes `error.log` readable from the host.** Confirmed: the
  file is `-rw-r--r--`. The data directory's own files are unaffected.
- **Cancelling a context closes the socket.** Confirmed in the driver's source
  (`watchCancel`): the connection is marked closed, and `Conn.Lost()` reports
  it, so a context deadline mid-statement ends that connection's timeline - the
  same behaviour pgx has, and the reason `StatementDeadline` sits above
  `max_execution_time`.
- **A statement whose client gave up keeps running on the server.** Measured on
  all five, on the agent's own connection with a 1s client deadline:
  `SELECT SLEEP(4)` ran its 4s, and a `BENCHMARK` its whole uncancelled time
  (2s; 5s on the emulated 8.0.27). The server notices the closed socket only
  when the statement ends and it reads the next command. Each such loss adds 1
  to `Aborted_clients`, which `my_timeouts.txt` reports, and at
  `log_error_verbosity=3` (`my9`) writes an "Aborted connection ... Got an
  error reading communication packets" note; at 2, none. So a SELECT is bounded
  by `max_execution_time` alone, and a SHOW or EXPLAIN that outlives
  `StatementDeadline` runs on unbounded after the agent has given up on it.
- **Public key retrieval.** The plan assumed an `allowPublicKeyRetrieval`
  switch to leave off. go-sql-driver has none: over plaintext it always asks the
  server for its RSA key when `caching_sha2_password` or `sha256_password` wants
  full authentication. The agent therefore guards the plaintext socket and
  refuses that one packet (`keyRequestGuard`), failing the login with
  `connect_error=public_key_retrieval_refused`. Measured: after `FLUSH
  PRIVILEGES` the plaintext login is refused; right after a TLS login by the
  same account it succeeds, because the server caches the hash - the
  intermittent failure the plan predicted. A wrong password over plaintext also
  ends in the key request, since the server asks for full authentication
  whenever its quick check fails, and the advice says so.
- **The auto-generated certificate has no subject alternative name.**
  Confirmed on `percona84`: "No extensions in certificate", subject
  `CN=MySQL_Server_8.4.11-11_Auto_Generated_Server_Certificate`. Go's verifier
  cannot accept it, so verified TLS needs a real certificate; `my84` serves
  the setup script's, which names `127.0.0.1` and `localhost`, and verifies.
  A `serverName` the certificate does not carry is refused.
- **The public key guard on every version.** After `FLUSH PRIVILEGES`, a
  plaintext login is refused before the key request on all six servers.
- **MariaDB lacks the tables the spec relies on.** Confirmed on 10.11.6, with
  `performance_schema` on: `data_lock_waits`, `variables_info` and
  `events_errors_summary_global_by_error` do not exist (1146), and
  `events_statements_summary_by_digest` has no `query_sample_text` (1054). But
  the run never got that far at first; see the MariaDB section.

## Privileges, per role (8.0 only)

| Read | `root` | `yc_monitor` | `yc_restricted` |
|---|---|---|---|
| `performance_schema.*` | yes | yes | 1142, except below |
| `performance_schema.global_variables`, `variables_info` | yes | yes | **yes**: readable with no grant |
| `information_schema.innodb_trx` | yes | yes | 1227 (PROCESS) |
| `SHOW ENGINE INNODB STATUS` | yes | yes | 1227 (PROCESS) |
| `SHOW REPLICA STATUS`, `SHOW MASTER STATUS` | yes | yes | 1227 (REPLICATION CLIENT) |
| `information_schema.TABLES`, application schemas | all | **none** | none |
| `SHOW GLOBAL STATUS`, `@@log_error` | yes | yes | yes |

- **`information_schema.TABLES` lists only tables the role holds a privilege
  on.** `yc_monitor`, the recommended role, sees none of the application's
  tables: `my_storage.txt` is empty for it, and `my_metadata.txt`'s
  `tables_visible` is 0. The setup documentation recommends a grant on the
  application schemas for that reason.
- **A configured `database:` the role may not use refuses the connection**
  (1044), and the window records `connect_failed` on every file without
  dialling again: it is the target's failure, not a slot's.
- **The agent's own refusals are counted by the server.** Each refused read
  adds one to `events_errors_summary_global_by_error` under 1142 or 1227, which
  `my_errors.txt` reads. So a refused block is asked once per capture and
  remembered (`reason=permission_denied` on every later sample, with no
  statement run), rather than adding one every sample.
- `information_schema.USER_PRIVILEGES` lists only the account's direct grants,
  and every account's rows for a superuser: `my_metadata.txt` filters to
  `CURRENT_USER()`. A privilege held through a role is not listed;
  `enabled_roles` says when that may be the case.

## Capability flags

Asserted by `TestMatrixWindow` for the two roles that may read
`performance_schema`.

| Flag | `my80` | `my80old` | `my84` | `my9` | `my26` | `percona84` |
|---|---|---|---|---|---|---|
| `has_cpu_time_instrument_enabled` | false, `consumers_off` | false, `version_before_8.0.28` | true | true | false, `consumers_off` | false, `consumers_off` |
| `has_statement_memory_tracking` | true | false | true | true | true | true |
| `has_memory_instruments_enabled` | false (`memory/%=OFF`) | true | true | true | true | true |

- `--performance-schema-instrument=memory/%=OFF` leaves the 76
  `memory/performance_schema/%` instruments on: they cannot be switched off.
  `has_memory_instruments_enabled` counts every other `memory/%` instrument.
  With them off, the memory summaries read zeros, not NULLs.
- So do the digests' `max_total_memory` and `max_controlled_memory`: on `my80`,
  121 of 127 digests read 0, and the six that did not ran while the instruments
  had been switched on at runtime. `my_slow_queries.txt` names both
  `unavailable=` there, as it names `sum_cpu_time` with its consumer off;
  `has_statement_memory_tracking` stays the spec's, whether the columns exist.
- The count is written with an unescaped `_`, LIKE's any character. Under
  `NO_BACKSLASH_ESCAPES`, `'memory/performance\_schema/%'` is a backslash and an
  underscore and matches nothing: `my84` counted 508 instruments for 429.
- On 8.0.27 the `events_statements_cpu` consumer does not exist, and
  `sum_cpu_time`, `max_total_memory` and `max_controlled_memory` are not
  columns: `my_slow_queries.txt` selects `NULL` in their place and names them
  as `unavailable=`.
- With the consumer on (`my84`, `my9`), `sum_cpu_time` is read and nothing is
  named `unavailable=`.

## The spec questions (plan §6)

1. **`my_timeouts.txt`'s source.** Settled: error 1205 (lock wait timeout) and
   3024 (`max_execution_time` exceeded) are returned to the client and written
   nowhere in the error log, at verbosity 2 or 3. Both are counted in
   `events_errors_summary_global_by_error`. `my_timeouts.txt` therefore reads
   those counters (1205, 3024 and 4031) and `Aborted_clients`, at normal
   speed, instead of tailing the log. Not measured: the "Aborted connection"
   note an idle session's end writes at verbosity 3.
2. **`performance_schema.error_log` as a deadlock fallback.** Settled, no: at
   verbosity 2 it receives nothing from a deadlock; at verbosity 3 it receives
   the `[Note]` framing lines (`MY-012468` and `MY-012469`) but none of the
   statements or record dumps, which InnoDB writes past the log sink. It can
   count deadlocks, not describe them. The fallback stays `SHOW ENGINE INNODB
   STATUS`'s LATEST DETECTED DEADLOCK, which `my_buffer_pool.txt` already
   captures.
3. **`hasMysqlErrorLogAccess`.** Defined as Postgres defines log access:
   `@@log_error` resolved as the server would (absolute, or relative to
   `@@datadir`), then opened by this process. `stderr` - the official image's
   default - is `log_access=none reason=stderr`.
   **The deadlock report has two shapes**, and the tail reads both: at
   verbosity 3, a `[Note] [MY-012468]` line and `[MY-012469]` section
   headings around InnoDB's dump; at the default verbosity of 2 the notes are
   filtered and the dump alone remains, starting at a bare `TRANSACTION <id>,
   ACTIVE` line with no `deadlock` text anywhere. The dump prints each locked
   row as hex and text (` 4: len 1; hex 61; asc a;;`), which the redaction
   replaces.
4. **`information_schema_stats_expiry`.** 86400 by default, so
   `my_storage.txt`'s sizes may be a day old. Left alone: setting it to 0 opens
   every table. `my_metadata.txt` records the value.
5. **Replication statements by version.** `SHOW REPLICA STATUS` from 8.0.22,
   `SHOW SLAVE STATUS` before; `SHOW BINARY LOG STATUS` from 8.2, `SHOW MASTER
   STATUS` before. On 8.0.46 `SHOW MASTER STATUS` still works; on 8.4.13, 9.7.4,
   26.10.0 and Percona 8.4.11 it is a syntax error (1064), and `SHOW BINARY LOG
   STATUS` answers.
6. **`my_nondefault_settings.txt`.** The joined query is written:
   `variables_info` LEFT JOIN `global_variables`, so a session-only variable
   keeps an empty value.
7. **`my_metadata.txt`'s flags.** All written; see the table above.
8. **Same-host detection.** MySQL is one process, so the test is the server's
   own start: a local `mysqld` or `mariadbd` whose start time is within 2s of
   `now - Uptime`. On this machine Docker runs the servers in a VM, and the
   verdict is `no reason=no_server_process`, which is right. The yes path is
   unit-tested only.

## Staged cases (`TestMatrixScenarios`, all six)

Before the window, the scenario truncates the digest and index-usage summaries
(test setup only: the agent never writes to the server) and runs a slow
application `SELECT` and twenty scans of the table with no index. During it, a
transaction holds a row with `FOR UPDATE`; a second session waits for that row;
an `ALTER TABLE` queues for the metadata lock behind the transaction; a session
holds a server-side prepared statement with a literal in it; and a statement
runs past `max_execution_time`. Every file is `status=complete`, and:

- `my_lock_waits.txt`: a fast sample has `data_lock_waits` rows and a pending
  `metadata_locks` row naming `yc_app.orders`.
- `my_prepared_statements.txt`: the held statement, `status = '<redacted>'`,
  its `?` kept, and none of the agent's own.
- `my_timeouts.txt`: 1205 rises by at least two between the opening and closing
  samples (the row lock and the metadata lock both end in it) and 3024 by at
  least one.
- `my_explain.txt`: the application `SELECT` is planned under
  `schema_name=yc_app`, with no value of it left in the plan.
- `my_table_stats.txt`: the scanned table's row has an empty `INDEX_NAME`.

## Replication (`replica` profile, 8.4.13)

`my84-replica` replays `my84` from its first GTID and catches up at once.
`TestReplica*` skip when the profile is not up, and leave the replica running
and caught up.

- **Running:** `mechanism=async`, both threads `Yes`, `Seconds_Behind_Source`
  0. The source itself, with a replica attached, reads `mechanism=none` with
  its binary log status: the spec's test is what a server replicates from.
- **Applier stopped** (`STOP REPLICA SQL_THREAD`): still `mechanism=async`,
  `Seconds_Behind_Source` empty (NULL).
- **A replication error** - a row inserted on the replica, then the same key on
  the source - is worded three ways, and the agent's redaction was wrong on two:
  - The default since 8.0.27, a parallel applier with row events: `Last_Error`
    and `Last_SQL_Error` are the coordinator's summary, "Worker 1 failed
    executing transaction '<GTID>' at source log binlog.000002, end_log_pos
    1102". No value is in it; the duplicate key is only in
    `performance_schema.replication_applier_status_by_worker`, which the spec
    does not read. The SQL redactor replaced the worker number, the GTID, the
    log file's number and the position: everything an operator needs to skip or
    repair the transaction, none of it a value.
  - A single applier (`replica_parallel_workers=0`) with row events: "Could not
    execute Write_rows event on table yc_app.orders; Duplicate entry '774411'
    for key 'orders.PRIMARY', Error_code: 1062; handler error
    HA_ERR_FOUND_DUPP_KEY; the event's source log ...". The value is the key's,
    which on a unique email column is an address.
  - Statement-based events: "Error 'Duplicate entry '774412' for key
    'orders.PRIMARY'' on query. Default database: ''. Query: 'INSERT INTO
    yc_app.orders (...) VALUES (774412, 2, 'yc-src-secret')'". The server
    quotes the message and the statement without escaping their quotes, so the
    SQL lexer paired them wrongly and **wrote `yc-src-secret` as it was**, in
    both columns of every sample.

  Fixed: these columns have a redactor of their own (`redactServerMessage`).
  Everything from a message's first quote to its last is replaced, to its end
  with an odd count; an apostrophe between two letters ("the event's") is not a
  quote. A message whose only quoted texts are GTIDs or ANONYMOUS is kept
  whole. A statement-based failure's `Query: '...'` is read as SQL, which there
  is properly escaped, and keeps its statement.
  `TestReplicaErrorsKeepTheirDiagnosticsAndLoseTheirValues` stages all three.

## Log permissions and the same-host yes (`perms` profile, 8.4.13)

`my84-perms` writes `/var/lib/mysql/error.log` where a real installation does,
`-rw-r----- mysql:mysql`, with no bind mount.

- **From the host the file is not there**, which is not the question the
  profile asks: `log_access=none`, `reason=unreadable` either way. Added:
  `my_metadata.txt`'s `log_open_error` says `not_found` or `permission_denied`.
  `TestPermsFromTheHostTheLogIsNotThere` asserts `not_found`.
- **Beside the server it is refused.** `scripts/mysql-perms-check.sh` builds this
  package's tests for Linux and runs `TestPermsBesideTheServer` in a container
  on `my84-perms`'s network with its data directory mounted read-only, as uid
  1000: `log_open_error,permission_denied`. `my_deadlocks.txt` says
  `reason=log_unreadable` and names its fallback, with no `matched=`; a deadlock
  forced during the window is in `my_buffer_pool.txt`'s LATEST DETECTED
  DEADLOCK with its row values replaced.
- **The same-host yes failed, with a no.** Sharing the server's process table
  (`--pid=container:`), the agent saw `mysqld` and said
  `agent_on_db_host=no reason=start_time_mismatch`, which would also overrule a
  declared `agentOnDbHost: true`. The image's entrypoint is a shell, pid 1,
  that initialises the data directory and then execs `mysqld`; exec keeps the
  pid and the start. Measured after the first boot: pid 1 started 6.6s before
  the server's `now - Uptime`, and `mysqld`'s first threads (InnoDB's I/O
  threads) 0.4s after it. A container initialised once and never restarted
  keeps that gap for life. Fixed: a process older than the server whose
  earliest thread but the first started within 2s of it is the server
  (`agent_on_db_host_by=thread_start_time`), read from `/proc/<pid>/task`.
  After a restart the entrypoint is quick (0.5s), and the process start alone
  answers. Without the shared process table: `unknown`, `reason=container`.
- **The server's start is the server's own.** The test once took the agent's
  clock after the uptime read and three more reads, less `Uptime`, so a slow
  read moved the start it compared. Both the full capture and M3's cycle now
  read the server's clock (`UNIX_TIMESTAMP()`) and `Uptime` in one statement.
  Both are taken when the server begins the statement: on all six servers and
  on MariaDB 10.11.6 (`information_schema.GLOBAL_STATUS`), a `SLEEP(2.5)`
  before the `Uptime` subquery left the start where a fast statement put it,
  and two `Uptime` subqueries on either side of it read the same value. A slow
  statement does not move the start.
  Beside the server, `TestPermsBesideTheServer` also runs one M3 cycle: `yes`
  sharing the process table, `unknown` with `container` without it, as the
  full capture says.

## Galera (`galera` and `pxc` profiles)

Two two-node clusters: MariaDB 10.11.6 (`galera1` bootstrapping, `galera2`
joining by mariabackup; the image ships `galera-4`), and Percona XtraDB Cluster
8.4.11 (`pxc1`, `pxc2`, joining by xtrabackup). The spec's rule, that any row of
its `wsrep_` read confirms Galera, was measured beside a standalone MariaDB:

| Server | rows | `wsrep_cluster_status` | `@@wsrep_provider` | `@@wsrep_on` | `wsrep_provider_name` |
|---|---|---|---|---|---|
| Galera node | 7 | `Primary` | `libgalera_smm.so` | ON | `Galera` |
| Galera node, its quorum lost (`gmcast.isolate=1`) | 7 | `non-Primary`, `wsrep_ready=OFF` | `libgalera_smm.so` | ON | `Galera` |
| PXC node, and one with its quorum lost | 7 | `Primary`; `non-Primary` | `galera4/libgalera_smm.so` | ON | `Galera` |
| Standalone MariaDB | 4 | `Disconnected`, `wsrep_ready=OFF` | `none` | OFF | empty |
| Percona Server 8.4 | 0 | | | | |

The status values do not tell a node cut off from its cluster from a server
that never had one; the provider does. `wsrep_provider_name` is now in the same
`SHOW GLOBAL STATUS` read, and Galera is a node that names one
(`galeraLoaded`). `TestGaleraNodesReadAsGalera` and
`TestGaleraNodeWithoutItsQuorumIsStillGalera` run on each cluster that is up,
the second isolating its second node and rejoining it; both clusters re-form
their Primary component by themselves. `TestMariaDBWithoutAProviderIsNotGalera` runs on the
`mariadb` profile, which now reads `mechanism=unknown`: MariaDB has no
`replication_group_members`, and a failed check says unknown. On PXC every
file completes as root, `mysql_variant=percona` (its `version_comment` is
"Percona XtraDB Cluster (GPL), ... WSREP version 26.1.4.3").

PXC setup, as found: 8.x encrypts cluster traffic by default and each node
generates a CA of its own, so the second node's state transfer fails ("Could
not find a CA file"). `pxc-encrypt-cluster-traffic=OFF` has to be in a
configuration file (`my_pxc.cnf`): the SST script reads it from there, and on
mysqld's command line it is not seen. The image's entrypoint also starts a
telemetry agent unless `PERCONA_TELEMETRY_DISABLE=1`, which the profile sets.

The goldens' recordings asked the old statement; my84 answers the new one
with no rows, as it did the old, so its text was changed in place (three
statements in each) rather than re-recorded.

## MariaDB (`mariadb` profile, 10.11.6)

Out of scope (plan §1), so the question was only whether a run says what it
reached. `TestMariaDBIsNamedAndItsGapsRecorded` and
`TestMariaDBSessionIsBoundedUnderItsOwnNames` skip when the profile is not up.

- **Every file failed to connect.** The session's opening SET names
  `max_execution_time`, which MariaDB has never had (its bound is
  `max_statement_time`, in seconds), and `transaction_read_only`, which 10.11
  calls `tx_read_only`. Error 1193 failed the login, so `identify` never ran and
  every file read `connect_error="Error 1193 ... 'max_execution_time'"`:
  nothing said MariaDB. Fixed: the server's greeting, its first packet, carries
  its version (`5.5.5-10.11.6-MariaDB-1:10.11.6+maria~ubu2204`) in the clear
  before TLS and the login, and the agent now records it on every dial. When
  the SET fails with 1193 and the greeting names MariaDB, the login is made once
  more with MariaDB's names for the same bounds; `my_metadata.txt` then reports
  `mysql_variant=mariadb`. A refused login is not retried.
- **The image starts with TLS off**, so an omitted `tls:` fails every file with
  "TLS requested but server does not support TLS": right (the agent never falls
  back to plaintext), and true of any server without TLS. The tests connect in
  plaintext.
- **`performance_schema` is off by default on MariaDB**; the profile turns it
  on.
- **A standalone MariaDB read as Galera.** It always reports the base
  `wsrep_*` status variables (`wsrep_cluster_size=0`,
  `wsrep_cluster_status=Disconnected`, `wsrep_connected=OFF`, `wsrep_ready=OFF`)
  with no provider loaded, so the spec's rule that any row confirms Galera
  made `my_replication.txt` say `mechanism=galera`. Fixed; see *Galera*.
- **Version gates read MariaDB's numbers as MySQL's.** 10.11 compares above
  8.2, so `my_replication.txt` sends `SHOW BINARY LOG STATUS` (1064 on MariaDB)
  and `my_metadata.txt` says `has_statement_memory_tracking,true` with no such
  column. Not fixed.
- `information_schema.enabled_roles` has no `ROLE_HOST`, so the privilege read
  fails (`privileges_error`) and the `has_*` privilege rows are empty.
- MariaDB checks the privilege before the table: a role without the grant gets
  1142 for a table that does not exist, so `yc_restricted`'s files say
  `reason=permission_denied` where root's say 1146. `SHOW REPLICA STATUS` needs
  `SLAVE MONITOR` (or `SUPER`), which `yc_monitor`'s `REPLICATION CLIENT` does
  not give on MariaDB.

## `performance_schema=OFF` (a throwaway 8.4.13)

Not a matrix service: a `mysql:8.4` container started with
`--performance-schema=OFF`, probed by hand and then given one 12s window as
root, and removed.

- The tables are all there and answer without an error, with no rows:
  `threads`, `data_lock_waits`, `metadata_locks`, the digest, error, index-usage
  and memory summaries, `prepared_statements_instances`, and `setup_consumers`
  and `setup_instruments` too. `global_status`, `global_variables` and
  `variables_info` answer as usual (330, 624 and 648 rows).
- Before, every one of those blocks read `status=OK rows=0` with no reason, and
  `my_metadata.txt` said `cpu_time_reason,consumers_off`, reading the empty
  `setup_consumers`. Now `@@performance_schema` is read with the version on
  each connection; those blocks are not asked and say
  `reason=performance_schema_off`, as does `my_explain.txt`, and the metadata
  says `cpu_time_reason,performance_schema_off`. All sixteen files were
  `status=complete`. `replication_group_members` is one of them, so a server
  that is no replica reads `mechanism=unknown`.

## MySQL 26.10 (`my26`)

`mysql:26` is 26.10.0 today. It names the newest 26.x innovation release, and
each replaces the one before, so the tag moves with them; what follows was
measured on 26.10.0. `my26` runs it with the server's defaults but for
`innodb_print_all_deadlocks`. The matrix passes on it with no change to the
capture: every file as all three roles, and the staged cases. What differs from
9.7.4, measured on 2026-12-11 by comparing `my26`'s catalogs with `my9`'s:

- `VERSION()` is `26.10.0`. `parseVersion` reads major 26, so every version
  check answers as on 9.7.
- `performance_schema`, `information_schema` and `sys` differ in six columns,
  and the capture reads none of them: `replication_applier_configuration`
  gained `APPLIER_VERSION`, `APPLIER_WORKER_COUNT` and
  `APPLIER_EVENT_MEMORY_LIMIT`, the two `JSON_DUALITY_VIEW_*` tables gained
  `ALLOW_CHECK`, and `sys.version`'s `mysql_version` is `varchar(7)` for
  `varchar(5)`.
- Fourteen global variables are new and none is gone: `tls_kex`, `force_pqc`
  and `use_pqc_sign`, each also under an `admin_`, `mysqlx_` and `replication_`
  prefix, `innodb_autoinc_preallocate` and `rpl_dump_thread_account_affinity`.
  `global_status` gained `Mysqlx_tls_kex`, `Mysqlx_force_pqc` and
  `Mysqlx_use_pqc_sign`, and lost nothing.
- `INNODB_METRICS` lost `undo_truncate_start_logging_count` and
  `undo_truncate_done_logging_count`, which the capture does not read.
- `setup_instruments` has 1,220 names for 1,277. 120 `memory/innodb/%` names
  are gone and 13 are new, so `my_memory.txt`'s `innodb_memory` block has
  fewer rows; `memory/innodb/buf_buf_pool` and the two
  `memory/sql/Prepared_statement::%` names the capture reads by name are there.
  The rest: one `wait/io` name gone, and 5 `memory/csa`, 30 `stage/csa` and 16
  `wait/synch` names new. No instrument both servers have changed its default.
- `setup_consumers` has the same rows. `events_statements_cpu`, which `my9`
  turns on, is off by default, so `has_cpu_time_instrument_enabled` is false
  with `consumers_off`.
- The error log's lines have the same form, and `my_deadlocks.txt` reads the
  forced deadlock's report as on 9.7.4.
- `EXPLAIN`'s default format is `TREE` and `explain_json_format_version` is 2,
  on both.

## Other findings

- **`EXPLAIN` of an `UPDATE` or `DELETE` fails in a read-only session**: error
  1792, "Cannot execute statement in a READ ONLY transaction". The session
  keeps `transaction_read_only=1`, and `my_explain.txt` skips write statements
  with `reason=read_only_session`.
- **9.x writes a second JSON plan format, and it carries the values
  elsewhere.** 9.7.4's `EXPLAIN FORMAT=JSON` is `json_schema_version` 2.0: the
  whole rewritten statement in `query`, and each step's expression in
  `operation` ("Filter: (orders.`status` = 'pending')") and `lookup_condition`
  ("customer_id = 7"). The first version of the plan redaction replaced values
  only under a list of condition keys and left these in place; the matrix
  caught it. Plan redaction is now deny-by-default: every string has its
  values replaced unless its key holds only names, structure or costs.
- **A prepared statement's sample keeps its `?` markers**, and EXPLAIN of it
  fails with 1064, which spent a plan on nothing. Such a sample is skipped as
  `reason=placeholder`.
- **EXPLAIN of a `FOR UPDATE` does not wait on a locked row**: it returned at
  once with the row held. The session's `innodb_lock_wait_timeout` is still set
  to 2s, against the server's 50s default, as a bound on what is not known.
- **9.7.4 reports `gtid_mode=ON`** with no option setting it.
- **A statement that failed has no sample.** `query_sample_text` is empty and
  `query_sample_seen` is `0000-00-00 00:00:00.000000` for a digest whose every
  run failed (the 3024 test's `SELECT SLEEP`).
- **`schema_name` is empty** for statements run with no default database. The
  digest key is still `(schema_name, digest)`.
- **A plan's `USE` filed the agent's statements under the application's
  schema.** The digests summarise a statement under the schema it ran in, and
  with no `database:` configured there was no way back: on `my84`, after the
  first plan, the agent's `SHOW GLOBAL STATUS`, `SHOW GLOBAL VARIABLES` and
  error-summary reads appeared a second time, under `yc_app`.
  `EXPLAIN ... FOR SCHEMA` plans in a schema without changing the session's;
  it answers on 8.4.13, 9.7.4 and Percona 8.4.11, and is a syntax error (1064)
  on 8.0.46. `DATABASE()` is still NULL after it, and a role that may not use
  the schema gets the same 1044 a `USE` does. On 8.0 the `USE` stays, and the
  connection goes back to `information_schema`, which `yc_restricted` may use
  too, where no database is configured.
- **A 12s stall lost one connection of three.** A throwaway 8.4.13 was paused
  (`docker pause`) 8s into a 30s window, for 12s. The fast connection's
  statement was in flight: at the 10s deadline the driver closed it, the sample
  wrote `status=ERROR duration_ms=10002 sample_error="invalid connection"`, and
  `my_sessions.txt` and `my_lock_waits.txt` closed `connection_lost`, 2 of 9
  samples, `connection_error="invalid connection"`. The normal and expensive
  connections' next statements went out 4s into the pause and were answered 8s
  later: each of their files skipped one tick and closed `status=partial`. The
  driver logs the read's own error and returns `invalid connection`, so the
  cause is not in the file beyond the duration.
- **A killed connection sends no error.** `KILL CONNECTION` on M3's held
  connection, between two cycles, made the next cycle's first statement fail
  with `invalid connection: unexpected EOF` on all six servers
  (`TestMatrixMonitorHoldsOneConnectionForARun`), and the cycle closed
  `connection_lost` with that as `connection_error=`. PostgreSQL sends its
  reason (SQLSTATE 57P01); MySQL closes the socket.
- **`DATABASE()` can differ from the configured name in case.** On a throwaway
  8.4.13 started with `lower_case_table_names=1` (the Windows default; macOS's
  is 2), a connection opened with `Orders` or `ORDERS` read `DATABASE()` as
  `orders`. M3 writes `DATABASE()` as `db=` in a connected cycle and the
  configured name in a cycle without a connection, so on such a server `db=`
  changes case between the two. With the Linux default, 0, a name in another
  case is a different schema, and the two never differ.
- **A user with no grants reads `Uptime` from
  `performance_schema.global_status`.** As `yc_restricted` (`USAGE` only), the
  same-host statement returned the server's clock, `Uptime` and the four paths
  on all six servers. The monitoring user's statement, which counts the user's
  sessions in `performance_schema.threads`, was refused with error 1142 on
  all six servers and on MariaDB 10.11.6, and answered `yc_monitor`'s with one
  session and a limit of 0, none set. M3 sends it once a run where it is
  refused, and writes `reason=permission_denied` in each cycle of the run
  (`TestMatrixSamplerSendsARefusedMonitoringUserStatementOnceARun`).
- **The server's clock less `Uptime` against the agent's.** After a read of a
  few milliseconds, the agent's clock less `Uptime` was later than the
  server's clock less `Uptime` by less than a second on all six servers: 0.87s
  to 0.89s in one run, 0.01s to 0.05s in another
  (`TestMatrixServersStartFromItsOwnClockMatchesTheAgentsAfterAFastRead`). The
  server's clock is read in whole seconds, and the difference is the fraction
  it drops. The test skips a server whose clock is more than 0.5s off the
  agent's, as Docker Desktop's can be after the Mac sleeps.
- **A window function is counted before the `LIMIT`.** `COUNT(*) OVER ()` on
  `my_storage.txt`'s statement with `LIMIT 2` returned 124, every table, on
  8.0.46 and 8.4.13, and the same held for the digests and the index-usage
  rows. The three top-100 reads keep the spec's `LIMIT 100` and take their
  `rows_total=` that way, as `pg_slow_queries.txt` does; before, a cut at 100
  read `truncated=false` with 124 tables there (`yc_bulk` alone is 120).
- 8.0.46 logs a `[Warning] [MY-013360]` about `sha256_password`'s deprecation
  on every login by the image's own `mysql` client. Whether the agent's logins
  add the same line was not separated out.
- The two compose files shared one project name, the directory's, so each
  file's `up` and `down` saw the other's containers as orphans.
  `compose.mysql.yaml` now names its project `yc-mysql-matrix`.

## Measured logs (`logshapes/`)

Error logs as a server wrote them, read by the log tail's tests byte for byte
(`.gitattributes` keeps their line endings). Every value in them was invented
for the run that made them.

- `8.0.27-deadlock-then-crash.log` - what a throwaway `mysql:8.0.27` at the
  default verbosity, with `innodb_print_all_deadlocks=ON`, appended to its log
  for a deadlock and then a crash during a query (`SIGSEGV` to the query's
  thread), up to the restarted server's first lines. Measured on 2026-12-11.
  Up to 8.0.30 the crash report opens with a time and no date
  (`12:53:47 UTC - mysqld got signal 11 ;`), and none of its lines has the
  error log's time form, so a deadlock report still open took the whole crash
  report, its `Query (` line and the statement's values included.
  `TestDeadlocksEndTheReportInARecordedLogAtTheCrashReport` reads it in one
  read, in the closing read, and in two reads split at the crash report. From
  8.0.31 the first line has a date
  (`2026-12-11T12:35:02Z UTC - mysqld got signal 11 ;`, measured on 8.0.46,
  8.4.13 and 9.7.4); MySQL's source writes `exception 0x<code>` for the signal
  on Windows. Every version writes the statement on the `Query (` line alone,
  each line break as a space (measured on 8.0.27, 8.0.46, 8.4.13 and 9.7.4).
- `8.0.27-crash.log`, `8.0.46-crash.log`, `8.4.13-crash.log` and
  `9.7.4-crash.log` - each version's log from its first start to the end of a
  crash report: a `SIGSEGV` to a session running `SELECT SLEEP(40)` with
  planted values in the statement. 8.0.27's report opens with a time and no
  date, the others' with the error log's date and `Z`. The M3 log block's
  `TestLogBlockWritesACrashReportWithEachVersionsFirstLine` reads each.
- `8.4.13-event-errors-then-crash.log` - an event failing with `SIGNAL` five
  times, its text with no quotes (`[MY-010045]`, each followed by a
  `[MY-010046]` note), then a crash during a statement holding line breaks and
  a `-- ` comment, which the `Query (` line writes on one line, each line break
  as a space.
- `8.4.13-corrupt-page-crash.log` - from the first `[ERROR]` about a corrupt
  page to the crash report InnoDB's assertion ends in: two page dumps, lines
  of 49,175 bytes with no time, and the assertion's `InnoDB:` lines before the
  crash report.

- `8.4.13-crash-statement-split.log` - a crash during a statement of 12.6 MB
  while an event failed every second: the server writes the statement a byte at
  a time, so two of the event's `[ERROR]` entries land inside the `Query (`
  line, each followed by a line break, and the rest of the statement runs on in
  two lines of its own that start with its numbers. Each of the three lines is
  shortened here to at most its first and last 300 bytes, joined after a `, `
  of the statement's list; nothing else is changed.

- `8.4.13-history-v3.log`, `8.0.27-history-v2.log` and
  `8.4.13-history-replica.log` - what the log history reads: a server at
  verbosity 3 (8.4.13) and at the default 2 (8.0.27) logging failed and refused
  logins, an aborted connection, an unsafe statement under
  `binlog_format=STATEMENT`, two failing events, an InnoDB monitor report
  (`innodb_status_output` on for 20s), a deadlock, a crash during a statement
  and the restart after it, and a page corruption; and a replica at verbosity 3
  whose applier fails on a duplicate key. Each is one or two stretches of its
  source log's lines, joined; nothing within them is changed. At verbosity 2 a
  deadlock dump with no time can follow a monitor report's closing rule
  directly (`8.0.27-history-v2.log`). The planted values are
  `hist-*` strings and 4532015112830366, 778899 and 20261211;
  `TestLogHistoryLeavesNoValueFromTheMeasuredLogs` checks none is written,
  as text or as hex, but an event's `SIGNAL` text.
- `8.4.13-history-v2-restart.log` - the same events on 8.4.13 at verbosity 2,
  from a deadlock dump (no note before it, and none after: it ends with an
  empty line) to the restart after the crash that follows it. On a restart the
  server writes the report the crash left into the log again, one `[System]
  [MY-013951]` entry per line under the crash's time, the `Query (` line with
  its values included, and then, after its first line, a note that ends `added
  to the main error-log in the appropriate format.` Seen in the runs of 8.0.46,
  8.4.13 and 9.7.4 at verbosity 2 and of 9.7.4 at 3; never on 8.0.27.

The last eleven were measured in throwaway containers, the first six on
2026-12-11, the rest on 2026-12-12.

## Goldens

The byte-for-byte contract for every file the package writes, as a real server
answered. `golden_test.go` replays a recording through the collectors with a
scripted clock - one window per connection, so each file's ticks come in one
order - and compares each file with its golden. No server is needed.

- `my84_root.json` - every statement of a 12s run against `my84` (8.4.13) as
  root, its columns and rows as the server returned them, recorded while
  `TestMatrixScenarios`' cases were staged and a deadlock forced: a row-lock
  waiter and a queued metadata lock, a held prepared statement with a literal,
  a statement past `max_execution_time`, a slow application SELECT and its plan,
  scans with no index.
- `my84_restricted.json` - the same run as `yc_restricted`, `USAGE` only.
- `my_<file>_full.txt` (16) and `my_<file>_least_privilege.txt` (16) - the
  replay of each.
- `my_metadata_connect_failure.txt`, `my_sessions_connect_failure.txt` - a run
  refused a connection slot; every other file's failure is the same envelope.
  In place of the server block, `my_metadata.txt` has a `my_metadata_agent`
  block: the server block's error-log and same-host rows, in its order, here
  `log_access=unknown` with `settings_unread` and `unknown` with
  `no_connection`.
- `my_metadata_from_m3.txt` and `my_deadlocks_from_m3.txt` - a full capture an
  M3 run started, every connection refused, given what the run's cycle read on
  the database's host: its settings, which name a test log written as
  `/var/lib/mysql/error.log`, and its measured yes. `my_metadata_agent` has the
  log's settings, `log_access=direct` and the yes as `agent_on_db_host_by=carried`
  with no evidence; `my_deadlocks.txt` reads the log at each sample, the
  server's `innodb_print_all_deadlocks=` and `log_error_verbosity=` empty, and
  closes `connect_failed` with the samples it wrote. Not replayed from a
  recording: `lastknown_test.go` writes them from a refused dial.
- `my_log_history_planted.txt` - the log history over a log written by
  `loghistory_test.go`, with a value planted in each place one is logged: an
  entry before the window, `Access denied`, an unsafe statement, the temporary
  root password, an event's `SIGNAL` text (written as read), a monitor report
  (left out), a deadlock report at verbosity 3, a crash report without a date
  with its `Query (` line, the report a restart writes again as `[MY-013951]`
  entries, a page dump, and a line the server is still writing (left to the
  deadlock tail). The log's path is written as `/var/lib/mysql/error.log`.
- `my_m3_connect_failed.txt` - an M3 sample, one file per cycle, from a cycle
  refused a connection slot (error 1040). The opening line has
  `schedule=periodic`, the cycle's period as `interval=` and
  `samples_expected=1`, and its `ts=` is the cycle's scheduled start; neither
  line has `window=` or `samples_skipped=`. `db=` is the configured database
  where no connection says which schema it reached. The closing line says how
  the cycle ended: `samples_written=` is 1 when a read of the database
  succeeded, and `cycles_skipped=` is always written, `0` included. Beside
  `connect_error=too_many_connections`, `connect_message=` carries the server's
  error with its number, which tells the server's limit (1040) from the
  account's (1203, 1226). A refused cycle leaves its reads of the database out
  and still writes the blocks that need no connection: the target as
  configured (`my_metadata_target`, twelve rows, without the full capture's
  `explain_mode` and `explain_literals`), the `agent` block, here `unknown`
  with `no_connection`, and the health check's three refused attempts. Not
  replayed from a recording: `m3sample_test.go` writes it from a refused dial,
  and the matrix's `TestMatrixMonitorRefusedAtTheAccountsLimit` measured
  1226's message on all six servers.
- `my_m3_on_host.txt` - a complete connected cycle on the database's host,
  every block in read order, its values those of the requirements' MySQL
  example (an 8.4.13 primary with binary logging on, the `setup_actors` row
  in place, every consumer on): `agent` says `yes` by `process_start_time`,
  nine rows; `my_metadata_server`'s fourteen keys from its three statements;
  each read under the requirements' column names and order,
  `threads_by_application` and the digest list with `rows_total=`; the
  health check's one attempt, with the monitoring user's sessions and limit
  on its sample line, after the session counts; `replica_status` with no row
  and `replication_covered=async`; and
  `host_volumes`' data directory, cleaned of its last `/`, and the binary
  log's directory, both from `my_metadata_server`. A query block writes the
  columns it names, taken from the result by name, and only those: the digest
  list reads each text and whether it was cut, and writes neither. The texts
  follow, in `events_statements_summary_by_digest_text`, with no times since
  it sends no statement: in a run's first cycle every listed digest's, here
  both, the example's sample 42 having one left, redacted by the full
  capture's statement rule and counted as `redacted=`; a text the read cut
  would end with `...` and be counted as `text_cut=`. A cycle with no text to
  send has no such block. `agent_instrumented` is `NO` here, so there is no
  `agent_statement_digests` block.
- `my_m3_off_host.txt` - the same cycle on another machine: `no`,
  `no_server_process`, the runner's `runner_load1` and `agent_cpu_pct` in place
  of host data, eleven rows, and no `host_volumes`.
- `my_m3_outage_on_host.txt` - the cycle after `my_m3_on_host.txt`'s, refused
  a connection: `agent` carries the last answer (`agent_on_db_host_by=carried`)
  and `host_volumes` measures the directories `my_metadata_server` last named.
- `my_m3_performance_schema_off.txt` - the cycle with `performance_schema`
  off: the six blocks that read a table its instruments fill say `status=OK
  rows=0 reason=performance_schema_off` with no times and no read, and so
  do the text block and `agent_statement_digests`;
  `agent_instrumented`, the four consumers and the monitoring user's session
  count are empty, their statements not sent; `global_status`,
  `innodb_metrics` and `replica_status` are read.
- `my_m3_least_privilege.txt` and `my_m3_least_privilege_later.txt` - two
  cycles of one run as a user with no grants, refused as MySQL refuses one
  (1142, or 1227 for `PROCESS` and the replica's status). In the first, each
  refused read says `status=OK rows=0 reason=permission_denied` with the
  statement's times and `error=`, and the text block the digest list's
  reason, with neither; `my_metadata_server` writes its variables
  and `reason=permission_denied` with the first refusal's `error=`, its two
  refused keys empty. `agent_instrumented` is empty, which counts as `YES`, so
  `agent_statement_digests` reads the digest of each statement a cycle sends,
  under the connection's schema; the fake's digest is the statement's SHA-256.
  In the later cycle the refused statements are not sent:
  the same blocks have no times and no `error=`, the variables and
  `global_status` are read again, and `agent_statement_digests` writes the
  list the run read, with no times. Both cycles close `complete`.

Every M3 sample has a `log_error_lines` block right after `my_metadata_server`,
with no times since it runs no statement. In the goldens above it says why it
read nothing: `reason=unreadable log_open_error=not_found` for the example's
`/srv/mysql/log/error.log`, which no test machine has, also in the outage's
cycle, which reads on in the file last named; and `reason=settings_unread
log_access=unknown` in `my_m3_connect_failed.txt`, whose run never read the
variables.

- `my_m3_log_lines.txt` - the second cycle of a run whose log is a test file,
  its directory written as `/srv/mysql/log`: the block's keys after a read
  (`log_path`, `log_access`, the offsets, `matched`, `lines_dropped`,
  `redacted`, `bytes`) and its text, an `[ERROR]` entry and a crash report with
  no date, from its first line to the restarted server's first line, its
  `Query (` statement redacted. The note before them and the restarted
  server's line are not written; the crash report counts as one entry.

Both recordings were re-made on 2026-10-31, when the digest read gained spec
5.28's four columns (`quantile_95`, `quantile_99`, `max_timer_wait`,
`sum_errors`): new columns have no recorded answer to edit in. The earlier
in-place edits are therefore gone, every statement now as the run sent it. A statement whose text changes
later may be edited in place again, so a golden's diff is the change alone;
list each such edit here.

- 2026-12-12: the uptime read became the same-host statement
  (`samehost.go`'s `sameHostFactsSQL`), which also reads the server's clock and
  the paths that support a yes. In both recordings its answer replaces `SHOW
  GLOBAL STATUS WHERE Variable_name = 'Uptime'`'s, built from the recording's
  own values: the recorded `Uptime` (14, 28), the server's clock from the same
  run's `server_utc` to the second, and the recorded `datadir`, `pid_file`,
  `socket` and `log_error`. The column names are the ones 8.4.13 returned for
  the statement. No golden changed.

Two values in a recording are replaced as it is written, so a replay reads the
same on every machine: the client address the server saw (`192.0.2.10`, a
documentation address) and the matrix's host log directory
(`/yc-recording/logs/`, which exists nowhere). The error log is therefore not
found on replay, and `my_deadlocks.txt` shows the fallback form; the log tail's
own tests cover reading one. The same-host probe sees no server process.

To re-record, with the matrix up:

    YC_MY_RECORD=1 go test -tags mysqlintegration -run TestRecordGoldens ./internal/capture/mysql/
    YC_UPDATE_GOLDEN=1 go test -run TestGolden ./internal/capture/mysql/

and read the diff: a golden is only as right as what it was checked for.
