package agentauth

import (
	"crypto/sha256"
	"encoding/hex"
)

// TokenFingerprint names a token by the SHA-256 of its bearer (#518): what a golden
// build's jail records of each token before it is pushed to the guest, and what the control
// plane matches against the tokens it proved revoked before it clears a capture. The one
// function both sides use, so a token is never named two ways. A hash of a high-entropy
// bearer gives nothing of it back; it is still kept root's alone and never logged.
func TokenFingerprint(bearer string) string {
	sum := sha256.Sum256([]byte(bearer))

	return "sha256:" + hex.EncodeToString(sum[:])
}
