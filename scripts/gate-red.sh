#!/usr/bin/env bash
# Prints a red gate's failed checks so that its last lines say why: each check's log, then, when those are long, each
# check's last reasons again, then one line naming the checks.
#   scripts/gate-red.sh <logs directory> <check>...     reads <logs directory>/<check>.log
set -uo pipefail
logs=$1; shift
# What the go tool prints after a reason, and a witness that held, say nothing about the red.
reasons() { grep -vE '^(exit status [0-9]+|FAIL([[:space:]].*)?|[[:space:]]*)$|" witnessed: .* under it\.$|^check-witness: replayed red: ' "$logs/$1.log"; }
shown=0
for name in "$@"; do
  echo "FAIL $name ($logs/$name.log)"
  reasons "$name" | tail -n 40 | sed 's/^/  /'
  shown=$((shown + $(reasons "$name" | tail -n 40 | wc -l) + 1))
done
if [ $shown -gt 13 ]; then
  each=$((12 / $# > 1 ? 12 / $# - 1 : 1))
  echo "gate: why it is red:"
  for name in "$@"; do
    all=$(reasons "$name" | wc -l | tr -d ' ')
    echo "$name, $((all < each ? all : each)) of its $all lines:"
    reasons "$name" | tail -n $each | awk '{ print "  " (length($0) > 300 ? substr($0, 1, 150) " ... " substr($0, length($0) - 144) : $0) }'
  done
fi
names=$*
echo "gate: red: ${names// /, }; the lines above say why, the logs are in $logs"
