package awsefs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/awscreds"
	"github.com/junioryono/billet/internal/awssig"
	"github.com/junioryono/billet/internal/efshome"
)

const testFS = "fs-0123456789abcdef0"

func newTestClient(srv *httptest.Server) *Client {
	c := New("us-west-2", srv.URL, awscreds.Static(awssig.Credentials{AccessKeyID: "AKIDEXAMPLE",
		SecretAccessKey: "caller-secret"}), srv.Client())
	c.sleep = func(context.Context, time.Duration) error { return nil }

	return c
}

// requireSigned fails a request that is not SigV4-signed for EFS.
func requireSigned(t *testing.T, r *http.Request) {
	t.Helper()

	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 ") || !strings.Contains(auth, "/us-west-2/elasticfilesystem/aws4_request") {
		t.Errorf("the request is not signed for EFS: %q", auth)
	}
}

const describedPoint = `{"AccessPointId":"fsap-0123456789abcdef0",
 "AccessPointArn":"arn:aws:elasticfilesystem:us-west-2:123456789012:access-point/fsap-0123456789abcdef0",
 "ClientToken":"tok","FileSystemId":"fs-0123456789abcdef0","LifeCycleState":"available",
 "PosixUser":{"Uid":1000000001,"Gid":1000000001},
 "RootDirectory":{"Path":"/homes/42/7","CreationInfo":{"OwnerUid":1000000001,"OwnerGid":1000000001,"Permissions":"0700"}},
 "Tags":[{"Key":"Name","Value":"billet-home-42-7"}]}`

// CREATE SENDS THE SPEC, NOTHING WIDER, and what EFS answered is what Prove reads.
func TestCreateAccessPointSendsTheSpecAndReturnsTheDescription(t *testing.T) {
	t.Parallel()

	var sent map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requireSigned(t, r)

		if r.Method != http.MethodPost || r.URL.Path != "/2015-02-01/access-points" {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}

		if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
			t.Errorf("the body is not JSON: %v", err)
		}

		_, _ = io.WriteString(w, describedPoint) //nolint:errcheck // the client's answer is the assertion
	}))
	t.Cleanup(srv.Close)

	owner := agentauth.Owner{Org: 42, User: 7}
	spec := efshome.HomeSpec(testFS, owner, 1000000001)

	ap, err := newTestClient(srv).CreateAccessPoint(t.Context(), spec, "tok",
		map[string]string{"Name": "billet-home-42-7", "billet:deployment": "d1"})
	if err != nil {
		t.Fatalf("CreateAccessPoint: %v", err)
	}

	want := `{"ClientToken":"tok","FileSystemId":"fs-0123456789abcdef0","PosixUser":{"Gid":1000000001,"Uid":1000000001},` +
		`"RootDirectory":{"CreationInfo":{"OwnerGid":1000000001,"OwnerUid":1000000001,"Permissions":"0700"},` +
		`"Path":"/homes/42/7"},"Tags":[{"Key":"Name","Value":"billet-home-42-7"},{"Key":"billet:deployment","Value":"d1"}]}`

	got, err := json.Marshal(sent)
	if err != nil {
		t.Fatal(err)
	}

	if string(got) != want {
		t.Errorf("the request is\n%s\nnot\n%s", got, want)
	}

	if err := spec.Prove(ap); err != nil {
		t.Errorf("what EFS answered did not prove: %v", err)
	}

	if ap.Tags["Name"] != "billet-home-42-7" {
		t.Errorf("the tags were not read: %v", ap.Tags)
	}
}

func TestRefusalsAreReadByTheirCode(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"no policy", 404, `{"ErrorCode":"PolicyNotFound","Message":"None"}`, ErrPolicyNotFound},
		{"made already", 409, `{"ErrorCode":"AccessPointAlreadyExists","Message":"x","AccessPointId":"fsap-0123456789abcdef0"}`, ErrAlreadyExists},
		{"no file system", 404, `{"ErrorCode":"FileSystemNotFound","Message":"x"}`, ErrFileSystemNotFound},
		{"lowercase fields", 404, `{"code":"PolicyNotFound","message":"x"}`, ErrPolicyNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body) //nolint:errcheck // the client's answer is the assertion
			}))
			t.Cleanup(srv.Close)

			_, err := newTestClient(srv).FileSystemPolicy(t.Context(), testFS)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}

			if api, ok := errors.AsType[*APIError](err); ok && errors.Is(tc.want, ErrAlreadyExists) &&
				api.AccessPointID != "fsap-0123456789abcdef0" {
				t.Errorf("the access point EFS named was not kept: %+v", api)
			}

			if errors.Is(err, ErrAccessPointNotFound) {
				t.Error("one code matched another's sentinel")
			}
		})
	}
}

// A THROTTLE OR A 5XX IS ASKED AGAIN, AT MOST maxAttempts TIMES; A 4XX IS ANSWERED AT
// ONCE.
func TestOnlyAThrottleOrA5xxIsAskedAgain(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		status    int
		code      string
		wantCalls int32
	}{
		{500, "InternalServerError", maxAttempts},
		{429, "ThrottlingException", maxAttempts},
		{400, "ThrottlingException", maxAttempts},
		{403, "AccessDeniedException", 1},
	} {
		var calls atomic.Int32

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.WriteHeader(tc.status)
			_, _ = fmt.Fprintf(w, `{"ErrorCode":%q,"Message":"m"}`, tc.code)
		}))

		_, err := newTestClient(srv).DescribeFileSystem(t.Context(), testFS)
		srv.Close()

		if err == nil || calls.Load() != tc.wantCalls {
			t.Errorf("%d %s: %d calls, err %v", tc.status, tc.code, calls.Load(), err)
		}
	}
}

func TestARedirectIsNeverFollowed(t *testing.T) {
	t.Parallel()

	var followed atomic.Bool

	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { followed.Store(true) }))
	t.Cleanup(elsewhere.Close)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL+"/2015-02-01/access-points", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(srv.Close)

	_, err := newTestClient(srv).CreateAccessPoint(t.Context(), efshome.HomeSpec(testFS, agentauth.Owner{Org: 1, User: 2},
		1000000001), "tok", nil)
	if !errors.Is(err, ErrRedirected) {
		t.Fatalf("err = %v, want ErrRedirected", err)
	}

	if followed.Load() {
		t.Error("the redirect was followed, replaying the create")
	}
}

// A LISTING FOLLOWS EVERY PAGE, by the token or marker EFS answered.
func TestListingsFollowEveryPage(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requireSigned(t, r)

		q := r.URL.Query()
		if q.Get("FileSystemId") != testFS {
			t.Errorf("asked about %q", q.Get("FileSystemId"))
		}

		switch r.URL.Path {
		case "/2015-02-01/access-points":
			if q.Get("NextToken") == "" {
				_, _ = io.WriteString(w, `{"AccessPoints":[`+describedPoint+`],"NextToken":"p2"}`) //nolint:errcheck // the client's answer is the assertion

				return
			}

			_, _ = io.WriteString(w, `{"AccessPoints":[`+strings.Replace(describedPoint, "abcdef0\"", "abcdef1\"", 1)+`]}`) //nolint:errcheck // the client's answer is the assertion
		case "/2015-02-01/mount-targets":
			if q.Get("Marker") == "" {
				_, _ = io.WriteString(w, `{"MountTargets":[{"MountTargetId":"fsmt-1","FileSystemId":"fs-0123456789abcdef0","IpAddress":"10.2.1.10","LifeCycleState":"available","AvailabilityZoneName":"us-west-2a"}],"NextMarker":"m2"}`) //nolint:errcheck // the client's answer is the assertion

				return
			}

			_, _ = io.WriteString(w, `{"MountTargets":[{"MountTargetId":"fsmt-2","FileSystemId":"fs-0123456789abcdef0","IpAddress":"10.2.2.10","LifeCycleState":"available","AvailabilityZoneName":"us-west-2b"}]}`) //nolint:errcheck // the client's answer is the assertion
		default:
			t.Errorf("unexpected %s", r.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)

	c := newTestClient(srv)

	aps, err := c.AccessPoints(t.Context(), testFS)
	if err != nil || len(aps) != 2 || aps[1].ID != "fsap-0123456789abcdef1" {
		t.Fatalf("AccessPoints = %+v, %v", aps, err)
	}

	mts, err := c.MountTargets(t.Context(), testFS)
	if err != nil || len(mts) != 2 || mts[1].IP != "10.2.2.10" {
		t.Fatalf("MountTargets = %+v, %v", mts, err)
	}
}

func TestDescribeRefusesAnAnswerAboutAnotherResource(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/2015-02-01/file-systems":
			_, _ = io.WriteString(w, `{"FileSystems":[{"FileSystemId":"fs-11111111111111111","Encrypted":true}]}`) //nolint:errcheck // the client's answer is the assertion
		default:
			_, _ = io.WriteString(w, `{"AccessPoints":[]}`) //nolint:errcheck // the client's answer is the assertion
		}
	}))
	t.Cleanup(srv.Close)

	c := newTestClient(srv)

	if _, err := c.DescribeFileSystem(t.Context(), testFS); err == nil {
		t.Error("another file system's description was taken for this one")
	}

	if _, err := c.DescribeAccessPoint(t.Context(), "fsap-0123456789abcdef0"); err == nil {
		t.Error("an empty answer was taken for the access point")
	}
}

// AN ERROR NEVER QUOTES THE CALLER'S SECRET OR SESSION TOKEN, even from an endpoint that
// echoes them, and the client renders without its credential source.
func TestNothingRendersTheCallersSecret(t *testing.T) {
	t.Parallel()

	const (
		secret = "caller-secret-DO-NOT-LEAK"
		token  = "caller-session-token-DO-NOT-LEAK"
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)

		// THE TOKEN AS JSON MAY SPELL IT, every character escaped, which a byte search of
		// the body does not find and the decoder restores.
		escaped := ""
		for _, ch := range r.Header.Get("X-Amz-Security-Token") {
			escaped += fmt.Sprintf("\\u%04x", ch)
		}

		_, _ = fmt.Fprintf(w, `{"ErrorCode":"AccessDeniedException","Message":"token %s secret %s"}`, escaped, secret)
	}))
	t.Cleanup(srv.Close)

	c := New("us-west-2", srv.URL, awscreds.Static(awssig.Credentials{AccessKeyID: "AKIDEXAMPLE",
		SecretAccessKey: secret, SessionToken: token}), srv.Client())
	c.sleep = func(context.Context, time.Duration) error { return nil }

	_, err := c.DescribeFileSystem(t.Context(), testFS)
	if err == nil {
		t.Fatal("a refusal was accepted")
	}

	if !strings.Contains(err.Error(), "token [redacted]") {
		t.Errorf("the endpoint did not echo the token, so this test proves nothing: %v", err)
	}

	for _, out := range []string{err.Error(), fmt.Sprintf("%v %+v %#v", c, c, *c)} {
		if strings.Contains(out, secret) || strings.Contains(out, token) {
			t.Errorf("a rendering carries the caller's credential: %s", out)
		}
	}
}

// A LISTING THAT SAYS NOTHING IS NOT AN EMPTY ONE, and one naming another file system's
// access point is refused.
func TestAListingWithoutItsListIsRefused(t *testing.T) {
	t.Parallel()

	for name, body := range map[string]string{
		"no list":               `{}`,
		"a null list":           `{"AccessPoints":null}`,
		"another file system's": `{"AccessPoints":[` + strings.Replace(describedPoint, testFS, "fs-11111111111111111", 1) + `]}`,
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, body) //nolint:errcheck // the client's answer is the assertion
		}))

		_, err := newTestClient(srv).AccessPoints(t.Context(), testFS)
		srv.Close()

		if err == nil {
			t.Errorf("%s: a listing was answered", name)
		}
	}
}

// A REFUSAL'S ACCESS POINT ID IS KEPT ONLY WHEN IT IS ONE, since it is asked about and
// printed after.
func TestARefusalNamingNoAccessPointIsKeptNamingNone(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, `{"ErrorCode":"AccessPointAlreadyExists","Message":"m","AccessPointId":"../x anything"}`) //nolint:errcheck // the client's answer is the assertion
	}))
	t.Cleanup(srv.Close)

	_, err := newTestClient(srv).CreateAccessPoint(t.Context(), efshome.HomeSpec(testFS, agentauth.Owner{Org: 1, User: 2},
		1000000001), "tok", nil)

	var api *APIError
	if !errors.As(err, &api) || api.Code != "AccessPointAlreadyExists" || api.AccessPointID != "" {
		t.Fatalf("a 409 naming no access point = %+v, want one naming none", err)
	}
}

// A MOUNT TARGET LISTING WITHOUT ITS LIST, OR NAMING ANOTHER FILE SYSTEM'S, IS REFUSED.
func TestAMountTargetListingThatIsNotOneIsRefused(t *testing.T) {
	t.Parallel()

	for name, body := range map[string]string{
		"no list":               `{}`,
		"another file system's": `{"MountTargets":[{"MountTargetId":"fsmt-1","FileSystemId":"fs-11111111111111111","IpAddress":"10.2.1.10","LifeCycleState":"available"}]}`,
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, body) //nolint:errcheck // the client's answer is the assertion
		}))

		_, err := newTestClient(srv).MountTargets(t.Context(), testFS)
		srv.Close()

		if err == nil {
			t.Errorf("%s: answered", name)
		}
	}
}
