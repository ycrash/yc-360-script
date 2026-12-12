# lib.sh: the helpers every QA pass shares. See test/qa/README.md.
#
# Sourced by the pass's run.sh and by each scenario's run.sh. Each pass keeps its own
# copy, so an old pass reruns as it was; change test/qa/template/lib.sh and copy it
# forward, never one pass's copy alone. Helpers for one kind of party, such as a
# database, are in lib-<kind>.sh next to this file; a pass's own helpers are in its
# pass.sh. Both are sourced at the end of this file.
#
# Bash, written for /bin/bash 3.2 (macOS): no associative arrays, no set -u.

# ------------------------------------------------------------- where things are ---

QA_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
REPO=${QA_REPO:-$(git -C "$QA_ROOT" rev-parse --show-toplevel)}
BIN=$QA_ROOT/bin
YC=$BIN/yc
FAKE_SERVER=$BIN/yc-fake-server
SECRETS=$BIN/secrets.txt

# The agent built for Linux, to run inside a container (agent_run --container). Built
# with the rest of bin/ where the pass sets QA_LINUX_YC=yes in its pass.sh.
YC_LINUX=$BIN/linux/yc

# The fake yCrash server. The key has the shape of a real one with the placeholder uuid.
# FAKE_URL is for the scenarios that source this file.
FAKE_PORT=${QA_FAKE_PORT:-18099}
# shellcheck disable=SC2034
FAKE_URL=http://127.0.0.1:$FAKE_PORT
FAKE_KEY=qa-user@00000000-0000-0000-0000-000000000000
# The fake as an agent inside a container reaches it (fake_start --containers).
# shellcheck disable=SC2034
FAKE_CONTAINER_URL=http://host.docker.internal:$FAKE_PORT

# The names of the variables that hold test passwords. The fake server fails a run in
# which any of their values reaches it, and every line these helpers record shows the
# variable's name in place of its value. A lib-<kind>.sh or pass.sh adds its own.
QA_SECRET_VARS=()

# ---------------------------------------------------------------------- output ---

say() { printf '%s\n' "$*"; }

# first_match <glob results>: the first path that exists; fails where none does.
first_match() {
    local path
    for path in "$@"; do
        if [ -e "$path" ]; then
            say "$path"
            return 0
        fi
    done
    return 1
}

# hide_secrets <text>: the text with each test password replaced by its variable's name.
hide_secrets() {
    local text=$1 var value
    for var in ${QA_SECRET_VARS[@]+"${QA_SECRET_VARS[@]}"}; do
        value=${!var}
        if [ -n "$value" ]; then
            text=${text//"$value"/\$$var}
        fi
    done
    say "$text"
}

is_function() { declare -F "$1" >/dev/null; }

pass() {
    say "PASS $1" | tee -a "$CHECKS"
    CHECKS_PASSED=$((CHECKS_PASSED + 1))
}

# fail <label> [detail]
fail() {
    say "FAIL $1" | tee -a "$CHECKS"
    if [ -n "${2-}" ]; then
        say "     $2" | tee -a "$CHECKS"
    fi
    CHECKS_FAILED=$((CHECKS_FAILED + 1))
}

# ---------------------------------------------------------------------- checks ---

check_contains() { # <label> <fixed string> <file>
    if grep -qF -- "$2" "$3" 2>/dev/null; then pass "$1"; else fail "$1" "no \"$2\" in ${3:-(no file)}"; fi
}

check_absent() { # <label> <fixed string> <file>
    if grep -qF -- "$2" "$3" 2>/dev/null; then
        fail "$1" "found: $(grep -m1 -F -- "$2" "$3" | cut -c1-160)"
    else
        pass "$1"
    fi
}

check_matches() { # <label> <extended regex> <file>
    if grep -qE -- "$2" "$3" 2>/dev/null; then pass "$1"; else fail "$1" "nothing matches /$2/ in ${3:-(no file)}"; fi
}

check_equals() { # <label> <expected> <actual>
    if [ "$2" = "$3" ]; then pass "$1"; else fail "$1" "expected [$2], got [$3]"; fi
}

check_exit() { # <label> <expected exit code>: of the last agent_run
    check_equals "$1" "$2" "$AGENT_EXIT"
}

# check_fake_clean: the fake recorded no violation (wrong key, method, parameters, a
# secret in a body).
check_fake_clean() {
    local log=$SCENARIO_DIR/ycrash/fake-server.log
    if grep -q ' msg=violation ' "$log"; then
        fail "the fake server recorded no violation" "$(grep -m1 ' msg=violation ' "$log" | cut -c1-200)"
    else
        pass "the fake server recorded no violation ($(grep -c ' msg=request ' "$log") requests)"
    fi
}

# check_uploads_done: the agent reported every upload sent.
check_uploads_done() {
    local log=$AGENT_DIR/agent.log
    local sent not_sent
    sent=$(grep -c 'Is transmission completed: true' "$log")
    not_sent=$(grep -c 'Is transmission completed: false' "$log")
    if [ "$sent" -gt 0 ] && [ "$not_sent" -eq 0 ]; then
        pass "the agent reports every upload sent ($sent times \"Is transmission completed: true\")"
    else
        fail "the agent reports every upload sent" "$sent true, $not_sent false: $(grep -m1 'Is transmission completed: false' "$log")"
    fi
}

# --------------------------------------------------------------------- scenario ---

# scenario <one-line description>: the last line of a scenario's run.sh. Runs the
# functions the scenario defines, in this order:
#
#   setup      starts what the scenario needs: a server, an application, a file; calls
#              scenario_skip where a prerequisite is missing
#   steps      what the user does: the fake server, the agent, the load beside it
#   teardown   collects what the parties left (logs, dumps) into the scenario's folders
#              and stops what setup started; runs once, also after a skip or Ctrl-C, and
#              must cope with a setup that stopped part way
#   checks     reads only the scenario's folders: one PASS or FAIL line each
#
# Each is optional. Whatever teardown leaves, lib.sh stops after it: the agent, the fake
# server, every container_start container and every cleanup_path path. Exits 0 when
# every check passed, 1 when one failed, 3 on a skip.
scenario() {
    scenario_begin "$1"
    if is_function setup; then setup; fi
    if is_function steps; then steps; fi
    scenario_teardown
    if is_function checks; then checks; fi
    scenario_end
}

# scenario_begin: clears the scenario's outputs, never its inputs; runs pass_setup when
# the scenario runs alone.
scenario_begin() {
    SCENARIO_DIR=$(cd "$(dirname "$0")" && pwd)
    SCENARIO=$(basename "$SCENARIO_DIR")
    INPUTS=$SCENARIO_DIR/inputs
    CHECKS=$SCENARIO_DIR/checks.txt
    CHECKS_PASSED=0
    CHECKS_FAILED=0
    AGENT_DIR=
    AGENT_EXIT=
    AGENT_PID=
    AGENT_CONTAINER=
    FAKE_PID=
    QA_CONTAINERS=
    QA_CLEANUP_PATHS=
    TEARDOWN_STARTED=
    PASS_TEARDOWN_DUE=

    rm -rf "$SCENARIO_DIR/agent" "$SCENARIO_DIR/ycrash" "$SCENARIO_DIR/database" \
        "$SCENARIO_DIR/app" "$SCENARIO_DIR/client"

    # The agent refuses a config its group or others can read; a copy can lose the mode.
    if [ -d "$INPUTS" ]; then
        find "$INPUTS" \( -name '*.yaml' -o -name '*.yml' \) -exec chmod 600 {} +
    fi

    trap scenario_teardown EXIT
    trap 'exit 130' INT TERM

    # A Mac that sleeps stalls a capture's clock; keep it awake while the scenario runs.
    if command -v caffeinate >/dev/null 2>&1; then
        caffeinate -i -w $$ >/dev/null 2>&1 &
    fi

    say ""
    say "=== $SCENARIO: $1"

    require_bins
    say "ran: $(date '+%Y-%m-%d %H:%M:%S %Z'), bin/ built at $(bin_commit) on $(bin_built)" > "$CHECKS"

    # run.sh runs the pass's own setup and teardown once around all its scenarios.
    if [ -z "${QA_PASS_HOOKS_RUN-}" ]; then
        if is_function pass_teardown; then
            PASS_TEARDOWN_DUE=yes
        fi
        if is_function pass_setup; then
            pass_setup || scenario_skip "the pass's setup failed"
        fi
    fi
}

# scenario_teardown: the scenario's teardown once, then whatever is still running. A skip
# or an exit inside teardown still stops the rest.
scenario_teardown() {
    if [ -z "$TEARDOWN_STARTED" ]; then
        TEARDOWN_STARTED=yes

        if [ -n "$AGENT_PID" ]; then
            if [ -n "$AGENT_CONTAINER" ]; then
                agent_container_signal TERM
            fi
            kill -TERM "$AGENT_PID" 2>/dev/null
            wait "$AGENT_PID" 2>/dev/null
            AGENT_PID=
        fi
        fake_stop

        if is_function teardown; then
            teardown
        fi
    fi

    local name path
    for name in $QA_CONTAINERS; do
        container_stop "$name"
    done
    for path in $QA_CLEANUP_PATHS; do
        rm -rf "$path"
    done
    QA_CLEANUP_PATHS=

    if [ -n "$PASS_TEARDOWN_DUE" ]; then
        PASS_TEARDOWN_DUE=
        pass_teardown
    fi
}

# scenario_end: the closing count; exits 0 when every check passed, 1 otherwise.
scenario_end() {
    scenario_teardown
    trap - EXIT
    say "--- $SCENARIO: $CHECKS_PASSED passed, $CHECKS_FAILED failed" | tee -a "$CHECKS"
    [ "$CHECKS_FAILED" -eq 0 ] && exit 0
    exit 1
}

# scenario_skip <reason>: a prerequisite is missing; tears down and exits 3.
scenario_skip() {
    say "SKIP $1" | tee -a "$CHECKS"
    scenario_teardown
    trap - EXIT
    exit 3
}

require_tools() { # <tool>...
    local tool
    for tool in "$@"; do
        command -v "$tool" >/dev/null 2>&1 || scenario_skip "needs $tool"
    done
}

port_in_use() { (exec 3<>"/dev/tcp/127.0.0.1/$1") 2>/dev/null; }

require_port_free() { # <port>
    if port_in_use "$1"; then
        scenario_skip "something already listens on 127.0.0.1:$1"
    fi
}

# cleanup_path <path>: removed when the scenario ends, after its teardown.
cleanup_path() {
    QA_CLEANUP_PATHS="$QA_CLEANUP_PATHS $1"
}

# ------------------------------------------------------------------------ build ---

# build_bins: builds bin/yc and bin/yc-fake-server from the repository as it is, and
# records the commit in bin/build.txt. Only run.sh --build and a missing bin/ call it,
# so a rerun tests the binaries the pass was run with.
build_bins() {
    mkdir -p "$BIN"
    say "building bin/ from $REPO at $(git -C "$REPO" rev-parse --short HEAD)"

    (cd "$REPO" && go build -o "$YC" ./cmd/yc && go build -o "$FAKE_SERVER" ./cmd/yc-fake-server) || {
        say "build failed"
        exit 2
    }
    if [ "${QA_LINUX_YC-}" = yes ]; then
        build_linux_yc || {
            say "the Linux build failed"
            exit 2
        }
    fi

    {
        say "commit: $(git -C "$REPO" rev-parse HEAD)"
        say "branch: $(git -C "$REPO" branch --show-current)"
        say "uncommitted changes to tracked files: $(git -C "$REPO" status --porcelain --untracked-files=no | wc -l | tr -d ' ')"
        say "built: $(date '+%Y-%m-%d %H:%M:%S %Z')"
    } > "$BIN/build.txt"
}

# build_linux_yc: bin/linux/yc, cmd/yc built for Linux on this machine's architecture
# in the Go Alpine image, which has the static ncurses cmd/yc links.
build_linux_yc() {
    local go_version
    go_version=$(sed -n 's/^go //p' "$REPO/go.mod")
    mkdir -p "$BIN/linux"
    say "building bin/linux/yc in golang:$go_version-alpine"
    docker run --rm -v "$REPO:/src:ro" -v "$(go env GOMODCACHE):/go/pkg/mod" \
        -v yc-qa-go-build:/root/.cache/go-build -v "$BIN/linux:/out" -w /src "golang:$go_version-alpine" \
        sh -c "apk add --no-cache gcc musl-dev ncurses-dev ncurses-static git >/dev/null &&
            go build -buildvcs=false -ldflags='-s -w' -o /out/yc ./cmd/yc"
}

require_bins() {
    if [ ! -x "$YC" ] || [ ! -x "$FAKE_SERVER" ] || [ ! -f "$BIN/build.txt" ]; then
        build_bins
    elif [ "${QA_LINUX_YC-}" = yes ] && [ ! -x "$YC_LINUX" ]; then
        say "bin/linux/yc is missing; ./run.sh --build builds all of bin/ again"
        exit 2
    fi
}

bin_commit() {
    sed -n 's/^commit: \(.\{7\}\).*/\1/p' "$BIN/build.txt" 2>/dev/null
}

bin_built() {
    sed -n 's/^built: //p' "$BIN/build.txt" 2>/dev/null
}

sha256_of() {
    if command -v shasum >/dev/null 2>&1; then shasum -a 256 "$@"; else sha256sum "$@"; fi
}

# ------------------------------------------------------------- the fake server ---

# fake_start [--containers] [fake server flags...]: listens on FAKE_PORT; its log and
# every body it received go to ycrash/. Extra flags script its replies (-status, -delay,
# -drop, -fin-actions, -target-id, -tls, ...; yc-fake-server -h). The test passwords go
# to bin/secrets.txt, which the fake watches for.
#   --containers  also reachable from a container, as FAKE_CONTAINER_URL: on Linux it
#                 listens on Docker's bridge gateway (FAKE_URL follows), on a Mac Docker
#                 forwards to the loopback
fake_start() {
    local dir=$SCENARIO_DIR/ycrash
    local address=127.0.0.1
    mkdir -p "$dir"

    if [ "${1-}" = --containers ]; then
        shift
        if [ "$(uname -s)" = Linux ]; then
            address=$(docker network inspect bridge --format '{{range .IPAM.Config}}{{.Gateway}} {{end}}' |
                tr ' ' '\n' | grep -m1 -E '^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$')
            # shellcheck disable=SC2034
            FAKE_URL=http://$address:$FAKE_PORT
        fi
    fi

    if port_in_use "$FAKE_PORT"; then
        say "something already listens on 127.0.0.1:$FAKE_PORT; stop it or set QA_FAKE_PORT"
        exit 2
    fi

    local args=(-addr "$address:$FAKE_PORT" -api-key "$FAKE_KEY" -out "$dir/received" -log-level debug)
    if [ ${#QA_SECRET_VARS[@]} -gt 0 ]; then
        local var
        for var in "${QA_SECRET_VARS[@]}"; do
            say "${!var}"
        done > "$SECRETS"
        args+=(-secrets-file "$SECRETS")
    fi
    args+=("$@")

    {
        say "# the fake yCrash server, started before the agent"
        printf '%q' "$FAKE_SERVER"
        printf ' %q' "${args[@]}"
        printf '\n'
    } > "$dir/command.txt"

    "$FAKE_SERVER" "${args[@]}" > "$dir/fake-server.log" 2>&1 &
    FAKE_PID=$!

    local waited=0
    until grep -q ' msg=listening ' "$dir/fake-server.log" 2>/dev/null; do
        waited=$((waited + 1))
        if [ "$waited" -gt 50 ]; then
            say "the fake server did not start:"
            cat "$dir/fake-server.log"
            exit 2
        fi
        sleep 0.1
    done
}

fake_stop() {
    if [ -n "$FAKE_PID" ]; then
        kill "$FAKE_PID" 2>/dev/null
        wait "$FAKE_PID" 2>/dev/null
        FAKE_PID=
    fi
}

# -------------------------------------------------------------------- the agent ---

# agent_run [--label L] [--env NAME VAR]... [--during FUNCTION] [--for SECONDS]
#           [--container NAME [--user USER]] -- <yc arguments>
#
# Runs bin/yc in agent/ (agent/<label>/ with --label), its console in agent.log, and
# writes command.txt: the command to retype, each environment value by the variable
# holding it (a password is never written out), and the outcome.
#   --env NAME VAR    sets NAME to the value of the variable VAR, e.g. YC_PG_PASSWORD PG_MONITOR_PW
#   --during F        runs the function F while the agent runs, e.g. to provoke errors
#   --for S           stops the agent with SIGTERM S seconds after it started (for -m3, -port)
#   --container NAME  runs bin/linux/yc inside that container instead, as on the
#                     database's own machine: the scenario's inputs/ and agent folder are
#                     copied to the same places under /tmp/qa there, so relative paths
#                     work alike, and the agent folder is copied back when it ends. The
#                     agent reaches the fake at FAKE_CONTAINER_URL.
#   --user USER       the container account to run as: a name, or user:group
# Sets AGENT_DIR and AGENT_EXIT.
agent_run() {
    local label='' during='' seconds='' container='' user=''
    local envs=()

    while [ $# -gt 0 ]; do
        case $1 in
            --label) label=$2; shift 2 ;;
            --env) envs+=("$2" "$3"); shift 3 ;;
            --during) during=$2; shift 2 ;;
            --for) seconds=$2; shift 2 ;;
            --container) container=$2; shift 2 ;;
            --user) user=$2; shift 2 ;;
            --) shift; break ;;
            *) say "agent_run: unknown option $1"; exit 2 ;;
        esac
    done

    AGENT_DIR=$SCENARIO_DIR/agent
    if [ -n "$label" ]; then
        AGENT_DIR=$AGENT_DIR/$label
    fi
    mkdir -p "$AGENT_DIR"

    local assign=() names=() shown='' i=0 name var
    while [ "$i" -lt "${#envs[@]}" ]; do
        name=${envs[$i]}
        var=${envs[$((i + 1))]}
        assign+=("$name=${!var}")
        names+=("$name")
        shown="$shown$name=\"\$$var\" "
        i=$((i + 2))
    done

    local started start relative=${AGENT_DIR#"$SCENARIO_DIR"/}
    started=$(date '+%Y-%m-%d %H:%M:%S %Z')
    start=$(date +%s)

    local retype
    if [ -n "$container" ]; then
        agent_container_prepare "$container" "$relative" "$user"
        local exec_opts=(-w "$QA_CONTAINER_ROOT/$relative")
        if [ -n "$user" ]; then
            exec_opts+=(-u "$user")
        fi
        # -e NAME alone: docker takes the value from its own environment, so no password
        # is on this machine's docker command line.
        for name in ${names[@]+"${names[@]}"}; do
            exec_opts+=(-e "$name")
        done
        retype=$(printf '%sdocker exec' "$shown"; printf ' %q' "${exec_opts[@]}" "$container" "$QA_CONTAINER_ROOT/yc" "$@")
        say "  $(date '+%H:%M:%S') agent starts in $container:$QA_CONTAINER_ROOT/$relative"
        env ${assign[@]+"${assign[@]}"} docker exec "${exec_opts[@]}" "$container" sh -c \
            "echo \$\$ > $QA_CONTAINER_ROOT/agent.pid && exec $QA_CONTAINER_ROOT/yc \"\$@\"" yc "$@" \
            > "$AGENT_DIR/agent.log" 2>&1 &
        AGENT_PID=$!
        AGENT_CONTAINER=$container
    else
        retype=$(printf '%s%q' "$shown" "$YC"; printf ' %q' "$@")
        say "  $(date '+%H:%M:%S') agent starts in $relative"
        (cd "$AGENT_DIR" && exec env ${assign[@]+"${assign[@]}"} "$YC" "$@") > "$AGENT_DIR/agent.log" 2>&1 &
        AGENT_PID=$!
    fi

    if [ -n "$during" ]; then
        "$during"
    fi

    local stopped=
    if [ -n "$seconds" ]; then
        while kill -0 "$AGENT_PID" 2>/dev/null && [ $(($(date +%s) - start)) -lt "$seconds" ]; do
            sleep 1
        done
        if kill -0 "$AGENT_PID" 2>/dev/null; then
            if [ -n "$container" ]; then
                agent_container_signal TERM
            else
                kill -TERM "$AGENT_PID"
            fi
            stopped="SIGTERM after ${seconds}s"
        fi
    fi

    wait "$AGENT_PID"
    AGENT_EXIT=$?
    AGENT_PID=
    if [ -n "$container" ]; then
        AGENT_CONTAINER=
        docker cp "$container:$QA_CONTAINER_ROOT/$relative/." "$AGENT_DIR/" >/dev/null 2>&1
    fi
    local took=$(($(date +%s) - start))
    say "  $(date '+%H:%M:%S') agent exited $AGENT_EXIT after ${took}s"

    {
        say "# Retype in bash from this directory. The passwords are the QA helpers': run"
        say "# source $QA_ROOT/lib.sh first, or set them yourself."
        if [ -d "$SCENARIO_DIR/ycrash" ]; then
            say "# The fake yCrash server must be running first: ../ycrash/command.txt"
        fi
        if [ -n "$container" ]; then
            say "# The agent ran inside the container $container, its files under $QA_CONTAINER_ROOT there:"
            say "# copy bin/linux/yc and inputs/ there first (lib.sh's agent_container_prepare)."
        fi
        say "$retype"
        say ""
        say "directory: $AGENT_DIR"
        say "started:   $started"
        say "duration:  ${took}s"
        say "exit code: $AGENT_EXIT"
        if [ -n "$stopped" ]; then
            say "stopped:   $stopped"
        fi
    } > "$AGENT_DIR/command.txt"
}

# bundle_unpack: unpacks the -onlyCapture bundle (agent/yc-<ts>.zst) into agent/unpacked/.
bundle_unpack() {
    local bundle
    bundle=$(first_match "$AGENT_DIR"/yc-*.zst) || return 1

    mkdir -p "$AGENT_DIR/unpacked"
    zstd -dc "$bundle" | tar -x -C "$AGENT_DIR/unpacked"
}

# agent_file <name>: the path of a file the agent wrote, from the unpacked bundle where
# there is one, else from the capture directory (kept with -d=false).
agent_file() {
    local found=
    if [ -d "$AGENT_DIR/unpacked" ]; then
        found=$(find "$AGENT_DIR/unpacked" -name "$1" | head -1)
    fi
    if [ -z "$found" ]; then
        found=$(first_match "$AGENT_DIR"/yc-*/"$1")
    fi
    say "$found"
}

# db_summary_line <file name>: a database capture's summary for that file, from the
# console: up to the next file's or the end of its line.
db_summary_line() {
    grep -o "${1//./\\.} written ([^|]*" "$AGENT_DIR/agent.log" | head -1 | sed 's/ *$//'
}

# received_file <dt>: the body the fake server received under that dt.
received_file() {
    first_match "$SCENARIO_DIR"/ycrash/received/yc-*/"$1".txt
}

# ------------------------------------------------------------------- containers ---

# container_start <party> <name> <image> [docker run options...] [-- command and arguments...]
# A Docker container for this scenario: a database, an application, anything the
# scenario runs beside the agent. Removed when the scenario ends. Its docker run line,
# each test password shown by its variable's name, and its image go to <party>/<name>.txt
# (party: database, app, client). Skips where Docker is not running or cannot start it.
container_start() {
    local party=$1 name=$2 image=$3
    shift 3

    local opts=()
    while [ $# -gt 0 ] && [ "$1" != -- ]; do
        opts+=("$1")
        shift
    done
    if [ "${1-}" = -- ]; then
        shift
    fi

    docker info >/dev/null 2>&1 || scenario_skip "Docker is not running"

    local dir=$SCENARIO_DIR/$party
    mkdir -p "$dir"
    docker rm -fv "$name" >/dev/null 2>&1

    # On Linux a container reaches this machine as host.docker.internal only when told to.
    if [ "$(uname -s)" = Linux ]; then
        opts=(--add-host=host.docker.internal:host-gateway ${opts[@]+"${opts[@]}"})
    fi

    local args=(run -d --name "$name" ${opts[@]+"${opts[@]}"} "$image" "$@")
    hide_secrets "$(printf 'docker'; printf ' %q' "${args[@]}")" > "$dir/$name.txt"

    # Registered first: docker can create the container and then fail to start it.
    QA_CONTAINERS="$QA_CONTAINERS $name"
    local out
    out=$(docker "${args[@]}" 2>&1) ||
        scenario_skip "docker could not start $name: $(say "$out" | grep -m1 'Error' || say "$out" | grep -v '^$' | tail -1)"
    say "image: $image $(docker image inspect --format '{{.Id}}' "$image" 2>/dev/null)" >> "$dir/$name.txt"
}

# container_copy <name> <path in the container> <destination under the scenario's folder>
container_copy() {
    mkdir -p "$(dirname "$SCENARIO_DIR/$3")"
    docker cp "$1:$2" "$SCENARIO_DIR/$3" >/dev/null 2>&1
}

# container_stop <name>: removes the container and its anonymous volumes, such as a
# database image's data directory, which a plain docker rm leaves behind.
container_stop() {
    docker rm -fv "$1" >/dev/null 2>&1
    QA_CONTAINERS=$(say "$QA_CONTAINERS" | tr ' ' '\n' | grep -vx -- "$1" | tr '\n' ' ')
}

# Where agent_run --container puts the scenario's inputs/, its agent folder and the agent.
QA_CONTAINER_ROOT=/tmp/qa

# agent_container_prepare <container> <agent folder, relative to the scenario> [user]:
# bin/linux/yc and inputs/ into the container, the agent folder made empty, all of it
# the user's (the container's own user without one), and each config readable by that
# user alone, as the agent requires. It runs as root: docker cp writes files as root, and
# a container's own user may be another.
agent_container_prepare() {
    local container=$1 relative=$2 user=${3-}
    if [ ! -x "$YC_LINUX" ]; then
        say "agent_run --container needs bin/linux/yc: set QA_LINUX_YC=yes in pass.sh and run ./run.sh --build"
        exit 2
    fi
    if [ -z "$user" ]; then
        user=$(docker exec "$container" id -u):$(docker exec "$container" id -g) || exit 2
    fi

    docker exec -u 0 "$container" sh -c "mkdir -p $QA_CONTAINER_ROOT && rm -rf $QA_CONTAINER_ROOT/inputs $QA_CONTAINER_ROOT/$relative &&
        mkdir -p $QA_CONTAINER_ROOT/$relative" || exit 2
    docker cp "$YC_LINUX" "$container:$QA_CONTAINER_ROOT/yc" >/dev/null || exit 2
    if [ -d "$INPUTS" ]; then
        docker cp "$INPUTS" "$container:$QA_CONTAINER_ROOT/inputs" >/dev/null || exit 2
    fi
    docker exec -u 0 "$container" sh -c "chmod 755 $QA_CONTAINER_ROOT $QA_CONTAINER_ROOT/yc &&
        find $QA_CONTAINER_ROOT -name '*.yaml' -exec chmod 600 {} + && chown -R '$user' $QA_CONTAINER_ROOT" || exit 2
}

# agent_container_signal <signal>: to the agent agent_run --container started.
agent_container_signal() {
    docker exec -u 0 "$AGENT_CONTAINER" sh -c "kill -$1 \$(cat $QA_CONTAINER_ROOT/agent.pid)" 2>/dev/null
}

# ----------------------------------------------------- per-kind helpers and the pass ---

if [ -f "$QA_ROOT/lib-postgres.sh" ]; then
    # shellcheck source=lib-postgres.sh
    . "$QA_ROOT/lib-postgres.sh"
fi

if [ -f "$QA_ROOT/lib-mysql.sh" ]; then
    # shellcheck source=lib-mysql.sh
    . "$QA_ROOT/lib-mysql.sh"
fi

if [ -f "$QA_ROOT/pass.sh" ]; then
    # shellcheck source=pass.sh
    . "$QA_ROOT/pass.sh"
fi
