package application

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// AN APPLICATION'S EMBED ORIGINS (#1026, ADR-050) are the sites that may frame its
// browser sessions' live view: the viewer page the edge serves names them, and nothing
// else, in its Content-Security-Policy's frame-ancestors. Each is an https origin
// written exactly (a scheme, a host and a port other than 443, nothing after it), so
// what is kept is what a browser is given: no wildcard, no path, and no character a
// policy would read as anything but a host.

// MaxEmbedOrigins is how many origins an application may name.
const MaxEmbedOrigins = 16

// maxEmbedOrigin bounds one origin's text: a scheme, a host of at most 253 bytes and a
// port.
const maxEmbedOrigin = len("https://") + 253 + len(":65535")

// ParseEmbedOrigins reads the origins an application names, each one as
// ParseEmbedOrigin reads it, at most MaxEmbedOrigins, none twice; it answers them
// sorted, the one form the ledger keeps. None is an empty list, which frames nowhere.
func ParseEmbedOrigins(origins []string) ([]string, error) {
	if len(origins) > MaxEmbedOrigins {
		return nil, fmt.Errorf("application: %d embed origins named; an application names at most %d",
			len(origins), MaxEmbedOrigins)
	}

	out := make([]string, 0, len(origins))

	for _, raw := range origins {
		o, err := ParseEmbedOrigin(raw)
		if err != nil {
			return nil, err
		}

		if slices.Contains(out, o) {
			return nil, fmt.Errorf("application: embed origin %s is named twice", o)
		}

		out = append(out, o)
	}

	slices.Sort(out)

	return out, nil
}

// ParseEmbedOrigin reads one origin: https://, a DNS name or an IPv4 address of
// letters, digits, hyphens and dots, and an optional port from 1 to 65535 other than
// 443, with nothing after it. Letters are lower-cased, as a browser compares a host;
// anything else is refused, never mended.
func ParseEmbedOrigin(raw string) (string, error) {
	refuse := func(why string) (string, error) {
		return "", fmt.Errorf("application: embed origin %s is not one an application may name: %s", quoted(raw), why)
	}

	if len(raw) > maxEmbedOrigin {
		return refuse(fmt.Sprintf("it is longer than %d bytes", maxEmbedOrigin))
	}

	rest, ok := strings.CutPrefix(strings.ToLower(raw), "https://")
	if !ok {
		return refuse("an embed origin is https://, a host and an optional port")
	}

	host, port, hasPort := strings.Cut(rest, ":")

	if err := checkHost(host); err != "" {
		return refuse(err)
	}

	if hasPort {
		n, err := strconv.Atoi(port)

		switch {
		case err != nil || port == "" || port[0] == '0' || n < 1 || n > 65535 || strconv.Itoa(n) != port:
			return refuse("its port is not a number from 1 to 65535")
		case n == 443:
			return refuse("443 is https's own port; leave it out")
		}
	}

	return "https://" + rest, nil
}

// checkHost says why host is not a name an origin may carry, or nothing.
func checkHost(host string) string {
	if host == "" || len(host) > 253 {
		return "its host is empty or longer than 253 bytes"
	}

	for label := range strings.SplitSeq(host, ".") {
		if label == "" || len(label) > 63 {
			return "its host has an empty label or one longer than 63 bytes"
		}

		if label[0] == '-' || label[len(label)-1] == '-' {
			return "its host has a label that begins or ends with a hyphen"
		}

		for i := range len(label) {
			c := label[i]
			if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
				return "its host holds a character other than a letter, a digit, a hyphen or a dot " +
					"(a wildcard, a path or an internationalised name in Unicode among them; write one in punycode)"
			}
		}
	}

	return ""
}

// quoted is s quoted, cut to the longest origin first, so a refusal never echoes more
// than an origin's worth of what it was given.
func quoted(s string) string {
	if len(s) > maxEmbedOrigin {
		s = s[:maxEmbedOrigin] + "..."
	}

	return strconv.Quote(s)
}
