#!/bin/sh
# Compare TLC verdicts with expected.txt, optionally filtering config names by substring.
set -u
cd "$(dirname "$0")" || exit 2
JAVA=${JAVA:-java}
JAR=${TLA2TOOLS_JAR:-tla2tools.jar}
[ -f "$JAR" ] || { echo "tla2tools.jar not found: set TLA2TOOLS_JAR or put release 1.7.4 in $(pwd)" >&2; exit 2; }
tmp=$(mktemp -d "${TMPDIR:-/tmp}/tlc.XXXXXX") || exit 2
trap 'rm -rf "$tmp"' EXIT
only=${1:-}
bad=0
while read -r spec cfg want; do
    case "$spec" in '' | \#*) continue ;; esac
    case "$cfg" in *"$only"*) ;; *) continue ;; esac
    out=$("$JAVA" -XX:+UseParallelGC -Djava.io.tmpdir="$tmp" -cp "$JAR" tlc2.TLC \
        -workers "${WORKERS:-auto}" -metadir "$tmp/$cfg" -config "$cfg" "$spec" 2>&1)
    if echo "$out" | grep -q "No error has been found"; then
        got=holds
    else
        got=$(echo "$out" | sed -n \
            -e 's/^Error: Invariant \(.*\) is violated\.$/\1/p' \
            -e 's/^Error: Temporal properties were violated\.$/temporal/p' \
            -e 's/^Error: Deadlock reached\.$/deadlock/p' | head -1)
        got=${got:-error}
    fi
    states=$(echo "$out" | sed -n 's/.* \([0-9][0-9]*\) distinct states found.*/\1/p' | tail -1)
    if [ "$got" = "$want" ]; then
        printf 'ok    %-34s %s (%s states)\n' "$cfg" "$got" "${states:-?}"
    else
        printf 'FAIL  %-34s expected %s, got %s\n' "$cfg" "$want" "$got"
        echo "$out" | tail -25
        bad=1
    fi
done < expected.txt
exit $bad
