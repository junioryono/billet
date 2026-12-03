package github

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/junioryono/billet/internal/guestclone"
)

// buildPermissions is what a golden build's token is asked for (#518): the repository's
// contents, read, and nothing else. The build's guest clones the commit its golden was
// admitted at with it, and it is revoked before the guest is captured.
var buildPermissions = map[string]string{"contents": "read"}

// MintBuildToken mints a golden build's token: read access to one repository's contents,
// resolved by its owner/name to its id through the installation, for the hour a token
// lasts. It proves nobody's access: the build is an operator's, and the golden it makes is
// the repository's. GitHub's answer is held to exactly that grant, as a workspace's is.
func (w WorkspaceTokens) MintBuildToken(ctx context.Context, repository string) (RepositoryToken, error) {
	ref, err := w.ResolveRepository(ctx, repository)
	if err != nil {
		return RepositoryToken{}, err
	}

	return w.mint(ctx, ref.ID, ref.FullName, buildPermissions)
}

// GoldenFile is a repository's golden declaration as read at a whole commit.
type GoldenFile struct {
	// Commit is the whole commit the ref named when it was read.
	Commit string
	// Raw is the file's bytes; Found is false for a commit that holds no such file.
	Raw   []byte
	Found bool
}

var (
	// ErrRefNotFound is a branch or tag the repository does not have.
	ErrRefNotFound = errors.New("github: the repository has no such branch or tag")
	// ErrRefRefused is a ref a golden is never built from: anything but a branch's or a
	// tag's short name, or the default branch.
	ErrRefRefused = errors.New("github: a golden is built from a branch or a tag")
)

// commitSHA is a whole commit as GitHub's sha media type answers one: exactly its forty
// digits, with nothing after them (measured 2026-12-03).
var commitSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)

// maxGoldenFile bounds the declaration read: the file's own bound.
const maxGoldenFile = 64 << 10

// ReadGoldenFile resolves ref to a whole commit and reads path at that commit, with a build
// token it mints for the read and revokes after it.
//
// A REF IS A BRANCH OR A TAG BY NAME, or empty for the default branch: never a commit,
// which GitHub serves from anywhere in the repository's fork network, a stranger's fork
// included, and never a ref outside refs/heads and refs/tags (a pull request's head is a
// fork's). Only a writer moves what a branch or a tag names.
//
// A commit that holds no file at path answers Found false; a branch or tag the repository
// does not have is ErrRefNotFound, which GitHub answers 422 (measured 2026-12-03; a 404 is
// its answer for a repository the token cannot see, and is could-not-tell); anything else
// GitHub does not answer plainly is could-not-tell, never a file that is not there.
func (w WorkspaceTokens) ReadGoldenFile(ctx context.Context, repository, ref, path string) (GoldenFile, error) {
	owner, name, err := w.inScope(repository)
	if err != nil {
		return GoldenFile{}, err
	}

	if err := checkGoldenRef(ref); err != nil {
		return GoldenFile{}, err
	}

	if err := checkRepositoryPath(path); err != nil {
		return GoldenFile{}, err
	}

	tok, err := w.MintBuildToken(ctx, repository)
	if err != nil {
		return GoldenFile{}, err
	}

	// THE READ'S TOKEN IS ENDED WITH THE READ, whatever became of it. One GitHub did not
	// confirm ended reads one repository's contents for the rest of its hour from this
	// process's memory alone, which nothing else holds, so it fails no read.
	defer func() {
		//nolint:errcheck // a revocation not confirmed lives out its hour in this process alone
		w.Revoke(context.WithoutCancel(ctx), tok)
	}()

	base := fmt.Sprintf("%s/repos/%s/%s", w.base, urlPathEscape(owner), urlPathEscape(name))

	commit, err := w.resolveGoldenRef(ctx, tok, base, ref)
	if err != nil {
		return GoldenFile{}, err
	}

	status, body, err := w.buildRead(ctx, tok, base+"/contents/"+escapePath(path)+"?ref="+commit, "",
		"read "+boundedText(path), true)
	if err != nil {
		return GoldenFile{}, err
	}

	switch status {
	case http.StatusOK:
	case http.StatusNotFound:
		return GoldenFile{Commit: commit}, nil
	default:
		return GoldenFile{}, notAnsweredWith("read "+boundedText(path), status, body, tok.Bearer())
	}

	var doc struct {
		Type     string `json:"type"`
		Path     string `json:"path"`
		Encoding string `json:"encoding"`
		Content  string `json:"content"`
		Size     int64  `json:"size"`
	}

	// THE FILE AT PATH ITSELF: a link the contents API follows answers its target as a file
	// under the target's path, and a clone holds the link.
	if err := json.Unmarshal(body, &doc); err != nil || doc.Type != "file" || doc.Path != path ||
		doc.Encoding != "base64" {
		return GoldenFile{}, fmt.Errorf("%w: %s at %s is not a file GitHub answered whole", errNoAnswer,
			boundedText(path), commit)
	}

	if doc.Size < 0 || doc.Size > maxGoldenFile {
		return GoldenFile{}, fmt.Errorf("%w: %s at %s is %d bytes, past %d", errNoAnswer, boundedText(path), commit,
			doc.Size, maxGoldenFile)
	}

	// GitHub wraps the base64 every 60 columns; the decoder skips line breaks.
	raw, err := base64.StdEncoding.DecodeString(doc.Content)
	if err != nil || int64(len(raw)) != doc.Size {
		return GoldenFile{}, fmt.Errorf("%w: %s at %s did not decode to the size GitHub gave", errNoAnswer,
			boundedText(path), commit)
	}

	return GoldenFile{Commit: commit, Raw: raw, Found: true}, nil
}

// resolveGoldenRef is the whole commit ref names: the default branch's for empty, else the
// branch's of that name, else the tag's.
func (w WorkspaceTokens) resolveGoldenRef(ctx context.Context, tok RepositoryToken, base, ref string) (string, error) {
	names := []string{"refs/heads/" + ref, "refs/tags/" + ref}
	if ref == "" {
		names = []string{"HEAD"}
	}

	for _, name := range names {
		operation := "resolve " + boundedText(name)

		status, body, err := w.buildRead(ctx, tok, base+"/commits/"+escapePath(name), "application/vnd.github.sha",
			operation, false)
		if err != nil {
			return "", err
		}

		switch status {
		case http.StatusOK:
			if commit := string(body); commitSHA.MatchString(commit) {
				return commit, nil
			}

			return "", fmt.Errorf("%w: github: %s answered no whole commit", errNoAnswer, operation)
		case http.StatusUnprocessableEntity:
			continue
		default:
			return "", notAnsweredWith(operation, status, body, tok.Bearer())
		}
	}

	return "", fmt.Errorf("%w: %s", ErrRefNotFound, boundedText(ref))
}

// buildRead is one read with a build token, held as every read made with a token is: an
// answer that carries the token or a credential the App sent is not read, and a document
// that names a field twice says nothing.
func (w WorkspaceTokens) buildRead(ctx context.Context, tok RepositoryToken, endpoint, accept, operation string,
	document bool,
) (int, []byte, error) {
	status, _, body, err := exchangeAccept(ctx, w.client, w.request, http.MethodGet, endpoint, tok.Bearer(), nil,
		accept)
	if err != nil {
		return 0, nil, fmt.Errorf("github: %s: %w", operation, err)
	}

	// A COMMIT ANSWERED IS ITS FORTY DIGITS OR NOTHING, which carry no credential and which
	// its caller holds it to; every other answer is JSON, scanned whole.
	if !document && status == http.StatusOK {
		return status, body, nil
	}

	if len(body) > 0 && (carries(body, tok.Bearer()) || w.proof.carriesCredential(body)) {
		return 0, nil, fmt.Errorf("%w: github: %s: the answer carried the request's credential, or could not be "+
			"checked for it, so it is not read", errNoAnswer, operation)
	}

	if document && status == http.StatusOK && repeatsAKey(body) {
		return 0, nil, fmt.Errorf("%w: github: %s: the answer names a field twice, or is not one document",
			errNoAnswer, operation)
	}

	return status, body, nil
}

// checkGoldenRef refuses a ref a golden is not built from: a commit, a ref named whole, or
// anything git would not take as a branch's or a tag's short name (guestclone's grammar,
// the one every holder of a ref keeps).
func checkGoldenRef(ref string) error {
	switch {
	case ref == "":
		return nil
	case guestclone.IsCommit(ref):
		return fmt.Errorf("%w: %s names a commit, which may be any fork's; name its branch or tag", ErrRefRefused,
			boundedText(ref))
	case strings.HasPrefix(ref, "refs/"):
		return fmt.Errorf("%w: %s is a ref named whole; name a branch or a tag", ErrRefRefused, boundedText(ref))
	}

	if err := guestclone.CheckRef(ref); err != nil {
		return fmt.Errorf("%w: %w", ErrRefRefused, err)
	}

	return nil
}

// checkRepositoryPath refuses a path that is not one file's in a repository: empty, rooted,
// or with an empty, "." or ".." segment.
func checkRepositoryPath(p string) error {
	if p == "" || len(p) > 1024 {
		return fmt.Errorf("github: a repository path is 1 to 1024 bytes")
	}

	for _, s := range strings.Split(p, "/") {
		if s == "" || s == "." || s == ".." {
			return fmt.Errorf("github: the repository path %s is not one file's", boundedText(p))
		}
	}

	return nil
}

// escapePath escapes each segment of a repository path, keeping its slashes.
func escapePath(p string) string {
	segments := strings.Split(p, "/")
	for i, s := range segments {
		segments[i] = url.PathEscape(s)
	}

	return strings.Join(segments, "/")
}
