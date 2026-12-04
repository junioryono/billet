package scripts_test

import (
	"os"
	"strings"
	"testing"
)

// agentSuperviseUnitHead is where the build writes the coding agent's supervisor's unit.
const agentSuperviseUnitHead = `"$rootfs/etc/systemd/system/billet-guest-agent-supervise.service" <<'UNIT'`

// THE CODING AGENT'S SUPERVISOR (#1391) SHIPS AS A UNIT OF ITS OWN, root's, restarted
// whenever it ends and enabled nowhere, which only a workspace's agent starts, once, after the
// state service and before the coding agent's own start; the image's gate passes it as the
// build writes it; and nothing of it is in the coding agent's unit, whose cgroup three readers
// take to mean the agent is there.
func TestTheAgentsSupervisorShipsAsAUnitOfItsOwn(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile("build-guest-image.sh")
	if err != nil {
		t.Fatal(err)
	}

	script := string(raw)

	_, rest, found := strings.Cut(script, agentSuperviseUnitHead)
	if !found {
		t.Fatal("the image ships no billet-guest-agent-supervise.service")
	}

	unit, _, _ := strings.Cut(rest, "\nUNIT\n")

	for _, want := range []string{"Restart=always", "StartLimitIntervalSec=0",
		"ExecStart=/usr/libexec/billet/billet guest agent supervise"} {
		if !strings.Contains(unit, "\n"+want+"\n") {
			t.Errorf("the supervisor's unit lacks %s:\n%s", want, unit)
		}
	}

	for _, refused := range []string{"User=", "Group=", "[Install]", "DynamicUser", "Slice="} {
		if strings.Contains(unit, refused) {
			t.Errorf("the supervisor's unit says %s:\n%s", refused, unit)
		}
	}

	_, agentRest, _ := strings.Cut(script, `"$rootfs/etc/systemd/system/billet-guest-coding-agent.service" <<'UNIT'`)
	agentUnit, _, _ := strings.Cut(agentRest, "\nUNIT\n")

	if strings.Contains(agentUnit, "supervise") || !strings.Contains(agentUnit, "\nType=oneshot\n") ||
		!strings.Contains(agentUnit, "\nRemainAfterExit=yes\n") {
		t.Errorf("the coding agent's unit is no longer the oneshot that holds the agent alone:\n%s", agentUnit)
	}

	if strings.Contains(script, "enable billet-guest-agent-supervise") {
		t.Error("the image enables the supervisor, which only a workspace's agent starts")
	}

	if n := strings.Count(script, "systemctl start --no-block billet-guest-agent-supervise.service"); n != 1 {
		t.Errorf("the build starts the supervisor %d times, want once", n)
	}

	workspace := agentBlock(t, "BILLET_AGENT_WORKSPACE")
	state := strings.Index(workspace, "systemctl start --no-block billet-guest-agent-state.service")
	supervisor := strings.Index(workspace, "systemctl start --no-block billet-guest-agent-supervise.service")
	agent := strings.LastIndex(workspace, "start_agent")

	if state < 0 || supervisor < state || agent < supervisor {
		t.Errorf("the workspace's branch starts the state service at %d, the supervisor at %d and the agent at "+
			"%d; want them in that order", state, supervisor, agent)
	}

	if got := runUnitGate(t, "BILLET_GUEST_AGENT_SUPERVISE_GATE", "billet-guest-agent-supervise.service",
		"\n"+unit+"\n", nil, map[string]string{"billet-guest-coding-agent.service": "\n" + agentUnit + "\n"}); got != "PASS" {
		t.Errorf("the image gate answers %q for the unit the build writes, want PASS", got)
	}
}

// THE IMAGE GATE REFUSES EVERY SUPERVISOR UNIT THAT IS NOT THE ONE THE BUILD WRITES, every
// enabling link, and a search for one that failed: executed, not read.
func TestTheImageGateRefusesASupervisorItCannotVouchFor(t *testing.T) {
	t.Parallel()

	good := "[Unit]\nDescription=x\nStartLimitIntervalSec=0\n\n[Service]\nType=exec\n" +
		"ExecStart=/usr/libexec/billet/billet guest agent supervise\nRestart=always\nRestartSec=1\n"

	codingAgent := "[Service]\nType=oneshot\nRemainAfterExit=yes\n" +
		"ExecStart=/usr/libexec/billet/billet guest agent start --request /run/billet/agent-start.json\n" +
		"ExecReload=/usr/libexec/billet/billet guest agent start --request /run/billet/agent-start.json " +
		"--restart /run/billet/agent-restart\n"

	gate := func(unit string, links []string, agent string) string {
		return runUnitGate(t, "BILLET_GUEST_AGENT_SUPERVISE_GATE", "billet-guest-agent-supervise.service", unit,
			links, map[string]string{"billet-guest-coding-agent.service": agent})
	}

	// A CODING AGENT'S UNIT WHOSE RELOAD IS NO RESTART its supervisor could ask, or whose reload a
	// later empty line clears.
	for name, agent := range map[string]string{
		"no restart": strings.Replace(codingAgent, " --restart /run/billet/agent-restart", "", 1),
		"cleared":    codingAgent + "ExecReload=\n",
	} {
		if got := gate(good, nil, agent); got != "FAIL" {
			t.Errorf("the image gate answers %q for a coding agent's unit whose reload is %s, want FAIL", got, name)
		}
	}

	for name, tc := range map[string]struct {
		unit  string
		links []string
	}{
		"no unit":               {unit: ""},
		"another command":       {unit: strings.Replace(good, "agent supervise", "agent serve", 1)},
		"not always started":    {unit: strings.Replace(good, "Restart=always", "Restart=no", 1)},
		"always, then not":      {unit: good + "Restart=no\n"},
		"always, then indented": {unit: good + "  Restart=no\n"},
		"an account of its own": {unit: good + "User=runner\n"},
		"a group of its own":    {unit: good + "Group=runner\n"},
		"a dynamic account":     {unit: good + "DynamicUser=yes\n"},
		"an indented account":   {unit: good + "  User=runner\n"},
		"a cleared command":     {unit: good + "ExecStart=\n"},
		"installed":             {unit: good + "\n[Install]\nWantedBy=multi-user.target\n"},
		"wanted by a target":    {unit: good, links: []string{"multi-user.target.wants"}},
		"required by a target":  {unit: good, links: []string{"workspace.target.requires"}},
		"a search that failed":  {unit: good, links: []string{"no-lib"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			if got := gate(tc.unit, tc.links, codingAgent); got != "FAIL" {
				t.Errorf("the image gate answers %q, want FAIL", got)
			}
		})
	}

	if got := gate(good, nil, codingAgent); got != "PASS" {
		t.Errorf("the image gate answers %q for a good unit, want PASS", got)
	}
}
