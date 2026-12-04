package e2e

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/workspace"
)

// grantedWriteAccess says every owner may write, as GitHub would for the stack's
// one owner, under the ids the suite's owner and repository are given: octocat is
// GitHub user 1001, as the suite's sign-in App says when octocat signs in at the
// edge (newSignInGitHub), so a create the edge asks for octocat is proved for the
// person who asked. It mints each workspace's repository token as GitHub would, a new
// one every time, numbered, lasting an hour.
type grantedWriteAccess struct{}

func (grantedWriteAccess) ResolveRepository(context.Context, string) (int64, error) { return 7777, nil }

// ReadGoldenFile finds no declaration: the suite's goldens are of their image alone.
func (grantedWriteAccess) ReadGoldenFile(context.Context, string, string) (github.GoldenFile, error) {
	return github.GoldenFile{RepositoryID: 7777, Commit: strings.Repeat("a", 40)}, nil
}

func (grantedWriteAccess) ProveNewOwner(context.Context, string, string, string) (alloc.ProvedOwner, error) {
	return alloc.ProvedOwner{User: 1001, Organisation: 9919, Repository: 7777}, nil
}

func (grantedWriteAccess) ProveOwner(context.Context, string, alloc.ProvedOwner) error { return nil }

// ResolveGrantee names the people the suite shares workspaces with (#1322): hubot (1002)
// and monalisa (1003), as GitHub would by login; anyone else GitHub knows nobody by.
func (grantedWriteAccess) ResolveGrantee(_ context.Context, _, login string) (int64, error) {
	switch strings.ToLower(login) {
	case "hubot":
		return 1002, nil
	case "monalisa":
		return 1003, nil
	}

	return 0, fmt.Errorf("%w: GitHub knows no user %s", github.ErrNoWriteAccess, login)
}

// ProveReader says everyone may read the suite's repository, as they may write it.
func (grantedWriteAccess) ProveReader(context.Context, string, alloc.ProvedOwner) error { return nil }

// ProveGranteeWriter says everyone may write the suite's repository.
func (grantedWriteAccess) ProveGranteeWriter(context.Context, string, alloc.ProvedOwner) error {
	return nil
}

// minted numbers every token the suite's stacks mint, so a renewal is told from the
// token it replaced.
var minted atomic.Int64

func (grantedWriteAccess) Mint(_ context.Context, ws workspace.Workspace) (github.RepositoryToken, error) {
	return github.NewRepositoryToken("ghs_e2e-"+strconv.FormatInt(minted.Add(1), 10), time.Now().Add(time.Hour),
		ws.RepositoryID, ws.Repository), nil
}

func (grantedWriteAccess) Revoke(context.Context, github.RepositoryToken) error { return nil }

func (grantedWriteAccess) MintBuildToken(_ context.Context, repository string) (github.RepositoryToken, error) {
	return github.NewRepositoryToken("ghs_e2e-build-"+strconv.FormatInt(minted.Add(1), 10), time.Now().Add(time.Hour),
		7777, repository), nil
}

// renewingWriteAccess grants as grantedWriteAccess does, minting tokens whose renewal
// point is moments away, so a renewal falls due within a test; and it records what it
// revoked.
type renewingWriteAccess struct {
	grantedWriteAccess

	// life is how long past its renewal point a token lasts.
	life time.Duration

	mu      sync.Mutex
	minted  []string
	revoked []string
}

func (r *renewingWriteAccess) Mint(_ context.Context, ws workspace.Workspace) (github.RepositoryToken, error) {
	bearer := "ghs_e2e-" + strconv.FormatInt(minted.Add(1), 10)

	r.mu.Lock()
	r.minted = append(r.minted, bearer)
	r.mu.Unlock()

	return github.NewRepositoryToken(bearer, time.Now().Add(github.RepositoryTokenRenewal+r.life), ws.RepositoryID,
		ws.Repository), nil
}

// mints is every token this access minted, in order.
func (r *renewingWriteAccess) mints() []string {
	r.mu.Lock()
	defer r.mu.Unlock()

	return append([]string(nil), r.minted...)
}

func (r *renewingWriteAccess) Revoke(_ context.Context, tok github.RepositoryToken) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.revoked = append(r.revoked, tok.Bearer())

	return nil
}

func (r *renewingWriteAccess) revocations() []string {
	r.mu.Lock()
	defer r.mu.Unlock()

	return append([]string(nil), r.revoked...)
}
