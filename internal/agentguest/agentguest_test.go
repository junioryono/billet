package agentguest

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
)

const theToken = "mmds-session-token"

// mmdsV2 answers as Firecracker's V2 service does: a PUT for a token, then GETs that
// carry it; a GET without it is refused.
func mmdsV2(t *testing.T, values map[string]string) (*httptest.Server, *atomic.Int32) {
	t.Helper()

	var gets atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut && r.URL.Path == "/latest/api/token":
			if r.Header.Get("X-Metadata-Token-Ttl-Seconds") == "" {
				w.WriteHeader(http.StatusBadRequest)

				return
			}

			if _, err := w.Write([]byte(theToken)); err != nil {
				t.Errorf("answer a token: %v", err)
			}
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/latest/meta-data/billet/"):
			gets.Add(1)

			if r.Header.Get("X-Metadata-Token") != theToken {
				w.WriteHeader(http.StatusUnauthorized)

				return
			}

			v, ok := values[strings.TrimPrefix(r.URL.Path, "/latest/meta-data/billet/")]
			if !ok {
				w.WriteHeader(http.StatusNotFound)

				return
			}

			if _, err := w.Write([]byte(v)); err != nil {
				t.Errorf("answer a key: %v", err)
			}
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(srv.Close)

	return srv, &gets
}

func TestAKeyIsReadWithASessionToken(t *testing.T) {
	t.Parallel()

	srv, _ := mmdsV2(t, map[string]string{agentauth.MetadataRepositoryToken: `{"repository":"o/r"}`})

	got, err := MMDS{Base: srv.URL}.Read(t.Context(), agentauth.MetadataRepositoryToken)
	if err != nil || got != `{"repository":"o/r"}` {
		t.Fatalf("Read = %q, %v", got, err)
	}
}

// AN ANSWER IS FINAL: a key the service does not hold is ErrNotSent at once, and an
// answer too large is refused, neither asked again.
func TestAnAnswerIsNotAskedAgain(t *testing.T) {
	t.Parallel()

	srv, gets := mmdsV2(t, map[string]string{"big": strings.Repeat("x", maxValue+1)})
	m := MMDS{Base: srv.URL, Budget: 10 * time.Second}

	if _, err := m.Read(t.Context(), "absent"); !errors.Is(err, ErrNotSent) {
		t.Errorf("an absent key = %v, want ErrNotSent", err)
	}

	if _, err := m.Read(t.Context(), "big"); err == nil {
		t.Error("an answer over the bound was accepted")
	}

	if gets.Load() != 2 {
		t.Errorf("answers were asked again: %d reads", gets.Load())
	}
}

// NO ANSWER IS ASKED AGAIN WITHIN THE BUDGET, AND THEN SAYS IT NEVER CAME: counted,
// and the whole budget waited, which holds however loaded the machine is.
func TestNoAnswerIsAskedAgainUntilTheBudgetEnds(t *testing.T) {
	t.Parallel()

	var asked atomic.Int32

	unanswered := roundTrip(func(*http.Request) (*http.Response, error) {
		asked.Add(1)

		return nil, errors.New("connection refused")
	})

	budget := 1200 * time.Millisecond
	started := time.Now()

	_, err := MMDS{Base: "http://169.254.169.254", Client: &http.Client{Transport: unanswered}, Budget: budget}.
		Read(t.Context(), "absent")
	if err == nil || errors.Is(err, ErrNotSent) || !strings.Contains(err.Error(), "never answered") {
		t.Errorf("an unreachable service = %v, want could-not-ask", err)
	}

	if asked.Load() < 2 {
		t.Errorf("an unanswered read was asked %d times", asked.Load())
	}

	if took := time.Since(started); took < budget {
		t.Errorf("it gave up after %s, within its %s budget", took, budget)
	}
}

// roundTrip is a transport that answers as f does, so no address is ever dialled.
type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// THE HOME IS MOUNTED SECURE, ITS OWN, BOUNDED AND RECOVERING: the kernel client is given
// exactly these options beside its monitors and key, recover_session=clean among them, so
// a client the MDS blocklisted after a long drop reconnects by itself (2026-12-02).
func TestTheHomeIsMountedWithTheseOptions(t *testing.T) {
	t.Parallel()

	want := []string{"ms_mode=secure", "noshare", "mount_timeout=15", "recover_session=clean"}
	if got := mountOptions(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("the home's mount options are %q, want %q", got, want)
	}
}

// AN NFS HOME IS MOUNTED NFS 4.1 OVER TCP AT ITS SERVER'S PORT, HARD, WITH AWS'S TIMEOUTS
// FOR EFS, FROM A RESERVED PORT: exactly these options, and never noresvport, since the
// node's tunnel carries only a connection from a port only root in the guest can bind.
func TestAnNFSHomeIsMountedWithTheseOptions(t *testing.T) {
	t.Parallel()

	want := []string{"vers=4.1", "proto=tcp", "port=2049", "addr=172.16.0.1", "hard", "timeo=600", "retrans=2",
		"rsize=1048576", "wsize=1048576"}
	if got := nfsMountOptions("172.16.0.1", 2049); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("an nfs home's mount options are %q, want %q", got, want)
	}
}

// A HOME OF A KIND THE GUEST DOES NOT MOUNT, OR AN NFS HOME NAMING NO SERVER, IS REFUSED
// BEFORE ANYTHING IS MOUNTED.
func TestAnNFSHomeNamingNoServerIsRefused(t *testing.T) {
	t.Parallel()

	home := agentauth.GuestHome{Kind: agentauth.HomeKindNFS, NFS: &agentauth.NFSHome{Port: agentauth.NFSPort,
		FileSystem: "fs-0123456789abcdef0", AccessPoint: "fsap-0123456789abcdef0", UID: 1_000_000_001}}

	err := MountHome(home, filepath.Join(t.TempDir(), "home"), HomeOwner{UID: 1001, GID: 1001})
	if err == nil || !strings.Contains(err.Error(), "names no server") {
		t.Errorf("an nfs home naming no server answered %v, want it refused", err)
	}
}
