package ws

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os/exec"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/regularfile"
	"github.com/junioryono/billet/internal/webauth"
)

// Cloudflare Access in front of an edge stops every request before billet sees it,
// so a command reaching such an edge carries an Access credential BESIDE billet's
// own token, never instead of it: Access decides who reaches the edge, and billet
// still decides what they may do there. Two kinds:
//
//   - a person's: the token `cloudflared access login <server>` keeps, which
//     `cloudflared access token -app=<server>` prints, sent as cf-access-token;
//   - a program's: a service token, sent as CF-Access-Client-Id and
//     CF-Access-Client-Secret, the secret read from the environment or a file only
//     its owner may read, at every use, and never kept by billet.
//
// The Access secret and the token reach no argv and no error this command prints.

// The ways to pass Access, as `billet ws login --access` names them.
const (
	accessNone         = ""
	accessCloudflared  = "cloudflared"
	accessServiceToken = "service-token"
)

// accessTimeout bounds asking cloudflared for a token.
const accessTimeout = 30 * time.Second

// accessCredential is what one command sends Access, read once per command.
type accessCredential struct {
	userToken    webauth.Secret
	clientID     string
	clientSecret webauth.Secret
}

// String, GoString and LogValue render nothing of the credential: fmt does not
// call its secrets' own renderers through unexported fields.
func (accessCredential) String() string       { return "[redacted]" }
func (accessCredential) GoString() string     { return "[redacted]" }
func (accessCredential) LogValue() slog.Value { return slog.StringValue("[redacted]") }

// Format renders the credential [redacted] under every verb.
func (accessCredential) Format(f fmt.State, _ rune) { writeRedacted(f) }

// applyAccess sets an Access credential's headers on h; none for a nil one.
func applyAccess(a *accessCredential, h http.Header) {
	if a == nil {
		return
	}

	if !a.userToken.Empty() {
		h.Set("Cf-Access-Token", a.userToken.Reveal())
	}

	if a.clientID != "" {
		h.Set("Cf-Access-Client-Id", a.clientID)
		h.Set("Cf-Access-Client-Secret", a.clientSecret.Reveal())
	}
}

// readAccess is the Access credential a sign-in names, nil for none.
func readAccess(ctx context.Context, env cli.Env, c *credentials) (*accessCredential, error) {
	switch c.Access {
	case accessNone:
		return nil, nil //nolint:nilnil // no Access in front of this edge is no credential and no error
	case accessCloudflared:
		tok, err := cloudflaredToken(ctx, env, c.Server)
		if err != nil {
			return nil, err
		}

		return &accessCredential{userToken: tok}, nil
	case accessServiceToken:
		id := c.AccessClientID
		if v := env.Getenv("BILLET_ACCESS_CLIENT_ID"); v != "" {
			id = v
		}

		secret, err := serviceSecret(env, c.AccessSecretFile)
		if err != nil {
			return nil, err
		}

		if id == "" {
			return nil, errors.New("a Cloudflare Access service token needs its client id: set " +
				"BILLET_ACCESS_CLIENT_ID, or pass --access-client-id to `billet ws login`")
		}

		return &accessCredential{clientID: id, clientSecret: secret}, nil
	}

	return nil, fmt.Errorf("the sign-in names a way through Cloudflare Access this billet does not know, %q; "+
		"run `billet ws login` again", c.Access)
}

// serviceSecret is a service token's secret: BILLET_ACCESS_CLIENT_SECRET, or the
// file named, which only its owner may read.
func serviceSecret(env cli.Env, file string) (webauth.Secret, error) {
	if v := strings.TrimSpace(env.Getenv("BILLET_ACCESS_CLIENT_SECRET")); v != "" {
		return webauth.Secret(v), nil
	}

	if file == "" {
		return "", errors.New("a Cloudflare Access service token needs its secret: set " +
			"BILLET_ACCESS_CLIENT_SECRET, or name a file only you may read with --access-secret-file")
	}

	f, info, err := regularfile.Open(file, regularfile.Options{})
	if err != nil {
		return "", fmt.Errorf("open the Cloudflare Access service token's secret file %s: %w", file, err)
	}
	defer f.Close()

	if info.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("the Cloudflare Access secret file %s may be read by others than you (mode %#o); a secret is read "+
			"only from a file that is yours alone", file, info.Mode().Perm())
	}

	body, err := regularfile.ReadAllLimited(f, file, 4096)
	if err != nil {
		return "", fmt.Errorf("read the Cloudflare Access service token's secret file %s: %w", file, err)
	}

	secret := strings.TrimSpace(string(body))
	if secret == "" {
		return "", fmt.Errorf("the Cloudflare Access service token's secret file %s is empty", file)
	}

	return webauth.Secret(secret), nil
}

// cloudflaredToken asks cloudflared for the person's Access token for server.
// BILLET_CLOUDFLARED names the executable, else cloudflared on the PATH. Its argv
// names the application alone; what it prints is the token, and nothing it prints
// is quoted back.
func cloudflaredToken(ctx context.Context, env cli.Env, server string) (webauth.Secret, error) {
	bin := env.Getenv("BILLET_CLOUDFLARED")
	if bin == "" {
		found, err := exec.LookPath("cloudflared")
		if err != nil {
			return "", errors.New("Cloudflare Access: cloudflared is not on the PATH; install it, run " +
				"`cloudflared access login " + server + "`, or use a service token")
		}
		bin = found
	}

	ctx, cancel := context.WithTimeout(ctx, accessTimeout)
	defer cancel()

	var out bytes.Buffer

	cmd := exec.CommandContext(ctx, bin, "access", "token", "-app="+server)
	cmd.Stdout = &out
	cmd.Stderr = nil

	if err := cmd.Run(); err != nil {
		return "", errors.New("Cloudflare Access: cloudflared holds no token for " + server + "; run " +
			"`cloudflared access login " + server + "` first")
	}

	tok := strings.TrimSpace(out.String())
	if tok == "" || strings.ContainsAny(tok, " \t\r\n") || strings.Count(tok, ".") != 2 {
		return "", errors.New("Cloudflare Access: cloudflared printed no token for " + server + "; run " +
			"`cloudflared access login " + server + "` first")
	}

	return webauth.Secret(tok), nil
}

// accessIntercepted says a response is Access's rather than billet's: a redirect
// to Access's sign-in, or a refusal Cloudflare answered before the edge did.
func accessIntercepted(resp *http.Response) bool {
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		if u, err := url.Parse(resp.Header.Get("Location")); err == nil &&
			strings.HasSuffix(strings.ToLower(u.Hostname()), ".cloudflareaccess.com") {
			return true
		}
	}

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return resp.Header.Get("Cf-Access-Error") != "" ||
			(strings.Contains(strings.ToLower(resp.Header.Get("Server")), "cloudflare") &&
				!strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json"))
	}

	return false
}

// errBehindAccess is an edge behind Cloudflare Access that refused this command's
// credential, or was given none.
var errBehindAccess = errors.New("this control plane is behind Cloudflare Access, which refused the request " +
	"before billet saw it: run `cloudflared access login <server>` and sign in again with " +
	"`billet ws login --access cloudflared`, or use a service token with `--access service-token`")
