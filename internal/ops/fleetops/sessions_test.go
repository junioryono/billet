package fleetops

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
)

// seedSessions writes standing sessions with the given ids and subjects into the
// deployment at cfg, as the edge would after a sign-in.
func seedSessions(t *testing.T, cfg string, subjects map[string]string) {
	t.Helper()

	a, closeDB, err := ControlPlaneAllocator(t.Context(), cfg)
	if err != nil {
		t.Fatalf("open the ledger: %v", err)
	}
	defer closeDB()

	now := time.Now()
	for id, subject := range subjects {
		sum := sha256.Sum256([]byte("token-" + id))
		csrf := sha256.Sum256([]byte("csrf-" + id))
		if err := a.CreateEdgeSession(t.Context(), alloc.NewEdgeSession{ID: id, TokenHash: hex.EncodeToString(sum[:]),
			CSRFHash: hex.EncodeToString(csrf[:]), Kind: alloc.EdgeSessionGitHub, Issuer: "github",
			Subject: subject, CreatedAt: now, ExpiresAt: now.Add(time.Hour)}); err != nil {
			t.Fatalf("CreateEdgeSession: %v", err)
		}
	}
}

// standingIDs is the ids `billet sessions list --json` prints.
func standingIDs(t *testing.T, cfg string) []string {
	t.Helper()

	env, out := bufferedEnv()
	if err := Sessions(t.Context(), env, []string{"list", "--config", cfg, "--json"}); err != nil {
		t.Fatalf("billet sessions list --json: %v", err)
	}
	var got []sessionJSON
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("decode the list: %v\n%s", err, out)
	}
	ids := make([]string, 0, len(got))
	for i := range got {
		ids = append(ids, got[i].ID)
	}

	return ids
}

const (
	sessOcto1 = "aaaa1111aaaa1111aaaa1111aaaa1111"
	sessOcto2 = "aaaa1111bbbb2222bbbb2222bbbb2222"
	sessHubot = "cccc3333cccc3333cccc3333cccc3333"
)

// A SESSION IS REVOKED BY ITS ID OR A PREFIX THAT NAMES IT ALONE, a subject's by
// its subject and issuer, and everyone's at once; the list shows only what still
// stands.
func TestSessionsAreRevokedByIDSubjectOrAll(t *testing.T) {
	cfg := writeJobsConfig(t, t.TempDir())
	seedSessions(t, cfg, map[string]string{sessOcto1: "octocat", sessOcto2: "octocat", sessHubot: "hubot"})

	if got := standingIDs(t, cfg); len(got) != 3 {
		t.Fatalf("standing = %v; want 3", got)
	}

	env, out := bufferedEnv()
	if err := Sessions(t.Context(), env, []string{"revoke", "--config", cfg, "aaaa1111"}); err == nil ||
		!strings.Contains(err.Error(), "more than one standing session") {
		t.Errorf("an ambiguous prefix: %v", err)
	}
	if err := Sessions(t.Context(), env, []string{"revoke", "--config", cfg, "cccc3333"}); err != nil {
		t.Fatalf("revoke by prefix: %v", err)
	}
	if !strings.Contains(out.String(), "Revoked session "+sessHubot) {
		t.Errorf("output %q", out)
	}
	if err := Sessions(t.Context(), env, []string{"revoke", "--config", cfg, sessHubot}); err == nil {
		t.Error("revoking an ended session again succeeded")
	}

	if err := Sessions(t.Context(), env, []string{"revoke", "--config", cfg, "--subject", "Octocat",
		"--issuer", "github"}); err != nil {
		t.Fatalf("revoke by subject: %v", err)
	}
	// A GITHUB LOGIN IS ONE PERSON IN ANY CASE, and a revoke that ends nothing says so.
	if err := Sessions(t.Context(), env, []string{"revoke", "--config", cfg, "--subject", "octocat",
		"--issuer", "github"}); err == nil || !strings.Contains(err.Error(), "no standing session") {
		t.Errorf("revoking a subject with nothing left: %v", err)
	}
	if got := standingIDs(t, cfg); len(got) != 0 {
		t.Errorf("standing after revoking everyone's = %v", got)
	}

	seedSessions(t, cfg, map[string]string{"dddd4444dddd4444dddd4444dddd4444": "x"})
	if err := Sessions(t.Context(), env, []string{"revoke", "--config", cfg, "--all"}); err != nil {
		t.Fatalf("revoke --all: %v", err)
	}
	if got := standingIDs(t, cfg); len(got) != 0 {
		t.Errorf("standing after --all = %v", got)
	}

	// --all WITH NOBODY SIGNED IN HAS WHAT IT ASKED FOR, and says so.
	quiet, said := bufferedEnv()
	if err := Sessions(t.Context(), quiet, []string{"revoke", "--config", cfg, "--all"}); err != nil {
		t.Fatalf("revoke --all with nobody signed in: %v", err)
	}
	if !strings.Contains(said.String(), "Nobody was signed in") {
		t.Errorf("revoke --all with nobody signed in said %q", said)
	}

	// THE ID MAY COME BEFORE ITS FLAGS OR AFTER THEM.
	seedSessions(t, cfg, map[string]string{"eeee5555eeee5555eeee5555eeee5555": "x"})
	if err := Sessions(t.Context(), env, []string{"revoke", "eeee5555", "--config", cfg}); err != nil {
		t.Fatalf("revoke with the id before --config: %v", err)
	}
	if got := standingIDs(t, cfg); len(got) != 0 {
		t.Errorf("standing after revoking by an id given first = %v", got)
	}
}

// A REVOKE THAT DOES NOT SAY EXACTLY WHAT TO END IS REFUSED, each with its own
// reason, and ends nothing.
func TestARevokeThatSaysTooLittleOrTooMuchIsRefused(t *testing.T) {
	cfg := writeJobsConfig(t, t.TempDir())
	seedSessions(t, cfg, map[string]string{sessOcto1: "octocat"})

	for name, tc := range map[string]struct {
		sub  string
		args []string
		want string
	}{
		"nothing":             {"revoke", nil, "usage"},
		"a short prefix":      {"revoke", []string{"aaaa"}, "not a session id or a prefix"},
		"not hex":             {"revoke", []string{"zzzzzzzzzz"}, "not a session id or a prefix"},
		"a subject alone":     {"revoke", []string{"--subject", "octocat"}, "give both"},
		"an issuer alone":     {"revoke", []string{"--issuer", "github"}, "give both"},
		"all and an id":       {"revoke", []string{"--all", sessOcto1}, "give it alone"},
		"a subject and an id": {"revoke", []string{"--subject", "o", "--issuer", "github", sessOcto1}, "not both"},
		"an empty subject":    {"revoke", []string{"--subject", "", "--issuer", "github"}, "may not be empty"},
		"an unknown command":  {"forget", nil, "unknown sessions command"},
	} {
		env, _ := bufferedEnv()
		err := Sessions(t.Context(), env, append([]string{tc.sub, "--config", cfg}, tc.args...))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v; want one saying %q", name, err, tc.want)
		}
	}

	if got := standingIDs(t, cfg); len(got) != 1 {
		t.Errorf("a refused revoke ended a session: %v", got)
	}
}
