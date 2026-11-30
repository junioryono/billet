package agentguest

import (
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
)

// The host and the account a repository token is presented to git as. An
// installation token is accepted by GitHub's git endpoint under any username; this
// is the one GitHub documents for it.
const (
	gitHost     = "github.com"
	gitUsername = "x-access-token"
)

// maxCredentialRequest bounds what git's description of a credential may be. git
// sends a few short lines; anything past this is not git.
const maxCredentialRequest = 16 << 10

// ErrTokenExpired is a repository token past its expiry: its node has not given the
// guest the next one, and handing git a dead token would fail the push with an error
// that names nothing billet did.
var ErrTokenExpired = errors.New("agentguest: the repository token has expired, and its node has not given the next one")

// ErrNoPath is a request for github.com with no repository named: git was not told
// credential.useHttpPath, so it would ask the same token for every repository. The
// helper answers nothing and says how to configure git.
var ErrNoPath = errors.New("agentguest: git named no repository, so no token is offered; set " +
	"`git config --global credential.https://github.com.useHttpPath true`, so git asks per repository")

// CredentialRequest is what git asked a credential helper for (gitcredentials(7)):
// the protocol, the host, and the path when credential.useHttpPath is set.
type CredentialRequest struct {
	Protocol string
	Host     string
	Path     string
	Username string
	// URL is set when git described the credential by a whole URL, which this
	// helper does not parse: such a request is answered with nothing.
	URL bool
}

// ReadCredentialRequest reads git's description of the credential it wants, up to a
// blank line or the end of input. Its errors quote none of what it read.
//
// READ WHOLE BEFORE IT IS PARSED, and refused past the bound: a description cut at
// the bound and parsed as far as it went could leave out the line that names
// another host.
func ReadCredentialRequest(in io.Reader) (CredentialRequest, error) {
	raw, err := io.ReadAll(io.LimitReader(in, maxCredentialRequest+1))
	if err != nil {
		return CredentialRequest{}, errors.New("agentguest: git's description of a credential could not be read whole")
	}

	if len(raw) > maxCredentialRequest {
		return CredentialRequest{}, errors.New("agentguest: git's description of a credential is over 16 KiB")
	}

	var req CredentialRequest

	for line := range strings.SplitSeq(string(raw), "\n") {
		if line == "" {
			break
		}

		// ONE LINE IS ONE ATTRIBUTE, as git writes it: a carriage return or a NUL in
		// one is something else speaking.
		if strings.ContainsAny(line, "\r\x00") {
			return CredentialRequest{}, errors.New("agentguest: a line of git's description is not one attribute")
		}

		key, value, ok := strings.Cut(line, "=")
		if !ok {
			return CredentialRequest{}, errors.New("agentguest: a line of git's description is not key=value")
		}

		switch key {
		case "protocol":
			req.Protocol = value
		case "host":
			req.Host = value
		case "path":
			req.Path = value
		case "username":
			req.Username = value
		case "url":
			req.URL = true
		}
	}

	return req, nil
}

// ForGitHub reports whether the request is one a repository token could answer:
// HTTPS to github.com itself, no port, no account but the token's own, and not a
// whole URL this helper would have to parse. A request for anywhere else is answered
// with nothing, so git asks its next helper.
func (r CredentialRequest) ForGitHub() bool {
	return !r.URL && r.Protocol == "https" && r.Host == gitHost && (r.Username == "" || r.Username == gitUsername)
}

// AnswerGitCredential writes the answer to a git `get`: the token as the password,
// for the token's repository alone, and nothing when the request names another
// repository. now is the time the expiry is judged against.
func AnswerGitCredential(w io.Writer, req CredentialRequest, tok agentauth.RepositoryToken, now time.Time) error {
	if err := tok.Validate(); err != nil {
		return err
	}

	if !req.ForGitHub() {
		return nil
	}

	// ONLY FOR THE TOKEN'S REPOSITORY, SO ONLY WITH A PATH: git sends one only under
	// credential.useHttpPath, and without it every repository on github.com (a
	// dependency, a submodule) would be offered a token that reaches none of them,
	// failing there with GitHub's 404 in place of git's next helper.
	if req.Path == "" {
		return ErrNoPath
	}

	if path := strings.TrimSuffix(strings.TrimPrefix(req.Path, "/"), ".git"); !strings.EqualFold(path,
		tok.Repository) {
		return nil
	}

	if !now.Before(tok.Expiration) {
		return ErrTokenExpired
	}

	_, err := io.WriteString(w, "username="+gitUsername+"\npassword="+tok.Token.Reveal()+
		"\npassword_expiry_utc="+strconv.FormatInt(tok.Expiration.Unix(), 10)+"\n")

	return err
}

// PrintRepositoryToken writes the bare token on one line, for a tool that reads one
// from its environment (GH_TOKEN). now is the time the expiry is judged against.
func PrintRepositoryToken(w io.Writer, tok agentauth.RepositoryToken, now time.Time) error {
	if err := tok.Validate(); err != nil {
		return err
	}

	if !now.Before(tok.Expiration) {
		return ErrTokenExpired
	}

	_, err := fmt.Fprintln(w, tok.Token.Reveal())

	return err
}
