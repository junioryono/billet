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

// ErrRefNotFound is a ref the repository does not have.
var ErrRefNotFound = errors.New("github: the repository has no such ref")

// commitSHA is a whole commit as GitHub's sha media type answers one.
var commitSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)

// maxGoldenFile bounds the declaration read: the file's own bound, and GitHub's encoding of it.
const maxGoldenFile = 64 << 10

// ReadGoldenFile resolves ref (empty is the repository's default branch) to a whole commit
// and reads path at that commit, with a build token it mints for the read and revokes after
// it. A commit that holds no file at path answers Found false; a ref the repository does not
// have is ErrRefNotFound; anything else GitHub does not answer plainly is could-not-tell,
// never a file that is not there.
func (w WorkspaceTokens) ReadGoldenFile(ctx context.Context, repository, ref, path string) (GoldenFile, error) {
	owner, name, err := w.inScope(repository)
	if err != nil {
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

	at := ref
	if at == "" {
		at = "HEAD"
	}

	status, _, body, err := exchangeAccept(ctx, w.client, w.request, http.MethodGet,
		base+"/commits/"+urlPathEscape(at), tok.Bearer(), nil, "application/vnd.github.sha")
	if err != nil {
		return GoldenFile{}, fmt.Errorf("github: resolve %s at %s: %w", boundedText(repository), boundedText(ref), err)
	}

	switch status {
	case http.StatusOK:
	case http.StatusNotFound, http.StatusUnprocessableEntity:
		return GoldenFile{}, fmt.Errorf("%w: %s at %s", ErrRefNotFound, boundedText(repository), boundedText(ref))
	default:
		return GoldenFile{}, notAnswered("resolve the ref "+boundedText(ref), status, body)
	}

	commit := strings.TrimSpace(string(body))
	if !commitSHA.MatchString(commit) {
		return GoldenFile{}, fmt.Errorf("%w: resolving %s answered no whole commit", errNoAnswer, boundedText(ref))
	}

	status, _, body, err = exchangeAccept(ctx, w.client, w.request, http.MethodGet,
		base+"/contents/"+escapePath(path)+"?ref="+commit, tok.Bearer(), nil, "")
	if err != nil {
		return GoldenFile{}, fmt.Errorf("github: read %s at %s: %w", boundedText(path), commit, err)
	}

	switch status {
	case http.StatusOK:
	case http.StatusNotFound:
		return GoldenFile{Commit: commit}, nil
	default:
		return GoldenFile{}, notAnswered("read "+boundedText(path), status, body)
	}

	var doc struct {
		Type     string `json:"type"`
		Encoding string `json:"encoding"`
		Content  string `json:"content"`
		Size     int64  `json:"size"`
	}

	if err := json.Unmarshal(body, &doc); err != nil || doc.Type != "file" || doc.Encoding != "base64" {
		return GoldenFile{}, fmt.Errorf("%w: %s at %s is not a file GitHub answered whole", errNoAnswer,
			boundedText(path), commit)
	}

	if doc.Size < 0 || doc.Size > maxGoldenFile {
		return GoldenFile{}, fmt.Errorf("%w: %s at %s is %d bytes, past %d", errNoAnswer, boundedText(path), commit,
			doc.Size, maxGoldenFile)
	}

	raw, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(doc.Content, "\n", ""))
	if err != nil || int64(len(raw)) != doc.Size {
		return GoldenFile{}, fmt.Errorf("%w: %s at %s did not decode to the size GitHub gave", errNoAnswer,
			boundedText(path), commit)
	}

	return GoldenFile{Commit: commit, Raw: raw, Found: true}, nil
}

// escapePath escapes each segment of a repository path, keeping its slashes.
func escapePath(p string) string {
	segments := strings.Split(p, "/")
	for i, s := range segments {
		segments[i] = url.PathEscape(s)
	}

	return strings.Join(segments, "/")
}
