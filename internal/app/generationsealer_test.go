package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/sealing"
	"github.com/junioryono/billet/internal/workspacectl"
)

// fixedGenerationKeys answers one key for every workspace, for a test of what the
// controller asks; generationKeys is the real one.
type fixedGenerationKeys struct{}

const fixedGenerationKey = "c2VhbGluZy1rZXktZm9yLWEtdGVzdC0zMi1ieXRlcyE=" // 32 bytes, base64

func (fixedGenerationKeys) GenerationKey(context.Context, string, bool) (string, *nodeapi.Credential, error) {
	return "dk-fixed", nodeapi.NewCredential(fixedGenerationKey), nil
}

func sealedThrough(t *testing.T, s provider.GenerationSealer, generation, field string, plain []byte) []byte {
	t.Helper()

	var sealed bytes.Buffer

	w, err := s.Seal(generation, field, &sealed)
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}

	if _, err := w.Write(plain); err != nil {
		t.Fatalf("write: %v", err)
	}

	if err := w.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	return sealed.Bytes()
}

func openedThrough(s provider.GenerationSealer, generation, field string, sealed []byte) ([]byte, error) {
	r, err := s.Open(generation, field, bytes.NewReader(sealed))
	if err != nil {
		return nil, err
	}

	return io.ReadAll(r)
}

// A GENERATION IS SEALED UNDER ITS WORKSPACE'S KEY AND OPENS ONLY AS WHAT IT WAS SEALED AS
// (#514): the same deployment, workspace, key, generation and field; its sealed bytes hold
// none of what was written; and a key of the wrong shape makes no sealer at all.
func TestAGenerationOpensOnlyAsWhatItWasSealedAs(t *testing.T) {
	t.Parallel()

	key := nodeapi.NewCredential(fixedGenerationKey)
	sealers := NodeGenerationSealers("deployment-a")

	s, err := sealers("workspace-a", "dk-1", key)
	if err != nil {
		t.Fatalf("make a sealer: %v", err)
	}

	plain := bytes.Repeat([]byte("Linux version 6.1 guest memory page "), 4096)
	sealed := sealedThrough(t, s, "gen-1", provider.GenerationMemory, plain)

	if bytes.Contains(sealed, []byte("Linux version")) {
		t.Fatal("the sealed generation holds what was written in the clear")
	}

	if got, err := openedThrough(s, "gen-1", provider.GenerationMemory, sealed); err != nil || !bytes.Equal(got,
		plain) {
		t.Fatalf("the generation did not open as it was sealed: %v", err)
	}

	other := func(deployment, workspace, keyID string) provider.GenerationSealer {
		o, err := NodeGenerationSealers(deployment)(workspace, keyID, key)
		if err != nil {
			t.Fatalf("make a sealer: %v", err)
		}

		return o
	}

	for name, open := range map[string]func() ([]byte, error){
		"as its state": func() ([]byte, error) { return openedThrough(s, "gen-1", provider.GenerationState, sealed) },
		"as another generation": func() ([]byte, error) {
			return openedThrough(s, "gen-2", provider.GenerationMemory, sealed)
		},
		"another workspace's": func() ([]byte, error) {
			return openedThrough(other("deployment-a", "workspace-b", "dk-1"), "gen-1", provider.GenerationMemory, sealed)
		},
		"under another key id": func() ([]byte, error) {
			return openedThrough(other("deployment-a", "workspace-a", "dk-2"), "gen-1", provider.GenerationMemory, sealed)
		},
		"another deployment's": func() ([]byte, error) {
			return openedThrough(other("deployment-b", "workspace-a", "dk-1"), "gen-1", provider.GenerationMemory, sealed)
		},
	} {
		if got, err := open(); err == nil {
			t.Errorf("the generation opened %s (%d bytes)", name, len(got))
		}
	}

	for name, k := range map[string]*nodeapi.Credential{
		"not base64":   nodeapi.NewCredential("not base64!"),
		"too short":    nodeapi.NewCredential(base64.StdEncoding.EncodeToString(make([]byte, 16))),
		"none":         nil,
		"one too many": nodeapi.NewCredential(base64.StdEncoding.EncodeToString(make([]byte, sealing.KeyLen+1))),
	} {
		if _, err := sealers("workspace-a", "dk-1", k); err == nil {
			t.Errorf("a key %s made a sealer", name)
		}
	}

	if _, err := sealers("workspace-a", "", key); err == nil {
		t.Error("a key with no id made a sealer")
	}

	if _, err := s.Seal("gen-1", "disk", io.Discard); err == nil {
		t.Error("a field that is neither the memory nor the state was sealed")
	}
}

// THE GENERATION KEY RENDERS REDACTED EVERYWHERE BUT ON THE WIRE (#514): through a command,
// a sealer, an error from a refused key, slog's text and JSON handlers and every fmt verb,
// and the command's own log value names neither the key nor its id; encoding/json, the
// wire's own encoding, is the one rendering that carries it.
func TestTheGenerationKeyNeverRendersButOnTheWire(t *testing.T) {
	t.Parallel()

	raw := make([]byte, sealing.KeyLen)
	for i := range raw {
		raw[i] = byte(0xA0 + i)
	}

	secret := base64.StdEncoding.EncodeToString(raw)
	cmd := nodeapi.WorkspaceCommand{Workspace: "workspace-a", Generation: "gen-1", GenerationKeyID: "dk-1",
		GenerationKey: nodeapi.NewCredential(secret)}

	sealer, err := NodeGenerationSealers("deployment-a")("workspace-a", "dk-1", cmd.GenerationKey)
	if err != nil {
		t.Fatalf("make a sealer: %v", err)
	}

	_, refused := NodeGenerationSealers("deployment-a")("workspace-a", "dk-1", nodeapi.NewCredential(secret[:20]+"!"))

	var rendered strings.Builder

	// NEVER A CREDENTIAL HELD AS A VALUE, which nothing of billet's holds (nodeapi.Credential
	// says why): the command holds it by pointer, and the sealers are handed that pointer.
	for _, v := range []any{cmd, &cmd, cmd.GenerationKey, sealer, &sealer} {
		for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%X", "%d", "%p", "%t", "%w"} {
			fmt.Fprintf(&rendered, verb+"\n", v)
		}
	}

	fmt.Fprintf(&rendered, "%v\n", refused)
	fmt.Fprintf(&rendered, "%v\n", fmt.Errorf("wrapped: %w", errors.Join(refused)))

	for _, h := range []slog.Handler{slog.NewTextHandler(&rendered, nil), slog.NewJSONHandler(&rendered, nil)} {
		slog.New(h).Info("a suspend", "command", cmd, "key", cmd.GenerationKey, "sealer", sealer)
	}

	hexed := fmt.Sprintf("%x", raw)

	for _, leak := range []string{secret, hexed, strings.ToUpper(hexed), string(raw)} {
		if strings.Contains(rendered.String(), leak) {
			t.Fatalf("the generation key was rendered as %q:\n%s", leak, rendered.String())
		}
	}

	// THE WIRE CARRIES IT: the node needs the key, and nothing else of billet's encodes a
	// command with encoding/json.
	wire, err := json.Marshal(cmd)
	if err != nil || !strings.Contains(string(wire), secret) {
		t.Fatalf("the wire's encoding does not carry the key (%v)", err)
	}
}

// A WORKSPACE'S GENERATION KEY IS ONE KEY, MADE ONCE AND NEVER KEPT IN THE CLEAR (#514): the
// plane answers the same id and key for every suspend and resume of a workspace, another
// for another workspace, and neither the key nor its base64 is anywhere in the ledger's
// files or the identity directory; the ledger keeps it wrapped alone, and a deployment
// with no sealing key makes none.
func TestAGenerationKeyIsMadeOnceAndTheLedgerHoldsItWrappedAlone(t *testing.T) {
	t.Parallel()

	_, a, _, db, ledger := controllerOnLedger(t, &config.WorkspacesConfig{GoldenImages: []string{"img"}})

	cfg := &config.Config{Server: &config.ServerConfig{IdentityDir: t.TempDir()}}
	keys := generationKeys{cfg: cfg, deployment: kmsDeployment, a: a}

	if _, _, err := keys.GenerationKey(t.Context(), "workspace-a", true); !errors.Is(err, workspacectl.ErrNoSealingKey) {
		t.Fatalf("a deployment with no sealing key answered %v, want ErrNoSealingKey", err)
	}

	if _, _, _, err := MintSealingKey(t.Context(), a, cfg.Server.IdentityDir, kmsDeployment, "test"); err != nil {
		t.Fatalf("MintSealingKey: %v", err)
	}

	// A RESUME'S ASK NEVER MAKES ONE: a key made then would open nothing.
	if _, _, err := keys.GenerationKey(t.Context(), "workspace-a", false); !errors.Is(err,
		workspacectl.ErrNoGenerationKey) {
		t.Fatalf("a resume's ask for a key never made answered %v, want ErrNoGenerationKey", err)
	}

	id, key, err := keys.GenerationKey(t.Context(), "workspace-a", true)
	if err != nil || id == "" || key == nil {
		t.Fatalf("GenerationKey: %q %v", id, err)
	}

	for _, create := range []bool{true, false} {
		again, keyAgain, err := keys.GenerationKey(t.Context(), "workspace-a", create)
		if err != nil || again != id || *keyAgain != *key {
			t.Fatalf("a later ask (create %v) answered %q (same bytes %v), want %q's again: %v", create, again,
				err == nil && *keyAgain == *key, id, err)
		}
	}

	other, otherKey, err := keys.GenerationKey(t.Context(), "workspace-b", true)
	if err != nil || other == id || *otherKey == *key {
		t.Fatalf("another workspace's key is %q, its own key %v: %v", other, *otherKey != *key, err)
	}

	raw, err := base64.StdEncoding.DecodeString(key.Reveal())
	if err != nil || len(raw) != sealing.KeyLen {
		t.Fatalf("the key is not a data key's base64: %v", err)
	}

	// THE KEY OPENS WHAT A NODE SEALED WITH IT, so the one tested here is the one carried.
	sealer, err := NodeGenerationSealers(kmsDeployment)("workspace-a", id, key)
	if err != nil {
		t.Fatalf("make a sealer: %v", err)
	}

	if _, err := openedThrough(sealer, "gen-1", provider.GenerationState,
		sealedThrough(t, sealer, "gen-1", provider.GenerationState, []byte("state"))); err != nil {
		t.Fatalf("the carried key does not open its own seal: %v", err)
	}

	if err := db.Close(); err != nil {
		t.Fatalf("close the ledger: %v", err)
	}

	// THE SCAN READS WHAT THE LEDGER WROTE: the key's id, which the ledger records beside
	// its wrapping, is found in the same bytes the key is not.
	namesTheID := false

	for _, root := range []string{ledger, cfg.Server.IdentityDir} {
		if err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}

			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}

			namesTheID = namesTheID || (root == ledger && bytes.Contains(b, []byte(id)))

			if bytes.Contains(b, raw) || bytes.Contains(b, []byte(key.Reveal())) {
				t.Errorf("%s holds the generation key in the clear", path)
			}

			return nil
		}); err != nil {
			t.Fatalf("read %s: %v", root, err)
		}
	}

	if !namesTheID {
		t.Fatal("the ledger's files never name the key's id, so the scan read nothing the ledger wrote")
	}
}
