package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/webauth"
	"github.com/junioryono/billet/internal/workspace"
)

// backend is the API's workspaces, as the tools reach them: two people's rows, and
// a Get that can be made to wait for its context.
type backend struct {
	mu      sync.Mutex
	rows    []workspace.Workspace
	block   chan struct{}
	blocked chan struct{}
	removed []string
	// unread, when set, is every checkout read failing.
	unread bool
}

func (b *backend) Checkout(context.Context, workspace.Workspace) (api.Checkout, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.unread {
		return api.Checkout{}, errors.New("the guest did not answer")
	}

	return api.Checkout{}, nil
}

func (b *backend) OfOwner(_ context.Context, id int64, _ bool, _ int) ([]workspace.Workspace, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []workspace.Workspace
	for i := range b.rows {
		if b.rows[i].OwnerID == id {
			out = append(out, b.rows[i])
		}
	}

	return out, nil
}

func (b *backend) Get(ctx context.Context, id string) (workspace.Workspace, error) {
	if b.block != nil {
		b.blocked <- struct{}{}
		select {
		case <-ctx.Done():
			return workspace.Workspace{}, ctx.Err()
		case <-b.block:
		}
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	for i := range b.rows {
		if b.rows[i].ID == id {
			return b.rows[i], nil
		}
	}

	return workspace.Workspace{}, api.ErrNoWorkspace
}

func (b *backend) Create(_ context.Context, o api.WorkspaceOwner, repo, name, _, ref, resume string, _ bool,
) (workspace.Workspace, error) {
	return workspace.Workspace{ID: strings.Repeat("c", 32), OwnerID: o.ID, Owner: o.Login, Repository: repo, Name: name,
		State: workspace.StateCreating, Ref: ref, Clone: workspace.ClonePending, Conversation: resume,
		ConversationResumed: resume != ""}, nil
}

func (b *backend) SetCheckoutBranch(context.Context, string, string) error { return nil }

func (b *backend) Fork(context.Context, api.WorkspaceOwner, string, string, string) (workspace.Workspace, error) {
	return workspace.Workspace{}, &api.Refusal{Status: http.StatusConflict, Code: api.CodeConflict,
		Message: "workspace is suspended, which does not take a fork"}
}

func (b *backend) Resume(context.Context, string, string) error { return nil }

func (b *backend) Request(_ context.Context, id string, req workspace.Request, _ string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if req == workspace.RequestDestroy {
		b.removed = append(b.removed, id)
	}

	return nil
}

func (b *backend) Remove(ctx context.Context, id, by string, _ bool) error {
	return b.Request(ctx, id, workspace.RequestDestroy, by)
}

var (
	mine   = strings.Repeat("1", 32)
	theirs = strings.Repeat("2", 32)
)

func newBackend() *backend {
	return &backend{rows: []workspace.Workspace{
		{ID: mine, OwnerID: 1001, Owner: "octocat", Repository: "acme/api", Name: "mine", State: workspace.StateRunning},
		{ID: theirs, OwnerID: 2002, Owner: "hubot", Repository: "acme/api", Name: "theirs", State: workspace.StateRunning},
	}}
}

// grants is the people the stand-in edge authenticates, by the X-Person header.
type grants map[string]*webauth.Grant

// edge stands in for the edge's authentication: the request's grant in its
// context, bound to it, as internal/edge does.
func edge(t *testing.T, h http.Handler, people grants) *httptest.Server {
	t.Helper()

	return stand(t, h, people, true)
}

// stand is the stand-in, binding the request's context to its grant or not: a
// test of what the tools bind themselves leaves it unbound.
func stand(t *testing.T, h http.Handler, people grants, bind bool) *httptest.Server {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g, ok := people[r.Header.Get("X-Person")]
		if !ok {
			http.Error(w, "unauthenticated", http.StatusUnauthorized)

			return
		}
		ctx := r.Context()
		if bind {
			var cancel context.CancelFunc
			ctx, cancel = g.Bind(ctx)
			defer cancel()
		}
		h.ServeHTTP(w, r.WithContext(webauth.WithGrant(ctx, g)))
	}))
	t.Cleanup(srv.Close)

	return srv
}

func token(t *testing.T, id string) *webauth.Grant {
	t.Helper()

	g := webauth.NewTokenGrant(t.Context(), webauth.Principal{Kind: webauth.KindGitHub, Issuer: "github",
		Subject: "p" + id, SubjectID: id, TokenID: strings.Repeat("a", 31) + id[:1]},
		"https://billet.example.com/mcp", []string{webauth.ScopeWorkspaces}, time.Now().Add(time.Hour))
	t.Cleanup(g.End)

	return g
}

// headers sets fixed headers on every request a client makes.
type headers struct {
	set  map[string]string
	host string
	seen *sync.Map
}

func (h headers) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for k, v := range h.set {
		r.Header.Set(k, v)
	}
	if h.host != "" {
		r.Host = h.host
	}
	resp, err := http.DefaultTransport.RoundTrip(r)
	if err == nil && h.seen != nil && resp.Header.Get("Mcp-Session-Id") != "" {
		h.seen.Store("session", resp.Header.Get("Mcp-Session-Id"))
	}

	return resp, err
}

// session is an MCP client of srv as person.
func session(t *testing.T, srv *httptest.Server, person, host string, seen *sync.Map) *sdk.ClientSession {
	t.Helper()

	c := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "1"}, nil)
	cs, err := c.Connect(t.Context(), &sdk.StreamableClientTransport{Endpoint: srv.URL + "/mcp", MaxRetries: -1,
		DisableStandaloneSSE: true, HTTPClient: &http.Client{Transport: headers{set: map[string]string{"X-Person": person},
			host: host, seen: seen}}}, nil)
	if err != nil {
		t.Fatalf("connect as %s: %v", person, err)
	}
	t.Cleanup(func() { _ = cs.Close() })

	return cs
}

func call(t *testing.T, cs *sdk.ClientSession, name string, args map[string]any) *sdk.CallToolResult {
	t.Helper()

	res, err := cs.CallTool(t.Context(), &sdk.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: a protocol error: %v", name, err)
	}

	return res
}

func structured(t *testing.T, res *sdk.CallToolResult, into any) {
	t.Helper()

	body, err := json.Marshal(res.StructuredContent)
	if err != nil || json.Unmarshal(body, into) != nil {
		t.Fatalf("the result's structured content is %v", res.StructuredContent)
	}
}

// THE TOOLS ARE THE TABLE'S, EACH SAYING WHAT IT DOES TO THE WORLD: the reads are
// read-only, and removing is the one destructive tool.
func TestTheToolsSayWhatTheyDo(t *testing.T) {
	t.Parallel()

	srv := edge(t, Handler(api.NewWorkspaceOps(newBackend()), api.NewScheduleOps(nil, time.Now), "test"), grants{"me": token(t, "1001")})
	cs := session(t, srv, "me", "", nil)

	list, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}

	got := map[string]*sdk.Tool{}
	for _, tool := range list.Tools {
		got[tool.Name] = tool
	}
	readOnly := map[string]bool{"list_workspaces": true, "get_workspace": true, "list_schedules": true,
		"get_schedule": true, "list_schedule_runs": true, "get_schedule_run": true}
	destructives := map[string]bool{"remove_workspace": true, "delete_schedule": true, "create_schedule": true,
		"update_schedule": true}

	for _, name := range []string{"list_workspaces", "get_workspace", "create_workspace", "fork_workspace",
		"suspend_workspace", "resume_workspace", "remove_workspace", "list_schedules", "get_schedule",
		"create_schedule", "update_schedule", "run_schedule_now", "delete_schedule", "list_schedule_runs",
		"get_schedule_run"} {
		tool, ok := got[name]
		if !ok || tool.Annotations == nil || tool.InputSchema == nil {
			t.Fatalf("tool %s is %+v", name, tool)
		}
		destructive := tool.Annotations.DestructiveHint != nil && *tool.Annotations.DestructiveHint
		if tool.Annotations.ReadOnlyHint != readOnly[name] || destructive != destructives[name] {
			t.Errorf("%s says read-only %v, destructive %v", name, tool.Annotations.ReadOnlyHint, destructive)
		}
	}
	if len(got) != 15 {
		t.Errorf("%d tools are listed", len(got))
	}
}

// EACH CALL ACTS FOR ITS OWN REQUEST'S PERSON: two people's clients at once each
// see their own workspace and never the other's, and no MCP session is issued.
func TestEachCallActsForItsOwnPerson(t *testing.T) {
	t.Parallel()

	b := newBackend()
	srv := edge(t, Handler(api.NewWorkspaceOps(b), api.NewScheduleOps(nil, time.Now), "test"), grants{"me": token(t, "1001"), "them": token(t, "2002")})

	var seen sync.Map
	me, them := session(t, srv, "me", "", &seen), session(t, srv, "them", "", &seen)

	var wg sync.WaitGroup
	for range 10 {
		for who, cs := range map[string]*sdk.ClientSession{mine: me, theirs: them} {
			wg.Go(func() {
				var list api.WorkspaceList
				structured(t, call(t, cs, "list_workspaces", nil), &list)
				if len(list.Workspaces) != 1 || list.Workspaces[0].ID != who {
					t.Errorf("a list for %s answered %+v", who, list.Workspaces)
				}
			})
		}
	}
	wg.Wait()

	if res := call(t, me, "get_workspace", map[string]any{"id": theirs}); !res.IsError ||
		!strings.Contains(textOf(res), "no such workspace") {
		t.Errorf("another's workspace: %+v", res)
	}
	if res := call(t, me, "remove_workspace", map[string]any{"id": theirs}); !res.IsError || len(b.removed) != 0 {
		t.Errorf("removing another's workspace: %+v, removed %v", res, b.removed)
	}
	if res := call(t, me, "remove_workspace", map[string]any{"id": mine}); res.IsError || len(b.removed) != 1 {
		t.Errorf("removing my own: %+v, removed %v", res, b.removed)
	}

	var created api.WorkspaceResponse
	structured(t, call(t, me, "create_workspace", map[string]any{"repository": "acme/api", "name": "new-one",
		"ref": "release/1"}), &created)
	if created.Owner != "p1001" || created.Name != "new-one" || created.Ref != "release/1" || created.Clone != "pending" {
		t.Errorf("a create made %+v", created)
	}

	// AN EMPTY RESUME IS REFUSED, never a new conversation (#1037).
	if res := call(t, me, "create_workspace", map[string]any{"repository": "acme/api", "name": "empty",
		"resume": ""}); !res.IsError {
		t.Errorf("a create with an empty resume answered %+v", res)
	}

	if _, ok := seen.Load("session"); ok {
		t.Error("the endpoint issued an MCP session; every call must stand on its own grant")
	}
}

// A REFUSAL IS THE TOOL'S ERROR, IN BILLET'S WORDS, NOT A PROTOCOL ERROR.
func TestARefusalIsTheToolsError(t *testing.T) {
	t.Parallel()

	srv := edge(t, Handler(api.NewWorkspaceOps(newBackend()), api.NewScheduleOps(nil, time.Now), "test"), grants{"me": token(t, "1001")})
	res := call(t, session(t, srv, "me", "", nil), "fork_workspace", map[string]any{"id": mine, "name": "copy"})
	if !res.IsError || !strings.Contains(textOf(res), "conflict: workspace is suspended") {
		t.Errorf("a refused fork: %+v", res)
	}
}

// A GRANT THAT ENDS ENDS THE CALL IT AUTHORISED: a revoked token's tool call does
// not run on, whatever the SDK does with the request's context, since the tool
// binds its own call to the grant.
func TestAnEndedGrantEndsItsCall(t *testing.T) {
	t.Parallel()

	b := newBackend()
	b.block, b.blocked = make(chan struct{}), make(chan struct{}, 1)
	g := token(t, "1001")
	srv := stand(t, Handler(api.NewWorkspaceOps(b), api.NewScheduleOps(nil, time.Now), "test"), grants{"me": g}, false)
	cs := session(t, srv, "me", "", nil)

	done := make(chan *sdk.CallToolResult, 1)
	go func() {
		// AN ERROR IS AN ENDED CALL TOO: what is checked is that it ends.
		res, err := cs.CallTool(t.Context(), &sdk.CallToolParams{Name: "get_workspace",
			Arguments: map[string]any{"id": mine}})
		if err != nil {
			res = &sdk.CallToolResult{IsError: true}
		}
		done <- res
	}()

	<-b.blocked
	g.End()

	timer := time.NewTimer(30 * time.Second)
	defer timer.Stop()
	select {
	case res := <-done:
		if res != nil && !res.IsError {
			t.Errorf("a call whose grant ended answered %+v", res)
		}
	case <-timer.C:
		// RELEASED BEFORE FAILING, or the blocked call holds the server's close.
		close(b.block)
		t.Fatal("a call whose grant ended is still running")
	}
}

// A PUBLIC HOST ON A LOOPBACK LISTENER IS SERVED: the edge behind a TLS proxy on its
// own host sees every request so, and the SDK's own check would refuse them all.
func TestAPublicHostOnALoopbackListenerIsServed(t *testing.T) {
	t.Parallel()

	srv := edge(t, Handler(api.NewWorkspaceOps(newBackend()), api.NewScheduleOps(nil, time.Now), "test"), grants{"me": token(t, "1001")})
	cs := session(t, srv, "me", "billet.example.com", nil)
	if res := call(t, cs, "list_workspaces", nil); res.IsError {
		t.Errorf("a request with a public Host: %+v", res)
	}
}

func textOf(res *sdk.CallToolResult) string {
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*sdk.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}

	return b.String()
}

// REMOVE PASSES DISCARD ON: refused while the checkout cannot be read, and removed
// when told to discard.
func TestRemovePassesDiscardOn(t *testing.T) {
	t.Parallel()

	b := newBackend()
	b.unread = true
	srv := edge(t, Handler(api.NewWorkspaceOps(b), api.NewScheduleOps(nil, time.Now), "test"), grants{"me": token(t, "1001")})
	me := session(t, srv, "me", "", nil)

	if res := call(t, me, "remove_workspace", map[string]any{"id": mine}); !res.IsError || len(b.removed) != 0 {
		t.Fatalf("a removal of an unreadable checkout: %+v, removed %v", res, b.removed)
	}
	if res := call(t, me, "remove_workspace", map[string]any{"id": mine, "discard": true}); res.IsError ||
		len(b.removed) != 1 {
		t.Errorf("a discarding removal: %+v, removed %v", res, b.removed)
	}
}

// A SCHEDULE'S EVERY-PERMISSION MODE IS NEVER SET THROUGH MCP (#1321): a tool call may be an
// agent's own, so create_schedule and update_schedule refuse bypassPermissions before they act,
// and pass any other mode on to the schedule's own rules.
func TestMCPNeverSetsAScheduleToBypassPermissions(t *testing.T) {
	t.Parallel()

	srv := edge(t, Handler(api.NewWorkspaceOps(newBackend()), api.NewScheduleOps(nil, time.Now), "test"),
		grants{"me": token(t, "1001")})
	cs := session(t, srv, "me", "", nil)

	for name, c := range map[string]struct {
		tool    string
		args    map[string]any
		refused bool
	}{
		"a new schedule": {"create_schedule", map[string]any{"name": "nightly", "repository": "acme/web",
			"rule": map[string]any{"interval": 1, "unit": "day", "at": "9:00AM"}, "prompt": "Fix it.", "permission_mode": "bypassPermissions"}, true},
		"a changed schedule": {"update_schedule", map[string]any{"id": strings.Repeat("a", 32),
			"edit": map[string]any{"permission_mode": "bypassPermissions"}}, true},
		"another mode": {"create_schedule", map[string]any{"name": "nightly", "repository": "acme/web",
			"rule": map[string]any{"interval": 1, "unit": "day", "at": "9:00AM"}, "prompt": "Fix it.", "permission_mode": "acceptEdits"}, false},
	} {
		res := call(t, cs, c.tool, c.args)

		if got := strings.Contains(textOf(res), "never through MCP"); !res.IsError || got != c.refused {
			t.Errorf("%s: %s answered %q (error %t), want refused for its mode %t", name, c.tool, textOf(res),
				res.IsError, c.refused)
		}
	}
}
