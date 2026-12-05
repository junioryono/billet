package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/webauth"
	"github.com/junioryono/billet/internal/workspace"
)

// sharing is the shares a fake backend keeps and GitHub's word on their grantees.
type sharing struct {
	shares map[string][]workspace.Share
	// logins is the people GitHub knows by login, and readers and writers whom it says
	// may read and write acme/api; undecided makes every proof could-not-tell.
	logins    map[string]int64
	readers   map[int64]bool
	writers   map[int64]bool
	undecided bool
	// proofs is every proof asked, as "read 2002" or "write 2002", with " fresh" when no
	// recent one may answer.
	proofs []string
	// unshared is every revocation asked; budgetSpent answers every proof as past its
	// budget.
	unshared    []string
	budgetSpent bool
	// paid is every proof asked with whom it was counted against.
	paid []string
	// during runs once, under the backend's lock, while a proof is asked, as GitHub
	// answering slowly lets the ledger move.
	during func(f *fakeWorkspaces)
	// next answers the proofs asked of acme/api, in turn, before readers and writers do;
	// repoAnswers answers another repository's; endsWhileAsked is a workspace that ends
	// while its proof is asked.
	next           []error
	repoAnswers    map[string][]error
	endsWhileAsked string
}

func (f *fakeWorkspaces) share() *sharing {
	if f.sharing == nil {
		f.sharing = &sharing{}
	}

	return f.sharing
}

func (f *fakeWorkspaces) Shares(_ context.Context, id string) ([]workspace.Share, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.readErr != nil {
		return nil, f.readErr
	}

	return slices.Clone(f.share().shares[id]), nil
}

func (f *fakeWorkspaces) SharedWith(context.Context, int64, bool, int) ([]workspace.Workspace, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	// EVERY ROW, whoever's, in the order of their ids: the API must keep the ones shared with
	// the person whatever a backend answers.
	var out []workspace.Workspace
	for id := range f.rows {
		out = append(out, f.rows[id])
	}

	slices.SortFunc(out, func(a, b workspace.Workspace) int { return strings.Compare(a.ID, b.ID) })

	return out, nil
}

func (f *fakeWorkspaces) ResolveGrantee(_ context.Context, _ workspace.Workspace, login string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.share().paid = append(f.share().paid, "resolve "+login+" payer owner")

	if id, ok := f.share().logins[login]; ok {
		return id, nil
	}

	return 0, api.ErrNotProved
}

func (f *fakeWorkspaces) ProveGrantee(_ context.Context, ws workspace.Workspace, person int64, write bool,
	ask api.Ask,
) error {
	fresh := ask.Fresh

	f.mu.Lock()
	defer f.mu.Unlock()

	s := f.share()

	asked := "read "
	if write {
		asked = "write "
	}
	asked += strconv.FormatInt(person, 10)
	if fresh {
		asked += " fresh"
	}
	s.proofs = append(s.proofs, asked)
	s.paid = append(s.paid, asked+" payer "+strconv.FormatInt(ask.Payer, 10))

	if during := s.during; during != nil {
		s.during = nil
		during(f)
	}

	if ws.ID == s.endsWhileAsked && ws.ID != "" {
		row := f.rows[ws.ID]
		row.State = workspace.StateDestroyed
		f.rows[ws.ID] = row
	}

	if answers := s.repoAnswers[ws.Repository]; len(answers) > 0 {
		s.repoAnswers[ws.Repository] = answers[1:]

		return answers[0]
	}

	if len(s.next) > 0 {
		err := s.next[0]
		s.next = s.next[1:]

		return err
	}

	switch {
	case s.budgetSpent:
		return api.ErrTooManyProofs
	case s.undecided:
		return errors.New("GitHub did not answer")
	case write && s.writers[person], !write && (s.readers[person] || s.writers[person]):
		return nil
	}

	return api.ErrNotProved
}

func (f *fakeWorkspaces) Share(_ context.Context, call api.ShareCall) (workspace.Share, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	s := f.share()
	if s.shares == nil {
		s.shares = map[string][]workspace.Share{}
	}

	made := workspace.Share{WorkspaceID: call.Workspace.ID, Kind: call.Kind, GranteeID: call.GranteeID,
		GranteeLogin: call.GranteeLogin, Role: call.Role, GrantedByID: call.Owner.ID, GrantedBy: call.Owner.Login}
	s.shares[made.WorkspaceID] = append(s.shares[made.WorkspaceID], made)

	return made, nil
}

func (f *fakeWorkspaces) Unshare(_ context.Context, id string, owner api.WorkspaceOwner, kind workspace.GranteeKind,
	login string, githubID int64,
) (workspace.Share, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	s := f.share()
	s.unshared = append(s.unshared, id+" "+string(kind)+" "+login+" by "+owner.Login)

	for i := range s.shares[id] {
		sh := s.shares[id][i]
		if sh.Kind == kind && (kind == workspace.GranteeWriters || (githubID > 0 && sh.GranteeID == githubID) ||
			(login != "" && strings.EqualFold(sh.GranteeLogin, login))) {
			s.shares[id] = slices.Delete(s.shares[id], i, i+1)

			return sh, nil
		}
	}

	return workspace.Share{}, api.ErrNoShare
}

// hubot is GitHub user 2002's session, which sees acme/api.
func hubot(t *testing.T) *webauth.Grant {
	t.Helper()

	g := webauth.NewGrant(t.Context(), webauth.Principal{Kind: webauth.KindGitHub, Issuer: "github",
		Subject: "hubot", SubjectID: "2002", SessionID: lease(998)}, webauth.NewScope(nil, []string{"acme/api"}),
		now.Add(time.Hour))
	t.Cleanup(g.End)

	return g
}

// monalisa is GitHub user 3003's session.
func monalisa(t *testing.T) *webauth.Grant {
	t.Helper()

	g := webauth.NewGrant(t.Context(), webauth.Principal{Kind: webauth.KindGitHub, Issuer: "github",
		Subject: "monalisa", SubjectID: "3003", SessionID: lease(997)}, webauth.NewScope(nil, []string{"acme/api"}),
		now.Add(time.Hour))
	t.Cleanup(g.End)

	return g
}

// sharedBackend is backend() with octocat's workspace 1 shared with hubot as given, GitHub
// knowing hubot and monalisa and saying both may read acme/api, and octocat (its owner) and
// hubot write it.
func sharedBackend(role workspace.Role) *fakeWorkspaces {
	ws := backend()
	ws.sharing = &sharing{logins: map[string]int64{"hubot": 2002, "monalisa": 3003},
		readers: map[int64]bool{2002: true, 3003: true}, writers: map[int64]bool{1001: true, 2002: true},
		shares: map[string][]workspace.Share{}}

	if role != "" {
		ws.sharing.shares[wsID(1)] = []workspace.Share{{WorkspaceID: wsID(1), Kind: workspace.GranteePerson,
			GranteeID: 2002, GranteeLogin: "hubot", Role: role, GrantedBy: "octocat"}}
	}

	return ws
}

func getAs(t *testing.T, a *api.API, g *webauth.Grant, id string) (int, api.WorkspaceResponse, string) {
	t.Helper()

	code, body := send(t, a, g, http.MethodGet, "/api/v1/workspaces/{id}", "/api/v1/workspaces/"+id, "")

	var got api.WorkspaceResponse
	if code == http.StatusOK {
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatal(err)
		}
	}

	return code, got, string(body)
}

// A VIEWER SEES THE WORKSPACE SHARED WITH THEM, AS A VIEWER, AND NOTHING ELSE OF THE
// OWNER'S; THEY MAY DO NOTHING ONLY ITS OWNER MAY, AND ARE TOLD SO, WHILE ANYBODY ELSE IS
// ANSWERED AS ABOUT A WORKSPACE THAT DOES NOT EXIST.
func TestAViewerSeesTheSharedWorkspaceAndNothingMore(t *testing.T) {
	t.Parallel()

	ws := sharedBackend(workspace.RoleViewer)
	ws.rows[wsID(4)] = workspace.Workspace{ID: wsID(4), OwnerID: 1001, Owner: "octocat", Repository: "acme/api",
		Name: "also-mine", State: workspace.StateRunning}
	a := workspacesAPI(t, ws)

	code, got, body := getAs(t, a, hubot(t), wsID(1))
	if code != http.StatusOK || got.ID != wsID(1) || got.Role != "viewer" || len(got.Shares) != 0 {
		t.Fatalf("the viewer's read: %d %s", code, body)
	}

	// THE AGENT'S STATE IS A VIEWER'S TO SEE (#1324), labelled the guest's word.
	if got.Agent == nil || got.Agent.ReportedBy != "guest" {
		t.Errorf("the viewer's read of a running workspace shows its agent as %+v", got.Agent)
	}

	// NOTHING ELSE OF THE OWNER'S: their other workspace is one that does not exist.
	if code, _, _ := getAs(t, a, hubot(t), wsID(4)); code != http.StatusNotFound {
		t.Errorf("the owner's other workspace answered the viewer %d", code)
	}

	// NOBODY ELSE: monalisa may read the repository, and nothing shares it with her.
	if code, _, _ := getAs(t, a, monalisa(t), wsID(1)); code != http.StatusNotFound {
		t.Errorf("a person it is not shared with answered %d", code)
	}

	// THE OWNER SEES WHO IT IS SHARED WITH.
	code, got, body = getAs(t, a, person(t, ""), wsID(1))
	if code != http.StatusOK || got.Role != "owner" || len(got.Shares) != 1 || got.Shares[0].Login != "hubot" ||
		got.Shares[0].GitHubID != 2002 || got.Shares[0].Role != "viewer" {
		t.Errorf("the owner's read: %d %s", code, body)
	}

	for _, act := range []struct{ method, pattern, target, body string }{
		{http.MethodPost, "/api/v1/workspaces/{id}/suspend", "/api/v1/workspaces/" + wsID(1) + "/suspend", ""},
		{http.MethodPost, "/api/v1/workspaces/{id}/resume", "/api/v1/workspaces/" + wsID(1) + "/resume", ""},
		{http.MethodPost, "/api/v1/workspaces/{id}/fork", "/api/v1/workspaces/" + wsID(1) + "/fork",
			`{"name":"theirs-now"}`},
		{http.MethodDelete, "/api/v1/workspaces/{id}", "/api/v1/workspaces/" + wsID(1) + "?discard=true", ""},
		{http.MethodPut, "/api/v1/workspaces/{id}/shares", "/api/v1/workspaces/" + wsID(1) + "/shares",
			`{"login":"monalisa","role":"viewer"}`},
	} {
		code, body := send(t, a, hubot(t), act.method, act.pattern, act.target, act.body)
		if code != http.StatusForbidden || !strings.Contains(string(body), "shared with you as a viewer") {
			t.Errorf("a viewer's %s %s: %d %s", act.method, act.pattern, code, body)
		}

		code, _ = send(t, a, monalisa(t), act.method, act.pattern, act.target, act.body)
		if code != http.StatusNotFound {
			t.Errorf("a stranger's %s %s: %d, want 404", act.method, act.pattern, code)
		}
	}

	if len(ws.requests) != 0 || len(ws.created) != 0 || len(ws.sharing.shares[wsID(1)]) != 1 {
		t.Errorf("a refused act recorded something: requests %v, created %v, shares %v", ws.requests, ws.created,
			ws.sharing.shares[wsID(1)])
	}

	// ATTACH IS A COLLABORATOR'S: a viewer is told so, once their sight is proved.
	if _, refused := api.NewWorkspaceOps(ws).Attachable(t.Context(), hubot(t), wsID(1)); refused == nil ||
		refused.Status != http.StatusForbidden || !strings.Contains(refused.Message, "as a viewer") {
		t.Errorf("a viewer's attach: %+v", refused)
	}
}

// A SHARE GRANTS NOTHING ON ITS OWN: the grantee is proved again through GitHub, a
// refusal answering as no workspace and GitHub not answering as could-not-tell; a read may
// take a recent proof, and a terminal never does.
func TestAShareIsProvedAgainAtEveryUse(t *testing.T) {
	t.Parallel()

	ws := sharedBackend(workspace.RoleCollaborator)
	a := workspacesAPI(t, ws)
	ops := api.NewWorkspaceOps(ws)

	if code, _, body := getAs(t, a, hubot(t), wsID(1)); code != http.StatusOK {
		t.Fatalf("a collaborator's read: %d %s", code, body)
	}

	access, refused := ops.Attachable(t.Context(), hubot(t), wsID(1))
	if refused != nil || access.Basis != "collaborator" || access.Person != 2002 || !access.ProvedWriter {
		t.Fatalf("a collaborator's attach: %+v, %+v", access, refused)
	}

	// A READ IS PROVED, THEN AGAIN AFTER ITS GUEST IS ASKED (from a kept yes, where one is
	// kept); a terminal fresh.
	if want := []string{"read 2002", "read 2002", "write 2002 fresh"}; !slices.Equal(ws.sharing.proofs, want) {
		t.Errorf("the proofs asked were %q, want %q", ws.sharing.proofs, want)
	}

	// LOST WRITE: no terminal, and told why; the read stands while GitHub says they read.
	ws.sharing.writers[2002] = false
	if _, refused := ops.Attachable(t.Context(), hubot(t), wsID(1)); refused == nil ||
		refused.Status != http.StatusForbidden || !strings.Contains(refused.Message, "no longer says you may write") {
		t.Errorf("a collaborator who lost write: %+v", refused)
	}

	// LOST SIGHT: as no workspace at all.
	ws.sharing.readers[2002] = false
	if code, _, _ := getAs(t, a, hubot(t), wsID(1)); code != http.StatusNotFound {
		t.Errorf("a grantee GitHub no longer lets read answered %d, want 404", code)
	}

	// GITHUB NOT ANSWERING is could-not-tell, never a yes and never a no.
	ws.sharing.undecided = true
	if code, _, _ := getAs(t, a, hubot(t), wsID(1)); code != http.StatusServiceUnavailable {
		t.Errorf("an unanswered proof answered %d, want 503", code)
	}
}

// THE WRITERS SHARE IS EVERYONE GITHUB SAYS MAY WRITE, each proved a writer; a reader is
// not one of them.
func TestTheWritersShareIsProvedWriterByWriter(t *testing.T) {
	t.Parallel()

	ws := sharedBackend("")
	ws.sharing.shares[wsID(1)] = []workspace.Share{{WorkspaceID: wsID(1), Kind: workspace.GranteeWriters,
		Role: workspace.RoleCollaborator}}
	a := workspacesAPI(t, ws)

	if code, got, body := getAs(t, a, hubot(t), wsID(1)); code != http.StatusOK || got.Role != "collaborator" {
		t.Errorf("a writer under the writers share: %d %s", code, body)
	}

	if code, _, _ := getAs(t, a, monalisa(t), wsID(1)); code != http.StatusNotFound {
		t.Errorf("a reader under the writers share answered %d, want 404", code)
	}

	if !slices.Contains(ws.sharing.proofs, "write 3003") {
		t.Errorf("the reader was not asked about as a writer: %q", ws.sharing.proofs)
	}
}

// A SHARE IS MADE BY THE OWNER ALONE, WITH A PERSON GITHUB NAMES AND PROVES, FRESH, AND
// ITS ANSWER SAYS WHAT A COLLABORATOR MAY DO ON THE OWNER'S BEHALF; A REVOCATION ASKS
// NOTHING OF GITHUB.
func TestAShareIsMadeOnGitHubsWordAndRevokedWithoutIt(t *testing.T) {
	t.Parallel()

	ws := sharedBackend("")
	a := workspacesAPI(t, ws)
	me := person(t, "")
	target := "/api/v1/workspaces/" + wsID(1) + "/shares"

	for body, want := range map[string]int{
		`{"login":"hubot","role":"owner"}`:                 http.StatusBadRequest,
		`{"login":"hubot","writers":true,"role":"viewer"}`: http.StatusBadRequest,
		`{"role":"viewer"}`:                                http.StatusBadRequest,
		`{"login":"nobody-at-all","role":"viewer"}`:        http.StatusNotFound,
		// monalisa reads and does not write.
		`{"login":"monalisa","role":"collaborator","acknowledge_owner_access":true}`: http.StatusForbidden,
		// A COLLABORATOR IS CHOSEN DELIBERATELY: one the owner did not acknowledge is refused.
		`{"login":"hubot","role":"collaborator"}`:                                  http.StatusBadRequest,
		`{"login":"hubot","role":"collaborator","acknowledge_owner_access":false}`: http.StatusBadRequest,
	} {
		if code, got := send(t, a, me, http.MethodPut, "/api/v1/workspaces/{id}/shares", target, body); code != want {
			t.Errorf("%s: %d %s, want %d", body, code, got, want)
		}
	}

	if len(ws.sharing.shares[wsID(1)]) != 0 {
		t.Fatalf("a refused share was recorded: %v", ws.sharing.shares)
	}

	code, body := send(t, a, me, http.MethodPut, "/api/v1/workspaces/{id}/shares", target,
		`{"login":"hubot","role":"collaborator","acknowledge_owner_access":true}`)

	var made api.ShareResponse
	if err := json.Unmarshal(body, &made); err != nil || code != http.StatusOK || made.Share.GitHubID != 2002 ||
		made.Share.Role != "collaborator" || !strings.Contains(made.Notice, "can read and write your home, and can "+
		"read every secret this workspace receives; what they run or leave there keeps running after you revoke "+
		"them") {
		t.Fatalf("a share: %d %s", code, body)
	}

	if !slices.Contains(ws.sharing.proofs, "write 2002 fresh") || !slices.Contains(ws.sharing.proofs,
		"write 1001 fresh") {
		t.Errorf("a collaborator's share did not prove both the owner and the collaborator fresh: %q",
			ws.sharing.proofs)
	}

	// AN OWNER GITHUB NO LONGER LETS WRITE SHARES IT WITH NOBODY, and learns nothing of whom
	// GitHub lets: refused before the grantee is named.
	ws.sharing.writers[1001] = false
	proofs := len(ws.sharing.proofs)

	if code, got := send(t, a, me, http.MethodPut, "/api/v1/workspaces/{id}/shares", target,
		`{"login":"monalisa","role":"viewer"}`); code != http.StatusForbidden || !strings.Contains(string(got),
		"you share it with nobody") {
		t.Errorf("an owner who lost write shared: %d %s", code, got)
	}

	if got := ws.sharing.proofs[proofs:]; !slices.Equal(got, []string{"write 1001 fresh"}) {
		t.Errorf("an owner who lost write had GitHub asked %q, want the owner alone", got)
	}

	ws.sharing.writers[1001] = true

	// ANOTHER'S WORKSPACE IS SHARED BY NOBODY BUT ITS OWNER.
	if code, _ := send(t, a, me, http.MethodPut, "/api/v1/workspaces/{id}/shares", "/api/v1/workspaces/"+wsID(2)+
		"/shares", `{"login":"hubot","role":"viewer"}`); code != http.StatusNotFound {
		t.Errorf("sharing another's workspace: %d", code)
	}

	asked := len(ws.sharing.proofs)
	ws.sharing.undecided = true

	code, body = send(t, a, me, http.MethodDelete, "/api/v1/workspaces/{id}/shares", target+"?login=HUBOT", "")
	if err := json.Unmarshal(body, &made); err != nil || code != http.StatusOK || !made.Revoked ||
		made.Share.GitHubID != 2002 {
		t.Fatalf("a revocation while GitHub does not answer: %d %s", code, body)
	}

	if len(ws.sharing.proofs) != asked {
		t.Errorf("a revocation asked GitHub: %q", ws.sharing.proofs[asked:])
	}

	if code, _ := send(t, a, me, http.MethodDelete, "/api/v1/workspaces/{id}/shares", target+"?login=hubot",
		""); code != http.StatusNotFound {
		t.Errorf("a share revoked twice: %d", code)
	}

	for _, query := range []string{"?writers=yes", "?login=hubot&github_id=2002", "?github_id=-1",
		"?github_id=02002", ""} {
		if code, _ := send(t, a, me, http.MethodDelete, "/api/v1/workspaces/{id}/shares", target+query,
			""); code != http.StatusBadRequest {
			t.Errorf("a revocation naming %q: %d, want 400", query, code)
		}
	}

	// BY GITHUB'S ID, which a login renamed and taken cannot confuse.
	ws.sharing.shares[wsID(1)] = []workspace.Share{{WorkspaceID: wsID(1), Kind: workspace.GranteePerson,
		GranteeID: 2002, GranteeLogin: "hubot", Role: workspace.RoleViewer}}

	code, body = send(t, a, me, http.MethodDelete, "/api/v1/workspaces/{id}/shares", target+"?github_id=2002", "")
	if err := json.Unmarshal(body, &made); err != nil || code != http.StatusOK || made.Share.GitHubID != 2002 {
		t.Errorf("a revocation by GitHub's id: %d %s", code, body)
	}
}

// A GRANTEE IS NOT SHOWN THE WORKSPACE A SHARED FORK WAS FORKED FROM, which is another
// workspace; a named collaborator GitHub lets read nothing learns nothing of the workspace;
// a proof past its budget is 429.
func TestAGranteeLearnsNothingBeyondTheShare(t *testing.T) {
	t.Parallel()

	ws := sharedBackend(workspace.RoleCollaborator)
	row := ws.rows[wsID(1)]
	row.ForkedFrom = wsID(4)
	ws.rows[wsID(1)] = row
	a := workspacesAPI(t, ws)

	if code, got, body := getAs(t, a, hubot(t), wsID(1)); code != http.StatusOK || got.ID != wsID(1) ||
		got.ForkedFrom != "" || strings.Contains(body, wsID(4)) {
		t.Errorf("a grantee's read of a shared fork: %d %s", code, body)
	}

	if _, got, _ := getAs(t, a, person(t, ""), wsID(1)); got.ForkedFrom != wsID(4) {
		t.Errorf("the owner was not shown their fork's source: %+v", got)
	}

	// LOST EVERYTHING: a terminal asked is answered as a workspace that does not exist.
	ws.sharing.readers[2002], ws.sharing.writers[2002] = false, false

	if _, refused := api.NewWorkspaceOps(ws).Attachable(t.Context(), hubot(t), wsID(1)); refused == nil ||
		refused.Status != http.StatusNotFound {
		t.Errorf("a collaborator GitHub lets read nothing asked for a terminal: %+v, want 404", refused)
	}

	// PAST THE BUDGET, a grantee is answered as about a workspace that does not exist, as
	// a stranger is, so the budget tells nobody which workspaces are shared; their own list
	// says the budget is spent; and an owner sharing is told so.
	ws.sharing.readers[2002] = true
	ws.sharing.budgetSpent = true

	if code, _, _ := getAs(t, a, hubot(t), wsID(1)); code != http.StatusNotFound {
		t.Errorf("a grantee's read past the budget answered %d, want 404", code)
	}

	if code, _ := send(t, a, hubot(t), http.MethodGet, "/api/v1/workspaces", "/api/v1/workspaces?shared=true",
		""); code != http.StatusTooManyRequests {
		t.Errorf("a grantee's own list past the budget answered %d, want 429", code)
	}

	if code, _ := send(t, a, person(t, ""), http.MethodPut, "/api/v1/workspaces/{id}/shares",
		"/api/v1/workspaces/"+wsID(1)+"/shares", `{"login":"monalisa","role":"viewer"}`); code !=
		http.StatusTooManyRequests {
		t.Errorf("a share past the budget answered %d, want 429", code)
	}
}

// A SHARE IS PAID FOR BY THE OWNER WHO ASKS, never the person it names: one owner naming
// another over and over spends their own budget.
func TestAShareIsPaidForByItsOwner(t *testing.T) {
	t.Parallel()

	ws := sharedBackend("")
	a := workspacesAPI(t, ws)

	if code, body := send(t, a, person(t, ""), http.MethodPut, "/api/v1/workspaces/{id}/shares",
		"/api/v1/workspaces/"+wsID(1)+"/shares", `{"login":"hubot","role":"viewer"}`); code != http.StatusOK {
		t.Fatalf("a share: %d %s", code, body)
	}

	if want := []string{"write 1001 fresh payer 1001", "resolve hubot payer owner", "read 2002 fresh payer 1001"}; !slices.Equal(ws.sharing.paid,
		want) {
		t.Errorf("the share's questions were paid as %q, want %q", ws.sharing.paid, want)
	}
}

// WHAT IS SHARED WITH A PERSON IS LISTED FOR THEM ALONE, each row proved, whatever the
// backend answered.
func TestASharedListShowsOnlyWhatIsSharedWithThePerson(t *testing.T) {
	t.Parallel()

	ws := sharedBackend(workspace.RoleViewer)
	a := workspacesAPI(t, ws)

	for g, want := range map[*webauth.Grant][]string{hubot(t): {wsID(1)}, monalisa(t): nil} {
		code, body := send(t, a, g, http.MethodGet, "/api/v1/workspaces", "/api/v1/workspaces?shared=true", "")

		var list api.WorkspaceList
		if err := json.Unmarshal(body, &list); err != nil || code != http.StatusOK {
			t.Fatalf("a shared list: %d %s", code, body)
		}

		var ids []string
		for _, w := range list.Workspaces {
			ids = append(ids, w.ID)
		}

		if !slices.Equal(ids, want) {
			t.Errorf("%s's shared list is %v, want %v", g.Principal.Subject, ids, want)
		}
	}

	// GITHUB NO LONGER LETTING THEM READ leaves the row out, and the list still answers.
	ws.sharing.readers[2002] = false
	ws.sharing.writers[2002] = false

	code, body := send(t, a, hubot(t), http.MethodGet, "/api/v1/workspaces", "/api/v1/workspaces?shared=true", "")

	var list api.WorkspaceList
	if err := json.Unmarshal(body, &list); err != nil || code != http.StatusOK || len(list.Workspaces) != 0 {
		t.Errorf("a row GitHub no longer lets its grantee read: %d %s, want 200 and none", code, body)
	}
}

// A SHARED LIST PROVES ITS ROWS AGAIN UNTIL A PASS HEARS NO REFUSAL: one heard late in a
// pass may take away a yes a row earlier in the same pass stood on.
func TestASharedListProvesAgainUntilAPassHearsNoRefusal(t *testing.T) {
	t.Parallel()

	ws := sharedBackend(workspace.RoleViewer)
	for id, repo := range map[string]string{wsID(5): "acme/web", wsID(7): "acme/ops"} {
		ws.rows[id] = workspace.Workspace{ID: id, OwnerID: 1001, Owner: "octocat", Repository: repo,
			RepositoryID: int64(len(repo)), Name: repo, State: workspace.StateRunning}
		ws.sharing.shares[id] = []workspace.Share{{WorkspaceID: id, Kind: workspace.GranteePerson,
			GranteeID: 2002, GranteeLogin: "hubot", Role: workspace.RoleViewer, GrantedBy: "octocat"}}
	}

	// IN ID ORDER: acme/api, acme/web, acme/ops. The first pass refuses acme/ops; the second
	// refuses acme/web after acme/api was proved again; the third refuses acme/api.
	ws.sharing.repoAnswers = map[string][]error{"acme/api": {nil, nil, api.ErrNotProved},
		"acme/web": {nil, api.ErrNotProved}, "acme/ops": {api.ErrNotProved}}
	a := workspacesAPI(t, ws)

	code, body := send(t, a, hubot(t), http.MethodGet, "/api/v1/workspaces", "/api/v1/workspaces?shared=true", "")

	var list api.WorkspaceList
	if err := json.Unmarshal(body, &list); err != nil || code != http.StatusOK || len(list.Workspaces) != 0 {
		t.Errorf("a list whose rows were refused one a pass: %d %s, want 200 and none", code, body)
	}
}

// A SHOW PROVES ITS GRANTEE AGAIN ON THE QUESTION THEY WERE LET IN ON: a writer's for the
// writers share, never a reader's; a spent budget on that second proof answers as no
// workspace, never 429; and a session that ended while it was read is told so, as is one
// that ended while a list was.
func TestAShowProvesAgainOnTheSameQuestionAndAsksTheSessionLast(t *testing.T) {
	t.Parallel()

	ws := sharedBackend("")
	ws.sharing.shares[wsID(1)] = []workspace.Share{{WorkspaceID: wsID(1), Kind: workspace.GranteeWriters,
		Role: workspace.RoleViewer, GrantID: "w1"}}
	a := workspacesAPI(t, ws)

	if code, _, body := getAs(t, a, hubot(t), wsID(1)); code != http.StatusOK ||
		!slices.Equal(ws.sharing.proofs, []string{"write 2002", "write 2002"}) {
		t.Errorf("a writer's show: %d %s, the proofs %q, want two write proofs", code, body, ws.sharing.proofs)
	}

	ws.sharing.next = []error{nil, api.ErrTooManyProofs}
	if code, _, body := getAs(t, a, hubot(t), wsID(1)); code != http.StatusNotFound {
		t.Errorf("a show whose second proof found the budget spent: %d %s, want 404", code, body)
	}

	// A SESSION THAT ENDED WHILE ITS PROOF WAS ASKED, the proof refusing: told the session
	// ended, never the refusal.
	ended := hubot(t)
	ws.sharing.during = func(*fakeWorkspaces) { ended.End() }
	ws.sharing.next = []error{api.ErrNotProved}

	if code, _, body := getAs(t, a, ended, wsID(1)); code != http.StatusUnauthorized {
		t.Errorf("a show whose session ended while it was read: %d %s, want 401", code, body)
	}

	ws.sharing.next = nil

	ws.sharing.shares[wsID(1)] = []workspace.Share{{WorkspaceID: wsID(1), Kind: workspace.GranteePerson,
		GranteeID: 2002, GranteeLogin: "hubot", Role: workspace.RoleViewer}}
	listed := hubot(t)
	ws.sharing.during = func(*fakeWorkspaces) { listed.End() }

	if code, body := send(t, a, listed, http.MethodGet, "/api/v1/workspaces", "/api/v1/workspaces?shared=true",
		""); code != http.StatusUnauthorized {
		t.Errorf("a list whose session ended while it was read: %d %s, want 401", code, body)
	}
}

// A SHARED LIST ALWAYS PROVES ITS ROWS AGAIN: a list whose first look refused nothing still
// answers on its last proof, which GitHub may since have refused.
func TestASharedListAlwaysProvesItsRowsAgain(t *testing.T) {
	t.Parallel()

	ws := sharedBackend(workspace.RoleViewer)
	ws.sharing.next = []error{nil, api.ErrNotProved}
	a := workspacesAPI(t, ws)

	code, body := send(t, a, hubot(t), http.MethodGet, "/api/v1/workspaces", "/api/v1/workspaces?shared=true", "")

	var list api.WorkspaceList
	if err := json.Unmarshal(body, &list); err != nil || code != http.StatusOK || len(list.Workspaces) != 0 {
		t.Errorf("a list GitHub refused on its second look: %d %s, want 200 and none", code, body)
	}
}

// keepingBackend is a backend whose kept proofs are the test's to say.
type keepingBackend struct {
	*fakeWorkspaces

	kept []bool
}

func (k *keepingBackend) ProofKept(workspace.Workspace, int64, bool) bool {
	k.mu.Lock()
	defer k.mu.Unlock()

	answer := k.kept[0]
	k.kept = k.kept[1:]

	return answer
}

// A SHARED LIST IS HELD TO WHAT IS KEPT ONCE EVERY ROW WAS PROVED: a yes another request's
// refusal took away while the list passed sends it round again, and GitHub's answer then
// decides the row.
func TestASharedListIsHeldToWhatIsKept(t *testing.T) {
	t.Parallel()

	ws := sharedBackend(workspace.RoleViewer)
	ws.sharing.next = []error{nil, nil, api.ErrNotProved}
	a := workspacesAPI(t, &keepingBackend{fakeWorkspaces: ws, kept: []bool{false, true}})

	code, body := send(t, a, hubot(t), http.MethodGet, "/api/v1/workspaces", "/api/v1/workspaces?shared=true", "")

	var list api.WorkspaceList
	if err := json.Unmarshal(body, &list); err != nil || code != http.StatusOK || len(list.Workspaces) != 0 {
		t.Errorf("a list whose row's yes was taken away while it passed: %d %s, want 200 and none", code, body)
	}
}

// movingAgent is a backend whose guest, asked its agent's state, answers after the
// workspace moved to another compute.
type movingAgent struct{ *fakeWorkspaces }

func (m movingAgent) AgentState(_ context.Context, ws workspace.Workspace) api.AgentState {
	m.mu.Lock()
	row := m.rows[ws.ID]
	row.CurrentCompute = "c2"
	m.rows[ws.ID] = row
	m.mu.Unlock()

	return api.AgentState{Read: "read", Session: "up"}
}

// AN AGENT READ OF A COMPUTE THE WORKSPACE NO LONGER RUNS ON is not shown with it.
func TestAShowShowsNoAgentOfAComputeItLeft(t *testing.T) {
	t.Parallel()

	ws := sharedBackend(workspace.RoleViewer)
	a := workspacesAPI(t, movingAgent{ws})

	if code, got, body := getAs(t, a, hubot(t), wsID(1)); code != http.StatusOK || got.Agent != nil {
		t.Errorf("a show whose workspace moved while its guest was asked: %d %s, want no agent", code, body)
	}
}

// downgradingAgent is a backend whose guest, asked its agent's state, answers after the
// person's share was changed to a viewer's.
type downgradingAgent struct{ *fakeWorkspaces }

func (d downgradingAgent) AgentState(_ context.Context, ws workspace.Workspace) api.AgentState {
	d.mu.Lock()
	d.sharing.shares[ws.ID][0].Role = workspace.RoleViewer
	d.mu.Unlock()

	return api.AgentState{Read: "unknown", Why: "busy"}
}

// A SHOW ANSWERS THE ROLE ITS LAST READ FOUND: a collaborator made a viewer while the guest
// was asked is shown as a viewer.
func TestAShowAnswersTheRoleItsLastReadFound(t *testing.T) {
	t.Parallel()

	ws := sharedBackend(workspace.RoleCollaborator)
	ws.sharing.shares[wsID(1)][0].GrantID = "g1"
	a := workspacesAPI(t, downgradingAgent{ws})

	if code, got, body := getAs(t, a, hubot(t), wsID(1)); code != http.StatusOK || got.Role != "viewer" {
		t.Errorf("a collaborator made a viewer while the guest was asked: %d %s, want 200 as a viewer", code, body)
	}
}

// revokingAgent is a backend whose guest, asked its agent's state, answers after the
// workspace's shares were revoked.
type revokingAgent struct{ *fakeWorkspaces }

func (r revokingAgent) AgentState(_ context.Context, ws workspace.Workspace) api.AgentState {
	r.mu.Lock()
	r.sharing.shares[ws.ID] = nil
	r.mu.Unlock()

	return api.AgentState{Read: "unknown", Why: "busy"}
}

// A REFUSAL HEARD DURING A SHARED LIST MAY BE OF THE PERSON, on every repository: every row
// left is proved again, and one whose yes that refusal took away leaves too.
func TestASharedListProvesItsRowsAgainAfterARefusal(t *testing.T) {
	t.Parallel()

	ws := sharedBackend(workspace.RoleViewer)
	ws.rows[wsID(5)] = workspace.Workspace{ID: wsID(5), OwnerID: 1001, Owner: "octocat", Repository: "acme/web",
		RepositoryID: 9, Name: "web", State: workspace.StateRunning}
	ws.sharing.shares[wsID(5)] = []workspace.Share{{WorkspaceID: wsID(5), Kind: workspace.GranteePerson,
		GranteeID: 2002, GranteeLogin: "hubot", Role: workspace.RoleViewer, GrantedBy: "octocat"}}

	// GITHUB SAYS NO SUCH PERSON on acme/api, which takes away the yes acme/web was listed on.
	ws.sharing.repoAnswers = map[string][]error{"acme/web": {nil, api.ErrNotProved}, "acme/api": {api.ErrNotProved}}
	a := workspacesAPI(t, ws)

	code, body := send(t, a, hubot(t), http.MethodGet, "/api/v1/workspaces", "/api/v1/workspaces?shared=true", "")

	var list api.WorkspaceList
	if err := json.Unmarshal(body, &list); err != nil || code != http.StatusOK || len(list.Workspaces) != 0 {
		t.Errorf("a list after a refusal that took away acme/web's yes: %d %s, want 200 and none", code, body)
	}
}

// A SHARE REVOKED WHILE ITS GUEST IS ASKED ANSWERS NOTHING OF THE WORKSPACE: the grant that
// let the person see it is read again after the agent's state is.
func TestAShareRevokedWhileTheGuestIsAskedAnswersNothing(t *testing.T) {
	t.Parallel()

	ws := sharedBackend(workspace.RoleViewer)
	a := workspacesAPI(t, revokingAgent{ws})

	if code, _, body := getAs(t, a, hubot(t), wsID(1)); code != http.StatusNotFound {
		t.Errorf("a viewer whose share was revoked while the guest was asked: %d %s, want 404", code, body)
	}

	// THE OWNER is answered as ever.
	if code, _, body := getAs(t, a, person(t, ""), wsID(1)); code != http.StatusOK {
		t.Errorf("the owner's read: %d %s", code, body)
	}
}

// A REPOSITORY GITHUB REFUSES LATER IN A SHARED LIST TAKES ITS EARLIER ROWS OUT: a row proved
// on a kept yes is answered by GitHub's newer no about the same repository.
func TestASharedListKeepsNoRowOfARepositoryRefusedLater(t *testing.T) {
	t.Parallel()

	ws := sharedBackend(workspace.RoleViewer)
	ws.rows[wsID(4)] = workspace.Workspace{ID: wsID(4), OwnerID: 1001, Owner: "octocat", Repository: "acme/api",
		Name: "also-shared", State: workspace.StateRunning}
	ws.sharing.shares[wsID(4)] = []workspace.Share{{WorkspaceID: wsID(4), Kind: workspace.GranteePerson,
		GranteeID: 2002, GranteeLogin: "hubot", Role: workspace.RoleViewer, GrantedBy: "octocat"}}
	ws.sharing.next = []error{nil, api.ErrNotProved}

	// ANOTHER REPOSITORY'S ROW, PROVED, STANDS; one that ENDS while GitHub is asked leaves an
	// open list.
	ws.rows[wsID(5)] = workspace.Workspace{ID: wsID(5), OwnerID: 1001, Owner: "octocat", Repository: "acme/web",
		RepositoryID: 9, Name: "web", State: workspace.StateRunning}
	ws.sharing.shares[wsID(5)] = []workspace.Share{{WorkspaceID: wsID(5), Kind: workspace.GranteePerson,
		GranteeID: 2002, GranteeLogin: "hubot", Role: workspace.RoleViewer, GrantedBy: "octocat"}}
	ws.rows[wsID(6)] = workspace.Workspace{ID: wsID(6), OwnerID: 1001, Owner: "octocat", Repository: "acme/ops",
		RepositoryID: 10, Name: "ops", State: workspace.StateRunning}
	ws.sharing.shares[wsID(6)] = []workspace.Share{{WorkspaceID: wsID(6), Kind: workspace.GranteePerson,
		GranteeID: 2002, GranteeLogin: "hubot", Role: workspace.RoleViewer, GrantedBy: "octocat"}}
	ws.sharing.repoAnswers = map[string][]error{"acme/web": {nil}, "acme/ops": {nil}}
	ws.sharing.endsWhileAsked = wsID(6)
	a := workspacesAPI(t, ws)

	code, body := send(t, a, hubot(t), http.MethodGet, "/api/v1/workspaces", "/api/v1/workspaces?shared=true", "")

	var list api.WorkspaceList
	if err := json.Unmarshal(body, &list); err != nil || code != http.StatusOK || len(list.Workspaces) != 1 ||
		list.Workspaces[0].ID != wsID(5) {
		t.Errorf("a list whose acme/api GitHub refused at its second row and whose acme/ops ended: %d %s, want "+
			"only acme/web's", code, body)
	}
}

// A SHARE REVOKED, OR GRANTED AGAIN, OR A WORKSPACE THAT MOVED, WHILE GITHUB IS ASKED,
// GRANTS NOTHING: GitHub's yes was about a grant or a repository that is no longer the one.
func TestAShareChangedWhileGitHubIsAskedGrantsNothing(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		during func(f *fakeWorkspaces)
	}{
		{"revoked", func(f *fakeWorkspaces) { f.sharing.shares[wsID(1)] = nil }},
		{"granted again", func(f *fakeWorkspaces) { f.sharing.shares[wsID(1)][0].GrantID = "g2" }},
		{"moved", func(f *fakeWorkspaces) {
			row := f.rows[wsID(1)]
			row.RepositoryID++
			f.rows[wsID(1)] = row
		}},
	} {
		ws := sharedBackend(workspace.RoleViewer)
		ws.sharing.shares[wsID(1)][0].GrantID = "g1"
		a := workspacesAPI(t, ws)

		if code, _, body := getAs(t, a, hubot(t), wsID(1)); code != http.StatusOK {
			t.Fatalf("%s: the viewer's read before: %d %s", tc.name, code, body)
		}

		ws.sharing.during = tc.during
		if code, _, body := getAs(t, a, hubot(t), wsID(1)); code != http.StatusNotFound {
			t.Errorf("%s while GitHub was asked: %d %s, want 404", tc.name, code, body)
		}
	}
}

// WHAT IS THE OWNER'S OWN IS NOT A SHARE'S TO SEE: the conversation, the home, who asked a
// request and what was refused the owner are shown to the owner alone.
func TestAGranteeSeesNoneOfTheOwnersOwn(t *testing.T) {
	t.Parallel()

	ws := sharedBackend(workspace.RoleCollaborator)
	row := ws.rows[wsID(1)]
	row.Conversation, row.ConversationHome, row.RequestedBy = "11111111-2222-4333-8444-555555555555", "cephfs",
		"octocat"
	ws.rows[wsID(1)] = row
	a := workspacesAPI(t, ws)

	code, got, body := getAs(t, a, hubot(t), wsID(1))
	if code != http.StatusOK || got.Conversation != "" || got.ConversationInHome || got.RequestedBy != "" {
		t.Errorf("a collaborator's read shows the owner's own: %d %s", code, body)
	}

	code, got, body = getAs(t, a, person(t, ""), wsID(1))
	if code != http.StatusOK || got.Conversation == "" || !got.ConversationInHome || got.RequestedBy != "octocat" {
		t.Errorf("the owner's read hides their own: %d %s", code, body)
	}
}

// EVERY FIELD OF A WORKSPACE'S ANSWER IS EITHER SHOWN TO A GRANTEE OR THE OWNER'S ALONE,
// by name: a field added later fails here until it is placed on one side.
func TestEveryAnswerFieldIsPlacedForAGrantee(t *testing.T) {
	t.Parallel()

	shown := map[string]bool{"ID": true, "Name": true, "Repository": true, "Organisation": true, "Owner": true,
		"Golden": true, "State": true, "Storage": true, "Request": true, "RequestedAt": true, "Branch": true,
		"RemovalGuarded": true, "Ref": true, "Clone": true, "CheckoutBranch": true,
		"IdleWarnedAt": true, "CreatedAt": true, "UpdatedAt": true, "DestroyedAt": true, "Role": true,
		"Agent": true}
	hidden := map[string]bool{"RequestedBy": true, "ForkedFrom": true, "TokenRefusal": true,
		"SecretsRefusal": true, "RemovalRefusal": true, "CloneRefusal": true, "Conversation": true,
		"ConversationResumed": true, "ConversationInHome": true, "HomeUnsettled": true, "HomePersistRefusal": true,
		"Recovery": true,
		"Shares":   true}

	var full api.WorkspaceResponse
	v := reflect.ValueOf(&full).Elem()
	for i := range v.NumField() {
		switch f := v.Field(i); f.Kind() {
		case reflect.String:
			// EACH ITS OWN NAME, so a value copied into another field is seen.
			f.SetString(v.Type().Field(i).Name)
		case reflect.Bool:
			f.SetBool(true)
		case reflect.Slice:
			f.Set(reflect.MakeSlice(f.Type(), 1, 1))
		case reflect.Pointer:
			f.Set(reflect.New(f.Type().Elem()))
		default:
			t.Fatalf("field %s is a %s this test cannot fill", v.Type().Field(i).Name, f.Kind())
		}
	}

	got := reflect.ValueOf(api.GranteeResponse(&full))
	for i := range v.NumField() {
		name := v.Type().Field(i).Name
		isShown := !got.Field(i).IsZero()

		switch {
		case isShown && !reflect.DeepEqual(got.Field(i).Interface(), v.Field(i).Interface()):
			t.Errorf("field %s is shown as %v, not the owner's %v", name, got.Field(i).Interface(),
				v.Field(i).Interface())
		case !shown[name] && !hidden[name]:
			t.Errorf("field %s is placed neither shown to a grantee nor hidden from one", name)
		case shown[name] && !isShown:
			t.Errorf("field %s is meant for a grantee and is not shown", name)
		case hidden[name] && isShown:
			t.Errorf("field %s is the owner's alone and is shown to a grantee", name)
		}
	}
}

// A NAMED SHARE CARRIES A TERMINAL BEFORE THE WRITERS SHARE: revoking the writers leaves
// alone the terminal the owner gave this one person.
func TestANamedShareCarriesATerminalBeforeTheWriters(t *testing.T) {
	t.Parallel()

	ws := sharedBackend(workspace.RoleCollaborator)
	ws.sharing.shares[wsID(1)][0].GrantID = "g1"
	ws.sharing.shares[wsID(1)] = append(ws.sharing.shares[wsID(1)], workspace.Share{WorkspaceID: wsID(1),
		GrantID: "g2", Kind: workspace.GranteeWriters, Role: workspace.RoleCollaborator})

	access, refused := api.NewWorkspaceOps(ws).Attachable(t.Context(), hubot(t), wsID(1))
	if refused != nil || access.Via != workspace.GranteePerson || access.Version != "g1" {
		t.Errorf("a terminal on a named and a writers share: %+v, %+v, want the named share's", access, refused)
	}
}

// ONLY ITS OWNER REVOKES A SHARE: anyone else, a grantee too, is answered as about no
// workspace, since a revocation asks GitHub nothing to prove their sight first, and revokes
// nothing.
func TestOnlyItsOwnerRevokesAShare(t *testing.T) {
	t.Parallel()

	ws := sharedBackend(workspace.RoleCollaborator)
	a := workspacesAPI(t, ws)
	target := "/api/v1/workspaces/" + wsID(1) + "/shares"

	if code, body := send(t, a, hubot(t), http.MethodDelete, "/api/v1/workspaces/{id}/shares",
		target+"?login=hubot", ""); code != http.StatusNotFound {
		t.Errorf("a collaborator's revocation: %d %s, want 404", code, body)
	}

	if code, body := send(t, a, monalisa(t), http.MethodDelete, "/api/v1/workspaces/{id}/shares",
		target+"?writers=true", ""); code != http.StatusNotFound {
		t.Errorf("a stranger's revocation: %d %s, want 404", code, body)
	}

	if len(ws.sharing.unshared) != 0 || len(ws.sharing.shares[wsID(1)]) != 1 {
		t.Errorf("a refused revocation revoked: %v, %v", ws.sharing.unshared, ws.sharing.shares[wsID(1)])
	}
}
