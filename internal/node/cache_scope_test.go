package node

import (
	"log/slog"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/provider"
)

// namespacedSession is a cache service under namespace, as a node's is its deployment's
// and its site's, and one session of it scoped by spec.
func namespacedSession(
	t *testing.T, namespace string, trust provider.TrustClass, spec *config.CacheSpec,
) (*CacheService, *cacheSession) {
	t.Helper()

	service, err := NewCacheService("http://172.20.0.1:7718", namespace, t.TempDir(),
		&fakeCacheStore{}, &fakeVolumeAttacher{}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("NewCacheService: %v", err)
	}

	instance := provider.InstanceName(scopedLease)
	if _, err := service.PrepareScoped(instance, CacheSessionScope{
		Trust: trust, LeaseID: scopedLease, Epoch: 1, Cache: spec,
	}); err != nil {
		t.Fatalf("PrepareScoped: %v", err)
	}

	session := service.sessionOf(instance)

	return service, session
}

// A KEY'S REPOSITORY IS READ BACK FROM WHAT cacheKeyFor WROTE under the node's whole
// namespace, a deployment and a site whose name may hold a slash itself, for every cache a
// default-branch session keys by its repository, and never from any other key (#1524).
func TestACacheKeysRepositoryIsReadFromItsScope(t *testing.T) {
	t.Parallel()

	const namespace = "3f2a9c-deployment/home/rack-2"

	scoped, session := namespacedSession(t, namespace, provider.TrustUntrusted, defaultBranchCache())
	for _, kind := range []config.CacheKind{config.CacheDocker, config.CacheSticky, config.CacheGo, config.CacheBazel,
		config.CacheActions} {
		key := scoped.cacheKeyFor(session, kind, "amd64", "npm/a/b")
		if got, ok := CacheKeyRepository(namespace, key); !ok || got != "acme/api" {
			t.Errorf("the %s key %q reads as %q, %t; want acme/api", kind, key, got, ok)
		}
	}

	trusted, plain := namespacedSession(t, namespace, provider.TrustTrusted, nil)
	for _, key := range []string{
		trusted.cacheKeyFor(plain, config.CacheDocker, "amd64", ""),
		trusted.cacheKeyFor(plain, config.CacheSticky, "amd64", "npm"),
		// A GUEST'S OWN KEY OF SIX SEGMENTS, under the plain namespace.
		trusted.cacheKeyFor(plain, config.CacheSticky, "amd64", "a.scoped/trusted/evil/repo/amd64/go"),
		// A TRUSTED-ONLY TIER'S BUILD CACHE, scoped by its trust alone.
		trusted.cacheKeyFor(plain, config.CacheGo, "", ""),
		trusted.actionsStoreKey(plain, "a/b/c/d/e/f", "v1"),
		namespace + ".scoped/trusted/-/api/amd64/go",
		namespace + ".scoped/trusted/acme/-/amd64/go",
		namespace + ".scoped/unknown/acme/api/amd64/go",
		namespace + ".scoped/trusted/acme/api/go",
		"other-deployment/home/rack-2.scoped/trusted/acme/api/amd64/go",
	} {
		if got, ok := CacheKeyRepository(namespace, key); ok {
			t.Errorf("the key %q reads as repository %q; want none", key, got)
		}
	}
}
