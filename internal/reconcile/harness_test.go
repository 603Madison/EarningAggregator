package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/603madison/earningaggregator/internal/engine"
	"github.com/603madison/earningaggregator/internal/ipcheck"
	"github.com/603madison/earningaggregator/internal/provider"
	"github.com/603madison/earningaggregator/internal/provider/honeygain"
	"github.com/603madison/earningaggregator/internal/secrets"
	"github.com/603madison/earningaggregator/internal/store"
	"github.com/603madison/earningaggregator/internal/uplink"
)

const testPassword = "hunter22pw"

// fakeClock is a settable clock.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// fakeIP answers Check per interface and counts calls.
type fakeIP struct {
	mu    sync.Mutex
	ans   map[string]string // iface -> IP; missing means error
	calls map[string]int
}

func (f *fakeIP) set(iface, ip string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if ip == "" {
		delete(f.ans, iface)
	} else {
		f.ans[iface] = ip
	}
}

func (f *fakeIP) count(iface string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[iface]
}

func (f *fakeIP) Check(_ context.Context, iface string) (ipcheck.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls[iface]++
	ip, ok := f.ans[iface]
	if !ok {
		return ipcheck.Result{}, fmt.Errorf("%w: status 502", ipcheck.ErrBadResponse)
	}
	return ipcheck.Result{IP: netip.MustParseAddr(ip), Latency: 42 * time.Millisecond}, nil
}

// fakeProvider is a second provider for earnings tests.
type fakeProvider struct {
	id       string
	earnings provider.Earnings
	err      error
}

func (p fakeProvider) ID() string       { return p.id }
func (p fakeProvider) Name() string     { return "Fake" }
func (p fakeProvider) TermsURL() string { return "https://example.com/terms" }
func (p fakeProvider) Fields() []provider.Field {
	return []provider.Field{{Key: "token", Label: "Token", Secret: true}}
}

func (p fakeProvider) Container(acct store.Account, dev provider.DeviceSpec) (engine.ContainerSpec, error) {
	if acct.TermsAcceptedAt == nil {
		return engine.ContainerSpec{}, provider.ErrTermsNotAccepted
	}
	return engine.ContainerSpec{Name: fmt.Sprintf("ea-%s-%d", p.id, dev.Slot), Image: "example/fake", Args: []string{acct.Fields["token"]}}, nil
}

func (p fakeProvider) Earnings(context.Context, store.Account) (provider.Earnings, error) {
	return p.earnings, p.err
}

type link struct {
	name string
	up   bool
	gw   string
	vlan int
}

type harness struct {
	t     *testing.T
	ctx   context.Context
	st    *store.Store
	run   *uplink.FakeRunner
	eng   *engine.Fake
	ip    *fakeIP
	clock *fakeClock
	deps  Deps
	r     *Reconciler

	mu     sync.Mutex
	lines  []string // runner ("run: ") and engine ("eng: ") calls, in order
	rlines []string // Deps.Log
}

type option func(*Deps)

func withDryRun(d *Deps) { d.DryRun = true }

func withProviders(ps ...provider.Provider) option {
	return func(d *Deps) { d.Providers = provider.NewRegistry(ps...) }
}

func newHarness(t *testing.T, opts ...option) *harness {
	t.Helper()
	dir := t.TempDir()
	box, err := secrets.OpenBox(filepath.Join(dir, "key"))
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(dir, "db"), box)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	h := &harness{
		t:     t,
		ctx:   context.Background(),
		st:    st,
		ip:    &fakeIP{ans: map[string]string{}, calls: map[string]int{}},
		clock: &fakeClock{t: time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)},
	}
	h.run = uplink.NewFakeRunner(func(s string) { h.log("run: " + s) })
	h.eng = engine.NewFake(func(s string) { h.log("eng: " + s) })
	h.deps = Deps{
		Store:     st,
		Engine:    h.eng,
		Runner:    h.run,
		Providers: provider.NewRegistry(honeygain.New()),
		IP:        h.ip,
		FSExists:  func(string) bool { return false },
		Now:       h.clock.Now,
		Log: func(s string) {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.rlines = append(h.rlines, s)
		},
	}
	for _, o := range opts {
		o(&h.deps)
	}
	h.setLinks()
	h.r = New(h.deps)
	return h
}

func (h *harness) log(s string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.lines = append(h.lines, s)
}

// mark returns a position in the shared log; since returns what came after.
func (h *harness) mark() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.lines)
}

func (h *harness) since(m int) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.lines[m:]...)
}

func (h *harness) rlog() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.rlines...)
}

// setLinks makes discovery report exactly these links.
func (h *harness) setLinks(ls ...link) {
	type linkInfo struct {
		InfoKind string `json:"info_kind"`
		InfoData struct {
			ID int `json:"id"`
		} `json:"info_data"`
	}
	type ipl struct {
		IfName   string    `json:"ifname"`
		Flags    []string  `json:"flags"`
		LinkType string    `json:"link_type"`
		LinkInfo *linkInfo `json:"linkinfo,omitempty"`
	}
	type rt struct {
		Dst     string `json:"dst"`
		Gateway string `json:"gateway"`
		Dev     string `json:"dev"`
		Metric  int    `json:"metric"`
	}
	links := []ipl{}
	routes := []rt{}
	for _, l := range ls {
		x := ipl{IfName: l.name, Flags: []string{"BROADCAST", "UP"}, LinkType: "ether"}
		if l.up {
			x.Flags = append(x.Flags, "LOWER_UP")
		}
		if l.vlan != 0 {
			x.LinkInfo = &linkInfo{InfoKind: "vlan"}
			x.LinkInfo.InfoData.ID = l.vlan
		}
		links = append(links, x)
		if l.gw != "" {
			routes = append(routes, rt{Dst: "default", Gateway: l.gw, Dev: l.name, Metric: 100})
		}
	}
	lj, _ := json.Marshal(links)
	rj, _ := json.Marshal(routes)
	h.run.Respond("ip -j -d link show", string(lj))
	h.run.Respond("ip -j -4 addr show", "[]")
	h.run.Respond("ip -j -4 route show default", string(rj))
}

func (h *harness) conn(name, iface string) store.Connection {
	h.t.Helper()
	c, err := h.st.CreateConnection(h.ctx, name, iface, "")
	if err != nil {
		h.t.Fatal(err)
	}
	return c
}

func (h *harness) device(connID int64, name string, w store.Wanted) {
	h.t.Helper()
	if _, err := h.st.UpsertDevice(h.ctx, connID, "honeygain", name, w); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) account(terms bool) {
	h.t.Helper()
	if err := h.st.SaveAccount(h.ctx, "honeygain", map[string]string{"email": "me@example.com", "password": testPassword}); err != nil {
		h.t.Fatal(err)
	}
	if terms {
		if err := h.st.AcceptTerms(h.ctx, "honeygain", h.clock.Now()); err != nil {
			h.t.Fatal(err)
		}
	}
}

// ready sets up n healthy connections eth0..eth<n-1> (slots 1..n), each with
// a Honeygain device wanted running, a complete account and its own IP.
func (h *harness) ready(n int) []store.Connection {
	h.t.Helper()
	h.account(true)
	var ls []link
	var conns []store.Connection
	for i := 0; i < n; i++ {
		iface := fmt.Sprintf("eth%d", i)
		ls = append(ls, link{name: iface, up: true, gw: fmt.Sprintf("192.168.%d.1", i+1)})
		h.ip.set(iface, fmt.Sprintf("203.0.113.%d", i+1))
		c := h.conn(fmt.Sprintf("Line %d", i+1), iface)
		h.device(c.ID, fmt.Sprintf("pi-%d", i+1), store.WantedRunning)
		conns = append(conns, c)
	}
	h.setLinks(ls...)
	return conns
}

func (h *harness) tick() error { return h.r.Tick(h.ctx) }

func (h *harness) mustTick() {
	h.t.Helper()
	if err := h.tick(); err != nil {
		h.t.Fatalf("Tick: %v", err)
	}
}

func (h *harness) connStatus(id int64) ConnStatus {
	h.t.Helper()
	for _, c := range h.r.Snapshot().Connections {
		if c.ID == id {
			return c
		}
	}
	h.t.Fatalf("connection %d not in snapshot", id)
	return ConnStatus{}
}

func (h *harness) running(name string) bool {
	for _, c := range h.eng.Containers() {
		if c.Name == name {
			return c.Running
		}
	}
	return false
}

func (h *harness) events() []store.Event {
	h.t.Helper()
	ev, err := h.st.RecentEvents(h.ctx, 0)
	if err != nil {
		h.t.Fatal(err)
	}
	return ev
}

func indexOf(lines []string, want string) int {
	for i, l := range lines {
		if l == want {
			return i
		}
	}
	return -1
}

func count(lines []string, prefix string) int {
	n := 0
	for _, l := range lines {
		if strings.HasPrefix(l, prefix) {
			n++
		}
	}
	return n
}

// isPlanLine reports whether a shared-log line is a mutating runner command.
func isPlanLine(l string) bool {
	return strings.HasPrefix(l, "run: ") && !strings.HasPrefix(l, "run: ip -j ")
}

var errBoom = errors.New("boom")
