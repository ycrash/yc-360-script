# Postgres artifact golden fixtures

The `.txt` files here are the byte-for-byte contract for the artifacts this
package writes, one per regime.
`pg_matrix_init.sql` is not a fixture — it is the role and extension setup
`compose.pg.yaml` mounts into each container for the opt-in version matrix
(`-tags pgintegration`), and it lives here because it is test input the package
owns.

The goldens:

- `pg_metadata_full.txt` — a complete capture: the preamble, the target block,
  the server block, the tablespace block, and the closing block. The target
  block's `target_id` is the configured `id`, the `target_id=` on every sample
  block of the periodic files, which this file has none of; it was added as a
  row, so the file stays `v=1`. Its `target_tls_*` rows are the `tls:` settings
  the connection uses, and
  `target_sslmode` the libpq mode they amount to; `target_tls_ca_file` is
  `system` when the certificate is verified against the system's trust store,
  and empty when nothing is verified. The server block's `uptime_seconds` is
  the server's `now()` less `postmaster_start_time`, and
  `host_metrics_available` restates `host_artifacts` as true or false. The split is
  the seam the capture already had — what was configured is knowable before
  the network, what the server said is not — so the block a reader can rely on
  is the one that is always there. **The tablespace block (2026-09-02) is the
  file's one tabular body**, `spcname,location`, one row per tablespace with
  storage of its own: a tablespace's name is data, and a key,value row would
  have made it a key. `pg_default` and `pg_global` live in the data directory
  and are not listed — `data_directory` in the server block is their location.
  The block is additive under a new `source=`; the four blocks before it are
  byte-identical to what they were, which is why `v` stays at 1 (see
  *Versioning*). PostgreSQL 17 deliberately: `pg_monitor` was not granted
  EXECUTE on `pg_current_logfile()` until 17, so a 14–16 fixture showing
  `has_pg_monitor_role,true` next to `log_access,direct` would depict a
  deployment that needs an extra manual grant.
  **Five of the settings rows exist to say what a zero in `pg_slow_queries.txt`
  means**, and they are populated here rather than empty for the same
  fixture-honesty reason: this cluster carries `pg_stat_statements` in
  `shared_preload_libraries`, and the extension's four GUCs exist in
  `pg_settings` exactly while the library is loaded, so empty cells beside a
  loaded library would depict a state the server cannot produce. The values are
  `pg_settings.setting`'s raw internal units — `5000`, `off`, `top` — never
  `SHOW`'s rendered forms. `track_io_timing,off` and
  `pg_stat_statements.track_planning,off` are the server's defaults, and they
  are why whole columns of `pg_slow_queries.txt` read `0` on an ordinary
  cluster: not "no I/O waiting" and not "planning is free", but *not measured*.
  **And `settings_unavailable` has changed meaning as a result.** Before this
  slice every captured setting was a core GUC, so a non-empty value meant a
  denial or a server too old to know the name. Now a perfectly healthy cluster
  that never preloaded the library lists those four names there — which is
  useful, because it separates *the library is not loaded* from *the extension
  is not created in this database*, two causes of the same empty artifact, and
  it agrees with `pg_slow_queries.txt`'s own `library_loaded=` from the other
  side. A reader treating the field as an alarm on its own will now raise one.
  `lc_messages,en_US.UTF-8` is the language the log tails read by: where it names
  another language, or none, or was set other than for the whole server (its
  source, which this file does not carry), every field but the SQL is replaced
  whole (see `pg_errors_translated_jsonlog.txt`). It was added as a row, so the
  file stays `v=1`.
- `pg_metadata_connect_failure.txt` — a run that never reached the server. The
  absence of the server block is the discriminator, and `connect_error=` in the
  closing block's header says why. In its place is the `pg_metadata_agent`
  block, written once the window has dialled: the server block's rows the agent
  can fill without the server, in the server block's order and under its names,
  the log's settings and location and the same-host decision. With nothing to
  go on they say so: `log_access=unknown` with `settings_unread`, and
  `agent_on_db_host=unknown` with `no_connection`. Its header carries no `sample=`, since it is no sample.
  It was added as a block under a new `source=`, so the file stays `v=1`.
- `pg_metadata_from_m3.txt` — the same refused run, started by the M3
  cycles of a sampler on the database's host whose first cycle had opened the
  log: the `pg_metadata_agent` block from what they last read. The log file
  their tail reads, `log_resolved_by=m3`, `log_access=direct` because this
  process can read it, the log settings, language and time zone as their server
  block last read them, and the data directory; the yes they measured as
  `agent_on_db_host_by=carried`, with no evidence, since this run saw none, and
  host artifacts captured. The temporary data directory is written as
  `/var/lib/postgresql/17/main`.
- `pg_metadata_probe_timeout.txt` — `pg_metadata_full.txt` on a server address
  of `127.0.0.1`, with a same-host check whose process reads never return. A
  check that does not finish within its 10-second limit is no answer, whatever
  it reached by then: `agent_on_db_host=unknown` with
  `agent_on_db_host_reason=probe_timeout`, no `agent_on_db_host_by`, and host
  artifacts skipped. The evidence needs no process read and is kept.
- `pg_bloat_full.txt` — a complete sampled capture: the preamble, two sample
  blocks, and the closing block that says both were written. Each sample block
  opens with two header lines, the capture line and the sample line (see *Reader
  requirements*); the preamble and the closing block keep one. A sample is the
  union of two ranked lists, the 50 tables with the most dead tuples and the 50
  whose sequential scans read the most rows; the fixture's two tables are in
  both, so each sample writes both once. `tables_total=` is how many tables the
  lists were chosen from, and `truncated=` stays `false`: the two tables are
  every table there is. `seq_tup_read` sits beside `seq_scan`, a column added
  without a `v` bump (see *Versioning*).
- `pg_bloat_truncated.txt` — the same two samples with each list one table
  long and `tables_total=3`: the most dead tuples are `orders_line_items`', the
  most rows read by sequential scans `orders`', and the third table is in
  neither list, so each block says `truncated=true`.
- `pg_bloat_connect_failure.txt` — the sampled equivalent of the above. Two
  lines, and the file exists at all because the preamble is written and synced
  before the connection is attempted.
- `pg_bloat_sample_error.txt` — one sample's statement timed out. The window
  writes the stub block carrying `sample_error=`, a sample block like the others
  with `status=TIMEOUT`, `rows=0` and the times of the whole sample; the window
  does not stop, and the closing block says `status=partial`. The error is the
  server's `57014`, which is what makes it `TIMEOUT` rather than `ERROR`.
- `pg_bloat_connection_lost.txt` — the connection died under the window (spec
  v1.2 §6's mid-capture disconnect). The sample that found out writes its stub,
  the timeline stops there rather than ticking against a closed connection, and
  the closing block says `status=connection_lost` with the revealing error as
  `connection_error=` — on every artifact of the run, so each file explains its
  own early end. Nothing written before is lost, and nothing reconnects: the
  capture is one connection.
- `pg_bloat_empty_db.txt` — a complete capture of a database with no user
  tables. A column header with no rows: captured and found nothing, which is a
  different shape from could not be captured.
- `pg_index_usage_full.txt` — the first artifact born under spec v1.2. It
  uploads under `dt=pgIndexUsage`, the agent's proposed value, ahead of the
  server team's confirmation (held back from 2026-09-02 to 2026-09-03). Four indexes on
  `pg_bloat_full.txt`'s two tables, kept consistent with that fixture: each
  table's two `idx_scan` counts sum to the table's there on both samples, and
  each table's two sizes sum to its `index_size_bytes`. `orders_status_idx` is
  the finding the artifact exists for — `idx_scan` stays `0` across the window,
  and `0` is a reading where an empty cell would mean not read. The spec's nine
  columns exactly and no schema or table name: `relid` is the join key into
  `pg_bloat.txt`, where those live. The last two, `indisprimary` and
  `indisunique`, come from `pg_index` and are `true` on both `_pkey` rows and
  `false` on the other two; they arrived as additive columns, so the file
  stays `v=2`. A sample is the union of the 50 least-used indexes, largest
  first among ties, and the 50 most-used, so all four are written: the two
  primary keys by the most-used list alone, because the least-used list leaves
  out primary key and unique indexes, which cannot be dropped as unused. The
  least-used list ranks on size, so the size is read in the same statement as
  the scan counts and this file has no `sizes=` key: a failed size read fails
  the sample.
- `pg_index_usage_truncated.txt` — the same four indexes with each list one
  index long: the least-used list holds `orders_status_idx`, the most-used
  `orders_pkey`, so each block writes two of `indexes_total=4` and says
  `truncated=true`.
- `pg_index_usage_connect_failure.txt`, `pg_index_usage_sample_error.txt` and
  `pg_index_usage_empty_db.txt` — the three regimes above, on the same clock as
  their `pg_bloat_*` counterparts.
- `pg_tablespaces_full.txt` — the spec's two columns, every tablespace every
  sample, `scope=cluster`. Three rows: the fixture cluster's one tablespace with
  storage of its own (the one `pg_metadata_full.txt`'s tablespace block
  locates), and the two every cluster has — `pg_default`, which holds every
  database and is the row that moves between the samples, and `pg_global`, the
  shared catalogues. Uploads under `dt=pgTablespaces`, proposed and unconfirmed,
  on the same terms.
- `pg_tablespaces_least_privilege.txt` — a LOGIN-only role. `pg_tablespace_size`
  refuses a tablespace the role holds no CREATE on unless it is the database's
  own default tablespace or the role has `pg_read_all_stats`, and an error in a
  select list aborts the whole statement — so the statement guards the call
  with the server's own rule, and a refusal is an **empty cell, never a `0`**,
  counted on the header as `sizes_unread=2`. `pg_default` is read because it is
  this database's default; the other two are not. The sample is complete: the
  guard is what keeps a refusal from costing the whole artifact.
- `pg_tablespaces_connect_failure.txt` and `pg_tablespaces_sample_error.txt` —
  the two regimes, on the same clock as the `pg_bloat_*` counterparts.
- `pg_xid_age_full.txt` — the spec's two columns, `datname,xid_age`, every
  database every sample, oldest first, `scope=cluster`. `template0` is listed:
  nothing connects to it, but it ages like the rest. Every row moves by the same
  90492 between the samples, because the transaction-ID counter is the
  cluster's; only a vacuum that freezes a database moves it back. No least-
  privilege variant: any role reads `pg_database`. Uploads under `dt=pgXidAge`,
  proposed and unconfirmed.
- `pg_xid_age_connect_failure.txt` and `pg_xid_age_sample_error.txt` — the two
  regimes, on the same clock as the `pg_bloat_*` counterparts.
- `pg_nondefault_settings_full.txt` — `pg_settings`' own six columns, every
  setting whose `source` is neither `default` nor `override`, by `name`,
  `scope=database`: settings made for one database or one role show only in
  sessions there. The agent's own startup settings are listed as
  `source=client`. `primary_conninfo` holds a password, written as
  `password=<redacted>` with the rest of the value kept, and the header's
  `redacted=1` counts it; `redacted=0` is written too, so a reader knows the
  scan ran. The one change between the samples is a reload that halved
  `log_min_duration_statement`. No least-privilege variant: a role without
  `pg_read_all_settings` gets fewer rows, never empty cells. Uploads under
  `dt=pgSettings`, proposed and unconfirmed.
- `pg_nondefault_settings_connect_failure.txt` and
  `pg_nondefault_settings_sample_error.txt` — the two regimes, on the same clock
  as the `pg_bloat_*` counterparts.
- `pg_catalog_map_full.txt` — read once, at the start: three blocks naming the
  OIDs `pg_locks` holds. `pg_class` (tables, indexes, materialized views and
  partitioned tables), `pg_namespace` and `pg_database`, every row in the
  catalog's own order, with no sort and no cap. The first two are
  `scope=database`: they are the connected database's own catalogs, so a lock in
  another database keeps its OIDs. `pg_database` is `scope=cluster`. Blocks carry
  `sample=1` on their one header line, as `pg_metadata.txt`'s server block
  does: the file is read once, not sampled. Uploads under
  `dt=pgCatalogMap`, proposed and unconfirmed.
- `pg_catalog_map_connect_failure.txt` — two lines, `samples_expected=1`.
- `pg_catalog_map_block_error.txt` — the `pg_class` read timed out: its block
  carries `error=` and the column header with no rows, the other two blocks are
  whole, and the artifact is `status=complete`, as `pg_capacity.txt` is with a
  refused block.
- `pg_memory_full.txt` — `pg_shmem_allocations`' four columns, every
  allocation every sample, largest first, `scope=cluster`. The unnamed row is
  the shared memory not yet allocated; `<anonymous>` has an empty `off`, never
  `0`, having no one offset. Shared memory is sized at startup, so the two
  samples match. Uploads under `dt=pgMemory`, proposed and unconfirmed.
- `pg_memory_permission_denied.txt` — the role may not read the view (below
  PostgreSQL 15 anything short of superuser; from 15, anything without
  `pg_read_all_stats`). Each sample is a block with `reason=permission_denied`
  and the column header alone, counted as written: the artifact is
  `status=complete`, since the refusal is the same answer every sample rather
  than a sample that failed. The refusal is found by `has_table_privilege`
  before the read, which is then not made, so it writes nothing into the
  server's own log.
- `pg_memory_connect_failure.txt` and `pg_memory_sample_error.txt` — the two
  regimes, on the same clock as the `pg_bloat_*` counterparts.
- `pg_health_full.txt` — a complete interval capture, on a 30s window so three
  samples fit on a page; the default 120s window is the same shape with twelve.
  `pg_stat_database` is read **unfiltered**, so the block carries every database
  in the cluster plus the `datid=0` shared-objects row, whose `datname` is NULL
  because it accounts for shared relations rather than a database.
  `scope=cluster`, and `db=`/`dbid=` mean *connected through*, not *about*.
- `pg_health_connect_failure.txt` — two lines, as above.
- `pg_health_sample_error.txt` — sample 2's statement timed out. Sample 3 is
  still taken: a failed sample never ends the window.
- `pg_health_no_sessions_fatal.txt` — a server predating `sessions_fatal`
  (PostgreSQL 13 and older). The sample is retried without the column, the
  header carries `sessions_fatal=unavailable` with the quoted `reason=`, and
  the column stays in the body with every cell empty — a key present in one
  block of a shape is present in every block of that shape. `status=complete`:
  ten of eleven columns is a captured sample, not a failed one.
- `pg_capacity_pg17.txt` — a complete capture against PostgreSQL 17 or 18:
  **five blocks on every sample**. The checkpoint counters are three of them, one
  per view 17 split them across, each under the view's own name and column
  names: `pg_stat_checkpointer` (`num_timed`, `num_requested`,
  `buffers_written`), `pg_stat_bgwriter` (`buffers_clean`) and `pg_stat_io`
  (`buffers_backend`: the relation writes and extensions of every process but
  the checkpointer and the background writer, which on 16, where both exist,
  matched the old column apart from the sync requests DDL makes without writing
  a buffer). Each carries its own view's `stats_reset`, and the three differ:
  the views reset independently from 17 on. Then the connected database's
  `pg_stat_database` row, `scope=database` in a cluster file, and the WAL size.
  Every block is `v=4`, the file's own version, on the
  capture line of a sample block and on the preamble and the closing block.
- `pg_capacity_pre17.txt` — the same capture against 14–16. One checkpoint
  block, `source=pg_stat_bgwriter`, the view that held all five counters then,
  under their old names and with its one `stats_reset`. The counters carry the
  same values as the 17 fixture's, so the pair sets each old name beside its
  new one; mapping one to the other is the server's.
- `pg_capacity_wal_denied.txt` — the least-privilege role. `pg_ls_waldir()`
  needs `pg_monitor` or superuser, so a role holding only `LOGIN` is denied: the
  WAL block is its header and its column header with `reason=permission_denied`
  saying why, the other blocks are populated, and the artifact is
  `complete`. One refused read costs its own block, never the reads that
  succeeded beside it. The refusal is found by `has_function_privilege` before
  the call, which is then not made, so there is no server error to quote and
  none in the server's own log; `error=` is left for a read that failed.
- `pg_capacity_connect_failure.txt` — two lines, as above.
- `pg_replication_full.txt` — a complete interval capture of a primary, on a 30s
  window so three samples fit on a page. **Two blocks per sample**: the
  connected WAL senders and the replication slots, in that order, sharing one
  `sample_id=` and one `ts=`. One replica and two slots — a physical slot held by
  the replica whose `active_pid` equals the `pid` in the block above it, and an
  abandoned logical slot with no consumer, which is the WAL-exhaustion incident.
  The slots are ordered by `slot_name`, so the logical one leads. `safe_wal_size`
  is populated, which means this fixture's cluster has `max_slot_wal_keep_size`
  set: at its `-1` default the column is NULL for **every** slot in the cluster,
  because it is a cluster GUC rather than a per-slot property, so a fixture
  showing one populated cell beside an empty one would depict something the
  server cannot produce.
  The block carries **23 columns on every supported version**, the last seven
  read through `to_jsonb(s) ->> '...'` because 16, 17, 18 and 19 each added some
  of them. The last, `slotsync_skip_reason` (19), says why the last sync of a
  slot to a standby was skipped; the fixture's slots are 18's (the capture line's
  `engine_version=170004` is the value every golden's fake reports), so it is
  empty and not in `optional_columns=`. It is an added column, so `v=` did not
  change.
  `retained_bytes`, beside `restart_lsn`, is the one column the view doesn't have:
  the WAL each slot holds back, measured against the current WAL position, or on a
  standby against the greater of the WAL received and the WAL replayed, because
  `pg_current_wal_lsn()` raises during recovery. The fixture's figures are each
  `restart_lsn` against the sender's `sent_lsn` in the same sample, and the
  abandoned logical slot's grows every sample, which is the urgency
  `active=false` alone can't show.
  `optional_columns=` in the header is which of the seven the *server* has, read
  from `pg_attribute` in the same statement — not which are populated:
  `conflicting` is empty on the physical slot because it does not apply, and
  listed in the header because PostgreSQL 18 has the column. That distinction is
  the key's whole job, since an empty cell alone cannot separate *the server
  does not have this column* from *this column does not apply here*.
- `pg_replication_pre16.txt` — the same capture against 14 or 15, and the pair is
  the contract. **Exactly one structural difference is permitted**: the absent
  `optional_columns=` key. The column header is identical and the last seven
  cells are empty, because the extraction yields NULL on a server without the
  column rather than raising, which is what lets one statement cover every
  version.
  The key is *absent* rather than empty: `string_agg` over no matching rows is
  NULL, and a NULL header value is never written.
- `pg_replication_none.txt` — a standalone server. Three samples of two
  header-only blocks, and `status=complete`. **No `optional_columns=` on any
  version**, because the presence set rides on the rows and there are none — and
  that is right, since with no rows there are no empty cells to disambiguate.
  This is what most captures look
  like, and it is the captured-and-found-nothing shape rather than a failure:
  "no replication is configured" is a finding, not an absence. The honest cost is
  ~26 lines of nothing on the majority of captures; writing the blocks only when
  non-empty would make an absent block ambiguous between *no replicas* and *the
  sample never ran*.
- `pg_replication_connect_failure.txt` — two lines, as above.
- `pg_sessions_full.txt` — a complete interval capture on a 6s window at a 2s
  cadence, so three samples fit on a page; the default 120s window is the same
  shape with sixty. **Two blocks per sample**, `pg_stat_activity` then `pg_locks`,
  sharing one `sample_id=` and one `ts=`. The cluster is a blocking chain: 1093 holds
  a row lock and sleeps inside its transaction, 1105 waits on 1093's transaction
  id and 1106 waits on the tuple lock 1105 now holds. The head of a chain is the
  session waiting on nothing — 1093 is `active` on `wait_event_type=Timeout`, not
  on a `Lock`. The three contending rows are byte-identical in every sample, which
  is what a stuck chain looks like: none of them has issued a new statement, so no
  clock moves, and `xact_start` is what turns "idle in transaction" from a state
  into a duration. Their statements keep their shape and lose their values
  (`SET status='<redacted>' WHERE id=<redacted>`), seven in each activity block,
  which says `redacted=7`.

  **The chain is why both blocks live in one artifact, and it is readable off the
  file with two equi-joins and no `pg_blocking_pids()`.** 1105's `transactionid`
  row is `granted=false` with `waitstart` set, and the `granted=true` row for the
  same `789` belongs to 1093 — *1093 blocks 1105*. 1106's `tuple` row is
  `granted=false` on `(relation=16432, page=1, tuple=115)`, and the granted row
  for that tuple belongs to 1105 — *1105 blocks 1106*. A chain two deep already
  uses two different join keys, which is why `page` and `tuple` are captured
  rather than dropped as implementation detail: a capture without them would find
  one-deep chains and silently truncate deeper ones. `waitstart` is set on exactly
  the ungranted rows, so one sample carries a wait's duration — but `granted` is
  the marker and `waitstart` only the clock, since the server is allowed to record
  it slightly after a wait begins.

  Row 1116 is the capture's own backend, identifiable by
  `application_name=yCrash-DB-Agent` and captured like every other
  session: the requirements document asks for `WHERE pid <> pg_backend_pid()`
  and this statement has no `WHERE` clause at all, so the row count agrees with
  `pg_capacity.txt`'s and the server drops the row if it wants to. `datid`,
  `usesysid`, `database` and `relation` are OIDs and the agent never resolves any
  of them to a name — relation OIDs are per-database and collide across a cluster,
  so resolving one from the wrong database is silently wrong rather than merely
  unhelpful. The file shows what that costs: of the relations locked here, only
  `16432` is a user table the bundle can name from `pg_bloat.txt`; `16439` is its
  primary-key index and `12073` is `pg_locks` itself, and both stay digits.
- `pg_sessions_idle.txt` — no contention, which is the shape most captures
  produce and a finding rather than an absence: no `granted=false` row anywhere,
  every `waitstart` empty, and a locks block holding only the capture's own read.
  A backend idle between statements holds no locks at all — 1080 is `idle` with
  `xact_start` empty, which is exactly what separates it from the incident this
  artifact exists for, since `pg_stat_activity` still shows the last statement it
  ran. 1042 is the row `backend_type` exists to separate from an application
  connection: a background worker, whose `datid` and `datname` are empty because
  it belongs to no database, and whose `query` is an empty string rather than a
  NULL. Both render as an empty cell, which is the package's rule everywhere —
  empty means "not read", never "read as zero".
- `pg_sessions_least_privilege.txt` — **the file to read carefully.** The same
  cluster captured by a role holding nothing but `LOGIN`. Every row is present,
  the counts are right, `status=complete`, and there is no `error=` anywhere: a
  least-privilege capture of this artifact is *silent*. What degraded is per
  column, never per artifact. The identity columns survive — `pid`,
  `datid`/`datname`, `usesysid`/`usename`, `application_name`, and
  `backend_xid`/`backend_xmin` where the backend holds them — so the capture
  still says which database, which role and which application, and still names
  the session holding the transaction the others are queued behind. Thirteen
  cells are empty: the state, the wait detail, the clocks and the client
  identity. And `query` carries the literal string `<insufficient privilege>`
  rather than a NULL — the first column in the feature where the server hands
  back a sentence instead of an absence, and the one place the artifact's
  empty-means-not-read rule does not apply. A reader rendering it verbatim
  shows a cluster of sessions all running a statement by that name. The agent
  captures it as it arrived and never matches on it; `pg_metadata.txt`'s
  `has_pg_read_all_stats` is what tells a masked capture from an unmasked one.
  The capture's own row is unmasked, because a role always sees the sessions it
  owns — which is part of why the file looks complete.

  **And the `pg_locks` block below it is byte-identical to `pg_sessions_full.txt`'s**,
  because that view needs no grant at all. The pair is the contract: the two
  blocks of this artifact degrade in opposite directions, and at the privilege
  floor the capture still recovers the whole shape of the chain — 1093 holds
  `789`, 1105 is queued on it since `14:32:03.144`, 1106 is queued behind 1105 for
  the tuple — while being unable to quote a single statement. A report that
  suppressed this artifact for being under-privileged would throw that away.
- `pg_sessions_query_text.txt` — the fixture the parse contract has been missing.
  Four sessions: one whose `query` carries embedded newlines, one whose `query`
  carries a line beginning with `#` — the exact shape of a block header, inside a
  quoted name, since a value would lose it — one carrying commas and double quotes
  in its names, and one changing a role's password. What it pins: **every data row is exactly
  one physical line, and no line but a block header begins with `#`.** The first
  holds because `singleLine` replaces every line break before the row is written,
  so `encoding/csv` never emits a multi-line record. The second holds because
  `pid` is the first column and is an integer on every row, which is why the
  column order is a decision rather than an aesthetic. A line-oriented parser and
  a record-aware parser therefore read this file identically. One divergence is
  visible in the first row and is deliberate: the agent collapses *line breaks*
  only, so the query's internal runs of spaces survive. That is a smaller
  mutation than "collapse whitespace runs", and it is the one that buys the parse
  property without further rewriting what the application submitted. The one
  rewrite the agent does make is the values: the first session's `300`, the third's
  string and the fourth's password, an `ALTER ROLE … PASSWORD` in flight, are each
  written `<redacted>` or `'<redacted>'`, and every activity block says
  `redacted=3`.
- `pg_slow_queries_full.txt` — a complete start-and-end capture against an
  extension-1.12 server. **Two blocks per sample and 38 columns**, the widest
  block in the feature, where the requirements document names eight. Read the
  `order_items` rows of the two `pg_stat_statements` blocks together and the
  artifact's whole purpose is on the page: `128740 − 128400 = 340` calls, and
  `(9891810.5 − 9820410.5) / 340 = 210.0` ms — the report's headline number,
  computed server-side from two blocks and nothing else. The agent joins
  nothing.
  **The `pg_stat_statements_info` block is what says that arithmetic means
  anything, and the requirements document does not ask for it.** `stats_reset`
  reads the same value in both samples here, which is the file saying no counter
  reset happened inside the window; had it moved, every delta above would be
  `end − start` across a reset — a large negative number, or worse, a small
  positive one that looks entirely plausible, with no in-band signal anywhere in
  the counters. `dealloc` is `0`; had it risen, entries were evicted because
  `pg_stat_statements.max` was exceeded, and eviction plus re-insertion restarts
  a `queryid`'s counters from zero, so its delta reads as a query that got
  dramatically faster. Neither is detectable from the 38 columns beside them.
  **The block leads sample 1 and closes sample 2**, and that is a decision rather
  than a layout: with a fixed statements-then-info order at both ends, a full
  reset landing between the opening statements read and its info read would
  invalidate the whole file while leaving the two `stats_reset` values equal.
  Read outermost, the two readings enclose every other read in the window.
  Within one `sample_id=` the block order is parser-neutral — it dispatches on
  `source=` — and both blocks carry the sample's single clock read as `ts=`.
  What the block cannot see is a **targeted** `pg_stat_statements_reset(userid,
  dbid, queryid)`: verified live on 18, it moves neither value. On extension
  1.11+ the per-row `stats_since` is the counter-signal; below 1.11 a targeted
  reset is undetectable, which is a documented limitation rather than a gap the
  agent can close.
  **The rows are in `total_exec_time` order, highest first**, ties broken on
  the key, because each sample is the 100 statements with the highest total.
  This fixture's statements are all inside the 100, so both samples hold the
  same ones apart from the agent's own read. On a real server a statement can
  enter or leave the 100 between samples, and then has no row in the other
  sample to delta against. A fixture in another order would depict something
  the statement cannot return.
  **`stddev_exec_time` sits beside `max_exec_time`**, a column added without a
  `v` bump (see *Versioning*). Neither is a counter: both describe every call
  since the entry's statistics were reset (on 1.11 and later `max_exec_time`
  since `minmax_stats_since`), so the delta arithmetic above does not apply to
  them.
  **`blk_read_time` and `blk_write_time` are empty while `shared_blk_read_time`
  and `shared_blk_write_time` are `0`, in the same row.** Extension 1.11 renamed
  that pair *and re-scoped it* — before 1.11 it counted shared and local block
  I/O together — so they are two output columns and never both populated.
  Empty means the server does not have the column; `0` means it has it and
  `track_io_timing` is off. `optional_columns=` says which of the eleven the
  server had, and `pg_metadata.txt`'s `track_io_timing` says why the ones it had
  read zero. The same reading applies to the four plan columns, which are `0` on
  every row because `pg_stat_statements.track_planning` is off by default.
  **The fourth row of sample 2 is the agent's own opening read**, `calls=1`,
  under the capture role's `userid`. It is the only genuinely *new* entry the
  capture adds between the endpoints — every other collector's statements are
  entries in both samples, and their deltas are the window's capture cost
  itemised. This view has no `application_name` column, so `userid` and the
  statement text are the only handles a receiver has for telling capture
  overhead from customer workload.
- `pg_slow_queries_truncated.txt` — the same capture with a top of two: each
  sample writes the two statements with the highest `total_exec_time` of the
  three and four `statements_total=` counts, and says `truncated=true`. The
  info block is not a list and stays `truncated=false`.
- `pg_slow_queries_pre17.txt` — the same capture against an extension-1.10
  server, and the pair is the contract. **Exactly three structural differences
  are permitted**: the `blk_*_time` pair populated where the other file leaves
  it empty and the four 1.11 columns empty where the other populates them, both
  `*_since` columns empty, and a different `optional_columns=`. The column
  header is byte-identical, which is what one statement covering extension 1.8
  through 1.12 buys — the eleven varying columns are read out of a `to_jsonb` of
  the row, where a version without the column yields NULL rather than raising
  42703. Note which servers this is: 1.10 ships on PostgreSQL **15 and 16**,
  1.9 on 14, 1.11 on 17 and 1.12 on 18 — two server versions sharing one
  extension version, which is why `server_version_num` cannot even name this
  axis, let alone select on it.
- `pg_slow_queries_least_privilege.txt` — the file to read carefully, and the
  inverse of `pg_sessions_least_privilege.txt`. Every row is present, every
  counter is exact, `statements_total` is right, there is no `error=` anywhere
  and the artifact is `complete` — **and three of the four rows have no key.**
  A role without `pg_read_all_stats` reads `queryid` NULL and `query` as the
  `<insufficient privilege>` sentinel on every row it does not own, while
  `calls`, `total_exec_time` and the block counters stay correct: measured as
  `yc_restricted`, 277 of 319 rows on 18 and 124 of 152 on 14. Those rows cannot
  be merged against the other sample, told apart from each other, or joined to
  `pg_sessions.txt`'s `query_id`. In `pg_stat_activity` the identity survives
  masking and the detail is lost, so a least-privilege capture still shapes the
  blocking chain; here the detail survives and the identity does not.
  **The one surviving row is the last, because it is the lightest.** A role
  always sees the statements it executed itself, so the agent's own read keeps
  its `queryid`. The ranking reads counters, which masking leaves exact, so a
  least-privilege top holds the same statements a privileged one would, most of
  them without a key. Nothing in this file says the capture was degraded.
  `pg_metadata.txt`'s `has_pg_read_all_stats` does, and the count of empty lead
  cells does; that is the whole of the discriminator.
- `pg_slow_queries_query_text.txt` — this artifact's half of the parse contract,
  and it has one case `pg_sessions_query_text.txt` does not. Seven rows: a query
  with embedded newlines, one carrying a line that begins with `#`, one with
  commas and double quotes, one multi-byte with a trailing comment, one whose
  `query` is **NULL** — the
  shape the extension's documentation permits when its external query-text file
  has been discarded, where the row costs a cell rather than the block — a
  `CREATE ROLE … PASSWORD`, which the view keeps with its literal, and one masked
  row. The rows are built by hand, so two hold constants the view would have
  written as `$1`; it keeps a statement's comments and a utility statement's
  literals as they came. The file writes four values as `<redacted>`
  (`redacted=4`): the number, the string, the comment's text (`--<redacted>`) and
  the password. What it pins is the
  same claim: **every data row is exactly one
  physical line, and no line but a block header begins with `#`.**
  **The second half of that claim holds for a different reason here, which is
  the thing a reviewer should check rather than assume.** In `pg_sessions.txt`
  the argument was that `pid` leads and is an integer on every row. Here the
  lead cell is `queryid`, which is *empty* on every masked row — so a data line
  can begin with a comma, and the second row of each sample does. A line beginning
  with `,` is not a line beginning with `#`, so the contract holds; but the
  sessions argument does not transfer unchanged, and the comment on
  `statementColumnSpecs` says so.
- `pg_slow_queries_extension_absent.txt` — a complete two-sample capture of a
  database where `CREATE EXTENSION pg_stat_statements` was never run. Ten lines,
  not one data row, and **no `error=` anywhere**: `pg_stat_statements` holds
  cluster-wide statistics but its view exists only in the databases the
  extension was created in, so a capture pointed at `postgres` while the
  extension lives in `orders_db` has nothing to read — and that is a finding
  about the configuration, not a read that failed. `reason=extension_absent`
  carries it, on all four blocks, because one cause has to read as one cause;
  `library_loaded=true` beside it is the second half of the diagnosis, saying
  the cluster's problem is `CREATE EXTENSION` and not
  `shared_preload_libraries`. Three other reasons share the shape and are the
  fixtures' business rather than a golden's: `not_in_search_path` (with
  `schema_usage=` separating a path problem from a USAGE denial),
  `extension_too_old`, and `library_not_loaded`.
  **The block order is the other thing this file pins.** `pg_stat_statements_info`
  leads sample 1 and closes sample 2, so the two `stats_reset` readings enclose
  everything between the endpoints.
  **And it is the golden that does not move when the info block gains its
  read** — its four blocks were already header-only under the shared `reason=`,
  which is that rule visibly working. The one state where the two blocks of a
  sample carry *different* reasons is `reason=view_absent` on the info block,
  and it is exactly one extension version wide: measured on 18 by installing
  each in turn, 1.7 has neither `total_exec_time` nor the info view, **1.8 has
  the first and not the second**, and 1.9 has both. So a healthy extension at
  the floor reads its statements normally beside an info block that says the
  view has not been written yet — and `view_absent` never appears beside one of
  the four absences, where it would read as a second, unrelated problem.
- `pg_deadlocks_full.txt` — **the first artifact here that is not CSV**, and the
  only shape in the bundle whose body is opaque bytes. A 30-second window on a
  cluster logging to `stderr`, with one real deadlock: sample 1 seeks to EOF and
  matches nothing, sample 2 reads unrelated traffic, the event lands in sample 3
  — the first read taken *after* it was written, which is the sense in which the
  ten-second interval is a latency and not a loss — and the drain closes the
  final interval `Every`'s offsets leave open.
  **`bytes=` is the parsing contract and nothing else is.** Read the header line,
  read exactly that many bytes, expect the next header line; where `bytes=` is
  absent, as on the preamble and the closing block, there is no body. Never scan
  for a terminator: a first log line begins with the expansion of
  `log_line_prefix`, which the customer configures and which may legally begin
  with `#`. `bytes=` counts **bytes, not runes**, and the body may not be valid
  UTF-8 — this is the one artifact whose content the agent does not encode.
  The body always ends with a newline, which is a convenience for a pager and
  for `grep` and is *not* the contract.
  **The event's bytes are measured**, from a `postgres:18` container on
  2026-08-15, and two things in them are not in requirements §2.3: `ERROR:` is
  followed by **two** spaces, and the report continues past `DETAIL:` into
  `HINT:`, `CONTEXT:` and `STATEMENT:`. A matcher written from the document
  matches nothing, on every server, forever, while reporting `status=complete`.
  The `log_path=` here is relative because the fixture's data directory is the
  test's working directory, which is what makes the golden reproducible on every
  machine; a real server reports an absolute one.
  **The statements are redacted, and nothing else is.** The text after each
  `Process <n>: ` in the `DETAIL` and the whole `STATEMENT:` line become
  `<redacted>`; the lock waits, the process and transaction numbers, the relation
  and the tuple stay, because they are the finding. `redacted=3` counts the
  replacements, and every block that reports a read carries it, `0` included,
  the drain too. A `QUERY:` line keeps its SQL with its values replaced, and a
  `CONTEXT:` line loses the SQL, row data or bind values it quotes; the csvlog and
  jsonlog fixtures show the `CONTEXT` case.
- `pg_deadlocks_csvlog.txt` — a deadlock inside a PL/pgSQL function, measured
  from the matrix's postgres:18 container on 2026-09-27, as a CSV *record*
  spanning five physical lines, its `DETAIL` and `CONTEXT` inside quoted fields
  with real newlines in them. This is the fixture that shows why the body is
  length-delimited: in `csvlog` a body line can begin with anything at all, `#`
  included. `matched_by=sqlstate`, because the format carries `40P01` in a
  dedicated column and a five-character code is exact where a message is
  translatable. `redacted=4`: the two processes' statements, the function's
  `SQL statement "…"` frame in `CONTEXT` and the statement column. **Only the
  columns that changed are quoted again**, the way csvlog quotes (in double
  quotes, a quote doubled); every other byte of the record is as read.
- `pg_deadlocks_jsonlog.txt` — the same event again, as one JSON line. The only
  format with no boundary problem at all: one line, one event. The changed values
  are escaped again as jsonlog escapes them, and the rest of the line is as read.
- `pg_deadlocks_remote.txt` — Mode R, and **the file the "not observable"
  rendering is built against.** Twelve header-only blocks, each
  `reason=unreadable log_access=none`, and **no `matched=` key anywhere in
  it**, nor `redacted=`. The missing key is the design: `matched=0` is a measurement — the log was
  read and held no event — where a `reason=` is an absence of measurement.
  Writing `matched=0` beside a reason would put a number in the file that a
  receiver can sum, average or render as a green tick. `status=complete` is
  honest: every scheduled sample was written, and the artifact's content is the
  reason it is empty. Four causes produce this shape and each is written rather
  than summarised — `collector_off`, `unresolved`, `unreadable`, `settings_unread`.
- `pg_checkpoint_log_full.txt` — the third log tail, born under spec v1.2 and
  uploading under `dt=pgCheckpointLog`, proposed and unconfirmed, like its two
  sampled siblings. Two completion lines in one window, both one line:
  the one measured from the matrix's postgres:18 container on 2026-09-02, with
  18's SLRU and lsn fields, and the spec's own pre-18 example. Around each, the
  checkpoint's `starting:` line and an unrelated entry after it — the neighbours
  the stderr boundary rule needs, and the ones that must not be taken for the
  event. **`matched_by=message` on every block, csvlog or not:** a completion
  line is `LOG` severity, and every `LOG` line carries the one SQLSTATE `00000`,
  so no code names the event and the message decides in every format — the
  shape `pg_explain.txt`'s tail set for `auto_explain`. `lc_messages` can
  translate it everywhere, where the two siblings are blind on stderr only.
- `pg_checkpoint_log_unreadable.txt` — the remote regime, three samples with
  `reason=unreadable` and no `matched=` anywhere: the counters in
  `pg_capacity.txt` say how many checkpoints ran, this file says what each cost,
  and a zero here would claim none did. The server writes the line only under
  `log_checkpoints = on` — the default since 15, off on 14 — which is the row
  `pg_metadata.txt` now carries so an empty file can be read against it.
- `pg_timeouts_full.txt` — all three timeout types in one window, at their
  measured line counts: the statement timeout is two lines, the lock timeout is
  three (its `CONTEXT:` names the relation and the tuple), and **the
  idle-in-transaction `FATAL` is one**. That last one is the fixture that would
  have prevented a bug in the requirements document, which shows a `STATEMENT:`
  line PostgreSQL does not write and cannot: the timeout fires precisely because
  the backend is running no statement. A parser implementing "the line plus the
  following `STATEMENT:` line" either drops the event or attaches the *next*
  event's statement to it — inventing a statement for the timeout a DBA uses to
  find which application leaked a transaction. A second lock timeout, on an
  `ALTER ROLE … PASSWORD`, is constructed in the measured shape. Every
  `STATEMENT:` line loses its values and keeps the rest of its bytes as logged:
  `SET statement_timeout='<redacted>'; SELECT pg_sleep(<redacted>);`, and the
  password `'<redacted>'`, so the second block says `redacted=2` and the third
  `matched=2 redacted=4`, and each block's `bytes=` is its body as written. The lock
  timeout's `CONTEXT:` line, a tuple and a relation, and the idle-in-transaction
  `FATAL`, which quotes nothing, are as logged.
- `pg_timeouts_unreadable.txt` — the outcome an operator hits first, and the one
  artifact in the feature with no fallback of any kind. `pg_health.txt`'s
  `pg_stat_database.deadlocks` counter is a substitute for deadlocks in Mode R;
  **nothing anywhere counts timeouts.**
- `pg_timeouts_from_m3.txt` — a capture whose connection was refused, started
  by M3 cycles that had the log open: the tail reads the file they read,
  without a connection, from its end at the start of the window (`from_offset=`
  in the first block), `log_resolved_by=m3` on every block and no `dbid`, since
  no connection named it. A statement timeout logged in the window is held
  until the next entry proves its end and written redacted, as on a connected
  run. The closing block says `status=connect_failed` with `samples_written=3`:
  the samples were taken, and the connection was still refused. The temporary
  data directory is written as `/var/lib/postgresql/17/main`.
- `pg_errors_full.txt` — the fourth log tail, uploading under `dt=pgErrors`,
  proposed and unconfirmed. **The log's entries alone, with no header line:** no
  preamble, sample block or closing block (`Artifact.NoHeaders`), so the file
  reads as the server's own log. The events are measured from the matrix's
  postgres:18 container on 2026-09-27: a unique violation with its `DETAIL` and
  `STATEMENT` lines, a `FATAL` at connection, a client's cancel (`57014`, like a
  statement timeout) and a `NOWAIT` refusal (`55P03`, like a lock timeout).
  Between them sit a statement timeout, which this file leaves to
  `pg_timeouts.txt`, a `WARNING`, below the three levels, and `LOG` lines. The
  entry's level decides, and the deadlock and timeout matchers are run as their
  own tails run them to exclude what they take, so no event is in two files.
  **Redacted as `pg_deadlocks.txt` is**, plus the values an error quotes: the
  unique violation's `DETAIL` becomes `Key (id)=(<redacted>) already exists.`
  and the values in every `STATEMENT:` line `<redacted>`; the `FATAL` quotes a
  database's name — a name, and kept. Values in an error's message are found by
  a list of known English message shapes (`invalid input syntax for type
  integer: "…"` and the like), because PostgreSQL quotes names and values alike.
  A log that cannot be read leaves the file empty, which
  `TestErrorsUnreadableLogLeavesTheFileEmpty` pins without a golden; an empty
  file is not uploaded.
- `pg_errors_translated_jsonlog.txt` — `pg_errors_full.txt`'s rules on a server
  whose `lc_messages` is `de_DE.UTF-8`, in jsonlog, which keeps the English level.
  The two records are measured from a postgres:17.12 container on 2026-12-05: a
  unique violation inside a `DO` block, whose `CONTEXT` frame quotes the
  statement that failed, and a refused password. The message, `DETAIL` and
  `CONTEXT` are replaced whole, since the English shapes cannot find the values
  in German text; the statement keeps its shape, its dollar-quoted body a
  string and so replaced.
- `pg_errors_translated_stderr.txt` — the same server in stderr, from the same
  container: a refused password's `FATAL`, then a deadlock, a statement timeout
  and a missing relation at the German level `FEHLER`. Only the `FATAL` is
  matched. The `FEHLER` lines open no entry, so they are read as part of its
  `DETAIL`; the deadlock's own `DETAIL` line, whose keyword German keeps, opens a
  second `DETAIL`, and everything after it is read as part of that. All three
  fields are replaced whole.
- `pg_errors_from_m3.txt` — a capture whose connection was refused, started
  by M3 cycles that had the log open: the tail reads the file they read,
  without a connection, from its end at the start of the window. A unique
  violation logged in the window is held until the next entry proves its end
  and written redacted, as on a connected run; the file holds that entry alone.
  `pg_timeouts_from_m3.txt` shows the headers of the same run.
- `logshapes/` — inputs, not goldens: entries copied byte for byte from the logs
  of PostgreSQL 14 to 19 with `log_statement = all`, `log_min_duration_statement
  = 0` and `auto_explain`, from a German 17 and 18 (`-de`), and from a 17 with
  `log_error_verbosity = verbose` (`-verbose`), in each format, with a value
  planted in a statement, a bind, a portal, a cursor, a plan, a deadlock, a
  changed setting or a replication conflict (on the subscriber of 18 and 19);
  and (`-extensions`) from 14, 18 and 19 with pgaudit and pg_cron, in what they
  write: audited statements and their parameters, and a scheduled job's command.
  `loghistory_test.go` checks that the history's rules leave none of them.
- `pg_log_history.txt` — the log before an incident, uploading under
  `dt=pgLogHistory`, which only a full capture that `capture-db` starts writes:
  read once, at the window's opening (`schedule=once`), from 15 minutes before
  the incident (`window_start=`) to where the log tails begin. The window here
  crosses a rotation, so the file before it, found by listing `log_directory`
  under `log_filename`'s pattern (`log_resolved_by=glob`), comes first, then the
  current file. Every level is kept, each entry whole and redacted as
  `pg_errors.txt`'s are, and with the rules for the values entries below
  `ERROR` carry: here a prepared statement's `execute` with its `Parameters:`,
  the `auto_explain` plan logged after it, and a setting a reload changed. The
  entry logged before the window is left out. The
  current file is read to its end, `to_offset=`, where the log tails open; only
  an entry whose last line has not ended would be left to them. `window_end=` is
  when the history read the log's end. Where the caps cut a block, it says
  `truncated=true` and `lines_dropped=`, keeping the latest entries;
  `events_truncated=` counts an entry cut at 256 KiB, and `scan_truncated=true`
  with `skipped_bytes=` says the scan back stopped at 256 MiB (`error=` where a
  read failed). `events_unreadable=` counts csvlog and jsonlog stretches that do
  not read as records. Where no entry older than the window was found, the
  oldest block says `window_start_reached=false` and
  `window_start_reached_reason=`. A block whose entries could not be placed
  carries `reason=` and `bytes=0`: `no_entry_times`, `timezone_unknown`, or a
  log tail's reasons. The temporary data directory is written as
  `/var/lib/postgresql/17/main`.
- `pg_m3_connect_failed.txt` — an M3 sample, one file per cycle, from a cycle
  whose connection was refused for want of a slot. The opening line has
  `schedule=periodic`, the cycle's period as `interval=` and
  `samples_expected=1`, and its `ts=` is the cycle's scheduled start; neither
  line has `window=` or `samples_skipped=`. The closing line says how the
  cycle ended: `samples_written=` is 1 when a read of the database succeeded,
  and `cycles_skipped=` is always written, `0` included. Beside
  `connect_error=too_many_connections`, `connect_message=` carries the
  server's own message, which says whose limit was reached. A refused cycle
  leaves its reads of the database out; a cycle that loses its connection
  names the reads it did not make in `blocks_not_read=`, a comma-separated
  list of `source=` names, beside `connection_error=`. Every block of a sample
  has the capture line and the sample line, all with the scheduled start as
  `ts=`, and the sample is `v=1` throughout. Four blocks need no connection and
  are in every sample. `pg_metadata_target` is `pg_metadata.txt`'s target
  block without `explain_mode` and `explain_literals`, its `agent_ts` the
  agent's clock when the block was written. `agent` is the same-host answer
  under `pg_metadata.txt`'s four keys, with `host_artifacts` and
  `host_metrics_available`; with no connection to check over, and no yes or no
  measured before in the process, it is `unknown` with `reason=no_connection`.
  Where host data is not sent, `runner_load1` and
  `agent_cpu_pct` say whether the agent's own machine was busy.
  No full capture the server asked for is running: `deep_capture_running=false`,
  with `deep_capture_started` empty; while one runs beside the cycles, `true`
  and the time it started. `health_check` has one row per attempt of the
  cycle's health check: a connection of its own, opened from the cycle's
  start beside the reads (once the cycle's own connection has signed in or
  been refused, at most a second after the start), running `SELECT 1`. A row
  says when the attempt
  started, `connect_ms`, `query_ms` (empty where it did not connect), and
  what failed: `connect_error` as the closing line writes it, with
  `connect_message` beside `too_many_connections`, or `query_error`. Here
  the server refused all three attempts, each 14 seconds after the one before
  it ended. The sample line counts them in `attempts_made=` and, for the ones
  the deadline did not let start, `attempts_not_made=`; its times are the
  attempts', from the first one's start to the last one's end, or the
  monitoring user's read's in a cycle that made none. It also carries
  `monitoring_user_sessions=` and `monitoring_user_limit=`, read over the held
  connection and empty without one. The attempts run on a clock of their own
  in the tests, so the closing line's `ts=` comes before the last attempt's
  end here, which it never does in a real cycle: the file closes when the
  reads and the attempts have both ended. `log_error_lines`, in every sample,
  is the server log's new lines at `ERROR`, `FATAL` and `PANIC` (`format=text`;
  see `pg_m3_log_stderr.txt`). It finds the log through the settings it reads
  over the held connection; with none read yet in the process, as here, it says
  `reason=settings_unread` and `log_access=unknown`. A block that runs no
  statement has empty `start_ts`, `end_ts` and `duration_ms`; the log block's
  times, where it ran one, run from its settings read to the end of its read of
  the file.
- `pg_m3_full.txt` — an M3 sample from the database's host, read by a role
  with `pg_monitor` on a primary with `pg_stat_statements` 1.11. After
  `pg_metadata_target` and `agent` come the reads of the database, each a block
  of its own in read order: `pg_metadata_server` (19 keys;
  `settings_unavailable` lists the asked settings with no row, here none),
  `log_error_lines` (the log `pg_current_logfile()` names is not on the test's
  machine, so it says `reason=unreadable` and `log_access=none`, with how the
  log was found and its path), `pg_stat_database`,
  `pg_stat_activity_counts`, `pg_locks_waits`, `pg_prepared_xacts`,
  `pg_stat_activity_by_application`, `pg_stat_replication`,
  `pg_replication_slots`, `pg_ls_waldir`, `pg_stat_statements_info` and
  `pg_stat_statements`. `health_check` sits among them, where the monitoring
  user's read runs; its one attempt connected and answered, so the attempts
  that would follow a failure are not needed and not counted
  (`attempts_not_made=0`).
  Values are written as the full capture writes them; a numeric, such as an
  age in seconds or `lag_bytes`, as its exact decimal value, without the
  trailing zeros of the server's own text (`0`, not `0.000000`). An
  empty cell is a NULL: no open transaction, nothing waiting. A read whose
  list has a limit says how many rows it wrote and how many there were
  (`databases_written=`/`databases_total=`, `groups_written=`/`groups_total=`,
  `statements_written=`/`statements_total=`) and `truncated=true` when they
  differ. `pg_stat_statements` always has seven columns; `optional_columns=`
  names those of `toplevel` and `stats_since` the extension has, and the
  others are empty. In a run's first sample every listed statement's text is
  pending, so `pg_stat_statements_text` follows, the last read: one row per
  text, by the statement's whole key (`toplevel` empty at 1.8), each text cut
  at 1,000 characters (`queries_truncated=` counts the cut ones, written only
  above 0) and every value in it replaced by `<redacted>`, counted in
  `redacted=`. On the database's host the sample ends with `host_volumes`,
  which needs no connection: one row per directory `pg_metadata_server` named,
  `data_directory` and its `pg_wal` as `wal`, with `used_bytes`, the volume's
  size less the space a process without privileges may still use, and
  `total_bytes`. A directory that cannot be measured has empty sizes and
  `error` set to `permission_denied`, `not_found` or `other`; a role that may
  not read `data_directory` gives no rows and `reason=permission_denied`. It
  runs no statement, so its times are empty. The cycle closes `complete` with
  `samples_written=1`.
- `pg_m3_off_host.txt` — the same reads from a machine that is not the
  database's: the same-host check read the backend's PID and found no process
  with it (`agent_on_db_host=no`, `reason=pid_absent`), so the `agent` block
  carries the runner's two figures and there is no `host_volumes`. The check's
  statement is timed on the block's sample line.
- `pg_m3_outage_on_host.txt` — a cycle refused for want of a slot, after a
  cycle of the same process measured a yes on the database's host, over a
  connection since lost. The yes is kept:
  `agent_on_db_host_by=carried`, with no evidence and the measured answer's
  reason (empty here), so `host_artifacts=captured` and there are no runner
  figures. A carried no keeps its reason, such as `pid_absent`. The answer is
  carried where the check could not run, its statement failed or it ran out of
  time (`probe_timeout`); a check that answered `unknown` is not.
  `host_volumes` measures the directories the cycle before named.
  `log_error_lines` still looks for the log without a connection, by the
  settings the cycle before read: through the data directory's
  `current_logfiles`, then `log_directory`; neither is on the test's machine, so
  it says `reason=unresolved`, with empty times, having run no statement.
  The refused cycle tried a new connection, which starts a run, so it has a
  `capture_id` of its own and is `sample_id=1`.
- `pg_m3_later.txt` — the off-host reads one cycle later in the same run
  (`sample_id=2`), after the server answered the first sample's upload with
  200. Every listed statement's text has been acknowledged, so the sample has
  no `pg_stat_statements_text` block. The block is written where a listed
  statement's text is pending, and with the statement block's `reason=` where
  that block has one. After a text read fails, it says `reason=backing_off`
  with `texts_pending=`, the number of texts pending, for the next 15 cycles.
- `pg_m3_after_skipped_cycle.txt` — the same run's sample after a cycle that
  ran past its period: the next scheduled start was skipped, so this sample is
  `sample_id=3` (the skipped cycle used up 2), its `ts=` two periods after the
  first, and its closing line says `cycles_skipped=1`. Otherwise it is
  `pg_m3_later.txt`.
- `pg_m3_login_only.txt` — the reads by a role with LOGIN alone. The settings
  it may not read are written empty and listed in `settings_unavailable`, and
  `has_pg_read_all_stats=false`. Other roles' sessions are in no count but
  `hidden`, the by-application list is empty, a WAL sender's row holds only
  its `pid` and `application_name`, `pg_ls_waldir` is asked first and says
  `reason=permission_denied` with no rows, and the statement block has no rows
  and counts the ones it could not key in `statements_hidden=`, so no text is
  pending and there is no text block. No setting or function tells the role
  where the log is, so `log_error_lines` says `reason=unresolved`. Every block
  is still `status=OK`: nothing was refused.
- `pg_m3_standby.txt` — the reads on a standby. Where `pg_metadata_server`
  read `is_in_recovery=true`, the sample adds `pg_wal_replay` and
  `pg_stat_wal_receiver` after `pg_stat_replication`; a primary's sample, and
  one whose `is_in_recovery` was not read, has neither.
- `pg_m3_connection_lost.txt` — a cycle whose connection the server ended
  during `pg_locks_waits`. That block is written with `status=ERROR` and the
  server's message; the reads after it are not made and not written, and the
  closing line names them in `blocks_not_read=`, in read order, beside
  `connection_error=`. `pg_stat_statements_text` is named only where the
  statement read ran and listed a statement whose text is pending, as the
  standby reads are named only where `is_in_recovery` was read, and where it
  would read the texts: a text block that writes a `reason=` instead, such as
  `backing_off`, is written. The blocks
  that need no connection are still written, `health_check` with its attempt
  and its two keys empty. A read made before the loss succeeded, so
  `samples_written=1`.
- `pg_m3_deadline_exceeded.txt` — a cycle that reached its deadline while
  `pg_locks_waits` ran: its period less 15 seconds, or a quarter of the period
  where that is less, so 45 seconds at `interval=60s`. The test moves the
  deadline's clock, not the statements' times. The read running at the
  deadline is written whole. No read of the database starts after it, the
  monitoring user's included, so `health_check`'s two keys are empty.
  `log_error_lines` read its settings before the deadline, right after
  `pg_metadata_server`; where the deadline falls before it, it reads the log by
  the settings an earlier cycle read, or says `reason=settings_unread`. The
  closing line says `status=deadline_exceeded` and names the reads that did
  not start in `blocks_not_read=`, in read order and only those that apply, as
  for a lost connection, but with no `connection_error=`: the connection is
  still held, and the next cycle goes on in the same run.
- `pg_m3_cancelled.txt` — a cycle the agent was stopped in while
  `pg_locks_waits` ran. As at the deadline, the read running is written whole,
  no read of the database starts after it, the monitoring user's included, and
  the closing line names the reads that did not start in `blocks_not_read=`,
  but it says `status=cancelled`. Where the deadline had also passed when the
  next read was due, the cycle says `status=deadline_exceeded`. A cycle stopped
  at any point before its file is written says `status=cancelled`, with
  `blocks_not_read=` empty where every read had run; a refused or lost
  connection keeps `connect_failed` or `connection_lost`.
- `pg_m3_log_stderr.txt`, `pg_m3_log_csvlog.txt`, `pg_m3_log_jsonlog.txt` —
  the `log_error_lines` block alone, from a run's second cycle on the
  database's host, reading a log the test writes in each format (its temporary
  data directory written as `/var/lib/postgresql/17/main`). The first cycle
  opened the log at its end, at `from_offset=153` on stderr, after earlier
  traffic; the second reads what was logged after it. The body is one line per
  entry at `ERROR`, `FATAL` or `PANIC`, deadlocks and statement timeouts among
  them, in the order logged, and `bytes=` is its length, the parsing contract
  as for the log tails (`pg_deadlocks_full.txt`): a stderr line begins with
  `log_line_prefix`, which may begin with `#`. Of a stderr entry only the
  first line is written; a `DETAIL`, `STATEMENT` or TAB-indented line after it
  is not. Of a csvlog record the time, level, code, message, user, database,
  application and process type are written as one CSV record, each field as
  the server quoted it; of a jsonlog record the same eight keys as one JSON
  object, in that order, a key the record lacks left out. The values a message
  quotes are replaced and counted in `redacted=`; a stderr line whose message
  goes on in the next line (`malformed array literal: "{1,2`) has lost the end
  of the value it quotes, so it is replaced from where the value opens. A
  first line the cycle's read ends right after is written in that cycle, read
  as cut only where a quote or a parenthesis in it is left open. In
  csvlog and jsonlog the monitoring user's records are left out before they are
  counted, and `monitoring_user_lines=` counts them; stderr names no user and
  has no such key. `matched=` counts every entry, `rows=` the lines written: a
  cycle writes the first 200 and counts the rest in `lines_dropped=`, with
  `truncated=true`. Where the log is not in English, or before `lc_messages`
  has been read in the process, each message is replaced whole
  (`ERROR:  <redacted>`). A block that followed a rotation adds `rotated=true`,
  `log_path_previous=` and `previous_to_offset=`, and one that opened the log
  after the first cycle `resolved_late=true`; the other keys of the log tails'
  read (`file_truncated=`, `scan_truncated=`, `skipped_bytes=`,
  `events_truncated=`, `partial_event=`, `carry_dropped=`) are written when
  they apply. A failed settings statement sets the block's `status=` and
  `error=`, beside the lines read by the settings the block had before. Once
  the settings say `logging_collector` is off, the block reads the open file to
  its end, closes it, and from the next cycle says `reason=collector_off`.

## Reader requirements

They apply to every consumer, including the server-side parser. `parseArtifact`
in `writer_test.go` is the reference implementation, and
`TestBlockHeaderIsNotACSVRecord` and `TestMetadataArtifactParsesByTheDocumentedRule`
pin the rule below against the driver text that motivates it.

- **Split the block headers off by their leading `#` before parsing anything as
  CSV.** A block header is **not** a CSV record and must never be handed to a
  CSV parser. `headerValue` quotes any value containing whitespace, which is
  every driver message, so a header carrying `connect_error=` or `reason=`
  presents as a bare `"` in a non-quoted field — a parse error, not a record.
  A value carrying a comma splits into several fields on top of that. This is
  not a corner case: it is what every refused connection writes, and a refused
  connection is what the artifact exists to record.
  The lines are unambiguous — the writer flattens every value onto one line, so
  one record is one line, and a line beginning with `#` is a block header and
  nothing else is.
- **A periodic file's sample block has two header lines**, the capture line and
  then the sample line:

  ```
  # capture_id=<uuid> target_id=<id> engine=postgres engine_version=<server_version_num> v=<n> format=<f> db=<db> dbid=<oid>
  # sample_id=<n> source=<source> start_ts=<ts> end_ts=<ts> duration_ms=<n> status=<status> rows=<n> truncated=<bool> scope=<scope> [k=v ...] ts=<ts>
  ```

  A block begins at a line starting `# capture_id=` or `# engine=`; a capture
  line is always followed by its sample line, and the body follows the sample
  line. The periodic files are the twelve SQL-sampled ones: `pg_sessions.txt`,
  `pg_health.txt`, `pg_xid_age.txt`, `pg_replication.txt`,
  `pg_nondefault_settings.txt`, `pg_memory.txt`, `pg_capacity.txt`,
  `pg_bloat.txt`, `pg_index_usage.txt`, `pg_tablespaces.txt`,
  `pg_slow_queries.txt` and `pg_explain.txt`, whose plan blocks are its sample
  blocks. The M3 sample, `pg_m3.txt`, writes every block between its opening
  and closing lines the same way. The periodic files' preamble and closing
  block, `pg_explain.txt`'s summaries, its unclaimed logged plans and its
  disabled marker, `pg_m3.txt`'s opening and closing lines, and every block of
  `pg_metadata.txt`, `pg_catalog_map.txt` and three of the four log tails keep
  one line; `pg_errors.txt` has none.
  On each line the spec's keys come first, in the spec's order, and ours after
  them. The capture line is the same on every sample block of a
  file: `capture_id` is one UUID for the whole run, the same in every file;
  `target_id` names the target; `engine_version` is the server's
  `server_version_num`, read when the connection is identified, and empty if that
  read failed. Across files only `v=` and `format=` may differ, and within
  `pg_m3.txt` only `format=`, which is `text` on the `log_error_lines` block.
- **Parse each block's body separately**, between its own header and the next.
  Every block that has a body opens it with its own column header, so a block is
  readable without the one before it — and a parser that concatenates the bodies
  has to guess which `key,value` line is a column header and which is data.
- Parse CSV **records**, not lines, within a body. Every body record has exactly
  two fields for `pg_metadata.txt`, and the artifact's own column count for a
  tabular one.
- Allow variable field counts anyway. In Go: `reader.FieldsPerRecord = -1`.
- Do **not** treat `#` as a comment character (in Go: leave `Comment` unset).
  That configuration parses "cleanly" and silently discards the block headers
  carrying `engine=`, `v=`, `format=` and `scope=`.
- **One file may carry more than one `source=`.** The window's own blocks name
  the artifact; a collector's blocks name what they read. `pg_health.txt`
  carries `pg_health` and `pg_stat_database`, `pg_bloat.txt` carries `pg_bloat`
  and `pg_stat_user_tables`, `pg_index_usage.txt` carries `pg_index_usage` and
  `pg_stat_user_indexes`, `pg_tablespaces.txt` carries `pg_tablespaces` and
  `pg_tablespace_size`, `pg_metadata.txt` carries four:
  `pg_metadata` for the preamble and the closing block, `pg_metadata_target`
  for what was configured, `pg_metadata_server` for what the server said, and
  `pg_metadata_tablespaces` for where its tablespaces live —
  `pg_capacity.txt` carries six from 17 on: `pg_capacity`,
  `pg_stat_checkpointer`, `pg_stat_bgwriter`, `pg_stat_io`, `pg_stat_database`
  and `pg_ls_waldir`, and four before 17, where
  `pg_stat_bgwriter` holds every checkpoint counter — `pg_replication.txt`
  carries three: `pg_replication`, `pg_stat_replication` and
  `pg_replication_slots` — and `pg_sessions.txt` three: `pg_sessions`,
  `pg_stat_activity` and `pg_locks`. **One `source=` is one shape**: two shapes
  under one dispatch key would make the column header load-bearing for dispatch.
  `pg_capacity.txt`'s own reads are the exception: each block names the view it
  read. So its `pg_stat_bgwriter` is five counters before 17 and one from 17,
  and its `pg_stat_database` is one database's five counters where
  `pg_health.txt`'s is every database's eleven columns; the column header says
  which.
- **One sample may be more than one block, and `samples_expected` counts
  samples.** `pg_capacity.txt` writes five blocks on every sample from 17 and
  three before, `pg_replication.txt` and `pg_sessions.txt` two, so their block
  count is never their sample count — on the default window `pg_sessions.txt`
  writes 120 sample blocks for 60 samples. Group a
  collector's
  blocks into samples by `sample_id=`, which every one of them carries (`sample=`
  on a block with one header line); the
  artifact's own `samples_expected`, `samples_written` and `samples_skipped` are
  about samples and nothing else. A sample that was neither written nor skipped
  failed. Every fixture here closes with `samples_skipped=0`: none has a sample
  that outruns its file's next tick, and the window's own tests cover one that
  does.
- **A block whose own read failed is still written**, with `error=` in its
  header and no rows under its column header. Within one sample the blocks fail
  independently: a `pg_capacity.txt` sample can carry five populated blocks and
  one that says why it is empty, and it is still a complete sample. The
  artifact-level stub — `sample_error=` on a block naming the artifact — is a
  different thing, and means the collector could not localise the failure at
  all. In a periodic file both are sample blocks, and `status=` says how the
  read ended.

### Block header keys

Split the header on unquoted whitespace into `k=v` tokens. On a one-line header
`engine`, `source`, `v`, `format` and `scope` always lead and `ts` always closes,
so a block's identity and its clock read are readable without parsing the
middle; on a sample block the capture line's eight keys are fixed, and the
sample line's nine lead and `ts` closes it.

- The sample line's keys are the block's own read. `start_ts` and `end_ts` are
  when the block's first statement began and its last ended, and `duration_ms`
  the difference in whole milliseconds; all three are empty on a block no
  statement was run for (a logged plan, a shape past the plan limit). A
  statement two blocks rely on is timed on the block its answer decides:
  `pg_slow_queries.txt`'s preflight on a block whose `reason=` or `error=` is
  its. A stub is timed over the whole sample. `rows` is the body's data rows,
  and on a plan block the plans in it, `1` or `0`. `truncated` is `true` where a
  row cap or a top list's limit left out rows the source had (the block's
  `<list>_written=` below its `<list>_total=`), and on a plan block where the
  plan was cut at its size cap, `false` everywhere else.
- `status=` on a sample block is `OK`, `ERROR` or `TIMEOUT`, and `TRUNCATED` on
  a plan cut at its cap, which its `plan_truncated=true` also says. `OK` includes a block whose data is absent by design
  and says why with `reason=` (a refused privilege, an extension not created, a
  server without the column). `ERROR` is a failed statement behind the block,
  with its `error=` or, on a stub, `sample_error=`; a block that still wrote its
  rows after one of its statements failed (`sizes=unavailable`) is `ERROR` too.
  `TIMEOUT` is that failure being SQLSTATE `57014` or the client's own
  deadline. A cancelled window is `ERROR`. On a preamble or closing block,
  `status=` keeps its own values: `started`, `complete`, `partial`,
  `connection_lost`, `connect_failed`, `cancelled` and `deadline_exceeded`.

- A key written with an empty value means "not read" — `dbid=` before a
  connection exists. It is not the same as the key being absent.
- Header keys, unlike body keys, may be **conditional**: `sizes=`, `reason=`,
  `queries_truncated=`, `error=`, `connect_error=` and `pg_explain.txt`'s
  `parameters=`, `literal_reason=`, `binds_seen=`, `binds_unidentified=`,
  `binds_rejected=` and `binds_dropped=` appear only when the thing they
  describe happened, and in each case absence is itself the value.
  `pg_explain.txt`'s `binds_harvested=` is a measurement like
  `plans_harvested=`, present on every summary under `explain: all` and absent
  under `logged`, where no tier reads bind records; `facts_error=` replaced the
  failure-only `activity_error=` when the read it described stopped being an
  activity read (Phase 4, slice 3), a rename of a key that appears only when a
  read failed.
  `pg_sessions.txt`'s is the one to read as a distinction rather than a warning:
  its absence means every `query` cell is the server's own text, and its presence
  means the agent cut that many of them at its own 8192-rune cap, marking each
  with a trailing `...`. The server's own truncation, at
  `track_activity_query_size`, ends a statement mid-token with no marker at all —
  `pg_metadata.txt` records that limit so the two stay tellable apart.
- `redacted=` counts the values a block's text had replaced with `<redacted>`,
  `0` included, on every block that carries captured text: each
  `pg_nondefault_settings.txt` sample, each `pg_sessions.txt` `pg_stat_activity`
  block and `pg_slow_queries.txt` `pg_stat_statements` block that read rows, each
  `pg_deadlocks.txt` and `pg_timeouts.txt` block that reports a read (the drain
  too; `pg_errors.txt` has no header lines, so no count), each
  `pg_log_history.txt` block that read a file, and each
  `pg_explain.txt` plan block, whose count takes in the literal tier's `error=`.
  It is absent where no text was read or written — a log tail's `reason=`
  block, `pg_explain.txt`'s summaries and its disabled marker — as `matched=`
  is. A plan keeps its nodes, costs, row counts, settings and identifier; only
  the constants in its expressions and its `Query Text` go
  (`pg_explain_literal.txt`: `order_id = <redacted>`), and `pg_metadata.txt`
  says so with `explain_literals=redacted`. In an XML plan the placeholder is
  written `&lt;redacted&gt;`, as the server escapes any `<` in element text.
- An artifact's preamble carries `schedule=` (`start_end`, `every` or `once`)
  and `interval=` (`10s`, or empty on the other two). Both are written for every
  artifact on every schedule, so the preamble is one fixed key set:
  `samples_expected` does not explain itself without the cadence, and the
  cadence is the agent's constant rather than the server's.
- **Deltas are computed against each block's own `ts=`, never against
  `interval=`.** A tick that fell due before its collector's previous sample
  ended is skipped rather than run late, so two blocks can be further apart
  than `interval=`; the closing block counts those ticks in
  `samples_skipped=`. A tick that waited only behind other collectors on its
  connection runs late, so two blocks can also be closer together. `interval=`
  is the nominal cadence, there to be compared against `ts=`.
- **`ts=` is the sample's clock read, not the block's.** Every block of one
  `sample_id=` carries the same value, taken before the sample's first statement
  ran — so in `pg_capacity.txt` the WAL block's `ts=` can precede its own read
  by as much as five statement timeouts, which its `start_ts=` shows. Equal `ts=`
  within one `sample_id=` is by construction and says nothing about the sampler
  running late; the rule above applies across samples.

### Versioning

`v=` is the artifact format version. The rule, stated once so it need not be
inferred from a diff: **additive keys do not bump `v`; removed or re-formed
keys do.** A reader that tokenises `k=v` is not got wrong by a key it has never
seen, and is got wrong by one that has changed meaning or gone away. `v=1`
therefore survived `schedule=` and `interval=` arriving.

`v=1` also survived `pg_metadata.txt` becoming four blocks, and that one is an
exception rather than the rule: the block structure changed, and a reader
written against the one-block form **would** be got wrong. It stays at 1 only
because no such reader exists — confirmed with the server team on 2026-08-09,
in as many words: no parser has been written against `pg_metadata.txt` v=1.
`pg_metadata.txt` has never had a `fromAgentFileName` entry either, so no bundle
has ever been classified and nothing has ever read one.

**That exemption is spent**, and the next shape change moved `v` onto
`Artifact` (`Version`, `1` when unset), so a break in one file bumps that file
alone and does not announce one in `pg_bloat.txt` or `pg_health.txt`.
`pg_capacity.txt` went to `v=2` when its checkpoint counters left one
`source=pg_checkpointer` block, with the pre-17 names on every version and
`views=` saying which views were read, for a block per view under the view's
own names, which a reader of `v=1` gets wrong.

The twelve periodic files then went up one more, `pg_capacity.txt` to `v=3` and
the other eleven to `v=2`, on every one of their blocks: a sample block's header
became two lines, its `sample=` became `sample_id=`, and `truncated=` moved from
among the collector's keys to the sample line's fixed ones, where it is now on
every sample block. A reader of the earlier version reads the capture line as a
block of its own and finds no `sample=`. `pg_metadata.txt`, `pg_catalog_map.txt`
and the three log tails with header lines did not change and are `v=1`.

`truncated=` in `pg_slow_queries.txt`, `pg_bloat.txt` and `pg_index_usage.txt`
was `false` on every block until those files began writing `true` where their
top lists leave out rows the total counts. The key kept its meaning, the source
had more rows than the block wrote, so `v=` did not change.

`pg_m3.txt` is `v=1` in its present layout, an opening line, blocks with two
header lines each, and a closing line. It replaced a layout of one block that
no release wrote, so the version did not change. `log_error_lines` came later
as a new `source=`, after `pg_metadata_server`, the other blocks unchanged, so
it did not change the version either.

`pg_capacity.txt` went to `v=4` when its connection block,
`source=pg_stat_activity_by_app`, left the file: the server counts connections
from `pg_sessions.txt`, which carries `backend_type` on every row. A reader of
`v=3` that expects the block finds none.

The tablespace block added to `pg_metadata.txt` on 2026-09-02 is not that case,
and the distinction is worth stating once: it is a **fifth block under a new
`source=`**, and the four before it did not move — same keys, same order, same
bytes. A reader that dispatches on `source=` and skips one it does not know is
not got wrong; a reader that counts four blocks is, and the server team is asked
to confirm the `pgMeta` receiver is the former. Had any existing block changed
shape, this paragraph would be about moving `v` instead.

## Editing

The files are LF-terminated with a single trailing newline; `.gitattributes`
pins that against eol rewriting. `log_line_prefix`'s value ends in a
significant trailing space — `TestGoldenKeepsTrailingWhitespace` guards it
against trimming editors.

To change a fixture, change the writer or the samples in `writer_test.go`,
`bloat_test.go`, `indexusage_test.go`, `tablespaces_test.go`, `xidage_test.go`, `nondefaultsettings_test.go`, `catalogmap_test.go`, `memory_test.go`, `checkpointlog_test.go`, `health_test.go`, `capacity_test.go`, `replication_test.go`,
`sessions_test.go`, `deadlocks_test.go`, `timeouts_test.go` and `loghistory_test.go`, and argue the
resulting diff — never hand-edit these files.

The `pg_deadlocks_*`, `pg_timeouts_*`, `pg_errors_*` and `pg_log_history` goldens are written by a real
`Window` over a real log file in a temporary directory, so what is checked in is
the bytes the agent wrote rather than a transcription. The log bytes those tests
feed it are themselves measured from a running server — which is the whole
mitigation for a requirements document that describes a log line PostgreSQL does
not write.
