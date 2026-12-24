# PostgreSQL capture — setup

A `db:` block under `options:` in the `-c` YAML file selects a database as a
capture target, and its `engine:` says which: `postgres` here, `mysql` for the
MySQL capture (`docs/mysql-capture.md`). There is no CLI flag: presence of the
block is the switch, and credentials never go on the command line because
`ps -eLf` is captured into the same bundle.

```yaml
options:
  db:
    - id: orders-primary
      engine: postgres
      host: db.internal
      port: 5432
      database: orders_db
      username: yc_monitor
      password: ${YC_ORDERS_DB_PASSWORD}
      tls:
        verifyServerCertificate: true
        caFile: /etc/ycrash/ca.pem
      captureDuration: 120s
      frequency: 30s
      explain: logged
```

`db:` is a list of targets, and it takes exactly one: a run captures one
database. `engine` is required and has no default: it decides the port, the
defaults and the keys the entry takes, so a file without it is refused rather
than read as one engine or the other. It takes `postgres` or `mysql`, the
`engine=` every file this capture writes names; any other value, such as
`oracle` or `postgresql`, is refused at startup with what to write: `postgresql`
is answered with `engine: postgres`, any other with the two engines this agent
captures. `id` names that target and is required. It takes ASCII letters,
digits, `-`, `_` and `.`, starts with a letter or a digit, and is at most 64
characters long: `orders-primary` and `orders_db.eu-1` pass, while
`orders primary` and `-orders` are refused with a message that names the
character. Every sample the capture writes carries it as `target_id` (see *What
a capture writes*), and every request the capture sends to the yCrash server
carries it as `target_id=`, its host files' and its closing call included.
Monitoring names it on its samples and closing calls, and not on `top` and `df`
(see *Monitoring a database with `-m3`*). A block written without the leading
`- ` is refused with a message saying what to write, and so is an empty list or
a list of two, which the message names by id and engine; to capture two
databases, write a configuration file for each and run the agent once for each.

The variable in `password: ${...}` is any environment variable of the agent's;
`YC_ORDERS_DB_PASSWORD` is only an example. A name for each target keeps two
installations that share one environment file apart. A variable that is not set,
or is empty, stops the run before it connects, with the command that sets it:

```
ERR Stopped before connecting to your database: the environment variable YC_ORDERS_DB_PASSWORD is not set.

The password line in db.yaml is ${YC_ORDERS_DB_PASSWORD}, which tells the yc-360 script to pull your database password from the environment variable YC_ORDERS_DB_PASSWORD rather than from the file.

To set it, run this command with your database password in place of <your-password>:

    export YC_ORDERS_DB_PASSWORD='<your-password>'

Then run the yc-360 script again in the same terminal.
```

On Windows the message gives the PowerShell (`$env:NAME = '...'`) and Command
Prompt (`set "NAME=..."`) forms instead. Where part of the password is typed in
the file, the message names only the variables, never the typed part.

Every mistake in the `db:` block's values is listed in one message, numbered
when there are several, before the run connects; the list of arguments is not
printed with it.

`port`, `database` and `tls` may be omitted; they default to `5432`,
`postgres` and an encrypted connection whose certificate is not checked.
`captureDuration`, how long to capture, is required and has no default. It is
capped at `2h`, or at `24h` on a run with `-onlyCapture`, which saves the
capture locally and uploads nothing. A longer value is cut to the cap, with a
warning that says so. `-m3` ignores `-onlyCapture`, so under `-m3` the cap stays
`2h`. Under `-m3`,
`captureDuration` and `frequency` apply only to the full capture the yCrash server
asks for, and the startup refusals and warnings about them say so.

A value of the wrong kind, such as `port: five` or `tls: false`, is refused at
startup with the key, its line and what to write, for example `db.port (line 5)
must be a whole number, found "five"`.

A long `-onlyCapture` window needs disk space on the machine running the agent.
The files grow with every sample until the window closes, and most with the
number of sessions: `pg_sessions.txt` is sampled every `15s` at most and holds
up to 1,000 sessions and 5,000 locks each time. Each log-tail file still stops
at 32 MB for the whole window.

A key a postgres target does not take is refused at startup with its line,
inside `tls:` too, rather than ignored: a misspelled
`verifyServerCertificate: true`, dropped, would run with the certificate
unchecked.

Ctrl-C or `SIGTERM` ends the window early: each file closes with
`status=cancelled` (`pg_errors.txt`, which has no header lines, simply ends) and
is uploaded as a full window's would be, and the agent exits once the upload is
done. A second signal exits at once, abandoning what
has not been uploaded and leaving the capture directory in place.

### The file must be readable by its owner alone

On Linux and macOS the agent refuses to start when the `-c` file gives its
group or any other account access of any kind. `0600` and `0400` pass; `0644`
does not. The refusal is printed on its own, without the list of arguments, and
says who can read the file, why that matters and the command that fixes it:

```
ERR Stopped before connecting to your database: other users on this machine can read the configuration file db.yaml.

This file contains the password that the yc-360 script uses to connect to your database as yc_monitor. Any user or program on this machine that can read the file could in theory use it to connect as well.
The script only runs when the file's owner is the only one who can read it. Currently, every user on this machine can read it (-rw-r--r--, mode 0644).

To fix it, run this command, which lets only you read and change the file:

    chmod 600 db.yaml

Then run the yc-360 script again.
```

This holds whatever the password is, a `${VAR}` reference included: the file
still carries the host, port, user name and TLS file paths, and the message then
says the password is not in the file. It applies only to a file with a `db:`
block, so an application capture's configuration keeps whatever mode it has.

Each account that runs the agent needs a copy of its own. When another account
owns the file and the agent does not run as root, `chmod` is not yours to run:
the message gives the `cp` and `chmod` commands that put a copy only you can
read in your home directory, and the `-c` to run it with.

`chmod` does not change a file whose mode the mount sets. On a read-only mount,
such as a Kubernetes Secret volume, set the volume's `defaultMode` to `0400`.
Under WSL, a file on a Windows drive (`/mnt/c/...`) keeps the drive's mode,
usually `0777`, unless the drive is mounted with the `metadata` option: keep the
file in your Linux home directory. Windows files have no such mode bits, and
there the file is not checked.

### `tls` — how the connection is encrypted and checked

```yaml
    tls:
      enabled: true
      verifyServerCertificate: true
      caFile: /etc/ycrash/ca.pem
      serverName: db-prod-01.internal
```

| `tls:` | what the connection does |
| --- | --- |
| omitted, or `enabled: true` alone | encrypted; the server's certificate is not checked |
| `enabled: false` | plaintext, with a warning at startup |
| `verifyServerCertificate: true` | encrypted; the certificate must chain to `caFile`, or without one to the system's trust store, and name the server |

- **`caFile`** is the CA the certificate must chain to. Omitted while verifying,
  the system's trust store is used, and `pg_metadata.txt` says
  `target_tls_ca_file=system`. It is used only when verifying, so a `caFile`
  without `verifyServerCertificate: true` is refused rather than read as a
  request to verify.
- **`serverName`** is the name the certificate must carry, and the one sent to
  the server; omitted, it is `host`. It is how to verify a server reached by IP
  address, or by a name its certificate does not carry.
- **Nothing falls back.** A server that refuses TLS is a failed connection,
  never a plaintext one.
- **What is checked comes from this block alone.** A `root.crt` in `~/.postgresql`
  of the account that runs the agent, which `psql` and other libpq clients take
  as a request to check the chain, is not read, and neither is `PGSSLROOTCERT`.
- **Refused at startup:** `verifyServerCertificate: true` with `enabled: false`,
  and `caFile` or `serverName` with `enabled: false`.

**`sslmode` is no longer accepted.** A configuration that still has it is
refused at startup, and the message gives its `tls:` form:

| `sslmode` | `tls:` |
| --- | --- |
| `disable` | `{enabled: false}` |
| `require` | `{enabled: true}`, or no `tls:` at all |
| `verify-full` | `{enabled: true, verifyServerCertificate: true}`, with `caFile:` set to the file `sslrootcert` named, if any |
| `verify-ca` | none — `verifyServerCertificate: true` also checks the name; set `serverName` to the name on the certificate when connecting by IP |
| `prefer`, `allow` | none — both can fall back to plaintext |

`pg_metadata.txt` records the settings the connection used as
`target_tls_enabled`, `target_tls_verify`, `target_tls_ca_file` and
`target_tls_server_name`, and `target_sslmode` names the libpq mode they amount
to: `disable`, `require` or `verify-full`.

### `frequency` — how often the periodic artifacts are sampled

```yaml
    frequency: 30s
```

It defaults to `5m`, which suits a long capture: a two-hour window samples
twenty-five times. Each file is sampled at one of three speeds derived from it,
a fixed property of the file:

| speed | how often | files |
| --- | --- | --- |
| fast | `frequency`, at most every `15s` | `pg_sessions.txt` |
| normal | `frequency` | `pg_health.txt`, `pg_xid_age.txt`, `pg_replication.txt`, `pg_memory.txt`, `pg_capacity.txt`, `pg_slow_queries.txt`, `pg_explain.txt` |
| expensive | `frequency`, at least every `5m` | `pg_nondefault_settings.txt`, `pg_bloat.txt`, `pg_index_usage.txt`, `pg_tablespaces.txt` |

`pg_metadata.txt` and `pg_catalog_map.txt` are read once, at the start, and the
log tails every 10 seconds, whatever the frequency. Session and lock state is fast
because a blocking episode shorter than one interval can start and clear between
two samples unseen; table sizes and settings change slowly and cost more to read.

A frequency no shorter than the window leaves the normal- and expensive-speed
files with the opening and closing samples only, and the run warns that it will —
the default `5m` on a two-minute window does this, while `pg_sessions.txt` still
samples every 15 seconds. An incident capture that wants to see a blocking chain
form and clear sets `frequency: 30s`, as the example above does. A window shorter
than five minutes gives the expensive-speed files their opening and closing
samples only, whatever the frequency. A value below `5s` is raised to `5s` with a
warning, because each statement is bounded at `5s` and a faster cadence would let
one slow sample outrun the tick behind it. Whatever the value, the opening and
closing samples are always taken.

A sample that runs past its file's next tick is not caught up on. A tick that
fell due before the file's previous sample ended is skipped rather than run
late, so a slow database is never read faster than planned to make up lost
ground. The opening and closing samples are never skipped. The file's closing
block counts the skipped ticks in `samples_skipped=`, beside `samples_expected`
and `samples_written`, and says `status=partial`.

### `agentOnDbHost` — only for a database that cannot answer

```yaml
    agentOnDbHost: true
```

The agent works out for itself whether it is running on the database's machine,
and captures host artifacts only when it establishes that it is (see *Where to
run it*). This key declares the deployment where the check answers `unknown`.
The case that matters most is a database that is down, so there is no
connection and no backend process to look for — which is exactly when `dmesg`
holds the kill and `df` holds the full disk. An agent in a container of its own
is another.

It never overrides a measurement. A run that establishes the database is
elsewhere skips host capture anyway and logs the disagreement;
`pg_metadata.txt` records `agent_on_db_host_by=configured` whenever the
declaration, rather than a reading, is what authorised the capture. Under
`-m3`, the yes or no a cycle last measured decides in its place where a cycle,
or a full capture the server asks for, cannot check, and a carried no is not
reported as a disagreement (see *Monitoring a database with `-m3`*). Omitting it
is the default, and setting it on a machine that is not the database host files
that machine's readings under the database's name.

### `explain` — the one key that is off by default

`explain` decides whether the bundle carries query plans, and **omitting it is
how you say no**. There is no `explain: off`; delete or comment the line.

| value | what runs | what it costs |
| --- | --- | --- |
| *(omitted)* | nothing — `pg_explain.txt` is one `reason=explain_disabled` block | — |
| `logged` | plans `auto_explain` already wrote to the server log, copied out | nothing is sent to the database; needs the agent on the database host |
| `all` | the above, plus plans the agent asks the server for | captured query text is prepared on your database and its plan asked for, on every supported version; with the server log readable and the prerequisites below met, the values your application bound are planned too — they go to the server, and the plan in the bundle has them replaced |

Which queries get a plan follows `pg_slow_queries.txt`: each sample's 100
statements with the highest total execution time, heaviest first. Every distinct
query shape among them is attempted once, in the first sample it is seen in, and
never again, and a shape that never reaches the 100 is never attempted. A shape
is a query identifier in the connected database: the same
statement recorded under two roles is attempted once. The agent's own statements
are never attempted, whichever role ran them, and are counted as `excluded_self=`:
every statement the agent sends opens with the comment `/* yCrash-DB-Agent */`,
which `pg_stat_statements` keeps in its text, and a row recorded before that
marker existed is recognised by a query identifier the capture's own role also ran. A sample attempts at most ten, and the rest wait for the next
sample, so the shapes are explained as a drip across the window rather than a
burst at its start. Each block records
`first_seen=`, and each sample's summary says how many shapes still wait.

Under `all`, the agent asks the server for at most **five plans in a capture**,
each given two seconds; every `EXPLAIN` it submits counts, whether a plan comes
back or not. A shape whose plan `auto_explain` already logged takes that plan and
does not count, since it costs the database nothing. A logged plan is joined to
its shape by query identifier: the plan's own `Query Identifier:` line where
`auto_explain.log_verbose` writes one, otherwise the log record's (jsonlog
`query_id`, csvlog's column, or `%Q` in a stderr `log_line_prefix`). Only a line
of the plan itself counts: the same text in the statement, or in a string one of
the plan's expressions holds, names no identifier. With
neither, the plan is written with `reason=no_query_identifier`. Only
`auto_explain` plans are copied; `log_min_duration_statement`'s own `duration:`
lines are not. A plan the server is still writing when a sample reads the log is
read whole by the next sample; the window's last read writes the whole lines it
has and says `carry_dropped=true` for a line left unfinished. A shape attempted after the
fifth with no logged plan is written with `reason=plan_limit_reached`, and each
sample's summary counts those as `candidates_skipped_limit=`. Five in the order
shapes are first seen is a real limit on a database with many shapes: the first
five get the generated plans, whichever they are. A plan is cut at 1 MB.

`all` is the only setting in this block that makes the agent *write* to your
database connection rather than read from it, which is why it is opt-in and why
configuring it prints a warning. `EXPLAIN` never executes the statement — the
plan-capture code has no `ANALYZE` path at all — but it does plan it, which
takes `AccessShareLock` on every relation involved. See the privileges and
sensitivity sections below before turning it on.

## When the agent cannot connect

A connection the database refuses is reported once, on the console, before
anything else the run says about it. The line names the likely cause and the
settings to check, and ends with the driver's own error after `Details:`:

```
ERR PostgreSQL connection failed: nothing is accepting connections at localhost:5433.
    Check port and host in the db: block, and that the database is running.
    No database data was captured. Details: failed to connect to `user=yc_monitor
    database=orders`: 127.0.0.1:5433 (localhost): dial error: dial tcp
    127.0.0.1:5433: connect: connection refused
```

It is an error when no connection opened, so nothing was read from the
database. Where a full capture `capture-db` started can still open the log file
the M3 cycles read, which its log artifacts then read (see *Monitoring a database
with `-m3`*), the error says `Only the server log was read, from its file.` in
place of `No database data was captured.` It is a warning when only some
connections opened, which in practice means the server ran out of connection
slots partway through dialling. The warning says how many files were not
captured.

| What is wrong | What the line says |
| --- | --- |
| the port, or the database is not running | nothing is accepting connections at `host:port` |
| the host name | the host name `"…"` could not be resolved |
| the host address, or a firewall in the way | `host:port` did not answer within 5s |
| the database name | database `"…"` does not exist on the server |
| the username or the password | the server rejected the login of user `"…"`: the username or the password is wrong |
| the username, where `pg_hba.conf` trusts the connection; a role without `LOGIN`; or, with `tls` enabled, no `pg_hba.conf` entry admits this machine, user and database | the server refused user `"…"` on database `"…"`: the user does not exist, may not log in, or pg_hba.conf does not admit it from this machine |
| the role has no `CONNECT` on the database | user `"…"` may not connect to database `"…"` (no CONNECT privilege) |
| the server is starting, stopping or recovering | the server is starting up, shutting down or recovering, and is not accepting connections yet (a full capture adds `Run the capture again once the database is up.`; `-m3` tries again each cycle) |
| no free connection slot | the server has no free connection slot … |
| with `tls: enabled: false`, no `pg_hba.conf` entry admits this machine, user and database unencrypted (there may be only a `hostssl` one) | pg_hba.conf has no entry that admits user `"…"` on database `"…"` from this machine without encryption, then: If pg_hba.conf admits it with hostssl, set tls: enabled: true in the db: block; otherwise add an entry for it |
| `tls: enabled` against a server without TLS | tls is enabled for this target, but the server does not accept encrypted connections |
| a certificate `verifyServerCertificate` rejects | the server's TLS certificate failed verification |

**A wrong username reads the same as a wrong password.** With password
authentication, PostgreSQL refuses a user that does not exist with the same
answer as a wrong password, on purpose, so the line cannot say which of the two
is wrong. The server's own log tells them apart (`Role "…" does not exist`).
Where `pg_hba.conf` trusts the connection there is no password to check, and a
user that does not exist gets the "refused user" line instead, the same SQLSTATE
as a role without `LOGIN` and a connection `pg_hba.conf` does not admit.

A cause the table does not list is still reported, with the address or the
server's SQLSTATE, and its details; a failure the agent cannot name says so
(`failed for a reason the agent does not recognise`), and the driver's error after
`Details:` is the reason. A stop (Ctrl-C) during the dial is a warning, not an error. The password never appears in the line;
the driver's error names the user and the database, as it does in the
`connect_error=` row every file but `pg_errors.txt` closes with.

The run itself still completes. Every `pg_*.txt` file but `pg_errors.txt`, which
stays empty, closes with `status=connect_failed` (the run's result line for each says
`the connection failed (see the error above)`, not the driver's error again), the bundle is uploaded, and the agent exits as usual,
because the bundle's record of the failed attempt is what tells a database that
could not be reached apart from one that was never configured. In place of the
server block, `pg_metadata.txt` has a `pg_metadata_agent` block: the rows of the
server block the agent can fill without the server, which here say there was
nothing to go on (`log_access=unknown`, `agent_on_db_host=unknown` with
`agent_on_db_host_reason=no_connection`). Host capture is
skipped, since no connection means the agent cannot confirm it runs on the
database's machine. The console says nothing about host data after the error,
since the error is the explanation, except where nothing is accepting
connections at the target: there one line points to `agentOnDbHost`, for a
database that is down on this machine. After a wrong password or a wrong
database name the database is up, and no host line is printed.

## A database capture is its own run

A configured block makes the run a database capture and nothing else. Passing an
application target alongside it is refused before anything is captured:

```
ERR  A db: block and an application target can not run together -
     the database capture is a separate run. Use a configuration file with no
     database block for the application capture, or drop -p/-port and
     processTokens for the database capture.
```

That applies to every application target: `-p <pid>`, `-port <n>`, and `-m3`
with `processTokens` set.

**So the block does not go in the configuration file an existing deployment
already uses.** Give the database capture a file of its own:

```sh
./yc -c app.yaml -p 4821 -s <server> -k <key>   # application capture, no db: block
./yc -c db.yaml -s <server> -k <key>            # database capture, db: block, no PID
./yc -c db.yaml -m3 -s <server> -k <key>        # database monitoring, the same block on a loop
```

The third is the one combination with `-m3` that is allowed: the block and **no**
application target. That is database monitoring, described in the next section.

**A database written anywhere else is refused.** The file takes a database only
as a `db:` block under `options:`. A key the file does not take would otherwise
be dropped without a word, leaving the run with no database, so the agent stops
at startup with its line and what to write instead:

- a `db:` block at the top level of the file, outside `options:`;
- a `postgres:` or `mysql:` block, at the top level or under `options:`, the
  form earlier versions read: move its keys under `db:` and add `engine:`;
- a `databases:` list, at the top level or under `options:`.

## Monitoring a database with `-m3`

`-m3` with a `db:` block whose engine is `postgres`, and no application target,
monitors the database:
each M3 cycle takes one small sample of it and sends it to the yCrash server.
The block is the one a one-shot capture reads, and it is checked the same way,
`captureDuration` included, so one file serves both:

```yaml
options:
  db:
    - id: orders-primary
      engine: postgres
      host: db.internal
      database: orders_db
      username: yc_monitor
      password: ${YC_ORDERS_DB_PASSWORD}
      captureDuration: 120s
      frequency: 30s
```

```sh
./yc -c db.yaml -m3 -s <server> -k <key>
```

**The agent takes a sample every minute.** To change that, set `m3Frequency`
under `options:`; with a `db:` target its default is `1m`. It is the period
between samples: the first cycle starts at the next whole second after the agent
starts, and each later one a whole number of periods after it, however long the
cycle before took. Application monitoring keeps its own default, `3m`, and
instead waits `m3Frequency` after each cycle ends. With a `db:` target the value
must be at least `40s` and a whole number of seconds; any other is refused at
startup:

```
ERR  20s is too short an m3Frequency for database monitoring. With a db: target
     it must be at least 40s, and 1m is recommended: set m3Frequency: 1m in the
     configuration file.
```

**A cycle still running at the next one's time skips it.** A cycle starts only
at its scheduled time. If the cycle before is still running then, the agent
skips that start and waits for the following one; the same goes for starts
that pass while the machine is paused or when its clock moves forward. The
console warns, saying when the skipped cycles were due, and the next sample
counts them in `cycles_skipped=`. If it repeats while the machine runs, raise
`m3Frequency`. A slow database or yCrash server lengthens a cycle: each
upload and the cycle's closing call may take up to `httpClientTimeout`, 60
seconds by default. On the database's host `top` runs beside the reads, but
alone takes 40 seconds, and the cycle ends only once it has been sent, so at
`40s` every other cycle is skipped there; `1m` leaves room. When the clock moves
back, the agent waits until it reaches the next scheduled start, so no sample is
dated before one already sent, and warns when that is more than a period away.
It reads the clock at least once a period while it waits, so it notices within
a period when the clock is put right, and goes on from the next scheduled start.

**No read starts after the cycle's deadline.** The deadline is the period less
a margin of 15 seconds, or a quarter of the period where that is less: at `1m`
no read of the database starts after 45 seconds, at `40s` none after 30. A read
already running when the deadline passes is not stopped: each of its statements
ends within its own time limit, and the deadline never closes the connection.
The margin leaves room for that read, the upload and the cycle's closing call.
A cycle whose reads ran into the deadline still sends its sample, with the
blocks that need no read of the database (the target, the same-host answer and
the health check, whose monitoring role figures are then empty). Its last line
says `status=deadline_exceeded` and names the reads that did not start in
`blocks_not_read=`, and the console warns. If it happens often, the database is
answering slowly, and a longer `m3Frequency` gives the reads more time.

**Stopping the agent sends the sample in progress.** On Ctrl-C or `SIGTERM`, a
cycle taking its sample starts no further read of the database and no further
health check attempt. A read or attempt already running is not stopped: it
ends within its own time limit, as at the deadline. A cycle still connecting
finishes connecting, and the check of which machine runs the database still
runs. The sample is then sent as it stands: its last line says
`status=cancelled` and names the reads that did not start in
`blocks_not_read=`, empty when every read had run. Where the deadline had also
passed when a read was kept from starting, it says `status=deadline_exceeded`
instead, and a cycle that could not connect, or whose connection was lost,
says that. The cycle
sends no closing call after the sample, and does not wait for `top` and `df`
where it had started them beside the reads: what they have not sent when the
agent exits is not sent. It removes its directory, unless it had started them,
since they may still be writing into it, and the agent closes its connection to
the database and exits. It
waits for the cycle at most the cycle's margin, 15 seconds at `1m` and 10 at
`40s`; after that the agent exits without it, and that cycle's sample may not
reach the server. A second signal exits at once. A stop after
the cycle sent its sample, or between cycles, exits at once; a cycle still
running `top` then leaves its directory behind. A stop while a full capture the
server asked for runs (below) ends it early, as it ends a one-shot capture: its
files close `status=cancelled` and are sent, and the agent exits once they are
and, unless `-d` is off, its directory is removed.

**What each cycle sends:**

- `pg_m3.txt`, under a type of its own and the target's `id`. It has one block
  per read: the server's facts (version, connection limits, whether it is a
  standby, and the logging and statistics settings), each database's counters,
  the sessions by state and by what they wait on, lock waits, prepared
  transactions, the health check below with the monitoring role's own sessions
  against its connection limit, the sessions grouped by application, the
  `pg_stat_statements` counters of the 500 statements with the most execution
  time, the replication senders and slots
  (on a standby, the receiver and how far replay has got), and the size of the
  WAL directory. It also carries the target as configured, the same-host
  answer below, whether a full capture the server asked for is running (below),
  the server log's new error lines where the agent can read the log (below), and
  on the database's host the disk usage of the volumes that hold its data
  directory and WAL. A cycle that could not read the database
  still sends the file, saying why.
- `top` and `df`, on the database's host only, sent beside the reads (below).
- The cycle's closing call to the server, which names the target's `id`.

**One connection, held from cycle to cycle.** Every read goes over one
connection the agent keeps open, so that sampling goes on when the server has no
connection slot left, which is when the samples matter most. That connection
takes a slot for as long as the agent runs. When it is lost, the cycle's sample
says `status=connection_lost` with the error, the console warns, and the next
cycle opens a new one; after a stop the console does not say that. When it cannot be opened, the sample says
`status=connect_failed` with the error, and the console reports it as a one-shot
capture does (see [When the agent cannot
connect](#when-the-agent-cannot-connect)): once, and again only when the answer
changes. The first cycle that connects after refused ones says so, with how many
cycles were refused and since when: `PostgreSQL connection restored after 3
failed cycles (unreachable since 10:09:44).` A same-host answer the cycles had
before the outage is not described again after it.

**A health check on a new connection, every cycle.** A server with no
connection slot left still answers over the held connection, so each cycle also
opens a connection of its own, runs `SELECT 1` on it and closes it. It starts
with the cycle and runs beside the reads, with the held connection's session
settings and the same 5-second limit to connect. In a cycle that has to open
the held connection, the first or one after it was lost or refused, it first
waits for that connection to sign in or be refused, until at most a second
after the cycle's start: two sign-ins at the same moment to a server one slot
from its limit are often both refused, and the held connection is the one that
keeps the reads going. When an attempt fails, the next starts 14 seconds after
it ended, up to three attempts, and none starts in the 5 seconds before the
cycle's deadline: at `1m` the third starts by 39 seconds, at `40s` there is no
room for a third. At `58s` the wait costs the third when the host does not
answer: the cycle's sign-in and each attempt then run to their 5-second limit,
and two attempts are made. The sample's `health_check`
block has a row per attempt, with how long the connection and the statement
took and what failed; a refusal for want of a slot comes with the server's own
message, which says whose limit was reached. A failed health check does not
change how the cycle closes, and the sample is sent once the reads and the
health check have both ended. The health check signs in as the monitoring
role, beside the held connection: leave the role and the database room for
both under any `CONNECTION LIMIT`, or the health check is refused every cycle.

**Host data only on the database's host.** Each cycle checks whether this
machine runs the database, as a one-shot capture does and with the same
10-second limit (see [Where to run it](#where-to-run-it)). Where it does, `top`
and `df` start as soon as the check has answered and run beside the reads, each
sent on its own; the cycle's closing call waits for them. The sample then also
has a `host_volumes` block, one row per directory, the data directory and its
`pg_wal`, with the size of the volume that holds it and the bytes used on it.
Space the volume keeps for the superuser counts as used, so a volume with only
that space left reads as full. A directory that cannot be measured keeps its
row, with `error` set to `permission_denied`, `not_found` or `other`. Elsewhere
`top`, `df` and `host_volumes` are left out, the sample's
`agent_on_db_host_reason` says why, and the console says so, in one line, whenever
the answer changes: a measured no is an information line; an unknown answer is
a warning where a step would fix it (run the agent with `--pid=host`, or as the
`postgres` OS user) and an information line otherwise. A yes that came from
`agentOnDbHost: true` says that it was declared, not that it was confirmed.
Each cycle also prints one line in words for its sample, for example
`orders-primary: sample sent; PostgreSQL was read.`, followed by the sample's
`status=`, `sent=` and `agent_on_db_host=` keys in parentheses.

**The last answer holds through an outage.** A cycle that cannot check, because
it has no connection, the check's statement failed or the check ran out of
time, keeps the last yes or no a cycle measured: the sample says
`agent_on_db_host_by=carried`, with that answer's reason and no evidence, and
the console says so. So while the database is down on this machine, `top`, `df`
and `host_volumes` are still sent, the volumes those of the directories the
database last named, which is when they matter most. A check that answered
`unknown` is not kept. `agentOnDbHost: true` counts only until a cycle has
measured a yes or a no; from then on the last measured answer decides.
`host_volumes` says `reason=no_connection` while no cycle has connected since
the agent started, and `reason=settings_unread` where cycles connected but no
read of the server's settings has named the directories.

**The server log's errors, where the agent can read the log.** Each sample has a
`log_error_lines` block with the entries the server logged at `ERROR`, `FATAL`
or `PANIC` since the cycle before, deadlocks and statement timeouts among them.
It reads the log file the server names, as a one-shot capture's log artifacts
do, so it needs `log_access=direct` (see [`log_access` is a permission, not a
location](#log_access-is-a-permission-not-a-location)); where the agent cannot
read the log, the block says why in `reason=`, with no lines and no `matched=`.
A role with `LOGIN` alone is not told where the log is, and reads
`reason=unresolved`. The cycle that first opens the log starts at its end, so
nothing logged before is sent. Of a stderr entry only its first line is sent,
prefix included; the `DETAIL`, `HINT`, `CONTEXT` and `STATEMENT` lines after it
are not. Of a csvlog or jsonlog record eight fields are sent: the time, level,
error code, message, role, database, application name and process type. A
cycle sends the first 200 lines and counts the rest in `lines_dropped=`. In
csvlog and jsonlog the monitoring role's own entries are left out and counted in
`monitoring_user_lines=`; a stderr line names no role, so there they are sent
with the rest. The levels are matched by their English names, as the one-shot
capture's log artifacts match theirs, so a translated level, such as German's
`FEHLER`, is not matched. The console says so on the first cycle that does not
read the log, and again when that changes: why, and what would let the agent
read it, as a warning where the agent runs on the database's machine or cannot
tell; a plain line where it does not, since that log is out of its reach. A
cycle that cannot connect is passed over, since its connection error says why;
a new log file at a rotation is not a change. Where the log is read after it was
not, a line says so.

The values a message quotes are replaced with `<redacted>`, as in
`pg_errors.txt` (see [What leaves the database](#what-leaves-the-database)).
That rests on the messages being in English: where the server's `lc_messages`
is not `C`, `POSIX` or an English locale, or is empty, which leaves the language
to the server's environment, or was set other than for the whole server (for
roles, a database or a session), each message is replaced whole, and the level
and error code stay.
So is each message until a cycle has read `lc_messages`; the last value read
holds through an outage.

The log is read on while the database is down: a cycle with no connection still
reads what the log gained, and follows a rotation through the data directory and
log settings the database last named, so the `FATAL` and `PANIC` lines of a
crash or a restart are sent. The log settings are read again in every cycle that
connects, so a log the server starts writing while the agent runs is found; the
block that first reads it says `resolved_late=true`, since what the log held
before is not sent. Once the settings say `logging_collector` is off, the log the
agent has open is read to its end and closed, and the blocks after it say
`reason=collector_off`.

**A role only the agent signs in with.** The samples leave the monitoring role's
own sessions out of every session count, and its statements out of the
statement list, so that the agent does not report itself. A role the
application also signs in with would hide the application's sessions and
statements too. Grant the role `pg_monitor`, as for a one-shot capture (see
[Which role to use](#which-role-to-use)). A role with `LOGIN` alone still runs.
The sample then says `has_pg_read_all_stats=false`, the session counts and the
statement list say how many rows they could not see (`hidden`,
`statements_hidden`), the sessions grouped by application come back empty,
other roles' replication rows hold only their `pid` and `application_name`, and
the WAL directory's block says `reason=permission_denied`, as does
`host_volumes` on the database's host, since such a role may not read where the
data directory is.

**Statement texts are sent once each, and redacted.** A listed statement's
counters go in every sample. Its text goes in each sample until the server
answers one of them with success. It is sent again only over a new connection,
or when the statement drops out of the list and comes back. Each text is cut at
1,000 characters, and its values are replaced with `<redacted>`, as in
`pg_slow_queries.txt` (see [What leaves the
database](#what-leaves-the-database)). Where reading the texts fails or runs out
of time, the agent waits 15 cycles before it tries again.

**Every read has the 5-second limit a one-shot capture's statements have.** On
a server holding so many locks that reading `pg_locks` takes longer, in the
order of a million, that read is cancelled in every cycle: the sample's lock
block says `status=TIMEOUT`, and the server logs one
`ERROR: canceling statement due to statement timeout` a cycle.

**A full capture when the server asks for one.** The server can answer a
cycle's closing call with `capture-db <id>`, naming the target's `id`. The agent
then runs the one-shot capture `./yc -c db.yaml` would, over the block's
`captureDuration` and `frequency`, and uploads it. Its uploads carry the time
the server gave for the incident, so that the server files them with it, or the
time the request arrived where the server gave none the agent could read, and
every one names the target's `id`. It runs beside the cycles, which go on taking
and sending their samples, and one at a time: a `capture-db` that arrives while
one runs is ignored, with a console line, and each sample says whether one is
running and since when (`deep_capture_running` and `deep_capture_started`). It
writes into a directory of its own under `storagePath`,
`yc-db-<timestamp>-<id>`, and removes it after its last upload unless `-d` is
off. It opens three connections, one per speed, beside the held connection and
the health check's: leave the monitoring role and the database room for six
under any `CONNECTION LIMIT`, the sixth for a new held connection while the
server still counts one just lost. Where it finds no slot, its files say
`connect_failed`, as a one-shot capture's do, and the samples go on over the
held connection. Every other action is ignored, with a console line: a
`capture-db` naming another `id`, and `capture <pid>`, since a process is
captured by its application's own installation (see [A database capture is its
own run](#a-database-capture-is-its-own-run)).

**The full capture takes what the cycles know.** It is started with what the
cycles last read that it may not be able to read itself, since a full capture
is usually asked for while something is wrong: the yes or no a cycle last
measured, the log settings and the log file the cycles read, and the log's
language and time zone. Where its own same-host check reaches no answer
(no connection, a failed statement, or out of time), `pg_metadata.txt` writes
the cycles' answer as `agent_on_db_host_by=carried`, with no evidence, and a yes
captures host data over the window, as a measured one does. A carried no stops
host capture, and is not reported as contradicting `agentOnDbHost`. Where its
connections are refused, `pg_deadlocks.txt`, `pg_timeouts.txt`,
`pg_checkpoint_log.txt` and `pg_errors.txt` still read the log, from its end
when the window opens: the file the cycles read, where the agent can still open
it (`log_resolved_by=m3`), or else the file `current_logfiles` or the log
directory names under the cycles' settings. They follow a rotation the same
way, except where the cycles found the file through `pg_current_logfile()`,
which needs a connection; and they close `connect_failed` with the samples they
took. `pg_errors.txt` has no header line to say either, and holds only the
entries it read. Where the agent can open the cycles' file, the console's
connection error says that only the server log was read. `pg_metadata_agent`
names the file, the log settings, the data directory, `lc_messages` and
`log_timezone`. A full capture whose connections open reads the database as a
one-shot capture does: its own check and its own log settings decide.

**The log before the incident.** A full capture that `capture-db` starts also
writes `pg_log_history.txt`, uploaded under `dt=pgLogHistory`: every entry the
server logged from 15 minutes before the incident time to where the capture's
log tails begin, at every level and each whole, read once as the capture
starts. It reads to the end of the log; only an entry the server is still
writing, whose last line has not ended, is left to the tails. The tails begin
where the history ended, in the file it read last, and follow a rotation from
there, so no entry is in two files and none falls between them. The entries are placed by
their own times, read in `log_timezone`: an abbreviation such as `EST` names no
zone by itself, and `UTC` and `GMT` are read as offset 0 in any zone, as entries
written before `log_timezone` changed may be. Where the window crosses a
rotation, the files before the current one are read too, those `log_directory`
holds under `log_filename`'s pattern, newest first by when they were last
written, or by name where two were last written in the same second, at most 32
of them; each file is a block, oldest first, under the log tails' keys and
`window_start=` and `window_end=`, when it read the log's end. The file keeps the
latest 10,000 entries and 16 MB, as written; once an entry does not fit, no older
one is kept, and the block says `truncated=true` and counts the rest as
`lines_dropped=`. It cuts an entry over 256 KB, whatever its number of lines, and
reads only the first 1 MB of a longer one (`events_truncated=` counts both). It
reads back through at most 256 MB of log (`scan_truncated=true` and
`skipped_bytes=` where it stops short, `error=` where a read fails), and counts a
csvlog or jsonlog stretch that does not read as a record as `events_unreadable=`.
Where it did not find an entry older than the window, the oldest block says
`window_start_reached=false` and why, in `window_start_reached_reason=`:
`no_earlier_file`, `file_limit`, `scan_limit`, `read_error`,
`entries_without_time` (more than 100 entries in a row without a time, which it
cannot place among the others) or the reason a file before it could not be read.
Where the entries cannot be placed, a block says why in their place:
`reason=no_entry_times` where `log_line_prefix` writes no time (`%m`, `%t` or
`%n`) or a file's entries carry none, `reason=timezone_unknown` where the agent
cannot load `log_timezone`. A file before the current one that cannot be listed,
opened or placed has a block of its own, with the reason a log tail would give (a
role that may not read `log_directory` is not told where the earlier files are),
and the history stops there. A repeated hour is placed by its abbreviation (`CEST`
or `CET`). In stderr an entry at
a level the tails do not know, such as German's `FEHLER`, is read as part of the
entry before it and placed with it. Without a connection it reads the file the
cycles read, as the tails do. A one-shot capture writes no history. The run's
summary line for the file says where the history is short: `10000 entries kept,
523 older ones dropped`, `does not go back the full 15 minutes before the
incident (the log has no earlier file)`, or `no entries written (log_line_prefix
gives the entries no time)`.

**`-onlyCapture` is ignored under `-m3`.** It is cleared at startup, with a
warning that says so, and every cycle uploads. A database capture that has to
stay local is the one-shot run: `./yc -c db.yaml -onlyCapture`.

**One runner per database.** See [One sampler per cluster](#one-sampler-per-cluster).

## What a capture writes

Every artifact is a `pg_*.txt` file in the bundle, uploaded under a type of its
own. Read once, at the start:

- `pg_metadata.txt` — the target as configured, its `id` and `tls:` settings included;
  the server's version, settings and capabilities; its uptime as
  `uptime_seconds`; the same-host verdict and what it decided; and the
  tablespace locations. Where its connection was refused, the
  `pg_metadata_agent` block takes the place of the server's: the log's settings
  and location and the same-host verdict, as far as the agent knows them without
  the server.
- `pg_catalog_map.txt` — the names the OIDs in `pg_locks` resolve to:
  `pg_class` (tables, indexes, materialized views and partitioned tables),
  `pg_namespace` and `pg_database`, every row, unsorted and uncapped. The first
  two are the connected database's own catalogs, so a lock in another database
  keeps its OIDs, and so does a lock on a view, a sequence or a TOAST table.

Read at the file's speed (see *`frequency`*), from the opening sample to the
closing one:

- `pg_sessions.txt` — `pg_stat_activity` and `pg_locks`, with the values in the
  statement text replaced (see *What leaves the database*). It is also where
  the server counts connections, by application and role, keeping only rows
  whose `backend_type` is `client backend`. A sample holds at most 1000
  sessions; `sessions_total` is how many there were, so above 1000 the counts
  by application and role cover only the sessions written.
- `pg_health.txt` — `pg_stat_database`, every database in the cluster, up to
  1,000 a sample; `databases_total` is how many there were, and
  `truncated=true` says there were more.
- `pg_xid_age.txt` — each database's transaction-ID age, `age(datfrozenxid)`,
  oldest first and `template0` included: how far each is from wraparound.
- `pg_replication.txt` — the WAL senders, and the replication slots with
  `retained_bytes`, the WAL each slot holds back. On a primary that is measured
  from `pg_current_wal_lsn()`. A standby cannot call that, so there it is
  measured from the greater of the WAL received and the WAL replayed
  (`pg_last_wal_receive_lsn()`, `pg_last_wal_replay_lsn()`): after the standby
  restarts, the WAL received is behind what it has already replayed until the
  primary writes again, and there is none until it streams. On a primary and a
  standby alike, the column is empty only for a slot with no `restart_lsn`.
  The slots carry the view's columns up to PostgreSQL 19's
  `slotsync_skip_reason`, why the last sync of a slot to a standby was skipped.
  A column the server is too old to have is empty, and on a block with slots
  `optional_columns=` names the ones it has.
- `pg_nondefault_settings.txt` — every setting not at its built-in default, with
  passwords replaced (see *What leaves the database*).
- `pg_memory.txt` — `pg_shmem_allocations`, the server's shared memory by
  allocation, largest first. There is no per-connection figure; where
  `host_artifacts=captured`, `top` has each backend's resident and shared memory.
- `pg_capacity.txt` — the checkpoint counters, a block per view under the
  view's own column names (`pg_stat_bgwriter` before PostgreSQL 17;
  `pg_stat_checkpointer`, `pg_stat_bgwriter` and `pg_stat_io` from 17); the
  connected database's commits, rollbacks, cache hits, reads and temporary
  bytes; and WAL volume. It does not count connections; `pg_sessions.txt` does.
  From 17, `buffers_backend` is summed from `pg_stat_io` and counts what it
  counted before 17, apart from the few sync requests a `CREATE TABLE` or
  `DROP TABLE` makes without writing a buffer.
- `pg_bloat.txt` — `pg_stat_user_tables` with table and index sizes, including
  `seq_tup_read`, the rows sequential scans have read, and `last_analyze`,
  `last_autoanalyze` and `n_mod_since_analyze`: when the planner's statistics
  were last taken, and how many rows have changed since. Each sample holds the
  50 tables with the most dead tuples and the 50 whose sequential scans have
  read the most rows, a table in both written once, so at most 100 rows;
  `tables_total` is how many tables they were chosen from, and
  `truncated=true` says the lists left some of them out. Each sample ranks
  afresh, so a table can be in one sample and not the other.
- `pg_index_usage.txt` — `pg_stat_user_indexes` with each index's size, and
  from `pg_index` whether it is a primary key (`indisprimary`) or unique
  (`indisunique`). Each sample holds the 50 least-used indexes, the largest
  first where the scan counts tie, and the 50 most-used, an index in both
  written once; `indexes_total` is how many indexes they were chosen from, and
  `truncated=true` says the lists left some of them out. The least-used list
  leaves out primary key and unique indexes: they enforce a constraint and
  cannot be dropped as unused, and they sit at zero scans on a table that is
  written to but never looked up by its key. The most-used list holds every
  kind. The sizes are read in the same statement as the scan counts, so a
  filesystem slow enough to run that statement past its 5s limit loses the
  sample.
- `pg_tablespaces.txt` — each tablespace's size.
- `pg_slow_queries.txt` — `pg_stat_statements`, including `stddev_exec_time`
  and `max_exec_time`, with the values in the statement text replaced. Each
  sample holds the 100 statements with the highest `total_exec_time`, heaviest
  first; `statements_total` is how many statements they were chosen from, and
  `truncated=true` says there were more than 100. The ranking is by totals
  since the statistics were last reset, not by time spent inside the window, so
  a statement that only became slow during the capture can be below the 100,
  and a statement can be in one sample and not the other.
- `pg_explain.txt` — query plans, when `explain:` is set, their constants
  replaced.

In these twelve files each sample block begins with two header lines. The
first names the capture: `capture_id`, one UUID for the run and the same in
every file; `target_id`, the configured `id`; the engine and its version,
`engine_version`, the server's `server_version_num` (`170004` for 17.4). The
second describes the read: `sample_id`, the sample it belongs to; `source`,
what was read; `start_ts`, `end_ts` and `duration_ms`, when its statements ran
and how long they took; `status`; `rows`, how many rows the block holds (plans,
in `pg_explain.txt`); and `truncated`, whether a cap cut them or a top list
left some out. `status` is `OK`, `ERROR` for a statement that failed,
`TIMEOUT` for one the server cancelled at its 5s limit or that ran out the
agent's own time, and `TRUNCATED` for a plan cut at its size cap. A block
with nothing to show by design — a view the role may not read, an extension
that is not created — is `OK` and says why with `reason=`. The rest of each
file, and the files read once and copied from the log, keep one header line,
except `pg_errors.txt`, which has none; `pg_metadata.txt` records the
`target_id` in its target block.

Copied from the server's log every 10 seconds, where the log is readable (see
*Where to run it*): `pg_deadlocks.txt`, `pg_timeouts.txt`,
`pg_checkpoint_log.txt` and `pg_errors.txt`.

`pg_errors.txt` holds every entry the server logged at `ERROR`, `FATAL` or
`PANIC` during the window, except the deadlocks and timeouts the two files before
it copy, so no entry is in two files. Each comes with the lines that belong to it
— `DETAIL`, `HINT`, `QUERY`, `CONTEXT`, `STATEMENT` — as the server wrote them,
the values in statements and quoted values replaced (see *What leaves the database*), in
whichever log format the capture reads (jsonlog, then csvlog, then stderr); the
entry's level decides. The file holds those entries alone, with no header line,
so it reads as the server's own log. It is therefore empty both when nothing was
logged and when the log could not be read, and an empty file stays in the bundle
and is not uploaded. Like the other log tails it stops copying at 32 MB, keeping
the window's first errors. What the other log files' headers say, the run's
summary line for this file says instead, on the console and in the agent log:

```
pg_errors.txt written (370/370 samples); 0 log entries copied; empty file, not uploaded
pg_errors.txt written (12/12 samples); log file not read (cannot open /var/lib/postgresql/data/log/postgresql-2026-12-03_111123.log); empty file, not uploaded
pg_errors.txt written (360/360 samples); 81234 log entries copied, size limit of 32 MB reached, later entries not copied; …
```

It gives the entries copied (only where the log was read), why the log was not
read and in how many samples (`cannot open <path>`, `this role cannot see where
the log is`, `no log file where the settings point`, `logging_collector is off`,
`log settings not read`), the 32 MB limit, the log
skipped unread when more than 16 MB arrived between two reads, the times the log
file was truncated while read, the entries cut at 256 KB, and the unfinished
lines dropped at a gap or at the window's end. The levels are matched by their
English names, as the other log tails match theirs. jsonlog always writes them
in English; stderr and csvlog write them in the server's language, so on a
German server an `ERROR`, logged as `FEHLER`, is not matched there, and in
stderr its lines are read as part of the entry before them, where they are
replaced whole (see *What leaves the database*).

A full capture that the server asks for under `-m3` also writes
`pg_log_history.txt`, the log from 15 minutes before the incident (see
[Monitoring a database with `-m3`](#monitoring-a-database-with--m3)).

## Which database to name

**Name the application database. The default is `postgres`, and it costs you four
of the eighteen artifacts — silently, with all four files reporting `status=complete`.**

`database:` is optional and defaults to `postgres`, which exists on effectively
every cluster. Most of the artifacts do not care which database you connect
through. Four of them care completely:

- `pg_bloat.txt` reads `pg_stat_user_tables`, which only ever shows the connected
  database's tables. Pointed at `postgres`, it captures a column header and no
  rows.
- `pg_index_usage.txt` reads `pg_stat_user_indexes`, the same view family, and
  shows the connected database's indexes only. Pointed at `postgres`, the same
  column header and no rows.
- `pg_slow_queries.txt` reads `pg_stat_statements`, and this one is the
  surprising case. The extension holds statistics for the **whole cluster**, but
  its view exists only in the databases where `CREATE EXTENSION` was actually
  run. So a capture connected to `postgres` while the extension lives in
  `orders_db` has nothing to read — no query statistics at all, on a cluster
  where they are all being collected.
- `pg_catalog_map.txt` names the OIDs `pg_locks` holds, and its `pg_class` and
  `pg_namespace` blocks are the connected database's own catalogs. Pointed at
  `postgres`, it names `postgres`'s tables, so a lock on one of the
  application's tables keeps its bare OID.

`pg_slow_queries.txt` says so, in the file, rather than leaving you to work it
out:

```
# ... source=pg_stat_statements ... library_loaded=true reason=extension_absent ...
```

`reason=` is one of four, and they have four different remedies:

| `reason=` | What happened | Fix |
| --- | --- | --- |
| `extension_absent` | No `pg_stat_statements` in this database | `CREATE EXTENSION pg_stat_statements` here, or point `database:` at the one that has it |
| `not_in_search_path` | Installed in a schema this session does not resolve — `extension_schema=` names it, `schema_usage=false` means the role lacks USAGE on it rather than the path being wrong | Add the schema to the role's `search_path`, or `GRANT USAGE` on it |
| `extension_too_old` | Below the 1.8 floor — `extension_version=` says which | `ALTER EXTENSION pg_stat_statements UPDATE` (one command, no restart) |
| `library_not_loaded` | The extension objects exist but the library is not in `shared_preload_libraries` | Add it and restart |

None of the four is an error: the capture worked, and what it found was a
configuration. `library_loaded=` is on the header of every capture regardless, so
a cluster with two of these problems at once shows both.

## Which role to use

Grant the capture role `pg_monitor`:

```sql
CREATE ROLE yc_monitor LOGIN PASSWORD '...';
GRANT pg_monitor TO yc_monitor;
```

The capture is read-only — it sets `default_transaction_read_only`,
`statement_timeout`, `lock_timeout` and `idle_in_transaction_session_timeout` on
its own sessions — so `pg_monitor` is the whole grant it needs. It opens three
sessions, one per speed (see *`frequency`*), so that a slow read on one never
delays the samples on another; each names itself
`application_name=yCrash-DB-Agent`, so they are easy to pick out in
`pg_stat_activity` and in the server log, and every statement opens with the
comment `/* yCrash-DB-Agent */`, which `pg_stat_statements` keeps. Leave the role, and the database, at
least three connections under any `CONNECTION LIMIT`.

### One exception: `explain: all`

`pg_monitor` does not let the agent plan a query. Under `explain: all` its
candidates come back `error=permission denied for table …`, or `for schema …`
where the table sits in a schema the role cannot use, and that file is a
finding rather than an absence — the grant is the fix:

```sql
GRANT pg_read_all_data TO yc_monitor;
```

`pg_read_all_data` is a predefined role since PostgreSQL 14. It is broader than
this needs, and it answers both refusals: it reads every table and uses every
schema. The narrower alternative is `GRANT SELECT` on each table you expect to
appear, and `GRANT USAGE ON SCHEMA` on each schema they sit in; every role can
use `public` unless that was revoked.

**With the qualifier that matters:** `EXPLAIN` runs the executor's permission
checks, so this grant yields plans for SELECT-shaped candidates only. INSERT,
UPDATE, DELETE and MERGE candidates still return `permission denied` under
`pg_read_all_data` or any other read-only role. Those blocks are the expected
result, and the answer is **not** to grant write privileges to a monitoring
role — an unplanned write candidate is a smaller loss than a monitoring role
that can write.

**A refused candidate is also an `ERROR` in the server log,** so it appears in
`pg_errors.txt` and in anything that watches the log. A capture causes at most
five: every `EXPLAIN` the agent submits counts towards the five plans it may ask
for, refused or not. Where the server logs the failing statement, as it does by
default, that statement opens with `/* yCrash-DB-Agent */`.

`explain: all` also wants `database:` pointed at the application database. Under
the `postgres` default most candidates are counted `excluded_other_database`, and
where `pg_stat_statements` is absent there is nothing to attempt at all: the
summary says `statements_reason=extension_absent` rather than reporting an idle
database.

**Without `pg_monitor`, seven artifacts lose data, and they lose it seven
different ways.**

A role holding only `LOGIN` is *denied* some reads outright. The agent asks the
server first (`has_table_privilege`, `has_function_privilege`) and skips a read it
would be refused, so no refusal is written into your server log on every sample,
and the block says `reason=permission_denied`, so nothing is silently missing.
`pg_capacity.txt`'s WAL block is one: `pg_ls_waldir()` needs `pg_monitor`. The
log tails are another, and say more: without the grant they cannot find the log
at all, so they say `reason=unresolved` (`pg_errors.txt`, which has no header
line, is left empty), and the console says the role cannot see where the server
log is and that `pg_monitor` would let it.

`pg_replication.txt` is the first exception and it is worth understanding before
reading one. `pg_stat_replication` does not refuse a least-privilege role — it
returns the row and masks every column past `application_name` to NULL. So a
connected replica still appears, named, with **every lag and LSN column empty**:

```csv
pid,usesysid,usename,application_name,client_addr,...,write_lag_seconds,...
4021,16385,replicator,replica-01,,,,,,,,,,,,,,,,
```

That is not "the replica is caught up" — it is "nobody was allowed to look", and
an empty lag column is never a reading of zero. `pg_metadata.txt` records
`has_pg_monitor_role`, which is what tells the two apart. `pg_replication_slots`
needs no grant at all, so the WAL-retention half of that artifact is complete
either way.

`pg_sessions.txt` is the third case, and it is the quietest of the three — read
this one before trusting a least-privilege capture of it. `pg_stat_activity`
returns **every** row to any role, so the row count is right, the file looks
complete, and there is no `error=` anywhere. But on a session the role does not
own it masks twelve columns to NULL and replaces `query` with the literal string
`<insufficient privilege>`:

```csv
pid,datid,datname,...,state,...,backend_xid,backend_xmin,...,query
1093,16401,orders_db,...,,...,789,789,...,<insufficient privilege>
```

So a hundred sessions can appear to be running a statement by that name, every
`state` can read empty without a single session being idle, and nothing in the
file says why. `backend_type` is one of the twelve, so nothing in a
least-privilege capture tells a client connection from a background process.
What survives is the identity — which database, which role, which
application, and through `backend_xid` which session holds the transaction the
others are queued behind. `pg_locks` needs no grant at all, so the *shape* of a
blocking chain is still recoverable: who holds what, and who is queued behind
whom. What is lost is what any of those sessions was running.

`pg_slow_queries.txt` is the fourth case and it has the worst shape of all of
them: **it keeps every number and loses the key.**

`pg_stat_statements` returns every row to any role, and every counter in every
row is exact — `calls`, `total_exec_time`, `rows`, the block counters, all
correct. What a role without `pg_read_all_stats` does not get is `queryid`, which
reads NULL on every statement the role does not own, with `query` carrying the
same `<insufficient privilege>` sentinel:

```csv
queryid,userid,dbid,toplevel,...,calls,total_exec_time,...,query
,10,16401,true,...,128400,9820410.5,...,<insufficient privilege>
```

On a typical cluster that is most of the file. Measured on a matrix container:
277 of the view's 319 rows.

The counters are real, so the artifact is not worthless — but `queryid` is the
key, and without it those rows cannot be matched from one sample to the
next, cannot be told apart from each other, and cannot be joined to
`pg_sessions.txt`'s `query_id`. The window delta the report is built from does
not exist for them. And nothing in the file says so: no `error=`, the right row
count, `status=complete`.

The one thing that reads normally is the statements the capture role executed
itself, which always keep their key — including the agent's own.

The flag to read for both of the last two artifacts is `has_pg_read_all_stats`,
not `has_pg_monitor_role`: that is the gate the server actually applies, and a
role granted `pg_read_all_stats` directly sees everything while the monitor flag
says false. `pg_monitor` includes it, which is why the one grant above is still
the whole answer.

`pg_tablespaces.txt` is the fifth case and the smallest. `pg_tablespace_size`
refuses a tablespace the role holds no `CREATE` on, unless it is the database's
own default tablespace or the role has `pg_read_all_stats` — and an error raised
inside a select list aborts the whole statement, so the capture guards the call
with that same rule rather than letting one refusal cost every row. A size the
role may not read is an **empty cell, never `0`**, and the block's header counts
them as `sizes_unread=`. Under `LOGIN` alone that is every tablespace but the
default one; the artifact is still `status=complete`, and `has_pg_read_all_stats`
is again the flag that says why.

`pg_memory.txt` is the sixth, and the one where `pg_monitor` is not enough on
every version. `pg_shmem_allocations` is granted to `pg_read_all_stats`, and so
to `pg_monitor`, from PostgreSQL 15; on 14 only a superuser may read it. A
refused role gets a block with `reason=permission_denied` and the column header
alone, every sample. That is a reading of what the role may see rather than a
failed sample, so the artifact is still `status=complete`. The agent asks
`has_table_privilege` before each read and skips one it would be refused, so the
refusal does not reach your server log.

`pg_nondefault_settings.txt` is the seventh. `pg_settings` leaves out the
settings a role may not read rather than showing them empty:
`shared_preload_libraries` and `log_directory` among them need
`pg_read_all_settings`, which `pg_monitor` includes. Under `LOGIN` alone those
rows are simply absent, and `has_pg_monitor_role` is the flag that says the list
may be short.

## What leaves the database

Read this before the first capture goes anywhere outside your perimeter.

`pg_slow_queries.txt`, `pg_sessions.txt`, `pg_explain.txt`, `pg_deadlocks.txt`,
`pg_timeouts.txt` and `pg_errors.txt` carry **SQL statement text**, with its
values replaced. In `pg_slow_queries.txt`
that text is normalised for ordinary queries — constants are replaced with `$1`,
`$2` and so on, so values from your data do not travel with it.

**`pg_sessions.txt` is not normalised.** The server shows `pg_stat_activity.query`
as submitted, in every mode, literals included.

**Utility statements are the exception, and they are stored verbatim.** Under the
default `pg_stat_statements.track_utility = on`, DDL and other utility commands
are recorded exactly as submitted, literals included. Measured on PostgreSQL 14
to 18:

```
CREATE ROLE app_user LOGIN PASSWORD 'hunter2'   ← stored complete, with the password
ALTER ROLE app_user PASSWORD 'hunter2'          ← likewise
COPY t FROM PROGRAM 'some command'              ← likewise
```

So if anyone has ever run role DDL against a cluster, that cleartext is sitting
in `pg_stat_statements`, and any role holding `pg_read_all_stats` — which is to
say the role this document recommends — can read it. The view also keeps the
comments of the first text it recorded for a statement.

**The agent replaces every value in both files' statement text** with
`<redacted>` before writing it, and keeps the shape of the statement:

- a string becomes `'<redacted>'` inside its own quotes and prefix, a
  dollar-quoted string `$$<redacted>$$`, and a number `<redacted>`:
  `UPDATE orders SET status='<redacted>' WHERE id=<redacted>`;
- so the passwords go with every other literal: `CREATE ROLE app_user LOGIN
  PASSWORD '<redacted>'`, `CONNECTION '<redacted>'`, `COPY t FROM PROGRAM
  '<redacted>'`, and a `DO` block's or a function's body, which is one
  dollar-quoted string, `DO $$<redacted>$$`;
- a comment keeps its markers and loses its text, `/*<redacted>*/`; names,
  keywords, casts and `$1` parameters stay, so the normalised text of
  `pg_slow_queries.txt` comes through as the view holds it.

The rules are the ones the log tails and plans use, described below. Each `pg_stat_activity` and `pg_stat_statements`
block that read rows counts the replacements as `redacted=`, `0` included. A
statement cut at the agent's 8192-character cap is redacted as cut, a value the
cap split included, and keeps its trailing `...`. A secret that is not a literal
or a comment, such as a value an application writes into dynamic SQL without
quoting it, reads as a name and stays.

**In Mode H the log is copied, and a log entry quotes statements as
submitted.** A timeout's `STATEMENT:` line reproduces the statement **as
submitted**, literals included; on a real application that is `UPDATE customers
SET ssn = '…' WHERE email = '…'`. `log_parameter_max_length` does **not** bound
this, though it looks as though it should: that setting bounds bind parameters
logged with a statement, and the text here is the statement. `MaxEventBytes`
bounds the volume, not the sensitivity. The log tails replace the values, below.

**`pg_deadlocks.txt`, `pg_timeouts.txt`, `pg_errors.txt` and `pg_explain.txt`
have their values replaced** with `<redacted>`, in stderr, csvlog and jsonlog
alike, and each block that carries captured text counts the replacements as
`redacted=`, `0` included (`pg_errors.txt` has no header lines, so no count). An entry the agent cannot split into its fields is
replaced whole, never dropped. What goes and what stays:

- **Statements keep their shape and lose their values.** Every `STATEMENT:` and
  `QUERY:` line, and the text after each `Process <n>: ` in a deadlock's `DETAIL`
  (which runs to the next process's line, read across a value's line breaks), is
  written with each quoted string, dollar-quoted string and number replaced:
  `UPDATE accounts SET balance = balance + <redacted> WHERE id = <redacted>`.
  Names, keywords, casts and `$1` parameters stay, so a statement sent with bind
  parameters comes through as it was logged; a `DO` block's body is one
  dollar-quoted string and goes whole. A comment keeps its markers and loses its
  text, `/*<redacted>*/` and `--<redacted>`, since an application can write a user
  or a request into one; a hint (`/*+ … */`) is a comment too. A comment with no
  text, the agent's own `/* yCrash-DB-Agent */`, and the mark `pg_stat_statements`
  writes from 18 for the constants of a list it kept one of (`IN ($1 /*, ... */)`,
  the extension's own text) stay. A string, a comment or a
  quoted name the end of the text leaves open is replaced to the end, and keeps
  only its opening quote or marker (`'<redacted>`, `/*<redacted>`), since the text
  never closed it; a cast's quoted type is such a name (`x::"<redacted>`). Where a plain or `N'…'`
  string ends depends on the session's `standard_conforming_strings`, which no
  statement records: `'O\'Brien'` is one string with it off, and a string and a
  word with it on, the default. A string the two readings end at different
  quotes, as they do that one, is replaced to the end of the text as an open one is, since in one of
  them what follows it is a value. The processes, the locks and transactions
  they wait on, the relation and the tuple stay: they are the finding. A deadlock
  report not in the order the server writes one — its statements not following
  its lock waits, or written in another language — keeps only its lock waits, and
  its statements go whole.
- **`CONTEXT` keeps its frames.** The SQL a function ran, an expression (a frame
  the server names `SQL expression` up to 17 and `PL/pgSQL expression` from 18) or
  an assignment keeps its shape the same way: `SQL statement "INSERT INTO p VALUES
  (<redacted>)"`, and, in a deadlock inside a function, `SQL statement "UPDATE
  accounts SET balance = balance + amt WHERE id = dst"`, whose names are all
  variables. So does the query a `postgres_fdw` foreign table sent its server when
  that server's error comes back: `remote SQL command: SELECT id, email FROM
  public.users WHERE ((email = '<redacted>'))`. A `COPY` value or input line, the
  input a JSON error stopped at, and a portal's bind values (`$1 = '<redacted>'`)
  go whole. A value that holds a line break is read across it, so a line inside
  it that starts the way a frame does (`while …`, `COPY …`) is still the value; so
  is a line of the SQL itself that starts that way, since a quoted frame ends only
  on its closing quote.
- **An error's values go, its names stay.** `Key (id)=(<redacted>) already
  exists`, `Failing row contains (<redacted>)`, `invalid input syntax for type
  integer: "<redacted>"`, what the parser quotes of a string, a comment or a
  quoted name it found unterminated, the input a date, a text search query, a
  network address or a JSON path could not be read from (`syntax error in tsquery:
  "<redacted>"`), an XML document's error with the text around it (`line 1:
  <redacted>`), and the variables `plpgsql.print_strict_params` lists
  (`parameters: p = '<redacted>'`). A logical replication conflict's `DETAIL`
  (from 18; an `ERROR` for `insert_exists`) loses everything from the first key
  or row it names to its last parenthesis, as one `<redacted>`, the column names
  of a first key or replica identity kept (`key (id)=(<redacted>)`, `remote row
  (<redacted>)`): a row's values are written unquoted and can hold any text, so
  where one ends cannot be told. 19 names the remote row before the key, so its
  `insert_exists` keeps only `Could not apply remote change: remote row
  (<redacted>).`, without the index, transaction and time on the line after. Any other message or `DETAIL` that ends on a
  quoted text after a colon loses that text too (`invalid size: "<redacted>"`),
  since that is where the server puts input it could not read; a name that ends
  a message this way, such as a locale's or an option's, goes with it. In a
  `DETAIL` in no listed shape every rule that fits applies together: a key's
  values wherever `(…)=(…)` stands, and a quoted text at its end. PostgreSQL quotes names and values alike, so
  values in a message are found by a list of known message shapes, and `relation "orders"`,
  `database "…"` and `constraint "…"` stay.
- **A plan keeps its shape.** Node names, costs, row estimates, settings and the
  query identifier stay; the constants in every expression — `Filter`, `Index
  Cond`, `Sort Key`, `Output`, a grouping set's keys, `TABLESAMPLE`'s arguments
  and the rest — and in `auto_explain`'s `Query Text`
  and `Query Parameters` are replaced, their types kept:
  `(status = '<redacted>'::text)`, `(id = <redacted>)`. `$1` parameters stay. This
  holds in every tier and in `auto_explain`'s text, JSON, XML and YAML formats. A
  constant that holds a line break carries its expression over the lines it
  takes, and is replaced across them; a `Query Text` runs to the plan's root node,
  the first line shaped like one that the statement does not run through, so a line
  of the statement that only looks like a node's (a predicate on a column named
  `cost`, a plan pasted into a comment, a string that holds one) is still the
  statement, and a string of the plan's own that holds one is still the plan. A
  logged plan longer than the tail's
  `MaxEventBytes` is cut there, and a string the cut leaves open, in any format,
  is replaced as far as it goes. That is the stderr log. A csvlog or jsonlog
  record cut there no longer reads as a record, so its plan is not written; the
  sample's summary counts it as `events_unreadable=`, beside the tail's
  `events_truncated=`. In an XML plan the placeholder is escaped,
  `&lt;redacted&gt;`, as the server escapes any `<`.
- In csvlog and jsonlog only the fields that changed are encoded again, the way the
  server encodes them; everything else in the record is as read.
- **In stderr, a line that is no entry's own is replaced whole.** The server
  begins each later line of an entry with a TAB, or with the prefix and a field's
  keyword. A line with neither, read with the entry before it, is another's: a
  csvlog or jsonlog record written into the stderr file at a `log_destination`
  change, before its own file opened, or a command's output (`archive_command`).
  It is replaced as one `<redacted>`, with the lines after it in that field. A
  `BACKTRACE:` line (`backtrace_functions`), function names and addresses, is
  written as read. One that holds a level's
  keyword and a colon, `ERROR:` say, is read as an entry of its own instead, and
  what comes before the keyword is written as read.

**What this does not catch:** text an application writes itself — a `RAISE
EXCEPTION` message, `DETAIL` or `HINT`, such as `customer 12345 over limit` — is in
no shape the agent knows, and stays; so does a value an application writes into
dynamic SQL without quoting it, which reads as a name. A value the server, or an
extension, quotes elsewhere in a message, in a shape that is not on the agent's
list, passes as written, and in English a `HINT` line always does. The
message shapes are English, as the tails' matching is. So where the server's
`lc_messages` is not `C`, `POSIX` or an English locale, or is empty, which leaves
the language to the server's environment, every field of an entry but its SQL is
replaced whole: the message (after the error code a verbose stderr log writes
before it), `DETAIL`, `HINT` and `CONTEXT`, and in stderr `LOCATION` too. The SQL
keeps its shape, with its values replaced: `STATEMENT` and `QUERY`, csvlog's
`query` and `internal_query`, jsonlog's `statement` and `internal_query`. In
stderr a line at a level the tail does not know, such as German's `FEHLER`, is
read as part of the field before it, and so is a line from another session where
`log_line_prefix` names the user or the database; after the SQL such a line, with
every line after it in that field, is replaced by one `<redacted>`. A plan
`auto_explain` logged keeps the plan rules, since its text is never translated,
and the lines of other entries after it are replaced the same way. In
`pg_explain.txt` the error an `EXPLAIN` got is in the language of the agent's own
session, which it came to; where that is not English, its message is replaced
whole, after its level and before its code.

Each log tail reads `lc_messages` with the other log settings, as its own session
sees it, and until it has, it counts the language as not English. Only a value
set for the whole server counts as English (`pg_settings.source` of `default`,
`configuration file` or `command line`): one set for roles, `ALTER ROLE ALL`
included, for a database or for a session says nothing of the language the other
sessions write in, nor of the server's own, in which it logs what comes before a
session's settings apply, such as a refused password. So setting
`lc_messages = 'C'` for the monitoring role does not make a German log English.
Another role or database with an `lc_messages` of its own logs in that language,
which the tail does not see, and the settings are read once, so a change of
`lc_messages` during the window is not seen either. `pg_metadata.txt` carries
`lc_messages`, not where it was set.
There is no switch to turn the redaction off, and `-onlyCapture` is still the
control for a bundle that must not leave your perimeter.

**`pg_log_history.txt` keeps every level,** where the log tails keep only what
they match, so it carries what the server logs below `ERROR` too. Its entries
take the log tails' rules above, a deadlock report's statements included at
whatever level it is logged, and these for the places entries below `ERROR`
carry values in, after the error code a verbose stderr log writes first:

- the SQL in the message itself, after `statement:` (`log_statement`),
  `duration: … statement:` (`log_min_duration_statement`), and a prepared
  statement's `parse`, `bind` or `execute <name>:`, which can name a portal
  (`<name>/<portal>:`) or fetch from one (`execute fetch from …`): its values
  are replaced as a `STATEMENT` field's are, the names kept. A name runs to its
  first `: `; where the SQL after it then ends inside a string or a quoted name,
  as it does when the name holds a quote, the SQL is replaced as one
  `<redacted>`;
- a `DETAIL` with a prepared statement's bind values, `parameters:` (up to 16)
  or `Parameters:` (from 17): each quoted value is replaced, `NULL` kept;
- a `DETAIL` that begins `prepare:`, the text of a statement prepared with SQL's
  `PREPARE`, logged after its `EXECUTE`: its values are replaced;
- `auto_explain`'s plans, `duration: … plan:`, in any of its four formats: the
  plan rules `pg_explain.txt` uses replace the constants, the query's text and,
  from 16, its `Query Parameters`;
- a setting a reload changed, `parameter "…" changed to "…"`: the new value,
  which can be a connection string with its password; and a configuration file
  a reload could not read, `syntax error in file "…" line …, near token "…"`:
  the token;
- a logical replication conflict's `DETAIL` at `LOG` (`update_missing`,
  `delete_missing`, `update_origin_differs` and the rest), by the conflict rule
  above;
- pgaudit's `AUDIT:` line: its statement field by the SQL rules, in the csv
  quoting pgaudit gave it, and its parameter list as one `<redacted>` (`<none>`,
  `<not logged>`, `<previously logged>` and `<long param suppressed>` kept); the class, command and object fields stay. A line
  whose fields cannot be read, such as one cut inside its statement, keeps only
  those before the statement. pgaudit itself writes a password as `<REDACTED>`;
- pg_cron's `cron job … starting:`, the job's command: its values are replaced
  as a statement's are.

Text a function builds, `RAISE LOG` or `RAISE WARNING`, has no shape to split,
and is written as the server wrote it, as a `RAISE EXCEPTION`'s message is in
`pg_errors.txt`. So is any other message in English that is in none of the
shapes above. Where `lc_messages` is not English (above), the shapes are
translated, so the history replaces every entry's message (a plan's too),
`DETAIL`, `HINT` and `CONTEXT` whole, and redacts as SQL only the fields that hold
nothing but SQL. Measured on 14 to 19 in every log format each writes, in German,
and on 17 with `log_error_verbosity = verbose`, with `log_statement = all`,
`log_min_duration_statement = 0` and `auto_explain`: no value planted in a simple
query, a `DO` body, a password, a bind, a portal, a cursor, an `EXECUTE` sent as
SQL, a plan, a deadlock, a reloaded setting or a conflict was left. Nor was one
in what pgaudit (1.6 to 19.0, `pgaudit.log = all`, `log_parameter` and
`log_relation` on) and pg_cron 1.6 wrote on 14 to 19: session and object audit,
bind parameters, a `DO` block's statements, a function's argument, and a job's
command, its failure and pg_cron's own bookkeeping. Settings that print a statement's tree (`debug_print_parse`,
`debug_print_rewritten`, `debug_print_plan`) write its constants as byte values in
a `DETAIL` that is in none of these shapes, so they are written as read (measured
on 18); they are for debugging the server and should be off.

Three things follow:

- **The bundle inherits the exposure; the agent does not create it — with one
  exception, `explain: all`.** For every other artifact the value is in your
  database, put there by whoever ran the statement, and the agent captures the
  column as the server returns it. Under `explain: all` the agent *submits*
  statements it built from captured text — and, for the literal tier, the bind
  values the server logged — and a submission that errors can be written into
  your own server log by `log_min_error_statement` (default `error`), literals
  included. `pg_errors.txt` copies such an entry, with its values replaced as any
  other's are; your server log keeps it as written.
  Those entries are the agent's own: in csvlog and jsonlog they carry
  `application_name` `yCrash-DB-Agent`, and in stderr only when
  `log_line_prefix` includes `%a`. The exposure is small and your logging policy
  governs it, but the agent is a party to it there and nowhere else.
  `pg_metadata.txt` records `explain_mode=` and `explain_literals=redacted` so
  the bundle says which.
- **`pg_metadata.txt` records whether the exposure is possible.** The
  `pg_stat_statements.track_utility` row says whether utility statements are
  tracked at all. Setting it to `off` closes it for future statements; the
  entries already recorded stay until they age out or the statistics are reset.
- **`-onlyCapture` keeps everything local, on a one-shot run.** It writes the
  bundle and uploads nothing, which is the mode to use while a security review
  is pending. Under `-m3` it is ignored and every cycle uploads; see
  [Monitoring a database with `-m3`](#monitoring-a-database-with--m3).

**`pg_nondefault_settings.txt` carries every setting changed from its default,
with passwords replaced.** A setting's value can hold a connection string —
`primary_conninfo` on a standby carries the replication role's password when
`pg_basebackup -R` wrote it — so every value is scanned before it is written. A
password becomes `<redacted>`, and the row and the rest of the value are kept, so
the file still says where the standby connects. Both connection-string forms are
covered: keyword/value (`password=secret`, `password='a b'`, and any keyword
ending in `password`, such as `sslpassword` or a shell's `PGPASSWORD=`) and URI
(`postgresql://user:secret@host/…`, `?password=…`). Each block's header counts
what it replaced as `redacted=`.

**What the redaction does not catch** is a secret in any other shape: a token
passed as a command-line option inside `archive_command` or `restore_command`, a
cloud key in an environment variable the command sets, a credential in a file a
setting names. Read those two settings before a bundle leaves your perimeter.

The same file lists the agent's own session settings — `application_name`, the
four timeouts and `default_transaction_read_only` — as `source=client` rows. They
are the agent's, and for those six settings they stand in front of any
`ALTER ROLE` or `ALTER DATABASE` value, which the file therefore cannot show.

**`pg_catalog_map.txt` carries names, not data:** the connected database's
tables, indexes, materialized views and schemas, and the name of every database
in the cluster.

**Host artifacts are a separate exposure, and they are gated.** A confirmed
database host contributes its process list, connection table, kernel messages
and kernel settings — a command line can carry a credential, and a connection
table names every machine talking to this one. A run that cannot establish that
this machine is the database's captures none of them; see *Where to run it*.
`agentOnDbHost: true` is the one way to authorise that collection without a
measurement, which is why it warns at startup.

**How an `ESTIMATED_GENERIC` plan is made.** The agent prepares the normalized
query text under a name of its own, forces its session's `plan_cache_mode` to
`force_generic_plan`, asks for `EXPLAIN EXECUTE` with one `NULL` per parameter,
then resets the setting and deallocates the statement, on success and on
failure alike. The forced mode is what keeps the `NULL`s from selecting a custom
plan, so the plan keeps its `$1`, `$2` symbols; the block records how many
stood in as `parameters=`, and the plan's own `Settings:` line shows the forced
mode. This is one path on PostgreSQL 14 through 18; nothing is version-gated.
`EXPLAIN EXECUTE` without `ANALYZE` plans the statement and does not run it.

**How an `ESTIMATED_LITERAL` plan is made, and what it needs from you.** The
evidence is the server's own log. Under `log_min_duration_statement`, an
execution your application sent with bound parameters is logged as an `execute`
record whose `DETAIL` carries them: `Parameters: $1 = 'value', $2 = NULL`. The
agent parses that record — never splicing the log text into SQL — prepares the
record's own statement text under a name of its own, forces `plan_cache_mode` to
`force_custom_plan`, asks for `EXPLAIN EXECUTE` with each decoded value as a
literal, then resets and deallocates as above. The result is the server's custom
plan for the values that actually ran, and its `Query Identifier:` is the
statement's own, so `queryid_match=true` is expected. The values reach the
server and not the bundle: the plan is written with them replaced, and so is an
`error=` that quotes one. Under `track_utility = on`, `pg_stat_statements` records
the agent's `EXPLAIN … EXECUTE yc_explain_<n>(…)` with the values in it; in
`pg_slow_queries.txt` and `pg_sessions.txt` that argument list is written as
`(<redacted>)`. A block that fell to the
generic tier says why in `literal_reason=`. Three things have to be true on the
server side, none of which the agent will set for you:

- **`log_parameter_max_length` must be finite.** The tier runs only when the
  value the agent's connection observes is positive: `-1` (the default) means
  values are logged whole and the agent will not retain them
  (`literal_reason=parameter_cap_unbounded`); `0` means no parameters are logged
  at all (`parameters_not_logged`); an unreadable setting counts as unbounded
  (`parameter_cap_unread`). The agent never issues `SET log_parameter_max_length`
  or `ALTER SYSTEM`. Choose a cap, apply it to every backend whose statements you
  want planned, and prove it with a parameterized statement from the workload
  role: a value the server clipped at the cap comes back marked, and the agent
  refuses that record (`bind_record_truncated`) rather than planning a distorted
  value. The value in `pg_metadata.txt` is what the agent's own session saw,
  which is not proof for another role.
- **The log record must prove its query identifier.** csvlog and jsonlog carry
  it as a field; stderr carries it only if `log_line_prefix` contains `%Q`. A
  prefix that numbers its lines (`%l`) is read as well: the `DETAIL` line that
  holds the parameters carries the next number. A
  record with no identifier is counted (`binds_unidentified=` on the summary)
  and never attached — matching by query text is not a join.
- **`log_min_duration_statement` must be low enough** for the execution to be
  logged, and the agent must be able to read the log at all (`log_access=direct`).
  A capture that runs away from the database host gets generic plans only.

Each sample's summary counts what the log yielded (`binds_harvested=`, with
`binds_unidentified=`, `binds_rejected=` and `binds_dropped=` when non-zero), and
a block whose record was the slowest of several says `binds_seen=`.

**A limitation of the estimated plans, worth knowing before you read one.**
`pg_explain.txt`'s `ESTIMATED_LITERAL` and `ESTIMATED_GENERIC` blocks are plans
produced in the *agent's* session, not recreations of the application's. The
agent has its own `search_path`, its own role — so RLS policies apply to the
capture role, and per-role or per-database GUC overrides
(`ALTER ROLE app SET enable_seqscan = off`) never reach it — and no access to
another session's temporary objects. An unqualified name can resolve to a
different schema and yield a confidently wrong plan for the wrong table.

Three things in each block are the reader's tells: `VERBOSE` schema-qualifies
every relation the plan actually resolved to, `search_path=` records the agent's
own resolution context, and `plan_queryid=` with `queryid_match=false` is the
one machine-checkable symptom of a wrong resolution. It is not proof of one: a
driver that binds a string as `varchar` (JDBC's `setString`) gets a different
identifier from the agent's `PREPARE`, which infers `text`, so a correctly
resolved plan can still read `false`; check the relations in the plan before
concluding anything. `mode=LOGGED` blocks do not
have this problem at all — they are the server's own plan for the execution that
really happened, which is why that tier is tried first.

### What the bundle says about the connection itself

`pg_metadata.txt` records what the connection cost and how far apart the two
clocks are:

| row | what it is |
| --- | --- |
| `connect_ms` | how long establishing the connection took — TCP, TLS and authentication together, against the endpoint the run actually reached; the expensive-speed connection, the one `pg_metadata.txt` is read on |
| `server_clock_timestamp` / `agent_ts_at_clock_read` | the server's clock and the agent's, read together; the difference is the skew between the two machines |
| `clock_read_rtt_ms` | the round trip of the query that read them, which is the error bar on that skew |

`ping.out` is not this measurement. It pings `pingHost` (`google.com` unless you
set it), which is a general internet-reachability check and says nothing about
the database — pointing it at the database instead would be worse, since managed
endpoints do not answer ICMP at all and would report 100% packet loss next to a
database report during an incident.

**A connection refused at the start.** The three connections are opened in turn,
the fast one first, so on a server with one slot left, session state is what gets
it. A connection refused for want of a slot — SQLSTATE 53300: `max_connections`,
or the role's or the database's `CONNECTION LIMIT` — fails only the files sampled
on it, which close with `status=connect_failed` and
`connect_error=too_many_connections`; the next connection is still tried, and
the ones that opened run to the end. Any other refusal — the address, TLS, the
password, the database — would fail every connection the same way, so it is
tried once, and every file closes `connect_failed` (`pg_errors.txt`, with no
header lines, stays empty). Either way the console
names the refusal in one line; see *When the agent cannot connect*.

**A connection lost mid-capture.** Each connection is held for the whole
window, and the agent does not reconnect: a new connection would restart every
delta baseline under the same artifact. When the driver reports one closed — a
terminated backend, a broken network, a failover — that connection's timeline
stops at the sample that found out, and the closing block of every file sampled
on it but `pg_errors.txt`, which has none, says `status=connection_lost` with a `samples_written` below
`samples_expected` and,
in `connection_error=`, the error the driver closed the connection on: the
server's own message where it sent one — `FATAL: terminating connection due to
administrator command (SQLSTATE 57P01)` for a terminated backend — or the
agent's own deadline where the server stopped answering. That is the first
error the connection met, kept on purpose: a collector may fold it into its own
block header rather than return it, and every statement after it fails on the
driver's cleanup of a cached statement against the closed socket, which names
nothing. The sample that found out either writes a `sample_error=` block
(`status=ERROR`) or,
for a collector that localises failures to a block, carries the error on that
block's header — or shows nothing at all, when it is a log tail: a tail's only
statement per sample re-checks the log's location, and a failed re-check keeps
the file it has. The tails share the normal-speed connection and sample every 10
seconds, so that connection lost between two periodic ticks is usually found by a
tail before the next one. The files on the other two connections go on to the end
of the window, and a failover that drops all three is found on each. Everything
written stays in the bundle; the run reports `connection lost: …` for each file
that lost its connection and still uploads them. A statement that
merely failed leaves the connection open and stops nothing: that artifact's
closing block says `status=partial`, as it does for a skipped tick, and the
next tick proceeds. A statement that
runs to the server's `statement_timeout` (5s) is such a failure: the server
cancels it and answers, and the agent's own deadline on the statement sits 5s
above the server's so that the server's answer is the one that arrives. The
block it ends says `status=TIMEOUT`. A
capture stopped from the agent's side while a statement is in flight, by a kill
or the window's deadline, reports `cancelled` or `deadline_exceeded`, not a lost
connection. There is no bundle-level marker file yet; each artifact carries its
own status.

## Where to run it

Run it anywhere with network reachability to the database and you get every
artifact sourced from SQL — the only supported mode for managed PostgreSQL (RDS,
Aurora, Cloud SQL, Azure Database).

Run it on the database host and four more artifacts become available:
`pg_deadlocks.txt`, `pg_timeouts.txt`, `pg_checkpoint_log.txt` and
`pg_errors.txt`, which come from the server's log file rather than from a query. The first two are the only
record in the bundle of what the database *did to a transaction* — the
participants of a deadlock, and which statement a timeout killed — and neither
needs any logging configuration: `log_min_messages = warning` and
`deadlock_timeout = 1000` are the defaults, so every default installation logs
all four events. The third copies each checkpoint's completion line, with the
buffers written and the `write=`, `sync=` and `total=` costs the counters in
`pg_capacity.txt` cannot give, and it does need one setting:
`log_checkpoints = on`, the default since PostgreSQL 15 and off on 14.
`pg_metadata.txt` records the value, so an empty file can be read against it.
The fourth, `pg_errors.txt`, needs nothing either: every default installation
logs its errors.

Host artifacts (`top`, `ps`, `vmstat`, `netstat`, `dmesg`, `df`, `kernel`)
describe the machine that ran the script, so a database capture takes them only
when the run establishes that this is the database's machine. It does that by
looking up the backend process the server reported for its own connection —
`pg_metadata.txt` records the answer in `agent_on_db_host`, the test behind it,
and, whenever the answer is not `yes`, the reason. The lookup has 10 seconds:
where it does not finish in that time (a `ps` or PowerShell command that does
not return, or a read of the process table that blocks), or the capture stops
while it runs, the answer is `unknown` with `reason=probe_timeout`, and host
artifacts are skipped unless `agentOnDbHost: true` is set. `host_artifacts` says what
the run did with it, so a bundle with no host files explains itself, and
`host_metrics_available` says the same as `true` or `false`. The agent log
carries the deployment change that would turn most reasons into a `yes`. An
agent in a container of its own answers `unknown` with `reason=container`: it
sees no process outside that container, so it cannot tell a sidecar on the
database's machine from another machine, and a `no` would switch host capture
off for the sidecar. A sidecar takes host artifacts with `agentOnDbHost: true`.

Two things follow. A run against a managed service or a remote host never
uploads a foreign machine's process list and connection table under the
database's name. And on a database host, `netstat` and `ps` stretch their
readings across `captureDuration` — `netstat` at both edges, `ps` spread evenly
over three — so a connection table or process list that changes during the
window leaves a trace. That holds for the longest windows too: on a two-hour
capture `netstat`'s two readings are two hours apart and `ps`'s an hour, and on
a 24-hour `-onlyCapture` run a day and twelve hours. The other four are unchanged: `top` and `vmstat` take
their own fixed ~20 s burst at the opening edge, and `df`, `dmesg` and `kernel`
take one reading, exactly as an application capture takes them. Every one of
these files uploads under the same identifier whichever kind of capture wrote
it, so their formats are shared and none of them changes here.

## `log_access` is a permission, not a location

**"On the database host" is not enough, and a default installation denies it.**
Measured on PostgreSQL 14 through 18: the data directory is `0700`, the log
directory inside it is `0700`, every log file is `0600`, and
`log_file_mode = 0600`. A dedicated service account reads none of it, so an agent
sitting on the database host reports `log_access=none`, three of the four log
artifacts say `reason=unreadable` with the path they could not open, and
`pg_errors.txt` is empty. That is why the field
is named for the experiment it runs — opening the file the server named — and not
for a location it never tested.

That is the outcome you hit first. Three deployments make Mode H actually work:

1. **Run the agent as the `postgres` OS user.** Works everywhere and needs no
   configuration change. It is also the largest footprint for a binary that
   uploads what it reads.
2. **Move `log_directory` outside the data directory**, set
   `log_file_mode = 0640`, and put the agent's account in the `postgres` group.
   This is the recommended footprint. Both halves are needed — without moving the
   directory, the `0700` above it denies everything regardless of the file mode —
   and `log_file_mode` needs a reload and applies only to files created after it,
   so either wait for a rotation or force one with `SELECT pg_rotate_logfile()`.
   Group membership is snapshotted at session start, so start the agent from a
   fresh login.
3. **A group-accessible data directory** — `initdb --allow-group-access`, `0750`
   — plus `log_file_mode = 0640`. Only available if the cluster was initialised
   that way; it cannot be applied to a running cluster.

**And a fourth reality that is none of the three: the Debian family does not run
the logging collector at all.** Debian and Ubuntu packaging ships
`logging_collector = off` and redirects the server's stderr through the cluster
wrapper to `/var/log/postgresql/postgresql-NN-main.log` — a file PostgreSQL
cannot name, so the agent refuses to guess at it. Every log artifact reports
`reason=collector_off` (`pg_errors.txt` stays empty, and the run's summary line
says `logging_collector is off`) in every deployment until the collector is
enabled.

Whichever of these a capture meets, the console says once, as the capture ends,
that the server log was not read, why, and what the capture lacks for it. Where
the agent runs on the database's machine, or cannot tell, it is a warning that
names the change that lets the agent read the log: run it as the `postgres` OS
user or give its account read access (deployments 1 and 2), turn the collector
on, or grant the role `pg_monitor`. Where the agent does not run there, a plain
line says so, since the log is out of its reach:

```
WRN The PostgreSQL server log was not read: the agent cannot open
    /var/lib/postgresql/data/log/postgresql-2026-12-03_111123.log. This capture
    has none of the log's errors, deadlocks, lock timeouts or checkpoints. Run
    the agent as the postgres OS user, or let its account read the log: a
    log_directory outside the data directory, log_file_mode = 0640, and the
    account in the postgres group.
INF The PostgreSQL server log was not read, since the agent does not run on the
    database's machine. This capture has none of the log's errors, deadlocks,
    lock timeouts or checkpoints.
``` The
PGDG RPM packaging and the official containers run the collector, and are
deployments 1–3 territory.

Whichever you get, the artifact says which: every block of `pg_deadlocks.txt`,
`pg_timeouts.txt` and `pg_checkpoint_log.txt` carries `log_access=`
(`direct`, `none` or `unknown`) and `log_resolved_by=`, and where there is no log
to read it carries a `reason=` — `collector_off`, `unresolved`, `unreadable` or
`settings_unread` — and **no
`matched=` key at all**. That absence is deliberate. `matched=0` means the log
was read and held no event; a `reason=` means there was nothing to read, and
there is no zero for a report to render as "no deadlocks occurred".
`pg_errors.txt`, which has no header lines, cannot draw this distinction in the
file: the run's summary line for it does (above), as does `pg_metadata.txt`'s
`log_access`.

A matched record is written on the first sample after the log proves it has
ended. In the stderr format that proof is the next record's `log_line_prefix`:
a record may continue on indented `DETAIL`, `HINT` or `CONTEXT` lines, and only
the next prefix says it has stopped. A line that continues a record never starts
one, so a level's keyword inside a statement, a plan or a bind value
(`'ERROR: …'`) is that record's text and nothing more; the same holds for what is
left of a line the tail cut, or opened in the middle of. The tail follows every
record's bounds, the ones it does not copy included, and learns the record it opens
in from the lines just before the window. A field's keyword in another session's
prefix, which `%a`, `%u` and `%d` take from the client (an `application_name` of
`worker DETAIL:`), therefore neither hides that session's records nor merges them
into the one before. A *level's* keyword there (`worker ERROR:`) still does hide
them in the stderr format, since nothing tells it from the record's own; csvlog and
jsonlog carry the level in its own field and are not affected. So on a quiet server the last record in
the file — a `checkpoint complete:` line with nothing logged after it — stays
held, and the samples in between read `matched=0`, until something else is
logged or the window closes; the closing `drain=true` read flushes whatever is
still held, marked `partial_event=true` when its end was never proven. A record
longer than the tail's 200 lines is cut there; a message or `DETAIL` the cut
falls in has lost the end of the value it quotes, so it is replaced from where
that value opens (`invalid input syntax for type integer: "<redacted>`). The same
is done for a record flushed with `partial_event=true` while the server was
still writing it: its last message or `DETAIL` is read as cut when a quote or a
parenthesis in it has no partner yet. csvlog
and jsonlog records carry their own end and are not held this way. In csvlog, text
that does not parse as a record, such as the end of one that began before the
tail's first read, is skipped up to the next record, with `carry_dropped=true`. Nothing is
lost and nothing is written twice; which sample a record appears in is governed
by what the server logged after it, not by when it happened.

Two more keys carry the same distinction inside a block that *did* read
something. `scan_truncated=true skipped_bytes=<n>` says the log outgrew what one
sample reads, so an event may have occurred in the gap. `resolved_late=true`
says this block's `from_offset` is where the artifact's coverage *begins* rather
than where the last one ended — the log was not readable at the start of the
window, and what was written before the tail got a handle was never read. Both
mean the same thing to a report: the `matched=` beside them counts a shorter
window than the preamble's `window=`.

`pg_health.txt`'s `pg_stat_database.deadlocks` counter is a fallback for
deadlocks — a count, without participants. **Nothing anywhere counts timeouts**,
so `pg_timeouts.txt` is the one artifact in the feature with no substitute.

## One sampler per cluster

One database capture per run, and one runner per database. Nothing enforces
this: N hosts each invoking a capture against the same database give that
database N concurrent samplers during an incident, which is when it can least
afford them. Nominate one runner — the database host, or one host that can reach
it — and keep the `db:` block in that host's configuration file and
nowhere else.

Sharing one configuration file across N hosts running `-m3` is the way this
usually happens by accident: N runners with that file give the database N
monitoring loops, each holding a connection, for as long as they run. Each
sample names its runner and its target, so the server can see the duplication,
but the agent cannot see the other runners and does not try to. Keep the block
on one host.
