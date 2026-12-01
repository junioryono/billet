package github

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// signInGitHub is GitHub's token endpoint and the reads a person's token makes,
// as the probe recorded them (docs/reference/records/sign-in.md).
type signInGitHub struct {
	srv *httptest.Server
	// repos is how many repositories the one installation holds for the person.
	repos int
	// claimTotal, when set, is the total GitHub states in place of repos.
	claimTotal int
	// names, when set, is the one page of names GitHub lists in place of repos.
	names []string
	// listJSON, when set, is the repositories' answer in place of what the others
	// make; installationsJSON the installations' answer; secondRepos, when set, is
	// installation 78's repositories, listed beside 77's.
	listJSON          string
	installationsJSON string
	// userJSON, when set, is the person's record in place of octocat's.
	userJSON    string
	secondRepos []string
	tokenBody   string
	// tokenStatus, when set, is the token answer's status in place of 200.
	tokenStatus int
	userStatus  int
	asked       atomic.Int64
	gotForm     url.Values
}

func newSignInGitHub(t *testing.T) *signInGitHub {
	t.Helper()

	g := &signInGitHub{repos: 3, userStatus: http.StatusOK,
		tokenBody: `{"access_token":"ghu_person","expires_in":28800,"refresh_token":"ghr_person",` +
			`"refresh_token_expires_in":15897600,"token_type":"bearer","scope":""}`}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /login/oauth/access_token", func(w http.ResponseWriter, r *http.Request) {
		g.asked.Add(1)
		if err := r.ParseForm(); err != nil {
			w.WriteHeader(http.StatusBadRequest)

			return
		}
		g.gotForm = r.PostForm
		if g.tokenStatus != 0 {
			w.WriteHeader(g.tokenStatus)
		}
		answer(w, []byte(g.tokenBody))
	})
	mux.HandleFunc("GET /user", func(w http.ResponseWriter, r *http.Request) {
		g.asked.Add(1)
		if !g.authorised(r) || g.userStatus != http.StatusOK {
			w.WriteHeader(max(g.userStatus, http.StatusUnauthorized))
			return
		}
		if g.userJSON != "" {
			answer(w, []byte(g.userJSON))

			return
		}
		answer(w, []byte(`{"login":"octocat","id":1001,"name":"Mona"}`))
	})
	mux.HandleFunc("GET /user/installations", func(w http.ResponseWriter, r *http.Request) {
		g.asked.Add(1)
		if !g.authorised(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case g.installationsJSON != "":
			answer(w, []byte(g.installationsJSON))
		case g.secondRepos != nil:
			answer(w, []byte(`{"total_count":2,"installations":[{"id":77},{"id":78}]}`))
		default:
			answer(w, []byte(`{"total_count":1,"installations":[{"id":77}]}`))
		}
	})
	mux.HandleFunc("GET /user/installations/78/repositories", func(w http.ResponseWriter, r *http.Request) {
		g.asked.Add(1)
		var names []map[string]string
		for _, n := range g.secondRepos {
			names = append(names, map[string]string{"full_name": n})
		}
		if err := json.NewEncoder(w).Encode(map[string]any{"total_count": len(names), "repositories": names}); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	mux.HandleFunc("GET /user/installations/77/repositories", func(w http.ResponseWriter, r *http.Request) {
		g.asked.Add(1)
		if !g.authorised(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		page, err := strconv.Atoi(r.URL.Query().Get("page"))
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)

			return
		}
		var names []map[string]string
		for i := (page - 1) * signInPage; i < min(page*signInPage, g.repos); i++ {
			names = append(names, map[string]string{"full_name": fmt.Sprintf("acme/repo-%d", i)})
		}
		if g.listJSON != "" {
			if _, err := io.WriteString(w, g.listJSON); err != nil {
				w.WriteHeader(http.StatusInternalServerError)
			}

			return
		}
		total := g.repos
		if g.names != nil {
			names, total = nil, len(g.names)
			for _, n := range g.names {
				names = append(names, map[string]string{"full_name": n})
			}
		}
		if g.claimTotal > 0 {
			total = g.claimTotal
		}
		if err := json.NewEncoder(w).Encode(map[string]any{"total_count": total, "repositories": names}); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	g.srv = httptest.NewServer(mux)
	t.Cleanup(g.srv.Close)

	return g
}

// answer writes the fake's body; a write that fails is a client that has gone,
// which the test then reports itself.
func answer(w http.ResponseWriter, body []byte) {
	if _, err := w.Write(body); err != nil {
		_ = err
	}
}

func (g *signInGitHub) authorised(r *http.Request) bool {
	return r.Header.Get("Authorization") == "Bearer ghu_person"
}

func (g *signInGitHub) auth() *UserAuth {
	return NewUserAuthAt(g.srv.URL, g.srv.URL, "Iv23li", ClientSecret("the-client-secret"))
}

// THE AUTHORIZE URL ASKS FOR THE SIGN-IN APP WITH STATE AND A PKCE CHALLENGE.
func TestTheAuthorizeURLCarriesStateAndChallenge(t *testing.T) {
	t.Parallel()

	u, err := url.Parse(NewUserAuth("Iv23li", "s").AuthorizeURL("https://b.example/auth/github/callback", "st", "ch"))
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if u.Host != "github.com" || u.Path != "/login/oauth/authorize" || q.Get("client_id") != "Iv23li" ||
		q.Get("state") != "st" || q.Get("code_challenge") != "ch" || q.Get("code_challenge_method") != "S256" ||
		q.Get("redirect_uri") != "https://b.example/auth/github/callback" || q.Has("client_secret") {
		t.Errorf("authorize URL = %s", u)
	}
}

// AN EXCHANGE SENDS THE CODE, THE VERIFIER AND THE CLIENT'S SECRET, and answers
// the person's tokens with their expiries on the given clock.
func TestAnExchangeAnswersThePersonsTokens(t *testing.T) {
	t.Parallel()

	g := newSignInGitHub(t)
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)
	tok, err := g.auth().Exchange(t.Context(), "the-code", "https://b.example/cb", "the-verifier", now)
	if err != nil {
		t.Fatalf("Exchange: %v", err)
	}
	if tok.Access != "ghu_person" || tok.Refresh != "ghr_person" || !tok.ExpiresAt.Equal(now.Add(8*time.Hour)) ||
		!tok.RefreshExpiresAt.Equal(now.Add(15897600*time.Second)) {
		t.Errorf("token = %+v", tok)
	}
	f := g.gotForm
	if f.Get("code") != "the-code" || f.Get("code_verifier") != "the-verifier" || f.Get("client_id") != "Iv23li" ||
		f.Get("client_secret") != "the-client-secret" || f.Get("redirect_uri") != "https://b.example/cb" {
		t.Errorf("form = %v", f)
	}
}

// GITHUB'S REFUSAL IS A REFUSAL, AND ANYTHING ELSE THAT FAILS IS COULD-NOT-TELL;
// neither repeats what GitHub wrote.
func TestAnExchangeTellsARefusalFromSilence(t *testing.T) {
	t.Parallel()

	// THE ANSWERS GITHUB GAVE, measured 2026-11-29 (the sign-in record): a wrong
	// PKCE verifier is a 400 naming invalid_grant, a spent refresh token a 200
	// naming bad_refresh_token.
	for name, tc := range map[string]struct {
		status  int
		body    string
		refused bool
	}{
		// NOT MEASURED, so could-not-tell: GitHub's documented word for a spent code.
		"a spent code":               {0, `{"error":"bad_verification_code","error_description":"ghu_secret_echo"}`, false},
		"the measured word on a 200": {0, `{"error":"invalid_grant"}`, false},
		"a wrong verifier": {http.StatusBadRequest,
			`{"error":"invalid_grant","error_description":"ghu_secret_echo"}`, true},
		"a 400 naming nothing": {http.StatusBadRequest, `{"message":"ghu_secret_echo"}`, false},
		"a refusal beside a token": {http.StatusBadRequest,
			`{"error":"invalid_grant","access_token":"ghu_x","token_type":"bearer"}`, false},
		"a 502":        {http.StatusBadGateway, `{"error":"ghu_secret_echo"}`, false},
		"not json":     {0, `<html>`, false},
		"no token":     {0, `{"token_type":"bearer"}`, false},
		"another type": {0, `{"access_token":"x","token_type":"mac"}`, false},
	} {
		g := newSignInGitHub(t)
		g.tokenStatus, g.tokenBody = tc.status, tc.body
		_, err := g.auth().Exchange(t.Context(), "c", "r", "v", time.Now())
		if err == nil || errors.Is(err, ErrSignInRefused) != tc.refused || strings.Contains(err.Error(), "ghu_secret_echo") {
			t.Errorf("%s: %v; refused %v", name, err, tc.refused)
		}
	}

	down := newSignInGitHub(t)
	down.srv.Close()
	if _, err := down.auth().Exchange(t.Context(), "c", "r", "v", time.Now()); err == nil || errors.Is(err, ErrSignInRefused) {
		t.Errorf("an unreachable GitHub: %v; want could-not-tell", err)
	}
}

// WHAT A PERSON SEES IS READ WHOLE, PAGE BY PAGE, OR NOT AT ALL.
func TestVisibleRepositoriesAreReadWhole(t *testing.T) {
	t.Parallel()

	g := newSignInGitHub(t)
	g.repos = 250
	repos, err := g.auth().VisibleRepositories(t.Context(), UserToken{Access: "ghu_person"})
	if err != nil || len(repos) != 250 || repos[0] != "acme/repo-0" || repos[249] != "acme/repo-249" {
		t.Fatalf("repositories %d, %v", len(repos), err)
	}

	short := newSignInGitHub(t)
	short.repos, short.claimTotal = 3, 5
	if repos, err := short.auth().VisibleRepositories(t.Context(), UserToken{Access: "ghu_person"}); err == nil ||
		errors.Is(err, ErrSignInAgain) || errors.Is(err, ErrTooManyRepositories) {
		t.Errorf("a list that ended short of its total: %v, %v; want could-not-tell", repos, err)
	}

	many := newSignInGitHub(t)
	many.repos = signInPage*maxRepositoryPages + 1
	if _, err := many.auth().VisibleRepositories(t.Context(), UserToken{Access: "ghu_person"}); !errors.Is(err,
		ErrTooManyRepositories) {
		t.Errorf("more than one read takes: %v", err)
	}
}

// A TOKEN GITHUB REFUSES IS SIGN-IN-AGAIN; ANOTHER STATUS IS COULD-NOT-TELL.
func TestATokenGitHubRefusesMeansSignInAgain(t *testing.T) {
	t.Parallel()

	g := newSignInGitHub(t)
	if _, err := g.auth().User(t.Context(), UserToken{Access: "gho_revoked"}); !errors.Is(err, ErrSignInAgain) {
		t.Errorf("a refused token: %v", err)
	}
	if _, err := g.auth().VisibleRepositories(t.Context(), UserToken{Access: "gho_revoked"}); !errors.Is(err, ErrSignInAgain) {
		t.Errorf("a refused token listing: %v", err)
	}

	g.userStatus = http.StatusBadGateway
	if _, err := g.auth().User(t.Context(), UserToken{Access: "ghu_person"}); err == nil || errors.Is(err, ErrSignInAgain) {
		t.Errorf("a 502: %v; want could-not-tell", err)
	}
	if u, err := newSignInGitHub(t).auth().User(t.Context(), UserToken{Access: "ghu_person"}); err != nil ||
		u.Login != "octocat" || u.ID != 1001 {
		t.Errorf("User = %+v, %v", u, err)
	}
}

// A SPENT REFRESH TOKEN IS SIGN-IN-AGAIN, as GitHub answered one on 2026-11-29:
// a 200 naming bad_refresh_token.
func TestASpentRefreshTokenMeansSignInAgain(t *testing.T) {
	t.Parallel()

	g := newSignInGitHub(t)
	g.tokenBody = `{"error":"bad_refresh_token","error_description":"The refresh token passed is incorrect or expired."}`
	if _, err := g.auth().Refresh(t.Context(), UserToken{Access: "x", Refresh: "ghr_spent"}, time.Now()); !errors.Is(err,
		ErrSignInAgain) {
		t.Errorf("a spent refresh token: %v; want sign-in-again", err)
	}
}

// A REFRESH REFUSED FOR THE APP IS NOT THE PERSON REFUSED: only the refusals
// measured to be the person's end their sign-in, since that ends every grant they
// approved; an App's credentials GitHub does not take are could-not-tell.
func TestARefreshRefusedForTheAppIsCouldNotTell(t *testing.T) {
	t.Parallel()

	for _, word := range []string{"incorrect_client_credentials", "unsupported_grant_type", "invalid_grant",
		"ghu_secret_echo_in_the_word"} {
		g := newSignInGitHub(t)
		g.tokenBody = `{"error":"` + word + `","error_description":"ghu_secret_echo"}`
		_, err := g.auth().Refresh(t.Context(), UserToken{Access: "x", Refresh: "ghr_live"}, time.Now())
		if err == nil || errors.Is(err, ErrSignInAgain) || strings.Contains(err.Error(), "ghu_secret_echo") ||
			strings.Contains(err.Error(), word) {
			t.Errorf("a refresh refused with %s: %v; want could-not-tell, quoting nothing", word, err)
		}
	}

	// AN EXCHANGE REFUSED FOR THE APP is could-not-tell too, never the person
	// declining.
	g := newSignInGitHub(t)
	g.tokenBody = `{"error":"incorrect_client_credentials"}`
	if _, err := g.auth().Exchange(t.Context(), "c", "r", "v", time.Now()); err == nil || errors.Is(err, ErrSignInRefused) {
		t.Errorf("an exchange refused for the App: %v; want could-not-tell", err)
	}
}

// A REFRESH WITH NO REFRESH TOKEN ASKS NOBODY.
func TestARefreshWithoutARefreshTokenAsksNobody(t *testing.T) {
	t.Parallel()

	g := newSignInGitHub(t)
	if _, err := g.auth().Refresh(t.Context(), UserToken{Access: "x"}, time.Now()); !errors.Is(err, ErrNoRefreshToken) ||
		errors.Is(err, ErrSignInAgain) || g.asked.Load() != 0 {
		t.Errorf("Refresh = %v after %d requests", err, g.asked.Load())
	}
}

// A PERSON'S TOKENS AND THE CLIENT SECRET NEVER RENDER.
func TestAPersonsTokensNeverRender(t *testing.T) {
	t.Parallel()

	tok := UserToken{Access: "ghu_person", Refresh: "ghr_person"}
	body, err := json.Marshal(tok)
	if err != nil {
		t.Fatal(err)
	}
	for name, out := range map[string]string{"%v": fmt.Sprintf("%v", tok), "%+v": fmt.Sprintf("%+v", tok),
		"%#v": fmt.Sprintf("%#v", tok), "json": string(body), "secret": fmt.Sprint(ClientSecret("the-client-secret"))} { //nolint:gocritic // the fmt verbs are what is under test
		if strings.Contains(out, "ghu_person") || strings.Contains(out, "ghr_person") ||
			strings.Contains(out, "the-client-secret") || !strings.Contains(out, "[redacted]") {
			t.Errorf("%s rendered %q", name, out)
		}
	}
}

// A LIST OF REPOSITORIES THAT REPEATS ONE, OR NAMES ONE BADLY, IS COULD-NOT-TELL:
// a count that reaches the total may still have missed one, and an answer GitHub
// did not give whole is never a shorter scope.
func TestAListThatRepeatsOrMisnamesIsCouldNotTell(t *testing.T) {
	t.Parallel()

	for name, names := range map[string][]string{
		"a repeat":        {"acme/web", "acme/api", "ACME/web"},
		"an owner alone":  {"acme/web", "acme/"},
		"a name alone":    {"acme/web", "/web"},
		"a path":          {"acme/web", "acme/web/extra"},
		"a space":         {"acme/web", "acme/ "},
		"a leading space": {"acme/web", " acme/api"},
		"a dot":           {"acme/web", "acme/."},
		"two dots":        {"acme/web", "acme/.."},
		"a next line":     {"acme/web", "acme/app\u0085"},
		"a no-break":      {"acme/web", "acme/app\u00a0"},
		"a kelvin sign":   {"acme/web", "\u212acme/app"},
	} {
		g := newSignInGitHub(t)
		g.names = names
		got, err := g.auth().VisibleRepositories(t.Context(), UserToken{Access: "ghu_person"})
		if err == nil || errors.Is(err, ErrSignInAgain) {
			t.Errorf("%s: %v, %v; want could-not-tell", name, got, err)
		}
	}

	g := newSignInGitHub(t)
	g.names = []string{"acme/web", "acme/api"}
	if got, err := g.auth().VisibleRepositories(t.Context(), UserToken{Access: "ghu_person"}); err != nil ||
		len(got) != 2 {
		t.Errorf("a whole list: %v, %v", got, err)
	}
}

// A SPENT REFRESH TOKEN ON ANY OTHER STATUS, OR BESIDE A TOKEN, IS NOT THE REFUSAL
// MEASURED, and is could-not-tell.
func TestARefreshRefusalIsTheMeasuredStatusAndWord(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		status int
		body   string
	}{
		"on a 400":         {http.StatusBadRequest, `{"error":"bad_refresh_token"}`},
		"beside a token":   {0, `{"error":"bad_refresh_token","access_token":"ghu_x","token_type":"bearer"}`},
		"beside a refresh": {0, `{"error":"bad_refresh_token","refresh_token":"ghr_x"}`},
	} {
		g := newSignInGitHub(t)
		g.tokenStatus, g.tokenBody = tc.status, tc.body
		_, err := g.auth().Refresh(t.Context(), UserToken{Access: "x", Refresh: "ghr_live"}, time.Now())
		if err == nil || errors.Is(err, ErrSignInAgain) {
			t.Errorf("a spent refresh token %s: %v; want could-not-tell", name, err)
		}
	}
}

// A LIST WITHOUT ITS ARRAY IS NO LIST, however its count reads: could-not-tell,
// never an empty scope.
func TestAListWithoutItsArrayIsNoList(t *testing.T) {
	t.Parallel()

	for _, body := range []string{`{"total_count":0}`, `{"total_count":0,"repositories":null}`} {
		g := newSignInGitHub(t)
		g.listJSON = body
		if got, err := g.auth().VisibleRepositories(t.Context(), UserToken{Access: "ghu_person"}); err == nil {
			t.Errorf("a list answered %s: %v; want could-not-tell", body, got)
		}
	}

	g := newSignInGitHub(t)
	g.listJSON = `{"total_count":0,"repositories":[]}`
	if got, err := g.auth().VisibleRepositories(t.Context(), UserToken{Access: "ghu_person"}); err != nil ||
		len(got) != 0 {
		t.Errorf("an empty list: %v, %v", got, err)
	}
}

// THE AUTHORISER AND A TOKEN ANSWER RENDER NOTHING OF THEIR SECRETS.
func TestTheAuthoriserAndItsAnswersRenderNoSecret(t *testing.T) {
	t.Parallel()

	u := NewUserAuth("Iv23li", ClientSecret("s3cret-client"))
	a := tokenAnswer{AccessToken: "s3cret-access", RefreshToken: "s3cret-refresh"}
	for _, rendered := range []string{fmt.Sprintf("%+v", u), fmt.Sprintf("%#v", *u), fmt.Sprintf("%d", *u),
		fmt.Sprintf("%+v", a), fmt.Sprintf("%#v", a), fmt.Sprintf("%d", a)} {
		if strings.Contains(rendered, "s3cret") {
			t.Errorf("a secret rendered: %s", rendered)
		}
	}
}

// A NAME OF AN UNUSUAL BUT REAL SHAPE IS TAKEN: a managed user's owner with an
// underscore, a repository with dots.
func TestAnUnusualButRealNameIsTaken(t *testing.T) {
	t.Parallel()

	g := newSignInGitHub(t)
	g.names = []string{"mona_acme/web", "acme/web.github.io", "acme/.github"}
	if got, err := g.auth().VisibleRepositories(t.Context(), UserToken{Access: "ghu_person"}); err != nil ||
		len(got) != 3 {
		t.Errorf("names of real shapes: %v, %v", got, err)
	}
}

// A REPOSITORY LISTED BY TWO INSTALLATIONS, OR INSTALLATIONS WITHOUT THEIR ARRAY,
// IS COULD-NOT-TELL.
func TestInstallationsThatOverlapOrLackTheirArrayAreCouldNotTell(t *testing.T) {
	t.Parallel()

	g := newSignInGitHub(t)
	g.names = []string{"acme/web"}
	g.secondRepos = []string{"ACME/web"}
	if got, err := g.auth().VisibleRepositories(t.Context(), UserToken{Access: "ghu_person"}); err == nil {
		t.Errorf("a repository two installations list: %v; want could-not-tell", got)
	}

	for _, body := range []string{`{"total_count":0}`, `{"total_count":1,"installations":[{"id":78}],` +
		`"installations":[{"id":77}]}`} {
		g := newSignInGitHub(t)
		g.installationsJSON = body
		if got, err := g.auth().VisibleRepositories(t.Context(), UserToken{Access: "ghu_person"}); err == nil {
			t.Errorf("installations answered %s: %v; want could-not-tell", body, got)
		}
	}
}

// A TOKEN ANSWER THAT NAMES A MEMBER TWICE IS CONTRADICTORY: a spent refresh token
// beside a token named and then emptied refuses nobody.
func TestATokenAnswerThatNamesAMemberTwiceIsCouldNotTell(t *testing.T) {
	t.Parallel()

	g := newSignInGitHub(t)
	g.tokenBody = `{"access_token":"ghu_x","error":"bad_refresh_token","ACCESS_TOKEN":""}`
	if _, err := g.auth().Refresh(t.Context(), UserToken{Access: "x", Refresh: "ghr_live"}, time.Now()); err == nil ||
		errors.Is(err, ErrSignInAgain) {
		t.Errorf("a contradictory refresh answer: %v; want could-not-tell", err)
	}
}

// A TOKEN ANSWER SERIALISED OR LOGGED RENDERS NOTHING OF ITS TOKENS.
func TestATokenAnswerSerialisedRendersNoSecret(t *testing.T) {
	t.Parallel()

	a := tokenAnswer{AccessToken: "s3cret-access", RefreshToken: "s3cret-refresh"}
	body, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	var logged strings.Builder
	slog.New(slog.NewJSONHandler(&logged, nil)).Info("x", "answer", a)
	if strings.Contains(string(body), "s3cret") || strings.Contains(logged.String(), "s3cret") {
		t.Errorf("a token answer rendered its tokens: %s %s", body, logged.String())
	}
}

// AN ANSWER THAT NAMES A MEMBER TWICE AT ANY DEPTH, OR BY A NAME GO'S DECODER
// FOLDS, IS COULD-NOT-TELL, the person's own record included.
func TestAnAnswerNamingAMemberTwiceAnywhereIsCouldNotTell(t *testing.T) {
	t.Parallel()

	for _, body := range []string{
		`{"total_count":1,"repositories":[{"full_name":"acme/a","FULL_NAME":"acme/b"}]}`,
		`{"total_count":1,"repositories":[{"full_name":"acme/a","full_n\u0061me":"acme/b"}]}`,
		`{"total_count":1,"repositories":[{"full_name":"acme/a"}],"repo\u017fitories":[{"full_name":"acme/b"}]}`,
	} {
		g := newSignInGitHub(t)
		g.listJSON = body
		if got, err := g.auth().VisibleRepositories(t.Context(), UserToken{Access: "ghu_person"}); err == nil {
			t.Errorf("a list %s: %v; want could-not-tell", body, got)
		}
	}

	g := newSignInGitHub(t)
	g.userJSON = `{"login":"octocat","id":1001,"LOGIN":"hubot"}`
	if got, err := g.auth().User(t.Context(), UserToken{Access: "ghu_person"}); err == nil {
		t.Errorf("a person's record naming its login twice was read as %v", got)
	}
	if uniqueKeys([]byte(`{"a":` + strings.Repeat("[", maxAnswerDepth+1) + strings.Repeat("]", maxAnswerDepth+1) + `}`)) {
		t.Error("an answer deeper than any of GitHub's was followed")
	}
	if !uniqueKeys([]byte(`{"login":"octocat","id":1001,"extension":1e400}`)) {
		t.Error("a number past float64 in a member billet does not read refused the answer")
	}
	if !uniqueKeys([]byte(`{"login":"octocat","id":1001,"plan":{"name":"free"},"orgs":[{"login":"a"},{"login":"b"}]}`)) {
		t.Error("a person's record with the same member in two objects was refused")
	}
}

// A REPOSITORY A PAGE REPEATS is could-not-tell at once, never the definite answer
// that the person sees more than billet reads.
func TestARepeatedPageIsCouldNotTellBeforeThePageBound(t *testing.T) {
	t.Parallel()

	// A WHOLE PAGE, so the read goes on to the next, which repeats it.
	g := newSignInGitHub(t)
	for i := range signInPage {
		g.names = append(g.names, fmt.Sprintf("acme/web-%d", i))
	}
	g.claimTotal = 1 << 30
	_, err := g.auth().VisibleRepositories(t.Context(), UserToken{Access: "ghu_person"})
	if err == nil || errors.Is(err, ErrTooManyRepositories) {
		t.Errorf("pages that repeat one repository: %v; want could-not-tell", err)
	}
}

// A USER CREDENTIAL RENDERS NOTHING under any verb, a mismatched one included.
func TestAUserCredentialRendersNothingUnderAnyVerb(t *testing.T) {
	t.Parallel()

	for _, verb := range []string{"%d", "%x", "%q", "%v", "%s", "%#v"} {
		if got := fmt.Sprintf(verb, UserCredential("s3cret-user")); strings.Contains(got, "s3cret") ||
			strings.Contains(got, "73336372") {
			t.Errorf("%s rendered %q", verb, got)
		}
	}
}
