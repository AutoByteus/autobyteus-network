package membership

import (
	"time"
)

// State is what the program reports about its membership (design § Data Contract, role action `status`).
type State string

const (
	NotJoined       State = "notJoined"
	WaitingApproval State = "waitingApproval"
	Joined          State = "joined"
	Expired         State = "expired"
	SignedOut       State = "signedOut"
	Unreachable     State = "unreachable"
)

// ConnectingGrace is how long the program may still be connecting before it reports the network unreachable.
const ConnectingGrace = 20 * time.Second

// stateInput is everything the state is read from.
type stateInput struct {
	// backend is ipn.State's text: NoState, NeedsLogin, NeedsMachineAuth, Stopped, Starting, Running.
	backend string
	// keyExpiry is this machine's node key expiry while the network knows it.
	keyExpiry *time.Time
	// remembered is what the program kept from its last time joined.
	remembered memory
	now        time.Time
	// connectingSince is when the backend last left Running (or started) without reaching it again.
	connectingSince time.Time
}

// stateOf reads the state and the sentence the card shows.
func stateOf(in stateInput) (State, string) {
	expired := func(at *time.Time) bool { return at != nil && !at.IsZero() && !at.After(in.now) }
	switch in.backend {
	case "Running":
		if expired(in.keyExpiry) {
			return Expired, "This machine's sign-in has expired. Sign in again."
		}
		return Joined, "Connected to your private network."
	case "NeedsMachineAuth":
		return WaitingApproval, "Signed in. This machine waits for an administrator of the network to approve it."
	case "NeedsLogin", "Stopped":
		if !in.remembered.Joined {
			return NotJoined, "Not on a private network. Sign in to join."
		}
		if expired(in.keyExpiry) || expired(in.remembered.KeyExpiry) {
			return Expired, "This machine's sign-in has expired. Sign in again."
		}
		return SignedOut, "This machine was signed out of the private network (it may have been removed). Sign in again."
	default: // NoState, Starting
		if in.now.Sub(in.connectingSince) >= ConnectingGrace {
			return Unreachable, "The private network cannot be reached from this computer now. It keeps trying."
		}
		if in.remembered.Joined {
			return Joined, "Connecting to your private network…"
		}
		return NotJoined, "Starting…"
	}
}
