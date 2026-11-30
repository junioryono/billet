package agentauth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/awssig"
)

const (
	cephKey    = "AQC44AxriskDMBAAnzoEW5Htmi1EyFHMfKpYcA==" // a real key's shape, 28 bytes decoded
	apiKey     = "sk-ant-api03-DO-NOT-LEAK-THIS-KEY"
	awsSecret  = "wJalrXUtnFEMI-SECRET-DO-NOT-LEAK"
	awsToken   = "SESSION-TOKEN-DO-NOT-LEAK"
	repoToken  = "ghs_REPOSITORY-TOKEN-DO-NOT-LEAK"
	deployment = "0123456789abcdef0123456789abcdef"
)

func aHome() Home {
	return Home{
		FSID:     "3ca15a40-d93c-4e23-8289-ff75d0d39b85",
		Monitors: []netip.AddrPort{netip.MustParseAddrPort("10.20.0.5:3300"), netip.MustParseAddrPort("10.20.0.6:3300")},
		FS:       "homes",
		Path:     "/volumes/billet/h0123/630acf60-1373-4b66-97ea-36306f84bb09",
		Entity:   "billet-home-billet-h0123",
		Key:      Secret(cephKey),
	}
}

func aBedrock() ModelCredential {
	return ModelCredential{Kind: KindBedrock, Bedrock: BedrockCredential{
		Credentials: awssig.Credentials{AccessKeyID: "ASIAEXAMPLEEXAMPLE12", SecretAccessKey: awsSecret, SessionToken: awsToken},
		Region:      "us-west-2",
		Expiration:  time.Date(2026, 11, 30, 4, 0, 0, 0, time.UTC),
	}}
}

// EVERY RENDERING OF EVERY TYPE THAT HOLDS A SECRET HIDES IT, except Document.
//
// Each verb is exercised because each ignores the others: slog's handlers never
// consult fmt, %#v never consults String, and a Format method means fmt consults
// neither String nor GoString, which is why those are called directly too.
func TestEveryRenderingHidesTheSecret(t *testing.T) {
	t.Parallel()

	values := map[string]any{
		"Secret":            Secret(apiKey),
		"Home":              aHome(),
		"api-key":           ModelCredential{Kind: KindAPIKey, APIKey: Secret(apiKey)},
		"bedrock":           aBedrock(),
		"BedrockCredential": aBedrock().Bedrock,
		"RepositoryToken":   aRepositoryToken(),
	}

	for name, v := range values {
		renderings := map[string]string{}

		for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%d"} {
			renderings[verb] = fmt.Sprintf(verb, v)
			ptr := reflect.New(reflect.TypeOf(v))
			ptr.Elem().Set(reflect.ValueOf(v))
			renderings[verb+" pointer"] = fmt.Sprintf(verb, ptr.Interface())
			renderings[verb+" in a struct"] = fmt.Sprintf(verb, struct{ V any }{v})
			renderings[verb+" in a slice"] = fmt.Sprintf(verb, []any{v})
			renderings[verb+" in a map"] = fmt.Sprintf(verb, map[string]any{"v": v})
		}

		if s, ok := v.(fmt.Stringer); ok {
			renderings["String()"] = s.String()
		}

		if s, ok := v.(fmt.GoStringer); ok {
			renderings["GoString()"] = s.GoString()
		}

		if s, ok := v.(slog.LogValuer); ok {
			renderings["LogValue()"] = s.LogValue().String()
		}

		var text, js bytes.Buffer
		slog.New(slog.NewTextHandler(&text, nil)).Info("x", "v", v)
		slog.New(slog.NewJSONHandler(&js, nil)).Info("x", "v", v)
		renderings["slog text"] = text.String()
		renderings["slog json"] = js.String()

		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("%s: json.Marshal: %v", name, err)
		}

		renderings["json.Marshal"] = string(b)

		b, err = json.Marshal(struct{ V any }{v})
		if err != nil {
			t.Fatalf("%s: json.Marshal in a struct: %v", name, err)
		}

		renderings["json.Marshal in a struct"] = string(b)

		for how, got := range renderings {
			for _, secret := range []string{cephKey, apiKey, awsSecret, awsToken, repoToken} {
				if strings.Contains(got, secret) {
					t.Errorf("%s %s leaked a secret: %s", name, how, got)
				}
			}
		}
	}
}

// DOCUMENT IS THE ONE RENDERING WITH THE SECRET, AND PARSE GIVES BACK WHAT IT WAS.
func TestADocumentCarriesTheSecretAndReadsBack(t *testing.T) {
	t.Parallel()

	home := aHome()

	doc, err := home.Document()
	if err != nil {
		t.Fatalf("Document: %v", err)
	}

	if !strings.Contains(doc, cephKey) {
		t.Fatalf("the document does not carry the key, so a guest could not mount: %s", doc)
	}

	back, err := ParseHome(doc)
	if err != nil {
		t.Fatalf("ParseHome: %v", err)
	}

	if back.Key.Reveal() != cephKey || back.Path != home.Path || back.FSID != home.FSID ||
		len(back.Monitors) != 2 || back.Monitors[1] != home.Monitors[1] || back.Entity != home.Entity {
		t.Errorf("the home did not survive: %#v", back)
	}

	for _, cred := range []ModelCredential{{Kind: KindAPIKey, APIKey: Secret(apiKey)}, aBedrock()} {
		doc, err := cred.Document()
		if err != nil {
			t.Fatalf("Document: %v", err)
		}

		back, err := ParseModelCredential(doc)
		if err != nil {
			t.Fatalf("ParseModelCredential: %v", err)
		}

		if back.Kind != cred.Kind || back.APIKey.Reveal() != cred.APIKey.Reveal() ||
			back.Bedrock.Credentials != cred.Bedrock.Credentials || !back.Bedrock.Expiration.Equal(cred.Bedrock.Expiration) ||
			back.Bedrock.Region != cred.Bedrock.Region {
			t.Errorf("%s did not survive: %s", cred.Kind, doc)
		}
	}
}

// A DOCUMENT BILLET WOULD NOT HAVE WRITTEN IS REFUSED, AND THE REFUSAL QUOTES NONE OF IT.
func TestAHomeDocumentBilletDidNotWriteIsRefused(t *testing.T) {
	t.Parallel()

	good, err := aHome().Document()
	if err != nil {
		t.Fatal(err)
	}

	for name, doc := range map[string]string{
		"an unknown field":  strings.Replace(good, `"fs":`, `"extra":1,"fs":`, 1),
		"a second document": good + good,
		"a stray close":     good + "}",
		"a stray bracket":   good + "] trailing",
		"trailing text":     good + " x",
		"the root":          strings.Replace(good, aHome().Path, "/", 1),
		"a climb":           strings.Replace(good, aHome().Path, "/volumes/billet/../../etc", 1),
		"outside volumes":   strings.Replace(good, aHome().Path, "/etc/ceph", 1),
		"a short key":       strings.Replace(good, cephKey, "AQC44AxriskDMBAAnzoEW5Htmi1EyFHM", 1),
		"no monitors":       strings.Replace(good, `"monitors":["10.20.0.5:3300","10.20.0.6:3300"]`, `"monitors":[]`, 1),
		"an ipv6 monitor":   strings.Replace(good, "10.20.0.5:3300", "[fd00::1]:3300", 1),
		"a port of zero":    strings.Replace(good, "10.20.0.5:3300", "10.20.0.5:0", 1),
		"an entity with @":  strings.Replace(good, aHome().Entity, "evil@x", 1),
		"an fs with =":      strings.Replace(good, `"fs":"homes"`, `"fs":"homes=x"`, 1),
		"a bad fsid":        strings.Replace(good, aHome().FSID, "not-a-uuid", 1),
		// A VALID DOCUMENT PADDED PAST THE BOUND, so only the bound refuses it.
		"too large": good + strings.Repeat(" ", maxDocument),
	} {
		if doc == good {
			t.Fatalf("%s: the case changed nothing", name)
		}

		_, err := ParseHome(doc)
		if err == nil {
			t.Errorf("%s: accepted", name)

			continue
		}

		if strings.Contains(err.Error(), cephKey) || strings.Contains(err.Error(), "evil") {
			t.Errorf("%s: the refusal quotes the document: %v", name, err)
		}
	}
}

func TestAModelCredentialBilletDidNotWriteIsRefused(t *testing.T) {
	t.Parallel()

	bedrock, err := aBedrock().Document()
	if err != nil {
		t.Fatal(err)
	}

	for name, doc := range map[string]string{
		"no kind":                   `{"api_key":"x"}`,
		"an unknown kind":           `{"kind":"oauth","api_key":"x"}`,
		"an empty key":              `{"kind":"api-key","api_key":""}`,
		"a key with a space":        `{"kind":"api-key","api_key":"a b"}`,
		"a key carrying aws fields": `{"kind":"api-key","api_key":"x","access_key_id":"ASIAEXAMPLEEXAMPLE12"}`,
		"bedrock with an api key":   strings.Replace(bedrock, `"kind":"bedrock"`, `"kind":"bedrock","api_key":"x"`, 1),
		"bedrock without a token":   strings.Replace(bedrock, `"session_token":"`+awsToken+`",`, "", 1),
		"bedrock without an expiry": strings.Replace(bedrock, `,"expiration":"2026-11-30T04:00:00Z"`, "", 1),
		"bedrock with a bad region": strings.Replace(bedrock, "us-west-2", "uswest2", 1),
		"bedrock with a bad key id": strings.Replace(bedrock, "ASIAEXAMPLEEXAMPLE12", "asia", 1),
		"an unknown field":          strings.Replace(bedrock, `"kind":`, `"x":1,"kind":`, 1),
	} {
		_, err := ParseModelCredential(doc)
		if err == nil {
			t.Errorf("%s: accepted", name)

			continue
		}

		if strings.Contains(err.Error(), awsSecret) || strings.Contains(err.Error(), awsToken) {
			t.Errorf("%s: the refusal quotes the document: %v", name, err)
		}
	}
}

// A HOME OR A CREDENTIAL THAT IS NOT VALID NEVER BECOMES A DOCUMENT, so nothing
// malformed reaches a guest.
func TestDocumentRefusesWhatIsNotValid(t *testing.T) {
	t.Parallel()

	h := aHome()
	h.Path = "/"

	if _, err := h.Document(); err == nil {
		t.Error("a home at the volume's root became a document")
	}

	if _, err := (ModelCredential{Kind: KindBedrock}).Document(); err == nil {
		t.Error("an empty Bedrock credential became a document")
	}
}

// assumer records what it was asked and answers as it is told.
type assumer struct {
	role, session, external string
	duration                time.Duration
	creds                   awssig.Credentials
	expires                 time.Time
	err                     error
}

func (a *assumer) AssumeRole(_ context.Context, role, session, external string, d time.Duration) (awssig.Credentials, time.Time, error) {
	a.role, a.session, a.external, a.duration = role, session, external, d

	return a.creds, a.expires, a.err
}

// mintNow is the time every mint here is judged at; STS answers an hour past it.
var mintNow = time.Date(2026, 11, 30, 3, 0, 0, 0, time.UTC)

func goodSTS() *assumer {
	return &assumer{creds: awssig.Credentials{AccessKeyID: "ASIAEXAMPLEEXAMPLE12", SecretAccessKey: awsSecret,
		SessionToken: awsToken}, expires: mintNow.Add(time.Hour)}
}

func mintRequest() MintRequest {
	return MintRequest{Deployment: deployment, Owner: Owner{Org: 42, User: 7}, Region: "us-west-2",
		RoleARN: "arn:aws:iam::123456789012:role/bedrock-for-billet", Now: mintNow}
}

// THE EXTERNAL ID IS BILLET'S, DERIVED FROM THE DEPLOYMENT AND THE OWNER: the request
// has no field to choose one, and what STS is asked carries exactly the derived one.
func TestMintBedrockPresentsTheOwnersExternalID(t *testing.T) {
	t.Parallel()

	sts := goodSTS()

	cred, err := MintBedrock(t.Context(), sts, mintRequest())
	if err != nil {
		t.Fatalf("MintBedrock: %v", err)
	}

	if want := "billet-" + deployment + "-42-7"; sts.external != want {
		t.Errorf("external id %q, want %q", sts.external, want)
	}

	if sts.session != "billet-42-7" || sts.role != mintRequest().RoleARN || sts.duration != MaxBedrockDuration {
		t.Errorf("asked for role %q session %q for %s", sts.role, sts.session, sts.duration)
	}

	if cred.Kind != KindBedrock || cred.Bedrock.Credentials.SessionToken != awsToken || cred.Bedrock.Region != "us-west-2" {
		t.Errorf("the credential is not the one STS gave: %s", cred)
	}

	other := mintRequest()
	other.Owner.User = 8

	if ExternalID(deployment, other.Owner) == sts.external {
		t.Error("two owners share an external id, so one could assume the other's role")
	}
}

func TestMintBedrockRefusesBeforeAskingSTS(t *testing.T) {
	t.Parallel()

	for name, edit := range map[string]func(*MintRequest){
		"no deployment":       func(r *MintRequest) { r.Deployment = "" },
		"an uppercase id":     func(r *MintRequest) { r.Deployment = strings.ToUpper(deployment) },
		"no owner":            func(r *MintRequest) { r.Owner = Owner{} },
		"a user arn":          func(r *MintRequest) { r.RoleARN = "arn:aws:iam::123456789012:user/alice" },
		"a short account":     func(r *MintRequest) { r.RoleARN = "arn:aws:iam::1234:role/x" },
		"another partition":   func(r *MintRequest) { r.Region = "cn-north-1" },
		"a bad region":        func(r *MintRequest) { r.Region = "uswest2" },
		"too short":           func(r *MintRequest) { r.Duration = 5 * time.Minute },
		"longer than an hour": func(r *MintRequest) { r.Duration = 2 * time.Hour },
	} {
		sts := goodSTS()
		req := mintRequest()
		edit(&req)

		if _, err := MintBedrock(t.Context(), sts, req); err == nil {
			t.Errorf("%s: minted", name)
		}

		if sts.role != "" {
			t.Errorf("%s: STS was asked before the request was refused", name)
		}
	}

	if _, err := MintBedrock(t.Context(), nil, mintRequest()); err == nil ||
		!strings.Contains(err.Error(), "server.agent_auth.bedrock") {
		t.Errorf("a control plane with no bedrock block did not name the key: %v", err)
	}
}

// WHAT STS ANSWERS IS NOT TRUSTED TO BE USABLE: a failure is wrapped, and a
// credential without a session token is a long-lived key, never handed to a guest.
func TestMintBedrockRefusesWhatSTSCannotGive(t *testing.T) {
	t.Parallel()

	denied := errors.New("AccessDenied")
	sts := goodSTS()
	sts.err = denied

	if _, err := MintBedrock(t.Context(), sts, mintRequest()); !errors.Is(err, denied) {
		t.Errorf("STS's refusal was lost: %v", err)
	}

	sts = goodSTS()
	sts.creds.SessionToken = ""

	if _, err := MintBedrock(t.Context(), sts, mintRequest()); err == nil {
		t.Error("a credential without a session token was minted")
	}

	// AN EXPIRY THAT IS NOT THIS REQUEST'S: already past, or later than any session
	// asked for an hour can last (skew allowed). Each boundary is on its own side.
	for name, tc := range map[string]struct {
		expires time.Time
		minted  bool
	}{
		"already past":   {mintNow.Add(-time.Second), false},
		"now":            {mintNow, false},
		"a second ahead": {mintNow.Add(time.Second), false},
		// STS's SHORTEST SESSION LESS THE SKEW, each side of it.
		"just short of ten minutes": {mintNow.Add(MinBedrockDuration - expirySkew - time.Second), false},
		"ten minutes":               {mintNow.Add(MinBedrockDuration - expirySkew), true},
		"the hour and the skew":     {mintNow.Add(time.Hour + expirySkew), true},
		"past the skew":             {mintNow.Add(time.Hour + expirySkew + time.Second), false},
	} {
		sts := goodSTS()
		sts.expires = tc.expires

		_, err := MintBedrock(t.Context(), sts, mintRequest())
		if (err == nil) != tc.minted {
			t.Errorf("%s: minted %v, want %v (%v)", name, err == nil, tc.minted, err)
		}

		if err != nil && !tc.minted && !strings.Contains(err.Error(), "expiring at") {
			t.Errorf("%s: refused for another reason: %v", name, err)
		}
	}
}

// A BEDROCK CREDENTIAL WITH NO SECRET OR NO EXPIRY IS NOT ONE, whatever built it.
func TestABedrockCredentialMissingAPartIsRefused(t *testing.T) {
	t.Parallel()

	for name, edit := range map[string]func(*ModelCredential){
		"no secret": func(c *ModelCredential) { c.Bedrock.Credentials.SecretAccessKey = "" },
		"no expiry": func(c *ModelCredential) { c.Bedrock.Expiration = time.Time{} },
	} {
		c := aBedrock()
		edit(&c)

		if err := c.Validate(); err == nil {
			t.Errorf("%s: valid", name)
		}
	}

	if err := aBedrock().Validate(); err != nil {
		t.Errorf("the control: %v", err)
	}
}
