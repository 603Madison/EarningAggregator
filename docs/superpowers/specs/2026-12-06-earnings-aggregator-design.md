# Earnings Aggregator: design

Working title. Status: draft for approval. Mockups (private page, direction A is the one chosen):
https://claude.ai/artifact/6pz4aPhqv5cNRY5cA91f2S

## Intent

One app, on one device, that runs passive bandwidth-sharing clients once per internet connection and
manages them from one clean dashboard. The owner has three home connections (Starlink over Wi-Fi,
cellular on an ethernet VLAN, fiber on an ethernet VLAN) and today would need three VMs, one per
line. Each connection added to the app becomes its own device on every provider that uses it.
Honeygain is first; the app is built so more providers slot in.

## Goals

- Add, pause and remove connections. Each connection has its own device on each provider enabled
  for it, and each device's traffic leaves only through its own line, so each shows a different
  public IP to the provider.
- Honeygain support first, behind a provider interface that later providers implement.
- Runs on a Raspberry Pi 4 (arm64), under Podman, as a container. It also runs natively on Linux
  as the same binary under systemd.
- A clean dashboard in the SuperAwesomeMagical family's look (Lexend, Aurora palette, light and
  dark), following mockup A.
- Survives reboots and link drops on its own, with no one logged in.

## Non-goals (v1)

- Windows. The long-term reason to want it is that Honeygain's Windows client takes part in its
  content-delivery feature and the Linux client does not. The code keeps a seam for it (see
  "Uplink driver"), but v1 ships nothing for Windows.
- Other providers, or any provider's earnings beyond what Honeygain offers.
- Creating VLAN interfaces, joining Wi-Fi networks or setting addresses. The OS does that; the
  app discovers what is up.
- Multiple machines or remote sites.

## Anti-goals

- Anything that makes one line look like several: no VPN, proxy or tunnel uplinks. Honeygain allows
  one active device per IP or network and says VPNs and datacenter IPs risk suspension. A
  "connection" is only ever a real, separate line.
- Two devices ever leaving through the same line. If a connection's link is down, its client's
  traffic is dropped, never sent out another line.
- Accepting a provider's terms for the owner without their say-so.

## Constraints

- Hardware: Raspberry Pi 4, arm64, modest RAM. Everything must be light. No JVM.
- Honeygain's Linux client is its container image, run as
  `honeygain/honeygain -tou-accept -email <e> -pass <p> -device <name>`. It has no proxy option,
  so pinning has to happen in the network, not in the client. Its arm64 support is assumed and is
  the first thing to confirm (see Risks).
- The owner's other apps ship as a Containerfile, a compose file and a Podman Quadlet. This one
  does the same.

## Confirmed by the owner

- The device is a Raspberry Pi 4. Its OS already brings up `eth0.20`, `eth0.30` (VLANs on the
  trunk port) and `wlan0` (Starlink) with addresses; the app only discovers them.
- Rootful Podman (a system-wide Quadlet) or a root systemd service is acceptable.
- Linux first; Windows later, mainly for Honeygain's content-delivery participation.
- Direction A of the mockups is the look.

## Approaches considered

1. **Kernel routing, per-connection container network (chosen).** Each connection gets its own
   Podman network; the manager adds a routing rule and NAT so that network leaves only through
   that connection's interface. Fast, no extra hop, works for Wi-Fi and VLANs alike. Needs root
   network rights.
2. **Egress proxy plus sidecar.** The manager listens per connection and sends traffic out bound to
   one adapter; each client container gets a sidecar that funnels its traffic there. Works on
   Windows too; more moving parts and an extra hop. Kept as the likely Windows driver later.
3. **One VM per connection, automated.** The owner's setup today with a nicer UI. Rejected: it
   defeats "one app on one device".

## Design

### Shape

A single Go service (static binary, built for arm64, amd64 and later Windows) with an embedded web
UI (React, Vite, TypeScript, like the owner's other apps). State in SQLite. It drives the
container engine through its Docker-compatible API socket, so Podman and Docker both work.

Language is my call: Go gives a small static binary, good netlink and container-API libraries, and
easy cross-builds for the Windows future. The owner's servers are Kotlin; a JVM is a poor fit for
a Pi 4.

### Parts

- **Connection:** name, interface (for example `eth0.20`, `wlan0`), enabled flag, plus what the
  manager assigns: a container subnet and a routing-table number. Gateway comes from the
  interface's current default route, with an override field for static setups.
- **Provider and account:** one Honeygain account for all devices. Email and password are sealed
  at rest with a key file in the data folder. The UI shows Honeygain's terms and requires a
  tick before the first start.
- **Device:** one per (connection, provider): a device name (default `pi-<connection>`), a wanted
  state (running or paused) and the container that implements it.
- **Provider interface:** how to build the container for a device, how to read its health, and
  optionally its earnings. Honeygain implements it; the UI renders any provider generically.
- **Uplink driver (Linux):** for each connection, a bridge network with DNS disabled and the
  connection's resolvers passed to containers directly (so lookups also leave by that line), IPv4
  only; a policy rule from that subnet to its own routing table; that table's default route via
  the connection's gateway, with a blackhole default when the link is down; and masquerade out
  of that interface. Written as a pure "plan" function (connections in, commands out) that is unit
  tested and has a dry-run mode, with a thin layer that applies the plan through netlink and
  nftables. The driver sits behind an interface so a Windows driver can replace it.
- **Reconciler:** compares the wanted state in the database with the real containers and rules,
  every few seconds and on link events, and fixes the difference. Idempotent, so reboots and
  crashes are not special cases.
- **Public IP check:** per connection, a request bound to that interface to a configurable echo
  URL. Records the IP, flags two connections that share one (and does not start the later device),
  and feeds the dashboard. The default echo service is my call; it is a setting.

### States a connection can show

Online, Starting, Paused (by the owner), Offline (link down, client blocked), Needs attention
(shares an IP, no gateway, or the client keeps crashing). Always a word, never colour alone.

### UI (mockup A)

Sidebar: Dashboard, Providers, Activity, Settings. (Mockup A also lists Connections; I fold that
into the Dashboard since the cards already are the connections.) Dashboard: a hero with the
day's total and a 7-day bar strip, then one card per connection with interface, public IP,
latency, and a row per provider with an on/off switch, then "Add another connection". The add
flow is mockup C: name, pick a detected interface (ones in use are greyed out), the public-IP check
result, and which providers run on it with an editable device name. Providers: Honeygain account,
terms tick, device list. Activity: a plain event list. Settings: theme and palette (Aurora, Violet,
Ocean, Ember as in the owner's other apps), IP-check URL, password.

The hero's earnings figure depends on Honeygain exposing a usable, read-only balance. If it does
not, the hero shows devices and uptime instead and the earnings tile is hidden. Settled in the
first spike.

### Security

First visit sets one admin password; every page and API needs a login. The UI listens on the LAN
port and expects HTTPS from a reverse proxy if exposed further. Provider secrets are never sent
back to the browser. No outbound calls other than the container engine, provider images, the
provider's own endpoints and the IP-echo URL.

### Packaging and running

- Multi-arch container image (arm64 and amd64), a Containerfile, a compose file and a Quadlet.
- It needs host networking, the `NET_ADMIN` and `NET_RAW` capabilities and the engine socket, so it
  runs as a system-wide (rootful) Podman service, or natively as a root systemd service. Rootless
  Podman cannot change host routing.
- Docs show how to bring up the three links with the OS's own tools (VLANs on one trunk port,
  Wi-Fi for Starlink); the app only discovers them.

## Done means

On the Pi: three connections added in the UI, three Honeygain devices appearing on the owner's
Honeygain dashboard with three different public IPs; unplugging one line stops only that device
and leaks nothing through the others; a reboot brings everything back untouched.

## Risks to settle first (a short spike on the Pi)

1. The Honeygain image runs on arm64.
2. A client in a pinned network earns normally and all of its traffic (TCP, UDP, DNS) exits by
   its own line, including Starlink over Wi-Fi.
3. Whether Honeygain offers a read-only balance the app can use.
4. Carrier-grade NAT on Starlink and cellular may lower or block earnings or trip Honeygain's
   per-IP checks. That is a fact about those lines, not something the app can fix; it is why the
   dashboard shows each public IP.

## Testing

Unit tests for the plan generator, provider command building, state transitions and the
reconciler (against a fake engine). Component tests for the API. Real routing is verified on the
Pi by the owner; the build environment has no real uplinks, so this design does not claim it is
tested elsewhere.

## Left to the builder

Subnet and routing-table numbering; nftables versus iptables-nft (prefer nftables); how often the
reconciler runs and its backoff; container memory limits for the Pi; image update policy (default:
pull on start, with a manual "update" button); log retention; the exact echo-URL default;
license and project name (none chosen).
