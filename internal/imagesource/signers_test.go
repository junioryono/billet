package imagesource

import (
	"os"
	"strings"
	"testing"

	"github.com/sigstore/sigstore-go/pkg/fulcio/certificate"
	"github.com/sigstore/sigstore-go/pkg/verify"
)

// summary is what a Fulcio certificate from GitHub Actions says, reduced to the
// fields billet's policy reads.
func summary(san, repo string) certificate.Summary {
	return certificate.Summary{
		CertificateIssuer:      "CN=sigstore-intermediate,O=sigstore.dev",
		SubjectAlternativeName: san,
		Extensions: certificate.Extensions{
			Issuer:              GitHubOIDCIssuer,
			SourceRepositoryURI: repo,
		},
	}
}

// EACH HOME IS ACCEPTED ONLY WITH ITS OWN REPOSITORY (#963). A transfer changes a
// certificate's SAN and source repository together (measured 2026-11-30), so the
// policy accepts the old pair and the new pair and nothing that mixes them. The
// identities come from the same function VerifySignature builds its verifier
// from, and are judged by the library's own matcher.
func TestEachSignerIsAcceptedOnlyWithItsOwnRepository(t *testing.T) {
	t.Parallel()

	identities, err := certificateIdentities(billetPolicy())
	if err != nil {
		t.Fatal(err)
	}

	const (
		oldSAN  = "https://github.com/junioryono/billet/.github/workflows/guest-image.yml@refs/heads/main"
		newSAN  = "https://github.com/billet-dev/billet/.github/workflows/guest-image.yml@refs/heads/main"
		oldRepo = "https://github.com/junioryono/billet"
		newRepo = "https://github.com/billet-dev/billet"
	)

	for _, tc := range []struct {
		name      string
		san, repo string
		accept    bool
	}{
		{name: "before the move", san: oldSAN, repo: oldRepo, accept: true},
		{name: "after the move", san: newSAN, repo: newRepo, accept: true},
		{name: "new SAN, old repository", san: newSAN, repo: oldRepo},
		{name: "old SAN, new repository", san: oldSAN, repo: newRepo},
		{name: "new SAN, no repository", san: newSAN},
		{name: "another workflow at the new home", repo: newRepo,
			san: "https://github.com/billet-dev/billet/.github/workflows/ci.yml@refs/heads/main"},
		{name: "a pull request at the new home", repo: newRepo,
			san: "https://github.com/billet-dev/billet/.github/workflows/guest-image.yml@refs/pull/1/head"},
		{name: "a third owner", repo: "https://github.com/someone/billet",
			san: "https://github.com/someone/billet/.github/workflows/guest-image.yml@refs/heads/main"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, err := verify.CertificateIdentities(identities).Verify(summary(tc.san, tc.repo))
			if tc.accept && err != nil {
				t.Fatalf("billet's own signature was refused: %v", err)
			}
			if !tc.accept && err == nil {
				t.Fatal("a certificate that is not billet's publishing workflow at its own " +
					"repository was accepted")
			}
		})
	}
}

// NAMING EITHER OF BILLET'S OWN IDENTITIES GIVES BILLET'S WHOLE POLICY, both
// pairs included, rather than a bare SAN with no repository bound to it.
func TestPolicyForEitherOfBilletsIdentitiesIsBilletsPolicy(t *testing.T) {
	t.Parallel()

	src, err := ParseSource("https://mirror.internal/billet")
	if err != nil {
		t.Fatal(err)
	}

	for _, identity := range []string{DefaultSigningIdentity, NextSigningIdentity} {
		p, err := PolicyFor(src, identity, GitHubOIDCIssuer, false)
		if err != nil {
			t.Fatal(err)
		}
		if p.SourceRepositoryURI != "https://github.com/"+DefaultRepo || len(p.Also) != 1 ||
			p.Also[0].Identity != NextSigningIdentity ||
			p.Also[0].SourceRepositoryURI != "https://github.com/"+NextRepo {
			t.Fatalf("PolicyFor(%q) = %+v, want billet's policy with both homes", identity, p)
		}
	}
}

// THE REAL SIGNATURE IS ACCEPTED THROUGH THE OLD PAIR, AND ONLY THROUGH IT. With
// the second home alone the genuine signature from DefaultRepo is refused, so the
// accepting test above is not passing because the verifier ignores the pairs.
func TestARealSignatureNeedsItsOwnHomeInThePolicy(t *testing.T) {
	t.Parallel()

	manifest, err := os.ReadFile("testdata/signed-manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	bundle, err := os.ReadFile("testdata/signed-manifest.sigstore.json")
	if err != nil {
		t.Fatal(err)
	}

	both := billetPolicy()
	if err := VerifySignature(manifest, bundle, both); err != nil {
		t.Fatalf("the genuine signature was refused by the policy that names both homes: %v", err)
	}

	nextOnly := Policy{
		Required:            true,
		Identity:            NextSigningIdentity,
		Issuer:              GitHubOIDCIssuer,
		SourceRepositoryURI: "https://github.com/" + NextRepo,
	}
	if err := VerifySignature(manifest, bundle, nextOnly); err == nil {
		t.Fatal("a signature from DefaultRepo satisfied a policy naming only NextRepo")
	}

	crossed := Policy{
		Required:            true,
		Identity:            DefaultSigningIdentity,
		Issuer:              GitHubOIDCIssuer,
		SourceRepositoryURI: "https://github.com/" + NextRepo,
	}
	if err := VerifySignature(manifest, bundle, crossed); err == nil {
		t.Fatal("a signature from DefaultRepo satisfied DefaultRepo's SAN paired with NextRepo")
	}

	// THE ALTERNATE IS WHAT VERIFIES HERE, so a verifier that read only the first
	// signer would refuse it: after the transfer it is NextRepo's signatures that
	// arrive through Also, and this is the same path with the homes swapped.
	alternateOnly := Policy{
		Required:            true,
		Identity:            NextSigningIdentity,
		Issuer:              GitHubOIDCIssuer,
		SourceRepositoryURI: "https://github.com/" + NextRepo,
		Also: []Signer{{
			Identity:            DefaultSigningIdentity,
			SourceRepositoryURI: "https://github.com/" + DefaultRepo,
		}},
	}
	if err := VerifySignature(manifest, bundle, alternateOnly); err != nil {
		t.Fatalf("a genuine signature matching only the policy's second signer was refused, "+
			"so signatures published after the move would be too: %v", err)
	}

	crossedAlternate := alternateOnly
	crossedAlternate.Also = []Signer{{
		Identity:            DefaultSigningIdentity,
		SourceRepositoryURI: "https://github.com/" + NextRepo,
	}}
	if err := VerifySignature(manifest, bundle, crossedAlternate); err == nil {
		t.Fatal("a second signer's SAN was accepted with the other home's repository")
	}
}

// WHAT A PULL ANNOUNCES IS EVERY PAIR IT ENFORCES. Printing only the first SAN
// tells an operator the old workflow is required while both are accepted.
func TestAcceptedNamesEverySignerWithItsRepository(t *testing.T) {
	t.Parallel()

	got := billetPolicy().Accepted()
	for _, want := range []string{
		DefaultSigningIdentity, "https://github.com/" + DefaultRepo,
		NextSigningIdentity, "https://github.com/" + NextRepo,
		GitHubOIDCIssuer,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("Accepted() = %q, missing %q", got, want)
		}
	}
}
