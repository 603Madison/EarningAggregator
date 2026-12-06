#!/usr/bin/env bash
# pi-spike.sh: one-shot check of the open routing risks, to be run once on the
# Raspberry Pi. See docs/spike.md for what each check proves.
#
#   sudo scripts/spike/pi-spike.sh <iface> <gateway>
#
# Stop the earnings service first. The routing plan it applies also deletes
# the rules of every slot and the nft table "ip earnings".
#
# Output: one line per check on stdout, exactly
#   PASS|FAIL|SKIP <name>: <detail>
# in the order arch-image, pinned-egress, dns-pinned, kill-switch, earnings-api.
# Everything else (notice, progress, command output) goes to stderr.
# Exit status: 1 if any check printed FAIL, else 0; 2 if it refused to start.
#
# Environment:
#   EARNINGS_BIN  path to the earnings binary (default: earnings on PATH, else ./earnings)
#   ECHO_URL      IP echo URL (default https://api.ipify.org)
#   SPIKE_FORCE=1 start even if the earnings service looks active
#
# This script has not been run against real uplinks by its author.

set -u
export LC_ALL=C

readonly SPIKE_SLOT=250
readonly SPIKE_NET=ea-spike
readonly SPIKE_CT=ea-spike-curl
readonly SPIKE_SUBNET=10.89.250.0/24
readonly SPIKE_TABLE=350
readonly SPIKE_PRIO=10250
readonly HONEYGAIN_IMAGE=docker.io/honeygain/honeygain
readonly CURL_IMAGE=docker.io/curlimages/curl

ECHO_URL=${ECHO_URL:-https://api.ipify.org}

IFACE=""
GATEWAY=""
EARNINGS=""
WORKDIR=""
TCPDUMP_PID=""
FAILS=0
SETUP_OK=0         # network created and plan applied
CONTAINER_REACHED=0 # a container request returned a public IP
FETCH_IP=""
FETCH_ERR=""
CAP_OUT=""
CAP_RC=0

# ---------------------------------------------------------------- helpers

# A dead stderr (a closed `| tee`) must never stop the script: SIGPIPE is
# ignored once cleanup is armed, and a failed write is not an error.
log() { printf 'pi-spike: %s\n' "$*" >&2 || true; }

die() {
  log "$*"
  exit 2
}

usage() {
  cat >&2 <<'EOF'
usage: sudo scripts/spike/pi-spike.sh <iface> <gateway>

  <iface>    uplink interface to test, for example eth1
  <gateway>  its IPv4 gateway, for example 192.168.8.1
             (see: ip route show default)

Stop the earnings service first. Environment: EARNINGS_BIN, ECHO_URL, SPIKE_FORCE=1.
See docs/spike.md.
EOF
}

# Same shape the earnings plan accepts: nothing else may reach ip or nft.
valid_iface() {
  local re='^[A-Za-z0-9_][A-Za-z0-9._-]{0,14}$'
  [[ ${1-} =~ $re ]]
}

# Dotted IPv4, each octet 0..255 with no leading zeros.
valid_ipv4() {
  local re='^(0|[1-9][0-9]{0,2})\.(0|[1-9][0-9]{0,2})\.(0|[1-9][0-9]{0,2})\.(0|[1-9][0-9]{0,2})$'
  local o
  [[ ${1-} =~ $re ]] || return 1
  for o in "${BASH_REMATCH[@]:1}"; do
    (( o <= 255 )) || return 1
  done
}

valid_url() {
  local re='^https?://[^[:space:]]+$'
  [[ ${1-} =~ $re ]]
}

# One printable line, at most 300 characters.
oneline() { printf '%s' "$*" | tr -c '[:print:]' ' ' | cut -c1-300; }

# Last non-blank line of $1, or "(no output)".
last_line() {
  local l
  l=$(printf '%s\n' "$1" | grep -v '^[[:space:]]*$' | tail -n 1)
  printf '%s\n' "${l:-(no output)}"
}

# emit PASS|FAIL|SKIP <name> <detail...>: the only thing written to stdout.
emit() {
  local status=$1 name=$2
  shift 2
  printf '%s %s: %s\n' "$status" "$name" "$(oneline "$*")"
  if [[ $status == FAIL ]]; then FAILS=$((FAILS + 1)); fi
  return 0
}

# run_capture <seconds> <command...>: stdin closed, time limited; combined
# output in CAP_OUT, exit status in CAP_RC (124 means timed out).
run_capture() {
  local secs=$1
  shift
  CAP_OUT=$(timeout --foreground "$secs" "$@" 2>&1 </dev/null)
  CAP_RC=$?
}

# fetch_ip <command...>: the command must print the public IP. On success sets
# FETCH_IP; on failure sets FETCH_ERR (the reason) and returns 1.
fetch_ip() {
  local out rc err
  FETCH_IP=""
  FETCH_ERR=""
  out=$("$@" 2>"$WORKDIR/fetch.err" </dev/null)
  rc=$?
  err=$(tr '\n' ' ' <"$WORKDIR/fetch.err" | cut -c1-200)
  if (( rc != 0 )); then
    FETCH_ERR="exit $rc${err:+, $err}"
    return 1
  fi
  out=${out//[[:space:]]/}
  if valid_ipv4 "$out"; then
    FETCH_IP=$out
    return 0
  fi
  FETCH_ERR="reply is not an IPv4 address: $(oneline "${out:0:40}")"
  return 1
}

# curl_in_container <command...>: runs the command in a throwaway container on
# the ea-spike network, with its own resolvers so lookups leave by the same line.
curl_in_container() {
  timeout --foreground 20 podman rm -f "$SPIKE_CT" >/dev/null 2>&1 || true
  timeout --foreground 60 podman run --rm --name "$SPIKE_CT" --network "$SPIKE_NET" \
    --dns 1.1.1.1 --dns 9.9.9.9 "$CURL_IMAGE" "$@"
}

resolve_earnings() {
  local c
  if [[ -n ${EARNINGS_BIN-} ]]; then
    c=$EARNINGS_BIN
  elif c=$(command -v earnings 2>/dev/null) && [[ -n $c ]]; then
    :
  else
    c=./earnings
  fi
  if [[ $c != */* ]]; then
    c=$(command -v -- "$c" 2>/dev/null) || return 1
  fi
  [[ -f $c && -x $c ]] || return 1
  printf '%s\n' "$c"
}

# Prints why and returns 0 if the earnings service or container is running.
# Any unit state except inactive, failed or not found counts as running: a
# crash-looping unit shows "activating" (auto-restart) and could re-apply its
# plan over slot 250 in the middle of the run.
service_running() {
  local state=""
  if command -v systemctl >/dev/null 2>&1; then
    state=$(systemctl is-active earnings 2>/dev/null)
    case $state in
      "" | inactive | failed | unknown | not-found) ;;
      *)
        echo "the systemd unit 'earnings' is $(oneline "$state")"
        return 0
        ;;
    esac
  fi
  if podman ps --format '{{.Names}}' 2>/dev/null | grep -qx earnings; then
    echo "the container 'earnings' is running"
    return 0
  fi
  return 1
}

# ---------------------------------------------------------------- cleanup

# Each step ignores failure, so this is safe to run any number of times.
cleanup_net() {
  timeout -k 5 60 podman rm -f "$SPIKE_CT" >/dev/null 2>&1 || true
  timeout -k 5 60 podman network rm -f "$SPIKE_NET" >/dev/null 2>&1 || true
  ip -4 rule del priority "$SPIKE_PRIO" >/dev/null 2>&1 || true
  ip -4 route flush table "$SPIKE_TABLE" >/dev/null 2>&1 || true
  nft delete table ip earnings >/dev/null 2>&1 || true
}

stop_tcpdump() {
  [[ -n $TCPDUMP_PID ]] || return 0
  kill "$TCPDUMP_PID" 2>/dev/null || true
  wait "$TCPDUMP_PID" 2>/dev/null || true
  TCPDUMP_PID=""
}

cleanup() {
  stop_tcpdump
  cleanup_net
  if [[ -n $WORKDIR && -d $WORKDIR ]]; then rm -rf -- "$WORKDIR"; fi
  log "cleanup done: container $SPIKE_CT, network $SPIKE_NET, rule $SPIKE_PRIO, table $SPIKE_TABLE, nft table ip earnings"
  return 0
}

# finish <status>: runs cleanup once (not interruptible), then exits. PIPE is
# ignored too: if the terminal or a `| tee` is gone, no write may kill the
# script before the removal steps have run.
finish() {
  local rc=$1
  trap '' INT TERM HUP PIPE
  trap - EXIT
  cleanup
  exit "$rc"
}

# ----------------------------------------------------------------- checks

check_arch_image() {
  local arch machine
  run_capture 600 podman run --rm "$HONEYGAIN_IMAGE" -tou-get
  machine=$(uname -m)
  if (( CAP_RC == 0 )); then
    emit PASS arch-image "$HONEYGAIN_IMAGE -tou-get exited 0 on $machine"
    return
  fi
  printf '%s\n' "$CAP_OUT" >&2
  arch=$(podman image inspect "$HONEYGAIN_IMAGE" --format '{{.Architecture}}' 2>/dev/null | head -n 1)
  local why="exit $CAP_RC"
  if (( CAP_RC == 124 )); then why="timed out"; fi
  emit FAIL arch-image "$why: $(last_line "$CAP_OUT"); image architecture: ${arch:-unknown}; host: $machine"
}

check_pinned_egress() {
  local host_if_ip="" host_if_err="" host_def_ip="" note=""

  # The host side does not depend on the plan, so measure it first.
  if fetch_ip curl -4 -sS --noproxy '*' --max-time 15 --interface "if!$IFACE" "$ECHO_URL"; then
    host_if_ip=$FETCH_IP
  else
    host_if_err=$FETCH_ERR
    log "host request through $IFACE failed: $host_if_err"
  fi
  if fetch_ip curl -4 -sS --noproxy '*' --max-time 15 "$ECHO_URL"; then
    host_def_ip=$FETCH_IP
  else
    log "host request through the default route failed: $FETCH_ERR"
  fi

  run_capture 600 podman pull -q "$CURL_IMAGE"
  if (( CAP_RC != 0 )); then
    printf '%s\n' "$CAP_OUT" >&2
    emit FAIL pinned-egress "cannot pull $CURL_IMAGE: $(last_line "$CAP_OUT")"
    return
  fi
  run_capture 60 podman network create --subnet "$SPIKE_SUBNET" --disable-dns "$SPIKE_NET"
  if (( CAP_RC != 0 )); then
    printf '%s\n' "$CAP_OUT" >&2
    emit FAIL pinned-egress "cannot create network $SPIKE_NET: $(last_line "$CAP_OUT")"
    return
  fi
  if ! "$EARNINGS" plan --slot "$SPIKE_SLOT" --iface "$IFACE" --gateway "$GATEWAY" \
    >"$WORKDIR/plan.sh" 2>"$WORKDIR/plan.err"; then
    cat "$WORKDIR/plan.err" >&2
    emit FAIL pinned-egress "earnings plan failed: $(last_line "$(cat "$WORKDIR/plan.err")")"
    return
  fi
  log "applying the routing plan for slot $SPIKE_SLOT on $IFACE via $GATEWAY"
  run_capture 60 bash "$WORKDIR/plan.sh"
  printf '%s\n' "$CAP_OUT" >&2
  if (( CAP_RC != 0 )); then
    emit FAIL pinned-egress "applying the plan failed (exit $CAP_RC): $(last_line "$CAP_OUT")"
    return
  fi
  SETUP_OK=1

  if ! fetch_ip curl_in_container curl -4 -sS --noproxy '*' --max-time 15 "$ECHO_URL"; then
    log "container request failed: $FETCH_ERR"
    emit FAIL pinned-egress "container request failed: $FETCH_ERR (host via $IFACE: ${host_if_ip:-${host_if_err:-none}})"
    return
  fi
  local cont_ip=$FETCH_IP
  CONTAINER_REACHED=1

  if [[ -z $host_if_ip ]]; then
    emit FAIL pinned-egress "host cannot reach $ECHO_URL through $IFACE ($host_if_err); container saw $cont_ip"
    return
  fi
  if [[ $cont_ip != "$host_if_ip" ]]; then
    emit FAIL pinned-egress "container shows $cont_ip, host through $IFACE shows $host_if_ip"
    return
  fi
  if [[ -z $host_def_ip ]]; then
    note=""
  elif [[ $host_def_ip == "$cont_ip" ]]; then
    note="; host default route shows the same IP, so this check cannot tell the lines apart"
  else
    note="; host default route shows $host_def_ip, so the lines are distinguishable"
  fi
  emit PASS pinned-egress "container and host through $IFACE both show $cont_ip$note"
}

check_dns_pinned() {
  local label out rc listening=0 i
  if ! command -v tcpdump >/dev/null 2>&1; then
    emit SKIP dns-pinned "tcpdump is not installed"
    return
  fi
  if (( ! SETUP_OK )); then
    emit SKIP dns-pinned "the pinned-egress setup did not complete"
    return
  fi
  # A unique name that only the container looks up, so the host's own lookups
  # cannot be mistaken for it.
  label="ea-spike-${RANDOM}${RANDOM}.invalid"
  : >"$WORKDIR/dns.out"
  : >"$WORKDIR/dns.err"
  timeout 40 tcpdump -i "$IFACE" -nn -l -p 'port 53' >"$WORKDIR/dns.out" 2>"$WORKDIR/dns.err" &
  TCPDUMP_PID=$!
  for i in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19 20 21 22 23 24 25; do
    if grep -q 'listening on' "$WORKDIR/dns.err"; then listening=1; break; fi
    sleep 0.2
  done
  if (( ! listening )); then
    out=$(last_line "$(cat "$WORKDIR/dns.err")")
    stop_tcpdump
    emit SKIP dns-pinned "tcpdump did not start on $IFACE: $out"
    return
  fi
  # The lookup is expected to end in a curl error (.invalid never resolves);
  # only a container that did not run at all (124..127) makes the check moot.
  out=$(curl_in_container curl -4 -sS --noproxy '*' --max-time 10 -o /dev/null "http://$label/" 2>&1 </dev/null)
  rc=$?
  sleep 1
  stop_tcpdump
  if (( rc == 124 || rc == 125 || rc == 126 || rc == 127 )); then
    printf '%s\n' "$out" >&2
    emit SKIP dns-pinned "the container did not run (exit $rc): $(last_line "$out")"
    return
  fi
  if grep -qF "$label" "$WORKDIR/dns.out"; then
    emit PASS dns-pinned "lookup of $label from the container (resolvers 1.1.1.1, 9.9.9.9) seen on $IFACE"
  else
    emit FAIL dns-pinned "lookup of $label from the container not seen on $IFACE"
  fi
}

check_kill_switch() {
  local out rc err
  if (( ! CONTAINER_REACHED )); then
    emit SKIP kill-switch "no container request succeeded before, so a failing request would prove nothing"
    return
  fi
  if ! ip -4 route del default via "$GATEWAY" dev "$IFACE" metric 10 table "$SPIKE_TABLE" \
    >/dev/null 2>"$WORKDIR/ip.err"; then
    emit FAIL kill-switch "could not delete the real default route from table $SPIKE_TABLE: $(last_line "$(cat "$WORKDIR/ip.err")")"
    return
  fi
  out=$(curl_in_container curl -4 -sS --noproxy '*' --max-time 10 "$ECHO_URL" 2>"$WORKDIR/ks.err" </dev/null)
  rc=$?
  err=$(last_line "$(cat "$WORKDIR/ks.err")")
  if (( rc == 0 )); then
    emit FAIL kill-switch "request still succeeded after the default route was deleted: $(oneline "${out:0:60}")"
    return
  fi
  if (( rc == 124 || rc == 125 || rc == 126 || rc == 127 )); then
    emit FAIL kill-switch "inconclusive, the container did not run (exit $rc): $err"
    return
  fi
  if ! ip -4 route show table "$SPIKE_TABLE" 2>/dev/null | grep -q 'blackhole default'; then
    emit FAIL kill-switch "request failed (exit $rc) but the blackhole route is no longer in table $SPIKE_TABLE"
    return
  fi
  emit PASS kill-switch "request failed (exit $rc) after the default route was deleted, blackhole route still in table $SPIKE_TABLE"
}

check_earnings_api() {
  emit SKIP earnings-api "check by hand: does Honeygain's dashboard offer a balance a script can read read-only (an API, token or export)? Record the answer in docs/spike-results.md"
}

# ------------------------------------------------------------------- main

print_notice() {
  cat >&2 <<EOF

pi-spike will change this machine's network configuration until it exits:
  - podman network $SPIKE_NET ($SPIKE_SUBNET) and container $SPIKE_CT: created, removed on exit
  - ip rule priority $SPIKE_PRIO and routing table $SPIKE_TABLE (slot $SPIKE_SLOT): created via $GATEWAY on $IFACE,
    removed on exit; the kill-switch check deletes the default route in table $SPIKE_TABLE
  - nft table "ip earnings": REPLACED, and DELETED on exit
  - the plan script also deletes ip rules 10001..10250, flushes routing tables 101..350,
    and sets net.ipv4.ip_forward=1 (left on)
  - leftovers of the names above from an earlier run are removed first
The earnings service must be stopped: its rules, routes and nft table are removed too.

EOF
}

main() {
  local why

  if [[ ${1-} == -h || ${1-} == --help ]]; then
    usage
    exit 0
  fi
  if (( $# != 2 )); then
    usage
    exit 2
  fi
  IFACE=$1
  GATEWAY=$2
  valid_iface "$IFACE" || die "invalid interface name: '$(oneline "$IFACE")' (allowed: ^[A-Za-z0-9_][A-Za-z0-9._-]{0,14}\$)"
  valid_ipv4 "$GATEWAY" || die "invalid gateway: '$(oneline "$GATEWAY")' (need a dotted IPv4 address, for example 192.168.8.1)"
  valid_url "$ECHO_URL" || die "ECHO_URL must start with http:// or https:// and contain no spaces"

  local missing="" t
  for t in podman ip nft curl timeout id mktemp uname; do
    command -v "$t" >/dev/null 2>&1 || missing="$missing $t"
  done
  [[ -z $missing ]] || die "missing required commands:$missing"

  [[ $(id -u) == 0 ]] || die "run as root: sudo scripts/spike/pi-spike.sh $IFACE $GATEWAY"
  EARNINGS=$(resolve_earnings) || die "no executable earnings binary: set EARNINGS_BIN, put earnings on PATH, or build ./earnings (go build -o earnings ./cmd/earnings)"
  ip link show dev "$IFACE" >/dev/null 2>&1 || die "interface $IFACE does not exist (see: ip -br link)"

  if why=$(service_running); then
    if [[ ${SPIKE_FORCE-} == 1 ]]; then
      log "WARNING: $why; continuing because SPIKE_FORCE=1. Its rules and nft table will be removed."
    else
      die "$why. Stop it first (sudo systemctl stop earnings), or set SPIKE_FORCE=1."
    fi
  fi

  print_notice
  if [[ -t 0 ]]; then
    read -r -p "Press Enter to continue, Ctrl-C to abort. " _ || die "aborted"
  fi

  WORKDIR=$(mktemp -d "${TMPDIR:-/tmp}/pi-spike.XXXXXX") || die "cannot create a temporary directory"
  trap '' PIPE
  trap 'finish $?' EXIT
  trap 'finish 1' INT TERM HUP
  cleanup_net

  check_arch_image
  check_pinned_egress
  check_dns_pinned
  check_kill_switch
  check_earnings_api

  exit $(( FAILS > 0 ? 1 : 0 ))
}

if [[ ${BASH_SOURCE[0]} == "$0" ]]; then
  main "$@"
fi
