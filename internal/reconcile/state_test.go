package reconcile

import "testing"

func TestDeriveState(t *testing.T) {
	// healthy is an enabled, linked, checked connection with one device running.
	healthy := StateInput{Enabled: true, LinkUp: true, HasGateway: true, IPKnown: true, WantedRunning: 1, Running: 1}
	with := func(f func(*StateInput)) StateInput {
		in := healthy
		f(&in)
		return in
	}
	tests := []struct {
		name   string
		in     StateInput
		state  ConnState
		reason string
	}{
		{"healthy is online", healthy, StateOnline, ""},
		{"no wanted devices is online", with(func(s *StateInput) { s.WantedRunning, s.Running = 0, 0 }), StateOnline, ReasonNoDevices},
		{"no wanted devices with unknown IP is online", with(func(s *StateInput) { s.WantedRunning, s.Running, s.IPKnown = 0, 0, false }), StateOnline, ReasonNoDevices},

		// paused beats everything below it.
		{"paused beats offline", with(func(s *StateInput) { s.Enabled, s.LinkUp = false, false }), StatePaused, ReasonPaused},
		{"paused beats missing interface", with(func(s *StateInput) { s.Enabled, s.IfaceMissing, s.LinkUp = false, true, false }), StatePaused, ReasonPaused},
		{"paused beats no gateway", with(func(s *StateInput) { s.Enabled, s.HasGateway = false, false }), StatePaused, ReasonPaused},
		{"paused beats duplicate", with(func(s *StateInput) { s.Enabled, s.DuplicateOf = false, 1 }), StatePaused, ReasonPaused},
		{"paused beats crash loop", with(func(s *StateInput) { s.Enabled, s.CrashLoop = false, true }), StatePaused, ReasonPaused},
		{"paused beats needs account", with(func(s *StateInput) { s.Enabled, s.NeedsAccount = false, true }), StatePaused, ReasonPaused},
		{"paused beats starting", with(func(s *StateInput) { s.Enabled, s.Running = false, 0 }), StatePaused, ReasonPaused},

		// offline beats attention and starting.
		{"link down", with(func(s *StateInput) { s.LinkUp = false }), StateOffline, ReasonLinkDown},
		{"missing interface", with(func(s *StateInput) { s.LinkUp, s.IfaceMissing = false, true }), StateOffline, ReasonIfaceMissing},
		{"missing interface even if LinkUp claimed", with(func(s *StateInput) { s.IfaceMissing = true }), StateOffline, ReasonIfaceMissing},
		{"offline beats no gateway", with(func(s *StateInput) { s.LinkUp, s.HasGateway = false, false }), StateOffline, ReasonLinkDown},
		{"offline beats duplicate", with(func(s *StateInput) { s.LinkUp, s.DuplicateOf = false, 1 }), StateOffline, ReasonLinkDown},
		{"offline beats crash loop", with(func(s *StateInput) { s.LinkUp, s.CrashLoop = false, true }), StateOffline, ReasonLinkDown},
		{"offline beats needs account", with(func(s *StateInput) { s.LinkUp, s.NeedsAccount = false, true }), StateOffline, ReasonLinkDown},
		{"offline beats starting", with(func(s *StateInput) { s.LinkUp, s.Running = false, 0 }), StateOffline, ReasonLinkDown},
		{"offline with no devices", with(func(s *StateInput) { s.LinkUp, s.WantedRunning, s.Running = false, 0, 0 }), StateOffline, ReasonLinkDown},

		// attention causes, in order, and beating starting.
		{"no gateway", with(func(s *StateInput) { s.HasGateway = false }), StateAttention, ReasonNoGateway},
		{"no gateway beats duplicate", with(func(s *StateInput) { s.HasGateway, s.DuplicateOf = false, 1 }), StateAttention, ReasonNoGateway},
		{"no gateway with no devices", with(func(s *StateInput) { s.HasGateway, s.WantedRunning, s.Running = false, 0, 0 }), StateAttention, ReasonNoGateway},
		{"duplicate", with(func(s *StateInput) { s.DuplicateOf = 1 }), StateAttention, ReasonDuplicate},
		{"duplicate beats crash loop", with(func(s *StateInput) { s.DuplicateOf, s.CrashLoop = 1, true }), StateAttention, ReasonDuplicate},
		{"crash loop", with(func(s *StateInput) { s.CrashLoop, s.Running = true, 0 }), StateAttention, ReasonCrashLoop},
		{"crash loop beats needs account", with(func(s *StateInput) { s.CrashLoop, s.NeedsAccount = true, true }), StateAttention, ReasonCrashLoop},
		{"needs account", with(func(s *StateInput) { s.NeedsAccount, s.WantedRunning, s.Running = true, 0, 0 }), StateAttention, ReasonNeedsAccount},
		{"attention beats starting", with(func(s *StateInput) { s.DuplicateOf, s.Running = 2, 0 }), StateAttention, ReasonDuplicate},
		{"needs account beats starting", with(func(s *StateInput) { s.NeedsAccount, s.Running = true, 0 }), StateAttention, ReasonNeedsAccount},

		// starting beats online.
		{"starting while IP unknown", with(func(s *StateInput) { s.IPKnown, s.Running = false, 0 }), StateStarting, ReasonCheckingIP},
		{"starting", with(func(s *StateInput) { s.Running = 0 }), StateStarting, ReasonStarting},
		{"starting with one of two", with(func(s *StateInput) { s.WantedRunning, s.Running = 2, 1 }), StateStarting, ReasonStarting},
		{"running with IP unknown stays online", with(func(s *StateInput) { s.IPKnown = false }), StateOnline, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			state, reason := DeriveState(tt.in)
			if state != tt.state || reason != tt.reason {
				t.Fatalf("DeriveState(%+v) = %q, %q; want %q, %q", tt.in, state, reason, tt.state, tt.reason)
			}
		})
	}
}

func TestReasonsArePlainSentences(t *testing.T) {
	for _, r := range []string{ReasonPaused, ReasonLinkDown, ReasonIfaceMissing, ReasonNoGateway, ReasonDuplicate,
		ReasonCrashLoop, ReasonNeedsAccount, ReasonCheckingIP, ReasonStarting, ReasonNoDevices} {
		if r == "" || r[len(r)-1] != '.' {
			t.Errorf("reason %q is not a sentence", r)
		}
	}
}
