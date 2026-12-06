package uplink

import (
	"context"
	"time"
)

// Lowered by tests.
var (
	watchDebounce     = 500 * time.Millisecond
	watchRestartDelay = 5 * time.Second
)

// Watch runs "ip monitor link address route" and sends one kick per burst of
// changes (at most one per 500 ms). If ip monitor cannot start or ends while
// ctx is live, it is restarted after 5 s, and a successful restart kicks once
// because changes may have been missed. The channel (capacity 1) is closed
// when ctx ends.
func Watch(ctx context.Context, r Runner) <-chan struct{} {
	out := make(chan struct{}, 1)
	go func() {
		defer close(out)
		restarted := false
		for {
			lines, err := r.Stream(ctx, "ip", "monitor", "link", "address", "route")
			if err == nil {
				if restarted {
					kick(out)
				}
				debounce(ctx, lines, out)
			}
			restarted = true
			select {
			case <-ctx.Done():
				return
			case <-time.After(watchRestartDelay):
			}
		}
	}()
	return out
}

// debounce reads lines until the stream ends or ctx is done. The first line
// of a burst arms a timer; lines before it fires are absorbed; when it fires
// one kick is sent.
func debounce(ctx context.Context, lines <-chan string, out chan<- struct{}) {
	var timer *time.Timer
	var fire <-chan time.Time
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case _, ok := <-lines:
			if !ok {
				if fire != nil {
					kick(out) // the stream ended mid-burst
				}
				return
			}
			if fire == nil {
				timer = time.NewTimer(watchDebounce)
				fire = timer.C
			}
		case <-fire:
			fire = nil
			kick(out)
		}
	}
}

// kick sends without blocking: a kick already waiting covers this one.
func kick(out chan<- struct{}) {
	select {
	case out <- struct{}{}:
	default:
	}
}
