# lib-postgres.sh: helpers for a pass whose scenarios capture PostgreSQL. Sourced by
# lib.sh; change it in test/qa/template/ and copy it forward, as lib.sh.
#
# A scenario starts its own server in its setup (pg_start) and lib.sh removes it when
# the scenario ends, so a pass needs no server running before it and leaves none behind.

# Test-only passwords, the same as compose.pg.yaml's servers use.
PG_SUPER_PW=yc-superuser-pw
PG_MONITOR_PW=yc-monitor-pw
PG_RESTRICTED_PW=yc-restricted-pw
PG_REPLICATOR_PW=yc-replicator-pw
QA_SECRET_VARS+=(PG_SUPER_PW PG_MONITOR_PW PG_RESTRICTED_PW PG_REPLICATOR_PW)

pg_super() { # <port> <database> [psql arguments...]
    local port=$1 db=$2
    shift 2
    PGPASSWORD=$PG_SUPER_PW psql -h 127.0.0.1 -p "$port" -U postgres -d "$db" -q -X "$@"
}

# require_pg <port>: skips unless a PostgreSQL the tester started answers there as the
# superuser with PG_SUPER_PW.
require_pg() {
    pg_super "$1" postgres -c 'SELECT 1' >/dev/null 2>&1 || scenario_skip "no PostgreSQL answers on port $1"
}

# pg_start [--log-here] [--matrix-fixture] <name> <port> <image> [docker run options...] [-- server options...]
#
# A PostgreSQL container for this scenario, on 127.0.0.1:<port>, set up as the capture
# matrix's servers are: pg_stat_statements loaded, and the roles yc_monitor (a member of
# pg_monitor) and yc_restricted (LOGIN only). Its docker run line, image and version go
# to database/<name>.txt. Server options come after the defaults, so they override them.
#
# --log-here: the server's log in /tmp/<name>-log, at the same path here and in the
# container and readable here, as on the database host, where an agent on this machine
# reads it. Sets PG_LOG_DIR; the directory is removed when the scenario ends.
# --matrix-fixture: the matrix's init script instead (the repository's
# pg_matrix_init.sql): the same roles, and the tables, schema and second database its
# tests read, such as yc_bloat_orders, yc_bulk and yc_second.
pg_start() {
    local log_here='' fixture=''
    while [ $# -gt 0 ]; do
        case $1 in
            --log-here) log_here=yes; shift ;;
            --matrix-fixture) fixture=yes; shift ;;
            *) break ;;
        esac
    done
    local name=$1 port=$2 image=$3
    shift 3

    local opts=()
    while [ $# -gt 0 ] && [ "$1" != -- ]; do
        opts+=("$1")
        shift
    done
    if [ "${1-}" = -- ]; then
        shift
    fi

    require_tools psql docker

    local server=(-c shared_preload_libraries=pg_stat_statements)
    PG_LOG_DIR=
    if [ -n "$log_here" ]; then
        PG_LOG_DIR=/tmp/$name-log
        rm -rf "$PG_LOG_DIR"
        mkdir -p "$PG_LOG_DIR"
        chmod 777 "$PG_LOG_DIR"
        cleanup_path "$PG_LOG_DIR"
        opts+=(-v "$PG_LOG_DIR:$PG_LOG_DIR")
        server+=(-c logging_collector=on -c log_directory="$PG_LOG_DIR" -c log_file_mode=0644)
    fi
    if [ -n "$fixture" ]; then
        opts+=(-v "$REPO/internal/capture/postgres/testdata/pg_matrix_init.sql:/docker-entrypoint-initdb.d/10-yc-matrix.sql:ro")
    fi

    container_start database "$name" "$image" -p "127.0.0.1:$port:5432" -e "POSTGRES_PASSWORD=$PG_SUPER_PW" \
        ${opts[@]+"${opts[@]}"} -- "${server[@]}" "$@"

    pg_wait "$name" "$port"

    if [ -z "$fixture" ]; then
        pg_super "$port" postgres -v ON_ERROR_STOP=1 \
            -c "CREATE EXTENSION IF NOT EXISTS pg_stat_statements" \
            -c "CREATE ROLE yc_monitor LOGIN PASSWORD '$PG_MONITOR_PW' IN ROLE pg_monitor" \
            -c "CREATE ROLE yc_restricted LOGIN PASSWORD '$PG_RESTRICTED_PW'" >/dev/null ||
            scenario_skip "could not create the roles on $name"
    fi

    say "server_version: $(pg_super "$port" postgres -At -c 'SHOW server_version')" >> "$SCENARIO_DIR/database/$name.txt"
}

# pg_wait <name> <port>: until the server answers the superuser over TCP, which it does
# only once the image's first-start setup has finished; skips after 90s.
pg_wait() {
    local waited=0
    until pg_super "$2" postgres -c 'SELECT 1' >/dev/null 2>&1; do
        waited=$((waited + 1))
        if [ "$waited" -gt 90 ]; then
            scenario_skip "$1 did not answer on port $2 within 90s"
        fi
        sleep 1
    done
}

# pg_start_standby <name> <port> <primary name> <primary port> <image> [-- server options...]
#
# A streaming standby of a pg_start server, on 127.0.0.1:<port>: the role yc_replicator
# (PG_REPLICATOR_PW) and its pg_hba line on the primary, then a base backup under a
# replication slot named after the standby (its name with _ for -, then _slot), the
# standby's application_name its name. It reaches the primary at the primary
# container's own address, on any machine.
pg_start_standby() {
    local name=$1 port=$2 primary=$3 primary_port=$4 image=$5
    shift 5
    if [ "${1-}" = -- ]; then
        shift
    fi

    pg_super "$primary_port" postgres -v ON_ERROR_STOP=1 \
        -c "CREATE ROLE yc_replicator WITH REPLICATION LOGIN PASSWORD '$PG_REPLICATOR_PW'" >/dev/null ||
        scenario_skip "could not create yc_replicator on $primary"
    docker exec "$primary" sh -c \
        'printf "host replication yc_replicator all scram-sha-256\n" >> "$PGDATA/pg_hba.conf"' ||
        scenario_skip "could not add the replication line to $primary's pg_hba.conf"
    pg_super "$primary_port" postgres -c 'SELECT pg_reload_conf()' >/dev/null

    local address
    address=$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}} {{end}}' "$primary" | awk '{print $1}')
    local slot=${name//-/_}_slot
    local conninfo="host=$address port=5432 user=yc_replicator password=$PG_REPLICATOR_PW application_name=$name"
    local server
    server=$(printf ' %q' -c shared_preload_libraries=pg_stat_statements "$@")

    container_start database "$name" "$image" -p "127.0.0.1:$port:5432" -e "POSTGRES_PASSWORD=$PG_SUPER_PW" \
        --entrypoint bash -- -c "if [ ! -s \"\$PGDATA/PG_VERSION\" ]; then
            mkdir -p \"\$PGDATA\" && chown postgres \"\$PGDATA\" && chmod 700 \"\$PGDATA\" &&
            gosu postgres pg_basebackup -d '$conninfo' -D \"\$PGDATA\" -R -X stream -C -S $slot || exit 1
        fi
        exec docker-entrypoint.sh postgres$server"

    pg_wait "$name" "$port"
    say "server_version: $(pg_super "$port" postgres -At -c 'SHOW server_version')" >> "$SCENARIO_DIR/database/$name.txt"
    say "primary: $primary, slot $slot" >> "$SCENARIO_DIR/database/$name.txt"
}

# pg_log_mark <port>: remembers where the server's current log file ends, where that
# file is readable here (pg_start --log-here).
pg_log_mark() {
    PG_LOG_PORT=$1
    PG_LOG_OFFSET=0
    PG_LOG_FILE=$(pg_super "$1" postgres -At -c 'SELECT pg_current_logfile()' 2>/dev/null)
    if [ -n "$PG_LOG_FILE" ] && [ -r "$PG_LOG_FILE" ]; then
        PG_LOG_OFFSET=$(wc -c < "$PG_LOG_FILE" | tr -d ' ')
    else
        PG_LOG_FILE=
    fi
}

# pg_log_copy: what the server logged since pg_log_mark, into database/server.log; after
# a rotation, the new file's whole text into database/server-after-rotation.log (files
# rotated through in between are not copied). Nothing where pg_log_mark found no file.
pg_log_copy() {
    if [ -z "${PG_LOG_FILE-}" ]; then
        return 0
    fi

    local dir=$SCENARIO_DIR/database
    mkdir -p "$dir"
    tail -c +$((PG_LOG_OFFSET + 1)) "$PG_LOG_FILE" > "$dir/server.log"

    local now
    now=$(pg_super "$PG_LOG_PORT" postgres -At -c 'SELECT pg_current_logfile()' 2>/dev/null)
    {
        say "log file at the start: $PG_LOG_FILE, from byte $PG_LOG_OFFSET"
        say "log file at the end:   $now"
    } > "$dir/server-log-files.txt"
    if [ -n "$now" ] && [ "$now" != "$PG_LOG_FILE" ] && [ -r "$now" ]; then
        cp "$now" "$dir/server-after-rotation.log"
    fi
}
