package app

import (
	"reflect"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/imagesource"
	"github.com/junioryono/billet/internal/releasesource"
)

func TestReleasePolicyBindsTheRepositoryUnlessTheSignerIsOverridden(t *testing.T) {
	t.Parallel()

	billets, err := releasesource.PolicyForRelease(false)
	if err != nil {
		t.Fatal(err)
	}
	if billets.SourceRepositoryURI != "https://github.com/"+releasesource.DefaultRepo ||
		len(billets.Also) != 1 {
		t.Fatalf("billet's release policy does not bind both homes to their repositories: %+v",
			billets)
	}

	for _, tc := range []struct {
		name    string
		release *config.ReleaseConfig
		want    releasesource.Policy
	}{
		{name: "default", want: billets},
		{name: "explicit default", release: &config.ReleaseConfig{
			SigningIdentity: releasesource.DefaultSigningIdentity,
			SigningIssuer:   imagesource.GitHubOIDCIssuer,
		}, want: billets},
		// The previous home named in the config is still billet: both pairs, not a
		// bare SAN with no repository bound to it.
		{name: "explicit previous home", release: &config.ReleaseConfig{
			SigningIdentity: releasesource.PreviousSigningIdentity,
			SigningIssuer:   imagesource.GitHubOIDCIssuer,
		}, want: billets},
		// A mirror's own signer replaces billet's whole: billet's repositories
		// vouch for nothing a mirror signs.
		{name: "custom signer", release: &config.ReleaseConfig{
			SigningIdentity: "https://example.org/release",
			SigningIssuer:   "https://example.org/issuer",
		}, want: releasesource.Policy{
			Required: true,
			Identity: "https://example.org/release",
			Issuer:   "https://example.org/issuer",
		}},
		{name: "billet's identity under another issuer", release: &config.ReleaseConfig{
			SigningIdentity: releasesource.DefaultSigningIdentity,
			SigningIssuer:   "https://example.org/issuer",
		}, want: releasesource.Policy{
			Required: true,
			Identity: releasesource.DefaultSigningIdentity,
			Issuer:   "https://example.org/issuer",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			policy, err := ReleasePolicyFor(&config.Config{Release: tc.release}, false)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(policy, tc.want) {
				t.Fatalf("release policy = %+v, want %+v", policy, tc.want)
			}
		})
	}
}
