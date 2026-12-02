package integration

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/github"
)

// AN APPLICATION'S OWNER IS PROVED THROUGH A REPOSITORY TARGET'S NARROWED TOKEN
// (#1115): `billet applications create --owner` reads GET /users/{login} and GET
// /installation/repositories?per_page=1 with the token billet mints for the target,
// narrowed to its one repository, and takes the account only when the owner of
// the repository the installation reaches is the account at the login. Both reads
// were measured for an organisation target's whole-installation token; this
// measures them under the narrowed one, and GET /users/{login} for a user account.
//
// It runs only against a real installation:
//
//	BILLET_LIVE_OWNER_REPOSITORY=owner/name \
//	BILLET_LIVE_APP_ID=123456 \
//	BILLET_LIVE_INSTALLATION_ID=7891011 \
//	BILLET_LIVE_APP_KEY=/path/to/private-key.pem \
//	BILLET_LIVE_OWNER_USER=some-user-login \
//	go test -run '^TestLiveOwnerProofOfARepositoryTarget$' ./internal/integration
//
// It mints one token, makes three reads, and writes nothing to GitHub.
func TestLiveOwnerProofOfARepositoryTarget(t *testing.T) {
	repository := os.Getenv("BILLET_LIVE_OWNER_REPOSITORY")
	if repository == "" {
		t.Skip("BILLET_LIVE_OWNER_REPOSITORY is unset; this test needs a real installation")
	}
	owner, name, ok := strings.Cut(repository, "/")
	if !ok {
		t.Fatalf("BILLET_LIVE_OWNER_REPOSITORY %q is not owner/name", repository)
	}
	appID, err := strconv.ParseInt(ownerProofRequired(t, "BILLET_LIVE_APP_ID"), 10, 64)
	if err != nil {
		t.Fatalf("BILLET_LIVE_APP_ID: %v", err)
	}
	installationID, err := strconv.ParseInt(ownerProofRequired(t, "BILLET_LIVE_INSTALLATION_ID"), 10, 64)
	if err != nil {
		t.Fatalf("BILLET_LIVE_INSTALLATION_ID: %v", err)
	}
	key, err := os.ReadFile(ownerProofRequired(t, "BILLET_LIVE_APP_KEY"))
	if err != nil {
		t.Fatalf("read the App private key: %v", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()

	// THE TOKEN BILLET MINTS FOR A REPOSITORY TARGET: narrowed to its repository.
	target := github.RepositoryTarget(owner, name)
	tokens := github.NewAppKeyTokens("", appID, installationID, key, github.RepositoryScope(target))

	account, err := github.ReadAccount(ctx, "", tokens, owner)
	if err != nil {
		t.Fatalf("RECORDED: the owner proof under a token narrowed to %s refused: %v", repository, err)
	}
	t.Logf("RECORDED: the owner proof under a token narrowed to %s: account %d (%s, %s)", repository, account.ID,
		account.Login, account.Type)

	tok, err := tokens.InstallationToken(ctx)
	if err != nil {
		t.Fatalf("mint the narrowed token: %v", err)
	}

	status, body := ownerProofGet(ctx, t, "/installation/repositories?per_page=100", tok.Bearer())
	if status != http.StatusOK {
		t.Fatalf("GET /installation/repositories under the narrowed token answered %d", status)
	}
	var page struct {
		TotalCount   int `json:"total_count"`
		Repositories []struct {
			FullName string `json:"full_name"`
			Owner    struct {
				ID    int64  `json:"id"`
				Login string `json:"login"`
			} `json:"owner"`
		} `json:"repositories"`
	}
	if err := json.Unmarshal(body, &page); err != nil {
		t.Fatalf("GET /installation/repositories answered %d, not a page: %v", status, err)
	}
	names := make([]string, 0, len(page.Repositories))
	for _, r := range page.Repositories {
		names = append(names, r.FullName)
	}
	t.Logf("RECORDED: GET /installation/repositories under the narrowed token: %d, total_count %d, %v", status,
		page.TotalCount, names)
	if page.TotalCount != 1 || len(names) != 1 || !strings.EqualFold(names[0], repository) {
		t.Fatalf("the narrowed token reaches %v; the proof reads the owner of the first, so it must be %s alone",
			names, repository)
	}
	// THE PROOF'S ANSWER IS THE REPOSITORY'S OWNER, by id and login.
	if got := page.Repositories[0].Owner; got.ID != account.ID || !strings.EqualFold(got.Login, account.Login) ||
		!strings.EqualFold(account.Login, owner) {
		t.Errorf("the proof answered account %d (%s); the repository's owner is %d (%s), and the login asked %s",
			account.ID, account.Login, got.ID, got.Login, owner)
	}

	if user := os.Getenv("BILLET_LIVE_OWNER_USER"); user != "" {
		status, body := ownerProofGet(ctx, t, "/users/"+user, tok.Bearer())
		var got struct {
			ID   int64  `json:"id"`
			Type string `json:"type"`
		}
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatalf("GET /users/%s answered %d, not an account: %v", user, status, err)
		}
		t.Logf("RECORDED: GET /users/%s under the narrowed token: %d, account %d, type %q", user, status, got.ID,
			got.Type)
		if status != http.StatusOK || got.ID <= 0 || got.Type != string(github.OwnerUser) {
			t.Errorf("a user account read as %d %+v", status, got)
		}
	}
}

func ownerProofRequired(t *testing.T, name string) string {
	t.Helper()

	v := os.Getenv(name)
	if v == "" {
		t.Fatalf("%s is required once BILLET_LIVE_OWNER_REPOSITORY is set", name)
	}

	return v
}

// ownerProofGet reads path from api.github.com with bearer, answering its status
// and at most 1 MiB of its body.
func ownerProofGet(ctx context.Context, t *testing.T, path, bearer string) (int, []byte) {
	t.Helper()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.github.com"+path, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Accept", "application/vnd.github+json")
	// NO REDIRECT IS FOLLOWED, as the owner proof follows none: an answer is the
	// endpoint's own.
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET %s could not be made", path)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		t.Fatalf("read GET %s: %v", path, err)
	}

	return resp.StatusCode, body
}
