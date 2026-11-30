// Package workspacenet is the host side of a workspace's own network namespace
// (ADR-017, #510): the addresses of its veth, the rules inside the namespace and the
// host's rules around every one of them, the handle on the namespace a node holds,
// the DHCP its guest renews, and the one way a connection reaches the guest.
//
// A FORK KEEPS ITS GOLDEN'S ADDRESS, so every workspace's guest has the same one,
// and each lives in a namespace of its own: the guest's tap carries the golden's
// gateway, a veth joins the namespace to the host, and the namespace's traffic leaves
// under the address of its end of the veth. Firecracker's network-for-clones guidance
// is followed for that addressing only.
//
// THE HOST ENFORCES, THE GUEST CANNOT ALTER. Everything here is in the host's
// namespace or the workspace's, neither of which the guest can reach: its egress is
// the egress package's list on the host's end of the veth, the host refuses every new
// connection toward a workspace's veth from anywhere (another workspace, the physical
// network, the host's own processes), and inside the namespace the only new connection
// toward the guest is one made from a socket opened in that namespace by the node, to
// a preview port. A ruleset that cannot be proved in force refuses the launch.
//
// A LEAF: the standard library, x/sys/unix and the config whose names and widths it
// shares (depguard's workspacenet rule), so the firecracker provider and the tests that
// stand a namespace up import it without importing each other.
package workspacenet
