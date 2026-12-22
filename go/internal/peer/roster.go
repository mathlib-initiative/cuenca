// Package peer describes connectivity from the installed WireGuard rosters.
// It predicts configured links, not the current health of a connection.
package peer

// Roster records when a machine's current address, key and caller identity
// first appeared, and the last revision installed on the host. Heads and local
// builds have an implicit current roster (Through == 0). A negative Through
// means that the installed revision could not be confirmed.
type Roster struct {
	Since   int64 `json:"peer_since,omitempty"`
	Through int64 `json:"peer_through,omitempty"`
}

// Connected requires both ends to have installed the other's identity.
// The zero value retains full connectivity for local builds.
func (r Roster) Connected(other Roster) bool {
	return (r.Through == 0 || r.Through >= other.Since) &&
		(other.Through == 0 || other.Through >= r.Since)
}
