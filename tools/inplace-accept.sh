#!/usr/bin/env bash
# Acceptance of the in-place updater (docs/spec-mate.md §2.9; design 2026-12-10-zcp-inplace-update Part 5) on a
# KRLS Mate container over the project VPN. Each step prints PASS/FAIL lines; the run's output is the proof.
#
#   tools/inplace-accept.sh <fqdn> cross <tag>      today's boot path to <tag>: install.sh <tag>, zcp init, zcp init nginx
#   tools/inplace-accept.sh <fqdn> check <tag> [<phase>]  switched, updater installed, old keep units gone, Mate serving,
#                                                   data intact; the updater's phase is idle unless named
#   tools/inplace-accept.sh <fqdn> update <tag>     zcp update <tag>; waits for the record to settle; expects <tag> committed
#   tools/inplace-accept.sh <fqdn> fail <tag> <good> a candidate that must not commit: expects <good> kept and <tag> failed
#   tools/inplace-accept.sh <fqdn> session <cmd...> holds an ssh session printing a tick each second while <cmd...> runs
#                                                   locally; PASS when no tick was missed (the session survived)
#   tools/inplace-accept.sh <fqdn> plain <tag>      a plain zcp container (no Mate): sudo zcp update (latest; /usr/local/bin is root's) lands on <tag>
#
# KRLS only (owner rules): a marker file in /var/www stands for a person's data and is checked by every step.
set -uo pipefail
host=${1:?fqdn}; step=${2:?step}; shift 2
SSH=(ssh -6 -o BatchMode=yes -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR -o ServerAliveInterval=5 "zerops@${host}")
fails=0
on() { "${SSH[@]}" "$@"; }
pass() { echo "PASS $*"; }
fail() { echo "FAIL $*"; fails=$((fails + 1)); }
expect() { # expect <name> <want> <got>
  if [ "$2" = "$3" ]; then pass "$1: $3"; else fail "$1: want '$2', got '$3'"; fi
}
marker=/var/www/.inplace-accept-marker

check() {
  local tag=$1 phase=${2:-idle}
  expect "zcp on PATH" "$tag" "$(on 'zcp version' | awk '{print $2}')"
  expect "last-good" "versions/$tag" "$(on 'readlink ~/.zcp/zcp/last-good' | grep -o 'versions/[^/]*')"
  expect "updater timer" "enabled" "$(on 'systemctl is-enabled zcp-update.timer 2>&1')"
  expect "updater service unit" "zcp-update.service" "$(on 'systemctl list-unit-files zcp-update.service --no-legend' | awk '{print $1}')"
  expect "old keep units" "" "$(on 'systemctl list-unit-files "zcp-mate-fuse*" --no-legend' | awk '{print $1}' | tr '\n' ' ' | sed 's/ $//')"
  expect "old fuse.json" "absent" "$(on 'test -e ~/.zcp/mate/fuse.json && echo present || echo absent')"
  expect "Mate unit" "active" "$(on 'systemctl is-active zerops@mate')"
  on 'systemctl show -p ExecStart zerops@mate' | grep -q '.zcp/zcp/last-good' && pass "Mate unit runs last-good's zcp" || fail "Mate unit ExecStart does not name last-good"
  local st; st=$(on 'zcp mate status --json 2>/dev/null')
  expect "updater protocol" "2" "$(jq -r '.updater.protocol // empty' <<<"$st")"
  expect "updater phase" "$phase" "$(jq -r '.updater.phase // empty' <<<"$st")"
  expect "Mate serving" "200" "$(on 'curl -s -o /dev/null -w "%{http_code}" http://127.0.0.1:3773/')"
  expect "data marker" "$(cat "$TMPDIR/inplace-accept-${host}.marker" 2>/dev/null)" "$(on "cat $marker 2>/dev/null")"
}

settle() { # waits until the record is idle (or 10 min), printing its phases
  local last="" now i
  for i in $(seq 1 120); do
    now=$(on 'cat ~/.zcp/zcp/update.json 2>/dev/null' | jq -c '{phase, what, to, failed, failedZcp, failedMate}' 2>/dev/null)
    [ "$now" != "$last" ] && echo "  record $(date -u +%H:%M:%SZ) $now"; last=$now
    case $now in ''|*'"phase":"idle"'*) [ "$i" -gt 2 ] && return 0 ;; esac
    sleep 5
  done
  fail "record did not settle in 10 min"
}

case $step in
cross)
  tag=${1:?tag}
  on "test -e $marker || date -u +%FT%TZ > $marker; cat $marker" > "$TMPDIR/inplace-accept-${host}.marker"
  on "curl -sSfL https://raw.githubusercontent.com/zeropsio/zcp/main/install.sh | sudo sh -s $tag && cd /var/www && zcp init && sudo -E zcp init nginx" >/dev/null 2>"$TMPDIR/inplace-accept-${host}.cross.log" \
    && pass "crossed (install.sh $tag, zcp init, zcp init nginx)" || { fail "crossing exited non-zero:"; tail -20 "$TMPDIR/inplace-accept-${host}.cross.log"; }
  check "$tag"
  ;;
check) check "${1:?tag}" "${2:-idle}" ;;
update)
  tag=${1:?tag}
  on "zcp update $tag" 2>&1 | sed 's/^/  /'
  settle
  check "$tag"
  ;;
fail)
  tag=${1:?tag}; good=${2:?good}
  on "zcp update $tag" 2>&1 | sed 's/^/  /'
  settle
  expect "failed candidate recorded" "$tag" "$(on 'cat ~/.zcp/zcp/update.json' | jq -r '.failedZcp // .failed // empty')"
  check "$good" rolled-back
  ;;
session)
  log="$TMPDIR/inplace-accept-${host}.session"
  "${SSH[@]}" 'while :; do date +%s; sleep 1; done' > "$log" 2>&1 &
  spid=$!
  sleep 3
  "$@"
  sleep 3
  if kill -0 "$spid" 2>/dev/null; then pass "ssh session alive after the step"; kill "$spid"; else fail "ssh session ended during the step"; fi
  gaps=$(awk 'NR>1 && $1-p>3 {print p"->"$1} {p=$1}' "$log")
  expect "session ticks without a gap > 3 s" "" "$gaps"
  ;;
plain)
  tag=${1:?tag}
  expect "zcp before the update is not the target" "" "$(on 'zcp version' | awk '{print $2}' | grep -x "$tag")"
  on "sudo -E zcp update" 2>&1 | sed 's/^/  /'
  expect "zcp on PATH" "$tag" "$(on 'zcp version' | awk '{print $2}')"
  expect "no updater units" "" "$(on 'systemctl list-unit-files "zcp-update*" --no-legend 2>/dev/null' | awk '{print $1}')"
  ;;
*) echo "unknown step $step" >&2; exit 2 ;;
esac
echo "$step $host: $fails failed"
[ "$fails" -eq 0 ]
