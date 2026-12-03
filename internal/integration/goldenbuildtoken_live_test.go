package integration

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/goldenspec"
)

// A GOLDEN BUILD'S TOKEN AND ITS READ OF A REPOSITORY'S DECLARATION, AGAINST GITHUB ITSELF
// (#518). Opt-in, on the same workspaces App TestLiveWorkspacesApp uses: it mints a build
// token and records what GitHub granted, reads the repository's .billet/golden.yaml at its
// default branch (resolving the ref to a whole commit by the sha media type), reads a ref the
// repository does not have, and proves a revoked build token is refused. It records rather
// than asserts what GitHub answers wherever the answer is the measurement, and asserts what
// billet decides from it.
//
//	BILLET_LIVE_WORKSPACES_REPO=billet-testbed/ws-proof-a \
//	BILLET_LIVE_WORKSPACES_APP_ID=... BILLET_LIVE_WORKSPACES_INSTALLATION_ID=... \
//	BILLET_LIVE_WORKSPACES_KEY=/path/to/key.pem \
//	go test -run '^TestLiveGoldenBuildToken$' -v ./internal/integration
func TestLiveGoldenBuildToken(t *testing.T) {
	repo := os.Getenv("BILLET_LIVE_WORKSPACES_REPO")
	if repo == "" {
		t.Skip("BILLET_LIVE_WORKSPACES_REPO is unset; this test needs a real workspaces App and is opt-in")
	}

	appID, err := strconv.ParseInt(os.Getenv("BILLET_LIVE_WORKSPACES_APP_ID"), 10, 64)
	if err != nil {
		t.Fatalf("BILLET_LIVE_WORKSPACES_APP_ID: %v", err)
	}

	installationID, err := strconv.ParseInt(os.Getenv("BILLET_LIVE_WORKSPACES_INSTALLATION_ID"), 10, 64)
	if err != nil {
		t.Fatalf("BILLET_LIVE_WORKSPACES_INSTALLATION_ID: %v", err)
	}

	key, err := github.ReadPrivateKeyFile(os.Getenv("BILLET_LIVE_WORKSPACES_KEY"))
	if err != nil {
		t.Fatalf("read the workspaces App key: %v", err)
	}

	owner, _, ok := config.SplitRepository(repo)
	if !ok {
		t.Fatalf("BILLET_LIVE_WORKSPACES_REPO %q is not owner/name", repo)
	}

	ctx := t.Context()
	w := github.NewWorkspaceTokensAt("", github.OrganizationTarget(owner), appID, installationID, key)

	// THE DECLARATION AT THE DEFAULT BRANCH, read first for the whole commit the write probe
	// names.
	file, err := w.ReadGoldenFile(ctx, repo, "", goldenspec.Path)
	if err != nil {
		t.Fatalf("ReadGoldenFile at the default branch: %v", err)
	}

	t.Logf("MEASURED: the default branch resolved to commit %s, and %s is found %t (%d bytes)", file.Commit,
		goldenspec.Path, file.Found, len(file.Raw))

	if len(file.Commit) != 40 {
		t.Fatalf("the default branch resolved to %q, which is no whole commit", file.Commit)
	}

	if file.Found {
		if _, err := goldenspec.Parse(file.Raw); err != nil {
			t.Logf("MEASURED: the repository's declaration does not parse: %v", err)
		}
	} else {
		t.Logf("NOT MEASURED: %s holds no %s, so GitHub's encoding of a found file is held only offline", repo,
			goldenspec.Path)
	}

	// THE BUILD TOKEN: GitHub's grant, recorded, and billet's check of it, asserted.
	tok, err := w.MintBuildToken(ctx, repo)
	if err != nil {
		t.Fatalf("MintBuildToken: %v", err)
	}

	revoked := false

	defer func() {
		if !revoked {
			if err := w.Revoke(context.WithoutCancel(ctx), tok); err != nil {
				t.Errorf("revoke the build token: %v", err)
			}
		}
	}()

	t.Logf("MEASURED %s: a build token for %s (id %d) granted %v, expiring in %s", time.Now().UTC().Format(time.DateOnly),
		tok.Repository, tok.RepositoryID, tok.Permissions(), time.Until(tok.ExpiresAt()).Round(time.Minute))

	if tok.Permissions()["contents"] != "read" {
		t.Errorf("the build token grants contents %q, want read", tok.Permissions()["contents"])
	}

	// A WRITE WITH IT IS REFUSED: a ref at a commit the repository has, which a token that may
	// write would create.
	probe := "refs/heads/billet-build-token-probe-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	status := apiStatus(t, http.MethodPost, "https://api.github.com/repos/"+repo+"/git/refs", tok.Bearer(),
		`{"ref":"`+probe+`","sha":"`+file.Commit+`"}`)
	t.Logf("MEASURED: creating a ref with the build token answered %d", status)

	if status != http.StatusForbidden {
		t.Errorf("creating a ref with a build token answered %d, want 403", status)
	}

	// A TOKEN THAT COULD WRITE LEAVES NOTHING BEHIND: the ref it made is removed with it.
	if status == http.StatusCreated {
		gone := apiStatus(t, http.MethodDelete, "https://api.github.com/repos/"+repo+"/git/"+probe, tok.Bearer(), "")
		t.Logf("MEASURED: removing the probe's ref answered %d", gone)
	}

	if err := w.Revoke(ctx, tok); err != nil {
		t.Fatalf("revoke the build token: %v", err)
	}

	revoked = true

	status = apiStatus(t, http.MethodGet, "https://api.github.com/repos/"+repo, tok.Bearer(), "")
	t.Logf("MEASURED: the revoked build token reading the repository answered %d", status)

	if status != http.StatusUnauthorized {
		t.Errorf("a revoked build token read the repository with %d, want 401", status)
	}

	// A BRANCH OR TAG THE REPOSITORY DOES NOT HAVE.
	_, err = w.ReadGoldenFile(ctx, repo, "billet-no-such-ref-"+strconv.FormatInt(time.Now().UnixNano(), 36), goldenspec.Path)
	t.Logf("MEASURED: a ref the repository does not have answered %v", err)

	if !errors.Is(err, github.ErrRefNotFound) {
		t.Errorf("a missing ref read %v, want ErrRefNotFound", err)
	}
}

// apiStatus is the status GitHub's REST API answers a request with a bearer.
func apiStatus(t *testing.T, method, url, bearer, body string) int {
	t.Helper()

	var reader io.Reader = http.NoBody
	if body != "" {
		reader = strings.NewReader(body)
	}

	req, err := http.NewRequestWithContext(t.Context(), method, url, reader)
	if err != nil {
		t.Fatalf("build a request: %v", err)
	}

	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Accept", "application/vnd.github+json")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()

	return resp.StatusCode
}
