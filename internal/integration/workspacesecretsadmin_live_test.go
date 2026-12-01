package integration_test

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/github"
)

// WHAT PROVES SOMEONE AN ADMIN OF A SCOPE, THROUGH THE WORKSPACES APP'S OWN
// PERMISSIONS, MEASURED (#1008's first step).
//
// A workspace secret's writer can run code in every workspace that receives it, so a
// repository's or an organisation's secrets are declared only by someone the control
// plane proves is an admin there. The workspaces App holds `metadata: read`,
// `contents: write` and `pull_requests: write` and nothing else (#512), and #512
// measured only what `metadata: read` answers about write access. This asks GitHub,
// with an installation token holding `metadata: read` alone (the token every proof
// reads with), each read that could prove an admin, and records every answer.
//
// IT RECORDS, IT DOES NOT ASSERT what GitHub answers: a fake would answer what
// billet's author expects, which is the thing being measured. It asserts only its own
// controls: the token holds exactly `metadata: read`, and the organisation's owner is
// answered `admin` on the repository. It uses the same variables as
// TestLiveWorkspacesApp, of which it needs only these:
//
//	BILLET_LIVE_WORKSPACES_APP_ID=123 \
//	BILLET_LIVE_WORKSPACES_INSTALLATION_ID=456 \
//	BILLET_LIVE_WORKSPACES_KEY=/path/to/workspaces-app-private-key.pem \
//	BILLET_LIVE_WORKSPACES_REPO=owner/a \
//	BILLET_LIVE_WORKSPACES_WRITER=the-organisations-owner \
//	BILLET_LIVE_REPORT_DIR=/tmp/billet-secrets-admin \
//	go test ./internal/integration/ -run TestLiveWorkspaceSecretsAdminProof -v -count=1
//
// It changes nothing at GitHub but the one installation token it mints, which it
// revokes before it ends, on a context of its own, whether or not it passed.
func TestLiveWorkspaceSecretsAdminProof(t *testing.T) {
	repo := os.Getenv("BILLET_LIVE_WORKSPACES_REPO")
	if repo == "" {
		t.Skip("BILLET_LIVE_WORKSPACES_REPO is unset; this test needs a real workspaces App and is opt-in")
	}

	required := func(name string) string {
		t.Helper()

		v := os.Getenv(name)
		if v == "" {
			t.Fatalf("%s is required once BILLET_LIVE_WORKSPACES_REPO is set", name)
		}

		return v
	}

	owner := required("BILLET_LIVE_WORKSPACES_WRITER")

	appID, err := strconv.ParseInt(required("BILLET_LIVE_WORKSPACES_APP_ID"), 10, 64)
	if err != nil {
		t.Fatalf("BILLET_LIVE_WORKSPACES_APP_ID: %v", err)
	}

	installationID, err := strconv.ParseInt(required("BILLET_LIVE_WORKSPACES_INSTALLATION_ID"), 10, 64)
	if err != nil {
		t.Fatalf("BILLET_LIVE_WORKSPACES_INSTALLATION_ID: %v", err)
	}

	key, err := github.ReadPrivateKeyFile(required("BILLET_LIVE_WORKSPACES_KEY"))
	if err != nil {
		t.Fatalf("read the workspaces App key: %v", err)
	}

	org, _, ok := config.SplitRepository(repo)
	if !ok {
		t.Fatalf("BILLET_LIVE_WORKSPACES_REPO %q is not owner/name", repo)
	}

	report := adminProofReport{StartedAt: time.Now().UTC(), Organisation: org, Repository: repo}
	defer report.write(t)

	ctx := t.Context()

	tokens := github.NewAppKeyTokens("", appID, installationID, key,
		github.TokenScope{Permissions: map[string]string{"metadata": "read"}})

	tok, err := tokens.InstallationToken(ctx)
	if err != nil {
		t.Fatalf("mint a metadata-only installation token: %v", err)
	}

	// REVOKED WHATEVER HAPPENS, on a context the test's end does not cancel.
	defer func() {
		revokeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()

		report.RevokeStatus = probe(revokeCtx, tok.Bearer(), http.MethodDelete, "/installation/token").Status

		if report.RevokeStatus != http.StatusNoContent {
			t.Errorf("the probe's token was answered %d when revoked, not 204", report.RevokeStatus)
		}
	}()

	// COMPARED HERE AND NEVER PRINTED: the map is GitHub's answer, and only the
	// expected literal is recorded once it is matched.
	want := map[string]string{"metadata": "read"}
	if !maps.Equal(tok.Permissions(), want) {
		t.Fatal("the probe's token holds other permissions than metadata: read alone, so its answers would not be " +
			"the proof's")
	}

	report.TokenPermissions = want

	var repository struct {
		ID int64 `json:"id"`
	}

	got := probe(ctx, tok.Bearer(), http.MethodGet, "/repos/"+repo)
	if got.Status != http.StatusOK || json.Unmarshal(got.body, &repository) != nil || repository.ID <= 0 {
		t.Fatalf("read %s by name: status %d", repo, got.Status)
	}

	report.RepositoryID = repository.ID
	permission := "/repositories/" + strconv.FormatInt(repository.ID, 10) + "/collaborators/"

	// THE OWNER'S ID, read apart from the permission, so the record can say whether the
	// permission's answer names the user it was asked about by id, which is what
	// billet's proof compares.
	var user struct {
		ID int64 `json:"id"`
	}

	if got := probe(ctx, tok.Bearer(), http.MethodGet, "/users/"+owner); got.Status != http.StatusOK ||
		json.Unmarshal(got.body, &user) != nil || user.ID <= 0 {
		t.Fatalf("read %s's id: status %d", owner, got.Status)
	}

	report.OwnerID = user.ID

	report.Reads = []adminRead{
		probe(ctx, tok.Bearer(), http.MethodGet, permission+owner+"/permission").named("repository permission, owner"),
		probe(ctx, tok.Bearer(), http.MethodGet, permission+"octocat/permission").named("repository permission, stranger"),
		probe(ctx, tok.Bearer(), http.MethodGet, "/orgs/"+org+"/memberships/"+owner).named("organisation membership, owner"),
		probe(ctx, tok.Bearer(), http.MethodGet, "/orgs/"+org+"/members/"+owner).named("organisation member check, owner"),
		probe(ctx, tok.Bearer(), http.MethodGet, "/orgs/"+org+"/members?role=admin").named("organisation admins listed"),
		probe(ctx, tok.Bearer(), http.MethodGet, "/orgs/"+org).named("organisation"),
	}

	// THE CONTROL: without it, a refusal on every organisation read could be a token
	// that reads nothing.
	if first := report.Reads[0]; first.Status != http.StatusOK || first.Permission != "admin" {
		t.Fatalf("the organisation's owner was answered %d %q on %s, not 200 admin, so the other answers prove nothing",
			first.Status, first.Permission, repo)
	}

	// AND THE ANSWER NAMES THE USER ASKED ABOUT BY ID, which is what billet's proof
	// compares; recorded as well as asserted.
	if first := report.Reads[0]; first.UserID != report.OwnerID {
		t.Errorf("the permission answer names user %d, and the owner asked about is %d", first.UserID, report.OwnerID)
	}
}

// adminProofReport is everything the probe asked and GitHub answered.
type adminProofReport struct {
	StartedAt        time.Time         `json:"started_at"`
	Organisation     string            `json:"organisation"`
	Repository       string            `json:"repository"`
	RepositoryID     int64             `json:"repository_id"`
	OwnerID          int64             `json:"owner_id"`
	TokenPermissions map[string]string `json:"token_permissions"`
	Reads            []adminRead       `json:"reads"`
	RevokeStatus     int               `json:"revoke_status"`
}

// adminRead is one request and what of its answer could prove an admin. Nothing of a
// token is in it: the fields are copied out of GitHub's answer one by one.
type adminRead struct {
	Name   string `json:"name"`
	Method string `json:"method"`
	Path   string `json:"path"`
	Status int    `json:"status"`
	// Location is where a redirect pointed, which is followed by nothing.
	Location   string `json:"location,omitempty"`
	Permission string `json:"permission,omitempty"`
	// UserID is the user's id the answer names, which billet compares with the id it
	// asked about.
	UserID   int64  `json:"user_id,omitempty"`
	RoleName string `json:"role_name,omitempty"`
	Role     string `json:"role,omitempty"`
	State    string `json:"state,omitempty"`
	Message  string `json:"message,omitempty"`
	// Listed is how many entries a listing answered, -1 for an answer that is no list.
	Listed int `json:"listed"`

	body []byte
}

func (r adminRead) named(name string) adminRead {
	r.Name = name

	return r
}

// probe asks GitHub one request with the bearer, never following a redirect, and
// keeps what of the answer could prove an admin.
func probe(ctx context.Context, bearer, method, path string) adminRead {
	out := adminRead{Method: method, Path: path, Listed: -1}

	req, err := http.NewRequestWithContext(ctx, method, "https://api.github.com"+path, http.NoBody)
	if err != nil {
		out.Message = "request not built: " + err.Error()

		return out
	}

	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-Github-Api-Version", "2022-11-28")

	client := &http.Client{
		Timeout:       30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}

	resp, err := client.Do(req)
	if err != nil {
		out.Message = "no answer"

		return out
	}
	defer resp.Body.Close()

	out.Status = resp.StatusCode
	out.Location = classifyLocation(resp.Header.Get("Location"))

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		out.Message = "answer not read"

		return out
	}

	out.body = body

	var list []json.RawMessage
	if json.Unmarshal(body, &list) == nil {
		out.Listed = len(list)

		return out
	}

	var doc struct {
		Permission string `json:"permission"`
		RoleName   string `json:"role_name"`
		Role       string `json:"role"`
		State      string `json:"state"`
		Message    string `json:"message"`
		User       struct {
			ID int64 `json:"id"`
		} `json:"user"`
	}

	// ONLY WORDS FROM A CLOSED SET ARE KEPT: GitHub's free-form message, and any
	// permission or role outside what the record reads, are said as other, never quoted.
	if json.Unmarshal(body, &doc) == nil {
		out.Permission, out.RoleName = closedWord(doc.Permission), closedWord(doc.RoleName)
		out.Role, out.State = closedWord(doc.Role), closedWord(doc.State)
		out.UserID = doc.User.ID

		if doc.Message != "" {
			out.Message = "a message, not kept"
		}
	}

	return out
}

func (r *adminProofReport) write(t *testing.T) {
	t.Helper()

	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		t.Errorf("render the report: %v", err)

		return
	}

	t.Logf("REPORT:\n%s", b)

	if dir := os.Getenv("BILLET_LIVE_REPORT_DIR"); dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Errorf("create the report directory: %v", err)

			return
		}

		path := filepath.Join(dir, "secrets-admin-proof-"+r.StartedAt.Format("20060102T150405Z")+".json")
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Errorf("write the report: %v", err)
		}
	}
}

// closedWord is w when it is one of the words the record reads, and "other" otherwise.
func closedWord(w string) string {
	switch w {
	case "", "admin", "maintain", "write", "triage", "read", "none", "member", "active", "pending":
		return w
	default:
		return "other"
	}
}

// classifyLocation is where a redirect pointed, said as which of GitHub's own paths it
// was, never quoted.
func classifyLocation(loc string) string {
	switch {
	case loc == "":
		return ""
	case isPublicMembersCheck(loc):
		return "the organisation's public-membership check"
	default:
		return "another path"
	}
}

// isPublicMembersCheck reports whether loc is GitHub's own public-membership check:
// https, api.github.com, and a path of /organizations/<id>/public_members/<login>.
func isPublicMembersCheck(loc string) bool {
	u, err := url.Parse(loc)
	if err != nil || u.Scheme != "https" || u.Host != "api.github.com" || u.RawQuery != "" {
		return false
	}

	parts := strings.Split(strings.TrimPrefix(u.Path, "/"), "/")

	return len(parts) == 4 && parts[0] == "organizations" && parts[1] != "" && parts[2] == "public_members" &&
		parts[3] != ""
}
