package integration_test

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// The host's half of TestRealAgentHomeFromTwoGuests that needs no host: how a script is
// typed into a guest's terminal and its end found, which result lines are the probe's, and
// the tc commands that shape a guest's path to the cluster. Here, so they are tested on
// every platform.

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

	var b strings.Builder

	b.WriteString(": > " + file + ".b64\n")

	for len(enc) > 0 {
		n := min(len(enc), 1000)
		b.WriteString("printf %s '" + enc[:n] + "' >> " + file + ".b64\n")
		enc = enc[n:]
	}

	limit := strconv.Itoa(max(limitSeconds, 1)) + "s"

	b.WriteString("base64 -d < " + file + ".b64 > " + file + "; if command -v timeout >/dev/null; then " +
		"timeout -s KILL " + limit + " bash " + file + " </dev/null; else bash " + file + " </dev/null; fi; " +
		"printf '\\n@@" + tag + ":%d@@\\n' $?; rm -f " + file + " " + file + ".b64\n")

	return b.String()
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
	netem := []string{"netem", "delay", strconv.Itoa(rttMillis/2) + "ms", "loss", strconv.FormatFloat(lossPct, 'f', -1, 64) + "%"}
	if cut {
		netem = []string{"netem", "loss", "100%"}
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
