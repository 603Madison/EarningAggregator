package reconcile

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/603madison/earningaggregator/internal/engine"
	"github.com/603madison/earningaggregator/internal/provider"
	"github.com/603madison/earningaggregator/internal/provider/honeygain"
	"github.com/603madison/earningaggregator/internal/store"
)

func TestTick_AppliesPlanBeforeAnyContainer(t *testing.T) {
	h := newHarness(t)
	h.ready(2)
	m := h.mark()
	h.mustTick()
	lines := h.since(m)
	lastPlan, firstEnsure := -1, -1
	for i, l := range lines {
		if isPlanLine(l) {
			lastPlan = i
		}
		if firstEnsure < 0 && strings.HasPrefix(l, "eng: ensure-container") {
			firstEnsure = i
		}
	}
	if lastPlan < 0 || firstEnsure < 0 {
		t.Fatalf("missing plan or container start:\n%s", strings.Join(lines, "\n"))
	}
	if lastPlan > firstEnsure {
		t.Fatalf("plan command at %d after first ensure-container at %d:\n%s", lastPlan, firstEnsure, strings.Join(lines, "\n"))
	}
	if !strings.HasPrefix(lines[lastPlan], "run: ip -4 rule add priority 10002") {
		t.Fatalf("last plan command is %q, want the slot 2 rule", lines[lastPlan])
	}
	if !h.running("ea-honeygain-1") || !h.running("ea-honeygain-2") {
		t.Fatalf("containers not running: %+v", h.eng.Containers())
	}
}

func TestTick_ApplyFailure_StartsNothing(t *testing.T) {
	h := newHarness(t)
	h.ready(1)
	h.run.Fail("nft -f -", errBoom)
	if err := h.tick(); err == nil {
		t.Fatal("Tick succeeded with a failing apply")
	}
	for _, c := range h.eng.Calls() {
		if strings.HasPrefix(c, "EnsureContainer") || strings.HasPrefix(c, "EnsureNetwork") {
			t.Fatalf("engine call %q after a failed apply", c)
		}
	}
	ev := h.events()
	if len(ev) == 0 || ev[0].Level != "error" {
		t.Fatalf("no error event for the failed apply: %+v", ev)
	}
	// The next tick retries the apply even though the plan did not change.
	h.run.Respond("nft -f -", "")
	m := h.mark()
	h.mustTick()
	if indexOf(h.since(m), "run: nft -f -") < 0 {
		t.Fatal("apply not retried after a failure")
	}
	if !h.running("ea-honeygain-1") {
		t.Fatal("container not started once the apply worked")
	}
}

func TestTick_LinkDown_StopsOnlyThatConnection_PlanKeepsBlackhole(t *testing.T) {
	h := newHarness(t)
	conns := h.ready(2)
	h.mustTick()
	h.setLinks(link{name: "eth0", up: true, gw: "192.168.1.1"}, link{name: "eth1", up: false, gw: "192.168.2.1"})
	h.clock.Advance(5 * time.Second)
	m := h.mark()
	h.mustTick()
	lines := h.since(m)
	if indexOf(lines, "eng: stop ea-honeygain-2") < 0 {
		t.Fatalf("eth1's container not stopped:\n%s", strings.Join(lines, "\n"))
	}
	if count(lines, "eng: stop ea-honeygain-1") != 0 || !h.running("ea-honeygain-1") {
		t.Fatal("eth0's container was stopped")
	}
	if indexOf(lines, "run: ip -4 route add blackhole default metric 4096 table 102") < 0 {
		t.Fatalf("slot 2 lost its blackhole:\n%s", strings.Join(lines, "\n"))
	}
	if indexOf(lines, "run: ip -4 rule add priority 10002 from 10.89.2.0/24 lookup 102") < 0 {
		t.Fatal("slot 2 lost its rule")
	}
	for _, l := range lines {
		if strings.Contains(l, "via") && strings.HasSuffix(l, "table 102") {
			t.Fatalf("slot 2 still routed while down: %q", l)
		}
	}
	if s := h.connStatus(conns[1].ID); s.State != StateOffline || s.Reason != ReasonLinkDown {
		t.Fatalf("eth1 state = %q %q", s.State, s.Reason)
	}
	if s := h.connStatus(conns[0].ID); s.State != StateOnline {
		t.Fatalf("eth0 state = %q %q", s.State, s.Reason)
	}
}

func TestTick_VanishedInterface_OfflineNoStart(t *testing.T) {
	h := newHarness(t)
	conns := h.ready(1)
	h.setLinks() // eth0 is gone
	m := h.mark()
	h.mustTick()
	if n := count(h.since(m), "eng: ensure-container"); n != 0 {
		t.Fatalf("%d containers started on a missing interface", n)
	}
	s := h.connStatus(conns[0].ID)
	if s.State != StateOffline || s.Reason != ReasonIfaceMissing || s.Kind != "other" {
		t.Fatalf("status = %+v", s)
	}
	if h.ip.count("eth0") != 0 {
		t.Fatal("IP checked on a missing interface")
	}
}

func TestTick_GatewayChange_RoutesFollow(t *testing.T) {
	h := newHarness(t)
	h.ready(1)
	h.mustTick()
	if h.ip.count("eth0") != 1 {
		t.Fatalf("IP checks = %d", h.ip.count("eth0"))
	}
	h.setLinks(link{name: "eth0", up: true, gw: "192.168.1.254"})
	h.clock.Advance(5 * time.Second)
	m := h.mark()
	h.mustTick()
	lines := h.since(m)
	if indexOf(lines, "run: ip -4 route add default via 192.168.1.254 dev eth0 metric 10 table 101") < 0 {
		t.Fatalf("new gateway not routed:\n%s", strings.Join(lines, "\n"))
	}
	if h.ip.count("eth0") != 2 {
		t.Fatalf("IP not re-checked after the gateway changed: %d checks", h.ip.count("eth0"))
	}
	// Unchanged plan: not applied again.
	h.clock.Advance(5 * time.Second)
	m = h.mark()
	h.mustTick()
	for _, l := range h.since(m) {
		if isPlanLine(l) {
			t.Fatalf("unchanged plan applied again: %q", l)
		}
	}
}

func TestTick_GatewayOverrideUsed(t *testing.T) {
	h := newHarness(t)
	h.account(true)
	c, err := h.st.CreateConnection(h.ctx, "Line 1", "eth0", "10.0.0.254")
	if err != nil {
		t.Fatal(err)
	}
	h.device(c.ID, "pi-1", store.WantedRunning)
	h.ip.set("eth0", "203.0.113.1")
	h.setLinks(link{name: "eth0", up: true}) // no gateway discovered
	m := h.mark()
	h.mustTick()
	if indexOf(h.since(m), "run: ip -4 route add default via 10.0.0.254 dev eth0 metric 10 table 101") < 0 {
		t.Fatal("override gateway not routed")
	}
	if !h.running("ea-honeygain-1") {
		t.Fatal("device not started with an override gateway")
	}
}

func TestTick_NoGateway_Attention(t *testing.T) {
	h := newHarness(t)
	conns := h.ready(1)
	h.setLinks(link{name: "eth0", up: true})
	h.mustTick()
	if s := h.connStatus(conns[0].ID); s.State != StateAttention || s.Reason != ReasonNoGateway {
		t.Fatalf("status = %q %q", s.State, s.Reason)
	}
	if len(h.eng.Containers()) != 0 || h.ip.count("eth0") != 0 {
		t.Fatal("started or checked without a gateway")
	}
}

func TestTick_DuplicateIP_LaterDeviceNotStarted(t *testing.T) {
	h := newHarness(t)
	conns := h.ready(2)
	h.ip.set("eth1", "203.0.113.1")
	h.mustTick()
	if !h.running("ea-honeygain-1") || h.running("ea-honeygain-2") {
		t.Fatalf("containers = %+v", h.eng.Containers())
	}
	s := h.connStatus(conns[1].ID)
	if s.State != StateAttention || s.Reason != ReasonDuplicate {
		t.Fatalf("status = %q %q", s.State, s.Reason)
	}
	if s.Devices[0].Reason != ReasonDuplicate {
		t.Fatalf("device reason = %q", s.Devices[0].Reason)
	}
	if s := h.connStatus(conns[0].ID); s.State != StateOnline {
		t.Fatalf("owner state = %q", s.State)
	}
}

func TestTick_IPCheckError_NoStartNoStop_NotDuplicate(t *testing.T) {
	h := newHarness(t)
	conns := h.ready(2)
	h.ip.set("eth0", "")
	h.ip.set("eth1", "")
	m := h.mark()
	h.mustTick()
	lines := h.since(m)
	if count(lines, "eng: ensure-container") != 0 || count(lines, "eng: stop") != 0 {
		t.Fatalf("started or stopped with unknown IPs:\n%s", strings.Join(lines, "\n"))
	}
	for _, c := range conns {
		s := h.connStatus(c.ID)
		if s.State != StateStarting || s.Reason != ReasonCheckingIP || s.PublicIP != "" {
			t.Fatalf("status = %+v", s)
		}
	}
	// A failed check is retried at most every 30 s.
	h.clock.Advance(10 * time.Second)
	h.mustTick()
	if h.ip.count("eth0") != 1 {
		t.Fatalf("failed check retried after 10 s (%d checks)", h.ip.count("eth0"))
	}
	h.clock.Advance(20 * time.Second)
	h.ip.set("eth0", "203.0.113.1")
	h.mustTick()
	if h.ip.count("eth0") != 2 || !h.running("ea-honeygain-1") {
		t.Fatalf("not retried after 30 s or not started: %d checks", h.ip.count("eth0"))
	}
}

func TestTick_RunningDeviceKeepsRunningWhenIPCheckFails(t *testing.T) {
	h := newHarness(t)
	conns := h.ready(1)
	h.mustTick()
	if !h.running("ea-honeygain-1") {
		t.Fatal("not started")
	}
	h.ip.set("eth0", "")
	h.clock.Advance(2 * time.Minute)
	m := h.mark()
	h.mustTick()
	if h.ip.count("eth0") != 2 {
		t.Fatalf("IP not re-checked after 2 minutes: %d", h.ip.count("eth0"))
	}
	if count(h.since(m), "eng: stop") != 0 || !h.running("ea-honeygain-1") {
		t.Fatal("running device stopped because the IP check failed")
	}
	s := h.connStatus(conns[0].ID)
	if s.PublicIP != "" {
		t.Fatalf("stale IP kept: %q", s.PublicIP)
	}
	if !s.Devices[0].Running {
		t.Fatal("snapshot says not running")
	}
}

func TestTick_RunningDeviceStoppedWhenItBecomesDuplicate(t *testing.T) {
	h := newHarness(t)
	conns := h.ready(2)
	h.mustTick()
	h.ip.set("eth1", "203.0.113.1")
	h.clock.Advance(2 * time.Minute)
	m := h.mark()
	h.mustTick()
	lines := h.since(m)
	if indexOf(lines, "eng: stop ea-honeygain-2") < 0 || h.running("ea-honeygain-2") {
		t.Fatalf("duplicate not stopped:\n%s", strings.Join(lines, "\n"))
	}
	if !h.running("ea-honeygain-1") {
		t.Fatal("owner stopped")
	}
	if s := h.connStatus(conns[1].ID); s.State != StateAttention || s.Reason != ReasonDuplicate {
		t.Fatalf("status = %q %q", s.State, s.Reason)
	}
}

func TestTick_TermsNotAccepted_ReasonShown(t *testing.T) {
	h := newHarness(t)
	h.account(false)
	c := h.conn("Line 1", "eth0")
	h.device(c.ID, "pi-1", store.WantedRunning)
	h.ip.set("eth0", "203.0.113.1")
	h.setLinks(link{name: "eth0", up: true, gw: "192.168.1.1"})
	h.mustTick()
	if len(h.eng.Containers()) != 0 {
		t.Fatal("started without accepted terms")
	}
	s := h.connStatus(c.ID)
	if s.State != StateAttention || s.Reason != ReasonNeedsAccount {
		t.Fatalf("status = %q %q", s.State, s.Reason)
	}
	if got := s.Devices[0].Reason; got != "Accept Honeygain's terms to start it." {
		t.Fatalf("device reason = %q", got)
	}
}

func TestTick_MissingFields_ReasonShown(t *testing.T) {
	h := newHarness(t)
	if err := h.st.AcceptTerms(h.ctx, "honeygain", h.clock.Now()); err != nil {
		t.Fatal(err)
	}
	c := h.conn("Line 1", "eth0")
	h.device(c.ID, "pi-1", store.WantedRunning)
	h.ip.set("eth0", "203.0.113.1")
	h.setLinks(link{name: "eth0", up: true, gw: "192.168.1.1"})
	h.mustTick()
	if got := h.connStatus(c.ID).Devices[0].Reason; got != "Add your Honeygain email and password." {
		t.Fatalf("device reason = %q", got)
	}
}

func TestTick_PausedDevice_Stopped(t *testing.T) {
	h := newHarness(t)
	conns := h.ready(1)
	h.mustTick()
	h.device(conns[0].ID, "pi-1", store.WantedPaused)
	h.clock.Advance(5 * time.Second)
	m := h.mark()
	h.mustTick()
	if indexOf(h.since(m), "eng: stop ea-honeygain-1") < 0 || h.running("ea-honeygain-1") {
		t.Fatal("paused device not stopped")
	}
	s := h.connStatus(conns[0].ID)
	if s.Devices[0].Reason != ReasonPaused || s.Devices[0].Running {
		t.Fatalf("device = %+v", s.Devices[0])
	}
	if s.State != StateOnline || s.Reason != ReasonNoDevices {
		t.Fatalf("status = %q %q", s.State, s.Reason)
	}
	// Stopping on purpose is not a crash.
	for i := 0; i < 4; i++ {
		h.clock.Advance(time.Minute)
		h.mustTick()
	}
	if h.r.crashes.Looping(devKey{conn: conns[0].ID, provider: "honeygain"}, h.clock.Now()) {
		t.Fatal("a stop on purpose counted as a crash")
	}
}

func TestTick_PausedConnection_StopsDevices(t *testing.T) {
	h := newHarness(t)
	conns := h.ready(1)
	h.mustTick()
	off := false
	if _, err := h.st.UpdateConnection(h.ctx, conns[0].ID, store.ConnectionPatch{Enabled: &off}); err != nil {
		t.Fatal(err)
	}
	h.clock.Advance(5 * time.Second)
	h.mustTick()
	if h.running("ea-honeygain-1") {
		t.Fatal("device on a paused connection still running")
	}
	if s := h.connStatus(conns[0].ID); s.State != StatePaused || s.Reason != ReasonPaused {
		t.Fatalf("status = %q %q", s.State, s.Reason)
	}
}

func TestTick_CrashLoop_Attention(t *testing.T) {
	h := newHarness(t)
	conns := h.ready(1)
	h.mustTick()
	for i := 1; i <= 3; i++ {
		h.eng.SetRunning("ea-honeygain-1", false)
		h.clock.Advance(time.Minute)
		m := h.mark()
		h.mustTick()
		started := count(h.since(m), "eng: ensure-container") > 0
		if i < 3 && !started {
			t.Fatalf("not restarted after crash %d", i)
		}
		if i == 3 && started {
			t.Fatal("restarted after the third crash in 10 minutes")
		}
	}
	s := h.connStatus(conns[0].ID)
	if s.State != StateAttention || s.Reason != ReasonCrashLoop || s.Devices[0].Reason != ReasonCrashLoop {
		t.Fatalf("status = %+v", s)
	}
	h.clock.Advance(4*time.Minute + 59*time.Second)
	m := h.mark()
	h.mustTick()
	if count(h.since(m), "eng: ensure-container") != 0 {
		t.Fatal("retried before 5 minutes")
	}
	h.clock.Advance(time.Second)
	m = h.mark()
	h.mustTick()
	if count(h.since(m), "eng: ensure-container") != 1 || !h.running("ea-honeygain-1") {
		t.Fatal("not retried after 5 minutes")
	}
}

func TestTick_DeletedConnection_ContainersThenNetwork(t *testing.T) {
	h := newHarness(t)
	conns := h.ready(2)
	h.mustTick()
	if err := h.st.DeleteConnection(h.ctx, conns[1].ID); err != nil {
		t.Fatal(err)
	}
	h.clock.Advance(5 * time.Second)
	m := h.mark()
	h.mustTick()
	lines := h.since(m)
	rc, rn := indexOf(lines, "eng: remove-container ea-honeygain-2"), indexOf(lines, "eng: remove-network ea-net-2")
	if rc < 0 || rn < 0 || rc > rn {
		t.Fatalf("container %d, network %d:\n%s", rc, rn, strings.Join(lines, "\n"))
	}
	if count(lines, "eng: remove-network ea-net-1") != 0 || !h.running("ea-honeygain-1") {
		t.Fatal("the remaining connection was touched")
	}
	if len(h.r.Snapshot().Connections) != 1 {
		t.Fatal("deleted connection still in the snapshot")
	}
}

func TestTick_DeletedConnection_ContainerStoppedBeforePlanApplied(t *testing.T) {
	h := newHarness(t)
	conns := h.ready(2)
	h.mustTick()
	if err := h.st.DeleteConnection(h.ctx, conns[1].ID); err != nil {
		t.Fatal(err)
	}
	h.clock.Advance(5 * time.Second)
	m := h.mark()
	h.mustTick()
	lines := h.since(m)
	stop, rm := indexOf(lines, "eng: stop ea-honeygain-2"), indexOf(lines, "eng: remove-container ea-honeygain-2")
	firstPlan := -1
	for i, l := range lines {
		if isPlanLine(l) {
			firstPlan = i
			break
		}
	}
	if stop < 0 || rm < 0 || firstPlan < 0 {
		t.Fatalf("stop %d, remove %d, plan %d:\n%s", stop, rm, firstPlan, strings.Join(lines, "\n"))
	}
	if stop > firstPlan || rm > firstPlan {
		t.Fatalf("orphan removed after the plan was applied:\n%s", strings.Join(lines, "\n"))
	}
}

func TestTick_OrphanRemovalFailure_AppliesNothing(t *testing.T) {
	h := newHarness(t)
	conns := h.ready(2)
	h.mustTick()
	if err := h.st.DeleteConnection(h.ctx, conns[1].ID); err != nil {
		t.Fatal(err)
	}
	h.eng.FailNext("RemoveContainer", errBoom)
	h.clock.Advance(5 * time.Second)
	m := h.mark()
	if err := h.tick(); err == nil {
		t.Fatal("Tick succeeded although an orphan could not be removed")
	}
	for _, l := range h.since(m) {
		if isPlanLine(l) {
			t.Fatalf("plan applied while an orphan was left running: %q", l)
		}
	}
}

func TestTick_RemovedDevice_ContainerRemoved(t *testing.T) {
	h := newHarness(t)
	conns := h.ready(1)
	h.mustTick()
	if err := h.st.DeleteDevice(h.ctx, conns[0].ID, "honeygain"); err != nil {
		t.Fatal(err)
	}
	h.clock.Advance(5 * time.Second)
	m := h.mark()
	h.mustTick()
	lines := h.since(m)
	if indexOf(lines, "eng: stop ea-honeygain-1") < 0 || indexOf(lines, "eng: remove-container ea-honeygain-1") < 0 {
		t.Fatalf("removed device's container kept:\n%s", strings.Join(lines, "\n"))
	}
	if len(h.eng.Containers()) != 0 {
		t.Fatal("container still exists")
	}
	if count(lines, "eng: remove-network") != 0 {
		t.Fatal("the connection's network was removed")
	}
}

func TestTick_FirstTickAfterRestart_AppliesPlanBeforeStartingExistingContainers(t *testing.T) {
	h := newHarness(t)
	h.ready(1)
	h.mustTick()
	// Reboot: the container exists but is stopped (restart policy no) and a
	// new process starts with an empty memory.
	h.eng.SetRunning("ea-honeygain-1", false)
	h.r = New(h.deps)
	m := h.mark()
	h.mustTick()
	lines := h.since(m)
	lastPlan, ensure := -1, indexOf(lines, "eng: ensure-container ea-honeygain-1")
	for i, l := range lines {
		if isPlanLine(l) {
			lastPlan = i
		}
	}
	if lastPlan < 0 || ensure < 0 || lastPlan > ensure {
		t.Fatalf("plan %d, start %d:\n%s", lastPlan, ensure, strings.Join(lines, "\n"))
	}
	if h.r.crashes.Looping(devKey{conn: 1, provider: "honeygain"}, h.clock.Now()) {
		t.Fatal("reboot counted as a crash")
	}
}

func TestTick_DiscoverFailure_TouchesNothing(t *testing.T) {
	h := newHarness(t)
	h.ready(1)
	h.run.Fail("ip -j -d link show", errBoom)
	if err := h.tick(); err == nil {
		t.Fatal("Tick succeeded with failing discovery")
	}
	if calls := h.eng.Calls(); len(calls) != 0 {
		t.Fatalf("engine touched: %v", calls)
	}
	for _, c := range h.run.Calls() {
		if !strings.HasPrefix(c.Line, "ip -j ") {
			t.Fatalf("runner ran %q", c.Line)
		}
	}
	if ev := h.events(); len(ev) != 1 || ev[0].Level != "error" {
		t.Fatalf("events = %+v", ev)
	}
}

func TestTick_DryRun_TouchesNothing(t *testing.T) {
	h := newHarness(t, withDryRun)
	h.ready(1)
	h.mustTick()
	for _, c := range h.run.Calls() {
		if !strings.HasPrefix(c.Line, "ip -j ") {
			t.Fatalf("dry run ran %q", c.Line)
		}
	}
	if calls := h.eng.Calls(); len(calls) != 0 {
		t.Fatalf("dry run called the engine: %v", calls)
	}
	var plan []string
	for _, l := range h.rlog() {
		if strings.HasPrefix(l, "plan: ") {
			plan = append(plan, l)
		}
		if strings.Contains(l, "\n") || strings.Contains(l, "masquerade") {
			t.Fatalf("dry run logged stdin content: %q", l)
		}
	}
	if len(plan) == 0 || plan[0] != "plan: nft -f -" {
		t.Fatalf("plan lines = %q", plan)
	}
	if ev := h.events(); len(ev) != 0 {
		t.Fatalf("dry run wrote events: %+v", ev)
	}
}

func TestTick_ContainersGetDefaultResolvers(t *testing.T) {
	h := newHarness(t)
	h.ready(1)
	h.mustTick()
	cs := h.eng.Containers()
	if len(cs) != 1 {
		t.Fatalf("containers = %d", len(cs))
	}
	spec := cs[0].Spec
	want := []netip.Addr{netip.MustParseAddr("1.1.1.1"), netip.MustParseAddr("9.9.9.9")}
	if !reflect.DeepEqual(spec.DNS, want) || !reflect.DeepEqual(DefaultResolvers, want) {
		t.Fatalf("DNS = %v", spec.DNS)
	}
	if spec.Network != "ea-net-1" || spec.Labels["earnings.slot"] != "1" || spec.Labels["earnings.provider"] != "honeygain" {
		t.Fatalf("spec network %q labels %v", spec.Network, spec.Labels)
	}
	nets := h.eng.Networks()
	if len(nets) != 1 || nets[0].Name != "ea-net-1" || nets[0].Subnet.String() != "10.89.1.0/24" {
		t.Fatalf("networks = %+v", nets)
	}
}

func TestTick_EarningsNilWhenNotSupported(t *testing.T) {
	h := newHarness(t, withProviders(honeygain.New(), fakeProvider{id: "fake", earnings: provider.Earnings{TodayUSD: 1.5}}))
	h.ready(1)
	if err := h.st.AcceptTerms(h.ctx, "fake", h.clock.Now()); err != nil {
		t.Fatal(err)
	}
	h.mustTick()
	if e := h.r.Snapshot().Earnings; e != nil {
		t.Fatalf("Earnings = %+v; want nil while Honeygain is not supported", e)
	}
}

func TestTick_EarningsSummedEveryFiveMinutes(t *testing.T) {
	h := newHarness(t, withProviders(
		fakeProvider{id: "fake", earnings: provider.Earnings{TodayUSD: 1.5}},
		fakeProvider{id: "fake2", earnings: provider.Earnings{TodayUSD: 0.25}},
		fakeProvider{id: "broken", err: errBoom},
		fakeProvider{id: "noterms", earnings: provider.Earnings{TodayUSD: 100}},
	))
	for _, id := range []string{"fake", "fake2", "broken"} {
		if err := h.st.AcceptTerms(h.ctx, id, h.clock.Now()); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.st.SaveAccount(h.ctx, "noterms", map[string]string{"token": "abc"}); err != nil {
		t.Fatal(err)
	}
	h.mustTick()
	e := h.r.Snapshot().Earnings
	if e == nil || e.TodayUSD != 1.75 {
		t.Fatalf("Earnings = %+v; want 1.75", e)
	}
}

func TestTick_EngineErrorIsRedactedInEventsAndLog(t *testing.T) {
	h := newHarness(t)
	conns := h.ready(1)
	h.eng.FailNext("EnsureContainer", fmt.Errorf("engine: create ea-honeygain-1: bad arg -pass %s", testPassword))
	h.mustTick()
	reason := h.connStatus(conns[0].ID).Devices[0].Reason
	if strings.Contains(reason, testPassword) || !strings.Contains(reason, "***") {
		t.Fatalf("device reason = %q", reason)
	}
	sawEvent := false
	for _, e := range h.events() {
		if strings.Contains(e.Message, testPassword) {
			t.Fatalf("event leaks the password: %q", e.Message)
		}
		if strings.Contains(e.Message, "***") && e.Level == "error" {
			sawEvent = true
		}
	}
	if !sawEvent {
		t.Fatalf("no redacted error event: %+v", h.events())
	}
	for _, l := range h.rlog() {
		if strings.Contains(l, testPassword) {
			t.Fatalf("log leaks the password: %q", l)
		}
	}
	b, _ := json.Marshal(h.r.Snapshot())
	if strings.Contains(string(b), testPassword) {
		t.Fatal("snapshot leaks the password")
	}
}

func TestTick_ForeignContainerRefused_EventAndReason(t *testing.T) {
	h := newHarness(t)
	conns := h.ready(1)
	refusal := fmt.Errorf("container ea-honeygain-1 is not managed by this app (no %s=true label); refusing to touch it", engine.LabelManaged)
	h.eng.FailNext("EnsureContainer", refusal)
	m := h.mark()
	h.mustTick()
	lines := h.since(m)
	if n := count(lines, "eng: ensure-container"); n != 1 {
		t.Fatalf("ensure-container called %d times in one tick", n)
	}
	if count(lines, "eng: stop") != 0 || count(lines, "eng: remove-container") != 0 {
		t.Fatal("touched the foreign container")
	}
	d := h.connStatus(conns[0].ID).Devices[0]
	if d.Running || !strings.Contains(d.Reason, "not managed by this app") {
		t.Fatalf("device = %+v", d)
	}
	found := false
	for _, e := range h.events() {
		if e.ConnectionID != nil && *e.ConnectionID == conns[0].ID && strings.Contains(e.Message, "not managed by this app") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no event on the connection: %+v", h.events())
	}
}

func TestTick_NoEventWhenNothingChanged(t *testing.T) {
	h := newHarness(t)
	h.ready(2)
	h.mustTick()
	before := len(h.events())
	if before == 0 {
		t.Fatal("first tick recorded no state changes")
	}
	for i := 0; i < 3; i++ {
		h.clock.Advance(5 * time.Second)
		h.mustTick()
	}
	if after := len(h.events()); after != before {
		t.Fatalf("events grew from %d to %d with nothing changed: %+v", before, after, h.events())
	}
	// A repeating failure is reported once, not every tick.
	h.run.Fail("nft -f -", errBoom)
	h.setLinks(link{name: "eth0", up: true, gw: "192.168.1.9"}, link{name: "eth1", up: true, gw: "192.168.2.1"})
	_ = h.tick()
	n := len(h.events())
	_ = h.tick()
	if len(h.events()) != n {
		t.Fatal("repeated apply failure recorded twice")
	}
}

func TestTick_StateChangeRecordsEvent(t *testing.T) {
	h := newHarness(t)
	conns := h.ready(1)
	h.mustTick()
	before := len(h.events())
	h.setLinks(link{name: "eth0", up: false})
	h.clock.Advance(5 * time.Second)
	h.mustTick()
	ev := h.events()
	if len(ev) <= before {
		t.Fatal("no event for going offline")
	}
	sawWarn := false
	for _, e := range ev[:len(ev)-before] {
		if e.ConnectionID != nil && *e.ConnectionID == conns[0].ID && e.Level == "warn" {
			sawWarn = true
		}
	}
	if !sawWarn {
		t.Fatalf("no warn event for the offline connection: %+v", ev)
	}
}

func TestSnapshot_JSONShape(t *testing.T) {
	h := newHarness(t)
	b, err := json.Marshal(h.r.Snapshot())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"connections":[]`) || !strings.Contains(string(b), `"earnings":null`) {
		t.Fatalf("empty snapshot JSON = %s", b)
	}
	conns := h.ready(1)
	c2 := h.conn("Line 2", "eth0.20")
	h.setLinks(link{name: "eth0", up: true, gw: "192.168.1.1"}, link{name: "eth0.20", up: false, vlan: 20})
	h.mustTick()
	b, _ = json.Marshal(h.r.Snapshot())
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatal(err)
	}
	cs := raw["connections"].([]any)
	first := cs[0].(map[string]any)
	for _, k := range []string{"id", "name", "iface", "kind", "vlanId", "enabled", "state", "reason", "publicIp", "latencyMs", "devices"} {
		if _, ok := first[k]; !ok {
			t.Fatalf("connection JSON lacks %q: %s", k, b)
		}
	}
	dev := first["devices"].([]any)[0].(map[string]any)
	for _, k := range []string{"provider", "name", "wanted", "running", "since", "reason"} {
		if _, ok := dev[k]; !ok {
			t.Fatalf("device JSON lacks %q: %s", k, b)
		}
	}
	if first["publicIp"] != "203.0.113.1" || first["latencyMs"] != float64(42) {
		t.Fatalf("check result not shown: %s", b)
	}
	second := cs[1].(map[string]any)
	if second["devices"] == nil || second["vlanId"] != float64(20) || second["kind"] != "vlan" {
		t.Fatalf("second connection = %v", second)
	}
	s := h.r.Snapshot()
	if s.Connections[0].ID != conns[0].ID || s.Connections[1].ID != c2.ID {
		t.Fatal("connections not ordered by id")
	}
	if s.Connections[0].Devices[0].Since == nil {
		t.Fatal("running device has no Since")
	}
	// Snapshot is a deep copy.
	s.Connections[0].Devices[0].Name = "changed"
	if h.r.Snapshot().Connections[0].Devices[0].Name == "changed" {
		t.Fatal("Snapshot shares memory with the reconciler")
	}
}

func TestSubscribe_SlowReaderNeverBlocksTick(t *testing.T) {
	h := newHarness(t)
	h.ready(1)
	ch, cancel := h.r.Subscribe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 5; i++ {
			h.clock.Advance(time.Second)
			if err := h.tick(); err != nil {
				t.Error(err)
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Tick blocked on a subscriber that never reads")
	}
	got := <-ch
	if !got.At.Equal(h.clock.Now()) {
		t.Fatalf("subscriber got the snapshot of %v, want the newest %v", got.At, h.clock.Now())
	}
	select {
	case s := <-ch:
		t.Fatalf("an older snapshot was queued too: %v", s.At)
	default:
	}
	cancel()
	cancel() // a second cancel is harmless
	if _, ok := <-ch; ok {
		t.Fatal("channel not closed by cancel")
	}
	h.mustTick() // publishing after cancel must not panic
}

func TestRun_TicksOnKickAndStops(t *testing.T) {
	h := newHarness(t)
	h.ready(1)
	ctx, stop := context.WithCancel(context.Background())
	ch, cancel := h.r.Subscribe()
	defer cancel()
	<-ch // the initial snapshot
	ended := make(chan struct{})
	go func() {
		h.r.Run(ctx, time.Hour, nil)
		close(ended)
	}()
	h.r.Kick()
	h.r.Kick() // coalesces; never blocks
	select {
	case s := <-ch:
		if len(s.Connections) != 1 {
			t.Fatalf("snapshot after kick = %+v", s)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Kick did not cause a tick")
	}
	stop()
	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return when ctx ended")
	}
}

func TestRun_LogsTickErrors(t *testing.T) {
	h := newHarness(t)
	h.run.Fail("ip -j -d link show", errBoom)
	ctx, stop := context.WithCancel(context.Background())
	kicks := make(chan struct{}, 1)
	ended := make(chan struct{})
	go func() {
		h.r.Run(ctx, time.Hour, kicks)
		close(ended)
	}()
	kicks <- struct{}{}
	deadline := time.Now().Add(10 * time.Second)
	for {
		logged := false
		for _, l := range h.rlog() {
			if strings.Contains(l, "boom") {
				logged = true
			}
		}
		if logged {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("tick error not logged")
		}
		time.Sleep(10 * time.Millisecond)
	}
	stop()
	<-ended
}

func TestLinks_ReturnsDiscoveredCopy(t *testing.T) {
	h := newHarness(t)
	h.setLinks(link{name: "eth0", up: true, gw: "192.168.1.1"})
	h.mustTick()
	ls := h.r.Links()
	if len(ls) != 1 || ls[0].Name != "eth0" || ls[0].Gateway.String() != "192.168.1.1" {
		t.Fatalf("Links = %+v", ls)
	}
	ls[0].Name = "x"
	if h.r.Links()[0].Name != "eth0" {
		t.Fatal("Links shares memory")
	}
}

func TestTick_FailedApplyIsRetriedWhenThePlanReturns(t *testing.T) {
	h := newHarness(t)
	h.ready(1)
	h.mustTick() // plan A applied
	h.setLinks(link{name: "eth0", up: true, gw: "192.168.1.254"})
	h.run.Fail("ip -4 rule add", errBoom) // plan B fails half way
	h.clock.Advance(5 * time.Second)
	if err := h.tick(); err == nil {
		t.Fatal("Tick succeeded with a failing apply")
	}
	// Back to plan A: the kernel holds half of B, so A must be applied again.
	h.setLinks(link{name: "eth0", up: true, gw: "192.168.1.1"})
	h.run.Respond("ip -4 rule add", "")
	h.clock.Advance(5 * time.Second)
	m := h.mark()
	h.mustTick()
	if indexOf(h.since(m), "run: nft -f -") < 0 {
		t.Fatal("plan equal to the last good one not re-applied after a failed apply")
	}
}

func TestTick_InterfaceChanged_ContainerRemovedBeforePlanApplied(t *testing.T) {
	h := newHarness(t)
	conns := h.ready(1)
	h.mustTick()
	// The connection is replaced by one on another interface that reuses
	// slot 1, and a device with the same provider is added before the next
	// tick: the old container must not survive into the new plan.
	if err := h.st.DeleteConnection(h.ctx, conns[0].ID); err != nil {
		t.Fatal(err)
	}
	c := h.conn("Line 1b", "eth1")
	if c.Slot != 1 {
		t.Fatalf("slot = %d", c.Slot)
	}
	h.device(c.ID, "pi-1", store.WantedRunning)
	h.setLinks(link{name: "eth0", up: true, gw: "192.168.1.1"}, link{name: "eth1", up: true, gw: "192.168.2.1"})
	h.ip.set("eth1", "203.0.113.2")
	h.clock.Advance(5 * time.Second)
	m := h.mark()
	h.mustTick()
	lines := h.since(m)
	rm, firstPlan, ensure := indexOf(lines, "eng: remove-container ea-honeygain-1"), -1, indexOf(lines, "eng: ensure-container ea-honeygain-1")
	for i, l := range lines {
		if isPlanLine(l) {
			firstPlan = i
			break
		}
	}
	if rm < 0 || firstPlan < 0 || rm > firstPlan || ensure < firstPlan {
		t.Fatalf("remove %d, plan %d, start %d:\n%s", rm, firstPlan, ensure, strings.Join(lines, "\n"))
	}
}
