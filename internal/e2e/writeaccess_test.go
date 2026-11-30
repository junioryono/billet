package e2e

import "context"

// grantedWriteAccess says every owner may write, as GitHub would for the stack's
// one owner, under the ids the suite's owner is given.
type grantedWriteAccess struct{}

func (grantedWriteAccess) ProveNewOwner(context.Context, string, string, string) (int64, int64, error) {
	return 583231, 9919, nil
}

func (grantedWriteAccess) ProveOwner(context.Context, string, int64, int64) error { return nil }
