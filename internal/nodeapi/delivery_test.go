package nodeapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"
)

const deliveredSecret = "ghs_DELIVERED-SECRET-DO-NOT-LEAK"

func aDelivery() WorkspaceDelivery {
	return WorkspaceDelivery{Kind: DeliveryRepositoryToken, Repository: "acme/web", Token: NewCredential(deliveredSecret),
		ExpiresAt: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)}
}

// A CREDENTIAL ON THE NODE WIRE RENDERS REDACTED THROUGH FMT AND SLOG, AND WHOLE ON THE
// WIRE (#1001): the node needs the value, so encoding/json writes it and reads it back,
// and every other rendering says [redacted].
func TestACredentialIsRedactedEverywhereButTheWire(t *testing.T) {
	t.Parallel()

	c := NewCredential(deliveredSecret)

	// %p, %w AND %t ARE VERBS FMT REFUSES, which turn every method off and print the
	// value as it is: a named string printed the token through each.
	for _, verb := range []string{"%v", "%s", "%+v", "%#v", "%q", "%x", "%d", "%T %v", "%p", "%w", "%t"} {
		if got := fmt.Sprintf(verb, c); strings.Contains(got, deliveredSecret) || strings.Contains(got,
			fmt.Sprintf("%x", deliveredSecret)) {
			t.Errorf("%s rendered %q", verb, got)
		}
	}

	var text, js bytes.Buffer

	slog.New(slog.NewTextHandler(&text, nil)).Info("x", "credential", c)
	slog.New(slog.NewJSONHandler(&js, nil)).Info("x", "credential", c)

	for name, out := range map[string]string{"text": text.String(), "json": js.String()} {
		if strings.Contains(out, deliveredSecret) || !strings.Contains(out, "[redacted]") {
			t.Errorf("slog's %s handler wrote %q", name, out)
		}
	}

	raw, err := json.Marshal(aDelivery())
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(string(raw), deliveredSecret) {
		t.Fatalf("the wire carries %s, without the token the node needs", raw)
	}

	var back WorkspaceDelivery
	if err := json.Unmarshal(raw, &back); err != nil || back.Token == nil || back.Token.Reveal() != deliveredSecret ||
		!back.ExpiresAt.Equal(aDelivery().ExpiresAt) {
		t.Errorf("the wire read back %v, %v", back, err)
	}

	if NewCredential("") != nil || Credential("").String() != "" {
		t.Error("an empty credential renders as a redacted one, which would hide that there is none")
	}
}

// NOTHING LOGS A COMMAND CARRYING A TOKEN WITH THE TOKEN IN IT: slog's JSON handler
// encodes a struct with encoding/json, which writes the credential as the wire does, so a
// command, a workspace command and a delivery each render themselves by ids and kinds.
func TestNoCommandLogsItsToken(t *testing.T) {
	t.Parallel()

	ws := WorkspaceCommand{Compute: "c1", Workspace: "w1", Repository: "acme/web",
		Deliveries: []WorkspaceDelivery{aDelivery()}}
	cmd := Command{ID: "cmd-1", Kind: CommandWorkspaceDeliver, Workspace: &ws}

	for name, value := range map[string]any{"command": cmd, "workspace command": ws, "delivery": aDelivery(),
		"delivery list": ws.Deliveries} {
		var text, js bytes.Buffer

		slog.New(slog.NewTextHandler(&text, nil)).Info("x", "value", value)
		slog.New(slog.NewJSONHandler(&js, nil)).Info("x", "value", value)

		for handler, out := range map[string]string{"text": text.String(), "json": js.String()} {
			if strings.Contains(out, deliveredSecret) {
				t.Errorf("slog's %s handler wrote the %s's token: %s", handler, name, out)
			}
		}

		for _, verb := range []string{"%v", "%+v", "%#v", "%p", "%w", "%t", "%x"} {
			if got := fmt.Sprintf(verb, value); strings.Contains(got, deliveredSecret) ||
				strings.Contains(got, fmt.Sprintf("%x", deliveredSecret)) {
				t.Errorf("%s rendered the %s's token: %s", verb, name, got)
			}
		}
	}

	var js bytes.Buffer

	slog.New(slog.NewJSONHandler(&js, nil)).Info("x", "value", ws)

	if !strings.Contains(js.String(), `"deliveries":["repository-token"]`) {
		t.Errorf("a workspace command logs %s, without the kinds it delivers", js.String())
	}
}

// A DELIVERY IS CHECKED WHOLE, AND ITS REFUSAL QUOTES NO TOKEN.
func TestADeliveryIsCheckedWhole(t *testing.T) {
	t.Parallel()

	if err := aDelivery().Check(); err != nil {
		t.Fatalf("a whole repository token was refused: %v", err)
	}

	for name, change := range map[string]func(*WorkspaceDelivery){
		"a kind nothing defines": func(d *WorkspaceDelivery) { d.Kind = "model-credential" },
		"no kind":                func(d *WorkspaceDelivery) { d.Kind = "" },
		"no repository":          func(d *WorkspaceDelivery) { d.Repository = "" },
		"no token":               func(d *WorkspaceDelivery) { d.Token = NewCredential("") },
		"a token past any GitHub mints": func(d *WorkspaceDelivery) {
			d.Token = NewCredential(strings.Repeat("x", maxDeliveredToken+1))
		},
		"no expiry": func(d *WorkspaceDelivery) { d.ExpiresAt = time.Time{} },
		"a token with a space": func(d *WorkspaceDelivery) {
			d.Token = NewCredential(deliveredSecret + " x")
		},
		"a token with a newline": func(d *WorkspaceDelivery) {
			d.Token = NewCredential(deliveredSecret + "\nquit=1")
		},
		"a token outside ASCII": func(d *WorkspaceDelivery) {
			d.Token = NewCredential(deliveredSecret + "é")
		},
	} {
		d := aDelivery()
		change(&d)

		err := d.Check()
		if err == nil {
			t.Errorf("%s was accepted", name)

			continue
		}

		if strings.Contains(err.Error(), deliveredSecret) || strings.Contains(err.Error(), "xxxxxxxx") {
			t.Errorf("the refusal of %s quotes the token: %v", name, err)
		}
	}
}
