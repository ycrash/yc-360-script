# MySQL capture — setup

A `db:` block under `options:` in the `-c` YAML file with `engine: mysql`
selects a MySQL server as a capture target. It works as it does with
`engine: postgres` (see `postgres-capture.md`): there is no CLI flag, presence
of the block is the switch, and credentials never go on the command line.

```yaml
options:
  db:
    - id: orders-primary
      engine: mysql
      host: db.internal
      port: 3306
      username: yc_monitor
      password: ${YC_ORDERS_DB_PASSWORD}
      tls:
        verifyServerCertificate: true
        caFile: /etc/ycrash/ca.pem
      captureDuration: 120s
      frequency: 30s
```

Supported: MySQL 8.0, 8.4 LTS, 9.7 and 26.x, and Percona Server. MariaDB is not: its
`performance_schema` lacks tables the capture reads. A run against one still
connects, with MariaDB's names for the same session bounds, and writes
`my_metadata.txt` with `mysql_variant=mariadb`; each other file records what the
server refused or lacks. Read nothing else in such a bundle as a MySQL
server's: version checks take MariaDB's numbers for MySQL's.

`db:` is a list of targets and takes exactly one, with a required `engine` and
a required `id` under the same rules as for PostgreSQL, and every request the
capture sends to the yCrash server carries the `id` as `target_id=`. A run
captures one database.

`port` defaults to `3306` and `tls` to an encrypted connection whose
certificate is not checked. `captureDuration` is required and capped at `2h`,
or at `24h` with `-onlyCapture` (under `-m3` both keys apply only to the full
capture the yCrash server asks for, and the startup messages about them say
so); `frequency` defaults to `5m`, is floored at
`5s`, and gives the three speeds the same way (fast at most 15s, expensive at
least 5m).

A key a mysql target does not take is refused at startup with its line, inside
`tls:` too, as for PostgreSQL; `sslmode` is one. Ctrl-C or `SIGTERM` ends the window early as it does
there: each file closes with `status=cancelled` and is uploaded, and a second
signal exits at once.

`database` is optional, and nothing defaults it: every file reads
`performance_schema` and the server's counters, which cover the whole
instance whichever schema the connection is in. Named, it is the connection's
default schema, and the role must be allowed to use it: a name it may not use
refuses the connection (`Error 1044`), and every file records
`connect_failed`.

`password` takes `${NAME}` references, as for PostgreSQL: each is replaced
at startup with that environment variable's value, and one that is unset or
empty is refused with the command that sets it. Only the braced form is read:
`$NAME` is sent as written, as part of the password.

The `-c` file must be readable by its owner alone, as for PostgreSQL.

### `tls`

The same block as for PostgreSQL, mapped to the MySQL driver:

| `tls:` | Connection |
|---|---|
| omitted, or `enabled: true` | encrypted, certificate not checked |
| `verifyServerCertificate: true` | encrypted; the certificate must chain to `caFile` (or the system's trust store) and name `serverName` (or `host`) |
| `enabled: false` | plaintext, with a startup warning |

The agent never falls back from TLS to plaintext. `caFile` is read at startup:
a file that cannot be read or holds no PEM certificate is refused there, and a
relative path is from the directory the agent was started in.

**The server's own certificate cannot be verified.** The certificate MySQL
generates for itself on first start - what the official image runs with - has
no subject alternative names, and its Common Name is
`MySQL_Server_<version>_Auto_Generated_Server_Certificate` rather than a host.
The agent checks the server's name against subject alternative names only, so
with `verifyServerCertificate: true` the connection to such a server fails
whatever `caFile` and `serverName` say. Verification needs a certificate issued
with the server's name, or IP address, among its subject alternative names. The
default, encrypted and unverified, works with the generated certificate.

**Plaintext and `caching_sha2_password`.** MySQL 8's default authentication
needs, over a plaintext connection, the server's RSA public key - unless the
server has the account's password in its cache. A client that asks the server
for its key can be handed a man-in-the-middle's key instead, and then sends the
password encrypted for the attacker. The agent never asks: its MySQL driver
would, so the agent refuses that one request on the wire and fails the login
with

```
connect_error=public_key_retrieval_refused
```

and a log line saying to enable TLS for the target. Because the server caches a
password after the account's last login over TLS (until a restart or `FLUSH
PRIVILEGES`), a plaintext capture can succeed one day and fail the next. A wrong
password over plaintext ends the same way: the server asks for full
authentication whenever its quick check fails.

### `explain`

Omitted, no plans are captured. `explain: all` captures one plan per statement
digest, at most five per capture: `EXPLAIN FORMAT=JSON` of the digest's
`query_sample_text`, which is the application's statement **with its real
values**, sent back to the database. The plans written to the bundle have their
values replaced. `logged` is refused: MySQL has no `auto_explain`, so there are
no plans in its log to copy. A digest first seen after the fifth plan is written
with `reason=plan_limit_reached`. A plan that waits out the 2s lock-wait bound -
behind a queued `ALTER TABLE`, say - is `status=TIMEOUT`, with the server's error
in `error=`, and the wait counts once as error 1205 in the server's own
statistics.

A statement is read past the comments it opens with, so an application that
puts one before every statement (Hibernate's `use_sql_comments`, sqlcommenter)
still gets plans. The session is read-only, and MySQL refuses `EXPLAIN` of an
`UPDATE`, `DELETE`, `INSERT` or `REPLACE` there, so write statements get no
plan (`reason=read_only_session`), a `WITH ... UPDATE` or `WITH ... DELETE`
included. A prepared statement's sample keeps its `?` markers, which no server
can plan, so it gets none either (`reason=placeholder`). EXPLAIN needs `SELECT`
on the tables the statement reads.

A plan is asked for in the schema its statement ran in. On 8.4 and later that
is `EXPLAIN ... FOR SCHEMA`, which leaves the session where it was; 8.0 has no
such form, so the connection `USE`s the schema for the plan and then goes back
to the configured `database`, or with none to `information_schema`. The server
files every statement under the schema it ran in, so with no `database` the
agent's own statements are not filed under the application's schema; with one,
they are filed under it, the connection's default.

### `agentOnDbHost`

As for PostgreSQL. The measurement it stands in for: a `mysqld` or `mariadbd`
process on this machine that started when the connected server says it did
(the server's own clock less its `Uptime`, both read in one statement, within
2s; `agent_on_db_host_by=process_start_time`). Or one
that is older than the server while its threads are not
(`thread_start_time`): the official Docker image's entrypoint initialises the
data directory and then execs `mysqld`, which keeps the entrypoint's start, so
after a first boot the process is older than the server by the init's length
for the container's whole life. An agent in a container of its own sees no
process beside it and says `unknown`, `reason=container`; one that shares the
server container's process table (`--pid=container:<name>`) can say yes.

On Linux the start the agent works out for a process from `/proc` moves with
each correction of the wall clock, while the server's own start does not, so a
clock stepped after the server started could turn a yes into a wrong
`start_time_mismatch`. Once a check has matched, later ones find the same
process again by its pid and its start in clock ticks since boot, with the
server's start unchanged, and answer yes by the same test without comparing
times. A full capture `capture-db` starts takes the cycles' match too. A
restarted server, or another process, is compared by times again, and so is the
first check of an agent started after the clock was stepped.

The server takes its clock and `Uptime` as it begins the statement, so a slow
answer does not move the start it gives (measured). The check gives no answer,
`unknown` with `reason=probe_timeout`, where reading this machine's process
table took longer than 10s. Where host data is not captured, the console says
why in one line and, where a change would allow it, which: a measured no is an
information line, and an unknown answer is a warning where a step would fix it
(run the agent with `--pid=host`, or as the `mysql` OS user). Under `-m3`, the yes or no a
cycle last measured decides in its place where a cycle, or a full capture the
server asks for, cannot check, and a carried no is not reported as a
disagreement (see *A full capture when the server asks for one*).

## When the agent cannot connect

As for PostgreSQL: one console line per refusal, naming the likely cause and
the settings to check, ending with the driver's error after `Details:`. It is an
error when no connection opened and a warning when only some did; the error says
`Only the server log was read, from its file.` where a full capture `capture-db`
started can open the error log the M3 cycles' settings name, which it then reads
(below), and `No database data was captured.` otherwise. The network causes
(a closed port, a name that does not resolve, no answer within 5s, a
certificate that failed verification) read the same, a failure the agent cannot name
says `failed for a reason the agent does not recognise` (the driver's error after
`Details:` is the reason), and a stop (Ctrl-C) during the dial is a warning, not an
error. The `Details:` text is the driver's error without the file's
`too_many_connections:` or `public_key_retrieval_refused:` token, and for the RSA-key
refusal one short sentence; the sample files keep the whole text. MySQL's own answers:

| What is wrong | What the line says |
| --- | --- |
| the username or the password, or an account that does not allow this machine | the server rejected the login of user `"…"`: the username or the password is wrong, or the account does not allow connections from this machine |
| no account matches this machine's address at all | the server has no account that allows connections from this machine's address |
| the database name | database `"…"` does not exist on the server |
| the database name, for a user without global privileges; or no privilege on the database | database `"…"` does not exist, or user `"…"` has no access to it |
| `require_secure_transport` with `tls: enabled: false` | the server accepts only encrypted connections (require_secure_transport) |
| `tls: enabled` against a server without TLS | tls is enabled for this target, but the server does not accept encrypted connections |
| a plaintext login that needs the server's RSA key (see `tls`) | the login needs the server's RSA public key over a plaintext connection … |
| `max_connections`, the account's `max_user_connections` or one of its per-hour limits (error 1040, 1203, 1226) | the account or the server reached a connection limit (max_connections, max_user_connections or MAX_CONNECTIONS_PER_HOUR). Raise the limit that was reached; the details at the end say which |
| the server blocked this machine after too many interrupted connections (error 1129, `max_connect_errors`) | the server blocked this machine after too many interrupted connection attempts (max_connect_errors), and refuses every connection from it until it is unblocked. Run `FLUSH HOSTS` (or `mysqladmin flush-hosts`) on the server, or from MySQL 8.0 `TRUNCATE performance_schema.host_cache` |
| the server is shutting down (error 1053) | the server is shutting down and is not accepting connections (a full capture adds `Run the capture again once the database is up.`) |

Error 1045 covers a user that does not exist, a wrong password and an account
whose host part does not match this machine, so the line names all three. A
user without global privileges gets error 1044, not 1049, for a database that
does not exist, because the server checks access before existence; that line
names both. Over a plaintext connection to an account on
`caching_sha2_password`, a wrong password never reaches error 1045: the server
asks for full authentication first, and the line is the RSA-key one. A username
that does not exist gets either line, because the server fakes its login with a
plugin it picks for that name and keeps until it restarts. Enable TLS to see the
server's answer.

The run still completes, and where no connection opens every `my_*.txt` file
closes with `status=connect_failed`. In place of the server block, `my_metadata.txt` has a
`my_metadata_agent` block: the rows of the server block the agent can fill
without the server, the error log's and the same-host verdict's, which in a
one-shot capture say there was nothing to go on (`log_access=unknown`,
`agent_on_db_host=unknown` with `agent_on_db_host_reason=no_connection`). Host
capture is skipped, unless `agentOnDbHost: true` allows it; the block then says
`agent_on_db_host=yes` and `agent_on_db_host_by=configured`, with no reason, and
host capture starts once the connections are refused, after the error line, and
runs over the window.

## A database capture is its own run

As for PostgreSQL: a `db:` block can not run with an application target (`-p`,
`-port`, `processTokens`). Under `-m3` it monitors the database instead of
capturing it once (below).

A `db:` block outside `options:`, or a `mysql:` block, the form earlier versions
read, is refused at startup with its line and what to write instead.

## Monitoring a database with `-m3`

`-m3` with a `db:` block whose engine is `mysql`, and no application target,
monitors the database: each M3 cycle takes one small sample of it and sends it
to the yCrash server. The block is the one a one-shot capture reads, and it is
checked the same way, `captureDuration` included, so one file serves both:

```yaml
options:
  db:
    - id: orders-primary
      engine: mysql
      host: db.internal
      username: yc_monitor
      password: ${YC_ORDERS_DB_PASSWORD}
      captureDuration: 120s
      frequency: 30s
```

```sh
./yc -c db.yaml -m3 -s <server> -k <key>
```

**The agent takes a sample every minute.** To change that, set `m3Frequency`
under `options:`: at least `40s` and a whole number of seconds; any other value
is refused at startup. The cycles run on a fixed clock, a cycle still running at
the next one's time skips it, no read starts after the cycle's deadline, and
stopping the agent sends the sample in progress, all as for PostgreSQL (see
`postgres-capture.md`, *Monitoring a database with `-m3`*). So do the connection
held from cycle to cycle, with the line that says when a cycle connects again
after refused ones, the health check on a new connection every cycle, and the
same-host answer that holds through an outage. A `SELECT` is limited to 5 seconds on the
server (`max_execution_time`, which MySQL applies to `SELECT` only) and every
statement to 10 on the agent's side; a `SHOW` past the agent's 10 seconds closes
the held connection, so `SHOW REPLICA STATUS` is the cycle's last read of the
database.

### The monitoring user

One user serves the one-shot capture and monitoring:

```sql
CREATE USER 'yc_monitor'@'%' IDENTIFIED BY '...' REQUIRE SSL WITH MAX_USER_CONNECTIONS 6;
GRANT PROCESS, REPLICATION CLIENT ON *.* TO 'yc_monitor'@'%';
GRANT SELECT ON performance_schema.* TO 'yc_monitor'@'%';

-- at setup, and again at every server start (for example from init_file):
INSERT INTO performance_schema.setup_actors (HOST, USER, ROLE, ENABLED, HISTORY)
VALUES ('%', 'yc_monitor', '%', 'NO', 'NO');
```

```ini
[mysqld]
performance_schema = ON
performance-schema-consumer-events-waits-current = ON
performance-schema-instrument = 'wait/io/file/%=ON'
performance-schema-instrument = 'wait/io/socket/%=ON'
```

- **Only the agent signs in as this user.** The samples leave its sessions out
  of every session count, so a user the application also signs in with would
  hide the application's sessions too.
- **Six connections for each installation that signs in with it.** The held
  connection, the health check's, the three of a full capture the server asks
  for (below), and a sixth for a new held connection while the server still
  counts one just lost. Under a lower `MAX_USER_CONNECTIONS` the health check or
  the full capture is refused when it is reached; the sample's `health_check`
  block says so, with the server's own message.
- **The `setup_actors` row keeps the agent's statements out of the statement
  tables.** Every connection the user opens after the row exists is not
  instrumented, so none of its statements reaches the digest list or the
  statement totals. The row changes only connections opened after it, and it is
  lost when the server restarts: add it again at each start, from `init_file`.
  Set `init_file` only once the data directory exists: while a data directory is
  first initialised the `INSERT` fails (`1683 Invalid performance_schema
  usage`), and the initialisation aborts. Each sample says whether the row is in
  effect: `agent_instrumented` is `NO` where it is. Where it is `YES`, the
  sample also lists the digests of the statements the agent's cycles send
  (`agent_statement_digests`), so that the server can drop them from the list.
  That is weaker: a digest is a statement's shape, so an application's
  statements of the same shape in the same schema go with them, and the totals
  still count the agent's.
- **The `my.cnf` lines** turn on the wait consumer and the I/O instruments, so
  that the session counts can say what active sessions wait on. Without them the
  counts still run, and active sessions waiting on something other than a lock
  are counted as unknown. `performance_schema` is on by default from 8.0; with
  it off, the blocks that rest on it say `reason=performance_schema_off`, with no
  rows, rather than describe an idle server.
- **A read the user may not make** says `reason=permission_denied`, as in a
  one-shot capture, and is asked once a run: MySQL has no privilege check to ask
  first. Under the `setup_actors` row the refusals reach none of the server's
  error statistics.

**Managed MySQL.** `performance_schema` is the service's setting there. Amazon
RDS and Aurora leave it off unless Database Insights turns it on, and changing
it needs a reboot. Cloud SQL keeps it off below 12 GB of memory, and has no flag
for the wait consumer and instruments above. Where `init_file` cannot be set,
the `setup_actors` row has to be added again after each restart, and until then
the agent's own digests are listed as above. The agent does not run on a
managed service's host, so no host data is sent, and the error log is not a
file it can open: the log block says `reason=unreadable` with
`log_open_error=not_found`.

### What each cycle sends

- `my_m3.txt`, under a type of its own and the target's `id`. It has one block
  per read: the server's variables and the consumers the other reads rest on,
  its counters, the statement totals, InnoDB's deadlock and lock timeout
  counts, which wait instruments are on, the sessions by state and by what they
  wait on, the health check with the monitoring user's sessions against its
  limit, the sessions grouped by application, the 500 statement digests (each a
  statement with its values taken out) with the most execution time, the row where the server counts the statements its
  digest table had no room for, and the replica's status. It also
  carries the target as configured, the same-host answer, whether a full
  capture the server asked for is running, the error log's new errors where the
  agent can read the log (below), and on the database's host the disk usage of
  the volumes that hold the data directory and the binary logs. A cycle that
  could not read the database still sends the file, saying why.
- `top` and `df`, on the database's host only, sent beside the reads, as for
  PostgreSQL.
- The cycle's closing call to the server, which names the target's `id`.

**Statement texts are sent once each, and redacted.** A listed statement's
counters go in every sample. Its text, the server's digest text cut at 1,000
characters with its values replaced as in `my_slow_queries.txt`, goes in each
sample until the server answers one of them with success; a statement that
sets a password keeps only its first two words.

### The error log's errors

Each sample has a `log_error_lines` block with what the error log gained since
the cycle before, where the agent can read it:

- each `[ERROR]` entry, its line alone;
- a crash report, from its first line (`<time> UTC - mysqld got signal <n> ;`,
  with no date up to 8.0.30) to the restarted server's first line, each line in
  the cycle that reads it;
- never a deadlock report or an InnoDB monitor report.

The values an entry quotes are replaced with `<redacted>`, from its first quote
to its last, as `my_replication.txt` replaces them in a replica's errors, and a
statement after `Query:` and the statement on a crash report's `Query (` line
are redacted as SQL. An InnoDB entry that prints an index record or a tuple
loses it from there to the line's end. Inside a crash report, a line the report
is not known to write is replaced whole: another thread's entry written into
the statement's line leaves the rest of the statement on a line of its own. A
message without quotes is sent as written: an event's `SIGNAL` text, which the
server logs with each failure of the event, is the application's own.

It reads the file `@@log_error` names, so it needs `log_access=direct`: the
agent on the database's host, in the group that may read the file (`adm` with
Ubuntu's and Oracle's Debian packages, `mysql` with Oracle's RPMs; see
[Deadlocks](#deadlocks)). Where the agent cannot read the log, the block says
why in `reason=` (`stderr`, `relative_path_no_datadir`, `unreadable` with
`log_open_error=`, or `settings_unread`), with no lines and no `matched=`. A log
it could not open is tried again in every cycle. The cycle that first opens the
log starts at its end, so nothing logged before is sent. A cycle sends the
first 200 lines and counts the rest in `lines_dropped=`; no line is longer than
256 KB, and a longer one keeps its start and ends with `...`; and where more
than 16 MB arrived since the cycle before, it skips to the end and says
`scan_truncated=true`. The log is read on while the database is down, in the
file the server last named, so the lines of a crash and a restart are sent; but
the agent learns where the log is from the server, so until it has connected
once the block says `settings_unread`. A rotation is followed as soon as another
file is at the log's path, and says `rotated=true`: the renamed file is read to
its end first, and what the server writes to it after that, until `FLUSH ERROR
LOGS` opens the new one, is not sent. Where the new file cannot be opened, the
block says `reason=unreadable` until it can. Where `log_error_services` names
only the JSON or the system-log sink, no `[ERROR]` entry reaches the file and
the block's `matched=0` says nothing, though a crash report, which the server
writes to the file directly, is still sent. The console says when the log is not
read, on the first cycle and when that changes, as for PostgreSQL: a warning
with why and what would let the agent read it where it runs on the database's
machine or cannot tell, such as
`The MySQL error log is not read: the agent's account may not read
/var/log/mysql/error.log. The samples carry none of its errors. Run the agent in
the file's group: adm with Ubuntu's and Oracle's Debian packages, mysql with
Oracle's RPMs.`, and a plain line where it does not.

### A full capture when the server asks for one

As for PostgreSQL: the server can answer a cycle's closing call with
`capture-db <id>`, and the agent then runs the one-shot capture
`./yc -c db.yaml` would, beside the cycles and one at a time, in a directory
`yc-db-<timestamp>-<id>` under `storagePath`, every upload naming the target's
`id`. A `capture-db` that arrives while one runs is ignored, with a console
line. It opens three connections beside the held connection and the health
check's, which the user's limit of six leaves room for. Every other action is
ignored, with a console line.

**The full capture uses what the cycles last read.** It is started with what the
cycles last read that it may not be able to read itself, since a full capture
is usually asked for while something is wrong: the yes or no a cycle last
measured, and the error log's settings (`log_error`, `datadir` and
`log_error_services`). Where its own same-host check reaches no answer (no
connection, the server's clock or `Uptime` not read, or out of time),
`my_metadata.txt` writes the cycles' answer as `agent_on_db_host_by=carried`,
with no evidence, and a yes captures host data over the window, as a measured
one does. A carried no stops host capture, and is not reported as contradicting
`agentOnDbHost`. Where its connections are refused, the `my_metadata_agent`
block names the log those settings give and whether the agent can open it, and
`my_deadlocks.txt` still reads that log, from its end, trying it again at each
sample until it opens, so the capture then lasts its whole window. Its blocks
leave `innodb_print_all_deadlocks=` and `log_error_verbosity=` empty, which only
the server can say, and still name `fallback=`, though `my_buffer_pool.txt` holds
a deadlock only where its own connection opened; the file closes
`connect_failed` with the samples it took. Where the settings name no file
(`stderr`), the capture ends once its connections are refused. A full capture whose connections
open reads the database as a one-shot capture does: its own check and the log
the server names decide.

**The log before the incident.** The full capture also writes
`my_log_history.txt`, uploaded under `dt=myLogHistory`: every entry the server
logged from 15 minutes before the incident time to where `my_deadlocks.txt`
begins, at every level, read once as the capture starts. It reads to the end of
the log; only a line the server is still writing is left to the deadlock tail,
which begins where the history ended, in the file the history read, and follows
a rotation from there, so no deadlock report is in both files. A report InnoDB is
still writing as the history reads has its first lines in the history and the
rest in neither, since the deadlock tail copies a report from its start. The entries are placed by their own times. A line with no time
belongs to the entry before it and is placed with it, a deadlock report logged
below verbosity 3 included, so such a report that follows an entry older than
the window is left out, though it may be newer. A crash report is an entry of its
own, since up to 8.0.30 its first line has no date: one that follows the last
entry before the window is kept, as a restarted server's first line would be
older than the window if the crash were. Where the window starts before the
current file, the file a rotation renamed the log to, `<log_error>.1`, is read
too where it exists and is not compressed: Ubuntu's `mysql-server` package
compresses it at once and Oracle's packages rotate nothing, so it is read where
a site rotates by hand or with `delaycompress`. Each file is a block, oldest
first, under the log keys and `window_start=` and `window_end=`, when it read
the log's end. The file keeps the latest 10,000 entries and 16 MB, as written;
once an entry does not fit, no older one is kept, and the block says
`truncated=true` and counts the rest as `lines_dropped=`. It truncates an entry
over 256 KB, such as a crash report with a long statement, to end with `...`
(`events_truncated=`), and reads back through at most 256 MB of log
(`scan_truncated=true` and `skipped_bytes=` where it stops short, `read_errors=`
where a read fails). Where it did not find an entry older than the window, the
oldest block says `window_start_reached=false` and why, in
`window_start_reached_reason=`: `no_earlier_file`, `earlier_file_compressed`,
`earlier_file_unreadable`, `file_limit` (the window starts before
`<log_error>.1` too), `scan_limit` or `read_error`. An InnoDB monitor report
(`innodb_status_output`) is left out and counted as `monitor_reports_omitted=`;
one the server stopped writing, as a crash does, ends at the next entry. On
MariaDB, whose entries carry a local time with no zone, no entry is placed: the
history reads back to the file's start, and replaces each line of every entry.
Where the log cannot be read, the file says why as the cycles' log block does
(`reason=`, `log_access=`). Without a connection it reads the file the cycles'
settings name, as `my_deadlocks.txt` does. A one-shot capture writes no history.
The run's summary line for the file says where the history is short, as for
PostgreSQL: `10000 entries kept, 523 older ones dropped`, or `does not go back
the full 15 minutes before the incident (the earlier file is compressed)`.

**`-onlyCapture` is ignored under `-m3`,** and one installation monitors each
database, as for PostgreSQL.

## Which role to use

```sql
CREATE USER 'yc_monitor'@'%' IDENTIFIED BY '...' REQUIRE SSL;
GRANT PROCESS, REPLICATION CLIENT ON *.* TO 'yc_monitor'@'%';
GRANT SELECT ON performance_schema.* TO 'yc_monitor'@'%';
```

- `PROCESS` shows every session in `my_sessions.txt` (without it, only the
  agent's own), and is needed for `information_schema.innodb_trx` and `SHOW
  ENGINE INNODB STATUS`.
- `REPLICATION CLIENT` is needed for `SHOW REPLICA STATUS` and the binary log
  status.
- `SELECT` on `performance_schema` is needed for every other file.
- `my_storage.txt` lists only tables the role holds some privilege on. For the
  application's tables to appear, grant one on its schemas, for example
  `GRANT SELECT ON orders_db.* TO 'yc_monitor'@'%'` - which `explain: all` needs
  anyway.

A read the role may not make is not an error. Its block says
`reason=permission_denied`, the file is `status=complete`, and the read is asked
once per capture and remembered: every refusal counts once more in the server's
own error statistics, which `my_errors.txt` reads.

Most files also need `performance_schema` on. A server started with
`performance_schema=OFF` keeps its tables, but the ones its instruments fill
answer with no rows. Each block that reads one is then not asked: it says
`reason=performance_schema_off`, with no rows, which the spec calls data not
available because a required setting is off, not an error. The status and
variable reads, `information_schema.innodb_trx`, `my_buffer_pool.txt`,
`my_storage.txt` and `my_nondefault_settings.txt` are unaffected.
`my_replication.txt`'s mechanism is `unknown` unless the server is a replica,
and `my_metadata.txt` says `cpu_time_reason,performance_schema_off`.

## What a capture writes

Every artifact is a `my_*.txt` file in the bundle, uploaded under a type of its
own (`myMeta`, `mySessions`, and so on). The receiver may not know these types
yet; one it does not know accepts the upload and discards it with no error at
either end, so a reported success is not yet proof of arrival.

**An uploading run keeps no copy.** Once the uploads are done the agent deletes
the capture directory, as it does for every capture, whether or not each upload
succeeded. A refused upload is reported only in that file's line of the run's
output (`status code 500`, say), and the run still exits 0; a type the receiver
discards leaves no trace at all. To keep the files, run with `-onlyCapture`,
which uploads nothing and leaves the `.zst` bundle, or with `-d=false`, which
uploads and leaves the capture directory in place.

Read once, at the start:

- `my_metadata.txt` — the target as configured; the server's version,
  `version_comment` and `mysql_variant`; its uptime; the settings the other
  files depend on; `log_access` and `has_mysql_error_log_access`;
  `has_cpu_time_instrument_enabled` (with `cpu_time_reason` when false),
  `has_statement_memory_tracking`, `has_memory_instruments_enabled`;
  `agent_session_variables`, the variables the agent sets on its own sessions
  (see *What each connection is allowed to do*); the role's
  `has_process`, `has_replication_client` and `has_performance_schema_select`
  (direct grants; `enabled_roles` lists any active role, whose privileges are
  not listed); the base tables by engine (`innodb_tables_share`, among the
  tables the role can see); and the same-host verdict. Where its connection
  was refused, the `my_metadata_agent` block takes the place of the server's:
  the error log's settings and location and the same-host verdict, as far as
  the agent knows them without the server.

At the fast speed:

- `my_sessions.txt` — `performance_schema.threads` with each session's
  `program_name` (the agent's own are `yCrash-DB-Agent`), at most 1000; and
  `information_schema.innodb_trx`.
- `my_lock_waits.txt` — `data_lock_waits`, and pending `metadata_locks`.

At the normal speed:

- `my_capacity.txt` — `Threads_connected`, `Threads_running`,
  `Aborted_connects`, `Questions`, `Threads_cached`, `Threads_created` and
  `Connections`. `Threads_connected` includes the agent's three connections.
- `my_errors.txt` — `events_errors_summary_global_by_error`, every error raised
  at least once.
- `my_timeouts.txt` — the counts of errors 1205 (lock wait timeout), 3024
  (`max_execution_time`) and 4031 (session closed for inactivity), and
  `Aborted_clients`. **Not a log tail**, as the spec has it: the server writes
  none of these to its error log.
- `my_memory.txt` — the buffer pool's size and pages, the temporary-table spill
  counters, memory by connection, and the prepared-statement, InnoDB and
  Performance Schema memory instruments. With `memory/%` instruments off, the
  instrument blocks read zeros.
- `my_buffer_pool.txt` — `SHOW ENGINE INNODB STATUS`, as text (`format=text`,
  `bytes=`).
- `my_replication.txt` — the replica's status; failing that, the Group
  Replication members; failing that, Galera's `wsrep_%` status. Then the binary
  log's position and retention. `mechanism=` on the binary log block says which
  was found, `unknown` where a check was refused or failed. Galera is a node
  with a provider loaded, which `wsrep_provider_name` names, and not any
  `wsrep_` row as the spec has it: MariaDB reports the base variables
  (`wsrep_cluster_size` 0, `Disconnected`) with none loaded, and a node cut off
  from its cluster reports much the same status, still naming its provider.
- `my_prepared_statements.txt` — every prepared statement, by owning thread.
- `my_slow_queries.txt` — the 100 digests with the most time, keyed by
  `(schema_name, digest)`, with `quantile_95`, `quantile_99`, `max_timer_wait`
  and `sum_errors` beside the totals. The first three are cumulative since the
  last statistics reset, and every timer is in picoseconds. A column this
  server cannot fill - `sum_cpu_time` before 8.0.28 or with its consumer off,
  the memory columns before 8.0.31 or with the `memory/%` instruments off, when
  the server reads zero for them - is empty and named in `unavailable=`, never
  written as zero.
- `my_explain.txt` — see *`explain`*.

Every 10s, whatever `frequency` is, on the normal-speed connection:

- `my_deadlocks.txt` — the error log's tail: see *Deadlocks*.

Read once, only in a full capture the server asks for under `-m3`:

- `my_log_history.txt` — the error log from 15 minutes before the incident: see
  *A full capture when the server asks for one*.

At the expensive speed:

- `my_nondefault_settings.txt` — every variable whose source is not
  `COMPILED`, with its current global value. MySQL marks a variable `DYNAMIC`,
  with the account as `SET_USER`, after a session-scope `SET` from any session,
  until the server restarts, so the agent's own session settings appear here
  with their global values untouched. They are written, not dropped: a row
  named in `my_metadata.txt`'s `agent_session_variables` with `SET_USER` the
  agent's account is the agent's.
- `my_table_stats.txt` — the 100 most-read index uses; an empty `INDEX_NAME` is
  a full scan.
- `my_storage.txt` — the 100 largest tables outside the system schemas. The
  sizes are the server's cached statistics, up to
  `information_schema_stats_expiry` old (a day by default); the agent does not
  ask for fresh ones, which would open every table.

Every sample block of a periodic file carries the same two header lines as the
PostgreSQL files (`capture_id`, `target_id`, `engine=mysql`, `engine_version`,
then the sample line), with `db=` the connection's default schema.
The three top-100 reads - `my_slow_queries.txt`, `my_table_stats.txt` and
`my_storage.txt` - also say how many rows there were before the 100, as
`rows_total=`, and `truncated=true` where that is more than they wrote.
`my_deadlocks.txt`, a log tail, keeps one header line per block, as
`pg_deadlocks.txt` does.

## Deadlocks

`my_deadlocks.txt` copies every deadlock report the error log gains during the
window, read from its end at the first sample and then every 10s, at most 16 MB
a read. Two things must both hold for there to be any:

- `innodb_print_all_deadlocks=ON`, which makes InnoDB write every deadlock to
  the error log; and
- `log_access=direct`: the agent can open the file `@@log_error` names. The
  official Docker image logs to `stderr`, which is no file at all. Where the
  open fails, `my_metadata.txt`'s `log_open_error` says how: `not_found`, a
  path the agent cannot see (the server's, in another container or machine),
  or `permission_denied`, a file it may not read. The log is 0640, so an agent
  on the database host is refused it unless it runs in the file's group: `adm`
  with Ubuntu's and Oracle's Debian packages, `mysql` with Oracle's RPMs.

Telling one report from the next takes a third, `log_error_verbosity=3`.
InnoDB opens each report with a `[Note]`, and the default verbosity of 2 drops
notes, leaving only the dump: two reports with nothing logged between them read
as one, and nothing says which transaction was rolled back. Each block says
`log_error_verbosity=`, and below 3 its `matched=` counts stretches of dump
text, not deadlocks; the count of deadlocks is `ER_LOCK_DEADLOCK` (1213) in
`my_errors.txt`.

Without the first two the only deadlock the server shows is its most recent,
in `SHOW ENGINE INNODB STATUS`'s LATEST DETECTED DEADLOCK, which
`my_buffer_pool.txt` already captures every sample; the deadlock file's blocks
say so (`fallback=`), whichever of the two is missing. With the setting off and the
log readable, the log is still read, in case the setting is turned on during
the window. Where the log could not be read, the console says so once, as the
capture ends: `The MySQL error log was not read: <why>. This capture has only
the latest deadlock, which InnoDB keeps in its status.`, followed by what would
let the agent read it where it runs on the database's machine or cannot tell,
and as a plain line, with no fix, where it does not. On Amazon RDS and Aurora the log is not a file the agent can read.

A rotation is followed as soon as another file is at the log's path, and a log
truncated in place is read again from its start, whether it is now shorter than
where the last read ended or has grown back past it (its first bytes changed);
either says `rotated=true`. In a full capture that writes the log history, the
file begins where the history ended, in the file the history read (see *A full
capture when the server asks for one*).

The statement a crash report quotes is never copied. When `mysqld` crashes it
writes a report to the error log: a first line with the time and
`UTC - mysqld got signal` (`exception` on Windows), and later a `Query (` line
with the statement it was running, values included. Either line ends any
deadlock report still being read, and the crash report is left out.

## What leaves the database

Statement text keeps its statement and loses its values, in every file that
carries it: `PROCESSLIST_INFO`, `query_sample_text`, `SQL_TEXT`, and the
statements in deadlock reports and `SHOW ENGINE INNODB STATUS`. A string becomes
`'<redacted>'` inside its own quotes and prefix, a number `<redacted>`. A name
that starts with digits (`1st_quarter`) stays; digits with an exponent are a
number even with a word directly after them (`1e3abc` is `1e3`, then `abc`), as
the server reads them. A comment
keeps its markers and loses its text, `/*<redacted>*/`, `#<redacted>` and
`-- <redacted>`, since an application can write a user or a request into one; a
comment with no text, and the agent's own `/* yCrash-DB-Agent */`, stay. An
optimizer hint (`/*+ … */`) names tables, indexes and settings, and stays where
MySQL reads one, directly after `SELECT`, `INSERT`, `REPLACE`, `UPDATE` or
`DELETE`; anywhere else `/*+` is a comment and loses its text. An
executable comment (`/*! … */`) is SQL the server runs, and loses its values as
the rest of the statement does. A string, a comment or a backtick name the end
of the text leaves open is replaced to the end, and keeps only its opening quote
or marker (`'<redacted>`, `/*<redacted>`), since the text never closed it. Where a
string ends depends on the session's `NO_BACKSLASH_ESCAPES`, which no statement
records: `'O\'Brien'` is one string with it off and a string and a word with it
on. A string the two readings end at different quotes, as they do that one, is
replaced to the end of the statement as an open one is, since in one of them what follows it is a
value. A statement that sets a credential - `CREATE USER`, `ALTER USER`, `SET
PASSWORD`, `CHANGE REPLICATION SOURCE` and the like - is replaced past its first
two words, also where one of them sits in an executable comment (`CREATE
/*!50000 USER */ …`). MySQL 8.4 and 9 hand the agent such a statement already
rewritten, without the comment and with the password as `<secret>`, in the session
list, the digest sample and a prepared statement's text alike.
InnoDB's dumps print each locked row's bytes as hex and text; both are replaced,
as far as they go where the cap on one captured value cut the report inside them
(the block then carries `text_cut=1` and the report ends `...`).
A statement in them is redacted as a whole, however many lines it runs over. It
ends only at a line InnoDB writes, such as `RECORD LOCKS space id …`, `*** (1)
HOLDS THE LOCK(S):` or a section heading, matched whole, so a line of the
statement's own that starts the same way stays in it. A whole such line inside a
value of several lines, as a table of saved status reports holds, stays with the
value too, while the statement is whole and its string, quoted name or comment is
still open. InnoDB cuts a long statement (at 3,000 bytes; older 8.0 servers at
600 in the transaction list, and elsewhere where 1,023 bytes end with the thread
line), and a cut can leave a string open: a statement of one of those lengths
ends at the next InnoDB line, so the lock lines after it are kept. A value in
such a cut statement that holds an InnoDB line of its own is the case left: what
follows that line in the value is copied.

A replica's last errors (`Last_Error`, `Last_SQL_Error`, `Last_IO_Error`) are the
server's messages, not SQL, and the server quotes values into them without
escaping their quotes. Everything from a message's first quote to its last is
replaced; the error codes, worker numbers, log files and positions around it
stay. A message whose only quoted text is a GTID - the parallel applier's
"Worker 1 failed executing transaction '…'" - is kept whole, since it names the
transaction to skip or repair. A statement-based failure's `Query: '…'` keeps its
statement, with the values replaced as above. A plan keeps its table, index and column
names, its access types, and its costs and row estimates; every other string in
it has its values replaced - the conditions, each step's operation, and the
rewritten statement MySQL 9's plan format carries whole. MySQL writes a plan's
text itself, without the client's comments, and numbers the statement's query
blocks in it: `/* select#2 */` opens a block, and `select #2` or a `Select #2
(subquery in condition)` heading refers to one. Those numbers are no values and
tie each step to its part of the statement, so they stay. Its
aliases go too, `` AS `<redacted>` ``, since MySQL names an expression that has
none after its own text, so `'alice'` would come back as `` AS `alice` ``. The
columns of a table the plan builds for the statement - a derived table, a CTE or
a temporary table - are named by the statement in the same way, so the plan's
lists of them and every reference to one (`` `d`.`<redacted>` ``, `d.<redacted>`)
are replaced, and the table's own name kept; a base table's columns stay, also
where another part of the statement gives a derived table the same alias. A key a later version
adds is replaced until it is known to hold only names. When `EXPLAIN` fails on
a sample, the server's message can quote the statement, so the block's `error=`
is redacted as a replica's error is, from its first quote to its last. Each block counts its
replacements as `redacted=`.

**`my_log_history.txt` keeps every level,** where the other files take errors
and reports, so it carries what the server logs below `[ERROR]` too. Each
entry's line takes the cycles' log block's rule for an `[ERROR]` entry: from a
message's first quote to its last is replaced (the user and host of `Access
denied`, the database of `Aborted connection`), an InnoDB record to the line's
end, and a statement after `Query:` is redacted as SQL. Three messages carry
values that rule would miss:

- an unsafe statement's warning (`[MY-010908]`) ends with the statement after
  `Statement: `, which is redacted as SQL;
- `mysqld --initialize` logs the temporary root password with no quotes
  (`[MY-010454]`), which is replaced after `root@localhost: `;
- a restarted server writes the report its crash left into the log again, one
  `[System]` entry (`[MY-013951]`) for each of its lines, the crashed
  statement's included, measured on 8.0.46, 8.4.13 and 9.7.4; each takes the
  crash report's rules.

A deadlock report is written as `my_deadlocks.txt` writes it, and a crash report
as the cycles' log block writes it. Any other line with no time, such as a page
dump's, which holds the page's rows as hex and as text, is replaced by
`<redacted>` and counted as `untimed_lines_replaced=`; the few lines MySQL writes
there with fixed text stay (`InnoDB: End of page dump`, an assertion's advice
lines, `mbind: Operation not permitted`). An event's `SIGNAL` text is written
as read, as in the cycles' log block.

## What each connection is allowed to do

Each of the three connections opens with, in one statement before any
collector runs: `max_execution_time` of 5s (SELECT only), `lock_wait_timeout`
and `innodb_lock_wait_timeout` of 2s, `transaction_read_only`, a `wait_timeout`
longer than the longest window, and `time_zone='+00:00'`. Statements carry no arguments, so none is
prepared server-side and the agent never appears in its own
`my_prepared_statements.txt`. Every statement starts with
`/* yCrash-DB-Agent */`, the opening `SET` included, which names its variables
in the same order every time and so is one digest. The variables it sets are
listed in `my_metadata.txt` as `agent_session_variables`.

Some of the agent's own reads count in the server's error statistics, which
`my_errors.txt` and `my_timeouts.txt` read, like any other client's: a refused
read once (see *Which role to use*); each plan once, as the note `EXPLAIN`
raises, which the server counts under no error number (the row with an empty
`error_number`); a plan that waits out its lock bound once more, as 1205; and
each read of `information_schema.TABLES` by a role without access to the
data dictionary six times as error 3554 - `my_metadata.txt` at the start and
`my_storage.txt` at each expensive sample.

## A connection lost mid-capture

As for PostgreSQL, each connection is held for the whole window and never
reconnected: a new one would restart every delta baseline under the same
artifact. When the driver closes one, that connection's timeline stops at the
sample that found out, and every file sampled on it closes with
`status=connection_lost`, a `samples_written` below `samples_expected`, and the
driver's error in `connection_error=`. A file that already had all its samples -
`my_metadata.txt`, read once at the start - closes `complete`. The files on the
other two connections go on to the end of the window, and everything written is
in the bundle.

Besides a killed session, a broken network or a failover, a statement the server
has not answered within 10s - the agent's own deadline - closes its connection,
because the driver can end a statement only by closing the socket. A `SELECT`
does not get there: `max_execution_time` ends it at 5s with error 3024, the block
says `status=TIMEOUT`, and the connection stays open. A `SHOW` or `EXPLAIN` has
no server-side bound on its running time, only `lock_wait_timeout` on a wait,
and on a server that has stopped answering no statement has any. The server runs a statement the agent gave up on to its end, and the lost
connection counts once in `Aborted_clients`, which `my_timeouts.txt` reads.

So a stall ends the window for each connection with a statement waiting 10s on
it, and only those. With the server paused for 12s, 8s into a 30s window, the
fast connection's statement was in flight when the pause began: it reached the
deadline (`duration_ms=10002`), and both fast files closed `connection_lost`
with 2 of 9 samples. The normal and expensive connections sent their next
statements 4s into the pause and were answered 8s later; their files skipped
one tick and closed `status=partial`.

`connection_error=` says why the connection ended. A statement that reached the
10s deadline says `context deadline exceeded`, or `invalid connection: read tcp
…: i/o timeout` when the socket's own read deadline fired first. A session the
server closed - a `KILL`, a restart - says `invalid connection: unexpected EOF`
(the console says `the server closed the connection`).
