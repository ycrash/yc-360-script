#!/bin/bash
# Runs this QA pass's scenarios. See README.md for what they check, and
# test/qa/README.md for the layout.
#
#   ./run.sh                 every scenario, with bin/ as it is (built first if missing)
#   ./run.sh 002 005         the scenarios named by number
#   ./run.sh --build 002     rebuild bin/ from the repository first
#
# The pass's pass_setup, where pass.sh defines one, runs once before the scenarios and
# pass_teardown once after them, also after Ctrl-C. results.txt is rewritten from every
# scenario's checks.txt, so a partial rerun keeps the others' results, each line with
# when it ran and on which build of bin/. Exits 0 when every scenario passed, 1 when one
# failed, 3 when none failed but the pass is not complete: a scenario skipped, or its
# result comes from another build of bin/ than the one there now.
#
# The same file in every pass, copied from test/qa/template/.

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

pass_teardown_due=
run_pass_teardown() {
    if [ -n "$pass_teardown_due" ]; then
        pass_teardown_due=
        say ""
        say "=== the pass's teardown"
        pass_teardown
    fi
}

# Scenarios leave the pass's own setup and teardown to this script.
export QA_PASS_HOOKS_RUN=yes
trap run_pass_teardown EXIT
trap 'exit 130' INT TERM

if is_function pass_teardown; then
    pass_teardown_due=yes
fi
if is_function pass_setup; then
    say "=== the pass's setup"
    pass_setup || {
        say "the pass's setup failed; no scenario ran"
        exit 2
    }
fi

ran=()
for dir in "$QA_ROOT"/scenarios/*/; do
    name=$(basename "$dir")
    picked "$name" || continue
    [ -f "$dir/run.sh" ] || continue
    bash "$dir/run.sh"
    ran+=("$name")
done

run_pass_teardown

# run-info.txt: what was tested, with what, and on what.
{
    cat "$BIN/build.txt"
    say ""
    binaries=("$BIN"/yc "$BIN"/yc-fake-server)
    if [ -x "$YC_LINUX" ]; then
        binaries+=("$YC_LINUX")
    fi
    sha256_of "${binaries[@]}" | sed "s|$BIN/||"
    say ""
    say "yc: $("$YC" -version 2>&1 | grep -o 'yc-360 script version: .*' | tr -d '\033' | sed 's/\[[0-9;]*m//g')"
    say "go: $(go version 2>/dev/null)"
    say "os: $(uname -srm)"
    for tool in psql mysql java docker; do
        command -v "$tool" >/dev/null 2>&1 && say "$tool: $("$tool" --version 2>&1 | head -1)"
    done
    say ""
    say "last run.sh: $(date '+%Y-%m-%d %H:%M:%S %Z'), scenarios: ${ran[*]:-none}"
} > "$QA_ROOT/run-info.txt"

# results.txt: one line per scenario that has run, from its checks.txt: the outcome, the
# scenario, when it ran, the commit of the bin/ it ran, and its count or reason.
passed=0 failed=0 skipped=0 other_build=0 width=8
for dir in "$QA_ROOT"/scenarios/*/; do
    name=$(basename "$dir")
    [ ${#name} -gt "$width" ] && width=${#name}
done
current="$(bin_commit) on $(bin_built)"
{
    for dir in "$QA_ROOT"/scenarios/*/; do
        checks=$dir/checks.txt
        [ -f "$checks" ] || continue
        name=$(basename "$dir")
        when=$(sed -n '1s/^ran: \([0-9-]* [0-9:]*\).*/\1/p' "$checks")
        build=$(sed -n '1s/.*, bin\/ built at //p' "$checks")
        last=$(tail -1 "$checks")
        case $last in
            SKIP*) outcome=SKIP detail=${last#SKIP }; skipped=$((skipped + 1)) ;;
            "--- $name: "*" 0 failed") outcome=PASS detail=${last#--- "$name": }; passed=$((passed + 1)) ;;
            "--- $name: "*) outcome=FAIL detail=${last#--- "$name": }; failed=$((failed + 1)) ;;
            *) outcome=FAIL detail="did not finish: $last"; failed=$((failed + 1)) ;;
        esac
        if [ "$build" != "$current" ]; then
            other_build=$((other_build + 1))
        fi
        printf '%-4s  %-*s  %s  bin/ %s  %s\n' "$outcome" "$width" "$name" "${when:-?}" "${build%% on *}" "$detail"
    done
} > "$QA_ROOT/results.txt"

say ""
say "=== results.txt"
cat "$QA_ROOT/results.txt"
say ""
say "run now: ${ran[*]:-none}; any other line is from an earlier run, at the time it gives"
if [ "$other_build" -gt 0 ]; then
    say "$other_build result(s) come from another build of bin/ than the one there now: rerun them"
fi
say "$passed passed, $failed failed, $skipped skipped"

if [ "$failed" -gt 0 ]; then
    exit 1
fi
if [ "$skipped" -gt 0 ] || [ "$other_build" -gt 0 ]; then
    say "the pass is not complete"
    exit 3
fi
exit 0
