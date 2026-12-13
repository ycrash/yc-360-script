#!/bin/bash
# 001-example-unreachable-database: a database capture whose database does not answer
# is still a capture: every file says connect_failed, each is uploaded, the run ends 0.
# Needs: nothing but bin/ (port 15499 must be free).
#
# A scenario defines what it needs of setup, steps, teardown and checks, and ends with
# scenario "<what>", which runs them in that order (lib.sh's scenario). This one starts
# nothing, so it has no teardown; one that starts a server or an application stops it
# there and copies its logs into the scenario's folders first.
# shellcheck source=../../lib.sh
. "$(cd "$(dirname "$0")/../.." && pwd)/lib.sh"

setup() {
    require_port_free 15499
}

steps() {
    fake_start
    agent_run --env YC_PG_PASSWORD PG_MONITOR_PW -- \
        -c ../inputs/pg.yaml -k "$FAKE_KEY" -s "$FAKE_URL" -d=false
    fake_stop
}

checks() {
    check_exit "the agent exits 0" 0
    check_contains "pg_metadata.txt records the refused connection" "status=connect_failed" "$(agent_file pg_metadata.txt)"
    check_contains "and the console says so" "the connection failed (see the error above)" "$AGENT_DIR/agent.log"
    check_contains "pg_metadata.txt is uploaded" "status=connect_failed" "$(received_file pgMeta)"
    check_fake_clean
}

scenario "a db: target naming a port nothing listens on"
