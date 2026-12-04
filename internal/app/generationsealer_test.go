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
	"github.com/junioryono/billet/internal/workspace"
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

	// EACH REFUSAL FOR ITS OWN REASON: a key with one byte too many of base64 still decodes
	// to a data key's length, so only the decoder's refusal holds it.
	for name, tc := range map[string]struct {
		workspace, keyID string
		key              *nodeapi.Credential
		want             string
	}{
		"not base64":          {"workspace-a", "dk-1", nodeapi.NewCredential(fixedGenerationKey + "!"), "not base64"},
		"too short":           {"workspace-a", "dk-1", nodeapi.NewCredential(base64.StdEncoding.EncodeToString(make([]byte, 16))), "length"},
		"one too many":        {"workspace-a", "dk-1", nodeapi.NewCredential(base64.StdEncoding.EncodeToString(make([]byte, sealing.KeyLen+1))), "length"},
		"none":                {"workspace-a", "dk-1", nil, "named by the id"},
		"no id":               {"workspace-a", "", key, "named by the id"},
		"no workspace":        {"", "dk-1", key, "not a place"},
		"a control character": {"work\nspace", "dk-1", key, "not a place"},
	} {
		if _, err := sealers(tc.workspace, tc.keyID, tc.key); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("a key %s answered %v, want refused saying %q", name, err, tc.want)
		}
	}

	if _, err := s.Seal("", provider.GenerationState, io.Discard); err == nil {
		t.Error("a generation with no name was sealed")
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

	// REFUSED WHOLE: the whole key, one byte past it, which a decoder quoting its input would
	// quote entire.
	refusedKey := secret + "!"

	_, refused := NodeGenerationSealers("deployment-a")("workspace-a", "dk-1", nodeapi.NewCredential(refusedKey))
	if refused == nil {
		t.Fatal("a key that is not base64 made a sealer")
	}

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

	for _, leak := range []string{secret, secret[:20], refusedKey, hexed, strings.ToUpper(hexed), string(raw)} {
		if strings.Contains(rendered.String(), leak) {
			t.Fatalf("the generation key was rendered as %q:\n%s", leak, rendered.String())
		}
	}

	// THE SEALER RENDERS AS ITS WORKSPACE, on every path that would otherwise follow it.
	for _, got := range []string{fmt.Sprintf("%v", sealer), fmt.Sprintf("%#v", sealer), fmt.Sprintf("%d", sealer)} {
		if got != "app.generationSealer{workspace-a}" {
			t.Errorf("the sealer rendered %q, want its workspace alone", got)
		}
	}

	if !strings.Contains(rendered.String(), "sealer=app.generationSealer{workspace-a}") {
		t.Error("slog did not render the sealer by its own LogValue")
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
// for another workspace, the very key the ledger holds wrapped for it, and neither the key
// nor its base64 is anywhere in the ledger's files or the identity directory; a deployment
// with no sealing key makes none, a resume never makes one, and a workspace being destroyed
// is made none.
func TestAGenerationKeyIsMadeOnceAndTheLedgerHoldsItWrappedAlone(t *testing.T) {
	t.Parallel()

	ctl, a, _, db, ledger := controllerOnLedger(t, &config.WorkspacesConfig{GoldenImages: []string{"img"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}}})
	first, second := runningWorkspace(t, ctl, a), createdWorkspace(t, ctl, a, "second")

	cfg := &config.Config{Server: &config.ServerConfig{IdentityDir: t.TempDir()}}
	keys := generationKeys{cfg: cfg, deployment: kmsDeployment, a: a}

	if _, _, err := keys.GenerationKey(t.Context(), first.ID, true); !errors.Is(err, workspacectl.ErrNoSealingKey) {
		t.Fatalf("a deployment with no sealing key answered %v, want ErrNoSealingKey", err)
	}

	if _, _, _, err := MintSealingKey(t.Context(), a, cfg.Server.IdentityDir, kmsDeployment, "test"); err != nil {
		t.Fatalf("MintSealingKey: %v", err)
	}

	// A RESUME'S ASK NEVER MAKES ONE: a key made then would open nothing.
	if _, _, err := keys.GenerationKey(t.Context(), first.ID, false); !errors.Is(err,
		workspacectl.ErrNoGenerationKey) {
		t.Fatalf("a resume's ask for a key never made answered %v, want ErrNoGenerationKey", err)
	}

	id, key, err := keys.GenerationKey(t.Context(), first.ID, true)
	if err != nil || id == "" || key == nil {
		t.Fatalf("GenerationKey: %q %v", id, err)
	}

	for _, create := range []bool{true, false} {
		again, keyAgain, err := keys.GenerationKey(t.Context(), first.ID, create)
		if err != nil || keyAgain == nil || again != id || *keyAgain != *key {
			t.Fatalf("a later ask (create %v) answered %q, want %q's own key again: %v", create, again, id, err)
		}
	}

	other, otherKey, err := keys.GenerationKey(t.Context(), second.ID, true)
	if err != nil || otherKey == nil || other == id || *otherKey == *key {
		t.Fatalf("another workspace's key is %q, want one of its own: %v", other, err)
	}

	raw, err := base64.StdEncoding.DecodeString(key.Reveal())
	if err != nil || len(raw) != sealing.KeyLen {
		t.Fatalf("the key is not a data key's base64: %v", err)
	}

	// THE KEY CARRIED IS THE LEDGER'S OWN, unwrapped under the deployment's sealing key: one
	// the plane made up would seal what nothing could ever open again.
	dk, err := a.ExistingDataKey(t.Context(), string(sealing.DomainWorkspaceGenerations), first.ID)
	if err != nil || dk.ID != id {
		t.Fatalf("the ledger holds %q for the workspace (%v), want %q", dk.ID, err, id)
	}

	held, err := SealingRing(t.Context(), cfg, kmsDeployment, a).DataKey(t.Context(), dataKeyPlace(dk), dk.Wrapped)
	if err != nil || !bytes.Equal(held.Reveal(), raw) {
		t.Fatalf("the carried key is not the one the ledger holds wrapped (%v)", err)
	}

	// NONE FOR A WORKSPACE BEING DESTROYED, whose destruction shreds what it has.
	if err := ctl.Request(t.Context(), second.ID, workspace.RequestDestroy, "octocat"); err != nil {
		t.Fatalf("request a destroy: %v", err)
	}

	passes(t, ctl, 1)

	if ws, err := a.Workspace(t.Context(), second.ID); err != nil || ws.State != workspace.StateDestroying &&
		!ws.State.Terminal() {
		t.Fatalf("the workspace is %s (%v), want one being destroyed", ws.State, err)
	}

	if _, _, err := keys.GenerationKey(t.Context(), second.ID, true); err == nil || !strings.Contains(err.Error(),
		"no generation key is made") {
		t.Fatalf("a workspace being destroyed was made a key (%v)", err)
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
