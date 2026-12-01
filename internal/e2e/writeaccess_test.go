package e2e

import (
	"context"

	"github.com/junioryono/billet/internal/alloc"
)

// grantedWriteAccess says every owner may write, as GitHub would for the stack's
// one owner, under the ids the suite's owner and repository are given: octocat is
// GitHub user 1001, as the suite's sign-in App says when octocat signs in at the
// edge (newSignInGitHub), so a create the edge asks for octocat is proved for the
// person who asked.
type grantedWriteAccess struct{}

func (grantedWriteAccess) ResolveRepository(context.Context, string) (int64, error) { return 7777, nil }

func (grantedWriteAccess) ProveNewOwner(context.Context, string, string, string) (alloc.ProvedOwner, error) {
	return alloc.ProvedOwner{User: 1001, Organisation: 9919, Repository: 7777}, nil
}

func (grantedWriteAccess) ProveOwner(context.Context, string, alloc.ProvedOwner) error { return nil }
