package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/webauth"
	"github.com/junioryono/billet/internal/workspace"
)

// startingWorkspaces is the backend with an owner's start of an agent, which records whom it
// proved and was asked about, and answers what a test sets; duringProof, when set, runs as the
// owner is proved, as GitHub answering slowly lets the ledger move.
type startingWorkspaces struct {
	*fakeWorkspaces

	mu          sync.Mutex
	proved      []string
	asked       []string
	answer      string
	err         error
	proofErr    error
	duringProof func(s *startingWorkspaces)
}

func (s *startingWorkspaces) ProveAgentStart(_ context.Context, ws workspace.Workspace, shared bool) error {
	s.mu.Lock()
	s.proved = append(s.proved, ws.ID+map[bool]string{true: " shared", false: ""}[shared])
	during := s.duringProof
	s.mu.Unlock()

	// WHAT CHANGES WHILE GITHUB IS ASKED, ITS ANSWER AMONG IT, before the proof answers.
	if during != nil {
		during(s)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	return s.proofErr
}

func (s *startingWorkspaces) StartAgent(_ context.Context, ws workspace.Workspace, restart bool) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.asked = append(s.asked, ws.ID+map[bool]string{true: " shared", false: ""}[len(s.proved) > 0 &&
		strings.HasSuffix(s.proved[len(s.proved)-1], " shared")]+map[bool]string{true: " restart", false: ""}[restart])

	return s.answer, s.err
}

func (s *startingWorkspaces) askedOf() []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return append([]string(nil), s.asked...)
}

const startRequest = "5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e"

// AN OWNER'S START OF ITS WORKSPACE'S AGENT IS AUTHORISED AS A TERMINAL IS (#1462): the owner's own
// running workspace, and one shared with a collaborator, GitHub asked again now; a viewer is told
// it is not theirs, a stranger and another's workspace answer as none, one that does not run is
// refused; and the backend is asked only for those it may start, said shared for a collaborator.
// An accepted start is 202 and names the identity its guest gave it.
func TestAnOwnersStartIsAuthorisedAsATerminalIs(t *testing.T) {
	t.Parallel()

	collaborator := sharedBackend(workspace.RoleCollaborator)
	viewer := sharedBackend(workspace.RoleViewer)
	suspended := backend()
	row := suspended.rows[wsID(1)]
	row.State = workspace.StateSuspended
	suspended.rows[wsID(1)] = row

	for name, tc := range map[string]struct {
		backend *fakeWorkspaces
		as      string
		id      string
		body    string
		want    int
		asked   string
	}{
		"the owner":                {backend: backend(), as: "octocat", id: wsID(1), want: http.StatusAccepted, asked: wsID(1)},
		"the owner, a restart":     {backend: backend(), as: "octocat", id: wsID(1), body: `{"restart":true}`, want: http.StatusAccepted, asked: wsID(1) + " restart"},
		"the owner, an empty body": {backend: backend(), as: "octocat", id: wsID(1), body: "{}", want: http.StatusAccepted, asked: wsID(1)},
		"a collaborator":           {backend: collaborator, as: "hubot", id: wsID(1), want: http.StatusAccepted, asked: wsID(1) + " shared"},
		"a viewer":                 {backend: viewer, as: "hubot", id: wsID(1), want: http.StatusForbidden},
		"a stranger":               {backend: collaborator, as: "monalisa", id: wsID(1), want: http.StatusNotFound},
		"another's workspace":      {backend: backend(), as: "octocat", id: wsID(2), want: http.StatusNotFound},
		"one from before ids":      {backend: backend(), as: "octocat", id: wsID(3), want: http.StatusNotFound},
		"one that does not run":    {backend: suspended, as: "octocat", id: wsID(1), want: http.StatusConflict},
		"a body naming another":    {backend: backend(), as: "octocat", id: wsID(1), body: `{"restart":true,"new":true}`, want: http.StatusBadRequest},
		"a body of the wrong type": {backend: backend(), as: "octocat", id: wsID(1), body: `{"restart":"yes"}`, want: http.StatusBadRequest},
		"a body naming it twice":   {backend: backend(), as: "octocat", id: wsID(1), body: `{"restart":false,"restart":true}`, want: http.StatusBadRequest},
		"a body of two values":     {backend: backend(), as: "octocat", id: wsID(1), body: `{} {}`, want: http.StatusBadRequest},
		"a body of null":           {backend: backend(), as: "octocat", id: wsID(1), body: `null`, want: http.StatusBadRequest},
		"a body of white space":    {backend: backend(), as: "octocat", id: wsID(1), body: " \n", want: http.StatusBadRequest},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ws := &startingWorkspaces{fakeWorkspaces: tc.backend, answer: startRequest}
			a := workspacesAPI(t, ws)

			grant := map[string]func(*testing.T) *webauth.Grant{"octocat": theOwner, "hubot": hubot,
				"monalisa": monalisa}[tc.as](t)

			code, body := send(t, a, grant, http.MethodPost, "/api/v1/workspaces/{id}/agent/start",
				"/api/v1/workspaces/"+tc.id+"/agent/start", tc.body)
			if code != tc.want {
				t.Fatalf("answered %d, want %d: %s", code, tc.want, body)
			}

			asked := ws.askedOf()

			if tc.asked == "" {
				ws.mu.Lock()
				proved := append([]string(nil), ws.proved...)
				ws.mu.Unlock()

				// REFUSED BEFORE ANY OWNER IS PROVED: nobody who may not start it costs a question of
				// GitHub.
				if len(asked) != 0 || len(proved) != 0 {
					t.Fatalf("a refused start proved %v and asked %v", proved, asked)
				}

				return
			}

			if len(asked) != 1 || asked[0] != tc.asked {
				t.Fatalf("the backend was asked %v, want %q", asked, tc.asked)
			}

			var got api.StartAgentResponse
			if err := json.Unmarshal(body, &got); err != nil || got.Workspace != tc.id || got.Request != startRequest ||
				got.Restart != strings.Contains(tc.asked, "restart") {
				t.Fatalf("answered %+v (%v)", got, err)
			}
		})
	}
}

// WHAT THE BACKEND REFUSES IS ANSWERED IN ITS WORDS, anything else as could-not-tell, and a
// backend that starts no agent says so.
func TestAnOwnersStartIsAnsweredAsItsBackendSays(t *testing.T) {
	t.Parallel()

	conflict := &api.Refusal{Status: http.StatusConflict, Code: api.CodeConflict, Message: "already under way"}

	for name, tc := range map[string]struct {
		ws   api.Workspaces
		want int
		says string
	}{
		"refused":           {ws: &startingWorkspaces{fakeWorkspaces: backend(), err: conflict}, want: http.StatusConflict, says: "already under way"},
		"its owner refused": {ws: &startingWorkspaces{fakeWorkspaces: backend(), proofErr: &api.Refusal{Status: http.StatusForbidden, Code: api.CodeForbidden, Message: "GitHub no longer lets"}}, want: http.StatusForbidden, says: "GitHub no longer lets"},
		"could not tell":    {ws: &startingWorkspaces{fakeWorkspaces: backend(), err: context.DeadlineExceeded}, want: http.StatusServiceUnavailable},
		"no agent's starts": {ws: backend(), want: http.StatusNotImplemented, says: "starts no workspace's agent"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			code, body := send(t, workspacesAPI(t, tc.ws), theOwner(t), http.MethodPost,
				"/api/v1/workspaces/{id}/agent/start", "/api/v1/workspaces/"+wsID(1)+"/agent/start", "")
			if code != tc.want || !strings.Contains(string(body), tc.says) {
				t.Fatalf("answered %d %s, want %d saying %q", code, body, tc.want, tc.says)
			}
		})
	}
}

// theOwner is GitHub user 1001's session, the owner of wsID(1).
func theOwner(t *testing.T) *webauth.Grant {
	t.Helper()

	return person(t, "")
}

// A GRANT THAT ENDS WHILE THE OWNER IS PROVED IS TOLD NOTHING OF GITHUB'S ANSWER, its share
// unchanged: the grant is read again before the proof's answer is.
func TestAGrantEndedWhileTheOwnerIsProvedIsToldNothing(t *testing.T) {
	t.Parallel()

	g := hubot(t)
	ws := &startingWorkspaces{fakeWorkspaces: sharedBackend(workspace.RoleCollaborator), answer: startRequest,
		duringProof: func(s *startingWorkspaces) {
			g.End()

			s.mu.Lock()
			defer s.mu.Unlock()

			s.proofErr = &api.Refusal{Status: http.StatusForbidden, Code: api.CodeForbidden,
				Message: "GitHub no longer lets"}
		}}

	code, body := send(t, workspacesAPI(t, ws), g, http.MethodPost, "/api/v1/workspaces/{id}/agent/start",
		"/api/v1/workspaces/"+wsID(1)+"/agent/start", "")
	if code != http.StatusUnauthorized || !strings.Contains(string(body), "sign-in ended") {
		t.Fatalf("a start whose grant ended while its owner was proved answered %d: %s; want its sign-in ended",
			code, body)
	}

	ws.mu.Lock()
	defer ws.mu.Unlock()

	if len(ws.asked) != 0 {
		t.Fatalf("the guest was asked %v", ws.asked)
	}
}

// WHAT LET A PERSON IN IS READ AGAIN ONCE THE OWNER IS PROVED, and the guest is asked nothing where
// it changed meanwhile: a collaborator's share revoked, or the workspace moved to another compute,
// while GitHub was asked about the owner starts nothing.
func TestAShareRevokedWhileTheOwnerIsProvedStartsNothing(t *testing.T) {
	t.Parallel()

	revoke := func(s *startingWorkspaces) {
		s.fakeWorkspaces.mu.Lock()
		defer s.fakeWorkspaces.mu.Unlock()

		s.sharing.shares[wsID(1)] = nil
	}

	move := func(s *startingWorkspaces) {
		s.fakeWorkspaces.mu.Lock()
		defer s.fakeWorkspaces.mu.Unlock()

		row := s.rows[wsID(1)]
		row.CurrentCompute = "c2"
		s.rows[wsID(1)] = row
	}

	ownerRefused := func(s *startingWorkspaces) {
		s.mu.Lock()
		defer s.mu.Unlock()

		s.proofErr = &api.Refusal{Status: http.StatusForbidden, Code: api.CodeForbidden,
			Message: "GitHub no longer lets"}
	}

	for name, c := range map[string]struct {
		change func(s *startingWorkspaces)
		want   int
		says   string
	}{
		// A SHARE REVOKED IS NO SUCH WORKSPACE, as for anyone it is not shared with.
		"the share revoked": {change: revoke, want: http.StatusNotFound, says: "no such workspace"},
		// GITHUB'S WORD OF THE OWNER IS NOT TOLD A PERSON WHOSE SHARE WAS REVOKED MEANWHILE.
		"the share revoked, the owner refused": {change: func(s *startingWorkspaces) {
			revoke(s)
			ownerRefused(s)
		}, want: http.StatusNotFound, says: "no such workspace"},
		"the workspace moved": {change: move, want: http.StatusConflict,
			says: "changed while its agent's start was asked"},
		"the workspace moved, the owner refused": {change: func(s *startingWorkspaces) {
			move(s)
			ownerRefused(s)
		}, want: http.StatusConflict, says: "changed while its agent's start was asked"},
	} {
		change := c.change

		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ws := &startingWorkspaces{fakeWorkspaces: sharedBackend(workspace.RoleCollaborator), answer: startRequest,
				duringProof: change}

			code, body := send(t, workspacesAPI(t, ws), hubot(t), http.MethodPost, "/api/v1/workspaces/{id}/agent/start",
				"/api/v1/workspaces/"+wsID(1)+"/agent/start", "")
			if code != c.want || !strings.Contains(string(body), c.says) {
				t.Fatalf("a start whose access changed while its owner was proved answered %d: %s; want %d saying %q",
					code, body, c.want, c.says)
			}

			ws.mu.Lock()
			defer ws.mu.Unlock()

			if len(ws.proved) != 1 || len(ws.asked) != 0 {
				t.Fatalf("proved %v and asked %v, want the owner proved and the guest asked nothing", ws.proved,
					ws.asked)
			}
		})
	}
}
