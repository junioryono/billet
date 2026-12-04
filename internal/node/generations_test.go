package node

import (
	"io"

	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/provider"
)

// fakeGenerationSealers makes a sealer that seals nothing, for a test of what the node asks
// of its backend; internal/app's is the real one, and its own tests say what it seals.
func fakeGenerationSealers(string, string, *nodeapi.Credential) (provider.GenerationSealer, error) {
	return passSealer{}, nil
}

type passSealer struct{}

func (passSealer) Seal(_, _ string, dst io.Writer) (io.WriteCloser, error) {
	return nopWriteCloser{dst}, nil
}

func (passSealer) Open(_, _ string, src io.Reader) (io.Reader, error) { return src, nil }

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

// withGenerationKey is cmd carrying its workspace's generation key, as the plane sends a
// suspend and a resume.
func withGenerationKey(cmd nodeapi.WorkspaceCommand) nodeapi.WorkspaceCommand {
	cmd.GenerationKeyID = "dk-test"
	cmd.GenerationKey = nodeapi.NewCredential("a2V5LWJ5dGVzLW5vdC1yZWFs")

	return cmd
}
