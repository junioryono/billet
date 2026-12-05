package ws

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/api/apiwire"
)

// `billet ws agent start` ASKS ITS WORKSPACE'S START, A RESTART ONLY WHEN TOLD, AND SAYS WHAT BECAME
// OF IT (#1462): a start that stayed up succeeds; one that ended, started nothing or is still under
// way at its bound fails, saying so; and an answer naming another workspace, or no start, is not
// this one's.
func TestAgentStartSaysWhatBecameOfTheStart(t *testing.T) {
	t.Parallel()

	id := strings.Repeat("1", 32)
	request := strings.Repeat("5e", 16)

	for name, tc := range map[string]struct {
		args     []string
		answer   apiwire.StartAgentResponse
		raw      string
		refused  int
		byAccess bool
		agent    *apiwire.AgentState
		restart  bool
		ok       bool
		says     string
	}{
		// AN ANSWER THAT SAYS NOTHING OF A RESTART IS NOT TAKEN FOR A PLAIN START'S.
		"no restart said": {args: []string{"agent", "start", id}, raw: `{"workspace":"` + id + `","request":"` +
			request + `"}`, says: "whether it was asked is not known"},
		"a null restart": {args: []string{"agent", "start", id}, raw: `{"workspace":"` + id +
			`","restart":null,"request":"` + request + `"}`, says: "whether it was asked is not known"},
		// A FOLLOW REFUSED AS NO LONGER THE PERSON'S ENDS AT ONCE, SAYING SO, never at its bound.
		"its workspace no longer theirs": {args: []string{"agent", "start", id},
			answer: apiwire.StartAgentResponse{Workspace: id, Request: request}, refused: 404,
			says: "can no longer be followed: no such workspace"},
		"a proxy refusing its follow": {args: []string{"agent", "start", id},
			answer: apiwire.StartAgentResponse{Workspace: id, Request: request}, byAccess: true,
			says: "can no longer be followed: this control plane is behind Cloudflare Access"},
		"started": {args: []string{"agent", "start", id}, answer: apiwire.StartAgentResponse{Workspace: id,
			Request: request}, agent: &apiwire.AgentState{Read: apiwire.AgentRead, Session: "up", State: "none",
			StartRequest: request, StartOutcome: apiwire.AgentStartStarted}, ok: true, says: "stayed up"},
		"a restart": {args: []string{"agent", "start", id, "--restart"}, answer: apiwire.StartAgentResponse{
			Workspace: id, Restart: true, Request: request}, agent: &apiwire.AgentState{Read: apiwire.AgentRead,
			Session: "up", State: "none", StartRequest: request, StartOutcome: apiwire.AgentStartStarted},
			restart: true, ok: true, says: "accepted the restart"},
		"ended": {args: []string{"agent", "start", id}, answer: apiwire.StartAgentResponse{Workspace: id,
			Request: request}, agent: &apiwire.AgentState{Read: apiwire.AgentRead, Session: "exited", State: "none",
			Exit: "crashed", StartRequest: request, StartOutcome: apiwire.AgentStartEnded}, says: "ended as it started"},
		"still under way": {args: []string{"agent", "start", id, "--timeout", "1s"},
			answer: apiwire.StartAgentResponse{Workspace: id, Request: request}, agent: &apiwire.AgentState{
				Read: apiwire.AgentRead, Session: "up", State: "none", StartRequest: request,
				StartOutcome: apiwire.AgentStartStarting}, says: "was not said in time"},
		"could not tell": {args: []string{"agent", "start", id}, answer: apiwire.StartAgentResponse{Workspace: id,
			Request: request}, agent: &apiwire.AgentState{Read: apiwire.AgentRead, Session: "up", State: "none",
			StartRequest: request, StartOutcome: apiwire.AgentStartUnknown}, says: "agent started could not be told"},
		"another ask's answer": {args: []string{"agent", "start", id, "--restart"}, answer: apiwire.StartAgentResponse{
			Workspace: id, Request: request}, restart: true, says: "whether it was asked is not known"},
		"another workspace's": {args: []string{"agent", "start", id}, answer: apiwire.StartAgentResponse{
			Workspace: strings.Repeat("2", 32), Request: request}, says: "whether it was asked is not known"},
		"no start's identity": {args: []string{"agent", "start", id}, answer: apiwire.StartAgentResponse{
			Workspace: id}, says: "whether it was asked is not known"},
		"no verb": {args: []string{"agent", id}, says: "usage: billet ws agent start"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			e := newFakeEdge(t)
			e.startAnswer, e.readAgent, e.startRaw, e.readRefused = tc.answer, tc.agent, tc.raw, tc.refused
			e.readByAccess = tc.byAccess

			out := &syncBuffer{}
			env := testEnv(t, out, nil)

			if err := saveCredentials(configDir(t, env), &credentials{Server: e.srv.URL, LoginID: "one",
				AccessToken: "bat_first", AccessExpiresAt: time.Now().Add(time.Hour), RefreshToken: "brt_first"}); err != nil {
				t.Fatal(err)
			}

			err := Run(t.Context(), env, tc.args)

			said := out.String()
			if err != nil {
				said += err.Error()
			}

			if (err == nil) != tc.ok || !strings.Contains(said, tc.says) {
				t.Fatalf("answered %v, said %q; want ok %t, saying %q", err, out.String(), tc.ok, tc.says)
			}

			e.mu.Lock()
			sent, sentFor := e.started, e.startedFor
			e.mu.Unlock()

			if sent.Restart != tc.restart {
				t.Errorf("the edge was sent %+v, want restart %t", sent, tc.restart)
			}

			if tc.answer.Request != "" && sentFor != id {
				t.Errorf("the start was asked of workspace %q, want %q", sentFor, id)
			}
		})
	}
}

// --json SAYS THE START, WHAT BECAME OF IT AND THE AGENT, as one document.
func TestAgentStartSaysItInJSON(t *testing.T) {
	t.Parallel()

	id := strings.Repeat("1", 32)
	request := strings.Repeat("5e", 16)

	e := newFakeEdge(t)
	e.startAnswer = apiwire.StartAgentResponse{Workspace: id, Request: request}
	e.readAgent = &apiwire.AgentState{Read: apiwire.AgentRead, Session: "up", State: "none", StartRequest: request,
		StartOutcome: apiwire.AgentStartStarted}

	out := &syncBuffer{}
	env := testEnv(t, out, nil)

	if err := saveCredentials(configDir(t, env), &credentials{Server: e.srv.URL, LoginID: "one",
		AccessToken: "bat_first", AccessExpiresAt: time.Now().Add(time.Hour), RefreshToken: "brt_first"}); err != nil {
		t.Fatal(err)
	}

	if err := Run(t.Context(), env, []string{"agent", "start", id, "--json"}); err != nil {
		t.Fatalf("the start: %v", err)
	}

	var got struct {
		Workspace, Request, Outcome string
		Agent                       *apiwire.AgentState
	}
	if err := json.Unmarshal([]byte(out.String()), &got); err != nil || got.Workspace != id || got.Request != request ||
		got.Outcome != apiwire.AgentStartStarted || got.Agent == nil || got.Agent.Session != "up" {
		t.Fatalf("said %q (%v)", out.String(), err)
	}
}
