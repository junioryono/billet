// Package realsandbox gives billet's real Firecracker tests a network namespace, a
// bridge, a chroot base and a jail-uid range of their own (#1254, #1257), so a test on a
// host a production node shares never makes a workspace's veth, rewrites the workspace or
// egress tables, or sweeps a snapshot store of the node's.
//
// A real test calls Enter once it knows it can run. In the machine's first network
// namespace Enter builds a sandbox and runs that one test again inside it, by exact name,
// under `ip netns exec`, then ends the outer run; inside the sandbox it answers what the
// test is to use. The sandbox is:
//
//   - a network namespace, billet-selftest-<tag>, with its own lo, IP forwarding, the
//     host role's guard (rendered from the role's network.nft.j2 for the sandbox's
//     bridge when a test reaches a storage network, BILLET_TEST_SANDBOX_GUARD; otherwise
//     as far as a node's egress host needs it), and a bridge,
//     bst<tag>, answered by a dnsmasq of the sandbox's own that writes its leases where a
//     node reads a bridge's (config.DHCPLeaseDir);
//   - an uplink, a veth bsu<its /30> to the host's namespace (no billet alias, never bw-*), whose
//     exclusive add reserves its range host-wide,
//     masqueraded there by a table of the sandbox's own, ip billet_selftest_<tag>, and in
//     the sandbox by one inside it, so a guest reaches the internet as one on a node's
//     bridge does, and the test's own process resolves through the sandbox's dnsmasq
//     (/etc/netns/<name>/resolv.conf);
//   - rbd run in the host's namespace (an `rbd` that is `nsenter --net=/proc/1/ns/net`):
//     `rbd device map` in any other namespace maps the device and never returns, waiting
//     for a udev event broadcast in the host's alone (measured 2026-12-02, Ceph 20.2.0,
//     kernel 7.0), and a kernel client made in a namespace that is thrown away would
//     outlive it;
//   - cgroup2 mounted again in the child's mount namespace, which `ip netns exec`'s fresh
//     sysfs hides, and the jailer needs;
//   - a chroot base, so a snapshot store, claims and lifecycle locks, of its own
//     (/srv/j<tag>, made exclusively and removed once it holds no jail: a longer one puts
//     a jail's API socket past sun_path's 108 bytes), and a jail-uid range apart
//     from a production node's (BILLET_TEST_JAIL_UID_MIN, 960000 by default, 64 of them);
//   - a teardown that ends every process in its namespace, or jailed under its chroot base
//     (the jailer's --chroot-base-dir, or a VMM's --id naming a jail there), each through a
//     pidfd judged again, before it removes what it made, by name, and only what it made.
//
// The host must forward the uplink's traffic (its forward hook accepts it), as a node's host
// role makes it; Docker's default FORWARD policy of DROP leaves a sandbox with no internet, and
// its build refuses. A package's TestMain and init run in the outer run before any test,
// outside what Unsandboxed reads, so they do only what may run beside a node (e2e's pulls an
// image), never what changes its network.
//
// Everything is named with its tag and removed by that name when the outer test ends,
// whether the inner run passed, failed or was killed. Nothing here imports billet's
// production packages' internals, and nothing in production imports this package.
package realsandbox
