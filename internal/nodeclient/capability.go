package nodeclient

import (
	"slices"
	"sync"

	"github.com/junioryono/billet/internal/nodeapi"
)

// workspaceCapability is what this process's registrations say it can do with workspaces:
// one value every registration reads, whichever path sends it, so a drain's and a
// recovery's say what the first did.
//
// IT ONLY GROWS (#1302). A node computes its capability when it starts, and one whose egress
// host became ready later (another node owned its network namespace's tables, or the role's
// guard was missing) runs workspaces from then on: a sweep that finds more registers again
// to say so. What it published stays published, as before this, since nothing says what
// the plane does with a node that stops advertising what its workspaces run on.
type workspaceCapability struct {
	mu        sync.Mutex
	published *nodeapi.WorkspaceCapability
}

func newWorkspaceCapability(initial *nodeapi.WorkspaceCapability) *workspaceCapability {
	return &workspaceCapability{published: cloneCapability(initial)}
}

// get is what a registration says now; nil for nothing.
func (w *workspaceCapability) get() *nodeapi.WorkspaceCapability {
	if w == nil {
		return nil
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	return cloneCapability(w.published)
}

// awaiting says whether something a node's host readiness gates, running workspaces or
// browser sessions, is not yet published: once both are, asking again gains nothing, and
// each asking can change the host's rules.
func (w *workspaceCapability) awaiting() bool {
	if w == nil {
		return false
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	return w.published == nil || !w.published.Runs || !w.published.Browsers ||
		w.published.OwnAddress == nodeapi.OwnAddressUnlearned
}

// gain takes into what is published whatever now adds to it, answering whether it added
// anything. A capability of another store is not this node's to merge, and adds nothing.
func (w *workspaceCapability) gain(now *nodeapi.WorkspaceCapability) bool {
	if w == nil || now == nil {
		return false
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	if w.published == nil {
		w.published = cloneCapability(now)

		return true
	}

	if now.Store != w.published.Store {
		return false
	}

	merged := *cloneCapability(w.published)
	merged.Runs = merged.Runs || now.Runs
	merged.Builds = merged.Builds || now.Builds
	merged.Suspends = merged.Suspends || now.Suspends
	merged.Forks = merged.Forks || now.Forks
	merged.Browsers = merged.Browsers || now.Browsers

	// THE OWN ADDRESS ONLY GROWS (#1437), none said < unlearned < refused: one learned is
	// kept and refused, so a later reading that has learned none says less than is true; and a
	// node that said nothing because it ran no workspace yet says what it can now.
	if ownAddressRank(now.OwnAddress) > ownAddressRank(merged.OwnAddress) {
		merged.OwnAddress = now.OwnAddress
	}

	for _, home := range now.Homes {
		if !merged.ServesHome(home.Kind) {
			merged.Homes = append(merged.Homes, home)
		}
	}

	// FORKING IS SAID APART ONLY BY A NODE THAT DOES NOT SUSPEND (NodeWorkspaceCapability):
	// one that suspends forks too, and says so by Suspends alone.
	if merged.Suspends {
		merged.Forks = false
	}

	gained := merged.Runs != w.published.Runs || merged.Builds != w.published.Builds ||
		merged.Suspends != w.published.Suspends || merged.Forks != w.published.Forks ||
		merged.Browsers != w.published.Browsers || len(merged.Homes) != len(w.published.Homes) ||
		merged.OwnAddress != w.published.OwnAddress

	w.published = &merged

	return gained
}

// ownAddressRank orders what a capability says of its own address: nothing, unlearned, refused.
func ownAddressRank(said string) int {
	switch said {
	case nodeapi.OwnAddressRefused:
		return 2
	case nodeapi.OwnAddressUnlearned:
		return 1
	default:
		return 0
	}
}

func cloneCapability(c *nodeapi.WorkspaceCapability) *nodeapi.WorkspaceCapability {
	if c == nil {
		return nil
	}

	out := *c
	out.Homes = slices.Clone(c.Homes)

	return &out
}
