package workspacectl

import (
	"context"
	"errors"
	"strings"

	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspace"
)

// GenerationKeys answers a workspace's generation key (#514): the data key a suspend seals
// its generation's memory and state under on the node, and a resume opens them with, its
// id and the key as the wire carries it. The same key every time for one workspace, until
// it is destroyed and the key shredded. A suspend asks with create, which makes the key the
// first time; a resume never makes one, since a key made then would open nothing.
//
// ErrNoGenerationKey and ErrNoSealingKey are definite; any other error is could-not-tell,
// and the suspend or the resume waits for a pass that can be given it.
type GenerationKeys interface {
	GenerationKey(ctx context.Context, workspaceID string, create bool) (string, *nodeapi.Credential, error)
}

// ErrNoGenerationKey is a workspace with no generation key, asked for one without create:
// nothing it was suspended to opens, now or ever.
var ErrNoGenerationKey = errors.New("the workspace has no generation key, so nothing it was suspended to opens")

// ErrNoSealingKey is a deployment with no sealing key to make a workspace's generation key
// under: nothing is suspended until an operator makes one.
var ErrNoSealingKey = errors.New("this deployment has no sealing key to seal a workspace's suspension under; " +
	"make one with billet sealing key init")

// WithGenerationKeys gives a suspend and a resume their workspace's key. Without it no
// workspace is suspended or resumed, rather than its generation be written in the clear.
func WithGenerationKeys(k GenerationKeys) Option { return func(c *Controller) { c.generationKeys = k } }

// errNoGenerationKeys is a controller given no keys, which asks no suspend and no resume.
var errNoGenerationKeys = errors.New("this control plane seals no workspace's generation, so it asks no suspend " +
	"and no resume")

// echoesKey is whether any field of a node's evidence holds the key the command sent it.
func echoesKey(ev workspace.GenerationEvidence, key *nodeapi.Credential) bool {
	if key == nil || len(key.Reveal()) < minScrubbed {
		return false
	}

	for _, field := range []string{ev.Workspace, ev.Generation, ev.Source, ev.Fingerprint, ev.Record, ev.State,
		ev.Memory, ev.SystemSnap, ev.VolumeSnap} {
		if strings.Contains(field, key.Reveal()) {
			return true
		}
	}

	return false
}

// withGenerationKey puts the workspace's key on body, making it first when create says so.
func (c *Controller) withGenerationKey(ctx context.Context, workspaceID string, create bool,
	body *nodeapi.WorkspaceCommand,
) error {
	if c.generationKeys == nil {
		return errNoGenerationKeys
	}

	id, key, err := c.generationKeys.GenerationKey(ctx, workspaceID, create)
	if err != nil {
		return err
	}

	if id == "" || key == nil {
		return errors.New("the workspace's generation key was answered empty")
	}

	body.GenerationKeyID, body.GenerationKey = id, key

	return nil
}
