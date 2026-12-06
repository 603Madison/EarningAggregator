# Pi spike

One script, run once on the Raspberry Pi, to settle the open risks of
per-connection routing before more is built on it:
`scripts/spike/pi-spike.sh`.

**Status: nothing here has been run off the Pi.** The script is syntax-checked
and its control flow is tested against stub commands
(`bash scripts/spike/pi-spike_test.sh`), but it has never touched a real
uplink, podman or nft. The first run on the Pi is also the first real test of
the script itself.

## Before you run

- **Stop the service first** (`sudo systemctl stop earnings`, or stop its
  container). The routing plan the script applies deletes the ip rules and
  flushes the routing tables of every slot (1..250) and replaces the nft table
  `ip earnings`, so a running service would lose its rules. The script refuses
  to start if the `earnings` unit is in any state other than `inactive` or
  `failed` (so `activating`, which a crash-looping unit shows, also counts) or
  a container named `earnings` is running, unless `SPIKE_FORCE=1` is set; then
  it removes those rules too.
- Needs root, `podman`, `ip`, `nft`, `curl` and `timeout`. `tcpdump` is
  optional (`dns-pinned` is skipped without it).
- Build the binary: `go build -o earnings ./cmd/earnings` (on another machine:
  `GOOS=linux GOARCH=arm64 go build -o earnings ./cmd/earnings`, then copy it).
- Pick the uplink to test: `ip route show default` lists `default via
  <gateway> dev <iface>`. It must have working internet.

## Usage

```
sudo scripts/spike/pi-spike.sh <iface> <gateway>
sudo EARNINGS_BIN=./earnings scripts/spike/pi-spike.sh eth1 192.168.8.1 2>spike.log
```

| Variable | Default | Meaning |
| --- | --- | --- |
| `EARNINGS_BIN` | `earnings` on PATH, else `./earnings` | the binary that prints the plan |
| `ECHO_URL` | `https://api.ipify.org` | IP echo URL; must return the bare IPv4 address |
| `SPIKE_FORCE` | unset | `1` starts even if the service looks running |

`<iface>` must match `^[A-Za-z0-9_][A-Za-z0-9._-]{0,14}$` and `<gateway>` must
be a dotted IPv4 address, or the script exits 2 before touching anything.

Before changing anything it prints what it will touch and, on a terminal,
waits for Enter. In short: podman network `ea-spike` (`10.89.250.0/24`) and
container `ea-spike-curl`; ip rule priority `10250` and routing table `350`
(slot 250); the nft table `ip earnings`, which it deletes at the end; and,
through the plan, rules 10001..10250, tables 101..350 and
`net.ipv4.ip_forward=1` (left on).

On any exit, including Ctrl-C, a hangup and a dead `2>&1 | tee spike.log`
pipe, it removes, in this order and ignoring failures: the container, the
network, rule 10250, table 350 and the nft table `ip earnings`. After a power
cut mid-run, run it again: it clears leftovers first.

Output on stdout is exactly one line per check, in this order:

```
PASS|FAIL|SKIP <name>: <detail>
```

Everything else goes to stderr. The exit status is 1 if any line is `FAIL`,
else 0 (2 if it refused to start).

## The checks

**1. `arch-image`** runs `podman run --rm docker.io/honeygain/honeygain
-tou-get` (fully qualified, because the script closes stdin and podman could
not ask which registry to use). PASS proves the image runs on this CPU and knows that flag. On FAIL the line
carries the last line of output, the image architecture and `uname -m`:

- image `amd64` on an `aarch64` host, or `exec format error`: the image is not
  built for the Pi, and the Honeygain provider will not run here as is. Stop
  and record it.
- architectures match: it is not an architecture problem. Either the image
  does not know `-tou-get` (the flag changed) or it could not be pulled
  (network, registry, short-name resolution). Read the last line.

**2. `pinned-egress`** creates the throwaway network, applies the plan from
`earnings plan --slot 250 --iface <iface> --gateway <gateway>`, and compares
the public IP seen by a `curlimages/curl` container with the IP seen by the
host through `curl --interface <iface>`. PASS proves the container leaves by
the chosen uplink. The detail also shows the host's default-route IP.

- Both IPs equal but the note says the default route shows the same IP: it
  passed, but the check could not tell the lines apart. Run it again with a
  different uplink as `<iface>`.
- Container IP differs from the host's: the container leaves by another line.
  Inspect `ip rule`, `ip route show table 350` and `nft list table ip
  earnings`; the plan is not taking effect.
- "host cannot reach ... through <iface>": the host side failed, not the
  container. `curl --interface` needs a route out of that interface in the
  main table; fix that before judging the container.
- Plan or network errors are shown as the reason; the checks that depend on
  the setup are then SKIP.

**3. `dns-pinned`** starts `tcpdump -i <iface> -nn port 53`, has the container
look up a unique name (`ea-spike-<number>.invalid`) using `--dns 1.1.1.1 --dns
9.9.9.9`, and looks for that name in the capture. This is the idea of
`tcpdump -i <iface> -c1 port 53`, but the unique name stops the host's own
lookups from being mistaken for the container's. PASS proves the container's
lookups leave by the same line. SKIP without `tcpdump`
(`sudo apt install tcpdump`). FAIL: lookups leave elsewhere or not at all;
the per-connection resolver design needs another look.

**4. `kill-switch`** deletes only the real default route in table 350
(`ip -4 route del default via <gateway> dev <iface> metric 10 table 350`),
then repeats the container request with `--max-time 10`. PASS: the request
fails and the blackhole route is still in table 350, so a downed line drops
traffic instead of using another line. FAIL: the request still succeeds
(traffic found another way out: the "never leaves through another line" rule
does not hold, fix before real use) or the blackhole route is gone. SKIP if no
container request had worked earlier.

**5. `earnings-api`** is always SKIP. Check by hand whether Honeygain's
dashboard or account settings offer a balance a script can read read-only (an
official API, a token or an export). Note what it would need (password, token,
scope). The earnings tile appears only where this is supported, so a "no" is a
fine answer.

## Results template

Copy to `docs/spike-results.md` and fill in one row per check per run.

```
# Spike results

| Date | Device | Check | Result | Notes |
| --- | --- | --- | --- | --- |
| YYYY-MM-DD | Pi 4, OS version, uplink | arch-image | PASS/FAIL/SKIP | |
| YYYY-MM-DD | Pi 4, OS version, uplink | pinned-egress | PASS/FAIL/SKIP | |
| YYYY-MM-DD | Pi 4, OS version, uplink | dns-pinned | PASS/FAIL/SKIP | |
| YYYY-MM-DD | Pi 4, OS version, uplink | kill-switch | PASS/FAIL/SKIP | |
| YYYY-MM-DD | Pi 4, OS version, uplink | earnings-api | SKIP | what you found by hand |
```

## Limits

It tests one uplink at a time, as slot 250. Run it once per uplink.
