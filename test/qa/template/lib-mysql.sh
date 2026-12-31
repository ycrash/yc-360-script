# lib-mysql.sh: helpers for a pass whose scenarios capture MySQL. Sourced by lib.sh;
# change it in test/qa/template/ and copy it forward, as lib.sh.
#
# A scenario starts its own server in its setup (my_start) and lib.sh removes it when
# the scenario ends, as with lib-postgres.sh.

# Test-only passwords, the same as compose.mysql.yaml's servers use; the scenarios read
# the last two.
# shellcheck disable=SC2034
MY_ROOT_PW=yc-root-pw
MY_MONITOR_PW=yc-monitor-pw
MY_RESTRICTED_PW=yc-restricted-pw
QA_SECRET_VARS+=(MY_ROOT_PW MY_MONITOR_PW MY_RESTRICTED_PW)

# my_root <container> [mysql arguments...]: the mysql client as root, inside the
# server's container, so this machine needs no client of its own.
my_root() {
    local container=$1
    shift
    docker exec -i -e "MYSQL_PWD=$MY_ROOT_PW" "$container" mysql -h 127.0.0.1 -u root "$@"
}

# my_start <name> <port> <image> [docker run options...] [-- server options...]
#
# A MySQL container for this scenario, on 127.0.0.1:<port>, set up as the capture
# matrix's servers are, by the repository's my_matrix_init.sql: the roles yc_monitor
# (PROCESS, REPLICATION CLIENT, SELECT on performance_schema) and yc_restricted (USAGE
# only), and the matrix's tables. Its docker run line, image and version go to
# database/<name>.txt. Server options come after the defaults, so they override them.
my_start() {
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

    require_tools docker

    container_start database "$name" "$image" -p "127.0.0.1:$port:3306" -e "MYSQL_ROOT_PASSWORD=$MY_ROOT_PW" \
        -v "$REPO/internal/capture/mysql/testdata/my_matrix_init.sql:/docker-entrypoint-initdb.d/10-yc-matrix.sql:ro" \
        ${opts[@]+"${opts[@]}"} -- --innodb-print-all-deadlocks=ON "$@"

    # Over TCP: the image's first-start server has networking off, so a TCP answer means
    # the init script has run.
    local waited=0
    until my_root "$name" -e "SELECT 1 FROM mysql.user WHERE user = 'yc_monitor'" 2>/dev/null | grep -q 1; do
        waited=$((waited + 1))
        if [ "$waited" -gt 120 ]; then
            scenario_skip "$name did not answer on port $port within 120s"
        fi
        sleep 1
    done

    say "server_version: $(my_root "$name" -N -e 'SELECT VERSION()' 2>/dev/null)" >> "$SCENARIO_DIR/database/$name.txt"
}
