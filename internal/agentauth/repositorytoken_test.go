package agentauth

import (
	"strings"
	"testing"
	"time"
)

func aRepositoryToken() RepositoryToken {
	return RepositoryToken{Repository: "acme/widgets", Token: Secret(repoToken),
		Expiration: time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)}
}

func TestARepositoryTokenDocumentCarriesTheTokenAndReadsBack(t *testing.T) {
	t.Parallel()

	tok := aRepositoryToken()

	doc, err := tok.Document()
	if err != nil {
		t.Fatalf("Document: %v", err)
	}

	if !strings.Contains(doc, repoToken) {
		t.Fatalf("the document does not carry the token, so git could not push: %s", doc)
	}

	back, err := ParseRepositoryToken(doc)
	if err != nil {
		t.Fatalf("ParseRepositoryToken: %v", err)
	}

	if back.Repository != tok.Repository || back.Token != tok.Token || !back.Expiration.Equal(tok.Expiration) {
		t.Errorf("read back %s, want %s", back, tok)
	}
}

func TestARepositoryTokenAGuestCouldNotUseIsNeverWritten(t *testing.T) {
	t.Parallel()

	for name, tok := range map[string]RepositoryToken{
		"no repository":        {Token: Secret(repoToken), Expiration: time.Now()},
		"a bare owner":         {Repository: "acme", Token: Secret(repoToken), Expiration: time.Now()},
		"a path":               {Repository: "acme/widgets/extra", Token: Secret(repoToken), Expiration: time.Now()},
		"no token":             {Repository: "acme/widgets", Expiration: time.Now()},
		"a token on two lines": {Repository: "acme/widgets", Token: Secret("ghs_a\nb"), Expiration: time.Now()},
		"no expiry":            {Repository: "acme/widgets", Token: Secret(repoToken)},
	} {
		if _, err := tok.Document(); err == nil {
			t.Errorf("%s: Document wrote it", name)
		}
	}
}

// A DOCUMENT IS READ STRICTLY, and no refusal quotes what it read.
func TestARepositoryTokenDocumentIsReadStrictly(t *testing.T) {
	t.Parallel()

	good, err := aRepositoryToken().Document()
	if err != nil {
		t.Fatal(err)
	}

	for name, doc := range map[string]string{
		"an unknown field":     strings.Replace(good, `{`, `{"scope":"all",`, 1),
		"two documents":        good + good,
		"a stray bracket":      good + "}",
		"no expiry":            strings.Replace(good, `"expiration":"2026-11-30T12:00:00Z"`, `"expiration":""`, 1),
		"another shape":        `{"kind":"api-key","api_key":"` + repoToken + `"}`,
		"a token with a space": strings.Replace(good, repoToken, "ghs_a b"+repoToken, 1),
	} {
		_, err := ParseRepositoryToken(doc)
		if err == nil {
			t.Errorf("%s: parsed", name)

			continue
		}

		if strings.Contains(err.Error(), repoToken) {
			t.Errorf("%s: the refusal quotes the token: %v", name, err)
		}
	}
}
