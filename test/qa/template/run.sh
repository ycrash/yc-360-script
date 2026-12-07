#!/bin/bash
# Runs this QA pass's scenarios. See README.md for what they check, and
# test/qa/README.md for the layout.
#
#   ./run.sh                 every scenario, with bin/ as it is (built first if missing)
#   ./run.sh 002 005         the scenarios named by number
#   ./run.sh --build 002     rebuild bin/ from the repository first
#
# The same file in every pass, copied from test/qa/template/. results.txt is rewritten from every scenario's
# checks.txt, so a partial rerun keeps the others' results.

# shellcheck source=lib.sh
. "$(cd "$(dirname "$0")" && pwd)/lib.sh"

build=no
picks=()
for arg in "$@"; do
    case $arg in
        --build) build=yes ;;
        *) picks+=("$arg") ;;
    esac
done

if [ "$build" = yes ]; then
    build_bins
else
    require_bins
fi

picked() { # <scenario directory name>
    [ ${#picks[@]} -eq 0 ] && return 0
    local pick
    for pick in "${picks[@]}"; do
        case $1 in "$pick"-*|"$pick") return 0 ;; esac
    done
    return 1
}

ran=()
for dir in "$QA_ROOT"/scenarios/*/; do
    name=$(basename "$dir")
    picked "$name" || continue
    [ -f "$dir/run.sh" ] || continue
    bash "$dir/run.sh"
    ran+=("$name")
done

# run-info.txt: what was tested, with what, and on what.
{
    cat "$BIN/build.txt"
    say ""
    sha256_of "$BIN"/yc "$BIN"/yc-fake-server | sed "s|$BIN/||"
    say ""
    say "yc: $("$YC" -version 2>&1 | grep -o 'yc-360 script version: .*' | tr -d '\033' | sed 's/\[[0-9;]*m//g')"
    say "go: $(go version 2>/dev/null)"
    say "os: $(uname -srm)"
    command -v psql >/dev/null 2>&1 && say "psql: $(psql --version)"
    command -v docker >/dev/null 2>&1 && say "docker: $(docker --version)"
    for port in $PG14 $PG15 $PG16 $PG17 $PG18 $PG19; do
        version=$(pg_super "$port" postgres -At -c 'SHOW server_version' 2>/dev/null) &&
            say "PostgreSQL on $port: $version"
    done
    say ""
    say "last run.sh: $(date '+%Y-%m-%d %H:%M:%S %Z'), scenarios: ${ran[*]:-none}"
} > "$QA_ROOT/run-info.txt"

# results.txt: one line per scenario that has run, from its checks.txt.
failed=0
{
    for dir in "$QA_ROOT"/scenarios/*/; do
        checks=$dir/checks.txt
        [ -f "$checks" ] || continue
        name=$(basename "$dir")
        last=$(tail -1 "$checks")
        case $last in
            SKIP*) say "SKIP  $name  ${last#SKIP }" ;;
            "--- $name: "*" 0 failed") say "PASS  $name  ${last#--- "$name": }" ;;
            "--- $name: "*) say "FAIL  $name  ${last#--- "$name": }"; failed=1 ;;
            *) say "FAIL  $name  did not finish: $last"; failed=1 ;;
        esac
    done
} > "$QA_ROOT/results.txt"

say ""
say "=== results.txt"
cat "$QA_ROOT/results.txt"
exit "$failed"
