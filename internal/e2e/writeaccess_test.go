package e2e

import (
	"context"

	"github.com/junioryono/billet/internal/alloc"
)

// grantedWriteAccess says every owner may write, as GitHub would for the stack's
// one owner, under the ids the suite's owner and repository are given.
type grantedWriteAccess struct{}

func (grantedWriteAccess) ResolveRepository(context.Context, string) (int64, error) { return 7777, nil }

func (grantedWriteAccess) ProveNewOwner(context.Context, string, string, string) (alloc.ProvedOwner, error) {
	return alloc.ProvedOwner{User: 583231, Organisation: 9919, Repository: 7777}, nil
}

func (grantedWriteAccess) ProveOwner(context.Context, string, alloc.ProvedOwner) error { return nil }
