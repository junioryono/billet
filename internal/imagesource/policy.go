package imagesource

import (
	"fmt"
	"regexp"
	"strings"
)

// GitHubOIDCIssuer is the issuer a GitHub Actions workflow's certificate carries.
const GitHubOIDCIssuer = "https://token.actions.githubusercontent.com"

// PublishWorkflow is the workflow allowed to sign billet's images.
//
// NAMED, NOT JUST THE REPOSITORY. A certificate's SAN identifies the WORKFLOW that
// requested it, so pinning only the repository would accept a signature from any
// other workflow in it -- including one added by a pull request, which is a far
// lower bar to clear than compromising the release process.
const PublishWorkflow = ".github/workflows/guest-image.yml"

// PublishRef is the git ref images may be signed from.
//
// PINNED, AND THE FIRST VERSION OF THIS WAS NOT. It ended `@refs/.+`, reasoning
// that a release cut from another branch should fail review rather than fail
// verification. That reasoning was wrong in a way that matters: a certificate's
// ref is whatever ref the workflow RAN on, so a contributor who opens a pull
// request modifying guest-image.yml gets a certificate reading
// `.../guest-image.yml@refs/pull/N/head` -- which that pattern accepted. Opening a
// pull request is a far lower bar than compromising the release process.
const PublishRef = "refs/heads/main"

// DefaultSigningIdentity is the certificate SAN a manifest from billet must carry.
//
// DERIVED FROM THE ONE CONSTANT NAMING THIS PROJECT, like the fetch URL, because a
// project that moves between accounts and forgets one of them gets a signature
// mismatch that reads exactly like an attack.
//
// ANCHORED AT BOTH ENDS AND FULLY ESCAPED. Unanchored, `guest-image\.yml` also
// matches `guest-image.yml.evil`; unescaped, `github.com` matches `githubXcom`.
// Every literal here goes through QuoteMeta for that reason rather than being
// trusted to contain no metacharacters today.
var DefaultSigningIdentity = signingIdentity(DefaultRepo)

// PreviousSigningIdentity is what billet's images were signed as before the move
// to DefaultRepo (#963).
var PreviousSigningIdentity = signingIdentity(PreviousRepo)

func signingIdentity(repo string) string {
	return fmt.Sprintf(`^https://github\.com/%s/%s@%s$`,
		regexp.QuoteMeta(repo),
		regexp.QuoteMeta(PublishWorkflow),
		regexp.QuoteMeta(PublishRef))
}

// Policy says what a source demands before its manifest may be trusted.
type Policy struct {
	// Required is whether the manifest's signature must verify.
	Required bool
	// Identity is the certificate SAN pattern a valid signature must carry.
	Identity string
	// Issuer is the OIDC issuer that certificate must come from.
	Issuer string
	// SourceRepositoryURI binds a reusable workflow to the repository it builds.
	SourceRepositoryURI string
	// Also names further signers accepted under the same issuer. A certificate
	// satisfies the policy by matching one signer whole: its SAN and its source
	// repository together, never one signer's SAN with another's repository.
	Also []Signer
}

// Signer is a SAN pattern paired with the source repository it must come from.
type Signer struct {
	Identity            string
	SourceRepositoryURI string
}

// signers lists every SAN and repository pair the policy accepts.
func (p Policy) signers() []Signer {
	return append([]Signer{{Identity: p.Identity, SourceRepositoryURI: p.SourceRepositoryURI}},
		p.Also...)
}

// billetPolicy is what billet's own images must be signed by: the publishing
// workflow at DefaultRepo, or the same workflow at PreviousRepo for what was
// published before the move, each from its own repository.
//
// NOT PINNED TO THE REPOSITORY'S NUMERIC ID, although a transfer keeps it. The
// repository at DefaultRepo has carried two IDs: the signature in
// testdata/signed-manifest.sigstore.json carries 1324755884 and v0.51.0's release
// 1355631884 (read 2026-11-30), so a pin would refuse genuine older signatures.
func billetPolicy() Policy {
	return Policy{
		Required:            true,
		Identity:            DefaultSigningIdentity,
		Issuer:              GitHubOIDCIssuer,
		SourceRepositoryURI: "https://github.com/" + DefaultRepo,
		Also: []Signer{{
			Identity:            PreviousSigningIdentity,
			SourceRepositoryURI: "https://github.com/" + PreviousRepo,
		}},
	}
}

// PolicyFor decides what verification a source demands.
//
// THE MANIFEST IS THE ONLY THING THAT MAKES THE DIGESTS MEAN ANYTHING. Every asset
// is checked against a digest the manifest names, so a manifest an attacker serves
// names digests of bytes the attacker chose and every check passes. The signature
// is what binds the manifest to the workflow that produced it, and without it the
// rest of the verification is a checksum against itself.
//
// SO A MISSING POLICY IS AN ERROR RATHER THAN A SKIP. The tempting shape --
// "verify if an identity is configured" -- fails open exactly when an operator
// points at their own mirror and configures nothing, which is the common case and
// the one where the guarantee silently disappears.
func PolicyFor(src Source, identity, issuer string, skip bool) (Policy, error) {
	identity = strings.TrimSpace(identity)
	issuer = strings.TrimSpace(issuer)

	// EXPLICIT, AND IT WINS. An air-gapped deployment distributing its own images
	// has a real reason; the point is that it is an act somebody performed rather
	// than what happens when nothing is set.
	if skip {
		return Policy{Required: false}, nil
	}

	if identity == "" && issuer == "" {
		if src.IsDefault() {
			return billetPolicy(), nil
		}

		return Policy{}, fmt.Errorf("imagesource: %s is not billet's own image source, so "+
			"billet's signing identity cannot vouch for what it serves, and nothing else has "+
			"been configured to. Set images.signing_identity and images.signing_issuer to the "+
			"workflow that signs your images, or pass --skip-signature-verification if this "+
			"source is trusted by other means. Refusing to import a manifest nothing has "+
			"vouched for, because every digest it names is its own", src.BaseURL)
	}

	// HALF A POLICY IS NOT A POLICY. A SAN says who the certificate is FOR; the
	// issuer says who vouched for that. Without the issuer, any authority able to
	// mint a certificate carrying that name satisfies the check.
	if identity == "" {
		return Policy{}, fmt.Errorf("imagesource: an issuer is configured with no identity, " +
			"so any workflow that issuer signs for would be accepted")
	}

	if issuer == "" {
		return Policy{}, fmt.Errorf("imagesource: a signing identity is configured with no " +
			"issuer, so any authority able to mint a certificate carrying that name would " +
			"satisfy it")
	}

	// COMPILED HERE, so an unusable pattern is a configuration error rather than
	// something discovered when a pull fails to match it at three in the morning.
	if _, err := regexp.Compile(identity); err != nil {
		return Policy{}, fmt.Errorf("imagesource: the configured signing identity is not a "+
			"usable pattern: %w", err)
	}

	if issuer == GitHubOIDCIssuer &&
		(identity == DefaultSigningIdentity || identity == PreviousSigningIdentity) {
		return billetPolicy(), nil
	}

	return Policy{Required: true, Identity: identity, Issuer: issuer}, nil
}
