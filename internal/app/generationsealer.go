package app

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/node"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/sealing"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// A workspace's generation is sealed on its node (#514): its memory and its state are
// written through a stream sealed under the workspace's data key, which the plane unwraps
// and sends on the suspend or the resume command alone, and which the node holds no longer
// than that command. Each field is bound to the deployment, the workspace, the data key's
// id, the generation and the field, so one generation's memory never opens as another's,
// nor as its state.

// generationField names what a generation's sealed stream is bound to.
const (
	generationBinding = "generation"
	fieldBinding      = "field"
)

// NodeGenerationSealers makes a node's generation sealers for deployment, which every seal
// binds, as the plane's ring binds its own.
func NodeGenerationSealers(deployment string) node.GenerationSealers {
	return func(workspace, keyID string, key *nodeapi.Credential) (provider.GenerationSealer, error) {
		if err := sealing.CheckPlace(sealing.DomainWorkspaceGenerations, workspace); err != nil {
			return nil, err
		}

		if keyID == "" || key == nil {
			return nil, errors.New("a generation's key is named by the id the ledger knows it by")
		}

		// THE DECODER'S OWN ERROR IS NOT QUOTED: it names the offending byte's offset and
		// nothing of the key, but a caller's error says only that the key was refused.
		raw, err := base64.StdEncoding.DecodeString(key.Reveal())
		if err != nil {
			return nil, errors.New("a generation's key is not base64")
		}

		dek, err := sealing.KeyFromBytes(raw)
		clear(raw)

		if err != nil {
			return nil, errors.New("a generation's key is not a data key's length")
		}

		return generationSealer{dek: dek, deployment: deployment, workspace: workspace, keyID: keyID}, nil
	}
}

// generationSealer seals one workspace's generations under its data key.
type generationSealer struct {
	dek                          sealing.Key
	deployment, workspace, keyID string
}

func (s generationSealer) place(generation, field string) (sealing.ValuePlace, error) {
	if generation == "" || (field != provider.GenerationMemory && field != provider.GenerationState) {
		return sealing.ValuePlace{}, fmt.Errorf("a generation's sealed field is its memory or its state, of a named " +
			"generation")
	}

	return sealing.ValuePlace{
		Domain: sealing.DomainWorkspaceGenerations, Owner: s.workspace, DataKeyID: s.keyID,
		Fields: []sealing.Field{{Name: generationBinding, Value: generation}, {Name: fieldBinding, Value: field}},
	}, nil
}

func (s generationSealer) Seal(generation, field string, dst io.Writer) (io.WriteCloser, error) {
	place, err := s.place(generation, field)
	if err != nil {
		return nil, err
	}

	return sealing.SealStream(s.dek, s.deployment, place, dst)
}

func (s generationSealer) Open(generation, field string, src io.Reader) (io.Reader, error) {
	place, err := s.place(generation, field)
	if err != nil {
		return nil, err
	}

	return sealing.OpenStream(s.dek, s.deployment, place, src)
}

// The sealer holds a key, so it renders as its workspace alone.
func (s generationSealer) String() string {
	return "app.generationSealer{" + s.workspace + "}"
}

func (s generationSealer) GoString() string { return s.String() }

func (s generationSealer) Format(f fmt.State, _ rune) {
	if _, err := io.WriteString(f, s.String()); err != nil {
		return
	}
}

func (s generationSealer) LogValue() slog.Value { return slog.StringValue(s.String()) }

// generationKeys answers a workspace's generation key for the workspace controller's
// suspends and resumes (#514): made and recorded the first time it is asked and the same
// one every time after, until the workspace is destroyed and its key shredded, unwrapped
// here where the ring is, and carried as the wire's redacted credential.
type generationKeys struct {
	cfg        *config.Config
	deployment string
	a          *alloc.Allocator
}

// generationKeyBound bounds a key's making or unwrapping: a key service slow to answer is a
// suspend or a resume that waits for the next pass, never the pass itself.
const generationKeyBound = 30 * time.Second

func (k generationKeys) GenerationKey(ctx context.Context, workspaceID string, create bool) (string,
	*nodeapi.Credential, error,
) {
	ctx, cancel := context.WithTimeout(ctx, generationKeyBound)
	defer cancel()

	ring := SealingRing(ctx, k.cfg, k.deployment, k.a)

	var (
		dk  alloc.DataKey
		err error
	)

	// A RESUME NEVER MAKES ONE: a key made now would open nothing its suspend sealed. NOR
	// IS ONE MADE FOR A WORKSPACE BEING DESTROYED, whose key its destruction shreds.
	if create {
		ws, rerr := k.a.Workspace(ctx, workspaceID)
		if rerr != nil {
			return "", nil, fmt.Errorf("read the workspace before making its generation key: %w", rerr)
		}

		if ws.State == workspace.StateDestroying || ws.State.Terminal() {
			return "", nil, fmt.Errorf("workspace %s is %s, and no generation key is made for it", workspaceID, ws.State)
		}

		dk, err = DataKeyFor(ctx, k.a, ring, sealing.DomainWorkspaceGenerations, workspaceID)
	} else {
		dk, err = k.a.ExistingDataKey(ctx, string(sealing.DomainWorkspaceGenerations), workspaceID)
	}

	switch {
	case errors.Is(err, alloc.ErrNoDataKey):
		return "", nil, workspacectl.ErrNoGenerationKey
	case errors.Is(err, alloc.ErrNoSealingKey):
		return "", nil, workspacectl.ErrNoSealingKey
	case err != nil:
		return "", nil, fmt.Errorf("the workspace's generation key: %w", err)
	}

	key, err := ring.DataKey(ctx, dataKeyPlace(dk), dk.Wrapped)
	if err != nil {
		return "", nil, fmt.Errorf("unwrap the workspace's generation key: %w", err)
	}

	return dk.ID, nodeapi.NewCredential(base64.StdEncoding.EncodeToString(key.Reveal())), nil
}
