# SDD ledger — plan: /home/user/EarningAggregator/docs/superpowers/plans/2026-12-06-earnings-aggregator.md

Spec: docs/superpowers/specs/2026-12-06-earnings-aggregator-design.md (reachable, binding).
Branch: claude/magical-johnson-rujhiv (worked in place, see ruling 0).
Toolchain here: go 1.24.7, node 22 / npm 10; no podman, no `ip`; docker CLI present but no daemon assumed. Tests must use fakes.
Models: sonnet for implementers/reviewers; opus for Tasks 4, 5, 10 (leak-critical); fable (else opus) for the final review.

## Rulings (pre-flight)
- Ruling 0: no separate git worktree — the session already works on its dedicated branch in an isolated cloud container, and the system instructions require committing on this branch — costs nothing if wrong.
- Ruling 1: `uplink.Plan.Commands()` returns `[]Cmd{Args []string; Stdin string; BestEffort bool}` (not `[][]string`). Stale-state flush is ONE best-effort `ip -force -batch -` for slots 1..250; the nft ruleset is a `nft -f -` Cmd whose Stdin is `Plan.NFT`, which begins `table ip earnings` / `delete table ip earnings` (atomic, idempotent). nft chains: postrouting nat priority 100, forward filter priority -10. — Tasks 4/5 contradicted each other on where the ruleset goes and could not express "ignore failure"; — plan text patched, costs a re-patch if wrong.
- Ruling 2: `earnings plan` prints a runnable shell script (set -e, heredocs for Stdin, `|| true` for BestEffort). Spike script (Task 6) must be run with the service stopped (flush batch clears every slot). — Task 6 consumes Task 5 output.
- Ruling 3: `engine.Engine` gains `ListNetworks(ctx) ([]string, error)` (networks labelled `earnings.managed=true`; label set by EnsureNetwork) and the Fake supports it. — Task 10 teardown of orphan networks was impossible without it.
- Ruling 4: `/api/providers` has no per-provider `earnings` field (UI uses `snapshot.earnings != nil`); `configured` = every field saved; `termsAcceptedAt` null until terms posted. — the field had no defined source.
- Ruling 5: a saved connection whose interface is missing has `Kind` `other`. Task 13 must keep the `plan` subcommand.
- Plan edits for rulings 1-5 committed on the branch before Task 1 dispatch.

## Pre-flight scan
| Pair / task | Produces vs consumes | Finding |
|---|---|---|
| T1–T5–T13 (main.go) | T1 creates, T5 adds `plan`, T13 rewrites | T13 must keep `plan` — ruling 5 |
| T2–T3 | settings key `admin.hash` | consistent |
| T2–T10/11/12 | store types and errors | consistent |
| T3–T11–T12 | `api.Deps` grows by task | patched earlier: T3 has Store, Auth, Now only |
| T4–T5 | Plan/Commands vs Apply | conflict (ruleset delivery, ignorable flush) — rulings 1, 2 |
| T5–T6 | `earnings plan` output used by spike | script format — ruling 2 |
| T5–T10 | Link/Discover/Runner/FSExists | consistent |
| T7–T10 | Engine, Fake, labels | `ListNetworks` missing — ruling 3 |
| T8–T10 | `Container()` leaves Network/DNS/labels for the reconciler | consistent (T10 sets them) |
| T9–T10–T11 | Checker, FindDuplicates | consistent |
| T10–T11–T12 | Controller/Snapshot JSON | consistent after ruling 4 |
| T11–T14–T16 | JSON shapes vs `types.ts` | consistent; Interface shape in T11 |
| T12–T14–T15 | `/api/me`, SSE | consistent |
| T13–T14 | embed dist placeholder vs `make build` | consistent |
| T1,T2,T3,T6,T8,T9,T13–T17 internal | tests vs code, files created vs touched | self-consistent |
| T4,T5,T7,T10,T12 internal | see rulings | fixed by rulings 1-4 |
No plan-mandated rubric defects found.

## Progress
Task 1: complete (commits a8c07e7..61f13d9, review clean)
  Minor, carried: (T5) `config.Load` ignores positional args and `flag` stops at the first non-flag, so `main` must dispatch the `plan` subcommand BEFORE calling Load; (T13) parse errors print twice (flag pkg + main) — fix while rewriting main; nil `env` func panics (production passes os.Getenv).
Task 2: implemented 857bd8c + fix be2f417 (review pending, base 61f13d9)
  Ruling: iface pattern is `^[A-Za-z0-9_][A-Za-z0-9._-]{0,14}$` in Tasks 2 and 4 (rejects -x . ..) — brief regex accepted `-x`; plan patched in 30bdf59; costs nothing.
  Chosen signatures (carry into later dispatches): UpdateConnection(ctx,id,ConnectionPatch)(Connection,error); UpsertDevice(...)(Device,error); AddEvent(ctx, level string, connID *int64, msg string) error; GetAccount -> ErrNotFound when none; (*Store).Close(); ErrInvalid is carried by *InvalidError{Field, Reason} (use errors.As for the API's `field`); modernc.org/sqlite pinned v1.46.1 (go.mod go 1.24.0).
Task 2: review 1 (base 61f13d9, head be2f417): spec ✅, quality "Needs fixes" — 1 Important in loop, 1 plan-mandated ruled, 6 Minor deferred.
  Ruling: IPCheckURL(ctx) string swallowing a DB read error and returning the default — the plan fixes the signature and the failure also takes the whole store (and so the reconciler) down; the only effect is one echo request to the default URL — keep as is, final review to re-check; costs a request to api.ipify.org on a DB fault if wrong.
  Task 2: minor (deferred): no concurrency test for CreateConnection slot allocation (relies on SetMaxOpenConns(1); add comment/test).
  Task 2: minor (deferred): AddEvent truncation over-trims on invalid UTF-8 (events.go:35-40); use utf8.RuneStart.
  Task 2: minor (deferred): GetAccount can return nil Fields after SaveAccount(nil) (accounts.go:74).
  Task 2: minor (deferred): createKey not atomic for concurrent creator; empty key file after crash needs manual delete (seal.go:51-76).
  Task 2: minor (deferred): hand-rolled itoa in store_test.go:264-272; use strconv.
  Task 2: minor (deferred): ListConnections/ListDevices return nil slices when empty -> API handlers (Tasks 11/12) must normalise to [] not null.
Task 2: fix round 1/5 (1 addressed, 0 open — WAL/SHM sidecars world-readable; commits be2f417..fbd9360)
  Task 2: minor (deferred): store_test.go uses syscall.Umask (Unix-only test file; fine for v1).
Task 2: complete (commits 61f13d9..fbd9360, review clean after 1 fix round)
Task 3: implemented 4e3bad0 (review pending, base fbd9360)
  Ruling: global (not per-IP) login rate limit accepted — brief says "5 failures in a minute"; per-IP needs a trusted source address; any LAN user can lock sign-in for ~1 minute, existing sessions unaffected — costs a short lockout if abused.
  Carry to Task 14: `onUnauthorized` must NOT fire for a 401 from POST /api/login or /api/setup (wrong password is 401 with field "password"). Setup/login return 200 {"setupDone":true,"authenticated":true}; logout 200 {"ok":true}. Cookie Secure only over TLS or X-Forwarded-Proto: https. x/crypto pinned v0.43.0 (go stays 1.24.0).
Task 3: review clean (spec ✅, approved; 0 Critical/Important; 8 Minor deferred), commits fbd9360..4e3bad0
  Task 3: minor (deferred): api.go:4 stale package doc; api.go:108 trailing-data 400 vs 413; auth_handlers.go:99 X-Forwarded-Proto exact/case-sensitive match; api.go:147 writeList unused outside tests and api.go:168-169 plain-ErrInvalid branch returns err.Error() to client; Retry-After fixed 60s; duplicated `clock` test helper (auth_test.go:23-40, api_test.go:26-43); router edge cases (HEAD/OPTIONS, /api/me/, /api/../x, /API/) untested; setup-once guard is an in-process mutex only (store-level insert-if-absent would be stronger).
  Task 3: argon2id (64 MiB, t=3, p=2) measured ~130 ms on a desktop only — add a login-time check on the Pi to docs/pi-verification.md (Task 17) and the final review.
Task 3: complete (commits fbd9360..4e3bad0, review clean)
Task 4: implemented ba3b5cd (DONE_WITH_CONCERNS; review pending, base 4e3bad0)
  Ruling: per-slot command order is routes (blackhole, then real) BEFORE `ip rule add` — an empty table behind a live rule falls through to main (leak); safer than the brief's order, golden file regenerated — costs a golden/plan-text edit if reviewer disagrees. Plan text for T4 says rule first; patch if kept.
  Ruling: `BuildPlan` errors on a gateway that is valid but not IPv4 — T10 must pass only IPv4 gateways (or treat others as unknown).
  Open for reviewer: flush-then-add window (every apply flushes all 250 slots; old nft drop covers existing conns, but first apply/changed iface has no barrier) — T10 must apply before starting any container and stop a connection's container before changing/removing its rules.
  NoConns: Commands() = ip flush + nft `delete table ip earnings` (not literally len==1).
Task 4: review 1 (base 4e3bad0, head ba3b5cd): spec ❌ (route-before-rule order differs from ruling), quality Needs fixes — 1 Important (plan-mandated: nft applied last leaves a leak window on first apply/changed iface), 5 Minor.
  Ruling: accept routes-before-rule order (plan patched).
  Ruling: Commands() order becomes (1) nft -f - (2) BestEffort flush batch (3) per-slot routes then rule — the nft forward drop depends only on oifname strings, so applying it first guards every subnet through the flush window; costs a golden/test-index edit if wrong. Plan patched (golden = Commands()[2:], FlushBatch = Commands()[1]).
  Ruling: a valid non-IPv4 gateway (after Unmap) is treated as unknown (blackhole only), not a whole-plan error — one odd gateway must not strip rules from every connection (Review Focus 1). Plan patched.
  Ruling: rename TestPlan_NoConns_OnlyFlush -> TestPlan_NoConns_NoPerConnectionCommands; flush test also asserts all `rule del` lines precede all `route flush` lines.
  Task 4: minor (deferred): Commands() trusts a hand-built Plan (Route.Dev, NFT unchecked; orphan-table routes silently dropped) — T5/T10 must only use BuildPlan output; consider unexporting fields.
  Task 4: minor (deferred): Subnet/TableID exported without range checks (byte(slot) wraps outside 0..255).
Task 4: fix round 1/5 (5 addressed, 0 open — nft first, route-before-rule accepted, non-IPv4 gateway unknown, flush order assertion, test rename; commits ba3b5cd..438cd75)
  Task 4: minor (deferred): plan_test.go:208 NoConns failure message prints cmds[1].Stdin, should be cmds[0].Stdin (message only).
Task 4: complete (commits 4e3bad0..438cd75, review clean after 1 fix round)
  Carry to T5/T10: Commands() order is nft, flush, per-slot routes+rule; Apply stops at the first non-BestEffort failure (nft failing means nothing else was touched). T10 must apply before starting any container and stop a connection's container before changing/removing its rules. Plan must come from BuildPlan.
Task 5: dispatched (opus, base 438cd75, agent af882c8a004ef4165)
  Ruling: `Runner` gains `Stream(ctx, name, args...) (<-chan string, error)` and FakeRunner gains `RespondLines` — `Watch` must read `ip monitor` line by line and `Run` only returns stdout at exit; plan patched; T10 uses FakeRunner so it is unaffected.
  Ruling: `plan` subcommand marks the link up whenever --iface is given (gateway optional); invalid input exits 2.
Task 5: implemented a7ee5d3 (DONE_WITH_CONCERNS, 5 minor observations; review pending, base daa9e70, reviewer a41816a3623d939f0)
Task 5: review clean (spec ✅, approved; 0 Critical/Important; 6 Minor deferred), commits daa9e70..a7ee5d3
  Task 5: minor (deferred): runner.go:897-904 scanner error (line >64 KiB) goes to cmd.Wait while ip monitor still writes -> stream may hang; drain pipe or kill before Wait.
  Task 5: minor (deferred): runner.go:876-878 real runner appends stderr (nft echoes ruleset lines) to the Apply error; doc comment "never its Stdin" holds for the fake only — reword or cap to first line.
  Task 5: minor (deferred): watch_test.go — "stream ends while ctx live, then restart" untested (only Stream error case).
  Task 5: minor (deferred): discover.go:499-507 empty/whitespace `ip -j` output fails discovery ("unexpected end of JSON input"); treat as `[]` (Review Focus 3).
  Task 5: minor (deferred): main.go:86-88 `--slot 0` says "required"; watch.go:1258 time.After leaves a 5 s timer.
  Carry: Discover returns links sorted by name; up = UP and LOWER_UP; a trunk parent (eth0) is listed as `ethernet` — T11 (interfaces API) / UI should not offer an interface that has VLAN children, or let the owner choose (decide in T11). Watch kicks once after a restart. Runner has Run+Stream; FakeRunner has RespondLines.
Task 5: complete (commits daa9e70..a7ee5d3, review clean)
Task 6: dispatched (sonnet, base a7ee5d3, agent aeefcd1e0e7859894)
Task 6: implemented 75fc3c6 (DONE_WITH_CONCERNS: shellcheck missing, dns check uses unique .invalid lookup, fully-qualified curl image, extra test file; review pending, base a7ee5d3)
Task 6: review 1 (base a7ee5d3, head 75fc3c6): spec ✅ (3 accepted deviations: unique .invalid DNS probe, docker.io/ curl image, extra test file), quality Needs fixes — 1 Important (SIGPIPE in cleanup when `| tee` dies leaves rules/routes/nft table; fix: trap '' PIPE + tolerate log failures + test), 7 Minor.
  Ruling: also fix minor 1 (qualify docker.io/honeygain/honeygain — avoids a false arch-image FAIL) and minor 2 (service guard: any unit state except inactive/failed/not-found counts as running) in the same round — cheap, one-shot script on the owner's device.
  Task 6: minor (deferred): ip_forward=1 left on (save/restore); run_capture no kill fallback (timeout -k); kill-switch PASS cannot be told from an echo outage (add control request re-adding the route); tmp dir created before trap; shellcheck not run (run on the Pi/CI); service/unit name `earnings` is assumed (no unit file exists yet — T17 must use the same names or update the script).
Task 6: fix round 1/5 (3 addressed, 0 open — SIGPIPE-safe cleanup, docker.io/ Honeygain image, service guard states; commits 75fc3c6..78f1307)
  Task 6: minor (deferred): docs/spike.md:80-81 still lists "short-name resolution" as a pull failure cause; docs/spike.md:69-72 over-long line.
  Ruling: Task 8 image is `docker.io/honeygain/honeygain` (fully qualified) — podman cannot resolve a short name non-interactively; plan patched (re-reviewer's out-of-scope observation).
  Carry: spike script assumes systemd unit/container name `earnings` and a pi-spike.sh heads-up to the owner is due: tell her to run `sudo scripts/spike/pi-spike.sh <iface> <gateway>` with the service stopped, and to run shellcheck.
Task 6: complete (commits a7ee5d3..78f1307, review clean after 1 fix round)
Task 7: dispatched (sonnet, base 2f02185, agent a2d267056badd0a9e)
  Rulings in dispatch: /v1.41/ paths, libpod only for _ping and networks/create; engine errors never include request bodies (Args holds the provider password); Fake gains SetRunning/Containers/FailNext/SetLogs for T10; Logs demuxes the 8-byte frame stream.
Task 7: implemented a074729 (DONE_WITH_CONCERNS; review pending, base 2f02185). Carry to T10: redact provider secret values from any engine error before AddEvent/log/API (engine passes <=200 bytes of the engine's own error body).
Task 7: review 1 (base 2f02185, head a074729): spec ✅, quality Needs fixes — 1 Important (plan-mandated judgment: EnsureContainer force-removes a same-named container that lacks earnings.managed=true), 10 Minor.
  Ruling: refuse (error, touch nothing) when a same-named container exists without earnings.managed=true — removing something the owner did not create through this app is destructive and irreversible; the brief's "recreate if hash differs" now applies to managed containers only. Costs a refused start with a clear message if the owner reuses a name (names are ea-<provider>-<slot>).
  Ruling (ruled-in minors): isPodman returns (and does not cache) any status other than 200/404 (a DNS-on network on Podman would leak lookups); empty Network refused (default bridge bypasses pinning); Fake.Logs on a missing container errors like the client; soften the "Docker also works" doc claims.
  Task 7: minor (deferred): probe mutex held across HTTP call; Logs/do read limit 16 MiB silently truncates oldest-first; Fake parity (container on a missing network, RemoveNetwork with attached containers); engine error text (<=200 bytes) is not redacted — T10 redacts; PullImage returns nil on a clean short close; Fake log callback runs outside the lock (concurrent callers possible).
  Possible issue for the final review / T17: `/v1.41/` may be below the minimum API version of Docker Engine 29+; Podman is the target and unaffected — docs must say Podman first.
Task 7: fix round 1/5 (5 addressed, 0 open — foreign-container refusal, probe 200/404 only and uncached errors, empty Network refused, Fake.Logs not-found, doc claims softened; commits a074729..fbdcce4)
  Carry to T10: Docker.StopContainer/RemoveContainer do not check earnings.managed — T10 must only pass names it derives itself (ea-<provider>-<slot>) or got from ListContainers. EnsureContainer returns an error for an unmanaged same-named container: T10 should record it as an event on that connection (Needs attention), not retry-loop silently. Engine HTTP errors include <=200 bytes of the engine's text: redact provider secrets.
Task 7: complete (commits 2f02185..fbdcce4, review clean after 1 fix round)
Task 8: dispatched (sonnet, base fbdcce4, agent abb651567a6f40f38)
  Rulings in dispatch: Container gate order = device name, slot 1..250, terms, missing field, invalid field (NUL/non-UTF-8, new ErrInvalidField, key only); store.validateDeviceName exported as store.ValidateDeviceName (no duplicated pattern); registry panics on empty/duplicate ID; values never trimmed; no error may contain the password.
Task 8: implemented d1f47c0 (DONE_WITH_CONCERNS minor; review pending, base fbdcce4)
Task 8: review clean (spec ✅, approved; 0 Critical/Important; 7 Minor), commits fbdcce4..d1f47c0
  Task 8: minor (deferred): Container doc (provider.go:62-67) omits the provider-mismatch refusal; gate-order test (honeygain_test.go:252-255) does not pin slot-before-fields; no non-aliasing Args test; NewRegistry(nil) nil-derefs instead of a clear panic.
  Carry to T12: trim the EMAIL (not the password) at the API input boundary. Carry to T17 docs/pi-verification.md and the final review: test a password starting with `-` and one equal to a real flag (`-tou-accept`) against the real Honeygain client on the Pi; if it fails the only fix is a `-pass=<p>` form (do not change speculatively). The password lives in argv (ps / podman inspect): nothing may ever log or print a ContainerSpec or its Args.
  store.ValidateDeviceName is exported (use it in T11 for the device-name field errors); store.MaxSlot = 250.
Task 8: complete (commits fbdcce4..d1f47c0, review clean)
Task 9: dispatched (sonnet, base d1f47c0, agent a6e6c4aa0a75c3d2a)
  Rulings in dispatch: SO_BINDTODEVICE via stdlib syscall (no new module); tcp4 only; no proxy, no redirects; an echo answer is accepted only if IPv4 global unicast and not private (a bogus 127.0.0.1 answer must never create a duplicate); name resolution uses the system resolver (the echo connection alone is pinned — verify on the Pi); timeout is a package variable for tests.
Task 9: implemented 6e721d7 (DONE_WITH_CONCERNS: sandbox limits; review pending, base d1f47c0)
Task 9: review clean (spec ✅, approved; 0 Critical/Important; 7 Minor), commits d1f47c0..6e721d7
  Task 9: minor (deferred): TestCheckStalledBodyTimesOut asserts only err != nil (add DeadlineExceeded); no tcp4-forcing test; Timeout is an exported mutable global; answer rule still admits 100.64.0.0/10 and 240.0.0.0/4; ErrUnsupported is separate from errors.ErrUnsupported; FindDuplicates Unmap undocumented.
  Carry to T10/T13: DNS for the echo host uses the system resolver (may leave by the default line); Check's Timeout is 10 s; NewBound's binding is only proven against `lo` here — verify on the Pi.
Task 9: complete (commits d1f47c0..6e721d7, review clean)
Task 10: dispatched (opus, base 6e721d7, agent a94429a647cab386b)
  Ruling: Tick order amended (plan's "fixed order" is superseded, the plan text is NOT patched — see here): orphan containers (no connection / no device row / interface changed since last applied plan) are stopped+removed BEFORE the plan is applied, because Commands() replaces the nft table with only current subnets and a still-running orphan would otherwise have no drop and no policy rule (leak window); networks are removed last. Plan applied always on first Tick, skipped when unchanged.
  Ruling: DryRun still runs Discover (read-only `ip -j`), but no Apply and no engine call.
  Ruling: StateInput gains NeedsAccount (attention cause: wanted device blocked by terms/missing fields); a connection with no wanted devices is `online` ("No devices are running here.").
  Ruling: IP check failure => IP unknown, never starts AND never stops a running device; duplicates are decided from known IPs only; running device that becomes a duplicate IS stopped.
  Ruling: engine error text is redacted (secret field values >=3 chars -> ***) before AddEvent/Log/Reason/Snapshot; nothing logs a ContainerSpec/Args.
  Ruling: Earnings summed across providers with accepted terms; any ErrNotSupported leaves Snapshot.Earnings nil.
Task 10: implemented 8a2bdef (pushed). PAUSED at the owner's request while the implementer (a94429a647cab386b, stopped) was writing task-10-report.md — NO report exists, its test results are UNVERIFIED by me, no review yet.
  RESUME: (1) `go vet ./... && go test -count=1 ./... && go test -race -count=3 ./internal/reconcile`; (2) if green, have the implementer write the report (SendMessage a94429a647cab386b, or re-dispatch opus with brief task-10-brief.md and the Task 10 decisions above); if red, resume it with the failures; (3) review package base 6e721d7 head 8a2bdef (`scripts/review-package`), opus task reviewer (focus: leak window / tick order, IP-check-never-starts-or-stops, redaction, crash loop, DryRun, races); (4) fix loop; then Tasks 11-17 and the final review (task #18).
