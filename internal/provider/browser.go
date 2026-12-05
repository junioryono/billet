package provider

import (
	"context"
	"fmt"
	"io"
)

// WorkloadBrowser is an application's browser session (#1022): a restore of a browser
// golden in a network namespace of its own (Spec.Workspace names the namespace, with no
// volume and no preview port), trusted, with no runner registration and no checkout,
// whose guest starts its browser engine (#1021, ADR-042) once its fork is proved unique
// and released. It is a workspace's network without a workspace's data: nothing in it
// is anyone's to keep once the session ends.
const WorkloadBrowser Workload = WorkloadWorkspace + 1

// BrowserSpec is what a browser session's VMM needs beyond a Spec.
type BrowserSpec struct {
	// SessionID names the session; the instance is still named for its compute lease
	// (InstanceName).
	SessionID string
}

// BrowserHost is a backend that runs browser sessions. Its absence, or a BrowserReady
// that answers an error, refuses every browser launch; an optional capability carries
// no safety invariant by its absence.
type BrowserHost interface {
	// BrowserReady is nil when this host can start a browser session now, and
	// otherwise wraps ErrWorkspaceNotReady with what is missing.
	BrowserReady(ctx context.Context) error

	// LaunchBrowser restores the golden want names into a new VMM for spec, in a
	// namespace of its own, and answers once the fork is proved unique and released:
	// never before, since until then what runs in it is its golden's. Idempotent by the
	// instance's name: asked again, it finishes what an earlier launch did not, and a
	// fork it finds that was never released is ended and restored afresh.
	LaunchBrowser(ctx context.Context, spec Spec, snapshot string, want SnapshotEvidence) (*Instance, error)

	// DialBrowser connects to a port of session's guest, only once its fork is recorded as
	// session's, proved unique and released, and only to the VMM that record is of: no dial
	// reaches a fork still held, another session's, or another kind of guest under its
	// name. ErrWorkspaceNotRunning is a session not yet released, ErrNotWorkspace an
	// instance that is not session's, and ErrNoGuestListener a guest with nothing on the
	// port. What it returns carries the guest's bytes, which nothing on the host reads.
	DialBrowser(ctx context.Context, instance, session string, port int) (io.ReadWriteCloser, error)
}

// CheckBrowser refuses a browser session's spec that is not one: one naming no session
// or no namespace, one whose namespace carries a volume or a preview port, which only a
// workspace has, or one carrying a runner registration.
func CheckBrowser(spec Spec) error {
	switch {
	case spec.Workload != WorkloadBrowser:
		return fmt.Errorf("provider: %s asks to run a %s as a browser session", spec.Name, spec.Workload)
	case spec.Browser == nil || !SessionID(spec.Browser.SessionID):
		return fmt.Errorf("provider: %s asks to run a browser session and names none", spec.Name)
	case spec.Workspace == nil:
		return fmt.Errorf("provider: %s is a browser session with no namespace of its own", spec.Name)
	case spec.Workspace.Volume != "":
		return fmt.Errorf("provider: %s is a browser session with a volume, which only a workspace has", spec.Name)
	case len(spec.Workspace.PreviewPorts) > 0 || len(spec.Workspace.PreviewURLs) > 0:
		return fmt.Errorf("provider: %s is a browser session with preview ports, which only a workspace has",
			spec.Name)
	case spec.JITConfig != "":
		return fmt.Errorf("provider: %s is a browser session and carries a runner registration", spec.Name)
	case !spec.Egress.IsPublic() || len(spec.Egress.Storage()) > 0:
		// A FULL WORKSPACE'S EGRESS, NEVER OPEN AND NEVER A LIST (#1469): every public
		// destination, its own chain refusing what a workspace's does; a list is compiled
		// with GitHub's runner endpoints added, which a session's own list must not carry
		// unseen, and a session reaches no storage network.
		return fmt.Errorf("provider: %s is a browser session whose egress is not every public destination",
			spec.Name)
	case spec.Workspace.WorkspaceID != spec.Browser.SessionID:
		// ONE ID FOR THE SESSION AND ITS NAMESPACE, so nothing reads the one as another's.
		return fmt.Errorf("provider: %s names session %s and a namespace of %s", spec.Name,
			boundedID(spec.Browser.SessionID), boundedID(spec.Workspace.WorkspaceID))
	}

	return nil
}

// SessionID reports whether id has the shape the control plane gives a browser session: 32
// lower-case hex digits, as a compute lease's id. An empty one names nothing.
func SessionID(id string) bool {
	if len(id) != 32 {
		return false
	}

	for _, r := range id {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}

	return true
}

// boundedID keeps an id quoted in an error short.
func boundedID(s string) string {
	const limit = 64
	if len(s) <= limit {
		return s
	}

	return s[:limit] + "..."
}
