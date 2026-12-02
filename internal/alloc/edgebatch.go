package alloc

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgerdb"
)

// EdgeReadBatch is the most ids one batched read of the edge's grants or keys
// takes (#1114): the watch's reconciliation reads every one a request is using in
// batches this size, one statement each.
const EdgeReadBatch = 256

// packEdgeIDs is ids end to end, as ReadEdgeTokensByID and ReadApplicationKeysByID
// cut them apart: each an edge id's 32 characters, never more than EdgeReadBatch.
// An id that is not an edge id names nothing, and is left out rather than refuse
// the batch, so one stray id never keeps its batch from being read; empty, there
// is nothing to read.
func packEdgeIDs(ids []string) (string, error) {
	if len(ids) > EdgeReadBatch {
		return "", fmt.Errorf("alloc: a batched read takes at most %d ids, not %d", EdgeReadBatch, len(ids))
	}

	var b strings.Builder
	b.Grow(len(ids) * 32)
	for _, id := range ids {
		if edgeSessionID.MatchString(id) {
			b.WriteString(id)
		}
	}

	return b.String(), nil
}

// EdgeTokensByID reads the grants of ids in one statement (#1114); an id that
// names none is absent from the answer.
func (a *Allocator) EdgeTokensByID(ctx context.Context, ids []string) ([]EdgeToken, error) {
	// ONE ID IS THE ONE-ROW READ, the primary key's own lookup, as it was before
	// batches: a row read alone never depends on the batched statement.
	if len(ids) == 1 {
		t, err := a.EdgeToken(ctx, ids[0])
		switch {
		case errors.Is(err, ErrEdgeTokenNotFound):
			return nil, nil
		case err != nil:
			return nil, err
		}

		return []EdgeToken{t}, nil
	}

	packed, err := packEdgeIDs(ids)
	if err != nil || packed == "" {
		return nil, err
	}

	var out []EdgeToken

	err = a.db.View(ctx, func(q querier) error {
		rows, err := state.ReadQueries(q).ReadEdgeTokensByID(ctx, packed)
		if err != nil {
			return fmt.Errorf("alloc: read %d tokens: %w", len(ids), err)
		}

		out = make([]EdgeToken, 0, len(rows))
		for i := range rows {
			out = append(out, edgeTokenFrom(ledgerdb.ReadEdgeTokenRow(rows[i])))
		}

		return nil
	})

	return out, err
}

// ApplicationKeysByID reads the keys of ids in one statement, each with its
// application as ApplicationKey reads one (#1114); an id that names none is absent
// from the answer.
func (a *Allocator) ApplicationKeysByID(ctx context.Context, ids []string) ([]ApplicationKey, error) {
	if len(ids) == 1 {
		k, err := a.ApplicationKey(ctx, ids[0])
		switch {
		case errors.Is(err, ErrApplicationKeyNotFound):
			return nil, nil
		case err != nil:
			return nil, err
		}

		return []ApplicationKey{k}, nil
	}

	packed, err := packEdgeIDs(ids)
	if err != nil || packed == "" {
		return nil, err
	}

	var out []ApplicationKey

	err = a.db.View(ctx, func(q querier) error {
		rows, err := state.ReadQueries(q).ReadApplicationKeysByID(ctx, packed)
		if err != nil {
			return fmt.Errorf("alloc: read %d application keys: %w", len(ids), err)
		}

		out = make([]ApplicationKey, 0, len(rows))
		for i := range rows {
			row := ledgerdb.ReadApplicationKeyRow(rows[i])
			out = append(out, applicationKeyFrom(&row))
		}

		return nil
	})

	return out, err
}
