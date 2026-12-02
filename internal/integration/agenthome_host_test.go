package integration_test

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// The host's half of TestRealAgentHomeFromTwoGuests that needs no host: how a script is
// typed into a guest's terminal and its end found, which result lines are the probe's, the
// tc commands that shape a guest's path to the cluster, who the host's stand-ins answer, and
// what is kept of a guest's output. Here, so they are tested on every platform.

// requestName is a control request's file name, NNN.json: the only files the harness takes
// as requests, or removes from its control directory.
var requestName = regexp.MustCompile(`^\d+\.json$`)

// resultName is an answer's file name, NNN.result.json.
var resultName = regexp.MustCompile(`^\d+\.result\.json$`)

// controlTemp is a name of the harness's own in the control directory that a run which ended
// early leaves behind: a temporary writeControlFile makes (os.CreateTemp's pattern
// "."+name+".*.tmp"), or a request serveControl claimed (claimedRequest) and had not removed.
var controlTemp = regexp.MustCompile(`^\.(?:(?:ready|\d+\.result\.json)\.\d+\.tmp|claimed-\d+\.json)$`)

// claimedRequest is the name a request is moved to before it is read, so what is read and
// what is then removed are one file, whatever lands at the request's name meanwhile.
func claimedRequest(name string) string { return ".claimed-" + name }

// onlyGuests answers only a caller that is one of the run's guests: an address admitted (the
// guests' own leases), in the guests' prefix, and not the host's own, which is the address any
// process on the host would connect from.
func onlyGuests(host netip.Addr, guests netip.Prefix, admitted []netip.Addr, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peer, err := netip.ParseAddrPort(r.RemoteAddr)
		addr := peer.Addr().Unmap()

		if err != nil || addr == host.Unmap() || !guests.Contains(addr) || !slices.Contains(admitted, addr) {
			http.Error(w, "not a guest of this run", http.StatusForbidden)

			return
		}

		h.ServeHTTP(w, r)
	})
}

// secretPatterns are what a guest's output may show of a credential, in plain text: a Ceph key
// in mount options, a token or key field of a JSON document, an Authorization header's bearer,
// a JWT, and an Anthropic or OpenAI key.
var secretPatterns = []struct {
	re   *regexp.Regexp
	with string
}{
	{regexp.MustCompile(`\bsecret=[^,\s"]*`), "secret=<redacted>"},
	{regexp.MustCompile(`(?im)^(\s*key\s*=\s*)\S+`), "${1}<redacted>"},
	// A CEPH KEY ALONE: 28 bytes, so 40 characters of base64, AQ and 36 more and ==.
	{regexp.MustCompile(`\bAQ[A-Za-z0-9+/]{36}==`), "<redacted>"},
	{regexp.MustCompile(`(?i)\b(authorization:\s*bearer)\s+\S+`), "${1} <redacted>"},
	{regexp.MustCompile(`\beyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]*`), "<redacted>"},
	{regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{16,}`), "<redacted>"},
}

// credentialName is a field named for a credential, under any spelling a name can have between
// its quotes (session_token, OPENAI_API_KEY, x-api-key, db.password, "Api Key", aws:secret), in
// double or single quotes, escaped any number of times or not, before a `:` or a `=>`.
var credentialName = regexp.MustCompile(`(?i)(?:"[^"\\\n]*?(?:key|token|secret|password|credential)[^"\\\n]*\\*"|` +
	`'[^'\\\n]*?(?:key|token|secret|password|credential)[^'\\\n]*\\*')\s*(?::|=>)\s*`)

// scalarValue is a value that is a JSON number, true, false or null, and ends there: what a
// field named for a credential holds when it counts or flags one (input_tokens, has_key).
var scalarValue = regexp.MustCompile(`^(?:-?(?:0|[1-9]\d*)(?:\.\d+)?(?:[eE][+\-]?\d+)?|true|false|null)(?:[\s,}\]]|$)`)

// redactCredentialFields takes, after the first field named for a credential whose value is
// not a scalar, everything to the end of the text. A value is never matched for its end, which
// every round of review found a way to fool (a quoted bracket, a nesting, an escape, a doubled
// quote, a cut, a prefixed literal, an unquoted value); what follows a credential in the
// guest's output is lost, which is the price, since the probe's own result lines are read
// before anything is redacted. A scalar is passed over, since a count or a flag is no
// credential, and a bare number is no credential this redaction looks for.
func redactCredentialFields(s string) string {
	for at := 0; at < len(s); {
		m := credentialName.FindStringIndex(s[at:])
		if m == nil {
			return s
		}

		value := at + m[1]
		if v := scalarValue.FindStringIndex(s[value:]); v != nil {
			at = value + v[1]

			continue
		}

		return s[:value] + `"<redacted>"`
	}

	return s
}

// credentialField is a field name of a record the harness builds itself under which a
// credential is kept: its own fields are named plainly, so this is narrower than the names the
// text's pattern finds in a guest's output.
var credentialField = regexp.MustCompile(`(?i)^[a-z0-9_.]*(?:key|token|secret|password|credential)[a-z0-9_.]*$`)

// ansiEscape is a terminal's colour or cursor sequence, which jq and others print on a pty
// and which would otherwise sit between a field's name and its value.
var ansiEscape = regexp.MustCompile(`\x1b\[[0-9;?]*[A-Za-z]`)

// asciiEscape is a JSON escape of a printable ASCII character, DEL excluded.
var asciiEscape = regexp.MustCompile(`\\u00(?:[2-6][0-9a-fA-F]|7[0-9a-eA-E])`)

// redactText replaces every credential secretPatterns finds in plain text, its terminal
// sequences removed first.
func redactText(s string) string {
	s = ansiEscape.ReplaceAllString(s, "")

	// A PRINTABLE CHARACTER WRITTEN AS AN ESCAPE is read as itself, so a name spelled
	// "to\u006ben" is the name it decodes to.
	s = asciiEscape.ReplaceAllStringFunc(s, func(e string) string {
		c, err := strconv.ParseUint(e[2:], 16, 8)
		if err != nil {
			return e
		}

		return string(rune(c))
	})

	s = redactCredentialFields(s)

	for _, p := range secretPatterns {
		s = p.re.ReplaceAllString(s, p.with)
	}

	return s
}

// redactSecrets is a JSON document with every string in it redacted as plain text, so a
// credential a guest printed is found however the document escaped it, and the document still
// parses. Bytes that are not a JSON document are redacted as text.
func redactSecrets(b []byte) []byte {
	var doc any
	if err := json.Unmarshal(b, &doc); err != nil {
		return []byte(redactText(string(b)))
	}

	out, err := json.Marshal(redactValue(doc))
	if err != nil {
		return []byte(redactText(string(b)))
	}

	return out
}

// redactValue redacts every string within a decoded JSON value, keys included.
func redactValue(v any) any {
	switch v := v.(type) {
	case string:
		return redactText(v)
	case []any:
		for i := range v {
			v[i] = redactValue(v[i])
		}

		return v
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, x := range v {
			// A FIELD NAMED FOR A CREDENTIAL loses its value whole, since the value alone, apart
			// from its name, may look like nothing a pattern knows.
			if credentialField.MatchString(strings.ReplaceAll(k, "-", "_")) {
				switch x.(type) {
				case float64, bool, nil:
				default:
					out[redactText(k)] = "<redacted>"

					continue
				}
			}

			out[redactText(k)] = redactValue(x)
		}

		return out
	default:
		return v
	}
}

// learnAddrScript prints each IPv4 address on a guest's eth0 as a delimited record, waiting up
// to 30 s for its lease; a guest with two is no answer, not its first.
const learnAddrScript = `for i in $(seq 30); do
a=$(ip -4 -o addr show dev eth0 | awk '{print $4}' | cut -d/ -f1)
[ -n "$a" ] && break
sleep 1
done
for x in $a; do printf '\n@@addr:%s@@\n' "$x"; done
`

var addrRecord = regexp.MustCompile(`@@addr:([0-9.]+)@@`)

// parseAddrRecord is the one address learnAddrScript printed; none, or more than one record,
// is no answer.
func parseAddrRecord(output string) (netip.Addr, bool) {
	m := addrRecord.FindAllStringSubmatch(output, -1)
	if len(m) != 1 {
		return netip.Addr{}, false
	}

	addr, err := netip.ParseAddr(m[0][1])
	if err != nil || !addr.Is4() {
		return netip.Addr{}, false
	}

	return addr, true
}

// onlyNew is the one name in after that is not in before.
func onlyNew(before, after []string) (string, error) {
	var added []string

	for _, n := range after {
		if !slices.Contains(before, n) {
			added = append(added, n)
		}
	}

	if len(added) != 1 {
		return "", fmt.Errorf("the bridge gained %d members, not one: %v", len(added), added)
	}

	return added[0], nil
}

// scriptCommand is the line typed to run script: it is written through base64 in chunks a
// terminal line holds, run by bash with nothing on its standard input and killed outright
// past limitSeconds, and followed by the marker.
//
// STDIN IS /dev/null AND THE KILL IS SIGKILL, because a program that finds the terminal
// on its standard input may wait on it for ever and ignore SIGTERM (`claude auth status`
// did both, 2026-12-02), and the shell runs every later script only after this one.
func scriptCommand(script, tag string, limitSeconds int) string {
	enc := base64.StdEncoding.EncodeToString([]byte(script))
	file := "/tmp/agenthome-" + tag + ".sh"
	size := strconv.Itoa(len(enc))

	var b strings.Builder

	b.WriteString(": > " + file + ".b64\n")

	for enc != "" {
		n := min(len(enc), 1000)
		b.WriteString("printf %s '" + enc[:n] + "' >> " + file + ".b64\n")
		enc = enc[n:]
	}

	limit := strconv.Itoa(max(limitSeconds, 1)) + "s"

	// ONE CHAIN, so a script is run only whole and bounded:
	//   - an upload that lost a chunk still decodes, so its length is checked first (a lost
	//     line is 1000 characters short), and a short one ends 65, sysexits' EX_DATAERR;
	//   - one that did not decode is not run as an empty one;
	//   - one that cannot be bounded is not run at all (125, timeout(1)'s own "could not run").
	b.WriteString("if ! command -v timeout >/dev/null; then (exit 125); " +
		"elif [ \"$(wc -c < " + file + ".b64 | tr -d ' ')\" != " + size + " ]; then (exit 65); " +
		"else base64 -d < " + file + ".b64 > " + file +
		" && timeout -s KILL " + limit + " bash " + file + " </dev/null; fi; " +
		"printf '\\n@@" + tag + ":%d@@\\n' $?; rm -f " + file + " " + file + ".b64\n")

	return b.String()
}

// frameChunks splits what is typed into a terminal into pieces each within a relay frame,
// at line ends, since a frame past relay.MaxFrame is refused.
func frameChunks(typed string, limit int) []string {
	var chunks []string

	for len(typed) > limit {
		cut := strings.LastIndexByte(typed[:limit], '\n') + 1
		if cut == 0 {
			cut = limit
		}

		chunks = append(chunks, typed[:cut])
		typed = typed[cut:]
	}

	return append(chunks, typed)
}

// parseMarker finds a script's end in a terminal's output: what came before it, and the
// status it carries.
func parseMarker(text, tag string) (string, int, bool) {
	re := regexp.MustCompile(`\n@@` + regexp.QuoteMeta(tag) + `:(-?\d+)@@`)

	m := re.FindStringSubmatchIndex(strings.ReplaceAll(text, "\r\n", "\n"))
	if m == nil {
		return "", 0, false
	}

	clean := strings.ReplaceAll(text, "\r\n", "\n")

	status, err := strconv.Atoi(clean[m[2]:m[3]])
	if err != nil {
		return "", 0, false
	}

	return clean[:m[0]], status, true
}

// probeLines picks the probe's result lines out of a script's output.
func probeLines(output string) []probeLine {
	var lines []probeLine

	for _, l := range strings.Split(output, "\n") {
		l = strings.TrimSpace(l)
		if !strings.HasPrefix(l, `{"agenthome":`) {
			continue
		}

		var env probeEnvelope
		if json.Unmarshal([]byte(l), &env) == nil {
			lines = append(lines, env.AgentHome)
		}
	}

	return lines
}

// shapeCommands are the tc commands that give the path between a guest and the cluster a
// round-trip time and a loss rate: half the delay and the whole loss each way, on the tap's
// egress (toward the guest) and on an ifb its ingress is redirected to (from the guest),
// and only for packets to or from the cluster, so the agents' own traffic to their APIs
// keeps the host's path. cut drops everything to and from the cluster instead.
func shapeCommands(tap, ifb, cluster string, rttMillis int, lossPct float64, cut bool) [][]string {
	// A QUEUE AS LONG AS THE DELAY NEEDS: netem's default of 1000 packets caps throughput at a
	// long delay, which would be measured as the filesystem's.
	netem := []string{"netem", "limit", "100000", "delay", strconv.Itoa(rttMillis/2) + "ms", "loss",
		strconv.FormatFloat(lossPct, 'f', -1, 64) + "%"}
	if cut {
		netem = []string{"netem", "limit", "100000", "loss", "100%"}
	}

	leg := func(dev, match string) [][]string {
		return [][]string{
			{"tc", "qdisc", "replace", "dev", dev, "root", "handle", "1:", "prio", "bands", "3",
				"priomap", "1", "1", "1", "1", "1", "1", "1", "1", "1", "1", "1", "1", "1", "1", "1", "1"},
			append([]string{"tc", "qdisc", "replace", "dev", dev, "parent", "1:3", "handle", "30:"}, netem...),
			{"tc", "filter", "replace", "dev", dev, "parent", "1:0", "protocol", "ip", "prio", "1", "handle", "800::1",
				"u32", "match", "ip", match, cluster, "flowid", "1:3"},
		}
	}

	cmds := [][]string{
		{"ip", "link", "add", ifb, "type", "ifb"},
		{"ip", "link", "set", ifb, "up"},
		{"tc", "qdisc", "replace", "dev", tap, "handle", "ffff:", "ingress"},
		{"tc", "filter", "replace", "dev", tap, "parent", "ffff:", "protocol", "ip", "prio", "1", "u32", "match", "u32",
			"0", "0", "action", "mirred", "egress", "redirect", "dev", ifb},
	}
	cmds = append(cmds, leg(tap, "src")...)

	return append(cmds, leg(ifb, "dst")...)
}
