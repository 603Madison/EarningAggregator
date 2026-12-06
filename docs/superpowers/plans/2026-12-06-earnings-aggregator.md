# Earnings Aggregator Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** One service on a Raspberry Pi 4 that runs Honeygain once per internet connection, each device leaving only through its own line, managed from a clean web dashboard.

**Architecture:** A Go service reconciles wanted state (SQLite) against reality: it applies per-connection routing and NAT with `ip` and `nft`, then runs one provider container per (connection, provider) through the engine's Docker-compatible socket. The route-and-NAT plan is a pure function that is unit tested. An embedded React UI follows mockup A.

**Tech Stack:** Go 1.24 (CGO off), `modernc.org/sqlite`, `golang.org/x/crypto` (argon2id); React 19, Vite, TypeScript, Vitest, Testing Library, `@fontsource/lexend`, `react-router-dom`, `lucide-react`.

**Spec:** `docs/superpowers/specs/2026-12-06-earnings-aggregator-design.md` (mockups: https://claude.ai/artifact/6pz4aPhqv5cNRY5cA91f2S, direction A, with C as the add flow)

## Global Constraints

- Hardware is a Raspberry Pi 4 (arm64, modest RAM): everything light, no JVM. Build linux/arm64 and linux/amd64; no Windows code in v1.
- Honeygain runs as `honeygain/honeygain -tou-accept -email <e> -pass <p> -device <name>`. It has no proxy option, so pinning happens in the network.
- No VPN, proxy or tunnel uplinks, ever. A device never leaves through another line: link down means its traffic is dropped.
- Per-connection container network: bridge, IPv4 only, resolvers passed to containers directly so lookups leave by the same line.
- Never accept a provider's terms for the owner: an explicit tick is required before the first start.
- Runs as rootful Podman (system-wide Quadlet) or a root systemd service, with host networking, `NET_ADMIN`, `NET_RAW` and the engine socket.
- Provider secrets are sealed at rest with a key file in the data folder and never sent back to the browser.
- First visit sets one admin password; every page and API except health and setup needs a login.
- Outbound calls only to: the container engine, provider images and endpoints, and the IP-echo URL (a setting).
- Connection states are exactly: Online, Starting, Paused, Offline, Needs attention. Always shown as a word, never colour alone.
- Look: Lexend, Aurora palette (plus Violet, Ocean, Ember), light and dark, as in the owner's other apps.
- No LICENSE file and no final project name yet; the working title is "Earnings Aggregator".
- Never claim real routing is tested off the Pi; the build environment has no uplinks.
- Module path `github.com/603madison/earningaggregator`; binary `earnings`; verify with `go vet ./... && go test ./...` and, for `web/`, `npm test -- --run && npm run build`.

## Review Focus

1. **Reboot or crash restart:** containers that start before the rules exist must not reach the internet by the default route. Pinned by Task 7 (restart policy `no`) and Task 10 (plan applied before any container; nothing started if Apply fails).
2. **Gateway changes or vanishes** (DHCP renewal, Starlink Wi-Fi reconnect): the route follows the new gateway; with none, only the blackhole remains. Tasks 4 and 10.
3. **A saved interface disappears** (modem unplugged, VLAN removed): shown Offline, nothing started, no crash. Tasks 5 and 10.
4. **Odd names and passwords:** device names with spaces, unicode or 200 characters are refused clearly; a password with spaces, quotes or a leading dash reaches the client as one intact argument; an interface name never reaches `ip` or `nft` text unvalidated. Tasks 2, 4 and 8.
5. **IP echo answers with HTML, an error, nothing or times out:** the IP stays unknown, is never a duplicate, and never starts or stops a device. Tasks 9 and 10.

---

### Task 1: Skeleton, config, CI

**Files:**
- Create: `go.mod`, `cmd/earnings/main.go`, `internal/config/config.go`, `internal/config/config_test.go`, `.github/workflows/ci.yml`, `.gitignore`

**Interfaces:**
- Produces: `config.Config{Listen, DataDir, EngineSocket string; DryRun bool}`; `config.Load(args []string, env func(string) string) (Config, error)`

- [ ] **Step 1: Write failing tests** in `config_test.go`: `TestLoad_Defaults` (`:8080`, `/data`, `/run/podman/podman.sock`, `DryRun` false), `TestLoad_EnvOverridesDefault` (`EARNINGS_LISTEN`, `EARNINGS_DATA`, `EARNINGS_ENGINE_SOCKET`), `TestLoad_FlagOverridesEnv` (`--listen`, `--data`, `--engine-socket`, `--dry-run`).
- [ ] **Step 2:** `go test ./internal/config` fails to compile.
- [ ] **Step 3:** Implement `Load` with the standard `flag` package; `main.go` loads config and prints it (real wiring is Task 13). CI workflow runs `go vet ./... && go test ./...` on push. `.gitignore`: `/web/node_modules`, `/web/dist`, `/bin`.
- [ ] **Step 4:** `go vet ./... && go test ./...` passes.
- [ ] **Step 5:** `git add -A && git commit -m "chore: project skeleton, config and CI"`

### Task 2: Secrets and store

**Files:**
- Create: `internal/secrets/seal.go`, `seal_test.go`; `internal/store/{store,migrations,connections,devices,accounts,events,settings}.go` and `store_test.go`

**Interfaces:**
- Produces: `secrets.OpenBox(keyPath string) (*Box, error)` (creates a random 32-byte key file, mode 0600, if missing); `(*Box).Seal/Open([]byte) ([]byte, error)` (AES-GCM).
- Produces: `store.Open(path string, box *secrets.Box) (*Store, error)`; errors `ErrInvalid`, `ErrConflict`, `ErrNotFound`.
- Produces: `Connection{ID int64; Name, Iface string; Enabled bool; GatewayOverride string; Slot int; CreatedAt time.Time}`; `CreateConnection(ctx, name, iface, gatewayOverride string) (Connection, error)` assigns the lowest free `Slot` in 1..250; `ListConnections`, `UpdateConnection(ctx, id, ConnectionPatch{Name *string; Enabled *bool; GatewayOverride *string})`, `DeleteConnection(ctx, id)` (cascades devices).
- Produces: `Wanted` (`"running"|"paused"`); `Device{ID, ConnectionID int64; Provider, Name string; Wanted Wanted}`; `UpsertDevice(ctx, connID int64, provider, name string, w Wanted)`, `ListDevices(ctx)`, `DeleteDevice(ctx, connID int64, provider string)`.
- Produces: `Account{Provider string; Fields map[string]string; TermsAcceptedAt *time.Time}`; `SaveAccount(ctx, provider, fields)` (sealed), `GetAccount(ctx, provider)`, `AcceptTerms(ctx, provider, at)`.
- Produces: `Event{ID int64; At time.Time; Level string; ConnectionID *int64; Message string}`; `AddEvent`, `RecentEvents(ctx, limit int)` (keeps the newest 1000).
- Produces: `GetSetting(ctx, key) (string, bool, error)`, `SetSetting`, `IPCheckURL(ctx) string` (default `https://api.ipify.org`, setting key `ipcheck.url`).

- [ ] **Step 1: Write failing tests:** seal round trip; a flipped byte fails `Open`; key file is created 0600 and reused. Store, table-driven: connection names must match `^[A-Za-z0-9][A-Za-z0-9 ._-]{0,31}$`, interfaces `^[A-Za-z0-9_][A-Za-z0-9._-]{0,14}$`, device names `^[A-Za-z0-9][A-Za-z0-9._-]{0,31}$`; refused (`ErrInvalid`): `""`, 33 chars, `"pi fiber"` as a device name, `"-x"`, `"eth0; drop"`, `"café"`; duplicate name or iface is `ErrConflict`; deleting slot 2 of 3 then creating gives slot 2; deleting a connection removes its devices; the raw DB file bytes do not contain a saved password; events pruned to 1000. (Review Focus 4)
- [ ] **Step 2:** `go test ./internal/...` fails.
- [ ] **Step 3:** Implement with `modernc.org/sqlite`, `PRAGMA foreign_keys=ON`, WAL, versioned migrations in `migrations.go`. Validation lives in the store so no caller can skip it.
- [ ] **Step 4:** `go test ./internal/...` passes.
- [ ] **Step 5:** `git add -A && git commit -m "feat: sealed secrets and SQLite store"`

### Task 3: Auth and API skeleton

**Files:**
- Create: `internal/auth/auth.go`, `auth_test.go`; `internal/api/api.go`, `auth_handlers.go`, `api_test.go`

**Interfaces:**
- Consumes: `store.Store` settings (`admin.hash`).
- Produces: `auth.NewService(st *store.Store, now func() time.Time) *Service`; `HasAdmin(ctx) (bool, error)`; `Setup(ctx, password string) (token string, err error)` (only while no admin; minimum 10 characters; argon2id); `Login(ctx, password string) (string, error)` (`ErrBadCredentials`, `ErrTooMany` after 5 failures in a minute); `Validate(token string) bool`; `Logout(token string)`. Sessions are in memory, 30 days.
- Produces: `api.Deps{Store *store.Store; Auth *auth.Service; Now func() time.Time}` (Task 11 adds `Ctl Controller` and `IP ipcheck.Checker`; Task 12 adds `Providers *provider.Registry`); `api.New(Deps) http.Handler`. Open routes: `GET /api/health` → `{"ok":true}`, `GET /api/me` → `{"setupDone":bool,"authenticated":bool}`, `POST /api/setup`, `POST /api/login`; `POST /api/logout` and everything else under `/api/` need cookie `ea_session` (HttpOnly, SameSite=Strict, Path=/). Errors are `{"error":string,"field":string?}`. 
- [ ] **Step 1: Write failing tests:** setup works once, a second setup is 409; a 9-character password is 400; wrong password 401; the sixth bad login in a minute is 429; a protected route is 401 without the cookie and 200 with it; the cookie has the flags above; `/api/me` reflects each state.
- [ ] **Step 2:** `go test ./internal/auth ./internal/api` fails.
- [ ] **Step 3:** Implement; compare hashes in constant time; inject `now` so rate-limit tests need no sleeping.
- [ ] **Step 4:** Tests pass.
- [ ] **Step 5:** `git add -A && git commit -m "feat: admin auth and API skeleton"`

### Task 4: Uplink plan (pure)

**Files:**
- Create: `internal/uplink/plan.go`, `plan_test.go`, `testdata/three_links.golden`

**Interfaces:**
- Produces: `Conn{Slot int; Iface string; LinkUp bool; Gateway netip.Addr}` (zero `Gateway` = unknown); `Subnet(slot int) netip.Prefix` (`10.89.<slot>.0/24`); `TableID(slot int) int` (`100+slot`); `Plan{Rules []Rule; Routes []Route; NFT string}`; `Rule{Priority int; From netip.Prefix; Table int}` (priority `10000+slot`); `Route{Table int; Dev string; Via netip.Addr; Blackhole bool; Metric int}`; `BuildPlan(conns []Conn) (Plan, error)` (error on slot outside 1..250, duplicate slot or iface, or an iface not matching `^[A-Za-z0-9_][A-Za-z0-9._-]{0,14}$`); `Cmd{Args []string; Stdin string; BestEffort bool}`; `(Plan).Commands() []Cmd`.
- Plan semantics: every connection gets its rule even when the link is down; every table gets `blackhole default` metric 4096; only when `LinkUp` and the gateway is known, also `default via <gw> dev <iface>` metric 10. `Commands()` returns, in order: (1) one `nft -f -` whose `Stdin` is `Plan.NFT` (first, so the forward drop already guards every subnet while the routes are rebuilt); (2) one `BestEffort` `ip -force -batch -` whose `Stdin` lists `-4 rule del priority P` and `-4 route flush table T` for every slot 1..250 (this clears stale state, including removed connections and vanished gateways); (3) per connection, sorted by slot, routes before the rule so the rule never points at an empty table: `ip -4 route add blackhole default metric 4096 table T`, then, only when up with a known gateway, `ip -4 route add default via G dev I metric 10 table T`, then `ip -4 rule add priority P from S lookup T`. A gateway that is valid but not IPv4 (after `Unmap`) is treated as unknown, never an error. `Plan.NFT` starts with `table ip earnings` then `delete table ip earnings` (so it applies atomically and idempotently), then defines the table with a `postrouting` chain (`type nat hook postrouting priority 100`) holding `ip saddr <subnet> oifname "<iface>" masquerade` per connection, and a `forward` chain (`type filter hook forward priority -10; policy accept`) holding `ip saddr <subnet> oifname != "<iface>" drop` per connection.

- [ ] **Step 1: Write failing tests:** golden output of `Commands()[2:]` for slots 1/2/3 = `eth0.20`, `eth0.30`, `wlan0` all up; `TestPlan_FlushBatch` (`Commands()[1]` is `BestEffort`, `ip -force -batch -`, and its `Stdin` has exactly the 250 `rule del` and 250 `route flush` lines); `TestPlan_LinkDown_KeepsRuleAndBlackholeOnly`; `TestPlan_GatewayChange_NewRoute` (same conn, new gateway → the `via` argument changes, nothing else); `TestPlan_NoConns_NoPerConnectionCommands`; `TestPlan_InvalidIface_Error` for `"eth0; drop"`, `""`, a 16-character name, `"a\"b"`, `"-x"`, `"."` and `".."`; `TestPlan_Deterministic` (input order does not matter). (Review Focus 2, 4)
- [ ] **Step 2:** `go test ./internal/uplink` fails.
- [ ] **Step 3:** Implement `BuildPlan` and `Commands` with no I/O.
- [ ] **Step 4:** Tests pass (`-update` flag regenerates the golden file only when run by hand).
- [ ] **Step 5:** `git add -A && git commit -m "feat: pure per-connection routing plan"`

### Task 5: Uplink runner, apply, discovery, watch, `plan` subcommand

**Files:**
- Create: `internal/uplink/{runner,apply,discover,watch,fake}.go`, tests, `testdata/ip_link.json`, `ip_addr.json`, `ip_route.json`
- Modify: `cmd/earnings/main.go` (add `earnings plan --slot N --iface X --gateway G` printing `BuildPlan(...)` as a runnable shell script: `set -e`, each command on one line with shell-quoted args, any `Stdin` as a heredoc, `|| true` after `BestEffort` commands)

**Interfaces:**
- Produces: `Runner` (`Run(ctx context.Context, stdin, name string, args ...string) (stdout string, err error)` and `Stream(ctx context.Context, name string, args ...string) (<-chan string, error)`, one line per message, channel closed when the process ends or `ctx` ends); `ExecRunner() Runner`; `NewFakeRunner(log func(string)) *FakeRunner` with `Respond(prefix, stdout string)`, `RespondLines(prefix string, lines ...string)` (for `Stream`) and `Fail(prefix string, err error)`.
- Produces: `Apply(ctx, r Runner, p Plan) error`: runs `sysctl -w net.ipv4.ip_forward=1`, then `p.Commands()` in order feeding each command's `Stdin`; a failed `BestEffort` command is ignored; stops at the first other error and names the failing command.
- Produces: `Link{Name string; Up bool; Kind string; VLANID int; Addr, Gateway netip.Addr}` with Kind in `ethernet|vlan|wifi|other`; `Discover(ctx, r Runner, fsExists func(string) bool) ([]Link, error)` from `ip -j -d link show`, `ip -j -4 addr show`, `ip -j -4 route show default` (lowest metric wins); skips `lo`, `podman*`, `veth*`, `docker*`, `br-*`, `cni*`; Wi-Fi is `fsExists("/sys/class/net/<name>/wireless")`.
- Produces: `Watch(ctx, r Runner) <-chan struct{}`: runs `ip monitor link address route`, emits one kick per 500 ms burst, restarts after 5 s on failure, closes when `ctx` ends.

- [ ] **Step 1: Write failing tests:** fixtures with `lo`, `podman0`, `eth0.20` (vlan id 20), `eth0.30` (vlan id 30), `wlan0` → `Discover` returns exactly those three with kinds `vlan, vlan, wifi`, their addresses and gateways; an interface with no default route has a zero `Gateway`; `Apply` with a fake runner records commands in plan order and feeds each `Stdin` (the batch and the ruleset); a failing `BestEffort` batch does not stop `Apply`; `Apply` stops at the first failure and the error contains that command; `Watch` collapses 10 rapid lines into one kick; `earnings plan --slot 3 --iface wlan0 --gateway 192.168.1.1` prints the lines `ip -4 rule add priority 10003 from 10.89.3.0/24 lookup 103` and `ip -4 route add default via 192.168.1.1 dev wlan0 metric 10 table 103`, and `bash -n` accepts the whole output. (Review Focus 3)
- [ ] **Step 2:** `go test ./internal/uplink ./cmd/...` fails.
- [ ] **Step 3:** Implement. `Watch` debounces with a timer; the exec runner uses `exec.CommandContext` with no shell.
- [ ] **Step 4:** Tests pass.
- [ ] **Step 5:** `git add -A && git commit -m "feat: apply plan, discover links, watch changes"`

### Task 6: Pi spike script

**Files:**
- Create: `scripts/spike/pi-spike.sh`, `docs/spike.md`

**Interfaces:**
- Consumes: `earnings plan` from Task 5.
- Produces: one output line per check, `PASS|FAIL|SKIP <name>: <detail>`; the owner records findings in `docs/spike-results.md`.

- [ ] **Step 1: Define the checks in `docs/spike.md`**, then write the script to print them: (1) `arch-image`: `podman run --rm honeygain/honeygain -tou-get` exits 0 on this machine; (2) `pinned-egress`: with a throwaway network `ea-spike` (subnet `10.89.250.0/24`, slot 250) and the shell script printed by `earnings plan --slot 250 --iface <iface> --gateway <gateway>`, a `curlimages/curl` container reports the same public IP as `curl --interface <iface>` from the host; (3) `dns-pinned`: `tcpdump -i <iface> -c1 port 53` sees the container's lookup (SKIP without tcpdump); (4) `kill-switch`: after deleting the real default route from table 350, the container's request fails; (5) `earnings-api`: SKIP, with instructions to check by hand whether Honeygain's dashboard offers a balance a script can read read-only. Usage: `sudo scripts/spike/pi-spike.sh <iface> <gateway>`. Stop the service first: the plan's flush batch removes every slot's rules. A `trap` removes the network, rules, routes and nft table on any exit.
- [ ] **Step 2:** `bash -n scripts/spike/pi-spike.sh` passes; `shellcheck` too if installed.
- [ ] **Step 3:** `git add -A && git commit -m "docs: Pi spike script and checklist"`
- [ ] **Step 4:** Tell the owner to run it on the Pi when convenient. Later tasks do not wait for it: the earnings tile is built to appear only when `Earnings` is supported (Task 8, Task 12).

### Task 7: Container engine client

**Files:**
- Create: `internal/engine/{engine,docker,fake}.go`, `docker_test.go`

**Interfaces:**
- Produces: `NetworkSpec{Name string; Subnet netip.Prefix}` (DNS is always off on the network, because a host-side forwarder would send lookups out the wrong line; on Podman the network is created through `/libpod/networks/create` with `dns_enabled:false`, detected by `GET /libpod/_ping` answering 200; on Docker the compatible create call is used); `ContainerSpec{Name, Image string; Args []string; Network string; DNS []netip.Addr; Labels map[string]string; MemoryBytes int64}`; `ContainerStatus{Name string; Running bool; StartedAt time.Time; ExitCode int; Labels map[string]string}`.
- Produces: `Engine` interface: `EnsureNetwork(ctx, NetworkSpec) error` (error if it exists with a different subnet); `RemoveNetwork(ctx, name) error`; `EnsureContainer(ctx, ContainerSpec) error` (create if missing, recreate if the `earnings.hash` label differs, start if not running); `StopContainer`, `RemoveContainer` (not-found is success); `ListContainers(ctx) ([]ContainerStatus, error)` (only `earnings.managed=true`); `ListNetworks(ctx) ([]string, error)` (names of networks labelled `earnings.managed=true`, a label `EnsureNetwork` sets on create); `Logs(ctx, name string, tail int) (string, error)`; `PullImage(ctx, ref string) error`.
- Produces: `NewDocker(socketPath string) *Docker`; `NewFake(log func(string)) *Fake` (in-memory; logs `ensure-network <n>`, `ensure-container <n>`, `stop <n>`, `remove-container <n>`, `remove-network <n>`).

- [ ] **Step 1: Write failing tests** against an `httptest` server on a unix socket in `t.TempDir()`: on a Podman-like server (`/libpod/_ping` 200) the network create goes to `/libpod/networks/create` with `dns_enabled:false`, `ipv6_enabled:false` and the subnet, on a server without it the compatible body has `Driver:"bridge"`, `EnableIPv6:false`, the IPAM subnet; container create body has `HostConfig.RestartPolicy.Name == "no"`, `HostConfig.Dns` equal to the spec's resolvers, `HostConfig.Memory`, the labels `earnings.managed=true` and `earnings.hash`, the `Cmd` args unchanged; a second `EnsureContainer` with the same spec makes no create call; with a different spec it removes and recreates; remove/stop of a missing container returns nil; `ListNetworks` returns only networks created through `EnsureNetwork`. (Review Focus 1, 4)
- [ ] **Step 2:** `go test ./internal/engine` fails.
- [ ] **Step 3:** Implement a small HTTP client over the unix socket, Docker-compatible API v1.41 paths, no SDK dependency. Hash = sha256 of the spec's JSON.
- [ ] **Step 4:** Tests pass.
- [ ] **Step 5:** `git add -A && git commit -m "feat: container engine client and fake"`

### Task 8: Provider interface and Honeygain

**Files:**
- Create: `internal/provider/{provider,registry}.go`, `internal/provider/honeygain/honeygain.go`, tests

**Interfaces:**
- Consumes: `store.Account`, `engine.ContainerSpec`.
- Produces: `Field{Key, Label string; Secret bool}`; `DeviceSpec{Name string; Slot int}`; `Earnings{TodayUSD, BalanceUSD float64}`; errors `ErrTermsNotAccepted`, `ErrMissingField`, `ErrNotSupported`.
- Produces: `Provider` with `ID() string`, `Name() string`, `TermsURL() string`, `Fields() []Field`, `Container(acct store.Account, dev DeviceSpec) (engine.ContainerSpec, error)`, `Earnings(ctx, acct store.Account) (Earnings, error)`.
- Produces: `Registry`: `NewRegistry(ps ...Provider) *Registry`, `Get(id string) (Provider, bool)`, `All() []Provider` (sorted by ID).
- Produces: `honeygain.New() provider.Provider`: ID `honeygain`, name `Honeygain`, terms URL `https://honeygain.com/terms-of-use`, fields `email` (plain) and `password` (secret), container name `ea-honeygain-<slot>`, image `docker.io/honeygain/honeygain` (fully qualified: podman cannot resolve a short name without a TTY), memory 256 MiB, `Earnings` returns `ErrNotSupported` until the spike says otherwise.

- [ ] **Step 1: Write failing tests:** `Container` args are exactly `["-tou-accept","-email",E,"-pass",P,"-device",N]`; a password of `-p "a b" 'c'` and one with unicode arrive as a single unchanged element; missing email → `ErrMissingField`; `TermsAcceptedAt == nil` → `ErrTermsNotAccepted`; `Earnings` → `ErrNotSupported`; registry returns providers sorted. (Review Focus 4)
- [ ] **Step 2:** `go test ./internal/provider/...` fails.
- [ ] **Step 3:** Implement. Args are built as a slice, never a string; nothing is shell-quoted.
- [ ] **Step 4:** Tests pass.
- [ ] **Step 5:** `git add -A && git commit -m "feat: provider interface and Honeygain driver"`

### Task 9: Public IP check

**Files:**
- Create: `internal/ipcheck/ipcheck.go`, `bound_linux.go`, `bound_other.go`, `ipcheck_test.go`

**Interfaces:**
- Produces: `Result{IP netip.Addr; Latency time.Duration}`; `Checker` (`Check(ctx, iface string) (Result, error)`); `NewBound(echoURL func() string) Checker` (Linux: dials with `SO_BINDTODEVICE`; other OS: returns `ErrUnsupported`); `NewWithClient(echoURL func() string, client func(iface string) *http.Client) Checker` for tests; `ErrBadResponse`, `ErrUnsupported`; `FindDuplicates(ips map[int64]netip.Addr) map[int64]int64` (a connection id maps to the lowest-id connection sharing its IP; zero addresses are ignored).

- [ ] **Step 1: Write failing tests:** body `"203.0.113.24\n"` → that IP; an HTML page, an empty body, a body over 64 bytes, status 500 and a 10-second stall each → error (`ErrBadResponse` or a timeout error), never a zero-valued success; `FindDuplicates` with ids 1,2,3 where 2 and 3 share an IP → `{3: 2}`; two zero addresses are not duplicates; one shared IP across ids 4 and 9 → `{9: 4}`. (Review Focus 5)
- [ ] **Step 2:** `go test ./internal/ipcheck` fails.
- [ ] **Step 3:** Implement; read at most 64 bytes; 10 s timeout; parse with `netip.ParseAddr` after trimming.
- [ ] **Step 4:** Tests pass.
- [ ] **Step 5:** `git add -A && git commit -m "feat: per-interface public IP check and duplicate detection"`

### Task 10: Reconciler

**Files:**
- Create: `internal/reconcile/{state,reconciler,snapshot}.go`, `state_test.go`, `reconciler_test.go`

**Interfaces:**
- Consumes: Tasks 2, 4, 5, 7, 8, 9.
- Produces: `ConnState` (`online|starting|paused|offline|attention`); `StateInput{Enabled, LinkUp, HasGateway, IPKnown bool; DuplicateOf int64; WantedRunning, Running int; CrashLoop bool}`; `DeriveState(StateInput) (ConnState, string)` with precedence paused, then offline (link down or interface missing), then attention (no gateway, duplicate IP, crash loop), then starting, then online.
- Produces: `Snapshot{At time.Time; Earnings *EarningsStatus; Connections []ConnStatus}`; `ConnStatus{ID int64; Name, Iface, Kind string; VLANID int; Enabled bool; State ConnState; Reason, PublicIP string; LatencyMS int; Devices []DeviceStatus}`; `DeviceStatus{Provider, Name string; Wanted store.Wanted; Running bool; Since *time.Time; Reason string}`; `EarningsStatus{TodayUSD float64}`. JSON tags are the lowerCamelCase of these names (`vlanId`, `publicIp`, `latencyMs`, `todayUsd`).
- Produces: `Deps{Store *store.Store; Engine engine.Engine; Runner uplink.Runner; Providers *provider.Registry; IP ipcheck.Checker; FSExists func(string) bool; Now func() time.Time; DryRun bool; Log func(string)}`; `New(Deps) *Reconciler`; `Tick(ctx) error`; `Run(ctx, interval time.Duration, kicks <-chan struct{})`; `Kick()`; `Snapshot() Snapshot`; `Links() []uplink.Link`; `Subscribe() (<-chan Snapshot, func())`.
- Tick order, fixed: discover links; build and apply the uplink plan (skip when unchanged; on error record an event and return before touching any container); IP checks (a connection's IP is re-checked every 2 minutes and whenever its gateway changes); mark duplicates (the lower id wins); then for each device start it only if the connection is enabled, link up, gateway known (or overridden), IP known and not a duplicate, the device is wanted running, and the account is complete with terms accepted, otherwise stop it with the reason; finally remove managed containers (`ListContainers`) and networks (`ListNetworks`) whose slot no longer belongs to a connection (containers first, then networks). A saved connection whose interface is missing is reported with `Kind` `other`. `Wanted: running` for a device whose container crashed 3 times in 10 minutes becomes Needs attention and is retried every 5 minutes. Containers get `DNS: DefaultResolvers` (`1.1.1.1`, `9.9.9.9`, an exported variable; their lookups leave by the pinned line because the container's source subnet is policy routed; a per-connection override is not built). Every 5 minutes, call `Earnings` on each provider with an account; the sum goes in `Snapshot.Earnings`, and any `ErrNotSupported` leaves it nil. With `DryRun`, log the plan commands and touch neither the runner nor the engine.

- [ ] **Step 1: Write failing tests** using fakes that share one `log` closure: `TestDeriveState` table covering every precedence pair; `TestTick_AppliesPlanBeforeAnyContainer` (first `ensure-container` appears after the last plan command); `TestTick_ApplyFailure_StartsNothing`; `TestTick_LinkDown_StopsOnlyThatConnection_PlanKeepsBlackhole`; `TestTick_VanishedInterface_OfflineNoStart`; `TestTick_GatewayChange_RoutesFollow` (second tick with a new gateway emits the new route); `TestTick_DuplicateIP_LaterDeviceNotStarted`; `TestTick_IPCheckError_NoStartNoStop_NotDuplicate`; `TestTick_TermsNotAccepted_ReasonShown`; `TestTick_PausedDevice_Stopped`; `TestTick_CrashLoop_Attention`; `TestTick_DeletedConnection_ContainersThenNetwork`; `TestTick_DryRun_TouchesNothing`; `TestTick_ContainersGetDefaultResolvers`; `TestTick_EarningsNilWhenNotSupported`. (Review Focus 1, 2, 3, 5)
- [ ] **Step 2:** `go test ./internal/reconcile` fails.
- [ ] **Step 3:** Implement. Network name `ea-net-<slot>`; container name from the provider; labels include `earnings.slot` and `earnings.provider`. Add an event for each state change.
- [ ] **Step 4:** Tests pass, `go vet ./...` clean.
- [ ] **Step 5:** `git add -A && git commit -m "feat: reconciler with state derivation"`

### Task 11: API for interfaces and connections

**Files:**
- Create: `internal/api/{connections,interfaces}.go`, `connections_test.go`
- Modify: `internal/api/api.go` (declare `Controller`)

**Interfaces:**
- Produces: `Controller{Kick(); Snapshot() reconcile.Snapshot; Links() []uplink.Link; Subscribe() (<-chan reconcile.Snapshot, func())}` (the reconciler satisfies it; tests use a stub); `api.Deps` gains `Ctl Controller` and `IP ipcheck.Checker`.
- Produces (JSON): `GET /api/interfaces` → `[{"name","kind","vlanId","up","addr","gateway","inUseBy"}]` (`inUseBy` is a connection name or null); `POST /api/ipcheck` `{"iface"}` → `{"ip","latencyMs","duplicateOf"}` or `{"error"}` 502; `GET /api/connections` → `Snapshot.Connections`; `POST /api/connections` `{"name","iface","gatewayOverride"?,"devices":[{"provider","name"}]}` → 201 with the connection (400 `{"error","field"}` invalid, 409 duplicate name, or iface already in use); `PATCH /api/connections/{id}` `{"name"?,"enabled"?,"gatewayOverride"?}`; `DELETE /api/connections/{id}`; `PUT /api/connections/{id}/devices/{provider}` `{"name"?,"wanted"}`; `DELETE` the same path. Every mutation adds an event and calls `Ctl.Kick()`.

- [ ] **Step 1: Write failing tests** with a real store and a stub `Controller`: create with the three links of the spec succeeds; creating a connection for an interface already used is 409; `"name":"x; drop"` is 400 with `"field":"name"`; a device name of 200 characters is 400 with `"field":"devices.0.name"`; a `PUT` with `"wanted":"paused"` persists and kicks; deleting removes devices and kicks once; every route 401s without a session.
- [ ] **Step 2:** `go test ./internal/api` fails.
- [ ] **Step 3:** Implement handlers over the store; map `store.ErrInvalid/ErrConflict/ErrNotFound` to 400/409/404 with the error's field.
- [ ] **Step 4:** Tests pass.
- [ ] **Step 5:** `git add -A && git commit -m "feat: interfaces and connections API"`

### Task 12: API for providers, settings, status, activity

**Files:**
- Create: `internal/api/{providers,settings,status}.go`, `providers_test.go`, `status_test.go`

**Interfaces:**
- `api.Deps` gains `Providers *provider.Registry`.
- Produces (JSON): `GET /api/providers` → `[{"id","name","termsUrl","fields":[{"key","label","secret"}],"values":{<non-secret fields only>},"configured","termsAcceptedAt"}]` (`configured` is true once every field has a value; `termsAcceptedAt` is null until terms are posted`; `PUT /api/providers/{id}/account` `{"fields":{...}}` (an empty secret value keeps the stored one); `POST /api/providers/{id}/terms` `{"accept":true}`; `GET /api/status` → `Snapshot`; `GET /api/events/stream` (SSE, one `snapshot` event on connect and on every change, comment keep-alive every 15 s); `GET /api/activity?limit=` → `[{"id","at","level","connectionId","message"}]` (default 100, maximum 500); `GET /api/settings` / `PUT /api/settings` `{"ipcheckUrl"}` (must parse as an `http` or `https` URL); `POST /api/password` `{"current","next"}`.

- [ ] **Step 1: Write failing tests:** after saving `password:"hunter2-secret"`, no response from any endpoint contains that string; saving with the secret field empty keeps the old secret; `termsAcceptedAt` stays null until the terms are posted and `configured` is true only once every field is saved; SSE sends a first `snapshot` event immediately and another after the stub controller publishes; `ipcheckUrl:"ftp://x"` is 400; password change fails with a wrong current password.
- [ ] **Step 2:** `go test ./internal/api` fails.
- [ ] **Step 3:** Implement.
- [ ] **Step 4:** Tests pass.
- [ ] **Step 5:** `git add -A && git commit -m "feat: providers, settings, status stream and activity API"`

### Task 13: Wiring, UI embedding, dry run

**Files:**
- Create: `internal/webui/embed.go`, `internal/webui/dist/index.html` (placeholder committed so Go builds without Node), `internal/webui/webui_test.go`, `Makefile`
- Modify: `cmd/earnings/main.go` (keep the `plan` subcommand from Task 5)

**Interfaces:**
- Produces: `webui.Handler(api http.Handler, ui fs.FS) http.Handler` (serves files from `ui`, falls back to `index.html` for non-`/api/` paths that are not files, and never serves HTML for an unknown `/api/` path).
- `main` opens the store (`<data>/earnings.db`, key `<data>/secret.key`), registers Honeygain, builds the engine (`engine.NewDocker`), reconciler (`Run` every 5 s plus `uplink.Watch` kicks) and the HTTP server on `Listen`; shuts down on SIGINT/SIGTERM. `make build` runs `npm ci && npm run build` in `web/`, copies `web/dist` into `internal/webui/dist`, and builds `bin/earnings` with `CGO_ENABLED=0`.

- [ ] **Step 1: Write failing tests:** `/` and `/connections` return `index.html`; `/assets/x.js` returns the file; `/api/nope` is 404 JSON, not HTML.
- [ ] **Step 2:** `go test ./internal/webui` fails.
- [ ] **Step 3:** Implement the handler and the wiring.
- [ ] **Step 4:** `go vet ./... && go test ./...` passes; `CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build ./cmd/earnings` succeeds; `go run ./cmd/earnings --data $(mktemp -d) --listen 127.0.0.1:18080 --dry-run` answers `curl 127.0.0.1:18080/api/health` with `{"ok":true}`.
- [ ] **Step 5:** `git add -A && git commit -m "feat: wire the service and embed the UI"`

### Task 14: Web scaffold, theme, shell, sign-in

**Files:**
- Create: `web/package.json`, `vite.config.ts`, `tsconfig.json`, `index.html`, `src/main.tsx`, `src/App.tsx`, `src/theme/tokens.css`, `src/theme/Theme.tsx`, `src/lib/{api,types}.ts`, `src/pages/{SignIn,Setup}.tsx`, `src/components/Shell.tsx`, tests beside each
- Modify: `.github/workflows/ci.yml` (add a web job: `npm ci && npm test -- --run && npm run build`)

**Interfaces:**
- Produces: `lib/types.ts` mirroring the JSON of Tasks 10–12 exactly (`Snapshot`, `ConnStatus`, `DeviceStatus`, `Interface`, `Provider`, `ActivityEvent`); `lib/api.ts`: `api.get/post/put/patch/del<T>(path, body?)` with cookies, throwing `ApiError{status, message, field?}`, and `onUnauthorized(cb)` called on any 401; `Theme.tsx`: `useTheme()` → `{palette, scheme, setPalette, setScheme}` stored in `localStorage` and applied as `data-palette` (`aurora|violet|ocean|ember`) and `data-scheme` (`dark|light|system`) on `<html>`.
- `tokens.css` carries the exact variables of mockup A's `.dark`/`.light` blocks (`--bg --card --s2 --s3 --line --text --muted --faint --pri --onpri --pricon --onpricon --acc --acccon --accT --knob --glow`) for the Aurora palette, and the family's Violet, Ocean and Ember `--pd-*`/`--pl-*` values from `SuperAwesomeMagicalHealth/web/src/styles.css`.

- [ ] **Step 1: Write failing tests:** `api.test.ts`: a 401 calls the `onUnauthorized` callback once and rejects with `ApiError`; `Theme.test.tsx`: `setPalette("ocean")` sets `data-palette="ocean"` and persists; `App.test.tsx` with a mocked fetch: `/api/me` `{"setupDone":false}` shows the Setup page (password field, 10-character hint), `{"setupDone":true,"authenticated":false}` shows SignIn, authenticated shows the Shell with nav links Dashboard, Providers, Activity, Settings.
- [ ] **Step 2:** `cd web && npm test -- --run` fails.
- [ ] **Step 3:** Scaffold with Vite and the React template; Lexend via `@fontsource/lexend`; Shell reproduces mockup A's sidebar (36 px gradient mark, 44 px nav rows, active row uses `--pricon`/`--onpricon`, "This device" card).
- [ ] **Step 4:** `npm test -- --run && npm run build` passes.
- [ ] **Step 5:** `git add -A && git commit -m "feat(web): scaffold, theme tokens, shell and sign-in"`

### Task 15: Dashboard

**Files:**
- Create: `web/src/pages/Dashboard.tsx`, `src/components/{ConnectionCard,StatePill,Switch,Hero}.tsx`, `src/lib/useStatus.ts`, tests beside each

**Interfaces:**
- Consumes: `Snapshot`, `api`.
- Produces: `useStatus(): {snapshot: Snapshot | null; error: string | null}` (an `EventSource` on `/api/events/stream`, falling back to polling `/api/status` every 5 s); `StatePill({state})` renders the words `Online`, `Starting`, `Paused`, `Offline`, `Needs attention`; `Switch({checked, label, onChange})` is a `button role="switch"` with `aria-checked`, a 44 px target and a 46x28 track.

- [ ] **Step 1: Write failing tests:** `StatePill` shows the right word for each of the five states; `ConnectionCard` for the spec's Fiber shows `eth0.20 · VLAN 20`, the public IP, `6 ms`, a Honeygain row with `pi-fiber`, and the `reason` text when present; toggling the switch calls `PUT /api/connections/1/devices/honeygain` with `{"wanted":"paused"}`; `Hero` shows `3 connections · 3 devices · 2 sharing now` for the sample snapshot and shows the earnings figure only when `snapshot.earnings` is non-null; `useStatus` applies an SSE `snapshot` message and falls back to polling when `EventSource` errors; the empty state shows "Add your first connection".
- [ ] **Step 2:** `npm test -- --run` fails.
- [ ] **Step 3:** Implement to match mockup A (hero gradient `#5b3fd1` → `#0b7d60`, 22 px cards, grid `repeat(auto-fit,minmax(260px,1fr))`, dashed "Add another connection" link). The 7-day bar strip is omitted in v1 because no history exists.
- [ ] **Step 4:** Tests pass.
- [ ] **Step 5:** `git add -A && git commit -m "feat(web): dashboard"`

### Task 16: Add-connection sheet, Providers, Activity, Settings

**Files:**
- Create: `web/src/pages/{Providers,Activity,Settings}.tsx`, `src/components/AddConnectionSheet.tsx`, `src/lib/slug.ts`, tests beside each

**Interfaces:**
- Produces: `deviceNameFor(connectionName: string): string` (`"Starlink"` → `pi-starlink`, `"My Fiber 2"` → `pi-my-fiber-2`; lowercase, runs of other characters become one `-`, trimmed, at most 32 characters).
- Consumes: `/api/interfaces`, `/api/ipcheck`, `/api/connections`, `/api/providers`, `/api/activity`, `/api/settings`, `/api/password`.

- [ ] **Step 1: Write failing tests:** `deviceNameFor` cases above plus an empty string → `pi-connection`; the sheet disables interfaces with `inUseBy`; picking one runs the IP check and shows the success box (`Public IP 192.0.2.140. No other connection uses it, so this device can earn.`), a duplicate warning naming the other connection, or "Couldn't detect a public IP on this interface" (adding stays allowed in both warning cases); submit posts exactly `{"name","iface","devices":[{"provider":"honeygain","name":"pi-starlink"}]}`; Providers lists each provider's devices (name and connection) from `/api/status`, never renders a saved secret (shows "Saved" and a Replace button), and has a terms checkbox that links to `termsUrl` and the account cannot be saved as ready without it; Settings changes palette and scheme through `useTheme`, saves the echo URL, and shows a server error for a bad URL; Activity lists events newest first.
- [ ] **Step 2:** `npm test -- --run` fails.
- [ ] **Step 3:** Implement to match mockup C (560 px sheet, radios, check box in `--acccon`/`--accT`, provider row with device-name input).
- [ ] **Step 4:** `npm test -- --run && npm run build` passes.
- [ ] **Step 5:** `git add -A && git commit -m "feat(web): add connection, providers, activity, settings"`

### Task 17: Packaging and docs

**Files:**
- Create: `Containerfile`, `deploy/compose.yaml`, `deploy/earnings-aggregator.container`, `deploy/earnings-aggregator.service` (native systemd unit running `/usr/local/bin/earnings` as root with `--data /var/lib/earnings-aggregator`), `.github/workflows/image.yml`, `README.md`, `docs/pi-verification.md`

**Interfaces:**
- Produces: a multi-arch image `ghcr.io/603madison/earningaggregator`; a system-wide Quadlet with `Network=host`, `AddCapability=NET_ADMIN NET_RAW`, `Volume=/run/podman/podman.sock:/run/podman/podman.sock`, a data volume at `/data`, `Environment=EARNINGS_LISTEN=:8080`, `AutoUpdate=registry`, a `HealthCmd` for `/api/health`.

- [ ] **Step 1: Write the files.** `Containerfile`: stage 1 Node builds `web/`; stage 2 Go builds `CGO_ENABLED=0` for `$TARGETARCH`; final stage Alpine with `iproute2 nftables` (the runner shells out to `ip`, `nft`, `sysctl`). `image.yml`: buildx for `linux/arm64,linux/amd64`, push on a `v*` tag or manual run. `README.md`: what it is; Pi preparation with NetworkManager examples for two VLANs on `eth0` and a Wi-Fi connection for Starlink (the app only discovers them); install via the Quadlet in `/etc/containers/systemd/`; first run and the admin password; the "one device per IP, no VPN or proxy" rule. `docs/pi-verification.md` is the spec's "Done means" as a checklist: three devices on the Honeygain dashboard with three different IPs, unplug one line and only that device stops, reboot and everything returns untouched.
- [ ] **Step 2: Verify:** `CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o /dev/null ./cmd/earnings` succeeds; the compose and workflow files parse (`python3 -c "import yaml,sys;yaml.safe_load(open(sys.argv[1]))" <file>`); the Quadlet has no unknown keys by eye against the Health repo's `.container` file. Building the image itself runs in CI; say so and do not claim it ran here.
- [ ] **Step 3:** `git add -A && git commit -m "feat: container image, Quadlet and docs"`
