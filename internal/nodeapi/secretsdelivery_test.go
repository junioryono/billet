package nodeapi

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/workspacesecret"
)

const deliveredValue = "SECRET-VALUE-DO-NOT-LEAK"

func aSecretsDelivery() WorkspaceDelivery {
	return WorkspaceDelivery{Kind: DeliveryWorkspaceSecrets, Secrets: &SecretSet{Epoch: 4, Sequence: 2,
		Entries: []SecretEntry{
			{Target: "env", Name: "API_KEY", Value: NewSecretBytes([]byte(deliveredValue))},
			{Target: "file", Name: "api/.env", Value: NewSecretBytes([]byte("A=" + deliveredValue))},
		}}}
}

// A SET OF SECRETS RENDERS REDACTED THROUGH FMT AND SLOG, AND WHOLE ON THE WIRE (#1008):
// the node needs every value, so encoding/json writes each, and every other rendering of
// a value, a set, a delivery or a command carrying one says nothing of it.
func TestASetOfSecretsIsRedactedEverywhereButTheWire(t *testing.T) {
	t.Parallel()

	d := aSecretsDelivery()
	ws := WorkspaceCommand{Compute: "c1", Workspace: "w1", Repository: "acme/web", Deliveries: []WorkspaceDelivery{d}}
	cmd := Command{ID: "cmd-1", Kind: CommandWorkspaceDeliver, Workspace: &ws}

	for name, value := range map[string]any{"value": d.Secrets.Entries[0].Value, "set": *d.Secrets,
		"entry": d.Secrets.Entries[0], "delivery": d, "deliveries": ws.Deliveries, "workspace command": ws,
		"command": cmd} {
		var text, js bytes.Buffer

		slog.New(slog.NewTextHandler(&text, nil)).Info("x", "value", value)
		slog.New(slog.NewJSONHandler(&js, nil)).Info("x", "value", value)

		for handler, out := range map[string]string{"text": text.String(), "json": js.String()} {
			if leaks(out) {
				t.Errorf("slog's %s handler wrote the %s's value: %s", handler, name, out)
			}
		}

		for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%X", "%d", "%p", "%w", "%t"} {
			if got := fmt.Sprintf(verb, value); leaks(got) {
				t.Errorf("%s rendered the %s's value: %s", verb, name, got)
			}
		}
	}

	raw, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}

	var back WorkspaceDelivery
	if err := json.Unmarshal(raw, &back); err != nil || back.Secrets == nil || len(back.Secrets.Entries) != 2 ||
		string(back.Secrets.Entries[0].Value.Reveal()) != deliveredValue {
		t.Fatalf("the wire read back %s as %+v, %v", raw, back, err)
	}
}

// A VALUE THAT IS NOT TEXT CROSSES THE WIRE AS IT WAS: a file may hold any bytes, which
// a JSON string would have replaced.
func TestASecretsBytesCrossTheWireUnchanged(t *testing.T) {
	t.Parallel()

	value := []byte{0x00, 0xff, 0xfe, '\n', 0x80, 'x'}
	d := WorkspaceDelivery{Kind: DeliveryWorkspaceSecrets, Secrets: &SecretSet{Epoch: 1, Sequence: 1,
		Entries: []SecretEntry{{Target: "file", Name: "keystore.p12", Value: NewSecretBytes(value)}}}}

	raw, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}

	var back WorkspaceDelivery
	if err := json.Unmarshal(raw, &back); err != nil || !bytes.Equal(back.Secrets.Entries[0].Value.Reveal(), value) {
		t.Errorf("the bytes read back as %v, %v", back.Secrets, err)
	}
}

// A SECRETS DELIVERY IS CHECKED WHOLE, by the rules the guest holds it to, and its
// refusal quotes no value.
func TestASecretsDeliveryIsCheckedWhole(t *testing.T) {
	t.Parallel()

	if err := aSecretsDelivery().Check(); err != nil {
		t.Fatalf("a whole set was refused: %v", err)
	}

	empty := WorkspaceDelivery{Kind: DeliveryWorkspaceSecrets, Secrets: &SecretSet{Epoch: 1, Sequence: 1}}
	if err := empty.Check(); err != nil {
		t.Errorf("the empty set, which removes what a guest held, was refused: %v", err)
	}

	for name, change := range map[string]func(*WorkspaceDelivery){
		"no set":                 func(d *WorkspaceDelivery) { d.Secrets = nil },
		"no epoch":               func(d *WorkspaceDelivery) { d.Secrets.Epoch = 0 },
		"no sequence":            func(d *WorkspaceDelivery) { d.Secrets.Sequence = -1 },
		"a token's fields":       func(d *WorkspaceDelivery) { d.Repository = "acme/web" },
		"a token":                func(d *WorkspaceDelivery) { d.Token = NewCredential("ghs_x") },
		"an entry with no value": func(d *WorkspaceDelivery) { d.Secrets.Entries[0].Value = nil },
		"a reserved name": func(d *WorkspaceDelivery) {
			d.Secrets.Entries[0].Name = "LD_PRELOAD"
		},
		"a path into .git": func(d *WorkspaceDelivery) {
			d.Secrets.Entries[1].Name = ".git/hooks/pre-commit"
		},
		"a target nothing defines": func(d *WorkspaceDelivery) { d.Secrets.Entries[0].Target = "argv" },
		"a name twice": func(d *WorkspaceDelivery) {
			d.Secrets.Entries = append(d.Secrets.Entries, d.Secrets.Entries[0])
		},
		"an environment past its bound": func(d *WorkspaceDelivery) {
			d.Secrets.Entries = nil
			for i := range 10 {
				d.Secrets.Entries = append(d.Secrets.Entries, SecretEntry{Target: "env",
					Name: fmt.Sprintf("BIG_%d", i), Value: NewSecretBytes(bytes.Repeat([]byte("x"),
						workspacesecret.MaxEnvValue))})
			}
		},
	} {
		d := aSecretsDelivery()
		change(&d)

		err := d.Check()
		if err == nil {
			t.Errorf("%s was accepted", name)

			continue
		}

		if strings.Contains(err.Error(), deliveredValue) {
			t.Errorf("the refusal of %s quotes a value: %v", name, err)
		}
	}

	token := aDelivery()
	token.Secrets = aSecretsDelivery().Secrets

	if err := token.Check(); err == nil {
		t.Error("a repository token's delivery carrying a set was accepted")
	}
}

// A LATER SET IS NEWER: by its epoch first, its sequence within one.
func TestASetIsNewerByItsEpochThenItsSequence(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		a, b  SecretSet
		newer bool
	}{
		{SecretSet{Epoch: 2, Sequence: 1}, SecretSet{Epoch: 1, Sequence: 99}, true},
		{SecretSet{Epoch: 1, Sequence: 3}, SecretSet{Epoch: 1, Sequence: 2}, true},
		{SecretSet{Epoch: 1, Sequence: 2}, SecretSet{Epoch: 1, Sequence: 2}, false},
		{SecretSet{Epoch: 1, Sequence: 99}, SecretSet{Epoch: 2, Sequence: 1}, false},
	} {
		if got := tc.a.Newer(tc.b); got != tc.newer {
			t.Errorf("%d.%d newer than %d.%d: %v, want %v", tc.a.Epoch, tc.a.Sequence, tc.b.Epoch, tc.b.Sequence, got,
				tc.newer)
		}
	}
}

// A COMMAND LOGS THE KINDS IT DELIVERS, the secrets' among them, and Has finds each.
func TestDeliveriesSayWhatTheyHold(t *testing.T) {
	t.Parallel()

	ds := WorkspaceDeliveries{aDelivery(), aSecretsDelivery()}
	if !ds.Has(DeliveryWorkspaceSecrets) || !ds.Has(DeliveryRepositoryToken) || ds.Has("model-credential") ||
		WorkspaceDeliveries(nil).Has(DeliveryWorkspaceSecrets) {
		t.Error("Has does not say what the deliveries hold")
	}

	var js bytes.Buffer

	slog.New(slog.NewJSONHandler(&js, nil)).Info("x", "value", WorkspaceCommand{Deliveries: ds})

	if !strings.Contains(js.String(), `"deliveries":["repository-token","workspace-secrets"]`) {
		t.Errorf("a workspace command logs %s", js.String())
	}
}

// leaks reports whether out holds the delivered value in any representation a rendering
// could take: as it is, in hex, in base64, or as the decimal bytes fmt prints a slice as.
func leaks(out string) bool {
	digits := make([]string, 0, len(deliveredValue))
	for _, b := range []byte(deliveredValue) {
		digits = append(digits, strconv.Itoa(int(b)))
	}

	decimal := strings.Join(digits, " ")

	return strings.Contains(out, deliveredValue) || strings.Contains(out, fmt.Sprintf("%x", deliveredValue)) ||
		strings.Contains(out, base64.StdEncoding.EncodeToString([]byte(deliveredValue))) ||
		strings.Contains(out, decimal)
}

// AN EMPTY VALUE CROSSES THE WIRE AS AN EMPTY STRING, never null, which the node would
// read as a value missing and refuse the whole command over; a value never made is
// refused.
func TestAnEmptyValueCrossesTheWireAsOne(t *testing.T) {
	t.Parallel()

	d := WorkspaceDelivery{Kind: DeliveryWorkspaceSecrets, Secrets: &SecretSet{Epoch: 1, Sequence: 1,
		Entries: []SecretEntry{{Target: "file", Name: "empty", Value: NewSecretBytes(nil)}}}}

	raw, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}

	var back WorkspaceDelivery
	if err := json.Unmarshal(raw, &back); err != nil || back.Check() != nil || back.Secrets.Entries[0].Value.Len() != 0 {
		t.Errorf("an empty value read back from %s as %+v, %v", raw, back.Secrets, err)
	}

	for _, value := range []string{`null`, `{}`, `{"b":null}`} {
		missing := WorkspaceDelivery{Kind: DeliveryWorkspaceSecrets}
		body := `{"kind":"workspace-secrets","secrets":{"epoch":1,"sequence":1,"entries":[{"target":"file",` +
			`"name":"x","value":` + value + `}]}}`

		if err := json.Unmarshal([]byte(body), &missing); err != nil {
			t.Fatalf("%s: %v", value, err)
		}

		if err := missing.Check(); err == nil {
			t.Errorf("a value of %s was accepted", value)
		}
	}
}
