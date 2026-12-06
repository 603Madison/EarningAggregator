#!/usr/bin/env bash
# Tests for pi-spike.sh that need no real network: the argument validators, and
# whole runs against stub podman/ip/nft/curl/tcpdump/systemctl/id commands that
# only log what they were asked to do. Run: bash scripts/spike/pi-spike_test.sh
# This proves the control flow, output format and cleanup order. It does not
# prove anything about real uplinks.

set -u
HERE=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
SCRIPT=$HERE/pi-spike.sh
T=$(mktemp -d)
trap 'rm -rf "$T"' EXIT
STUB=$T/stub
STATE=$T/state
mkdir -p "$STUB" "$T/nobin"

pass=0
failed=0
ok() { pass=$((pass + 1)); }
bad() {
  failed=$((failed + 1))
  printf 'FAIL: %s\n' "$*" >&2
}
assert_eq() { # name expected actual
  if [[ $2 == "$3" ]]; then ok; else bad "$1: expected [$2], got [$3]"; fi
}
assert_has() { # name needle haystack
  if [[ $3 == *"$2"* ]]; then ok; else bad "$1: missing [$2] in [$3]"; fi
}
assert_lacks() { # name needle haystack
  if [[ $3 != *"$2"* ]]; then ok; else bad "$1: unexpected [$2] in [$3]"; fi
}

# ------------------------------------------------------------- validators

# shellcheck source=pi-spike.sh
source "$SCRIPT"

for v in eth0 eth1 usb0 wlan0 enx001122334455 a _x br-1 vlan.10 abcdefghijklmno; do
  valid_iface "$v" && ok || bad "valid_iface should accept [$v]"
done
for v in "" -eth0 .eth0 abcdefghijklmnop 'a b' 'eth0;ls' 'eth0
x' $'eth0\n' 'e$(id)' 'eth"0' "eth'0" 'é0' '../x' 'a/b'; do
  valid_iface "$v" && bad "valid_iface should refuse [$v]" || ok
done
for v in 192.168.8.1 10.0.0.1 0.0.0.0 255.255.255.255 1.2.3.4; do
  valid_ipv4 "$v" && ok || bad "valid_ipv4 should accept [$v]"
done
for v in "" 1.2.3 1.2.3.4.5 256.1.1.1 1.2.3.256 01.2.3.4 1.2.3.04 a.b.c.d ::1 fe80::1 '1.2.3.4 ' ' 1.2.3.4' $'1.2.3.4\n' 1.2.3.4/24 '1.2.3.4;ls' -1.2.3.4 999.999.999.999 1000.1.1.1; do
  valid_ipv4 "$v" && bad "valid_ipv4 should refuse [$v]" || ok
done
valid_url https://api.ipify.org && ok || bad "valid_url https"
valid_url 'http://x/?a=b' && ok || bad "valid_url http"
valid_url '-o /etc/x' && bad "valid_url dash" || ok
valid_url 'https://a b' && bad "valid_url space" || ok

# ------------------------------------------------------------------ stubs

mkstub() { # name, body
  printf '#!/usr/bin/env bash\necho "%s $*" >> "$STUB_CALLS"\n%s\n' "$1" "$2" >"$STUB/$1"
  chmod +x "$STUB/$1"
}

mkstub id 'if [[ ${1-} == -u ]]; then echo "${STUB_UID:-0}"; else exit 1; fi'
mkstub nft 'exit 0'
mkstub systemctl 'st=${STUB_SVC_STATE:-inactive}; echo "$st"; [[ $st == active ]] && exit 0; exit 3'
mkstub ip '
case "$*" in
  "link show dev "*) [[ -n ${STUB_NO_IFACE:-} ]] && exit 1; exit 0 ;;
  "-4 route del default via"*) touch "$STUB_STATE/route_deleted"; exit 0 ;;
  "-4 route show table 350") [[ -z ${STUB_NO_BLACKHOLE:-} ]] && echo "blackhole default metric 4096"; exit 0 ;;
esac
exit 0'
mkstub curl '
case "$*" in
  *--interface*)
    [[ ${STUB_HOST_IFACE_IP:-} == fail ]] && { echo "curl: (7) Failed to connect" >&2; exit 7; }
    echo "${STUB_HOST_IFACE_IP:-203.0.113.5}" ;;
  *) echo "${STUB_HOST_DEFAULT_IP:-198.51.100.7}" ;;
esac'
mkstub tcpdump '
echo "tcpdump: listening on $2, link-type EN10MB" >&2
touch "$STUB_STATE/dns.log"
exec tail -n +1 -f "$STUB_STATE/dns.log"'
mkstub podman '
case "${1-}" in
  ps) [[ -n ${STUB_CT_EARNINGS:-} ]] && echo earnings; exit 0 ;;
  pull) exit "${STUB_PULL_RC:-0}" ;;
  image) echo arm64; exit 0 ;;
  run)
    for a in "$@"; do
      if [[ $a == -tou-get ]]; then
        [[ -n ${STUB_HANG:-} ]] && sleep "$STUB_HANG"
        if [[ ${STUB_TOU_RC:-0} != 0 ]]; then
          echo "standard_init_linux.go: exec user process caused: exec format error" >&2
          exit "$STUB_TOU_RC"
        fi
        echo "terms of use"; exit 0
      fi
    done
    url=${*: -1}
    if [[ $url == *.invalid* ]]; then
      h=${url#http://}; echo "${h%/}" >> "$STUB_STATE/dns.log"
      echo "curl: (6) Could not resolve host" >&2; exit 6
    fi
    if [[ -f $STUB_STATE/route_deleted && -z ${STUB_KS_LEAK:-} ]]; then
      echo "curl: (28) Resolving timed out" >&2; exit 28
    fi
    [[ ${STUB_CONT_IP:-203.0.113.5} == fail ]] && { echo "curl: (7) no route" >&2; exit 7; }
    echo "${STUB_CONT_IP:-203.0.113.5}"; exit 0 ;;
  *) exit 0 ;;   # rm, network create/rm
esac'

mkdir -p "$T/withbin"
printf '#!/usr/bin/env bash\necho "earnings $*" >> "$STUB_CALLS"\n[[ ${1-} == plan ]] && printf "set -e\\ntrue\\n"\nexit 0\n' >"$T/withbin/earnings"
chmod +x "$T/withbin/earnings"

# run_script [args...]: runs pi-spike.sh with the stubs first in PATH, stdin
# closed, in RUN_DIR (an empty directory by default). Sets OUT, ERR, RC and
# CALLS (the log of stub calls). Scenarios set STUB_* variables with export;
# reset clears them.
RUN_DIR=$T/nobin
EXTRA_PATH=""
run_script() {
  rm -rf "$STATE"
  mkdir -p "$STATE"
  : >"$STATE/calls"
  (
    cd "$RUN_DIR" || exit 99
    export STUB_STATE=$STATE STUB_CALLS=$STATE/calls
    export PATH="$STUB:${EXTRA_PATH:+$EXTRA_PATH:}$PATH"
    bash "$SCRIPT" "$@" </dev/null >"$STATE/out" 2>"$STATE/err"
  )
  RC=$?
  OUT=$(cat "$STATE/out")
  ERR=$(cat "$STATE/err")
  CALLS=$(cat "$STATE/calls")
}

reset() {
  # shellcheck disable=SC2046
  unset $(compgen -v STUB_) SPIKE_FORCE ECHO_URL 2>/dev/null
  export EARNINGS_BIN=$T/withbin/earnings
  RUN_DIR=$T/nobin
  EXTRA_PATH=""
}

EXPECT_CLEANUP='podman rm -f ea-spike-curl
podman network rm -f ea-spike
ip -4 rule del priority 10250
ip -4 route flush table 350
nft delete table ip earnings'

names() { printf '%s\n' "$OUT" | sed -E 's/^(PASS|FAIL|SKIP) ([a-z-]+):.*/\2/' | tr '\n' ' '; }
stat_of() { printf '%s\n' "$OUT" | grep " $1:" | cut -d' ' -f1; }
ALL_NAMES="arch-image pinned-egress dns-pinned kill-switch earnings-api "

# ------------------------------------------------------------- scenarios

reset
run_script eth1 192.168.8.1
assert_eq "happy: rc" 0 "$RC"
assert_eq "happy: names in order" "$ALL_NAMES" "$(names)"
assert_eq "happy: arch" PASS "$(stat_of arch-image)"
assert_eq "happy: pinned" PASS "$(stat_of pinned-egress)"
assert_eq "happy: dns" PASS "$(stat_of dns-pinned)"
assert_eq "happy: kill" PASS "$(stat_of kill-switch)"
assert_eq "happy: api" SKIP "$(stat_of earnings-api)"
assert_eq "happy: stdout is only result lines" 5 "$(printf '%s\n' "$OUT" | grep -cE '^(PASS|FAIL|SKIP) [a-z-]+: ')"
assert_eq "happy: stdout line count" 5 "$(printf '%s\n' "$OUT" | wc -l | tr -d ' ')"
assert_has "happy: distinguishable note" "so the lines are distinguishable" "$OUT"
assert_eq "happy: cleanup is the last five calls" "$EXPECT_CLEANUP" "$(printf '%s\n' "$CALLS" | tail -n 5)"
assert_has "happy: real default route deleted" "ip -4 route del default via 192.168.8.1 dev eth1 metric 10 table 350" "$CALLS"
assert_has "happy: plan asked for slot 250" "earnings plan --slot 250 --iface eth1 --gateway 192.168.8.1" "$CALLS"
assert_has "happy: network flags" "podman network create --subnet 10.89.250.0/24 --disable-dns ea-spike" "$CALLS"
assert_has "happy: honeygain image fully qualified" "podman run --rm docker.io/honeygain/honeygain -tou-get" "$CALLS"
assert_has "happy: container resolvers" "--dns 1.1.1.1 --dns 9.9.9.9" "$CALLS"
assert_has "happy: notice on stderr" 'nft table "ip earnings"' "$ERR"

# All three lines show the same IP: pass, with the warning.
reset; export STUB_HOST_DEFAULT_IP=203.0.113.5
run_script eth1 192.168.8.1
assert_eq "same ip: pinned" PASS "$(stat_of pinned-egress)"
assert_has "same ip: note" "cannot tell the lines apart" "$OUT"

# Container leaves by another line.
reset; export STUB_CONT_IP=198.51.100.7
run_script eth1 192.168.8.1
assert_eq "mismatch: pinned" FAIL "$(stat_of pinned-egress)"
assert_has "mismatch: container value" "198.51.100.7" "$OUT"
assert_has "mismatch: host value" "203.0.113.5" "$OUT"
assert_eq "mismatch: rc" 1 "$RC"
assert_eq "mismatch: cleanup still last" "$EXPECT_CLEANUP" "$(printf '%s\n' "$CALLS" | tail -n 5)"

# Host cannot reach the echo URL through the interface.
reset; export STUB_HOST_IFACE_IP=fail
run_script eth1 192.168.8.1
assert_eq "host fail: pinned" FAIL "$(stat_of pinned-egress)"
assert_has "host fail: reason" "host cannot reach" "$OUT"
assert_eq "host fail: rc" 1 "$RC"

# Container has no connectivity at all: kill-switch proves nothing.
reset; export STUB_CONT_IP=fail
run_script eth1 192.168.8.1
assert_eq "no conn: pinned" FAIL "$(stat_of pinned-egress)"
assert_eq "no conn: kill-switch" SKIP "$(stat_of kill-switch)"

# Kill switch leaks.
reset; export STUB_KS_LEAK=1
run_script eth1 192.168.8.1
assert_eq "leak: kill-switch" FAIL "$(stat_of kill-switch)"
assert_eq "leak: rc" 1 "$RC"

# Blackhole gone after the delete.
reset; export STUB_NO_BLACKHOLE=1
run_script eth1 192.168.8.1
assert_eq "no blackhole: kill-switch" FAIL "$(stat_of kill-switch)"

# Wrong architecture or unknown flag: both facts reported, later checks still run.
reset; export STUB_TOU_RC=1
run_script eth1 192.168.8.1
assert_eq "arch: status" FAIL "$(stat_of arch-image)"
assert_has "arch: last line" "exec format error" "$OUT"
assert_has "arch: image arch" "image architecture: arm64" "$OUT"
assert_has "arch: host arch" "host: $(uname -m)" "$OUT"
assert_eq "arch: later checks still run" "$ALL_NAMES" "$(names)"

# Image pull fails: setup-dependent checks skip.
reset; export STUB_PULL_RC=1
run_script eth1 192.168.8.1
assert_eq "pull: pinned" FAIL "$(stat_of pinned-egress)"
assert_eq "pull: dns" SKIP "$(stat_of dns-pinned)"
assert_eq "pull: kill" SKIP "$(stat_of kill-switch)"

# Refusals exit 2 with empty stdout and change nothing: no container, network,
# route, rule or nft call.
refuses() { # name args...  (env set by the caller)
  local name=$1
  shift
  run_script "$@"
  assert_eq "$name: rc" 2 "$RC"
  assert_eq "$name: stdout empty" "" "$OUT"
  for needle in "podman run" "podman pull" "podman network" "podman rm" "nft" "ip -4"; do
    assert_lacks "$name: no [$needle]" "$needle" "$CALLS"
  done
}
reset; refuses "no args"
reset; refuses "one arg" eth1
reset; refuses "three args" eth1 192.168.8.1 x
reset; refuses "iface injection" 'eth1;touch /tmp/pwned' 192.168.8.1
reset; refuses "iface dash" -eth1 192.168.8.1
reset; refuses "iface too long" abcdefghijklmnop 192.168.8.1
reset; refuses "gateway short" eth1 192.168.8.
reset; refuses "gateway injection" eth1 '192.168.8.1;ls'
reset; refuses "gateway v6" eth1 fe80::1
reset; refuses "gateway octal" eth1 192.168.08.1
reset; export STUB_UID=1000; refuses "not root" eth1 192.168.8.1
reset; export STUB_NO_IFACE=1; refuses "missing iface" eth1 192.168.8.1
reset; export STUB_SVC_STATE=active; refuses "service active" eth1 192.168.8.1
assert_has "service active: says how to proceed" "Stop it first" "$ERR"
# Any state but inactive/failed counts as running: a crash-looping unit shows
# "activating" (auto-restart) and could re-apply its plan over slot 250 mid-run.
for st in activating deactivating reloading maintenance; do
  reset; export STUB_SVC_STATE=$st; refuses "service $st" eth1 192.168.8.1
  assert_has "service $st: names the state" "$st" "$ERR"
done
for st in inactive failed; do
  reset; export STUB_SVC_STATE=$st
  run_script eth1 192.168.8.1
  assert_eq "service $st: runs" 0 "$RC"
done
reset; export STUB_CT_EARNINGS=1; refuses "container active" eth1 192.168.8.1
reset; export EARNINGS_BIN=$T/nope; refuses "no binary" eth1 192.168.8.1
reset; export ECHO_URL='-o/etc/passwd'; refuses "bad echo url" eth1 192.168.8.1

# SPIKE_FORCE lets it run with the service active, with a warning.
reset; export STUB_SVC_STATE=activating SPIKE_FORCE=1
run_script eth1 192.168.8.1
assert_eq "force: rc" 0 "$RC"
assert_has "force: warns" "WARNING" "$ERR"

# The binary is found on PATH, and as ./earnings.
reset; unset EARNINGS_BIN; EXTRA_PATH=$T/withbin
run_script eth1 192.168.8.1
assert_eq "path binary: rc" 0 "$RC"
reset; unset EARNINGS_BIN; mkdir -p "$T/cwd"; cp "$T/withbin/earnings" "$T/cwd/earnings"; RUN_DIR=$T/cwd
run_script eth1 192.168.8.1
assert_eq "./earnings fallback: rc" 0 "$RC"
reset; unset EARNINGS_BIN; run_script eth1 192.168.8.1
assert_eq "no binary anywhere: rc" 2 "$RC"

# SIGTERM mid-run: cleanup runs and the status is 1. Bash handles the signal
# once the running child returns, so the stub only hangs briefly.
reset
rm -rf "$STATE"; mkdir -p "$STATE"; : >"$STATE/calls"
(
  cd "$T/nobin" || exit 99
  export STUB_STATE=$STATE STUB_CALLS=$STATE/calls STUB_HANG=2 PATH="$STUB:$PATH"
  bash "$SCRIPT" eth1 192.168.8.1 </dev/null >"$STATE/out" 2>"$STATE/err" &
  pid=$!
  sleep 1
  kill -TERM "$pid"
  wait "$pid"
  echo $? >"$STATE/rc"
)
assert_eq "sigterm: rc" 1 "$(cat "$STATE/rc")"
assert_eq "sigterm: cleanup ran last" "$EXPECT_CLEANUP" "$(tail -n 5 "$STATE/calls")"
assert_eq "sigterm: no further checks printed" "" "$(cat "$STATE/out")"

# A dead output pipe (ssh dropped under `... 2>&1 | tee spike.log`) must not
# stop the cleanup. run_dead_pipe <both|stderr> <signal|-> args...: the reader
# takes the first byte and exits, so every later write hits a broken pipe.
# "both" sends stdout and stderr into it (the tee shape); "stderr" only stderr.
# With a signal, the script is in its slow first step when the signal arrives
# and handles it afterwards, after the pipe is already dead.
run_dead_pipe() {
  local mode=$1 sig=$2
  shift 2
  rm -rf "$STATE"; mkdir -p "$STATE"; : >"$STATE/calls"
  local fifo=$STATE/pipe
  mkfifo "$fifo"
  head -c 1 <"$fifo" >/dev/null &
  local reader=$!
  (
    cd "$T/nobin" || exit 99
    export STUB_STATE=$STATE STUB_CALLS=$STATE/calls PATH="$STUB:$PATH"
    [[ $sig == - ]] || export STUB_HANG=2
    if [[ $mode == both ]]; then
      bash "$SCRIPT" "$@" </dev/null >"$fifo" 2>&1 &
    else
      bash "$SCRIPT" "$@" </dev/null >"$STATE/out" 2>"$fifo" &
    fi
    pid=$!
    if [[ $sig != - ]]; then
      sleep 1
      kill -"$sig" "$pid"
    fi
    wait "$pid"
    echo $? >"$STATE/rc"
  )
  wait "$reader" 2>/dev/null
  RC=$(cat "$STATE/rc")
  OUT=$(cat "$STATE/out" 2>/dev/null)
  CALLS=$(cat "$STATE/calls")
}
reset
run_dead_pipe both HUP eth1 192.168.8.1
assert_eq "dead pipe, HUP, both fds: rc" 1 "$RC"
assert_eq "dead pipe, HUP, both fds: cleanup ran in order" "$EXPECT_CLEANUP" "$(printf '%s\n' "$CALLS" | tail -n 5)"
run_dead_pipe stderr HUP eth1 192.168.8.1
assert_eq "dead pipe, HUP, stderr: rc" 1 "$RC"
assert_eq "dead pipe, HUP, stderr: cleanup ran in order" "$EXPECT_CLEANUP" "$(printf '%s\n' "$CALLS" | tail -n 5)"
run_dead_pipe stderr - eth1 192.168.8.1
assert_eq "dead pipe from the start, stderr: rc" 0 "$RC"
assert_eq "dead pipe from the start, stderr: all checks ran" 5 "$(printf '%s\n' "$OUT" | grep -cE '^(PASS|FAIL|SKIP) [a-z-]+: ')"
assert_eq "dead pipe from the start, stderr: cleanup ran in order" "$EXPECT_CLEANUP" "$(printf '%s\n' "$CALLS" | tail -n 5)"
run_dead_pipe both - eth1 192.168.8.1
assert_eq "dead pipe from the start, both fds: rc" 0 "$RC"
assert_has "dead pipe from the start, both fds: kill-switch ran" "ip -4 route del default via 192.168.8.1" "$CALLS"
assert_eq "dead pipe from the start, both fds: cleanup ran in order" "$EXPECT_CLEANUP" "$(printf '%s\n' "$CALLS" | tail -n 5)"

printf '%d passed, %d failed\n' "$pass" "$failed"
(( failed == 0 ))
