package egress

import (
	"net/netip"
	"slices"
	"strings"
	"testing"
)

// THE NETWORKS A HOST REACHES DIRECTLY ARE ITS ROUTES WITH NO GATEWAY (#1320), as /proc/net/route
// writes them: a link route beside a /32 address is one, the default and a route through a
// gateway are not, a route that is down is not, and a line that does not read is an error.
func TestTheHostsLinkRoutesAreItsRoutesWithNoGateway(t *testing.T) {
	t.Parallel()

	table := `Iface	Destination	Gateway 	Flags	RefCnt	Use	Metric	Mask		MTU	Window	IRTT
eno2	00000000	FE01A8C0	0003	0	0	100	00000000	0	0	0
eno2	0001A8C0	00000000	0001	0	0	100	00FFFFFF	0	0	0
eth1	00710BCB	00000000	0001	0	0	0	00FFFFFF	0	0	0
eth1	820B0C2D	00000000	0005	0	0	0	FFFFFFFF	0	0	0
eth2	000064C6	01020304	0003	0	0	0	0000FFFF	0	0	0
eth3	0000FE00	00000000	0000	0	0	0	0000FFFF	0	0	0
`

	got, err := parseLinkRoutes(strings.NewReader(table))
	if err != nil {
		t.Fatal(err)
	}

	want := []netip.Prefix{
		netip.MustParsePrefix("192.168.1.0/24"), netip.MustParsePrefix("203.11.113.0/24"),
		netip.MustParsePrefix("45.12.11.130/32"),
	}
	if !slices.Equal(got, want) {
		t.Errorf("the link routes read as %v, want %v", got, want)
	}

	for name, bad := range map[string]string{
		"a short line":        "eth1\t00710BCB\t00000000\n",
		"a word not hex":      "eth1\tZZ710BCB\t00000000\t0001\t0\t0\t0\t00FFFFFF\n",
		"a mask not a prefix": "eth1\t00710BCB\t00000000\t0001\t0\t0\t0\t00FF00FF\n",
	} {
		if routes, err := parseLinkRoutes(strings.NewReader("header\n" + bad)); err == nil {
			t.Errorf("%s: read as %v, want an error", name, routes)
		}
	}
}
