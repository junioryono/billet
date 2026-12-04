package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// BranchState is what GitHub says of a branch of a repository (#1321): whether the
// repository holds it, and the newest pull request whose head it is in that same
// repository, PRNumber zero for none.
type BranchState struct {
	Pushed   bool
	PRNumber int
	PRURL    string
}

// BranchState reads, through the workspaces App's installation, whether repository (by its
// id, which must still name it) holds branch, and the newest pull request whose head is that
// branch of that repository. Anything but GitHub's definite answer is an error: a 404 for
// the branch is definite only once the repository itself was read. Nothing GitHub wrote is
// quoted.
func (w WorkspaceTokens) BranchState(ctx context.Context, repository string, repositoryID int64, branch string,
) (BranchState, error) {
	owner, _, err := w.inScope(repository)
	if err != nil {
		return BranchState{}, err
	}

	if repositoryID <= 0 || branch == "" || strings.ContainsAny(branch, "\x00\n") {
		return BranchState{}, fmt.Errorf("%w: a branch is read of a repository by its id", errNoAnswer)
	}

	// THE REPOSITORY BY ITS ID FIRST, which must still be the one named: a 404 below is then
	// the branch's, never a repository the App no longer reaches.
	if _, err := w.readRepository(ctx, fmt.Sprintf("%s/repositories/%d", w.base, repositoryID), repository); err != nil {
		return BranchState{}, err
	}

	segments := strings.Split(branch, "/")
	for i := range segments {
		segments[i] = url.PathEscape(segments[i])
	}

	status, body, err := w.get(ctx, fmt.Sprintf("%s/repositories/%d/branches/%s", w.base, repositoryID,
		strings.Join(segments, "/")), "read the branch")
	if err != nil {
		return BranchState{}, err
	}

	var out BranchState

	switch status {
	case http.StatusOK:
		out.Pushed = true
	case http.StatusNotFound:
		return out, nil
	default:
		return BranchState{}, notAnswered("read the branch", status, body)
	}

	query := url.Values{"head": {owner + ":" + branch}, "state": {"all"}, "sort": {"created"},
		"direction": {"desc"}, "per_page": {"10"}}

	status, body, err = w.get(ctx, fmt.Sprintf("%s/repositories/%d/pulls?%s", w.base, repositoryID, query.Encode()),
		"read the branch's pull requests")
	if err != nil {
		return BranchState{}, err
	}

	if status != http.StatusOK {
		return BranchState{}, notAnswered("read the branch's pull requests", status, body)
	}

	var pulls []struct {
		Number  int    `json:"number"`
		HTMLURL string `json:"html_url"`
		Head    struct {
			Ref  string `json:"ref"`
			Repo *struct {
				ID int64 `json:"id"`
			} `json:"repo"`
		} `json:"head"`
	}

	if err := json.Unmarshal(body, &pulls); err != nil {
		return BranchState{}, fmt.Errorf("%w: the pull requests' answer was not one billet can read", errNoAnswer)
	}

	// THE NEWEST WHOSE HEAD IS THIS BRANCH OF THIS REPOSITORY, by its id, never a fork's of
	// the same name, its link held to the repository's own pull path.
	prefix := "https://github.com/" + repository + "/pull/"

	for _, p := range pulls {
		if p.Number <= 0 || p.Head.Ref != branch || p.Head.Repo == nil || p.Head.Repo.ID != repositoryID {
			continue
		}

		if !strings.EqualFold(p.HTMLURL, prefix+strconv.Itoa(p.Number)) {
			continue
		}

		out.PRNumber, out.PRURL = p.Number, p.HTMLURL

		break
	}

	return out, nil
}
