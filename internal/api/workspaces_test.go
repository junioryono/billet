package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/openapi"
	"github.com/junioryono/billet/internal/webauth"
	"github.com/junioryono/billet/internal/workspace"
)

// fakeWorkspaces is the backend as the API reads it, counting what was asked.
type fakeWorkspaces struct {
	mu       sync.Mutex
	rows     map[string]workspace.Workspace
	readErr  error
	actErr   error
	created  []string
	requests []string
	resumes  int
	ownerIDs []int64
	// guards are whether each removal recorded was guarded.
	guards []bool
	// checkout is what every checkout holds, checkoutErr a read that fails, and
	// checkouts how many were read.
	checkout    api.Checkout
	checkoutErr error
	checkouts   int
	// branches are the checkout branches recorded, by workspace, in order.
	branches []string
	// events are the removals and branches recorded, in one order; hang makes every
	// checkout read wait for its context to end.
	events []string
	hang   bool
	// recordDeadlines is whether each branch record was given a deadline of its own that
	// had not passed.
	recordDeadlines []bool
	// sharing is the workspaces' shares and GitHub's word on their grantees (#1322); nil
	// shares nothing.
	sharing *sharing
}

func (f *fakeWorkspaces) SetCheckoutBranch(ctx context.Context, id, branch string) error {
	// A STORE THAT HEEDS ITS CONTEXT, as the ledger does: a record asked on an ended one is
	// no record.
	if err := ctx.Err(); err != nil {
		return err
	}

	deadline, bounded := ctx.Deadline()

	f.mu.Lock()
	defer f.mu.Unlock()
	f.recordDeadlines = append(f.recordDeadlines, bounded && time.Until(deadline) > time.Second)
	f.branches = append(f.branches, id+" "+branch)
	f.events = append(f.events, "branch "+id)

	return nil
}

func (f *fakeWorkspaces) Checkout(ctx context.Context, ws workspace.Workspace) (api.Checkout, error) {
	f.mu.Lock()
	f.checkouts++
	f.events = append(f.events, "checkout "+ws.ID)
	hang := f.hang
	f.mu.Unlock()

	if hang {
		<-ctx.Done()

		return api.Checkout{}, ctx.Err()
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	return f.checkout, f.checkoutErr
}

func (f *fakeWorkspaces) OfOwner(_ context.Context, id int64, _ bool, _ int) ([]workspace.Workspace, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.readErr != nil {
		return nil, f.readErr
	}
	f.ownerIDs = append(f.ownerIDs, id)
	var out []workspace.Workspace
	// EVERY ROW, whoever's: the API must keep the person's own whatever a backend
	// answers.
	for id := range f.rows {
		out = append(out, f.rows[id])
	}

	return out, nil
}

func (f *fakeWorkspaces) Get(_ context.Context, id string) (workspace.Workspace, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.readErr != nil {
		return workspace.Workspace{}, f.readErr
	}
	ws, ok := f.rows[id]
	if !ok {
		return workspace.Workspace{}, api.ErrNoWorkspace
	}

	return ws, nil
}

func (f *fakeWorkspaces) Create(_ context.Context, o api.WorkspaceOwner, repo, name, golden, ref, resume string,
	acceptUnsettled bool,
) (workspace.Workspace, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.actErr != nil {
		return workspace.Workspace{}, f.actErr
	}
	created := o.Login + " " + repo + " " + name + " " + golden
	if ref != "" {
		created += " ref=" + ref
	}
	if resume != "" {
		created += " resume=" + resume
	}
	if acceptUnsettled {
		created += " accept-unsettled"
	}
	f.created = append(f.created, created)
	ws := workspace.Workspace{ID: wsID(9), OwnerID: o.ID, Owner: o.Login, Repository: repo, Name: name, Ref: ref,
		Clone: workspace.ClonePending,
		State: workspace.StateCreating, Volume: "workspace-secret-volume", CurrentCompute: "c0ffee"}
	f.rows[ws.ID] = ws

	return ws, nil
}

func (f *fakeWorkspaces) Fork(_ context.Context, o api.WorkspaceOwner, source, name, _ string) (workspace.Workspace, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.created = append(f.created, "fork "+source+" "+name)

	return workspace.Workspace{ID: wsID(8), OwnerID: o.ID, Name: name, State: workspace.StateCreating}, nil
}

func (f *fakeWorkspaces) Resume(_ context.Context, id, by string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resumes++
	f.requests = append(f.requests, "resume "+id+" "+by)

	return f.actErr
}

func (f *fakeWorkspaces) Request(_ context.Context, id string, req workspace.Request, by string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, string(req)+" "+id+" "+by)
	if f.actErr != nil {
		return f.actErr
	}
	ws := f.rows[id]
	// AS THE LEDGER DOES: a workspace that is over takes no request.
	if ws.State.Terminal() {
		return &api.Refusal{Status: http.StatusConflict, Code: api.CodeConflict, Message: "the workspace is over"}
	}
	ws.Request = req
	f.rows[id] = ws

	return nil
}

// Remove records a removal as a destroy request, and whether it was guarded.
func (f *fakeWorkspaces) Remove(ctx context.Context, id, by string, guarded bool) error {
	f.mu.Lock()
	f.guards = append(f.guards, guarded)
	f.events = append(f.events, "remove "+id)
	f.mu.Unlock()

	if err := f.Request(ctx, id, workspace.RequestDestroy, by); err != nil {
		return err
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	ws := f.rows[id]
	ws.RequestGuarded = guarded
	f.rows[id] = ws

	return nil
}

func wsID(n int) string { return strings.Repeat("0", 31) + string(rune('0'+n)) }

// person is octocat's grant (GitHub user 1001), a session's unless tokenID is set.
func person(t *testing.T, tokenID string, scopes ...string) *webauth.Grant {
	t.Helper()

	p := webauth.Principal{Kind: webauth.KindGitHub, Issuer: "github", Subject: "octocat", SubjectID: "1001",
		SessionID: lease(999)}
	var g *webauth.Grant
	if tokenID != "" {
		p.SessionID, p.TokenID = "", tokenID
		g = webauth.NewTokenGrant(t.Context(), p, "https://billet.example.com/api/v1", scopes, now.Add(time.Hour))
	} else {
		g = webauth.NewGrant(t.Context(), p, webauth.NewScope(nil, []string{"acme/api"}), now.Add(time.Hour))
	}
	t.Cleanup(g.End)

	return g
}

func workspacesAPI(t *testing.T, ws api.Workspaces) *api.API {
	t.Helper()

	a, err := api.New(&fakeJobs{}, ws, nil, nil, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}

	return a
}

// send serves one request as the grant, checks the answer against the document,
// and answers it.
func send(t *testing.T, a *api.API, g *webauth.Grant, method, pattern, target, body string) (int, []byte) {
	t.Helper()

	req := httptest.NewRequestWithContext(t.Context(), method, target, strings.NewReader(body))
	req = req.WithContext(webauth.WithGrant(req.Context(), g))
	rec := httptest.NewRecorder()
	a.ServeHTTP(rec, req)

	if err := openapi.Validate(schema(t), method, pattern, rec.Code, rec.Body.Bytes()); err != nil {
		t.Errorf("%s %s answered %d with what the document does not describe: %v\n%s", method, target, rec.Code,
			err, rec.Body)
	}

	return rec.Code, rec.Body.Bytes()
}

func backend() *fakeWorkspaces {
	return &fakeWorkspaces{rows: map[string]workspace.Workspace{
		wsID(1): {ID: wsID(1), OwnerID: 1001, Owner: "octocat", Repository: "acme/api", Name: "mine",
			State: workspace.StateRunning, Volume: "workspace-v1", VolumeHolder: "c1", CurrentCompute: "c1"},
		wsID(2): {ID: wsID(2), OwnerID: 2002, Owner: "hubot", Repository: "acme/api", Name: "theirs",
			State: workspace.StateRunning},
		wsID(3): {ID: wsID(3), OwnerID: 0, Owner: "octocat", Repository: "acme/api", Name: "before-ids",
			State: workspace.StateRunning},
	}}
}

// A WORKSPACE IS ITS OWNER'S BY GITHUB'S ID: another person's, one from before ids
// were recorded and an unknown one all answer alike, and a list shows only the
// person's own whatever the backend gave.
func TestAWorkspaceIsItsOwnersByID(t *testing.T) {
	t.Parallel()

	ws := backend()
	a := workspacesAPI(t, ws)
	me := person(t, "")

	code, body := send(t, a, me, http.MethodGet, "/api/v1/workspaces", "/api/v1/workspaces", "")
	var list api.WorkspaceList
	if err := json.Unmarshal(body, &list); err != nil || code != http.StatusOK || len(list.Workspaces) != 1 ||
		list.Workspaces[0].ID != wsID(1) {
		t.Fatalf("the list: %d %s", code, body)
	}
	if ws.ownerIDs[0] != 1001 {
		t.Errorf("the list asked for owner %d", ws.ownerIDs[0])
	}

	unknown := strings.Repeat("f", 32)
	var answers []string
	for _, id := range []string{wsID(2), wsID(3), unknown} {
		code, body := send(t, a, me, http.MethodGet, "/api/v1/workspaces/{id}", "/api/v1/workspaces/"+id, "")
		if code != http.StatusNotFound {
			t.Errorf("%s: %d", id, code)
		}
		answers = append(answers, string(body))
	}
	if answers[0] != answers[1] || answers[1] != answers[2] {
		t.Errorf("another's, an unowned and an unknown workspace answer differently: %v", answers)
	}

	code, _ = send(t, a, me, http.MethodDelete, "/api/v1/workspaces/{id}", "/api/v1/workspaces/"+wsID(2), "")
	if code != http.StatusNotFound || len(ws.requests) != 0 {
		t.Errorf("removing another's workspace: %d, requests %v", code, ws.requests)
	}
	code, _ = send(t, a, me, http.MethodPost, "/api/v1/workspaces/{id}/fork", "/api/v1/workspaces/"+wsID(2)+"/fork",
		`{"name":"mine-now"}`)
	if code != http.StatusNotFound || len(ws.created) != 0 {
		t.Errorf("forking another's workspace: %d, created %v", code, ws.created)
	}

	ws.readErr = errors.New("ledger busy")
	if code, _ := send(t, a, me, http.MethodGet, "/api/v1/workspaces/{id}", "/api/v1/workspaces/"+wsID(2), ""); code != http.StatusServiceUnavailable {
		t.Errorf("an unreadable workspace: %d", code)
	}
}

// WHAT AN OWNER IS SHOWN LEAVES OUT WHERE IT RUNS: its host, its volume and its
// compute are the operator's.
func TestAnOwnerIsNotShownWhereItRuns(t *testing.T) {
	t.Parallel()

	a := workspacesAPI(t, backend())
	_, body := send(t, a, person(t, ""), http.MethodGet, "/api/v1/workspaces/{id}",
		"/api/v1/workspaces/"+wsID(1), "")

	var got map[string]any
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	for _, member := range []string{"volume", "volume_holder", "current_compute", "epoch", "node", "created_by",
		"owner_id"} {
		if _, ok := got[member]; ok {
			t.Errorf("the owner is shown %s", member)
		}
	}
	if strings.Contains(string(body), "workspace-v1") || got["name"] != "mine" {
		t.Errorf("the answer: %s", body)
	}
}

// A WORKSPACE ACTS FOR A GITHUB PERSON ONLY, and a token only for what it was
// approved: an issuer's subject and a token approved for nothing are refused, and
// a token never reads jobs.
func TestOnlyAGitHubPersonActsOnWorkspaces(t *testing.T) {
	t.Parallel()

	ws := backend()
	a := workspacesAPI(t, ws)

	issuer := webauth.NewGrant(t.Context(), webauth.Principal{Kind: webauth.KindOIDC, Issuer: "https://idp.test",
		Subject: "1001", SubjectID: "1001"}, webauth.NewScope([]string{"acme"}, nil), now.Add(time.Hour))
	t.Cleanup(issuer.End)
	if code, _ := send(t, a, issuer, http.MethodGet, "/api/v1/workspaces", "/api/v1/workspaces", ""); code != http.StatusForbidden {
		t.Errorf("an issuer's subject listed workspaces: %d", code)
	}

	unscoped := person(t, lease(7))
	if code, _ := send(t, a, unscoped, http.MethodGet, "/api/v1/workspaces", "/api/v1/workspaces", ""); code != http.StatusForbidden {
		t.Errorf("a token approved for nothing listed workspaces: %d", code)
	}

	token := person(t, lease(7), webauth.ScopeWorkspaces)
	if code, _ := send(t, a, token, http.MethodGet, "/api/v1/workspaces", "/api/v1/workspaces", ""); code != http.StatusOK {
		t.Errorf("a token approved for workspaces: %d", code)
	}
	if code, _ := send(t, a, token, http.MethodGet, "/api/v1/jobs", "/api/v1/jobs", ""); code != http.StatusForbidden {
		t.Errorf("a token read jobs: %d", code)
	}
	if len(ws.ownerIDs) != 1 {
		t.Errorf("refused callers reached the backend: %v", ws.ownerIDs)
	}
}

// A CREATE, A FORK AND EACH REQUEST GO TO THE BACKEND FOR THE PERSON, by login and
// id, and answer 202 with the workspace as recorded; a resume is the backend's
// proved resume, never a bare request.
func TestRequestsAreRecordedForThePerson(t *testing.T) {
	t.Parallel()

	ws := backend()
	a := workspacesAPI(t, ws)
	me := person(t, "")

	code, body := send(t, a, me, http.MethodPost, "/api/v1/workspaces", "/api/v1/workspaces",
		`{"repository":"acme/api","name":"feature-one"}`)
	if code != http.StatusAccepted || len(ws.created) != 1 || ws.created[0] != "octocat acme/api feature-one " {
		t.Fatalf("a create: %d %s, backend asked %v", code, body, ws.created)
	}
	if strings.Contains(string(body), "secret-volume") || strings.Contains(string(body), "c0ffee") {
		t.Errorf("a create shows where it runs: %s", body)
	}

	// A RESUMED CONVERSATION MAY NAME NO REPOSITORY, its own workspace's being the one
	// (#1037); the backend is asked with the conversation.
	const conversation = "0f8a3a3e-5c1d-4b7e-9a51-2e6b0c4d9f10"

	code, body = send(t, a, me, http.MethodPost, "/api/v1/workspaces", "/api/v1/workspaces",
		`{"name":"resumed","resume":"`+conversation+`"}`)
	if code != http.StatusAccepted || len(ws.created) != 2 ||
		ws.created[1] != "octocat  resumed  resume="+conversation {
		t.Fatalf("a resume naming no repository: %d %s, backend asked %v", code, body, ws.created)
	}

	for _, bad := range []string{`{"repository":"acme/api","name":"Not A Label"}`, `{"repository":"api","name":"x"}`,
		`{"repository":"acme/api","name":"x","golden":"nope"}`, `{"repository":"acme/api","name":"x","extra":1}`,
		`{"name":"x"}`, `{"name":"x","resume":"` + strings.ToUpper(conversation) + `"}`,
		`{"repository":"acme/api","name":"x","resume":""}`,
		`{"repository":"api","name":"x","resume":"` + conversation + `"}`} {
		if code, _ := send(t, a, me, http.MethodPost, "/api/v1/workspaces", "/api/v1/workspaces", bad); code != http.StatusBadRequest {
			t.Errorf("%s: %d", bad, code)
		}
	}
	if len(ws.created) != 2 {
		t.Errorf("refused creates reached the backend: %v", ws.created)
	}

	for _, tc := range []struct{ method, pattern, path, want string }{
		{http.MethodPost, "/api/v1/workspaces/{id}/suspend", "/suspend", "suspend " + wsID(1) + " octocat"},
		{http.MethodPost, "/api/v1/workspaces/{id}/resume", "/resume", "resume " + wsID(1) + " octocat"},
		{http.MethodDelete, "/api/v1/workspaces/{id}", "", "destroy " + wsID(1) + " octocat"},
	} {
		ws.requests = nil
		code, body := send(t, a, me, tc.method, tc.pattern, "/api/v1/workspaces/"+wsID(1)+tc.path, "")
		if code != http.StatusAccepted || len(ws.requests) != 1 || ws.requests[0] != tc.want {
			t.Errorf("%s %s: %d %s, backend asked %v", tc.method, tc.path, code, body, ws.requests)
		}
	}
	if ws.resumes != 1 {
		t.Errorf("a resume went to the backend's proved resume %d times", ws.resumes)
	}

	code, _ = send(t, a, me, http.MethodPost, "/api/v1/workspaces/{id}/fork", "/api/v1/workspaces/"+wsID(1)+"/fork",
		`{"name":"feature-two"}`)
	if code != http.StatusAccepted || ws.created[len(ws.created)-1] != "fork "+wsID(1)+" feature-two" {
		t.Errorf("a fork: %d %v", code, ws.created)
	}
}

// A BACKEND'S REFUSAL IS ANSWERED IN ITS OWN WORDS, and anything else it answers is
// could-not-tell: an error that is no refusal is never quoted.
func TestABackendsRefusalIsItsWordsAndAnythingElseIsUnavailable(t *testing.T) {
	t.Parallel()

	ws := backend()
	a := workspacesAPI(t, ws)
	me := person(t, "")

	ws.actErr = &api.Refusal{Status: http.StatusConflict, Code: api.CodeConflict, Message: "at your limit"}
	code, body := send(t, a, me, http.MethodPost, "/api/v1/workspaces/{id}/suspend",
		"/api/v1/workspaces/"+wsID(1)+"/suspend", "")
	if code != http.StatusConflict || !strings.Contains(string(body), "at your limit") {
		t.Errorf("a refusal: %d %s", code, body)
	}

	ws.actErr = errors.New("pq: connection reset by 10.0.0.9 token=sekrit")
	code, body = send(t, a, me, http.MethodPost, "/api/v1/workspaces/{id}/suspend",
		"/api/v1/workspaces/"+wsID(1)+"/suspend", "")
	if code != http.StatusServiceUnavailable || strings.Contains(string(body), "sekrit") ||
		strings.Contains(string(body), "10.0.0.9") {
		t.Errorf("an error that is no refusal: %d %s", code, body)
	}

	none := workspacesAPI(t, nil)
	if code, body := send(t, none, me, http.MethodGet, "/api/v1/workspaces", "/api/v1/workspaces", ""); code != http.StatusNotImplemented ||
		codeOf(t, body) != api.CodeNotOffered {
		t.Errorf("an edge with no workspaces: %d %s", code, body)
	}
}

// A REMOVAL IS REFUSED WHILE THE CHECKOUT HOLDS WORK THAT IS NOWHERE ELSE, named as
// the guest reports it, and while what it holds cannot be read; discard removes it
// without asking, and suspend is said to keep everything.
func TestARemovalWaitsOnTheCheckoutUnlessDiscarded(t *testing.T) {
	t.Parallel()

	many := make([]string, 15)
	for i := range many {
		many[i] = fmt.Sprintf("file-%d.go", i)
	}

	for _, tc := range []struct {
		name     string
		checkout api.Checkout
		err      error
		discard  bool
		status   int
		says     []string
	}{
		{name: "nothing unsaved", status: http.StatusAccepted},
		{name: "uncommitted", checkout: api.Checkout{Uncommitted: []string{"main.go"}}, status: http.StatusConflict,
			says: []string{"not committed", `"main.go"`, "As its guest reports it", "suspend"}},
		{name: "unpushed", checkout: api.Checkout{Unpushed: []string{"abc1234 fix it"}}, status: http.StatusConflict,
			says: []string{"not on the remote", `"abc1234 fix it"`}},
		{name: "many", checkout: api.Checkout{Uncommitted: many}, status: http.StatusConflict,
			says: []string{`"file-9.go"`, "and 5 more"}},
		{name: "could not tell", err: errors.New("the guest did not answer"), status: http.StatusServiceUnavailable,
			says: []string{"could not be read", "discard"}},
		{name: "bounded and quoted", checkout: api.Checkout{Uncommitted: []string{strings.Repeat("x", 300) + "TAIL",
			"line\nbreak\x1b[31m"}}, status: http.StatusConflict, says: []string{`line\\nbreak\\x1b[31m`}},
		{name: "discarded", err: errors.New("the guest did not answer"), discard: true, status: http.StatusAccepted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ws := backend()
			ws.checkout, ws.checkoutErr = tc.checkout, tc.err
			a := workspacesAPI(t, ws)
			target := "/api/v1/workspaces/" + wsID(1)
			if tc.discard {
				target += "?discard=true"
			}

			code, raw := send(t, a, person(t, ""), http.MethodDelete, "/api/v1/workspaces/{id}", target, "")
			body := string(raw)
			if code != tc.status {
				t.Fatalf("a removal answered %d: %s", code, body)
			}
			for _, words := range tc.says {
				if !strings.Contains(body, words) && !strings.Contains(body, strings.ReplaceAll(words, `"`, `\"`)) {
					t.Errorf("the refusal does not say %q: %s", words, body)
				}
			}
			if strings.Contains(body, "file-10.go") || strings.Contains(body, "TAIL") {
				t.Errorf("the refusal names more than its bound: %s", body)
			}
			if wantRequests := tc.status == http.StatusAccepted; (len(ws.requests) == 1) != wantRequests {
				t.Errorf("requests recorded: %v", ws.requests)
			}
			// A DISCARD READS ONLY THE BRANCH, once and best effort (#1037): its failure is
			// recorded as none claimed, and the removal is recorded whatever it said.
			if tc.discard && (ws.checkouts > 1 || !slices.Equal(ws.branches, []string{wsID(1) + " "})) {
				t.Errorf("a discarding removal read the checkout %d times and recorded branches %q",
					ws.checkouts, ws.branches)
			}
		})
	}
}

// A DISCARD RECORDS THE BRANCH ITS GUEST CLAIMS, AND NOTHING ELSE DECIDES IT (#1037): the
// branch read is recorded; a workspace not running is asked nothing and claims none; and a
// read that fails is none, but for a discard lifting a guarded removal, whose own read
// moments before recorded what the guest said then.
func TestADiscardRecordsTheBranchItsGuestClaims(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		state    workspace.State
		guarded  bool
		checkout api.Checkout
		err      error
		reads    int
		branches []string
	}{
		"read": {state: workspace.StateRunning, checkout: api.Checkout{Branch: "feat"}, reads: 1,
			branches: []string{wsID(1) + " feat"}},
		"not running": {state: workspace.StateSuspended, checkout: api.Checkout{Branch: "feat"},
			branches: []string{wsID(1) + " "}},
		"unread": {state: workspace.StateRunning, err: errors.New("the guest did not answer"), reads: 1,
			branches: []string{wsID(1) + " "}},
		"unread, lifting a guard": {state: workspace.StateRunning, guarded: true,
			err: errors.New("the guest did not answer"), reads: 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ws := backend()
			row := ws.rows[wsID(1)]
			row.State = tc.state
			if tc.guarded {
				row.Request, row.RequestGuarded = workspace.RequestDestroy, true
			}
			ws.rows[wsID(1)] = row
			ws.checkout, ws.checkoutErr = tc.checkout, tc.err

			code, body := send(t, workspacesAPI(t, ws), person(t, ""), http.MethodDelete, "/api/v1/workspaces/{id}",
				"/api/v1/workspaces/"+wsID(1)+"?discard=true", "")
			if code != http.StatusAccepted {
				t.Fatalf("the discard answered %d: %s", code, body)
			}

			if ws.checkouts != tc.reads || !slices.Equal(ws.branches, tc.branches) {
				t.Fatalf("the discard read the checkout %d times and recorded %q; want %d and %q", ws.checkouts,
					ws.branches, tc.reads, tc.branches)
			}

			// THE REMOVAL IS RECORDED BEFORE ITS BRANCH IS ASKED, and the branch after.
			want := []string{"remove " + wsID(1)}
			if tc.reads > 0 {
				want = append(want, "checkout "+wsID(1))
			}
			if len(tc.branches) > 0 {
				want = append(want, "branch "+wsID(1))
			}

			if !slices.Equal(ws.events, want) {
				t.Fatalf("the discard did %q; want %q", ws.events, want)
			}
		})
	}
}

// A GUARDED REMOVAL RECORDS ITS GUEST'S BRANCH ONLY ONCE THE REMOVAL IS RECORDED (#1037):
// the branch is an observation, and never what the removal's deadline is spent on.
func TestAGuardedRemovalRecordsItsBranchAfterItself(t *testing.T) {
	t.Parallel()

	ws := backend()
	ws.checkout = api.Checkout{Branch: "feat"}

	code, body := send(t, workspacesAPI(t, ws), person(t, ""), http.MethodDelete, "/api/v1/workspaces/{id}",
		"/api/v1/workspaces/"+wsID(1), "")
	if code != http.StatusAccepted {
		t.Fatalf("the removal answered %d: %s", code, body)
	}

	want := []string{"checkout " + wsID(1), "remove " + wsID(1), "branch " + wsID(1)}
	if !slices.Equal(ws.events, want) || !slices.Equal(ws.branches, []string{wsID(1) + " feat"}) {
		t.Fatalf("the guarded removal did %q and recorded %q; want %q and feat", ws.events, ws.branches, want)
	}
}

// A GUEST THAT NEVER ANSWERS COSTS A DISCARD AT MOST ITS BOUND (#1037): the removal is
// recorded, and no branch is claimed.
func TestADiscardWaitsOnItsBranchNoLongerThanItsBound(t *testing.T) {
	t.Parallel()

	ws := backend()
	ws.hang = true

	start := time.Now()

	code, body := send(t, workspacesAPI(t, ws), person(t, ""), http.MethodDelete, "/api/v1/workspaces/{id}",
		"/api/v1/workspaces/"+wsID(1)+"?discard=true", "")
	if code != http.StatusAccepted {
		t.Fatalf("the discard answered %d: %s", code, body)
	}

	// ITS BOUND, AND ITS RECORD'S, AND LITTLE MORE: the read is never waited on past it.
	if took := time.Since(start); took > 3500*time.Millisecond {
		t.Fatalf("a discard whose guest never answered took %s, past its bound", took)
	}

	if !slices.Equal(ws.branches, []string{wsID(1) + " "}) || len(ws.requests) != 1 {
		t.Fatalf("the discard recorded branches %q and requests %q; want no branch claimed and its removal",
			ws.branches, ws.requests)
	}

	// THE RECORD HAS A BOUND OF ITS OWN, fresh after the read spent its whole.
	if !slices.Equal(ws.recordDeadlines, []bool{true}) {
		t.Fatalf("the branch record's deadlines were %v; want one of its own, not yet near", ws.recordDeadlines)
	}
}

// A REMOVAL WITHOUT DISCARD IS RECORDED GUARDED (#1039): carried out only on a second,
// frozen report. Discard records it unguarded, and lifts the guard of one asked before
// and not yet under way; one asked again without discard records nothing.
func TestARemovalWithoutDiscardIsRecordedGuarded(t *testing.T) {
	t.Parallel()

	ws := backend()
	a := workspacesAPI(t, ws)
	target := "/api/v1/workspaces/" + wsID(1)

	remove := func(query string) api.WorkspaceResponse {
		code, raw := send(t, a, person(t, ""), http.MethodDelete, "/api/v1/workspaces/{id}", target+query, "")
		if code != http.StatusAccepted {
			t.Fatalf("a removal%s answered %d: %s", query, code, raw)
		}

		var answered api.WorkspaceResponse
		if err := json.Unmarshal(raw, &answered); err != nil {
			t.Fatalf("decode the removal's answer: %v", err)
		}

		return answered
	}

	// THE ANSWER SAYS WHAT WAS RECORDED, so the command line says whether it may yet be
	// refused.
	if answered := remove(""); !answered.RemovalGuarded {
		t.Fatalf("a guarded removal answered %+v, want it said guarded", answered)
	}

	if len(ws.guards) != 1 || !ws.guards[0] {
		t.Fatalf("a removal without discard recorded guards %v, want one guarded", ws.guards)
	}

	remove("")

	if len(ws.guards) != 1 {
		t.Fatalf("a removal without discard asked again recorded %v, want nothing more", ws.guards)
	}

	if answered := remove("?discard=true"); answered.RemovalGuarded {
		t.Fatalf("discard over a guarded removal answered %+v, want it said unguarded", answered)
	}

	if len(ws.guards) != 2 || ws.guards[1] {
		t.Fatalf("discard over a guarded removal recorded %v, want it lifted", ws.guards)
	}

	remove("?discard=true")

	if len(ws.guards) != 2 {
		t.Fatalf("discard over an unguarded removal recorded %v, want nothing more", ws.guards)
	}
}

// WHAT THE GUEST COUNTED AND DID NOT NAME is counted in the refusal, and why a checkout
// could not be read is said in billet's words when the backend says it.
func TestARefusalCountsWhatTheGuestCountedAndSaysWhyItCouldNotRead(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		checkout api.Checkout
		err      error
		status   int
		says     string
	}{
		"named and counted": {checkout: api.Checkout{Uncommitted: []string{"a.go"}, UncommittedMore: 40},
			status: http.StatusConflict, says: "and 40 more"},
		"counted alone": {checkout: api.Checkout{UnpushedMore: 3}, status: http.StatusConflict,
			says: "commits not on the remote: 3, not named"},
		"why": {err: &api.CheckoutUnread{Why: "its guest is still starting"}, status: http.StatusServiceUnavailable,
			says: "could not be read (its guest is still starting)"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ws := backend()
			ws.checkout, ws.checkoutErr = tc.checkout, tc.err

			code, raw := send(t, workspacesAPI(t, ws), person(t, ""), http.MethodDelete, "/api/v1/workspaces/{id}",
				"/api/v1/workspaces/"+wsID(1), "")
			if code != tc.status || !strings.Contains(string(raw), tc.says) {
				t.Fatalf("answered %d, want %d saying %q: %s", code, tc.status, tc.says, raw)
			}

			if len(ws.requests) != 0 {
				t.Fatalf("a refused removal recorded %v", ws.requests)
			}
		})
	}
}

// DISCARD IS ONE UNAMBIGUOUS TRUE: named twice, or in a query that does not parse,
// the removal is refused before anything is recorded; a workspace already being
// removed is not asked about its checkout again.
func TestDiscardIsOneUnambiguousTrue(t *testing.T) {
	t.Parallel()

	for _, query := range []string{"?discard=true&discard=false", "?discard=false&discard=true", "?discard=%zz"} {
		ws := backend()
		ws.checkoutErr = errors.New("the guest did not answer")
		code, raw := send(t, workspacesAPI(t, ws), person(t, ""), http.MethodDelete, "/api/v1/workspaces/{id}",
			"/api/v1/workspaces/"+wsID(1)+query, "")
		if code != http.StatusBadRequest || len(ws.requests) != 0 {
			t.Errorf("a removal with %s answered %d (%s), requests %v", query, code, raw, ws.requests)
		}
	}

	for name, edit := range map[string]func(*workspace.Workspace){
		"being destroyed": func(w *workspace.Workspace) { w.State = workspace.StateDestroying },
		"a destroy asked": func(w *workspace.Workspace) { w.Request = workspace.RequestDestroy },
	} {
		ws := backend()
		ws.checkoutErr = errors.New("the guest did not answer")
		row := ws.rows[wsID(1)]
		edit(&row)
		ws.rows[wsID(1)] = row
		code, raw := send(t, workspacesAPI(t, ws), person(t, ""), http.MethodDelete, "/api/v1/workspaces/{id}",
			"/api/v1/workspaces/"+wsID(1), "")
		if code != http.StatusAccepted || ws.checkouts != 0 || len(ws.requests) != 0 {
			t.Errorf("a removal asked again of a workspace %s answered %d (%s) after %d reads and requests %v", name,
				code, raw, ws.checkouts, ws.requests)
		}
	}

	// A WORKSPACE THAT IS OVER is not answered as one being removed, though its
	// destroy request was never cleared: the ledger decides what asking means.
	ws := backend()
	row := ws.rows[wsID(1)]
	row.State, row.Request = workspace.StateFailed, workspace.RequestDestroy
	ws.rows[wsID(1)] = row
	code, raw := send(t, workspacesAPI(t, ws), person(t, ""), http.MethodDelete, "/api/v1/workspaces/{id}",
		"/api/v1/workspaces/"+wsID(1), "")
	if len(ws.requests) != 1 || code != http.StatusConflict || !strings.Contains(string(raw), string(api.CodeConflict)) {
		t.Errorf("a removal of a failed workspace answered %d (%s) after requests %v; want the ledger's conflict",
			code, raw, ws.requests)
	}
}

// A WORKSPACE DESTROYED ON ITS STORE'S LOSS IS NEVER SHOWN DESTROYED (#1085): its owner
// is shown store_lost and that its discard was not performed, and one destroyed on a
// discard is shown destroyed and its checkout discarded, each as the document says.
func TestAWorkspaceOnALostStoreIsNeverShownDestroyed(t *testing.T) {
	t.Parallel()

	ws := backend()

	lost := ws.rows[wsID(1)]
	lost.State, lost.DestroyProof = workspace.StateDestroyed, workspace.DestroyStoreLost
	ws.rows[wsID(1)] = lost

	a := workspacesAPI(t, ws)

	_, body := send(t, a, person(t, ""), http.MethodGet, "/api/v1/workspaces/{id}", "/api/v1/workspaces/"+wsID(1), "")

	var got api.WorkspaceResponse
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}

	if got.State != "store_lost" || got.Storage != "discard not performed: store acknowledged lost" {
		t.Errorf("a workspace destroyed on its store's loss is shown %q, %q", got.State, got.Storage)
	}

	ws.mu.Lock()
	discarded := ws.rows[wsID(1)]
	discarded.DestroyProof = workspace.DestroyDiscarded
	ws.rows[wsID(1)] = discarded
	ws.mu.Unlock()

	_, body = send(t, a, person(t, ""), http.MethodGet, "/api/v1/workspaces/{id}", "/api/v1/workspaces/"+wsID(1), "")

	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}

	if got.State != "destroyed" || got.Storage != "its checkout discarded" {
		t.Errorf("a workspace destroyed on a discard is shown %q, %q", got.State, got.Storage)
	}
}
