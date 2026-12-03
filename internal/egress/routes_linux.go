package egress

import (
	"bufio"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"math/bits"
	"net/netip"
	"os"
	"strings"
)

// linkRoutes is every IPv4 network this host reaches directly by a route of its own (#1320),
// read from /proc/net/route: an address given as a /32 with a link route beside it, or a
// point-to-point peer, is on the host's network though no interface's mask says so.
func linkRoutes() ([]netip.Prefix, error) {
	f, err := os.Open("/proc/net/route")
	if err != nil {
		return nil, err
	}
	defer f.Close()

	return parseLinkRoutes(f)
}

// parseLinkRoutes reads /proc/net/route's table: every route that is up, has no gateway and is
// not a default one, as the network it reaches. A line that does not read is an error, never a
// route left out.
func parseLinkRoutes(r io.Reader) ([]netip.Prefix, error) {
	var out []netip.Prefix

	sc := bufio.NewScanner(r)
	header := true

	for sc.Scan() {
		if header {
			header = false

			continue
		}

		fields := strings.Fields(sc.Text())
		if len(fields) < 8 {
			return nil, fmt.Errorf("egress: a route of %d fields", len(fields))
		}

		dest, gateway, mask, err := routeWords(fields[1], fields[2], fields[7])
		if err != nil {
			return nil, err
		}

		var flags uint32
		if _, err := fmt.Sscanf(fields[3], "%X", &flags); err != nil {
			return nil, fmt.Errorf("egress: a route's flags %q: %w", fields[3], err)
		}

		// UP, NO GATEWAY, NOT THE DEFAULT.
		const up = 0x1
		if flags&up == 0 || gateway != 0 || mask == 0 {
			continue
		}

		ones := bits.LeadingZeros32(^mask)
		if mask<<ones != 0 {
			return nil, fmt.Errorf("egress: a route's mask %08x is not a prefix", mask)
		}

		var a [4]byte
		binary.BigEndian.PutUint32(a[:], dest)
		out = append(out, netip.PrefixFrom(netip.AddrFrom4(a), ones).Masked())
	}

	if err := sc.Err(); err != nil {
		return nil, err
	}

	return out, nil
}

// routeWords reads /proc/net/route's destination, gateway and mask: each eight hex digits of a
// word the kernel writes in its own byte order, which is little-endian wherever billet runs, so
// that 0001A8C0 is 192.168.1.0.
func routeWords(raw ...string) (uint32, uint32, uint32, error) {
	var words [3]uint32

	for i, r := range raw {
		b, err := hex.DecodeString(r)
		if err != nil || len(b) != 4 {
			return 0, 0, 0, fmt.Errorf("egress: a route's word %q is not eight hex digits", r)
		}

		words[i] = binary.BigEndian.Uint32([]byte{b[3], b[2], b[1], b[0]})
	}

	return words[0], words[1], words[2], nil
}
