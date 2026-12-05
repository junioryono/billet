package github

import (
	"bytes"
	"context"
	"crypto/sha1" //nolint:gosec // git names its objects by SHA-1; see blobName
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/junioryono/billet/internal/goldenspec"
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
	if w.workspaceTokensState == nil {
		return RepositoryToken{}, errNoWorkspacesApp
	}

	ref, err := w.ResolveRepository(ctx, repository)
	if err != nil {
		return RepositoryToken{}, err
	}

	return w.mint(ctx, ref.ID, ref.FullName, buildPermissions)
}

// GoldenFile is a repository's golden declaration as read at a whole commit.
type GoldenFile struct {
	// RepositoryID and Repository are the repository the read's token was minted for, by
	// the id GitHub answered and its name then: the one the file was read from.
	RepositoryID int64
	Repository   string
	// Commit is the whole commit the ref named when it was read.
	Commit string
	// Raw is the file's bytes; Found is false only for a commit proved to hold no such file.
	Raw   []byte
	Found bool
}

var (
	// ErrRefNotFound is a branch or tag the repository does not have.
	ErrRefNotFound = errors.New("github: the repository has no such branch or tag")
	// ErrRefRefused is a ref a golden is never built from: anything but a branch's or a
	// tag's short name, or the default branch.
	ErrRefRefused = errors.New("github: a golden is built from a branch or a tag")
	// ErrFileRefused is a declaration a golden is never built from: past its bound, or not a
	// regular file (a link, a submodule). An answer, and one that asking again does not change.
	ErrFileRefused = errors.New("github: the golden's declaration is not a file a golden is built from")

	// errNoWorkspacesApp is a WorkspaceTokens made by no constructor.
	errNoWorkspacesApp = errors.New("github: no workspaces App is configured")
)

// commitSHA is a whole object name as GitHub answers one: a commit by the sha media type is
// exactly its forty digits, with nothing after them (measured 2026-12-03).
var commitSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)

// ReadGoldenFile resolves ref to a whole commit and reads path at that commit, with a build
// token it mints for the read and revokes after it.
//
// A REF IS A BRANCH OR A TAG BY NAME, or empty for the default branch: never a commit,
// which GitHub serves from anywhere in the repository's fork network, a stranger's fork
// included, and never a ref outside refs/heads and refs/tags (a pull request's head is a
// fork's). Only a writer moves what a branch or a tag names.
//
// THREE ANSWERS, NEVER TWO. A branch or tag the repository does not have is ErrRefNotFound,
// only on GitHub's list of the repository's refs holding none of that name; a commit is
// answered Found false only once its trees prove it holds no file at path; and anything else,
// a 404 included (GitHub's answer for a repository the token cannot see), is could-not-tell
// (Undecided), never an absent file. Every read is by the id the token was minted for.
func (w WorkspaceTokens) ReadGoldenFile(ctx context.Context, repository, ref, path string) (GoldenFile, error) {
	if w.workspaceTokensState == nil {
		return GoldenFile{}, errNoWorkspacesApp
	}

	if _, _, err := w.inScope(repository); err != nil {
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

	// EVERY READ BY THE ID THE TOKEN WAS MINTED FOR, never the name, which a rename or a
	// transfer could give another repository between the mint and the read.
	base := fmt.Sprintf("%s/repositories/%d", w.base, tok.RepositoryID)
	file := GoldenFile{RepositoryID: tok.RepositoryID, Repository: tok.Repository}

	file.Commit, err = w.resolveGoldenRef(ctx, tok, base, ref)
	if err != nil {
		return GoldenFile{}, err
	}

	// THE TREES FIRST: they say whether the path is there, as what, and at what size, each
	// an answer of its own, before any content is read.
	entry, there, err := w.locate(ctx, tok, base, file.Commit, path)
	if err != nil {
		return GoldenFile{}, err
	}

	if !there {
		return answered(ctx, file)
	}

	switch {
	case !entry.regular():
		return GoldenFile{}, fmt.Errorf("%w: %s at %s is not a regular file, and a clone would hold what it is",
			ErrFileRefused, boundedText(path), file.Commit)
	case entry.Size == nil:
		return GoldenFile{}, fmt.Errorf("%w: github: %s at %s was listed without its size", errNoAnswer,
			boundedText(path), file.Commit)
	case *entry.Size > goldenspec.MaxFile:
		return GoldenFile{}, fmt.Errorf("%w: %s at %s is %d bytes, past %d", ErrFileRefused, boundedText(path),
			file.Commit, *entry.Size, goldenspec.MaxFile)
	}

	operation := "read " + boundedText(path)

	status, header, body, err := w.buildRead(ctx, tok, base+"/contents/"+escapePath(path)+"?ref="+file.Commit, "",
		operation, true)
	if err != nil {
		return GoldenFile{}, err
	}

	// A 404 HERE IS NOT ABSENCE: the trees just listed the file.
	if status != http.StatusOK {
		return GoldenFile{}, unshown(operation, status, header, body)
	}

	var doc struct {
		Type     string  `json:"type"`
		Path     string  `json:"path"`
		SHA      string  `json:"sha"`
		Encoding string  `json:"encoding"`
		Content  *string `json:"content"`
		Size     *int64  `json:"size"`
	}

	// THE FILE AT PATH ITSELF, whole: a link the contents API follows answers its target as a
	// file under the target's path, and a clone holds the link; an answer without its size or
	// its content is not an empty file.
	if err := json.Unmarshal(body, &doc); err != nil || doc.Type != "file" || doc.Path != path ||
		doc.Encoding != "base64" || doc.Content == nil || doc.Size == nil || *doc.Size != *entry.Size ||
		doc.SHA != entry.SHA {
		return GoldenFile{}, fmt.Errorf("%w: %s at %s is not a file GitHub answered whole", errNoAnswer,
			boundedText(path), file.Commit)
	}

	// GitHub wraps the base64 every 60 columns; the decoder skips line breaks.
	raw, err := base64.StdEncoding.DecodeString(*doc.Content)
	if err != nil || int64(len(raw)) != *doc.Size {
		return GoldenFile{}, fmt.Errorf("%w: %s at %s did not decode to the size GitHub gave", errNoAnswer,
			boundedText(path), file.Commit)
	}

	// THE BYTES ARE THE BLOB THE TREE NAMED: git names a blob by them, so no other bytes answer
	// to its name.
	if blobName(raw) != entry.SHA {
		return GoldenFile{}, fmt.Errorf("%w: %s at %s is not the blob its tree named", errNoAnswer,
			boundedText(path), file.Commit)
	}

	// THE FILE'S BYTES TOO, which the encoding hid from the scan of the answer: they are
	// recorded in the ledger.
	// A file is no JSON to scan by token, so each credential is looked for as written.
	if slices.ContainsFunc(append(w.proof.sent(), tok.Bearer()), func(c string) bool {
		return c != "" && bytes.Contains(raw, []byte(c))
	}) {
		return GoldenFile{}, fmt.Errorf("%w: %s at %s carried the request's credential, so it is not read",
			errNoAnswer, boundedText(path), file.Commit)
	}

	file.Raw, file.Found = raw, true

	return answered(ctx, file)
}

// answered is file as ReadGoldenFile's answer, or the caller's own error once it gave up: a
// client may take GitHub's answer before it sees the cancellation, and a read its caller
// abandoned answers nothing, as one that failed does.
func answered(ctx context.Context, file GoldenFile) (GoldenFile, error) {
	if err := ctx.Err(); err != nil {
		return GoldenFile{}, err
	}

	return file, nil
}

// resolveGoldenRef is the whole commit ref names: the default branch's for empty; else the
// branch's or the tag's of exactly that name, each asked of GitHub's refs, whose empty list
// is its answer that there is none.
//
// A NAME THAT IS BOTH A BRANCH AND A TAG, at two commits, is refused: whoever may push a
// branch but not a tag could otherwise put their declaration under a tag's name, and the
// other order would let a tag shadow a branch.
func (w WorkspaceTokens) resolveGoldenRef(ctx context.Context, tok RepositoryToken, base, ref string) (string, error) {
	if ref == "" {
		operation := "resolve the default branch"

		status, header, body, err := w.buildRead(ctx, tok, base+"/commits/HEAD", "application/vnd.github.sha",
			operation, false)
		if err != nil {
			return "", err
		}

		switch {
		case status == http.StatusOK && commitSHA.Match(body):
			return string(body), nil
		case status == http.StatusOK:
			return "", fmt.Errorf("%w: github: %s answered no whole commit", errNoAnswer, operation)
		default:
			return "", unshown(operation, status, header, body)
		}
	}

	branch, err := w.exactRef(ctx, tok, base, "heads/"+ref)
	if err != nil {
		return "", err
	}

	tag, err := w.exactRef(ctx, tok, base, "tags/"+ref)
	if err != nil {
		return "", err
	}

	switch {
	case branch == "" && tag == "":
		return "", fmt.Errorf("%w: %s", ErrRefNotFound, boundedText(ref))
	case branch == "":
		return tag, nil
	case tag == "" || tag == branch:
		return branch, nil
	default:
		return "", fmt.Errorf("%w: %s is both a branch and a tag, at two commits; name one apart, or remove one",
			ErrRefRefused, boundedText(ref))
	}
}

// exactRef is the commit the ref refs/<name> names, or empty on GitHub's answer that there
// is no such ref: a list of the refs that begin with the name holding none that is it. A tag
// is peeled to its commit.
func (w WorkspaceTokens) exactRef(ctx context.Context, tok RepositoryToken, base, name string) (string, error) {
	operation := "read the ref " + boundedText("refs/"+name)

	status, header, body, err := w.buildRead(ctx, tok, base+"/git/matching-refs/"+escapePath(name), "", operation,
		true)
	if err != nil {
		return "", err
	}

	if status != http.StatusOK {
		return "", unshown(operation, status, header, body)
	}

	// ONE PAGE IS THE WHOLE ANSWER only when GitHub links no other: it answered 502 refs in
	// one, with no Link (measured 2026-12-03), and any Link, however written, may be a next.
	if len(header.Values("Link")) > 0 {
		return "", fmt.Errorf("%w: github: %s was answered in pages", errNoAnswer, operation)
	}

	var refs []*struct {
		Ref    string     `json:"ref"`
		Object *gitObject `json:"object"`
	}

	if err := json.Unmarshal(body, &refs); err != nil || refs == nil || slices.Contains(refs, nil) {
		return "", fmt.Errorf("%w: github: %s was not answered whole", errNoAnswer, operation)
	}

	var found *gitObject

	for _, r := range refs {
		// AN ENTRY THAT DOES NOT NAME ITSELF proves nothing absent.
		if !strings.HasPrefix(r.Ref, "refs/"+name) {
			return "", fmt.Errorf("%w: github: %s listed an entry it was not asked for", errNoAnswer, operation)
		}

		if r.Object == nil || !commitSHA.MatchString(r.Object.SHA) || !knownObject[r.Object.Type] {
			return "", fmt.Errorf("%w: github: %s listed a ref without what it names", errNoAnswer, operation)
		}

		if r.Ref != "refs/"+name {
			continue
		}

		if found != nil {
			return "", fmt.Errorf("%w: github: %s was answered twice", errNoAnswer, operation)
		}

		found = r.Object
	}

	if found == nil {
		return "", nil
	}

	return w.peel(ctx, tok, base, *found)
}

// knownObject is every kind of object git has.
var knownObject = map[string]bool{"commit": true, "tag": true, "tree": true, "blob": true}

// gitObject is what a ref or a tag names.
type gitObject struct {
	SHA  string `json:"sha"`
	Type string `json:"type"`
}

// peel is the commit obj is or, for an annotated tag, names. obj is one exactRef held to a
// whole name and a kind git has. A ref or a tag naming anything but a commit, a tag of a tag
// included, is ErrRefRefused, a fact of the repository; a tag not answered whole is
// could-not-tell.
func (w WorkspaceTokens) peel(ctx context.Context, tok RepositoryToken, base string, obj gitObject) (string, error) {
	switch obj.Type {
	case "commit":
		return obj.SHA, nil
	case "tag":
	default:
		return "", fmt.Errorf("%w: the ref names something other than a commit or a tag of one", ErrRefRefused)
	}

	operation := "read the tag " + obj.SHA

	status, header, body, err := w.buildRead(ctx, tok, base+"/git/tags/"+obj.SHA, "", operation, true)
	if err != nil {
		return "", err
	}

	if status != http.StatusOK {
		return "", unshown(operation, status, header, body)
	}

	var tag struct {
		SHA    string     `json:"sha"`
		Object *gitObject `json:"object"`
	}

	if err := json.Unmarshal(body, &tag); err != nil || tag.SHA != obj.SHA || tag.Object == nil ||
		!commitSHA.MatchString(tag.Object.SHA) || !knownObject[tag.Object.Type] {
		return "", fmt.Errorf("%w: github: %s was not answered whole", errNoAnswer, operation)
	}

	if tag.Object.Type != "commit" {
		return "", fmt.Errorf("%w: the tag names something other than a commit", ErrRefRefused)
	}

	return tag.Object.SHA, nil
}

// treeEntry is one entry of a git tree as GitHub answers it.
type treeEntry struct {
	Path string `json:"path"`
	Mode string `json:"mode"`
	Type string `json:"type"`
	SHA  string `json:"sha"`
	// Size is a blob's, which GitHub lists beside it.
	Size *int64 `json:"size,omitempty"`
}

// blobName is git's name for a blob of data: the SHA-1 of its header and its bytes.
func blobName(data []byte) string {
	h := sha1.New() //nolint:gosec // git's own object name, which a tree compares; nothing is secured by it alone
	fmt.Fprintf(h, "blob %d\x00", len(data))
	h.Write(data)

	return hex.EncodeToString(h.Sum(nil))
}

// regular is a regular file, executable or not.
func (e treeEntry) regular() bool {
	return e.Type == "blob" && (e.Mode == "100644" || e.Mode == "100755")
}

// directory is a directory.
func (e treeEntry) directory() bool { return e.Type == "tree" && e.Mode == "040000" }

// known is a kind of entry git has: a directory, a regular file, a link or a submodule.
func (e treeEntry) known() bool {
	return e.regular() || e.directory() || (e.Type == "blob" && e.Mode == "120000") ||
		(e.Type == "commit" && e.Mode == "160000")
}

// locate is the entry commit's trees hold at path, and whether they hold one: the same token
// reading the same repository, so a tree read is the repository answering, and a tree that
// lacks a part of the path, or holds a regular file where a directory would be, is the proof
// there is none. A part before the last that is a link a clone would follow or a submodule is
// ErrFileRefused; anything GitHub does not answer plainly is could-not-tell.
func (w WorkspaceTokens) locate(ctx context.Context, tok RepositoryToken, base, commit, path string) (treeEntry,
	bool, error,
) {
	tree := commit
	parts := strings.Split(path, "/")

	for i, part := range parts {
		entries, err := w.readTree(ctx, tok, base, tree)
		if err != nil {
			return treeEntry{}, false, err
		}

		j := slices.IndexFunc(entries, func(e treeEntry) bool { return e.Path == part })

		switch {
		case j < 0:
			return treeEntry{}, false, nil
		case i == len(parts)-1:
			return entries[j], true, nil
		case entries[j].directory():
		case entries[j].regular():
			// A CLONE HOLDS NOTHING UNDER A REGULAR FILE.
			return treeEntry{}, false, nil
		default:
			return treeEntry{}, false, fmt.Errorf("%w: %s at %s is a link or a submodule, and a golden's "+
				"declaration is read at its own path", ErrFileRefused, boundedText(part), commit)
		}

		tree = entries[j].SHA
	}

	return treeEntry{}, false, fmt.Errorf("%w: github: %s names no file", errNoAnswer, boundedText(path))
}

// readTree is one git tree's entries, whole.
func (w WorkspaceTokens) readTree(ctx context.Context, tok RepositoryToken, base, sha string) ([]treeEntry, error) {
	operation := "read the tree " + sha

	status, header, body, err := w.buildRead(ctx, tok, base+"/git/trees/"+sha, "", operation, true)
	if err != nil {
		return nil, err
	}

	if status != http.StatusOK {
		return nil, unshown(operation, status, header, body)
	}

	var doc struct {
		SHA       string       `json:"sha"`
		Tree      *[]treeEntry `json:"tree"`
		Truncated *bool        `json:"truncated"`
	}

	if err := json.Unmarshal(body, &doc); err != nil || doc.Tree == nil || doc.Truncated == nil || *doc.Truncated ||
		doc.SHA != sha {
		return nil, fmt.Errorf("%w: github: %s was not answered whole", errNoAnswer, operation)
	}

	// THE SHA ASKED IS THE SHA ANSWERED, a commit's included: asked for a commit's tree, GitHub
	// answers with the commit's sha, not its tree's (measured 2026-12-03 on two repositories).
	// AN ENTRY THAT DOES NOT NAME ITSELF WHOLE proves nothing absent: one part of a path, named
	// once in its tree, of a kind git has, by a whole object name.
	seen := make(map[string]bool, len(*doc.Tree))

	for _, e := range *doc.Tree {
		if e.Path == "" || e.Path == "." || e.Path == ".." || strings.ContainsAny(e.Path, "/\x00") || seen[e.Path] ||
			!e.known() || !commitSHA.MatchString(e.SHA) {
			return nil, fmt.Errorf("%w: github: %s listed an entry that is not one", errNoAnswer, operation)
		}

		seen[e.Path] = true
	}

	return *doc.Tree, nil
}

// buildRead is one read with a build token, held as every read made with a token is: an
// answer that carries the token or a credential the App sent is not read, and a document
// that names a field twice says nothing.
func (w WorkspaceTokens) buildRead(ctx context.Context, tok RepositoryToken, endpoint, accept, operation string,
	document bool,
) (int, http.Header, []byte, error) {
	status, header, body, err := exchangeAccept(ctx, w.client, w.request, http.MethodGet, endpoint, tok.Bearer(), nil,
		accept)
	if err != nil {
		return 0, nil, nil, fmt.Errorf("github: %s: %w", operation, err)
	}

	// A COMMIT ANSWERED IS ITS FORTY DIGITS OR NOTHING, which carry no credential and which
	// its caller holds it to; every other answer is JSON, scanned whole.
	if !document && status == http.StatusOK {
		return status, header, body, nil
	}

	if len(body) > 0 && (carries(body, tok.Bearer()) || w.proof.carriesCredential(body)) {
		return 0, nil, nil, fmt.Errorf("%w: github: %s: the answer carried the request's credential, or could "+
			"not be checked for it, so it is not read", errNoAnswer, operation)
	}

	if document && status == http.StatusOK && repeatsAKey(body) {
		return 0, nil, nil, fmt.Errorf("%w: github: %s: the answer names a field twice, or is not one document",
			errNoAnswer, operation)
	}

	return status, header, body, nil
}

// unshown is a golden read GitHub did not answer plainly: could-not-tell, its status and
// whether it was a throttle kept, and nothing GitHub wrote quoted, since an answer to a read
// made with a token may carry the token in an encoding no scan finds.
func unshown(operation string, status int, header http.Header, body []byte) error {
	return fmt.Errorf("%w: github: %s: %w", errNoAnswer, operation,
		unshownAPIError(status, header, body, "GitHub's answer is not shown"))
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
