package cache

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/node"
	"github.com/junioryono/billet/internal/store/ceph"
)

// poolStatusReader is what `billet cache status --json` asks: the Ceph store, or a test's.
type poolStatusReader interface {
	KeyGenerations(ctx context.Context) (ceph.GenerationReport, error)
	PoolFill(ctx context.Context) (ceph.PoolReading, error)
	FillTarget() float64
	Threshold(reading ceph.PoolReading) float64
}

// openPoolStatus opens the site's store as this node's configuration sets its fill.
var openPoolStatus = func(cfg *config.Config) (poolStatusReader, error) {
	client, err := ceph.New(*cfg.Node.Ceph, ceph.WithPoolFillPercent(cfg.Node.CachePoolFillPercent()))
	if err != nil {
		// NOT the typed nil: a nil *Client in the interface would pass a nil check.
		return nil, err
	}

	return client, nil
}

// nodeCacheNamespace is the namespace this node keys its caches under: its deployment's
// and its site's, read from its identity as the node would claim it.
var nodeCacheNamespace = func(cfg *config.Config) (string, error) {
	deployment, ok, err := app.PeekNodeDeploymentID(cfg)
	switch {
	case err != nil:
		return "", err
	case !ok:
		return "", errors.New("this node has no deployment identity yet, which its caches' keys begin with")
	}

	return app.CacheNamespace(deployment, cfg.Node.Site), nil
}

// poolStatus is the cache pool as `billet cache status --json` describes it (#1524).
type poolStatus struct {
	Pool string `json:"pool"`
	// Fill is what Ceph says of the pool, absent when FillUnread says why.
	Fill       *poolFillStatus `json:"fill,omitempty"`
	FillUnread string          `json:"fill_unread,omitempty"`
	// Generations is the distinct generations a record names; Unrecorded the candidates
	// none does; Unreadable the records that could not be read.
	Generations int `json:"generations"`
	Unrecorded  int `json:"unrecorded"`
	Unreadable  int `json:"unreadable"`
	// Repositories sums the keys by repository, empty and no key's repository named
	// when RepositoriesUnread says why the node's namespace could not be read.
	Repositories       []repositoryStatus `json:"repositories"`
	RepositoriesUnread string             `json:"repositories_unread,omitempty"`
	Keys               []keyStatus        `json:"keys"`
}

type poolFillStatus struct {
	Fill          float64  `json:"fill"`
	StoredBytes   *uint64  `json:"stored_bytes,omitempty"`
	Target        float64  `json:"target"`
	Ceiling       *float64 `json:"ceiling,omitempty"`
	CeilingUnread string   `json:"ceiling_unread,omitempty"`
	Threshold     float64  `json:"threshold"`
}

// repositoryStatus sums the keys of one repository, or, with Repository null, of every
// key no repository scopes: a trusted-only tier's, a sticky disk's or Docker store's
// under the plain namespace, and an Actions cache entry's.
type repositoryStatus struct {
	Repository  *string    `json:"repository"`
	Keys        int        `json:"keys"`
	Generations int        `json:"generations"`
	Superseded  int        `json:"superseded"`
	LastUsed    *time.Time `json:"last_used,omitempty"`
}

type keyStatus struct {
	Key         string     `json:"key"`
	Repository  *string    `json:"repository"`
	Generations int        `json:"generations"`
	Superseded  int        `json:"superseded"`
	Fresh       int        `json:"fresh"`
	Held        int        `json:"held"`
	Current     string     `json:"current,omitempty"`
	LastUsed    *time.Time `json:"last_used,omitempty"`
}

// reportPoolJSON writes the cache pool's status as JSON: its fill and ceiling, every key's
// generations, and their sums by repository. A read it cannot make of the fill is said in
// the document; one of the generations fails it, since they are what it is for.
func reportPoolJSON(ctx context.Context, w io.Writer, cfg *config.Config) error {
	if cfg.Node.CachePoolFillPercent() == 0 {
		return fmt.Errorf("--json describes the cache pool, and this node keeps its caches in no Ceph cache pool")
	}

	client, err := openPoolStatus(cfg)
	if err != nil {
		return err
	}

	report, err := client.KeyGenerations(ctx)
	if err != nil {
		return err
	}

	status := poolStatus{Pool: cfg.Node.Ceph.CachePool, Generations: report.Generations,
		Unrecorded: report.Unrecorded, Unreadable: report.Unreadable,
		Repositories: []repositoryStatus{}, Keys: make([]keyStatus, 0, len(report.Keys))}

	if reading, err := client.PoolFill(ctx); err != nil {
		status.FillUnread = err.Error()
	} else {
		fill := &poolFillStatus{Fill: reading.Fill, Target: client.FillTarget(), Threshold: client.Threshold(reading)}
		if reading.StoredRead {
			fill.StoredBytes = &reading.Stored
		}
		switch {
		case reading.CeilingRead:
			fill.Ceiling = &reading.Ceiling
		case reading.CeilingUnread != nil:
			fill.CeilingUnread = reading.CeilingUnread.Error()
		default:
			fill.CeilingUnread = "not read"
		}
		status.Fill = fill
	}

	namespace, err := nodeCacheNamespace(cfg)
	if err != nil {
		status.RepositoriesUnread = err.Error()
	}

	byRepository := map[string]*repositoryStatus{}
	for _, k := range report.Keys {
		key := keyStatus{Key: k.Key, Generations: k.Generations, Superseded: k.Superseded, Fresh: k.Fresh,
			Held: k.Held, Current: k.Current}
		if !k.LastUsed.IsZero() {
			used := k.LastUsed.UTC()
			key.LastUsed = &used
		}

		// A KEY'S REPOSITORY ONLY FROM THE NODE'S NAMESPACE, and no sum without one.
		if status.RepositoriesUnread != "" {
			status.Keys = append(status.Keys, key)

			continue
		}

		name, scoped := node.CacheKeyRepository(namespace, k.Key)
		if scoped {
			key.Repository = &name
		}
		status.Keys = append(status.Keys, key)

		sum := byRepository[name]
		if sum == nil {
			sum = &repositoryStatus{Repository: key.Repository}
			byRepository[name] = sum
		}

		sum.Keys++
		sum.Generations += k.Generations
		sum.Superseded += k.Superseded
		if key.LastUsed != nil && (sum.LastUsed == nil || key.LastUsed.After(*sum.LastUsed)) {
			sum.LastUsed = key.LastUsed
		}
	}

	for _, sum := range byRepository {
		status.Repositories = append(status.Repositories, *sum)
	}

	// MOST GENERATIONS FIRST, as the keys are, the unattributed sum by its null name last
	// among equals.
	slices.SortFunc(status.Repositories, func(a, b repositoryStatus) int {
		if n := cmp.Compare(b.Generations, a.Generations); n != 0 {
			return n
		}

		return cmp.Compare(repositoryName(a), repositoryName(b))
	})

	encoder := json.NewEncoder(w)
	encoder.SetIndent("", "  ")

	return encoder.Encode(status)
}

// repositoryName orders a repository's sum, the unattributed one after every name.
func repositoryName(r repositoryStatus) string {
	if r.Repository == nil {
		return "￿"
	}

	return *r.Repository
}
