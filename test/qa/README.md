# End-user QA passes

A QA pass runs the agent the way a user does, the `yc` binary against the fake yCrash server (`cmd/yc-fake-server`) and real databases or applications, and keeps everything each run wrote, so a person can inspect the artifacts and logs and rerun any step by hand. Every pass is laid out the same way.

A pass is for what needs a person to look, Docker, `psql` or a real installation. A check that should run on every change, with nothing outside the repository, belongs in a Go test instead.

Only this README, `new-pass.sh` and `template/` are committed. `.gitignore` keeps the passes themselves out of git: they hold test passwords, keys, binaries and whole captures.

## Rules

1. **One folder per pass,** `test/qa/<date>-<slug>/`, e.g. `test/qa/2026-12-07-pg-errors/`. It holds everything: the binaries tested, the scripts, the plan and results, and every artifact.
2. **A scenario is its inputs plus one output folder per party,** each present only where the scenario has it:

   | Folder | The party | What it holds |
   |---|---|---|
   | `inputs/` | | what the scenario starts from: configs (`0600`), SQL, the fake server's reply flags, certificates, a test application |
   | `agent/` | the agent | its working directory: `command.txt`, `agent.log`, the capture directory or bundle |
   | `ycrash/` | the yCrash server | the fake's `command.txt`, `fake-server.log`, `received/`; against a real server, notes on which one and what it showed |
   | `database/` | a database | what the scenario did to it (`provoke.log`), its log over the scenario, a throwaway server's `docker run` line |
   | `app/` | a captured application | its output and pid |
   | `client/` | a client of the agent's API mode | the requests sent and the replies |

3. **A scenario sets up, runs, tears down, then checks.** Its `run.sh` defines the functions it needs of `setup` (start what it needs: a server, an application), `steps` (what the user does), `teardown` (copy what the parties left into its folders, stop what setup started) and `checks`, and ends with `scenario "<what>"`, which runs them in that order. Teardown runs exactly once, also after a skip, a failed step or Ctrl-C, and anything still running after it is stopped; so a scenario leaves nothing behind, and its checks read only its folders. What every scenario of a pass shares and is slow to make goes in the pass's `pass_setup` and `pass_teardown` (`pass.sh`), run once around the scenarios.
4. **A scenario starts what it needs.** It depends on no server or application left running before it: it starts its own, in a container (`container_start`, or a `lib-<kind>.sh` helper such as `pg_start`) or a process, and says in its header what it needs from the machine (Docker, a tool, a free port).
5. **Every agent run records how to retype it,** in `agent/command.txt`: the command line, the directory, each environment value by the name of the variable holding it (never a password itself), the exit code and the duration. `ycrash/command.txt` does the same for the fake server, and each container's `<party>/<name>.txt` its `docker run` line.
6. **A rerun never changes inputs.** A scenario clears its output folders when it starts and leaves `inputs/` alone.
7. **A rerun tests the same binaries.** `bin/` is built once, from the commit `bin/build.txt` names; `./run.sh --build` replaces it.
8. **Results can be found with grep:** each check is one `PASS` or `FAIL` line in the scenario's `checks.txt`, ending with `--- <scenario>: <n> passed, <m> failed` (or one `SKIP` line); `results.txt` has one line per scenario, with when it ran and the commit of the `bin/` it ran. `run.sh` exits 0 only when every scenario passed on the `bin/` there now, 1 when one failed, and 3 when the pass is not complete: a scenario skipped, or ran on another build.

## Layout

```
test/qa/2026-12-07-pg-errors/
  README.md            the plan, then the results, then findings
  run.sh               ./run.sh (every scenario) | ./run.sh 002 005 | ./run.sh --build
  lib.sh               the shared helpers, copied from template/; not edited in a pass
  lib-postgres.sh      the helpers for one kind of party (here PostgreSQL), copied the same way
  pass.sh              this pass's own helpers: provoking, checks of its files
  run-info.txt         written by run.sh: build commit, sha256 of bin/*, versions, OS, last run
  results.txt          written by run.sh: PASS, FAIL or SKIP per scenario
  bin/
    yc                 the agent tested
    yc-fake-server     the fake yCrash server, from the same commit
    linux/yc           the agent built for Linux, where pass.sh sets QA_LINUX_YC=yes
    build.txt          commit, branch, uncommitted changes, when built
    secrets.txt        strings the fake must never receive (the test passwords), written by fake_start
  scenarios/
    001-quiet/
      run.sh           this scenario alone; reads as the recipe to follow by hand
      inputs/pg.yaml
      checks.txt
      agent/
        command.txt
        agent.log
        yc-2026-12-07T08-39-37/       kept with -d=false
      ycrash/
        command.txt
        fake-server.log
        received/requests.jsonl       every request, one JSON line each
        received/yc-2026-12-07T08-39-37/<dt>.txt
      database/
        provoke.log
        server.log                    what the server logged during the scenario
        server-log-files.txt          which log file, from which byte
        yc-qa-001-pg17.txt            the server's docker run line, image and version
```

A scenario with several agent runs, such as before and after a restart, gives each its own folder: `agent/1-first/`, `agent/2-second/` (`agent_run --label`). An agent run inside a container, as on the database's own machine (`agent_run --container`), is copied back into its folder when it ends; its `command.txt` is the `docker exec` line. With `-onlyCapture`, `agent/` holds the `yc-<timestamp>.zst` bundle and its unpacked copy in `agent/unpacked/` (`bundle_unpack`). A config the agent refuses leaves only `command.txt` and `agent.log`.

Scenarios are numbered `001`, `002`, … in the order they run, with a short slug: `003-log-not-on-this-machine`. A number is not reused within a pass; a scenario dropped from a pass is deleted with its folder, and the pass's README says so.

A scenario that needs a Go program keeps it under `inputs/testdata/`, so `go build ./...` and `go vet ./...` skip it.

## Starting a pass

```sh
test/qa/new-pass.sh pg-errors            # test/qa/<today>-pg-errors/, with an empty scenarios/
test/qa/new-pass.sh pg-errors --example  # with the template's example scenario to start from
```

Then:

1. Write the plan in the pass's `README.md`: what is checked, at which commit, the setup, and a table of scenarios with what the user does and what is expected.
2. Write each scenario as `scenarios/NNN-slug/run.sh` plus its `inputs/`, starting from `template/scenarios/001-example-unreachable-database/`. Its `run.sh` defines `setup`, `steps`, `teardown` and `checks` as it needs them, ends with `scenario "<what>"`, and says in its header what it needs from the machine (Docker, tools, free ports).
3. Put helpers only this pass needs in its `pass.sh`, with `pass_setup` and `pass_teardown` where its scenarios share something slow to make, and `QA_LINUX_YC=yes` where a scenario runs the agent inside a container. One any pass could use goes in `template/lib.sh`, or in a `template/lib-<kind>.sh` when it is about one kind of party (a database engine, an application runtime), committed, then into the pass by copying it. `lib.sh` sources each `lib-<kind>.sh` it names.
4. `./run.sh`, then fill **Results** and **Findings** in the pass's README from `results.txt`, each `checks.txt` and the artifacts.

## Rerunning by hand

A scenario's `run.sh` runs it alone. To retype one step instead, in bash (the scripts are bash, for macOS's `/bin/bash` 3.2):

```sh
source test/qa/2026-12-07-pg-errors/lib.sh                                  # the binaries' paths and the test passwords
cat test/qa/2026-12-07-pg-errors/scenarios/002-errors/ycrash/command.txt    # start the fake server with this line
cd  test/qa/2026-12-07-pg-errors/scenarios/002-errors/agent && cat command.txt   # then run the agent's line
```

## What lib.sh gives a scenario

| Helper | What it does |
|---|---|
| `scenario "<what>"` | runs the scenario's `setup`, `steps`, `teardown` and `checks`, each it defines, in that order; teardown once whatever happens; exits 0 when every check passed, 1 when one failed, 3 on a skip |
| `scenario_skip "<why>"`, `require_tools <tool>…`, `require_port_free <port>` | skip (tear down, exit 3) where a prerequisite is missing |
| `fake_start [--containers] [flags]`, `fake_stop` | the fake yCrash server on `$FAKE_PORT` (18099, or `QA_FAKE_PORT`), writing into `ycrash/`; flags script its replies (`yc-fake-server -h`; a database capture's requests carry `target_id=`, so give it `-target-id <id>`); with `--containers` an agent in a container reaches it too, at `$FAKE_CONTAINER_URL` |
| `agent_run [--label L] [--env NAME VAR]… [--during F] [--for S] [--container C [--user U]] -- <yc args>` | the agent in `agent/`, `F` run beside it, stopped after `S` seconds where given; with `--container`, `bin/linux/yc` inside that container as `U`, with `inputs/` and the agent folder at the same places under `/tmp/qa` there; sets `AGENT_DIR`, `AGENT_EXIT` |
| `bundle_unpack`, `agent_file <name>`, `received_file <dt>`, `db_summary_line <file>` | the bundle unpacked; a file the agent wrote; a body the fake received; a database file's summary on the console |
| `check_contains`, `check_absent`, `check_matches`, `check_equals`, `check_exit` | one `PASS`/`FAIL` line each |
| `check_fake_clean`, `check_uploads_done` | the fake recorded no violation; every upload reported sent |
| `container_start <party> <name> <image> [docker opts] [-- command]`, `container_copy <name> <path> <destination>`, `container_stop <name>` | a Docker container for the scenario (a database, an application), its `docker run` line in `<party>/<name>.txt`, removed with its anonymous volumes when the scenario ends (on Linux it reaches this machine as `host.docker.internal`); a file copied out of it |
| `cleanup_path <path>` | a file or directory removed when the scenario ends |

A scenario keeps the machine awake while it runs (`caffeinate`, where there is one), so a Mac on battery does not stall a capture.

Variables: `$YC`, `$YC_LINUX`, `$FAKE_SERVER`, `$FAKE_URL`, `$FAKE_CONTAINER_URL`, `$FAKE_KEY`, `$SCENARIO_DIR`, `$INPUTS`, `$QA_SECRET_VARS` (the names of the variables holding test passwords; a `lib-<kind>.sh` or `pass.sh` adds its own, and the fake fails a run where one of their values reaches it).

### lib-postgres.sh

| Helper | What it does |
|---|---|
| `pg_start [--log-here] [--matrix-fixture] <name> <port> <image> [docker opts] [-- server opts]` | a PostgreSQL container on `127.0.0.1:<port>`, set up as the capture matrix's servers: `pg_stat_statements` loaded, the roles `yc_monitor` (in `pg_monitor`) and `yc_restricted` (LOGIN only); with `--log-here` its log is in `$PG_LOG_DIR` (`/tmp/<name>-log`), at the same path here and in the container, as on the database host; with `--matrix-fixture` the matrix's own init script, with its tables (`yc_bloat_orders`, `yc_bulk`, the database `yc_second`) |
| `pg_start_standby <name> <port> <primary> <primary port> <image> [-- server opts]` | a streaming standby of a `pg_start` server: the role `yc_replicator` on the primary, a base backup under the slot `<name>_slot` (`-` as `_`), `application_name` the standby's name |
| `pg_super <port> <db> [psql args]` | `psql` as the superuser |
| `pg_log_mark <port>`, `pg_log_copy` | the server log written since the mark, into `database/server.log`, where the log is readable here |
| `require_pg <port>` | skip unless a server the tester started answers there |

Variables: `$PG_SUPER_PW`, `$PG_MONITOR_PW`, `$PG_RESTRICTED_PW`, `$PG_REPLICATOR_PW`.

### lib-mysql.sh

| Helper | What it does |
|---|---|
| `my_start <name> <port> <image> [docker opts] [-- server opts]` | a MySQL container on `127.0.0.1:<port>`, set up by the matrix's `my_matrix_init.sql`: the roles `yc_monitor` and `yc_restricted` and the matrix's tables |
| `my_root <container> [mysql args]` | the `mysql` client as root, run inside the server's container |

Variables: `$MY_ROOT_PW`, `$MY_MONITOR_PW`, `$MY_RESTRICTED_PW`.
