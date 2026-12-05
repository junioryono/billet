package node

import (
	"errors"
	"fmt"
	"strings"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/dispatch"
	"github.com/junioryono/billet/internal/provider"
)

// scopedNamespaceSuffix separates default-branch namespaces from every key a
// guest can name. A guest's key becomes `<namespace>/<key>`, always with a
// slash after the namespace, so no key any node build accepts can spell a
// key under `<namespace>.scoped/`, and a trusted session can never clone what
// an untrusted pool published there.
const scopedNamespaceSuffix = ".scoped"

// sessionPolicy is the publication policy a session was scoped with. A session
// with no cache configuration (an older control plane, or a record from before
// tiers[].cache) is trusted-only, which is the legacy behaviour.
func sessionPolicy(session *cacheSession) config.CachePublish {
	if session.cache == nil {
		return config.CachePublishTrustedOnly
	}

	return session.cache.Publish.Effective()
}

// sessionSetting is one cache's setting for a session, the legacy default when
// the session carries no configuration.
func sessionSetting(session *cacheSession, kind config.CacheKind) config.CacheSetting {
	if session.cache != nil {
		return session.cache.Setting(kind)
	}

	legacy := config.Tier{Intercept: session.intercept}.EffectiveCache()

	return legacy.Setting(kind)
}

// DockerStoreKey is the store key of a trusted-only or off tier's Docker image store
// for one guest architecture (the guest's name for it: amd64 or arm64), under a node's
// cache namespace. The acceptance matrix asks the store for it to know a cold run's
// image store has been published.
func DockerStoreKey(namespace, architecture string) string {
	return namespace + "/" + dockerStoreKey + architecture
}

// cacheKeyFor is the store key a session's cache of one kind uses. EVERY key a
// session's cache reads or writes is built here.
//
// A trusted-only or off session keeps exactly the keys it always had, so no
// published generation is orphaned by an upgrade: the Docker store at
// `<ns>/docker-images/<arch>`, a sticky disk at `<ns>/<key>`. A default-branch
// session's keys live under a namespace of their own, scoped by the pool's trust
// class, the repository and the architecture.
func (s *CacheService) cacheKeyFor(session *cacheSession, kind config.CacheKind, arch,
	rest string,
) string {
	legacyKind := kind == config.CacheDocker || kind == config.CacheSticky
	if legacyKind && sessionPolicy(session) != config.CachePublishDefaultBranch {
		if kind == config.CacheDocker {
			return DockerStoreKey(s.namespace, arch)
		}

		return s.qualifiedKey(rest)
	}

	// THE CACHES THAT HAD NO KEYS BEFORE tiers[].cache ALWAYS LIVE UNDER THE
	// SCOPED ROOT, whatever the policy, so none of them can be named by a guest.
	// A trusted-only tier has no repository scope, and is keyed by its trust.
	if arch == "" {
		arch = "any"
	}
	owner, repository := "-", "-"
	if session.cache != nil && session.cache.Owner != "" {
		owner, repository = strings.ToLower(session.cache.Owner), strings.ToLower(session.cache.Repository)
	}
	key := s.namespace + scopedNamespaceSuffix + "/" + session.trust.String() + "/" +
		owner + "/" + repository + "/" + arch + "/" + string(kind)
	if rest != "" {
		key += "/" + rest
	}

	return key
}

// CacheKeyRepository is the repository a store key cacheKeyFor scoped under namespace
// names, as `owner/repository`, and false for any other key: one a tier scoped by its
// trust alone, and every key under the plain namespace, a trusted-only tier's sticky
// disk, Docker store and Actions cache entries among them (#1524). The namespace is the
// node's whole one (its deployment and site), since a site's name may hold a slash.
func CacheKeyRepository(namespace, key string) (string, bool) {
	rest, ok := strings.CutPrefix(key, namespace+scopedNamespaceSuffix+"/")
	if !ok {
		return "", false
	}

	// TRUST, OWNER, REPOSITORY, ARCHITECTURE AND KIND, and what follows the kind.
	parts := strings.SplitN(rest, "/", 5)
	if len(parts) < 5 || parts[0] != provider.TrustTrusted.String() && parts[0] != provider.TrustUntrusted.String() {
		return "", false
	}

	owner, repository := parts[1], parts[2]
	if owner == "" || owner == "-" || repository == "" || repository == "-" {
		return "", false
	}

	return owner + "/" + repository, true
}

// defaultBranchScope reports whether a cache configuration scopes its caches by
// the job's proven ref rather than a static workflow.
func defaultBranchScope(spec *config.CacheSpec) bool {
	return spec != nil && spec.Publish.Effective() == config.CachePublishDefaultBranch
}

// cacheOwner and cacheRepository are the scope a session's kill switch is
// asked about: the tier's cache scope, or the static interception scope.
func (session *cacheSession) cacheOwner() string {
	if session.cache != nil && session.cache.Owner != "" {
		return session.cache.Owner
	}

	return session.owner
}

func (session *cacheSession) cacheRepository() string {
	if session.cache != nil && session.cache.Repository != "" {
		return session.cache.Repository
	}

	return session.repository
}

// publicationAllowed says whether a completed job's writes may be published
// under its session's policy: a trusted pool's successful job under
// trusted-only, a proven default-branch job under default-branch, never under
// off.
func publicationAllowed(session *cacheSession, succeeded bool, authority dispatch.CacheAuthority) bool {
	switch sessionPolicy(session) {
	case config.CachePublishTrustedOnly:
		return succeeded && session.trust == provider.TrustTrusted
	case config.CachePublishDefaultBranch:
		return succeeded && authorisesPublication(session, authority)
	default:
		return false
	}
}

// validateSessionCache refuses a cache configuration a session cannot be
// scoped by: a default-branch namespace needs the repository it belongs to.
func validateSessionCache(spec *config.CacheSpec) error {
	if spec == nil {
		return nil
	}
	if !spec.Publish.Valid() {
		return fmt.Errorf("node: unknown cache publication policy %q", spec.Publish)
	}
	if spec.Publish.Effective() != config.CachePublishDefaultBranch {
		return nil
	}

	return errors.Join(config.CheckCacheScopeSegment(spec.Owner),
		config.CheckCacheScopeSegment(spec.Repository))
}

// authorisesPublication reports whether a completion's authority lets this
// session publish what the default branch reads.
//
// EVERYTHING IS CHECKED AGAIN HERE, on the node that holds the volumes: the
// authority names the exact lease the session belongs to and the repository
// its namespace is scoped by, and it must be proven. A grant for another lease
// on the same request, or for another repository in the same organization
// pool, publishes nothing.
func authorisesPublication(session *cacheSession, authority dispatch.CacheAuthority) bool {
	return sessionPolicy(session) == config.CachePublishDefaultBranch &&
		session.leaseID != "" && authority.LeaseID == session.leaseID &&
		authority.Proven && authority.PublishDefault &&
		strings.EqualFold(authority.Owner, session.cache.Owner) &&
		strings.EqualFold(authority.Repository, session.cache.Repository)
}
