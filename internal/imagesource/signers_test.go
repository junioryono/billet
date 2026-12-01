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
// policy accepts the new home's pair and the previous home's pair and nothing
// that mixes them. The identities come from the same function VerifySignature
// builds its verifier from, and are judged by the library's own matcher.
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

	for _, identity := range []string{DefaultSigningIdentity, PreviousSigningIdentity} {
		p, err := PolicyFor(src, identity, GitHubOIDCIssuer, false)
		if err != nil {
			t.Fatal(err)
		}
		if p.SourceRepositoryURI != "https://github.com/"+DefaultRepo || len(p.Also) != 1 ||
			p.Also[0].Identity != PreviousSigningIdentity ||
			p.Also[0].SourceRepositoryURI != "https://github.com/"+PreviousRepo {
			t.Fatalf("PolicyFor(%q) = %+v, want billet's policy with both homes", identity, p)
		}
	}
}

// THE REAL SIGNATURE, MADE AT THE PREVIOUS HOME, IS ACCEPTED THROUGH ITS OWN
// PAIR AND ONLY THROUGH IT. It verifies under billet's policy, where the
// previous home is the second signer, so a verifier that read only the first
// signer would refuse every release and image published before the move.
func TestARealSignatureFromThePreviousHomeStillVerifies(t *testing.T) {
	t.Parallel()

	manifest, err := os.ReadFile("testdata/signed-manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	bundle, err := os.ReadFile("testdata/signed-manifest.sigstore.json")
	if err != nil {
		t.Fatal(err)
	}

	if err := VerifySignature(manifest, bundle, billetPolicy()); err != nil {
		t.Fatalf("a genuine signature from before the move was refused by billet's policy, "+
			"so every release and image published before it would be too: %v", err)
	}

	newOnly := Policy{
		Required:            true,
		Identity:            DefaultSigningIdentity,
		Issuer:              GitHubOIDCIssuer,
		SourceRepositoryURI: "https://github.com/" + DefaultRepo,
	}
	if err := VerifySignature(manifest, bundle, newOnly); err == nil {
		t.Fatal("a signature from the previous home satisfied a policy naming only the new one")
	}

	crossed := Policy{
		Required:            true,
		Identity:            DefaultSigningIdentity,
		Issuer:              GitHubOIDCIssuer,
		SourceRepositoryURI: "https://github.com/" + DefaultRepo,
		Also: []Signer{{
			Identity:            PreviousSigningIdentity,
			SourceRepositoryURI: "https://github.com/" + DefaultRepo,
		}},
	}
	if err := VerifySignature(manifest, bundle, crossed); err == nil {
		t.Fatal("the previous home's SAN was accepted with the new home's repository")
	}
}

// WHAT A PULL ANNOUNCES IS EVERY PAIR IT ENFORCES. Printing only the first SAN
// tells an operator one workflow is required while both are accepted.
func TestAcceptedNamesEverySignerWithItsRepository(t *testing.T) {
	t.Parallel()

	got := billetPolicy().Accepted()
	for _, want := range []string{
		DefaultSigningIdentity, "https://github.com/" + DefaultRepo,
		PreviousSigningIdentity, "https://github.com/" + PreviousRepo,
		GitHubOIDCIssuer,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("Accepted() = %q, missing %q", got, want)
		}
	}
}

// A DATED RELEASE AT EITHER HOME IS BILLET'S OWN SOURCE. A deployment that pinned
// an image by its download URL before the move keeps billet's policy, rather
// than being asked to configure a signer for billet's own releases.
func TestADatedReleaseAtEitherHomeIsOfficial(t *testing.T) {
	t.Parallel()

	for _, repo := range []string{DefaultRepo, PreviousRepo} {
		src, err := ParseSource("https://github.com/" + repo + "/releases/download/guest-20261109-002634")
		if err != nil {
			t.Fatal(err)
		}
		if !src.IsDefault() {
			t.Errorf("a dated release at %s is not billet's own source", repo)
		}
	}
	other, err := ParseSource("https://github.com/someone/billet/releases/download/guest-20261109-002634")
	if err != nil {
		t.Fatal(err)
	}
	if other.IsDefault() {
		t.Error("a dated release at another owner's repository counted as billet's own source")
	}
}
