package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/workspacesecret"
)

// fakeProofs answers every proof with err and records what was asked.
type fakeProofs struct {
	err   error
	asked []string
}

func (f *fakeProofs) ResolveRef(_ context.Context, repository string) (github.RepositoryRef, error) {
	f.asked = append(f.asked, "resolve "+repository)

	return github.RepositoryRef{ID: 7777, OwnerID: 42, FullName: "Acme/API"}, f.err
}

func (f *fakeProofs) ProveAdmin(_ context.Context, ref github.RepositoryRef, user int64) error {
	f.asked = append(f.asked, fmt.Sprintf("admin %d %d %d %s", ref.ID, ref.OwnerID, user, ref.FullName))

	return f.err
}

func (f *fakeProofs) ProveWriter(_ context.Context, ref github.RepositoryRef, user int64) error {
	f.asked = append(f.asked, fmt.Sprintf("writer %d %d %d %s", ref.ID, ref.OwnerID, user, ref.FullName))

	return f.err
}

// GITHUB'S REFUSALS ARE THE API'S REFUSALS, a repository nothing here reaches is
// none, and everything else stays could-not-tell; a name that is not owner/name
// asks GitHub nothing.
func TestTheEdgesSecretProofsSayWhatGitHubSaid(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		err  error
		want error
	}{
		{fmt.Errorf("w: %w", github.ErrNotAdmin), api.ErrNotProved},
		{fmt.Errorf("w: %w", github.ErrNoWriteAccess), api.ErrNotProved},
		{fmt.Errorf("w: %w", github.ErrNotCovered), api.ErrNoRepository},
		{fmt.Errorf("w: %w", github.ErrOutsideTarget), api.ErrNoRepository},
		{fmt.Errorf("w: %w", ErrNoWorkspacesApp), api.ErrNoRepository},
	} {
		p := &fakeProofs{err: c.err}
		e := &edgeSecrets{proofs: p}
		r := api.SecretRepository{ID: 7777, OwnerID: 42, Name: "Acme/API"}

		if _, err := e.Resolve(t.Context(), "acme/api"); !errors.Is(err, c.want) {
			t.Errorf("resolve answered %v: %v, want %v", c.err, err, c.want)
		}

		if err := e.ProveAdmin(t.Context(), r, 1001); !errors.Is(err, c.want) {
			t.Errorf("admin answered %v: %v, want %v", c.err, err, c.want)
		}

		if err := e.ProveWriter(t.Context(), r, 1001); !errors.Is(err, c.want) {
			t.Errorf("writer answered %v: %v, want %v", c.err, err, c.want)
		}

		if got := p.asked[1]; got != "admin 7777 42 1001 Acme/API" {
			t.Errorf("the admin proof was asked %q", got)
		}
	}

	unknown := errors.New("GitHub did not answer")
	e := &edgeSecrets{proofs: &fakeProofs{err: unknown}}

	if err := e.ProveAdmin(t.Context(), api.SecretRepository{}, 1); !errors.Is(err, unknown) ||
		errors.Is(err, api.ErrNotProved) || errors.Is(err, api.ErrNoRepository) {
		t.Errorf("could-not-tell became %v", err)
	}

	p := &fakeProofs{}
	for _, name := range []string{"acme", "acme/api/x", "/api", "acme/"} {
		if _, err := (&edgeSecrets{proofs: p}).Resolve(t.Context(), name); !errors.Is(err, api.ErrNoRepository) {
			t.Errorf("resolve %q: %v, want ErrNoRepository", name, err)
		}
	}

	if len(p.asked) != 0 {
		t.Errorf("a name that is not owner/name asked GitHub: %v", p.asked)
	}
}

// AN EDGE WITH NO WORKSPACES APP OFFERS NO SECRETS, as an interface that is nil
// itself, never a nil pointer inside one.
func TestNoWorkspacesAppMeansNoEdgeSecrets(t *testing.T) {
	t.Parallel()

	a, cfg, _ := secretsLedger(t)

	if s := newEdgeSecrets(cfg, a); s != nil {
		t.Errorf("an edge with no workspaces App offers %#v", s)
	}
}

// A VALUE SET THROUGH THE EDGE IS SEALED THROUGH THE DEPLOYMENT'S RING and opens to
// its bytes; a deployment with no key names the command that makes one; and the
// ledger's refusals are worded without its packages' names.
func TestAValueSetThroughTheEdgeIsSealedAndRefusalsAreBilletsWords(t *testing.T) {
	t.Parallel()

	a, cfg, db := secretsLedger(t)

	if _, err := state.AdoptDeploymentID(cfg.Server.IdentityDir, kmsDeployment); err != nil {
		t.Fatalf("AdoptDeploymentID: %v", err)
	}

	e := &edgeSecrets{cfg: cfg, a: a, proofs: &fakeProofs{}}

	s, err := e.Declare(t.Context(), alloc.DeclareSecretRequest{Scope: secretScope, ScopeName: "Acme/API",
		Target: workspacesecret.TargetEnv, Name: "API_KEY", Policy: alloc.PolicySelected, By: "github octocat (1001)"})
	if err != nil {
		t.Fatalf("Declare: %v", err)
	}

	_, err = e.SetValue(t.Context(), s.ID, workspacesecret.NewValue([]byte("v")), "github octocat (1001)")
	if r, ok := errors.AsType[*api.Refusal](err); !ok || r.Status != http.StatusServiceUnavailable ||
		!strings.Contains(r.Message, "billet sealing key init") {
		t.Errorf("a value before any key: %v, want 503 naming `billet sealing key init`", err)
	}

	if _, _, _, err := MintSealingKey(t.Context(), a, cfg.Server.IdentityDir, kmsDeployment, "test"); err != nil {
		t.Fatalf("MintSealingKey: %v", err)
	}

	version, err := e.SetValue(t.Context(), s.ID, workspacesecret.NewValue([]byte("s3cret")), "github octocat (1001)")
	if err != nil || version != 1 {
		t.Fatalf("SetValue: %d, %v", version, err)
	}

	if got := openedValue(t, a, cfg, db, s.ID); got != "s3cret" {
		t.Errorf("the value opened to %q", got)
	}

	// A SEALED DECLARATION IS READ WHOLE through the one-statement read: its version,
	// its data key and when its value was written, as the ledger's own read has them.
	row, err := a.WorkspaceSecret(t.Context(), s.ID)
	if err != nil || row.Version != 1 || row.ValueState != alloc.SecretCurrent || row.ValueAt == "" {
		t.Fatalf("the sealed declaration is %+v, %v; want version 1, current, with its time", row, err)
	}

	if read, _, err := e.Get(t.Context(), s.ID); err != nil || read != row {
		t.Errorf("the edge read %+v, %v; want %+v", read, err, row)
	}

	_, err = e.Declare(t.Context(), alloc.DeclareSecretRequest{Scope: secretScope, ScopeName: "Acme/API",
		Target: workspacesecret.TargetEnv, Name: "API_KEY", Policy: alloc.PolicySelected, By: "github octocat (1001)"})
	if r, ok := errors.AsType[*api.Refusal](err); !ok || r.Status != http.StatusConflict ||
		strings.Contains(r.Message, "alloc:") || strings.Contains(r.Message, "workspacesecret:") || r.Message == "" {
		t.Errorf("a name declared twice: %v, want 409 in billet's words", err)
	}

	removed, err := e.Remove(t.Context(), s.ID, "github octocat (1001)")
	if err != nil || removed.RemovedAt == "" || removed.ValueState != alloc.SecretUnset ||
		removed.RemovedBy != "github octocat (1001)" {
		t.Fatalf("Remove: %+v, %v, want the row as the removal left it", removed, err)
	}

	if _, err := e.SetValue(t.Context(), s.ID, workspacesecret.NewValue([]byte("v")), "x"); !errors.Is(err,
		api.ErrNoSecret) {
		t.Errorf("a value for a removed declaration: %v, want ErrNoSecret", err)
	}

	if _, _, err := e.Get(t.Context(), strings.Repeat("e", 32)); !errors.Is(err, api.ErrNoSecret) {
		t.Errorf("an unknown declaration: %v, want ErrNoSecret", err)
	}
}

// openedValue opens a declaration's stored value through the deployment's ring.
func openedValue(t *testing.T, a *alloc.Allocator, cfg *config.Config, db *state.DB, id string) string {
	t.Helper()

	s, err := a.WorkspaceSecret(t.Context(), id)
	if err != nil {
		t.Fatalf("WorkspaceSecret: %v", err)
	}

	sealed, dataKeyID, _ := sealedRow(t, db, id)

	dk, err := a.ExistingDataKey(t.Context(), "workspace-secrets", s.Scope.SealingOwner())
	if err != nil || dk.ID != dataKeyID {
		t.Fatalf("the scope's data key %s, %v; the value names %s", dk.ID, err, dataKeyID)
	}

	v, err := SealingRing(t.Context(), cfg, kmsDeployment, a).OpenValue(t.Context(), dataKeyPlace(dk), dk.Wrapped,
		SecretValuePlace(s.ID, s.Scope, s.Target, s.Name, s.Version, dk.ID), sealed)
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	return string(v.Reveal())
}
