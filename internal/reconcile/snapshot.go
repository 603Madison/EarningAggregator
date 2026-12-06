package reconcile

import (
	"time"

	"github.com/603madison/earningaggregator/internal/store"
)

// Snapshot is the state the dashboard shows, as of At.
type Snapshot struct {
	At          time.Time       `json:"at"`
	Earnings    *EarningsStatus `json:"earnings"`
	Connections []ConnStatus    `json:"connections"`
}

// ConnStatus is one connection. PublicIP and LatencyMS come from the last
// successful IP check; PublicIP is empty while it is unknown.
type ConnStatus struct {
	ID        int64          `json:"id"`
	Name      string         `json:"name"`
	Iface     string         `json:"iface"`
	Kind      string         `json:"kind"`
	VLANID    int            `json:"vlanId"`
	Enabled   bool           `json:"enabled"`
	State     ConnState      `json:"state"`
	Reason    string         `json:"reason"`
	PublicIP  string         `json:"publicIp"`
	LatencyMS int            `json:"latencyMs"`
	Devices   []DeviceStatus `json:"devices"`
}

// DeviceStatus is one provider client on a connection. Since is when its
// container started, while it runs.
type DeviceStatus struct {
	Provider string       `json:"provider"`
	Name     string       `json:"name"`
	Wanted   store.Wanted `json:"wanted"`
	Running  bool         `json:"running"`
	Since    *time.Time   `json:"since"`
	Reason   string       `json:"reason"`
}

// EarningsStatus is the sum over providers that report earnings.
type EarningsStatus struct {
	TodayUSD float64 `json:"todayUsd"`
}

// clone returns a deep copy whose slices are never nil.
func (s Snapshot) clone() Snapshot {
	out := Snapshot{At: s.At, Connections: make([]ConnStatus, 0, len(s.Connections))}
	if s.Earnings != nil {
		e := *s.Earnings
		out.Earnings = &e
	}
	for _, c := range s.Connections {
		devs := make([]DeviceStatus, 0, len(c.Devices))
		for _, d := range c.Devices {
			if d.Since != nil {
				t := *d.Since
				d.Since = &t
			}
			devs = append(devs, d)
		}
		c.Devices = devs
		out.Connections = append(out.Connections, c)
	}
	return out
}

// Snapshot returns a copy of the newest snapshot. It is safe to call from any
// goroutine.
func (r *Reconciler) Snapshot() Snapshot {
	r.pubMu.Lock()
	defer r.pubMu.Unlock()
	return r.snap.clone()
}

// Subscribe returns a channel that always holds the newest snapshot (starting
// with the current one) and a cancel func that closes it. A slow reader never
// blocks Tick: an unread older snapshot is replaced by the newer one.
func (r *Reconciler) Subscribe() (<-chan Snapshot, func()) {
	r.pubMu.Lock()
	defer r.pubMu.Unlock()
	ch := make(chan Snapshot, 1)
	ch <- r.snap.clone()
	id := r.nextSub
	r.nextSub++
	r.subs[id] = ch
	cancel := func() {
		r.pubMu.Lock()
		defer r.pubMu.Unlock()
		if c, ok := r.subs[id]; ok {
			delete(r.subs, id)
			close(c)
		}
	}
	return ch, cancel
}

// publish stores s as the newest snapshot and hands it to every subscriber.
func (r *Reconciler) publish(s Snapshot) {
	r.pubMu.Lock()
	defer r.pubMu.Unlock()
	r.snap = s.clone()
	for _, ch := range r.subs {
		// Only publish sends, and it holds pubMu, so once the stale value is
		// drained the buffer has room.
		select {
		case <-ch:
		default:
		}
		select {
		case ch <- r.snap.clone():
		default:
		}
	}
}
