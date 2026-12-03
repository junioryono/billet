//go:build linux

package guest

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"io"
	"io/fs"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/guestsecrets"
)

// helperEnv, set, makes this test binary `billet guest` itself: git runs it as its
// credential helper, so the helper under test is the one billet ships, reading the token
// where the receiver's Store wrote it.
const helperEnv = "BILLET_TEST_GUEST_REPOSITORY_TOKEN_HELPER"

func TestMain(m *testing.M) {
	if os.Getenv(helperEnv) == "1" {
		env := cli.Env{Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr, Getenv: os.Getenv}
		if err := Run(context.Background(), env, os.Args[1:]); err != nil {
			if _, werr := os.Stderr.WriteString(err.Error() + "\n"); werr != nil {
				os.Exit(2)
			}

			os.Exit(1)
		}

		os.Exit(0)
	}

	os.Exit(m.Run())
}

// gitHub is a git server answering as github.com does, over TLS under a test CA, behind a
// proxy git reaches github.com:443 through: every request asks for Basic credentials, and
// only x-access-token with the token it expects is served.
type gitHub struct {
	root  string
	ca    string
	proxy string
	// want is the token the server takes now; authed counts the requests it took, and
	// connects the proxy's tunnels to github.com:443.
	want     atomic.Value
	authed   atomic.Int64
	connects atomic.Int64
	// next, when set, is a helper git is configured to ask after billet's, and
	// withoutBillet leaves billet's out, the control that next answers.
	next          string
	withoutBillet bool
}

func newGitHub(t *testing.T) *gitHub {
	t.Helper()

	if os.Geteuid() == 0 {
		t.Skip("git runs as the checkout's owner, and the store's values are the test's own account's")
	}

	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("no git on this host")
	}

	execPath, err := exec.CommandContext(t.Context(), gitPath, "--exec-path").Output()
	if err != nil {
		t.Skip("git has no exec path here")
	}

	backend := filepath.Join(strings.TrimSpace(string(execPath)), "git-http-backend")
	if _, err := os.Stat(backend); err != nil {
		t.Skip("no git-http-backend on this host")
	}

	g := &gitHub{root: t.TempDir()}
	g.want.Store("")

	// THE REPOSITORY, its main holding one commit, taking pushes over HTTP.
	work := filepath.Join(t.TempDir(), "work")
	plainGit(t, "", "init", "-q", "-b", "main", work)
	plainGit(t, work, "commit", "-q", "--allow-empty", "-m", "first")

	bare := filepath.Join(g.root, "acme", "widgets.git")
	plainGit(t, "", "clone", "-q", "--bare", work, bare)
	plainGit(t, bare, "config", "http.receivepack", "true")

	cert, caPEM := githubCertificate(t)
	g.ca = filepath.Join(t.TempDir(), "ca.pem")

	if err := os.WriteFile(g.ca, caPEM, 0o600); err != nil {
		t.Fatal(err)
	}

	cgiBackend := &cgi.Handler{Path: backend, Env: []string{"GIT_PROJECT_ROOT=" + g.root, "GIT_HTTP_EXPORT_ALL=1"}}

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, _ := g.want.Load().(string) //nolint:errcheck // a test's token, always a string; empty takes none
		want := "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+token))
		if r.Header.Get("Authorization") != want {
			w.Header().Set("WWW-Authenticate", `Basic realm="GitHub"`)
			http.Error(w, "authentication required", http.StatusUnauthorized)

			return
		}

		g.authed.Add(1)
		cgiBackend.ServeHTTP(w, r)
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	g.proxy = connectProxy(t, srv.Listener.Addr().String(), &g.connects)

	return g
}

// githubCertificate is a certificate for github.com, and the PEM of the CA that signed it.
func githubCertificate(t *testing.T) (tls.Certificate, []byte) {
	t.Helper()

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	ca := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "billet test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true,
		KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true}

	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "github.com"},
		DNSNames: []string{"github.com"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}

	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, ca, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}

	return tls.Certificate{Certificate: [][]byte{leafDER}, PrivateKey: leafKey},
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
}

// connectProxy is an HTTP proxy that tunnels a CONNECT to github.com:443, and nothing else,
// to upstream, counting each: so git's URL, its TLS name and its credential request all say
// github.com while the server is the test's.
func connectProxy(t *testing.T, upstream string, connects *atomic.Int64) string {
	t.Helper()

	ctx := context.WithoutCancel(t.Context())

	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup

	t.Cleanup(func() {
		if err := ln.Close(); err != nil {
			t.Errorf("close the proxy: %v", err)
		}

		wg.Wait()
	})

	wg.Go(func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}

			wg.Go(func() { tunnel(ctx, conn, upstream, connects) })
		}
	})

	return "http://" + ln.Addr().String()
}

// tunnel serves one CONNECT. Its errors end the tunnel, and git, the far end, says so.
func tunnel(ctx context.Context, conn net.Conn, upstream string, connects *atomic.Int64) {
	defer conn.Close()

	if err := conn.SetDeadline(time.Now().Add(time.Minute)); err != nil {
		return
	}

	br := bufio.NewReader(conn)

	req, err := http.ReadRequest(br)
	if err != nil {
		return
	}

	if req.Method != http.MethodConnect || req.Host != "github.com:443" {
		if _, err := io.WriteString(conn, "HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\n\r\n"); err != nil {
			return
		}

		return
	}

	up, err := (&net.Dialer{}).DialContext(ctx, "tcp", upstream)
	if err != nil {
		return
	}
	defer up.Close()

	if err := up.SetDeadline(time.Now().Add(time.Minute)); err != nil {
		return
	}

	connects.Add(1)

	if _, err := io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}

	// BOTH COPIES JOINED: the first to end closes both ends, which ends the other.
	var copies sync.WaitGroup

	// AN END OF EITHER COPY, an error or not, ends the tunnel: both ends are closed. What
	// each copy ended on is git's to say, the far end of the tunnel.
	var ended [2]error

	pipe := func(i int, dst io.Writer, src io.Reader) {
		_, ended[i] = io.Copy(dst, src)

		conn.Close()
		up.Close()
	}

	copies.Go(func() { pipe(0, up, br) })
	copies.Go(func() { pipe(1, conn, up) })
	copies.Wait()
}

// plainGit runs git for the test's own setup, reading no configuration of the host's.
func plainGit(t *testing.T, dir string, args ...string) string {
	t.Helper()

	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0", "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t"}

	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}

	return strings.TrimSpace(string(out))
}

// asGuest runs git as a workspace's git does: its one credential helper for github.com
// billet's own, asked per repository, reaching github.com through the test's proxy and
// trusting the test's CA, with no other configuration and no prompt.
func (g *gitHub) asGuest(t *testing.T, secrets, dir string, args ...string) (string, error) {
	t.Helper()

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	base := []string{
		"-c", "credential.helper=",
		"-c", "credential.https://github.com.useHttpPath=true",
		"-c", "http.proxy=" + g.proxy,
		"-c", "http.sslCAInfo=" + g.ca,
	}

	if !g.withoutBillet {
		base = append(base, "-c", "credential.https://github.com.helper=!"+self+" repository-token --secrets "+secrets)
	}

	if g.next != "" {
		base = append(base, "-c", "credential.https://github.com.helper="+g.next)
	}

	cmd := exec.CommandContext(t.Context(), "git", append(base, args...)...)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=/bin/false", "SSH_ASKPASS=/bin/false",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t",
		helperEnv + "=1"}

	out, err := cmd.CombinedOutput()

	return string(out), err
}

// THE RECEIVER'S OWN HANDLER HOLDS ONLY A TOKEN ITS HELPER WOULD READ: a document the
// rules refuse never reaches its Store, and one they take is held where the helper reads it.
func TestTheReceiversHandlerHoldsOnlyATokenItsHelperWouldRead(t *testing.T) {
	t.Parallel()

	secrets := filepath.Join(t.TempDir(), "secrets")
	store := &guestsecrets.Store{Root: secrets, UID: os.Getuid(), GID: os.Getgid(), Home: t.TempDir(),
		Log: slog.New(slog.DiscardHandler)}
	handle := receiverHandlers(store, slog.New(slog.DiscardHandler)).Token

	if got := handle([]byte(`{"repository":"acme/widgets","token":"SECRET-BYTES"}`)); got !=
		(guestsecrets.TokenAnswer{Outcome: guestsecrets.TokenRefused, Reason: guestsecrets.TokenReasonRules}) {
		t.Errorf("a document the rules refuse answered %+v", got)
	}

	if _, err := os.Lstat(guestsecrets.TokenPath(secrets)); !os.IsNotExist(err) {
		t.Fatalf("a document the rules refuse was held: %v", err)
	}

	doc := tokenDocument(t, time.Now().Add(time.Hour))
	if got := handle([]byte(doc)); got.Outcome != guestsecrets.Held {
		t.Fatalf("a token the helper reads answered %+v", got)
	}

	if raw, err := os.ReadFile(guestsecrets.TokenPath(secrets)); err != nil || string(raw) != doc {
		t.Errorf("the token held reads %d bytes, %v", len(raw), err)
	}
}

// A WORKSPACE'S GIT CLONES AND PUSHES WITH THE TOKEN ITS RECEIVER HOLDS (#1191): the
// receiver's Store holds it as the workspace user's file, git asks billet's helper for
// https://github.com/acme/widgets.git and is answered from that file, a token the receiver
// replaced is the one the next push uses, and once none is held git is told to quit; the
// token is in no file git wrote and in no remote URL.
func TestAWorkspacesGitClonesAndPushesWithTheTokenItsReceiverHolds(t *testing.T) {
	t.Parallel()

	g := newGitHub(t)

	secrets := filepath.Join(t.TempDir(), "secrets")
	store := &guestsecrets.Store{Root: secrets, UID: os.Getuid(), GID: os.Getgid(), Home: t.TempDir(),
		Log: slog.New(slog.DiscardHandler)}

	hold := func(token string) {
		t.Helper()

		doc, err := agentauth.RepositoryToken{Repository: "acme/widgets", Token: agentauth.Secret(token),
			Expiration: time.Now().Add(time.Hour)}.Document()
		if err != nil {
			t.Fatal(err)
		}

		if a := receiverHandlers(store, slog.New(slog.DiscardHandler)).Token([]byte(doc)); a.Outcome !=
			guestsecrets.Held {
			t.Fatalf("the receiver answered %+v", a)
		}

		g.want.Store(token)
	}

	const first, second = "ghs_FIRST-CLONE-TOKEN", "ghs_SECOND-PUSH-TOKEN"

	hold(first)

	checkout := filepath.Join(t.TempDir(), "checkout")

	if out, err := g.asGuest(t, secrets, "", "clone", "-q", "https://github.com/acme/widgets.git",
		checkout); err != nil {
		t.Fatalf("the clone: %v\n%s", err, out)
	}

	if g.authed.Load() == 0 || g.connects.Load() == 0 {
		t.Fatalf("the server took %d requests through %d tunnels, so the clone was not the test's",
			g.authed.Load(), g.connects.Load())
	}

	if err := os.WriteFile(filepath.Join(checkout, "CHANGE"), []byte("a change\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	plainGit(t, checkout, "add", "CHANGE")
	plainGit(t, checkout, "commit", "-q", "-m", "a change")

	head := plainGit(t, checkout, "rev-parse", "HEAD")

	// A TOKEN THE RECEIVER REPLACED IS THE ONE THE PUSH USES: the server takes only it now.
	hold(second)

	if out, err := g.asGuest(t, secrets, checkout, "push", "-q", "origin", "HEAD:refs/heads/feature"); err != nil {
		t.Fatalf("the push: %v\n%s", err, out)
	}

	bare := filepath.Join(g.root, "acme", "widgets.git")
	if got := plainGit(t, bare, "rev-parse", "refs/heads/feature"); got != head {
		t.Fatalf("the server holds feature at %s, want the pushed %s", got, head)
	}

	if got := plainGit(t, checkout, "config", "--get", "remote.origin.url"); got !=
		"https://github.com/acme/widgets.git" {
		t.Errorf("the remote's URL is %q, which names a credential or another place", got)
	}

	// NO TOKEN IN ANYTHING GIT WROTE.
	err := filepath.WalkDir(filepath.Join(checkout, ".git"), func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}

		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}

		if strings.Contains(string(raw), first) || strings.Contains(string(raw), second) {
			t.Errorf("%s holds the repository token", path)
		}

		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// NONE HELD, NONE OFFERED: the helper tells git to quit, so neither the server is asked
	// anything it takes nor git's next helper asked at all, though that one would answer
	// with the token the server takes: a helper that crashed or answered nothing would let
	// git ask it, and the push would succeed.
	if err := os.RemoveAll(filepath.Dir(guestsecrets.TokenPath(secrets))); err != nil {
		t.Fatal(err)
	}

	asked := filepath.Join(t.TempDir(), "asked")
	g.next = "!f() { echo asked >> " + asked + "; printf 'username=x-access-token\\npassword=%s\\n' " + second +
		"; }; f"

	authed := g.authed.Load()

	plainGit(t, checkout, "commit", "-q", "--allow-empty", "-m", "another")

	if out, err := g.asGuest(t, secrets, checkout, "push", "-q", "origin", "HEAD:refs/heads/feature"); err == nil {
		t.Fatalf("a push with no token held succeeded\n%s", out)
	} else if strings.Contains(out, second) {
		t.Errorf("the failed push says the token: %s", out)
	}

	if got := g.authed.Load(); got != authed {
		t.Errorf("the server took %d requests with no token held", got-authed)
	}

	if _, err := os.Stat(asked); !os.IsNotExist(err) {
		t.Errorf("git asked its next helper after billet's told it to quit: %v", err)
	}

	// THE NEXT HELPER WOULD HAVE ANSWERED: without billet's, git asks it and the push goes.
	g.withoutBillet = true

	if out, err := g.asGuest(t, secrets, checkout, "push", "-q", "origin", "HEAD:refs/heads/feature"); err != nil {
		t.Fatalf("the control push through the next helper alone: %v\n%s", err, out)
	}

	if _, err := os.Stat(asked); err != nil {
		t.Errorf("the control push did not ask the next helper: %v", err)
	}
}
