package nodeapi

// ChannelProtocol is what a relay channel's connection upgrades to (VersionRelayChannel).
const ChannelProtocol = "billet-channel"

// ChannelClass is which relay channel a connection is. Each class is a connection of
// its own, so a long stream of one class never shares a connection with another's.
// The vocabulary is closed.
type ChannelClass string

const (
	// ChannelInteractive carries terminals and previews: many small streams a person is
	// waiting on.
	ChannelInteractive ChannelClass = "interactive"
	// ChannelBulk is reserved for streams of megabits each (a workspace's screen,
	// #1010), so they never sit in front of a person's keystrokes. Nothing dials it yet.
	ChannelBulk ChannelClass = "bulk"
)

// Valid reports whether c is one of the closed vocabulary.
func (c ChannelClass) Valid() bool { return c == ChannelInteractive || c == ChannelBulk }

// StreamKind is what a relay stream reaches. The vocabulary is closed, and a node
// refuses a kind it does not know (StreamUnknownKind), so a newer plane can ask and
// be told.
type StreamKind string

const (
	// StreamJobTerminal is the terminal server in a job's guest (ADR-032), named by
	// its lease.
	StreamJobTerminal StreamKind = "job-terminal"
	// StreamWorkspaceTerminal is the terminal server in a workspace's guest, named by
	// its compute lease.
	StreamWorkspaceTerminal StreamKind = "workspace-terminal"
	// StreamWorkspacePort is one of a workspace's preview ports, reached from inside
	// its own network namespace (#510), named by its compute lease and the port.
	StreamWorkspacePort StreamKind = "workspace-port"
)

// StreamOpen is what the plane asks a node to reach when it opens a relay stream:
// the payload of the stream's open, decoded leniently by the node, as a command is.
// AN OPEN IS A COMMAND: a registration proves who a node is, only this says what it
// may reach, and a node reaches only an instance it holds.
type StreamOpen struct {
	Kind StreamKind `json:"kind"`
	// Lease names a job's lease (StreamJobTerminal).
	Lease string `json:"lease,omitempty"`
	// Compute names a workspace's compute lease (StreamWorkspaceTerminal,
	// StreamWorkspacePort).
	Compute string `json:"compute,omitempty"`
	// Port is the preview port (StreamWorkspacePort).
	Port uint16 `json:"port,omitempty"`
}

// The codes a node refuses a stream with. The vocabulary is closed; a reason beside
// one is billet's own words, never a guest's.
const (
	// StreamNotFound is an instance this node does not hold.
	StreamNotFound = "not_found"
	// StreamNotPermitted is a port the workspace does not permit.
	StreamNotPermitted = "not_permitted"
	// StreamNoListener is a guest with nothing serving on the port.
	StreamNoListener = "no_listener"
	// StreamNotRunning is a workspace whose guest could not be proved running yet: not a
	// no, and asked again later.
	StreamNotRunning = "not_running"
	// StreamUnknownKind is a kind this node does not know.
	StreamUnknownKind = "unknown_kind"
	// StreamUnavailable is a node that could not reach the guest or could not tell.
	StreamUnavailable = "unavailable"
)
