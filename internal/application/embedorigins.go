package application

import (
	"errors"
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
// policy would read as anything but a host. A refusal never repeats what it was given,
// which may be a URL carrying a credential: it names the origin by its place.

// MaxEmbedOrigins is how many origins an application may name.
const MaxEmbedOrigins = 16

// maxEmbedOrigin bounds one origin's text: a scheme, a host of at most 253 bytes and a
// port.
const maxEmbedOrigin = len("https://") + 253 + len(":65535")

// ErrStoredEmbedOrigins is a stored list of embed origins that is not the one form
// ParseEmbedOrigins writes: a row billet did not write, which frames nowhere.
var ErrStoredEmbedOrigins = errors.New("application: the stored embed origins are not ones billet wrote")

// ParseEmbedOrigins reads the origins an application names, each one as
// ParseEmbedOrigin reads it, at most MaxEmbedOrigins, none twice; it answers them
// sorted, the one form the ledger keeps. None is an empty list, which frames nowhere.
func ParseEmbedOrigins(origins []string) ([]string, error) {
	if len(origins) > MaxEmbedOrigins {
		return nil, fmt.Errorf("application: %d embed origins named; an application names at most %d",
			len(origins), MaxEmbedOrigins)
	}

	out := make([]string, 0, len(origins))

	for i, raw := range origins {
		o, err := ParseEmbedOrigin(raw)
		if err != nil {
			return nil, fmt.Errorf("application: embed origin %d of %d: %w", i+1, len(origins), err)
		}

		if slices.Contains(out, o) {
			return nil, fmt.Errorf("application: embed origin %d of %d names the same origin as one before it",
				i+1, len(origins))
		}

		out = append(out, o)
	}

	slices.Sort(out)

	return out, nil
}

// StoredEmbedOrigins reads embed origins as the ledger keeps them, space-separated: only
// the exact form ParseEmbedOrigins writes, joined by single spaces, is read; anything
// else is ErrStoredEmbedOrigins, never mended, since a row billet did not write grants
// nothing. Empty is none.
func StoredEmbedOrigins(stored string) ([]string, error) {
	if stored == "" {
		return []string{}, nil
	}

	parsed, err := ParseEmbedOrigins(strings.Split(stored, " "))
	if err != nil || strings.Join(parsed, " ") != stored {
		return nil, ErrStoredEmbedOrigins
	}

	return parsed, nil
}

// errOrigin is why an origin is refused.
type errOrigin string

func (e errOrigin) Error() string {
	return "it is not one an application may name: " + string(e)
}

// ParseEmbedOrigin reads one origin: https://, a DNS name or a dotted-decimal IPv4
// address of ASCII letters, digits, hyphens and dots, and an optional port from 1 to
// 65535 other than 443, with nothing after it. ASCII letters are lower-cased, as a
// browser compares a host; anything else is refused, never mended, and the refusal says
// why without repeating what it was given.
func ParseEmbedOrigin(raw string) (string, error) {
	if len(raw) > maxEmbedOrigin {
		return "", errOrigin(fmt.Sprintf("it is longer than %d bytes", maxEmbedOrigin))
	}

	// ASCII BEFORE ANY FOLDING: Unicode's lower case of some letters is an ASCII one
	// (U+0130 is i), which would name a host the application did not write.
	for i := range len(raw) {
		if raw[i] >= 0x80 {
			return "", errOrigin("it holds a character that is not ASCII (write an internationalised name in punycode)")
		}
	}

	rest, ok := strings.CutPrefix(asciiLower(raw), "https://")
	if !ok {
		return "", errOrigin("an embed origin is https://, a host and an optional port")
	}

	host, port, hasPort := strings.Cut(rest, ":")

	if why := checkHost(host); why != "" {
		return "", errOrigin(why)
	}

	if hasPort {
		n, err := strconv.Atoi(port)

		switch {
		case err != nil || port == "" || port[0] == '0' || n < 1 || n > 65535 || strconv.Itoa(n) != port:
			return "", errOrigin("its port is not a number from 1 to 65535")
		case n == 443:
			return "", errOrigin("443 is https's own port; leave it out")
		}
	}

	return "https://" + rest, nil
}

// asciiLower is s with its ASCII capitals lower-cased and nothing else changed.
func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}

	return string(b)
}

// checkHost says why host is not a name an origin may carry, or nothing.
func checkHost(host string) string {
	if host == "" || len(host) > 253 {
		return "its host is empty or longer than 253 bytes"
	}

	labels := strings.Split(host, ".")

	for _, label := range labels {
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
					"(a wildcard, a path, a user or a query among them)"
			}
		}
	}

	// A HOST ENDING IN A NUMBER IS AN IPv4 ADDRESS TO A BROWSER (its last label decimal,
	// or 0x and hexadecimal, as the URL standard reads it), which it writes as four
	// decimal numbers: any other spelling (127.1, 0x7f000001, 127.0.0.0x1, 010.0.0.1)
	// names a host the browser would write otherwise, and so frames nothing as written.
	if endsInANumber(labels[len(labels)-1]) && !canonicalIPv4(labels) {
		return "its host ends in a number, so it is an IPv4 address, which is written as four decimal numbers " +
			"from 0 to 255 with no leading zero"
	}

	return ""
}

// endsInANumber says a host's last label makes it an IPv4 address to a browser: all
// decimal digits, or 0x followed by hexadecimal digits or nothing.
func endsInANumber(label string) bool {
	if allDigits(label) {
		return true
	}

	hex, ok := strings.CutPrefix(label, "0x")
	if !ok {
		return false
	}

	for i := range len(hex) {
		c := hex[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}

	return true
}

func allDigits(s string) bool {
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}

	return s != ""
}

// canonicalIPv4 says labels are four decimal numbers from 0 to 255, none with a leading
// zero.
func canonicalIPv4(labels []string) bool {
	if len(labels) != 4 {
		return false
	}

	for _, l := range labels {
		n, err := strconv.Atoi(l)
		if !allDigits(l) || err != nil || n > 255 || strconv.Itoa(n) != l {
			return false
		}
	}

	return true
}
