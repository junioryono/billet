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
	// ChannelBulk carries streams of megabits each (a browser session's live view,
	// #1022; a workspace's screen, #1010), so they never sit in front of a person's
	// keystrokes. A node dials it from VersionBrowserSessions.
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
	// StreamWorkspaceCheckout is what a workspace's guest says its checkout holds that is
	// nowhere else (#1039, VersionWorkspaceCheckout), named by its compute lease: the node
	// writes the one request it may make, a report, and the stream carries the guest's
	// answer alone, which the node never reads. A freeze is the node's own to ask, never a
	// stream's.
	StreamWorkspaceCheckout StreamKind = "workspace-checkout"
	// StreamWorkspaceAgent is what a workspace's guest says its coding agent is doing
	// (#1324, VersionAgentState), named by its compute lease: the node writes the one
	// request the guest's service answers, and the stream carries the guest's answer alone,
	// which the node never reads.
	StreamWorkspaceAgent StreamKind = "workspace-agent"
	// StreamWorkspaceAgentStart is its owner's start of a workspace's guest's coding agent
	// that has ended, and StreamWorkspaceAgentRestart the same of one that may still run, its
	// session ended first (#1462, VersionAgentStart), named by its compute lease: the node
	// writes the one request the kind names to the guest's checkout service, and the stream
	// carries the guest's answer alone, which the node never reads. Each changes the guest, so
	// it is opened once for each ask.
	StreamWorkspaceAgentStart   StreamKind = "workspace-agent-start"
	StreamWorkspaceAgentRestart StreamKind = "workspace-agent-restart"
	// StreamBrowserCDP is a browser session's DevTools endpoint (the guest engine's port
	// 5154, ADR-042), named by its compute lease: an application's CDP client, byte for
	// byte (#1022). On the interactive channel.
	StreamBrowserCDP StreamKind = "browser-cdp"
	// StreamBrowserView is a browser session's live view that takes no input (5155): the
	// guest, not the stream, refuses what it is sent, so a view token that grants only
	// this kind can never type. On the bulk channel.
	StreamBrowserView StreamKind = "browser-view"
	// StreamBrowserInput is the live view that takes input (5156). On the bulk channel.
	StreamBrowserInput StreamKind = "browser-input"
	// StreamBrowserProfile carries a persisting browser session's saved profile between
	// the plane and the node that runs it (#1023, VersionBrowserContexts), named by its
	// compute lease and session, in the direction its open's Profile says. It never
	// reaches the guest: the node reads the pack it saved, or writes the pack a start
	// restores, in its own spool. On the bulk channel.
	StreamBrowserProfile StreamKind = "browser-profile"
)

// BrowserStream says kind reaches a browser session's guest engine, which only a node
// at VersionBrowserSessions knows.
func BrowserStream(kind StreamKind) bool {
	return kind == StreamBrowserCDP || kind == StreamBrowserView || kind == StreamBrowserInput
}

// StreamClass is the channel a stream of kind is opened on: the live view's and a
// profile's on the bulk channel, so neither sits in front of a keystroke, and every other
// on the interactive one.
func StreamClass(kind StreamKind) ChannelClass {
	if kind == StreamBrowserView || kind == StreamBrowserInput || kind == StreamBrowserProfile {
		return ChannelBulk
	}

	return ChannelInteractive
}

// The directions a profile stream carries a pack (StreamBrowserProfile).
const (
	// ProfileSave is the node's saved pack, which the plane reads; the node writes the
	// pack and nothing after it.
	ProfileSave = "save"
	// ProfileLoad is a pack a start restores, which the plane writes and then ends its
	// half of the stream; the node answers one line, ProfileLoaded or a closed code, once
	// it has verified the pack's size and SHA-256.
	ProfileLoad = "load"
)

// ProfileLoaded is the line a node answers a loaded pack it verified and kept with.
const ProfileLoaded = "ok"

// ProfileTransfer is what a profile stream's open names beyond its compute and session:
// its direction, and the pack's size and SHA-256 (a load's, which the node holds the
// bytes to; a save's, which the plane already recorded from the save's answer).
type ProfileTransfer struct {
	Direction string `json:"direction"`
	Size      int64  `json:"size"`
	Digest    string `json:"digest"`
}

// StreamOpen is what the plane asks a node to reach when it opens a relay stream:
// the payload of the stream's open, decoded leniently by the node, as a command is.
// AN OPEN IS A COMMAND: a registration proves who a node is, only this says what it
// may reach, and a node reaches only an instance it holds.
type StreamOpen struct {
	Kind StreamKind `json:"kind"`
	// Lease names a job's lease (StreamJobTerminal).
	Lease string `json:"lease,omitempty"`
	// Compute names a workspace's compute lease (StreamWorkspaceTerminal,
	// StreamWorkspacePort, StreamWorkspaceCheckout, StreamWorkspaceAgent,
	// StreamWorkspaceAgentStart, StreamWorkspaceAgentRestart) or a browser
	// session's (StreamBrowserCDP, StreamBrowserView, StreamBrowserInput).
	Compute string `json:"compute,omitempty"`
	// Port is the preview port (StreamWorkspacePort).
	Port uint16 `json:"port,omitempty"`
	// Session is the browser session a browser stream reaches (StreamBrowserCDP,
	// StreamBrowserView, StreamBrowserInput), which its node holds the instance to: one
	// recorded as another session's, or none, is not reached.
	Session string `json:"session,omitempty"`
	// Profile is a profile stream's direction and pack (StreamBrowserProfile).
	Profile *ProfileTransfer `json:"profile,omitempty"`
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
