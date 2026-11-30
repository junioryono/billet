package config

import (
	"strings"
	"testing"
)

const githubKeyLine = "  private_key_path: /etc/billet/app.pem\n"

// withWorkspacesApp is validConfig with block appended to its github section.
func withWorkspacesApp(t *testing.T, block string) string {
	t.Helper()

	body := strings.Replace(validConfig, githubKeyLine, githubKeyLine+block, 1)
	if body == validConfig {
		t.Fatal("validConfig's github section has changed, so this case adds nothing")
	}

	return body
}

const goodWorkspacesApp = "  workspaces_app:\n    app_id: 777\n    client_id: Iv1.abc\n" +
	"    installation_id: 888\n    private_key_path: /etc/billet/app-private-key-workspaces.pem\n"

func TestAWorkspacesAppLoadsOntoItsTarget(t *testing.T) {
	t.Parallel()

	cfg, err := Load(writeConfig(t, withWorkspacesApp(t, goodWorkspacesApp)))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	target, ok := cfg.GitHubTarget(DefaultTargetName)
	if !ok || target.WorkspacesApp == nil {
		t.Fatalf("the default target carries no workspaces App: %+v", target)
	}

	w := target.WorkspacesApp
	if w.AppID != 777 || w.InstallationID != 888 || w.ClientID != "Iv1.abc" ||
		w.PrivateKeyPath != "/etc/billet/app-private-key-workspaces.pem" {
		t.Errorf("the workspaces App was not read as written: %+v", w)
	}

	// A COPY, so a reader of the view cannot change the parsed config.
	w.AppID = 1
	if cfg.GitHub.WorkspacesApp.AppID != 777 {
		t.Error("the target view shares the config's workspaces block")
	}
}

func TestATargetWithoutAWorkspacesAppHasNone(t *testing.T) {
	t.Parallel()

	cfg, err := Load(writeConfig(t, validConfig))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if target, _ := cfg.GitHubTarget(DefaultTargetName); target.WorkspacesApp != nil {
		t.Errorf("a target that wrote no workspaces_app has one: %+v", target.WorkspacesApp)
	}
}

func TestAWorkspacesAppBilletCannotUseIsRefused(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ name, block, want string }{
		{"no app id", "  workspaces_app:\n    installation_id: 888\n    private_key_path: /etc/billet/ws.pem\n",
			"github.workspaces_app.app_id is required"},
		{"no installation", "  workspaces_app:\n    app_id: 777\n    private_key_path: /etc/billet/ws.pem\n",
			"github.workspaces_app.installation_id is required"},
		{"no key path", "  workspaces_app:\n    app_id: 777\n    installation_id: 888\n",
			"github.workspaces_app.private_key_path is required"},
		{"the runner App itself", "  workspaces_app:\n    app_id: 12345\n    installation_id: 888\n" +
			"    private_key_path: /etc/billet/ws.pem\n", "is the target's own App"},
		{"the runner App's key file", "  workspaces_app:\n    app_id: 777\n    installation_id: 888\n" +
			"    private_key_path: /etc/billet/./app.pem\n", "which github already names"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, err := Load(writeConfig(t, withWorkspacesApp(t, tc.block)))
			if err == nil {
				t.Fatal("Load accepted it")
			}

			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("the error does not say %q: %v", tc.want, err)
			}
		})
	}
}

// TWO TARGETS' WORKSPACES APPS ARE TWO CREDENTIALS, and one file cannot be both.
func TestTwoWorkspacesAppsMayNotShareAKeyFile(t *testing.T) {
	t.Parallel()

	body := withWorkspacesApp(t, goodWorkspacesApp) + "targets:\n  - name: beta\n    org: beta\n" +
		"    app_id: 22\n    installation_id: 23\n    private_key_path: /etc/billet/beta.pem\n" +
		"    workspaces_app:\n      app_id: 24\n      installation_id: 25\n" +
		"      private_key_path: /etc/billet/app-private-key-workspaces.pem\n"
	body = strings.ReplaceAll(body, "    provider: firecracker\n    vcpu:", "    provider: firecracker\n    target: default\n    vcpu:")

	_, err := Load(writeConfig(t, body))
	if err == nil {
		t.Fatal("two workspaces Apps sharing one key file loaded")
	}

	if !strings.Contains(err.Error(), "targets[beta].workspaces_app.private_key_path") {
		t.Errorf("the refusal does not name the second block: %v", err)
	}
}

// THE KEY LIVES IN A FILE OR NOWHERE YET, and a block the store or a broker would
// have to serve is refused by name, citing where that is tracked.
func TestAWorkspacesAppIsRefusedWhereItsKeyHasNowhereToLive(t *testing.T) {
	t.Parallel()

	ws := "  workspaces_app:\n    app_id: 777\n    installation_id: 888\n"

	ssm := strings.Replace(keylessServerWith("  identity_dir: "+t.TempDir()+"\n  identity:\n    backend: aws-ssm\n"+
		"    aws_ssm:\n      region: us-west-2\n      prefix: /billet/prod\n"), "server:\n", ws+"server:\n", 1)

	_, err := loadServer(t, ssm)
	if err == nil || !strings.Contains(err.Error(), "server.identity.backend is aws-ssm") ||
		!strings.Contains(err.Error(), WorkspacesAppKeyFollowUp) {
		t.Errorf("a workspaces App under the identity store was not refused by name: %v", err)
	}

	broker := strings.Replace(keylessServerWith("  state_dir: "+t.TempDir()+"\n  token_broker:\n"+
		"    url: https://broker.internal:8443\n    client_key_path: /etc/billet/broker-client.key\n"),
		"server:\n", ws+"    private_key_path: /etc/billet/ws.pem\nserver:\n", 1)

	_, err = loadServer(t, broker)
	if err == nil || !strings.Contains(err.Error(), "server.token_broker is set: a broker mints no workspace token") {
		t.Errorf("a workspaces App beside a broker was not refused by name: %v", err)
	}

	// AND WITHOUT THE BLOCK, BOTH LOAD, so the refusal is the block's.
	for name, body := range map[string]string{
		"store":  strings.Replace(ssm, ws, "", 1),
		"broker": strings.Replace(broker, ws+"    private_key_path: /etc/billet/ws.pem\n", "", 1),
	} {
		if _, err := loadServer(t, body); err != nil {
			t.Errorf("the %s config without a workspaces App does not load: %v", name, err)
		}
	}
}
