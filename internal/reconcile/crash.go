package reconcile

import "time"

const (
	crashLimit   = 3                // crashes within crashWindow that make a loop
	crashWindow  = 10 * time.Minute //
	crashBackoff = 5 * time.Minute  // no restart this long after the last crash of a loop
)

// devKey identifies a device: one provider on one connection.
type devKey struct {
	conn     int64
	provider string
}

// crashTracker remembers when each device's client stopped on its own.
// It is used only from Tick, under the reconciler's mutex.
type crashTracker struct {
	at map[devKey][]time.Time
}

func newCrashTracker() *crashTracker { return &crashTracker{at: map[devKey][]time.Time{}} }

// Record counts one crash at t and drops crashes older than the window.
func (c *crashTracker) Record(k devKey, t time.Time) {
	c.at[k] = append(c.recent(k, t), t)
}

// Looping reports whether the device crashed crashLimit times in the
// crashWindow ending at now.
func (c *crashTracker) Looping(k devKey, now time.Time) bool {
	return len(c.recent(k, now)) >= crashLimit
}

// MayStart reports whether a restart may be tried at now: always, unless the
// device is looping and its last crash was less than crashBackoff ago.
func (c *crashTracker) MayStart(k devKey, now time.Time) bool {
	r := c.recent(k, now)
	if len(r) < crashLimit {
		return true
	}
	return now.Sub(r[len(r)-1]) >= crashBackoff
}

// Forget drops a device's history (it was deleted).
func (c *crashTracker) Forget(k devKey) { delete(c.at, k) }

// Keys lists the devices with a history.
func (c *crashTracker) Keys() []devKey {
	out := make([]devKey, 0, len(c.at))
	for k := range c.at {
		out = append(out, k)
	}
	return out
}

func (c *crashTracker) recent(k devKey, now time.Time) []time.Time {
	var out []time.Time
	for _, t := range c.at[k] {
		if now.Sub(t) <= crashWindow {
			out = append(out, t)
		}
	}
	return out
}
