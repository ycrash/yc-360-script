#!/bin/bash
# 001-example-unreachable-database: a database capture whose database does not answer
# is still a capture: every file says connect_failed, each is uploaded, the run ends 0.
# Needs: nothing but bin/ (port 15499 must be free).
# shellcheck source=../../lib.sh
. "$(cd "$(dirname "$0")/../.." && pwd)/lib.sh"

scenario_begin "a postgres: block naming a port nothing listens on"

fake_start
agent_run --env YC_PG_PASSWORD PG_MONITOR_PW -- \
    -c ../inputs/pg.yaml -k "$FAKE_KEY" -s "$FAKE_URL" -d=false
fake_stop

check_exit "the agent exits 0" 0
check_contains "pg_metadata.txt records the refused connection" "status=connect_failed" "$(agent_file pg_metadata.txt)"
check_contains "and the console says so" "postgres connect failed" "$AGENT_DIR/agent.log"
check_contains "pg_metadata.txt is uploaded" "status=connect_failed" "$(received_file pgMeta)"
check_fake_clean

scenario_end
