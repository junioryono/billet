// Package guestbrowser is the browser engine in a guest, `billet guest browser serve`
// (ADR-042, #1021): one Chrome that an application or an agent drives over CDP, that a
// person can watch and take over, and whose state is packed by an allowlist and
// restored, shared by application browser sessions (#1022) and workspace browser
// sessions (#1019). It holds both halves of the protocol its node speaks, the guest's
// server and the node's client, as guesthold does.
//
// FOUR VSOCK PORTS, which a node reaches through the VMM's own socket and nothing on any
// network can, accepting the host's CID alone. ControlPort is the node's, driven by its
// commands and never a stream kind: start from an identity with an optional profile
// pack, which answers a launch id; stop that launch with or without a pack; status.
// CDPPort is HTTP and WebSocket bytes, proxied to Chrome's DevTools endpoint on the
// guest's loopback. ViewPort is the live view, frames out and nothing it is sent acted
// on; InputPort is the same view taking input and the choice of page, from the viewer
// that joined last. The relay that
// carries a stream to one of them reads none of it (#511), so a view that may not type
// is a view opened on ViewPort, and the guest, not the stream, enforces it.
//
// CHROME STARTS ONLY ON A FORK MADE UNIQUE. A userspace RNG seeded before a capture
// returns the same value in every fork (ADR-017, measured), so no browser runs in a
// golden: the engine refuses a start unless UniqueMarker is a regular file root owns,
// which the hold writes only once the barrier (#938) has passed, and a could-not-tell
// is a refusal.
//
// THE IDENTITY IS APPLIED EXACTLY AND VERIFIED, NEVER EMULATED. What a page reads is
// read back from a page before a start answers, and a launch that differs is stopped
// and refused, naming the field and never the value. The engine has no stealth of its
// own; a LaunchHook (#1033, ee/) is the one way anything is added to a launch.
//
// WHAT THE GUEST SAYS DECIDES NOTHING BUT ITSELF, and nothing it says is quoted: the
// node's half reads a closed vocabulary and maps everything else to one error. Nothing
// a page shows or a person types is logged: input is relayed, never recorded, and the
// engine's log carries fixed words only.
package guestbrowser

import (
	"errors"
	"fmt"
	"slices"
)

// The vsock ports the engine listens on, beside the terminal's 5151 and the hold's 5152.
const (
	ControlPort = 5153
	CDPPort     = 5154
	ViewPort    = 5155
	InputPort   = 5156
)

// HardenedMarker is the file `billet guest browser harden` writes, root's and regular, once
// it has taken Chrome's whole path (#1022), and removes before it begins: the engine runs
// no Chrome without it, so a walk that stopped part-way, which may have taken the program
// and left a library beside it, starts none.
const HardenedMarker = "/run/billet/browser-path"

// UniqueMarker is the file the hold writes, root's and regular, once a fork has passed
// the barrier (#938) and before it answers "released"; only its presence is read.
const UniqueMarker = "/run/billet/unique"

// Code is a refusal in the closed vocabulary both halves share.
type Code string

// The codes. Anything else a guest says is CodeUnknown on the node's side.
const (
	CodeNotUnique        Code = "not_unique"
	CodeIdentityInvalid  Code = "identity_invalid"
	CodeIdentityMismatch Code = "identity_mismatch"
	CodeChromeAbsent     Code = "chrome_absent"
	CodeStartFailed      Code = "start_failed"
	CodeBusy             Code = "busy"
	CodeNotRunning       Code = "not_running"
	CodeUncleanExit      Code = "unclean_exit"
	CodePackInvalid      Code = "pack_invalid"
	CodePackTooLarge     Code = "pack_too_large"
	CodeRequestInvalid   Code = "request_invalid"
	CodeInternal         Code = "internal"
	CodeUnknown          Code = "unknown"
)

// codes is the vocabulary a guest's answer is held to; CodeUnknown is the node's own.
var codes = []Code{
	CodeNotUnique, CodeIdentityInvalid, CodeIdentityMismatch, CodeChromeAbsent, CodeStartFailed,
	CodeBusy, CodeNotRunning, CodeUncleanExit, CodePackInvalid, CodePackTooLarge, CodeRequestInvalid,
	CodeInternal,
}

// known reports whether c is in the vocabulary a guest may answer with.
func known(c Code) bool { return slices.Contains(codes, c) }

// Error is a refusal: its code, and for an identity the field it was refused on, one of
// Fields. It never carries a value.
type Error struct {
	Code  Code
	Field string
}

func (e *Error) Error() string {
	if e.Field != "" {
		return fmt.Sprintf("guestbrowser: %s (%s)", e.Code, e.Field)
	}

	return "guestbrowser: " + string(e.Code)
}

// Is matches another *Error by its code alone, so errors.Is(err, ErrBusy) holds for
// every busy refusal.
func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)

	return ok && t.Field == "" && t.Code == e.Code
}

// The sentinels, one per code.
var (
	ErrNotUnique        = &Error{Code: CodeNotUnique}
	ErrIdentityInvalid  = &Error{Code: CodeIdentityInvalid}
	ErrIdentityMismatch = &Error{Code: CodeIdentityMismatch}
	ErrChromeAbsent     = &Error{Code: CodeChromeAbsent}
	ErrStartFailed      = &Error{Code: CodeStartFailed}
	ErrBusy             = &Error{Code: CodeBusy}
	ErrNotRunning       = &Error{Code: CodeNotRunning}
	ErrUncleanExit      = &Error{Code: CodeUncleanExit}
	ErrPackInvalid      = &Error{Code: CodePackInvalid}
	ErrPackTooLarge     = &Error{Code: CodePackTooLarge}
	ErrRequestInvalid   = &Error{Code: CodeRequestInvalid}
	ErrInternal         = &Error{Code: CodeInternal}
	ErrUnknown          = &Error{Code: CodeUnknown}
)

// ErrEngineTooOld is a start that learns refused as a request the engine cannot read:
// an engine older than learning (#1022) refuses the field strictly, so its image
// predates browser sessions. The node's own request is well formed by construction.
var ErrEngineTooOld = errors.New("guestbrowser: the guest's engine cannot learn an identity, so its image " +
	"predates browser sessions")

// refusal is err as a code and a field for the wire: an *Error as itself, anything else
// as internal, so nothing but the vocabulary leaves the guest.
func refusal(err error) (Code, string) {
	if e, ok := errors.AsType[*Error](err); ok && known(e.Code) {
		return e.Code, e.Field
	}

	return CodeInternal, ""
}
