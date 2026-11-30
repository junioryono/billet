package config

import (
	"fmt"
	"path/filepath"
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

// ONE FILE BY TWO SPELLINGS IS STILL ONE KEY: a runner key written relative and a
// workspaces key written absolute.
func TestAWorkspacesKeyMayNotBeTheRunnerKeyByAnotherPath(t *testing.T) {
	t.Parallel()

	abs, err := filepath.Abs("app-relative.pem")
	if err != nil {
		t.Fatal(err)
	}

	body := strings.Replace(validConfig, "  private_key_path: /etc/billet/app.pem\n",
		"  private_key_path: app-relative.pem\n  workspaces_app:\n    app_id: 777\n    installation_id: 888\n"+
			"    private_key_path: "+abs+"\n", 1)

	if _, err := Load(writeConfig(t, body)); err == nil || !strings.Contains(err.Error(), "another path to the same file") {
		t.Errorf("a workspaces key naming the runner key by another path: %v", err)
	}
}

// NO TARGET'S RUNNER APP IS ANOTHER TARGET'S WORKSPACES APP, through a key file of
// its own or not.
func TestAnotherTargetsRunnerAppIsNoWorkspacesApp(t *testing.T) {
	t.Parallel()

	targets := "targets:\n  - name: beta\n    org: beta\n    app_id: 22\n    installation_id: 23\n" +
		"    private_key_path: /etc/billet/beta.pem\n    workspaces_app:\n      app_id: %d\n" +
		"      installation_id: 25\n      private_key_path: /etc/billet/beta-ws.pem\n"
	retarget := func(body string) string {
		return strings.ReplaceAll(body, "    provider: firecracker\n    vcpu:", "    provider: firecracker\n    target: default\n    vcpu:")
	}

	_, err := Load(writeConfig(t, retarget(validConfig+fmt.Sprintf(targets, 12345))))
	if err == nil || !strings.Contains(err.Error(), "targets[beta].workspaces_app.app_id 12345 is github's runner App") {
		t.Errorf("the default target's runner App as beta's workspaces App: %v", err)
	}

	if _, err := Load(writeConfig(t, retarget(validConfig+fmt.Sprintf(targets, 24)))); err != nil {
		t.Errorf("an App of its own was refused: %v", err)
	}
}

// A WORKSPACES APP IS CHECKED WHERE NO CONTROL PLANE IS DECLARED, as it is where one
// is.
func TestAWorkspacesAppIsCheckedWithoutAServer(t *testing.T) {
	t.Parallel()

	nodeOnly := func(block string) string {
		body := strings.Replace(validConfig, "server:\n  listen: 127.0.0.1:7717\n  state_dir: /var/lib/billet/server\n"+
			"  max_vcpu: 120\n  max_memory: 480GiB\n", "", 1)
		if body == validConfig {
			t.Fatal("validConfig's server section has changed")
		}

		return strings.Replace(body, githubKeyLine, githubKeyLine+block, 1)
	}

	for name, tc := range map[string]struct{ block, want string }{
		"no key path": {"  workspaces_app:\n    app_id: 777\n    installation_id: 888\n",
			"github.workspaces_app.private_key_path is required"},
		"the App key's path": {"  workspaces_app:\n    app_id: 777\n    installation_id: 888\n" +
			"    private_key_path: /etc/billet/app.pem\n", "which github already names"},
	} {
		if _, err := Load(writeConfig(t, nodeOnly(tc.block))); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want it to say %q", name, err, tc.want)
		}
	}

	if _, err := Load(writeConfig(t, nodeOnly(goodWorkspacesApp))); err != nil {
		t.Errorf("a good workspaces App on a node's config: %v", err)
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

// A TARGET SHARING ANOTHER'S RUNNER APP NAMES ITS OWN WORKSPACES APP, held to the
// same rules: its fields are checked, and the runner App it shares is no
// workspaces App of its.
func TestASharingTargetsWorkspacesAppIsChecked(t *testing.T) {
	t.Parallel()

	withWorkspaces := func(block string) string {
		return gadgetsSharing + "    workspaces_app:\n" + block
	}

	cfg, err := Load(writeConfig(t, sharedAppConfig(t, withWorkspaces(
		"      app_id: 777\n      installation_id: 888\n      private_key_path: /etc/billet/gadgets-ws.pem\n"))))
	if err != nil {
		t.Fatalf("a sharing target's own workspaces App: %v", err)
	}

	if sharer, ok := cfg.GitHubTarget("gadgets"); !ok || sharer.WorkspacesApp == nil || sharer.WorkspacesApp.AppID != 777 {
		t.Errorf("the sharing target's workspaces App was lost in resolution: %+v", sharer)
	}

	for name, tc := range map[string]struct{ block, want string }{
		"no app id": {"      installation_id: 888\n      private_key_path: /etc/billet/gadgets-ws.pem\n",
			"gadgets].workspaces_app.app_id is required"},
		"the shared runner App": {"      app_id: 12345\n      installation_id: 888\n" +
			"      private_key_path: /etc/billet/gadgets-ws.pem\n", "runner App; workspaces need an App of their own"},
	} {
		if _, err := Load(writeConfig(t, sharedAppConfig(t, withWorkspaces(tc.block)))); err == nil ||
			!strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
}
