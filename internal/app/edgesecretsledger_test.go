package app

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/webauth"
	"github.com/junioryono/billet/internal/workspacesecret"
)

// THE EDGE'S SECRETS ACT ON THE LEDGER AS ASKED: a listing of one scope only, an
// owner's reach replaced only from the reach it was proved against and as selected
// repositories, a refusal recorded in the audit, and the ledger's refusals worded
// without its packages' names.
func TestTheEdgesSecretsActOnTheLedger(t *testing.T) {
	t.Parallel()

	a, cfg, _ := secretsLedger(t)
	e := &edgeSecrets{cfg: cfg, a: a, proofs: &fakeProofs{}}
	by := "github octocat (1001)"

	mine := workspacesecret.Owner(42, 1001)
	api1 := alloc.SecretRepository{ID: 7777, Name: "Acme/API"}
	web := alloc.SecretRepository{ID: 8888, Name: "Acme/web"}

	s, err := e.Declare(t.Context(), alloc.DeclareSecretRequest{Scope: mine, ScopeName: "octocat",
		Target: workspacesecret.TargetEnv, Name: "MINE", Policy: alloc.PolicySelected,
		Repositories: []alloc.SecretRepository{api1}, By: by})
	if err != nil {
		t.Fatalf("Declare: %v", err)
	}

	if _, err := e.Declare(t.Context(), alloc.DeclareSecretRequest{Scope: workspacesecret.Owner(42, 2002),
		ScopeName: "hubot", Target: workspacesecret.TargetEnv, Name: "THEIRS", Policy: alloc.PolicySelected,
		Repositories: []alloc.SecretRepository{api1}, By: "github hubot (2002)"}); err != nil {
		t.Fatalf("Declare theirs: %v", err)
	}

	listed, err := e.List(t.Context(), mine, 10)
	if err != nil || len(listed) != 1 || listed[0].ID != s.ID {
		t.Errorf("a listing of one scope answered %+v, %v", listed, err)
	}

	after, reach, err := e.SetRepositories(t.Context(), s.ID, []alloc.SecretRepository{api1},
		[]alloc.SecretRepository{api1, web}, by)
	if err != nil || after.ID != s.ID || after.UpdatedBy != by || !slices.Equal(ids(reach), []int64{7777, 8888}) {
		t.Fatalf("SetRepositories: %+v, %v, %v, want the row and reach as the change left them", after, reach, err)
	}

	repos, err := e.Repositories(t.Context(), s.ID)
	if err != nil || !slices.Equal(ids(repos), []int64{7777, 8888}) {
		t.Errorf("the reach is %v, %v", repos, err)
	}

	// A REACH NARROWED SINCE IT WAS READ is never restored.
	if err := a.SetSecretRepositories(t.Context(), s.ID, alloc.PolicySelected, []alloc.SecretRepository{web},
		"operator"); err != nil {
		t.Fatalf("the operator's narrowing: %v", err)
	}

	_, _, err = e.SetRepositories(t.Context(), s.ID, []alloc.SecretRepository{api1, web},
		[]alloc.SecretRepository{api1, web}, by)
	if r, ok := errors.AsType[*api.Refusal](err); !ok || r.Status != http.StatusConflict {
		t.Errorf("a change proved against a reach that moved: %v, want 409", err)
	}

	if repos, err := e.Repositories(t.Context(), s.ID); err != nil || !slices.Equal(ids(repos), []int64{8888}) {
		t.Errorf("the narrowed reach became %v, %v", repos, err)
	}

	if err := e.RecordRefusal(t.Context(), mine, workspacesecret.TargetEnv, "MINE", by, "GitHub does not say"); err != nil {
		t.Fatalf("RecordRefusal: %v", err)
	}

	events, err := a.SecretEvents(t.Context(), &mine, 50)
	if err != nil {
		t.Fatalf("SecretEvents: %v", err)
	}

	if !slices.ContainsFunc(events, func(ev alloc.SecretEvent) bool {
		return ev.Kind == alloc.SecretEventRefuse && ev.Name == "MINE" && ev.Actor == by &&
			ev.Detail == "GitHub does not say"
	}) {
		t.Errorf("the refusal is not in the audit: %+v", events)
	}

	// THE LEDGER'S REFUSAL OF A NAME, in billet's words.
	_, err = e.Declare(t.Context(), alloc.DeclareSecretRequest{Scope: mine, ScopeName: "octocat",
		Target: workspacesecret.TargetEnv, Name: "LD_PRELOAD", Policy: alloc.PolicySelected,
		Repositories: []alloc.SecretRepository{api1}, By: by})
	if r, ok := errors.AsType[*api.Refusal](err); !ok || r.Status != http.StatusConflict ||
		strings.Contains(r.Message, "alloc:") || strings.Contains(r.Message, "workspacesecret:") ||
		!strings.Contains(r.Message, "reserved") {
		t.Errorf("a reserved name: %v, want 409 in billet's words", err)
	}

	for _, c := range []struct {
		err  error
		code int
	}{
		{fmt.Errorf("x: %w", alloc.ErrSecretValueMoved), http.StatusConflict},
		{fmt.Errorf("x: %w", alloc.ErrSecretReachMoved), http.StatusConflict},
		{fmt.Errorf("x: %w", alloc.ErrNoSealingKey), http.StatusServiceUnavailable},
	} {
		if r, ok := errors.AsType[*api.Refusal](secretError(c.err)); !ok || r.Status != c.code {
			t.Errorf("%v: %v, want %d", c.err, secretError(c.err), c.code)
		}
	}
}

func ids(repos []alloc.SecretRepository) []int64 {
	out := make([]int64, 0, len(repos))
	for _, r := range repos {
		out = append(out, r.ID)
	}

	return out
}

// THE EDGE THE CONTROL PLANE SERVES OFFERS WORKSPACE SECRETS wherever a target has a
// workspaces App: its API answers a person's listing through the proofs, never 501.
func TestTheServedEdgeOffersWorkspaceSecrets(t *testing.T) {
	githubForWorkspaces(t, "admin")
	a := bareAllocator(t)

	cfg := workspacesConfig(writeTestKey(t))
	cfg.Server.Edge = &config.EdgeConfig{Listen: "127.0.0.1:0", PublicURL: "http://127.0.0.1:7718"}

	opts, err := edgeOptions(cfg, a, Steering{}, func(string) string { return "" },
		slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("edgeOptions: %v", err)
	}

	g := webauth.NewGrant(t.Context(), webauth.Principal{Kind: webauth.KindGitHub, Issuer: "github",
		Subject: "octocat", SubjectID: "583231", SessionID: strings.Repeat("a", 32)},
		webauth.NewScope([]string{"acme"}, nil), time.Now().Add(time.Hour))
	t.Cleanup(g.End)

	req := httptest.NewRequestWithContext(webauth.WithGrant(t.Context(), g), http.MethodGet,
		"/api/v1/secrets?repository=acme/web", nil)
	rec := httptest.NewRecorder()
	opts.API.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"repository_admin":true`) {
		t.Errorf("a listing through the served edge: %d %s", rec.Code, rec.Body)
	}
}
