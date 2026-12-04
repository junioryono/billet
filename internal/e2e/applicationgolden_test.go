package e2e

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/goldenspec"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/provider/simulated"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

const (
	e2eAppCommit = "0123456789abcdef0123456789abcdef01234567"
	e2eAppYAML   = "version: 1\ncompose: {files: [compose.yaml], project: app}\n" +
		"services:\n  db: {class: warm, health: compose}\n"
)

// buildTokenAccess is the suite's write access that also records every build token it mints
// and every one it revokes, and whose repository declares an application.
type buildTokenAccess struct {
	grantedWriteAccess

	mu      sync.Mutex
	minted  []string
	revoked []string
}

func (a *buildTokenAccess) MintBuildToken(_ context.Context, repository string) (github.RepositoryToken, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	bearer := "ghs_e2e-build-" + strconv.FormatInt(minted.Add(1), 10)
	a.minted = append(a.minted, bearer)

	return github.NewRepositoryToken(bearer, time.Now().Add(time.Hour), 7777, repository), nil
}

func (a *buildTokenAccess) Revoke(_ context.Context, tok github.RepositoryToken) error {
	a.mu.Lock()
	defer a.mu.Unlock()

	a.revoked = append(a.revoked, tok.Bearer())

	return nil
}

// ReadGoldenFile finds the application's declaration at the default branch.
func (*buildTokenAccess) ReadGoldenFile(context.Context, string, string) (github.GoldenFile, error) {
	return github.GoldenFile{RepositoryID: 7777, Repository: "acme/test", Commit: e2eAppCommit,
		Raw: []byte(e2eAppYAML), Found: true}, nil
}

func (a *buildTokenAccess) tokens() ([]string, []string) {
	a.mu.Lock()
	defer a.mu.Unlock()

	return slices.Clone(a.minted), slices.Clone(a.revoked)
}

// applicationBuild records a golden of acme/test that declares an application, past
// admission, which still refuses one until a guest brings a stack up.
func applicationBuild(t *testing.T, s *stack) workspace.Golden {
	t.Helper()

	spec, err := goldenspec.Parse([]byte(e2eAppYAML))
	if err != nil {
		t.Fatal(err)
	}

	encoded, err := spec.Encode()
	if err != nil {
		t.Fatal(err)
	}

	g, _, err := s.alloc.RequestGoldenBuild(t.Context(), alloc.GoldenBuildRequest{
		Scope: "acme/test", RepositoryID: 7777, Image: workspaceImage, VCPU: workspaceVCPU, Memory: workspaceMemory,
		RequestedBy: "e2e", Application: string(encoded), ApplicationCommit: e2eAppCommit,
		ApplicationDigest: goldenspec.FileDigest([]byte(e2eAppYAML)),
	})
	if err != nil {
		t.Fatalf("RequestGoldenBuild: %v", err)
	}

	return g
}

// awaitGoldenState waits until a golden reaches one of states, and answers it.
func awaitGoldenState(t *testing.T, s *stack, id string, states ...workspace.GoldenState) workspace.Golden {
	t.Helper()

	var g workspace.Golden

	waitUntil(t, "golden "+id+" to settle", func() bool {
		var err error

		g, err = s.alloc.Golden(t.Context(), id)
		if err != nil {
			t.Fatalf("read golden: %v", err)
		}

		return slices.Contains(states, g.State)
	})

	return g
}

// AN APPLICATION'S GOLDEN IS BUILT THROUGH THE WHOLE WIRE (#518): the controller launches it
// naming its application, the plane carries its token on the build's poll to the node, whose
// backend records it before its guest takes it, and once the guest is at its hold claiming
// that application the controller revokes every token it minted and the node takes a capture
// that clears them; then it is published. Over the real plane, node client and node runtime.
func TestAnApplicationsGoldenIsBuiltThroughTheWholeWire(t *testing.T) {
	host := simulated.NewHost()
	gate := &gatedProvider{}
	access := &buildTokenAccess{}

	// WHAT WAS TRUE AS THE CAPTURE WAS ADMITTED: every token minted already revoked, and the
	// capture clearing exactly those, each as revoked.
	var (
		atCapture sync.Mutex
		captures  int
		problems  []string
	)

	host.OnCaptureApplication(func(cleared []provider.ClearedToken) {
		minted, revoked := access.tokens()

		atCapture.Lock()
		defer atCapture.Unlock()

		captures++

		if len(minted) == 0 {
			problems = append(problems, "captured with no token ever minted")
		}

		var want []provider.ClearedToken

		for _, bearer := range minted {
			if !slices.Contains(revoked, bearer) {
				problems = append(problems, "captured while "+bearer+" was live")
			}

			want = append(want, provider.ClearedToken{Fingerprint: agentauth.TokenFingerprint(bearer), Revoked: true})
		}

		if !slices.Equal(cleared, want) {
			problems = append(problems, "the capture cleared other than every token minted")
		}
	})

	s := newStack(t, append(workspaceStackOpts(host, gate), withWriteAccess(access))...)
	stop := s.run(t)
	defer stop()

	g := applicationBuild(t, s)

	got := awaitGoldenState(t, s, g.ID, workspace.GoldenPublished, workspace.GoldenFailed)
	if got.State != workspace.GoldenPublished {
		t.Fatalf("the application's golden is %s (%q), want published", got.State, got.Detail)
	}

	atCapture.Lock()
	defer atCapture.Unlock()

	if captures == 0 || len(problems) != 0 {
		t.Errorf("%d captures admitted: %v", captures, problems)
	}
}

// EITHER LAYER ALONE KEEPS AN APPLICATION'S GOLDEN FROM BEING BUILT OF ITS IMAGE ALONE (#518):
// admission refuses a declaration that reads, recording nothing; and a golden recorded past
// admission whose guest predates the claim (its hold answers held, claiming nothing) fails at
// its hold, never captured, through the real node, which reads that as unfit for its claim.
func TestEitherLayerAloneRefusesAnApplicationOfItsImageAlone(t *testing.T) {
	host := simulated.NewHost()
	gate := &gatedProvider{}
	access := &buildTokenAccess{}

	s := newStack(t, append(workspaceStackOpts(host, gate), withWriteAccess(access))...)
	stop := s.run(t)
	defer stop()

	// ADMISSION ALONE.
	_, err := s.scheduler.Workspaces().BuildGolden(t.Context(), alloc.GoldenBuildRequest{
		Scope: "acme/test", Image: workspaceImage, VCPU: workspaceVCPU, Memory: workspaceMemory, RequestedBy: "e2e",
	}, workspacectl.DeclarationRead{})
	if !errors.Is(err, workspacectl.ErrApplicationUnbuilt) {
		t.Fatalf("admission of a declaration that reads: %v, want ErrApplicationUnbuilt", err)
	}

	if goldens, err := s.alloc.Goldens(t.Context(), true, 0); err != nil || len(goldens) != 0 {
		t.Fatalf("admission's refusal recorded %d goldens (%v)", len(goldens), err)
	}

	// THE HOLD ALONE, admission bypassed.
	host.ScriptOlderBuildGuest(true)

	g := applicationBuild(t, s)

	got := awaitGoldenState(t, s, g.ID, workspace.GoldenPublished, workspace.GoldenFailed)
	if got.State != workspace.GoldenFailed ||
		!strings.Contains(got.Detail, "refused at its hold: "+nodeapi.UnfitClaim) {
		t.Fatalf("a golden whose guest claims nothing is %s (%q), want failed for its claim", got.State, got.Detail)
	}

	if got.Evidence.Disk != "" {
		t.Errorf("a golden whose guest claimed nothing was captured: %+v", got.Evidence)
	}
}
