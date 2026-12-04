package node

import (
	"errors"

	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/provider"
)

// GenerationSealers makes the sealer a suspend writes a workspace's generation through, or
// a resume opens one through (#514), from the data key its command carries for workspace,
// which the ledger knows by keyID. internal/app gives it, since only it reaches the
// sealing package; the key lives in the sealer for the command and nowhere else, and an
// error says nothing of it. THE KEY BY POINTER, as the command holds it: a Credential held
// as a value prints itself under a verb fmt refuses.
type GenerationSealers func(workspace, keyID string, key *nodeapi.Credential) (provider.GenerationSealer, error)

// WithGenerationSealers gives the runner what makes a generation's sealer. Without it the
// node suspends and resumes nothing, rather than write a generation in the clear.
func WithGenerationSealers(s GenerationSealers) Option {
	return func(r *Runner) { r.generationSealers = s }
}

// errNoGenerationSealer is a node given no sealers, which writes no generation and opens
// none.
var errNoGenerationSealer = errors.New("this node seals no workspace's generation, so it suspends and resumes none")

// generationSealer is the sealer cmd's key makes: a command without one is refused, since
// its generation would be written, or read, in the clear.
func (r *Runner) generationSealer(cmd nodeapi.WorkspaceCommand) (provider.GenerationSealer, error) {
	if r.generationSealers == nil {
		return nil, errNoGenerationSealer
	}

	if cmd.GenerationKey == nil || *cmd.GenerationKey == "" || cmd.GenerationKeyID == "" {
		return nil, errors.New("the command carries no key to seal its workspace's generation under, so none is " +
			"written or opened in the clear")
	}

	sealer, err := r.generationSealers(cmd.Workspace, cmd.GenerationKeyID, cmd.GenerationKey)
	if err != nil {
		return nil, errors.New("the command's key does not make a sealer of its workspace's generation")
	}

	return sealer, nil
}
