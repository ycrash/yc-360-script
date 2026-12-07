#!/bin/bash
# Creates a QA pass from template/, next to this script:
#
#   test/qa/new-pass.sh <slug> [--example]
#
# makes test/qa/<today>-<slug>/ with lib.sh, the lib-<kind>.sh helpers, run.sh, pass.sh,
# a README.md to write the plan in, and an empty scenarios/ (with --example, the
# template's example scenario to start from). Passes are not committed: .gitignore
# keeps them out.

QA=$(cd "$(dirname "$0")" && pwd)
TEMPLATE=$QA/template
slug=${1-}
if [ -z "$slug" ]; then
    printf 'usage: %s <slug> [--example]\n' "$0" >&2
    exit 2
fi

today=$(date +%Y-%m-%d)
dest=$QA/$today-$slug
if [ -e "$dest" ]; then
    printf '%s already exists\n' "$dest" >&2
    exit 2
fi

mkdir -p "$dest/scenarios"
cp "$TEMPLATE"/lib.sh "$TEMPLATE"/lib-*.sh "$TEMPLATE/run.sh" "$TEMPLATE/pass.sh" "$dest/"
sed -e "s/{{DATE}}/$today/" -e "s/{{TITLE}}/$slug/" "$TEMPLATE/README.md" > "$dest/README.md"
chmod +x "$dest/run.sh"

if [ "${2-}" = --example ]; then
    cp -R "$TEMPLATE/scenarios/001-example-unreachable-database" "$dest/scenarios/"
fi

printf '%s\n' "$dest"
