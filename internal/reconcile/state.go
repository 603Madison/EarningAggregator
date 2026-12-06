// Package reconcile compares the wanted state in the store with what really
// exists (links, routes and NAT rules, containers) and fixes the difference.
// It is the only thing that starts provider containers.
package reconcile

// ConnState is a connection's state as shown to the owner.
type ConnState string

// The only connection states.
const (
	StateOnline    ConnState = "online"
	StateStarting  ConnState = "starting"
	StatePaused    ConnState = "paused"
	StateOffline   ConnState = "offline"
	StateAttention ConnState = "attention"
)

// Fixed reasons, in plain words. The UI tests rely on these exact strings.
const (
	ReasonPaused       = "Paused by you."
	ReasonLinkDown     = "The link is down. Devices here are blocked until it is back."
	ReasonIfaceMissing = "This interface is not present."
	ReasonNoGateway    = "No gateway found for this interface."
	ReasonDuplicate    = "Shares its public IP with another connection, so this device was not started."
	ReasonCrashLoop    = "The client keeps stopping. Retrying every 5 minutes."
	ReasonNeedsAccount = "A provider needs its account details or terms."
	ReasonStarting     = "Starting."
	ReasonCheckingIP   = "Checking this connection's public IP."
	ReasonNoDevices    = "No devices are running here."
)

// StateInput is what a connection's state is derived from.
type StateInput struct {
	Enabled, LinkUp, HasGateway, IPKnown bool
	// IfaceMissing is true when the saved interface does not exist at all;
	// it is offline like a down link, with its own reason.
	IfaceMissing bool
	// DuplicateOf is the id of the connection that owns this one's public
	// IP, or 0.
	DuplicateOf int64
	// WantedRunning counts devices wanted running that are not blocked by
	// their provider account; Running counts devices actually running.
	WantedRunning, Running int
	CrashLoop              bool
	// NeedsAccount is true when a device wanted running is blocked because
	// its provider's terms are not accepted or account fields are missing.
	NeedsAccount bool
}

// DeriveState returns the state and its reason. Precedence: paused, then
// offline (link down or interface missing), then attention (no gateway,
// duplicate IP, crash loop, account needed), then starting, then online.
func DeriveState(in StateInput) (ConnState, string) {
	switch {
	case !in.Enabled:
		return StatePaused, ReasonPaused
	case in.IfaceMissing:
		return StateOffline, ReasonIfaceMissing
	case !in.LinkUp:
		return StateOffline, ReasonLinkDown
	case !in.HasGateway:
		return StateAttention, ReasonNoGateway
	case in.DuplicateOf != 0:
		return StateAttention, ReasonDuplicate
	case in.CrashLoop:
		return StateAttention, ReasonCrashLoop
	case in.NeedsAccount:
		return StateAttention, ReasonNeedsAccount
	case in.WantedRunning == 0:
		return StateOnline, ReasonNoDevices
	case in.Running < in.WantedRunning && !in.IPKnown:
		return StateStarting, ReasonCheckingIP
	case in.Running < in.WantedRunning:
		return StateStarting, ReasonStarting
	}
	return StateOnline, ""
}
