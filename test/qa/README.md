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

3. **Every agent run records how to retype it,** in `agent/command.txt`: the command line, the directory, each environment value by the name of the `lib.sh` variable holding it (never a password itself), the exit code and the duration. `ycrash/command.txt` does the same for the fake server.
4. **A rerun never changes inputs.** A scenario clears its output folders when it starts and leaves `inputs/` alone.
5. **A rerun tests the same binaries.** `bin/` is built once, from the commit `bin/build.txt` names; `./run.sh --build` replaces it.
6. **Results can be found with grep:** each check is one `PASS` or `FAIL` line in the scenario's `checks.txt`, ending with `--- <scenario>: <n> passed, <m> failed` (or one `SKIP` line); `results.txt` has one line per scenario.

## Layout

```
test/qa/2026-12-07-pg-errors/
  README.md            the plan, then the results, then findings
  run.sh               ./run.sh (every scenario) | ./run.sh 002 005 | ./run.sh --build
  lib.sh               the shared helpers, copied from template/; not edited in a pass
  pass.sh              this pass's own helpers: provoking, checks of its files
  run-info.txt         written by run.sh: build commit, sha256 of bin/*, versions, OS, last run
  results.txt          written by run.sh: PASS, FAIL or SKIP per scenario
  bin/
    yc                 the agent tested
    yc-fake-server     the fake yCrash server, from the same commit
    build.txt          commit, branch, uncommitted changes, when built
    secrets.txt        strings the fake must never receive (the test passwords)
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
```

A scenario with several agent runs, such as before and after a restart, gives each its own folder: `agent/1-first/`, `agent/2-second/` (`agent_run --label`). With `-onlyCapture`, `agent/` holds the `yc-<timestamp>.zst` bundle and its unpacked copy in `agent/unpacked/` (`bundle_unpack`). A config the agent refuses leaves only `command.txt` and `agent.log`.

Scenarios are numbered `001`, `002`, … in the order they run, with a short slug: `003-log-not-on-this-machine`. A number is not reused within a pass; a scenario dropped from a pass is deleted with its folder, and the pass's README says so.

A scenario that needs a Go program keeps it under `inputs/testdata/`, so `go build ./...` and `go vet ./...` skip it.

## Starting a pass

```sh
test/qa/new-pass.sh pg-errors            # test/qa/<today>-pg-errors/, with an empty scenarios/
test/qa/new-pass.sh pg-errors --example  # with the template's example scenario to start from
```

Then:

1. Write the plan in the pass's `README.md`: what is checked, at which commit, the setup, and a table of scenarios with what the user does and what is expected.
2. Write each scenario as `scenarios/NNN-slug/run.sh` plus its `inputs/`, starting from `template/scenarios/001-example-unreachable-database/`. Its `run.sh` calls `scenario_begin`, the steps, the checks, then `scenario_end`, and says in its header what it needs (servers, tools, free ports).
3. Put helpers only this pass needs in its `pass.sh`. One any pass could use goes in `template/lib.sh`, committed, then into the pass by copying it.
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
| `scenario_begin "<what>"`, `scenario_end`, `scenario_skip "<why>"` | start (clear outputs, `chmod 600` the configs, build `bin/` if missing), finish (exit 0 only if every check passed), skip (exit 3) |
| `require_tools <tool>…`, `require_pg <port>` | skip where a tool or a database is missing |
| `fake_start [flags]`, `fake_stop` | the fake yCrash server on `$FAKE_PORT` (18099, or `QA_FAKE_PORT`), writing into `ycrash/`; flags script its replies (`yc-fake-server -h`) |
| `agent_run [--label L] [--env NAME VAR]… [--during F] [--for S] -- <yc args>` | the agent in `agent/`, `F` run beside it, stopped after `S` seconds where given; sets `AGENT_DIR`, `AGENT_EXIT` |
| `bundle_unpack`, `agent_file <name>`, `received_file <dt>`, `db_summary_line <file>` | the bundle unpacked; a file the agent wrote; a body the fake received; a database file's summary on the console |
| `check_contains`, `check_absent`, `check_matches`, `check_equals`, `check_exit` | one `PASS`/`FAIL` line each |
| `check_fake_clean`, `check_uploads_done` | the fake recorded no violation; every upload reported sent |
| `pg_super <port> <db> [psql args]` | `psql` as the matrix superuser |
| `pg_log_mark <port>`, `pg_log_copy` | the server log written during the scenario, into `database/server.log`, where the log is readable here |
| `throwaway_pg <name> <port> <image> [docker opts] [-- server opts]`, `throwaway_copy`, `throwaway_stop` | a PostgreSQL container for one scenario, removed when it ends |

Variables: `$YC`, `$FAKE_SERVER`, `$FAKE_URL`, `$FAKE_KEY`, `$PG14`…`$PG19` (the ports of `compose.pg.yaml`'s servers), `$PG_SUPER_PW`, `$PG_MONITOR_PW`, `$PG_RESTRICTED_PW`, `$SCENARIO_DIR`, `$INPUTS`.
