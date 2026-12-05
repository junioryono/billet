package node

import (
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/provider"
)

// A KEY'S REPOSITORY IS READ BACK FROM WHAT cacheKeyFor WROTE, for every cache a
// default-branch session keys by its repository, and never from any other key (#1524).
func TestACacheKeysRepositoryIsReadFromItsScope(t *testing.T) {
	t.Parallel()

	scoped, _, instance := scopedService(t, provider.TrustUntrusted, defaultBranchCache(), nil, &fakeCacheStore{})
	session := scoped.sessionOf(instance)

	for _, kind := range []config.CacheKind{config.CacheDocker, config.CacheSticky, config.CacheGo, config.CacheBazel} {
		key := scoped.cacheKeyFor(session, kind, "amd64", "npm")
		if got, ok := CacheKeyRepository(key); !ok || got != "acme/api" {
			t.Errorf("the %s key %q reads as %q, %t; want acme/api", kind, key, got, ok)
		}
	}

	trusted, _, trustedInstance := scopedService(t, provider.TrustTrusted, nil, nil, &fakeCacheStore{})
	plain := trusted.sessionOf(trustedInstance)

	for _, key := range []string{
		trusted.cacheKeyFor(plain, config.CacheDocker, "amd64", ""),
		trusted.cacheKeyFor(plain, config.CacheSticky, "amd64", "npm"),
		trusted.cacheKeyFor(plain, config.CacheGo, "", ""),
		"test-deployment.scoped/trusted/-/-/any/go",
		"acme/api/go",
	} {
		if got, ok := CacheKeyRepository(key); ok {
			t.Errorf("the key %q reads as repository %q; want none", key, got)
		}
	}
}
