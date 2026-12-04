package agentauth

import "testing"

// A TOKEN'S FINGERPRINT IS THE SHA-256 OF ITS BEARER, in the form the node wire holds a
// fingerprint to, and two bearers never share one.
func TestATokensFingerprintIsItsBearersDigest(t *testing.T) {
	t.Parallel()

	// printf 'ghs_x' | shasum -a 256, computed outside billet (2026-12-03).
	const want = "sha256:9f31e9044fb956c8fffdedbb088eaff39e82c932b6656be715ebea57b32e781f"

	if got := TokenFingerprint("ghs_x"); got != want {
		t.Fatalf("TokenFingerprint = %q, want %q", got, want)
	}

	if TokenFingerprint("ghs_y") == want {
		t.Error("two bearers share a fingerprint")
	}
}
