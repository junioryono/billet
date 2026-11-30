package guest

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/awssig"
)

const helperSecret = "sk-HELPER-DO-NOT-LEAK"

// metadataServing answers as a V2 metadata service holding values under billet/.
func metadataServing(t *testing.T, values map[string]string) string {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && r.URL.Path == "/latest/api/token" {
			if _, err := w.Write([]byte("tok")); err != nil {
				t.Errorf("answer a token: %v", err)
			}

			return
		}

		v, ok := values[strings.TrimPrefix(r.URL.Path, "/latest/meta-data/billet/")]
		if r.Header.Get("X-Metadata-Token") != "tok" || !ok {
			w.WriteHeader(http.StatusNotFound)

			return
		}

		if _, err := w.Write([]byte(v)); err != nil {
			t.Errorf("answer a key: %v", err)
		}
	}))
	t.Cleanup(srv.Close)

	return srv.URL
}

func credentialDocument(t *testing.T, c agentauth.ModelCredential) string {
	t.Helper()

	doc, err := c.Document()
	if err != nil {
		t.Fatal(err)
	}

	return doc
}

// THE KEY HELPER PRINTS THE CREDENTIAL ON STDOUT AND NOTHING ELSE ANYWHERE.
func TestTheKeyHelperPrintsTheCredentialAndNothingElse(t *testing.T) {
	t.Parallel()

	url := metadataServing(t, map[string]string{agentauth.MetadataModelCredential: credentialDocument(t,
		agentauth.ModelCredential{Kind: agentauth.KindAPIKey, APIKey: helperSecret})})

	env, stdout, stderr := testEnv()
	if err := Run(t.Context(), env, []string{"model-credential", "--format", "api-key", "--metadata-url", url}); err != nil {
		t.Fatalf("model-credential: %v", err)
	}

	if stdout.String() != helperSecret+"\n" || stderr.Len() != 0 {
		t.Errorf("stdout %q, stderr %q", stdout.String(), stderr.String())
	}

	bedrock := agentauth.ModelCredential{Kind: agentauth.KindBedrock, Bedrock: agentauth.BedrockCredential{
		Credentials: awssig.Credentials{AccessKeyID: "ASIAEXAMPLEEXAMPLE12", SecretAccessKey: helperSecret, SessionToken: "T"},
		Region:      "us-west-2",
		Expiration:  time.Now().Add(time.Hour),
	}}
	url = metadataServing(t, map[string]string{agentauth.MetadataModelCredential: credentialDocument(t, bedrock)})

	env, stdout, _ = testEnv()
	if err := Run(t.Context(), env, []string{"model-credential", "--format", "aws-json", "--metadata-url", url}); err != nil {
		t.Fatalf("model-credential aws-json: %v", err)
	}

	if !strings.Contains(stdout.String(), `"SecretAccessKey":"`+helperSecret+`"`) {
		t.Errorf("aws-json printed %q", stdout.String())
	}
}

// EVERY WAY THE HELPER CANNOT ANSWER IS A FAILURE, WITH NOTHING ON STDOUT, so an agent
// never reads a partial or wrong credential as its key.
func TestTheKeyHelperFailsRatherThanPrintingSomethingElse(t *testing.T) {
	t.Parallel()

	empty := metadataServing(t, map[string]string{})
	garbled := metadataServing(t, map[string]string{agentauth.MetadataModelCredential: `{"kind":"api-key","api_key":"a b"}`})
	// A VALID CREDENTIAL BEHIND EVERY CASE THAT IS NOT ABOUT THE DOCUMENT, so only the
	// guard the case names can refuse it.
	valid := metadataServing(t, map[string]string{agentauth.MetadataModelCredential: credentialDocument(t,
		agentauth.ModelCredential{Kind: agentauth.KindAPIKey, APIKey: helperSecret})})

	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"no format":      {[]string{"model-credential", "--metadata-url", valid}, "--format is required"},
		"nothing sent":   {[]string{"model-credential", "--format", "api-key", "--metadata-url", empty}, "no such key"},
		"not a document": {[]string{"model-credential", "--format", "api-key", "--metadata-url", garbled}, "printable ASCII"},
		"an argument":    {[]string{"model-credential", "--format", "api-key", "--metadata-url", valid, "extra"}, "unexpected argument"},
	} {
		env, stdout, _ := testEnv()

		err := Run(t.Context(), env, tc.args)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want it to say %q", name, err, tc.want)
		}

		if stdout.Len() != 0 {
			t.Errorf("%s: printed %q", name, stdout.String())
		}
	}
}

// A HOME IS MOUNTED ONLY WHERE THE CALLER SAYS, AND ONLY FROM A DOCUMENT BILLET WROTE.
func TestHomeNeedsATargetAndADocument(t *testing.T) {
	t.Parallel()

	env, _, _ := testEnv()
	if err := Run(t.Context(), env, []string{"home"}); err == nil || !strings.Contains(err.Error(), "mount|unmount") {
		t.Errorf("billet guest home answered %v, want its usage", err)
	}

	env, _, _ = testEnv()
	if err := Run(t.Context(), env, []string{"home", "mount"}); err == nil || !strings.Contains(err.Error(), "--target is required") {
		t.Errorf("a mount with no target answered %v", err)
	}

	url := metadataServing(t, map[string]string{agentauth.MetadataHome: `{"fsid":"x","extra":1}`})

	env, _, _ = testEnv()
	if err := Run(t.Context(), env, []string{"home", "mount", "--target", t.TempDir(), "--metadata-url", url}); err == nil ||
		!strings.Contains(err.Error(), "a home's document") {
		t.Errorf("a home document billet did not write: %v", err)
	}

	for _, owner := range []string{"x", "-1", "1:x", "1:2:3"} {
		env, _, _ = testEnv()
		if err := Run(t.Context(), env, []string{"home", "mount", "--target", t.TempDir(), "--owner", owner,
			"--metadata-url", url}); err == nil {
			t.Errorf("--owner %q was accepted", owner)
		}
	}

	for owner, want := range map[string][2]int{"": {-1, -1}, "1000": {1000, 1000}, "1000:50": {1000, 50}} {
		uid, gid, err := parseOwner(owner)
		if err != nil || uid != want[0] || gid != want[1] {
			t.Errorf("--owner %q = %d:%d, %v; want %v", owner, uid, gid, err, want)
		}
	}
}
