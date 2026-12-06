package reconcile

import (
	"testing"
	"time"
)

func TestCrashTracker(t *testing.T) {
	t0 := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	k := devKey{conn: 1, provider: "honeygain"}
	other := devKey{conn: 2, provider: "honeygain"}
	c := newCrashTracker()

	if c.Looping(k, t0) || !c.MayStart(k, t0) {
		t.Fatal("a device that never crashed is looping or held back")
	}
	c.Record(k, t0)
	c.Record(k, t0.Add(time.Minute))
	if c.Looping(k, t0.Add(time.Minute)) {
		t.Fatal("two crashes counted as a loop")
	}
	c.Record(k, t0.Add(2*time.Minute))
	last := t0.Add(2 * time.Minute)
	if !c.Looping(k, last) {
		t.Fatal("three crashes in ten minutes are not a loop")
	}
	if c.Looping(other, last) {
		t.Fatal("another device inherited the loop")
	}
	if c.MayStart(k, last.Add(5*time.Minute-time.Second)) {
		t.Fatal("restart allowed before 5 minutes after the last crash")
	}
	if !c.MayStart(k, last.Add(5*time.Minute)) {
		t.Fatal("restart not allowed 5 minutes after the last crash")
	}
	// The retry fails too: held back for another 5 minutes.
	retry := last.Add(5 * time.Minute)
	c.Record(k, retry)
	if !c.Looping(k, retry) || c.MayStart(k, retry.Add(4*time.Minute)) {
		t.Fatal("a failed retry did not hold the device back again")
	}
	if !c.MayStart(k, retry.Add(5*time.Minute)) {
		t.Fatal("second retry not allowed")
	}
	// Ten quiet minutes after the last crash end the loop.
	if c.Looping(k, retry.Add(10*time.Minute+time.Second)) {
		t.Fatal("old crashes still count after the window")
	}
}

func TestCrashTracker_SpreadOutCrashesAreNotALoop(t *testing.T) {
	t0 := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	k := devKey{conn: 1, provider: "honeygain"}
	c := newCrashTracker()
	for i := 0; i < 5; i++ {
		at := t0.Add(time.Duration(i) * 6 * time.Minute)
		c.Record(k, at)
		if c.Looping(k, at) {
			t.Fatalf("crash %d, 6 minutes apart, counted as a loop", i+1)
		}
	}
}

func TestCrashTracker_Forget(t *testing.T) {
	t0 := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	k := devKey{conn: 1, provider: "honeygain"}
	c := newCrashTracker()
	for i := 0; i < 3; i++ {
		c.Record(k, t0)
	}
	c.Forget(k)
	if c.Looping(k, t0) {
		t.Fatal("Forget kept the history")
	}
}
