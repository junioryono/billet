package nodeclient

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"time"

	"github.com/junioryono/billet/internal/nodeapi"
)

// The record writer's two seams, for the fixtures in the external test
// package. Each returns the function that restores the default; the fixtures
// that use them are serial.

// SetInvocationIDForTest replaces how the record reads the process's systemd
// invocation.
func SetInvocationIDForTest(f func() string) func() {
	saved := invocationID
	invocationID = f

	return func() { invocationID = saved }
}

// SetInstallRecordForTest replaces the one call the record writer makes into
// the durable installer.
func SetInstallRecordForTest(f func(dir, name string, write func(io.Writer) error) (string, error)) func() {
	saved := installRecord
	installRecord = f

	return func() { installRecord = saved }
}

// DefaultInstallRecord is the production installation call, for a fixture
// that wraps it.
func DefaultInstallRecord() func(dir, name string, write func(io.Writer) error) (string, error) {
	return installRecord
}

// RecordFieldNames are the record's seven members, in the order the type
// declares them, for a fixture that pins the set by name.
var RecordFieldNames = []string{"schema", "node", "deployment", "incarnation", "invocation_id", "endpoint", "registered_at"}

// SetDrainServingDoneForTest installs the hook the drain's serving worker
// calls as it returns.
func SetDrainServingDoneForTest(f func()) func() {
	saved := drainServingDone
	drainServingDone = f

	return func() { drainServingDone = saved }
}

// SetWireForTest stands in for the version a registration negotiated.
func SetWireForTest(c *Client, version int) { c.wire.Store(int64(version)) }

// BackoffForTest is the pause the loop takes after a failed registration.
func BackoffForTest(opts LoopOptions, c *Client) time.Duration { return backoffFor(opts, c) }

// DialerForTest is the dialer the transport of a built client's controller at
// index i dials with, so a test can hold its bounds to the ones a failover
// depends on.
func DialerForTest(c *Client, i int) *net.Dialer { return c.targets[i].dialer }

// IsNoAnswerForTest reports whether an error says the controller gave no answer.
func IsNoAnswerForTest(err error) bool { return errors.Is(err, errNoAnswer) }

// SetLookupForTest replaces how the controller at index i of a client of
// several looks its name up.
func SetLookupForTest(c *Client, i int, f func(ctx context.Context, network, host string) ([]netip.Addr, error)) {
	c.targets[i].resolving.lookup = f
}

// SetConnectForTest replaces how the controller at index i of a client of
// several connects to one address its name was looked up to.
func SetConnectForTest(c *Client, i int, f func(ctx context.Context, network, address string) (net.Conn, error)) {
	c.targets[i].resolving.connect = f
}

// AddrsInForTest is addrsIn: a lookup's answer in a network, zones kept.
func AddrsInForTest(ips []net.IPAddr, network string) []netip.Addr { return addrsIn(ips, network) }

// SetInLineHookForTest has the loop tell f of each command it runs in line, as it
// begins to wait for what runs beside it.
func SetInLineHookForTest(opts *LoopOptions, f func(kind string)) {
	opts.inLine = func(kind nodeapi.CommandKind) { f(string(kind)) }
}

// SetWaitsBehindHookForTest has the loop tell f of each launch, by request, as it
// begins to wait for a destroy of its request the node holds.
func SetWaitsBehindHookForTest(opts *LoopOptions, f func(request int64)) { opts.waitsBehind = f }

// SetChannelDecidedHookForTest has the loop tell f, at each registration's serve, whether
// it dials a relay channel: the decision a test reads a count of dials after.
func SetChannelDecidedHookForTest(opts *LoopOptions, f func(dials bool)) { opts.channelDecided = f }
