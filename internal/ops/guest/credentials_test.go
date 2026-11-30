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

	for name, args := range map[string][]string{
		"no format":      {"model-credential", "--metadata-url", empty},
		"nothing sent":   {"model-credential", "--format", "api-key", "--metadata-url", empty},
		"not a document": {"model-credential", "--format", "api-key", "--metadata-url", garbled},
		"an argument":    {"model-credential", "--format", "api-key", "extra"},
	} {
		env, stdout, _ := testEnv()

		err := Run(t.Context(), env, args)
		if err == nil {
			t.Errorf("%s: succeeded", name)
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

	url := metadataServing(t, map[string]string{agentauth.MetadataHome: `{"fsid":"x"}`})

	env, _, _ = testEnv()
	if err := Run(t.Context(), env, []string{"home", "mount", "--target", t.TempDir(), "--metadata-url", url}); err == nil {
		t.Error("a home document billet did not write was mounted")
	}
}
