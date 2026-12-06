package reconcile

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/603madison/earningaggregator/internal/engine"
	"github.com/603madison/earningaggregator/internal/ipcheck"
	"github.com/603madison/earningaggregator/internal/provider"
	"github.com/603madison/earningaggregator/internal/store"
	"github.com/603madison/earningaggregator/internal/uplink"
)

// DefaultResolvers are the DNS servers every provider container gets. Their
// lookups leave by the container's own line because its source subnet is
// policy routed.
var DefaultResolvers = []netip.Addr{netip.MustParseAddr("1.1.1.1"), netip.MustParseAddr("9.9.9.9")}

const (
	// LabelSlot and LabelProvider tie a container to its device.
	LabelSlot     = "earnings.slot"
	LabelProvider = "earnings.provider"

	networkPrefix = "ea-net-"

	ipRecheck = 2 * time.Minute  // a known IP is checked again this often
	ipRetry   = 30 * time.Second // a failed check is retried at most this often
)

// NetworkName is the container network of a slot.
func NetworkName(slot int) string { return networkPrefix + strconv.Itoa(slot) }

// Deps is what the reconciler works with. Log and FSExists may be nil.
type Deps struct {
	Store     *store.Store
	Engine    engine.Engine
	Runner    uplink.Runner
	Providers *provider.Registry
	IP        ipcheck.Checker
	FSExists  func(string) bool
	Now       func() time.Time
	// DryRun discovers links and logs the plan, but changes nothing: no
	// apply, no engine call, no events.
	DryRun bool
	Log    func(string)
}

// slotOwner is who a slot belonged to in the plan last applied.
type slotOwner struct {
	conn  int64
	iface string
}

type ipState struct {
	checked bool // a check has been made since the link last became usable
	ok      bool // the last check succeeded
	at      time.Time
	gw      netip.Addr // the gateway the last check was made with
	ip      netip.Addr // zero when unknown
	latency time.Duration
}

type connMemo struct {
	state  ConnState
	reason string
}

// Reconciler brings reality in line with the store. Create it with New.
type Reconciler struct {
	d Deps

	// mu serializes Tick and guards the fields up to pubMu.
	mu           sync.Mutex
	appliedCmds  []uplink.Cmd // commands of the plan last applied (or, in a dry run, logged)
	appliedSlots map[int]slotOwner
	needApply    bool
	ips          map[int64]*ipState
	connSeen     map[int64]connMemo
	devSeen      map[devKey]bool // last reported running state
	wasRunning   map[devKey]bool // running at the end of the last Tick
	crashes      *crashTracker
	problems     map[string]string // last message recorded per problem key
	secrets      []string
	earnedAt     time.Time
	earnings     *EarningsStatus

	// pubMu guards what other goroutines read.
	pubMu   sync.Mutex
	snap    Snapshot
	links   []uplink.Link
	subs    map[int]chan Snapshot
	nextSub int

	kick chan struct{}
}

// New returns a Reconciler. Nothing happens until Tick or Run.
func New(d Deps) *Reconciler {
	if d.FSExists == nil {
		d.FSExists = func(string) bool { return false }
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	return &Reconciler{
		d:          d,
		ips:        map[int64]*ipState{},
		connSeen:   map[int64]connMemo{},
		devSeen:    map[devKey]bool{},
		wasRunning: map[devKey]bool{},
		crashes:    newCrashTracker(),
		problems:   map[string]string{},
		snap:       Snapshot{Connections: []ConnStatus{}},
		subs:       map[int]chan Snapshot{},
		kick:       make(chan struct{}, 1),
	}
}

// Links returns the links found by the last Tick.
func (r *Reconciler) Links() []uplink.Link {
	r.pubMu.Lock()
	defer r.pubMu.Unlock()
	return append([]uplink.Link(nil), r.links...)
}

// Kick asks Run for a Tick soon. It never blocks; kicks coalesce.
func (r *Reconciler) Kick() {
	select {
	case r.kick <- struct{}{}:
	default:
	}
}

// Run ticks once at start, then every interval, on each Kick and on each
// value from kicks, until ctx ends. Tick errors are logged.
func (r *Reconciler) Run(ctx context.Context, interval time.Duration, kicks <-chan struct{}) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		r.runOnce(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-r.kick:
		case _, ok := <-kicks:
			if !ok {
				kicks = nil
			}
		}
	}
}

func (r *Reconciler) runOnce(ctx context.Context) {
	defer func() {
		if p := recover(); p != nil {
			r.logf("reconcile: tick panicked: %v", p)
		}
	}()
	if err := r.Tick(ctx); err != nil && ctx.Err() == nil {
		r.logf("reconcile: %v", err)
	}
}

// world is the wanted state read from the store for one Tick.
type world struct {
	conns   []store.Connection // by id
	bySlot  map[int]store.Connection
	devices map[int64][]store.Device // by connection, sorted by provider
	hasDev  map[devKey]bool
	accts   map[string]store.Account // existing accounts of known providers
}

// view is one connection as seen during a Tick.
type view struct {
	c       store.Connection
	link    uplink.Link
	present bool
	linkUp  bool
	gw      netip.Addr
	netErr  string
}

// Tick reconciles once. In order: discover links; stop and remove containers
// that no longer belong to a device; apply the routing plan; ensure networks
// and check public IPs; start or stop each device; remove leftover networks.
// It returns an error, before touching any container, when discovery or the
// apply fails.
func (r *Reconciler) Tick(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.d.Now()

	links, err := uplink.Discover(ctx, r.d.Runner, r.d.FSExists)
	if err != nil {
		return r.fail(ctx, "discover", "Could not read the network interfaces", err)
	}
	r.clearProblem("discover")
	r.pubMu.Lock()
	r.links = append([]uplink.Link(nil), links...)
	r.pubMu.Unlock()

	w, err := r.load(ctx)
	if err != nil {
		r.logf("reconcile: %s", r.redact(err.Error()))
		return err
	}

	linkByName := make(map[string]uplink.Link, len(links))
	for _, l := range links {
		linkByName[l.Name] = l
	}
	views := make([]*view, 0, len(w.conns))
	upConns := make([]uplink.Conn, 0, len(w.conns))
	slots := make(map[int]slotOwner, len(w.conns))
	for _, c := range w.conns {
		v := &view{c: c}
		v.link, v.present = linkByName[c.Iface]
		v.linkUp = v.present && v.link.Up
		v.gw = v.link.Gateway
		if o, err := netip.ParseAddr(c.GatewayOverride); err == nil && o.Is4() {
			v.gw = o
		}
		views = append(views, v)
		upConns = append(upConns, uplink.Conn{Slot: c.Slot, Iface: c.Iface, LinkUp: v.linkUp, Gateway: v.gw})
		slots[c.Slot] = slotOwner{conn: c.ID, iface: c.Iface}
	}
	plan, err := uplink.BuildPlan(upConns)
	if err != nil {
		return r.fail(ctx, "plan", "Could not build the routing rules", err)
	}
	r.clearProblem("plan")
	cmds := plan.Commands()

	var containers []engine.ContainerStatus
	if r.d.DryRun {
		if !reflect.DeepEqual(cmds, r.appliedCmds) {
			for _, c := range cmds {
				r.logf("plan: %s", strings.Join(c.Args, " "))
			}
			r.appliedCmds = cmds
		}
	} else {
		all, err := r.d.Engine.ListContainers(ctx)
		if err != nil {
			return r.fail(ctx, "list-containers", "Could not list the clients", err)
		}
		r.clearProblem("list-containers")
		// Orphans go first: the new plan drops their subnet's fence.
		if containers, err = r.removeOrphans(ctx, w, all); err != nil {
			return err
		}
		if r.needApply || r.appliedCmds == nil || !reflect.DeepEqual(cmds, r.appliedCmds) {
			if err := uplink.Apply(ctx, r.d.Runner, plan); err != nil {
				r.needApply = true
				return r.fail(ctx, "apply", "Could not apply the routing rules, so no device was started", err)
			}
			r.appliedCmds, r.appliedSlots, r.needApply = cmds, slots, false
			r.clearProblem("apply")
			r.logf("reconcile: applied routing for %d connection(s)", len(upConns))
		}
		for _, v := range views {
			id := v.c.ID
			err := r.d.Engine.EnsureNetwork(ctx, engine.NetworkSpec{Name: NetworkName(v.c.Slot), Subnet: uplink.Subnet(v.c.Slot)})
			key := "network:" + strconv.FormatInt(id, 10)
			if err != nil {
				v.netErr = "Could not set up this connection's container network: " + r.redact(err.Error())
				r.problem(ctx, key, "error", &id, v.c.Name+": "+v.netErr)
			} else {
				r.clearProblem(key)
			}
		}
	}

	r.checkIPs(ctx, now, views)
	known := make(map[int64]netip.Addr, len(views))
	for _, v := range views {
		known[v.c.ID] = r.ips[v.c.ID].ip
	}
	dups := ipcheck.FindDuplicates(known)

	byDev := map[string]engine.ContainerStatus{}
	for _, c := range containers {
		byDev[c.Labels[LabelSlot]+"/"+c.Labels[LabelProvider]] = c
	}
	snap := Snapshot{At: now, Connections: make([]ConnStatus, 0, len(views))}
	for _, v := range views {
		snap.Connections = append(snap.Connections, r.reconcileConn(ctx, now, w, v, dups[v.c.ID], byDev))
	}

	if !r.d.DryRun {
		r.removeNetworks(ctx, slots)
	}
	r.forget(w)
	r.refreshEarnings(ctx, now, w.accts)
	if r.earnings != nil {
		e := *r.earnings
		snap.Earnings = &e
	}
	r.publish(snap)
	return nil
}

// load reads connections, devices and accounts, and collects every secret
// field value for redaction.
func (r *Reconciler) load(ctx context.Context) (*world, error) {
	conns, err := r.d.Store.ListConnections(ctx)
	if err != nil {
		return nil, err
	}
	devs, err := r.d.Store.ListDevices(ctx)
	if err != nil {
		return nil, err
	}
	w := &world{
		conns:   conns,
		bySlot:  make(map[int]store.Connection, len(conns)),
		devices: map[int64][]store.Device{},
		hasDev:  map[devKey]bool{},
		accts:   map[string]store.Account{},
	}
	for _, c := range conns {
		w.bySlot[c.Slot] = c
	}
	for _, d := range devs {
		w.devices[d.ConnectionID] = append(w.devices[d.ConnectionID], d)
		w.hasDev[devKey{conn: d.ConnectionID, provider: d.Provider}] = true
	}
	r.secrets = r.secrets[:0]
	for _, p := range r.d.Providers.All() {
		a, err := r.d.Store.GetAccount(ctx, p.ID())
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		w.accts[p.ID()] = a
		for _, f := range p.Fields() {
			if f.Secret {
				r.secrets = append(r.secrets, a.Fields[f.Key])
			}
		}
	}
	return w, nil
}

// orphanReason says why a managed container belongs to no device, or "".
func (r *Reconciler) orphanReason(w *world, c engine.ContainerStatus) string {
	slot, err := strconv.Atoi(c.Labels[LabelSlot])
	if err != nil {
		return "it has no connection slot"
	}
	conn, ok := w.bySlot[slot]
	if !ok {
		return "its connection was deleted"
	}
	if !w.hasDev[devKey{conn: conn.ID, provider: c.Labels[LabelProvider]}] {
		return "its device was removed"
	}
	if r.appliedSlots != nil {
		if o, ok := r.appliedSlots[slot]; ok && (o.conn != conn.ID || o.iface != conn.Iface) {
			return "its connection's interface changed"
		}
	}
	return ""
}

// removeOrphans stops and removes every managed container that belongs to no
// device and returns the rest. Names come only from ListContainers. If one
// cannot be removed, it returns an error: applying a plan without that
// container's slot would let it leave by the default line.
func (r *Reconciler) removeOrphans(ctx context.Context, w *world, all []engine.ContainerStatus) ([]engine.ContainerStatus, error) {
	kept := make([]engine.ContainerStatus, 0, len(all))
	for _, c := range all {
		why := r.orphanReason(w, c)
		if why == "" {
			kept = append(kept, c)
			continue
		}
		key := "orphan:" + c.Name
		_ = r.d.Engine.StopContainer(ctx, c.Name) // RemoveContainer forces it anyway
		if err := r.d.Engine.RemoveContainer(ctx, c.Name); err != nil {
			return nil, r.fail(ctx, key, "Could not remove the client "+c.Name+" ("+why+"); routing changes wait until it is gone", err)
		}
		r.clearProblem(key)
		r.event(ctx, "info", nil, "Removed the client "+c.Name+" because "+why+".")
	}
	return kept, nil
}

// checkIPs runs the due IP checks in parallel. Only an enabled connection
// whose link is up with a known gateway is checked; any other has an unknown
// IP. A known IP is re-checked every ipRecheck and whenever the gateway
// changed or the link came back; a failed check is retried every ipRetry.
func (r *Reconciler) checkIPs(ctx context.Context, now time.Time, views []*view) {
	type result struct {
		res ipcheck.Result
		err error
	}
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		results = map[int64]result{}
	)
	for _, v := range views {
		st := r.ips[v.c.ID]
		if st == nil {
			st = &ipState{}
			r.ips[v.c.ID] = st
		}
		if !v.c.Enabled || !v.linkUp || !v.gw.IsValid() {
			*st = ipState{}
			continue
		}
		due := !st.checked || st.gw != v.gw ||
			(st.ok && now.Sub(st.at) >= ipRecheck) ||
			(!st.ok && now.Sub(st.at) >= ipRetry)
		if !due {
			continue
		}
		st.checked, st.at, st.gw = true, now, v.gw
		wg.Add(1)
		go func(id int64, iface string) {
			defer wg.Done()
			res, err := r.d.IP.Check(ctx, iface)
			mu.Lock()
			results[id] = result{res, err}
			mu.Unlock()
		}(v.c.ID, v.c.Iface)
	}
	wg.Wait()
	for id, res := range results {
		st := r.ips[id]
		if res.err != nil {
			st.ok, st.ip, st.latency = false, netip.Addr{}, 0
			r.logf("reconcile: IP check for connection %d: %s", id, r.redact(res.err.Error()))
			continue
		}
		st.ok, st.ip, st.latency = true, res.res.IP.Unmap(), res.res.Latency
	}
}

// accountBlocked reports a provider refusal that the owner fixes in the
// account settings.
func accountBlocked(err error) bool {
	return errors.Is(err, provider.ErrTermsNotAccepted) || errors.Is(err, provider.ErrMissingField) ||
		errors.Is(err, provider.ErrInvalidField)
}

// AccountReason is the device reason for a provider refusal.
func AccountReason(p provider.Provider, err error) string {
	switch {
	case errors.Is(err, provider.ErrTermsNotAccepted):
		return "Accept " + p.Name() + "'s terms to start it."
	case errors.Is(err, provider.ErrMissingField):
		var labels []string
		for _, f := range p.Fields() {
			labels = append(labels, strings.ToLower(f.Label))
		}
		what := "account details"
		switch len(labels) {
		case 0:
		case 1:
			what = labels[0]
		default:
			what = strings.Join(labels[:len(labels)-1], ", ") + " and " + labels[len(labels)-1]
		}
		return "Add your " + p.Name() + " " + what + "."
	case errors.Is(err, provider.ErrInvalidField):
		return "Your " + p.Name() + " account details contain characters that cannot be used."
	}
	return ReasonDeviceInvalid
}

// Device reasons that are not connection reasons.
const (
	ReasonUnknownProvider = "This provider is not available."
	ReasonDeviceInvalid   = "This device's settings cannot be used."
)

// reconcileConn starts or stops each device of one connection and returns
// its status.
func (r *Reconciler) reconcileConn(ctx context.Context, now time.Time, w *world, v *view, dupOf int64, byDev map[string]engine.ContainerStatus) ConnStatus {
	c := v.c
	ip := r.ips[c.ID]
	in := StateInput{
		Enabled:      c.Enabled,
		LinkUp:       v.linkUp,
		IfaceMissing: !v.present,
		HasGateway:   v.gw.IsValid(),
		IPKnown:      ip.ip.IsValid(),
		DuplicateOf:  dupOf,
	}
	cs := ConnStatus{
		ID: c.ID, Name: c.Name, Iface: c.Iface, Kind: "other", Enabled: c.Enabled,
		Devices: []DeviceStatus{},
	}
	if v.present {
		cs.Kind, cs.VLANID = v.link.Kind, v.link.VLANID
	}
	if ip.ip.IsValid() {
		cs.PublicIP, cs.LatencyMS = ip.ip.String(), int(ip.latency.Milliseconds())
	}

	for _, d := range w.devices[c.ID] {
		k := devKey{conn: c.ID, provider: d.Provider}
		ctr, have := byDev[strconv.Itoa(c.Slot)+"/"+d.Provider]
		running := have && ctr.Running
		p, ok := r.d.Providers.Get(d.Provider)
		display := d.Provider
		if ok {
			display = p.Name()
		}
		if have && !ctr.Running && r.wasRunning[k] {
			r.crashes.Record(k, now)
			r.event(ctx, "warn", &c.ID, display+" on "+c.Name+" stopped on its own.")
		}
		ds := DeviceStatus{Provider: d.Provider, Name: d.Name, Wanted: d.Wanted}
		wanted := d.Wanted == store.WantedRunning

		var (
			spec engine.ContainerSpec
			perr error
		)
		if ok {
			acct, has := w.accts[d.Provider]
			if !has {
				acct = store.Account{Provider: d.Provider, Fields: map[string]string{}}
			}
			spec, perr = p.Container(acct, provider.DeviceSpec{Name: d.Name, Slot: c.Slot})
		}
		blocked := ok && accountBlocked(perr)
		if wanted && blocked {
			in.NeedsAccount = true
		} else if wanted {
			in.WantedRunning++
		}

		// Decide: start, stop (with a reason) or hold (neither).
		start, hold := false, false
		switch {
		case !c.Enabled || !wanted:
			ds.Reason = ReasonPaused
		case !v.present:
			ds.Reason = ReasonIfaceMissing
		case !v.linkUp:
			ds.Reason = ReasonLinkDown
		case !v.gw.IsValid():
			ds.Reason = ReasonNoGateway
		case dupOf != 0:
			ds.Reason = ReasonDuplicate
		case !ok:
			ds.Reason = ReasonUnknownProvider
		case blocked:
			ds.Reason = AccountReason(p, perr)
		case perr != nil:
			ds.Reason = ReasonDeviceInvalid
		case v.netErr != "":
			// An engine problem: neither start nor stop.
			hold, ds.Reason = true, v.netErr
		case !ip.ip.IsValid():
			// An unknown IP never starts and never stops a device.
			hold = true
			if !running {
				ds.Reason = ReasonCheckingIP
			}
		case !running && !r.crashes.MayStart(k, now):
			hold, ds.Reason = true, ReasonCrashLoop
		default:
			start = true
		}

		devProblem := "device:" + strconv.FormatInt(c.ID, 10) + ":" + d.Provider
		switch {
		case r.d.DryRun:
		case start:
			spec.Network = NetworkName(c.Slot)
			spec.DNS = append([]netip.Addr(nil), DefaultResolvers...)
			labels := make(map[string]string, len(spec.Labels)+2)
			for lk, lv := range spec.Labels {
				labels[lk] = lv
			}
			labels[LabelSlot] = strconv.Itoa(c.Slot)
			labels[LabelProvider] = d.Provider
			spec.Labels = labels
			if err := r.d.Engine.EnsureContainer(ctx, spec); err != nil {
				ds.Reason = "Could not start the client: " + r.redact(err.Error())
				r.problem(ctx, devProblem, "error", &c.ID, display+" on "+c.Name+": "+ds.Reason)
			} else {
				r.clearProblem(devProblem)
				if !running || ctr.StartedAt.IsZero() {
					ctr.StartedAt = now
				}
				running = true
			}
		case !hold && running:
			if err := r.d.Engine.StopContainer(ctx, ctr.Name); err != nil {
				msg := "Could not stop the client: " + r.redact(err.Error())
				r.problem(ctx, devProblem, "error", &c.ID, display+" on "+c.Name+": "+msg)
				ds.Reason += " " + msg
			} else {
				r.clearProblem(devProblem)
				running = false
			}
		}

		if wanted && !blocked && !running && r.crashes.Looping(k, now) {
			in.CrashLoop = true
			if ds.Reason == "" || ds.Reason == ReasonCheckingIP {
				ds.Reason = ReasonCrashLoop
			}
		}
		ds.Running = running
		if running {
			in.Running++
			if !ctr.StartedAt.IsZero() {
				t := ctr.StartedAt
				ds.Since = &t
			}
		}
		r.wasRunning[k] = running
		r.noteDevice(ctx, k, display, c, ds)
		cs.Devices = append(cs.Devices, ds)
	}

	cs.State, cs.Reason = DeriveState(in)
	r.noteConn(ctx, c, cs.State, cs.Reason)
	return cs
}

// noteDevice records an event when a device's running state changed.
func (r *Reconciler) noteDevice(ctx context.Context, k devKey, display string, c store.Connection, ds DeviceStatus) {
	prev, seen := r.devSeen[k]
	r.devSeen[k] = ds.Running
	if (seen && prev == ds.Running) || (!seen && !ds.Running) {
		return
	}
	if ds.Running {
		r.event(ctx, "info", &c.ID, display+" started on "+c.Name+".")
		return
	}
	level := "warn"
	if ds.Reason == ReasonPaused {
		level = "info"
	}
	r.event(ctx, level, &c.ID, strings.TrimSpace(display+" stopped on "+c.Name+". "+ds.Reason))
}

var stateWords = map[ConnState]string{
	StateOnline: "Online", StateStarting: "Starting", StatePaused: "Paused",
	StateOffline: "Offline", StateAttention: "Needs attention",
}

// noteConn records an event when a connection's state or reason changed.
func (r *Reconciler) noteConn(ctx context.Context, c store.Connection, s ConnState, reason string) {
	m := connMemo{state: s, reason: reason}
	if prev, ok := r.connSeen[c.ID]; ok && prev == m {
		return
	}
	r.connSeen[c.ID] = m
	level := "info"
	if s == StateOffline || s == StateAttention {
		level = "warn"
	}
	r.event(ctx, level, &c.ID, strings.TrimSpace(c.Name+": "+stateWords[s]+". "+reason))
}

// removeNetworks removes managed per-connection networks whose slot belongs to
// no connection. Names come only from ListNetworks.
func (r *Reconciler) removeNetworks(ctx context.Context, slots map[int]slotOwner) {
	names, err := r.d.Engine.ListNetworks(ctx)
	if err != nil {
		r.problem(ctx, "list-networks", "error", nil, "Could not list the container networks: "+r.redact(err.Error()))
		return
	}
	r.clearProblem("list-networks")
	for _, n := range names {
		slot, err := strconv.Atoi(strings.TrimPrefix(n, networkPrefix))
		if !strings.HasPrefix(n, networkPrefix) || err != nil || NetworkName(slot) != n {
			continue
		}
		if _, used := slots[slot]; used {
			continue
		}
		key := "remove-network:" + n
		if err := r.d.Engine.RemoveNetwork(ctx, n); err != nil {
			r.problem(ctx, key, "error", nil, "Could not remove the network "+n+": "+r.redact(err.Error()))
			continue
		}
		r.clearProblem(key)
		r.logf("reconcile: removed network %s", n)
	}
}

// forget drops memory of connections and devices that no longer exist.
func (r *Reconciler) forget(w *world) {
	ids := make(map[int64]bool, len(w.conns))
	for _, c := range w.conns {
		ids[c.ID] = true
	}
	for id := range r.ips {
		if !ids[id] {
			delete(r.ips, id)
		}
	}
	for id := range r.connSeen {
		if !ids[id] {
			delete(r.connSeen, id)
		}
	}
	for k := range r.devSeen {
		if !w.hasDev[k] {
			delete(r.devSeen, k)
		}
	}
	for k := range r.wasRunning {
		if !w.hasDev[k] {
			delete(r.wasRunning, k)
		}
	}
	for _, k := range r.crashes.Keys() {
		if !w.hasDev[k] {
			r.crashes.Forget(k)
		}
	}
}

// redactedError carries a redacted message but keeps the cause for errors.Is.
type redactedError struct {
	msg string
	err error
}

func (e *redactedError) Error() string { return e.msg }
func (e *redactedError) Unwrap() error { return e.err }

// fail records a problem and returns err with a redacted message.
func (r *Reconciler) fail(ctx context.Context, key, what string, err error) error {
	msg := what + ": " + r.redact(err.Error())
	r.problem(ctx, key, "error", nil, msg)
	return &redactedError{msg: msg, err: err}
}

// problem records msg once; the same message under the same key is not
// recorded again until clearProblem.
func (r *Reconciler) problem(ctx context.Context, key, level string, conn *int64, msg string) {
	if r.problems[key] == msg {
		return
	}
	r.problems[key] = msg
	r.event(ctx, level, conn, msg)
}

func (r *Reconciler) clearProblem(key string) { delete(r.problems, key) }

// event logs msg and, unless this is a dry run, adds it to the activity log.
// msg must already be redacted.
func (r *Reconciler) event(ctx context.Context, level string, conn *int64, msg string) {
	r.logf("%s: %s", level, msg)
	if r.d.DryRun {
		return
	}
	if err := r.d.Store.AddEvent(ctx, level, conn, msg); err != nil {
		r.logf("reconcile: recording an event: %v", err)
	}
}

func (r *Reconciler) redact(s string) string { return redact(s, r.secrets) }

func (r *Reconciler) logf(format string, args ...any) {
	if r.d.Log != nil {
		r.d.Log(fmt.Sprintf(format, args...))
	}
}
