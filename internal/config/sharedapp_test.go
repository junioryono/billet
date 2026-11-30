package config

import (
	"strings"
	"testing"
)

// sharedAppConfig is repositoryConfig (the github block is acme/widgets) with a
// further repository of the same owner served by the github block's App, and
// each tier naming one of the two.
func sharedAppConfig(t *testing.T, entry string) string {
	t.Helper()

	body := repositoryConfig(t) + "targets:\n" + entry

	for label, target := range map[string]string{
		"billet-4vcpu-ubuntu-2404": "default",
		"billet-8vcpu-ubuntu-2404": "gadgets",
	} {
		tier := "  - label: " + label + "\n"
		if !strings.Contains(body, tier) {
			t.Fatalf("the fixture's tier %s has changed, so this case patches nothing", label)
		}

		body = strings.Replace(body, tier, tier+"    target: "+target+"\n", 1)
	}

	return body
}

const gadgetsSharing = "  - name: gadgets\n    repository: acme/gadgets\n    app: default\n"

// A further repository naming the github block's App is served by it: the view
// carries the holder's identity and key, and says whose they are.
func TestARepositoryTargetSharesAnotherTargetsApp(t *testing.T) {
	cfg, err := Load(writeConfig(t, sharedAppConfig(t, gadgetsSharing)))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	holder, ok := cfg.GitHubTarget(DefaultTargetName)
	if !ok || !holder.HoldsOwnApp() || holder.AppHolder != DefaultTargetName {
		t.Fatalf("the github block resolved as %+v, want it to hold its own App", holder)
	}

	sharer, ok := cfg.GitHubTarget("gadgets")
	if !ok {
		t.Fatal("the sharing target is not among the config's targets")
	}

	if sharer.HoldsOwnApp() || sharer.AppHolder != DefaultTargetName {
		t.Errorf("the sharing target resolved as holding %q, want the github block's App", sharer.AppHolder)
	}

	if sharer.AppID != 12345 || sharer.InstallationID != 67890 ||
		sharer.PrivateKeyPath != "/etc/billet/app.pem" || sharer.Repository != "acme/gadgets" {
		t.Errorf("the sharing target resolved as %+v, want the github block's App on acme/gadgets", sharer)
	}

	// ONE KEY, ONE NAME: the store parameter and the key file are the holder's.
	if got := sharer.KeyName("github-app-key"); got != "github-app-key" {
		t.Errorf("the sharing target's key name is %q, want the holder's bare leaf", got)
	}

	sharers := cfg.AppSharers("gadgets")
	if len(sharers) != 2 || sharers[0].Name != DefaultTargetName || sharers[1].Name != "gadgets" {
		t.Errorf("AppSharers named %+v, want the holder and the sharer in config order", sharers)
	}
}

// The App's holder may be a targets entry, whose key name is its own suffixed
// leaf for every target it serves, and an owner that differs only in case is
// the same GitHub account.
func TestAnAppHeldByATargetsEntryIsSharedUnderItsName(t *testing.T) {
	entry := "  - name: tools\n    repository: Someone/tools\n    app_id: 777\n    installation_id: 888\n" +
		"    private_key_path: /etc/billet/app-tools.pem\n" +
		"  - name: gadgets\n    repository: someone/gadgets\n    app: tools\n"

	cfg, err := Load(writeConfig(t, sharedAppConfig(t, entry)))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	sharer, _ := cfg.GitHubTarget("gadgets")
	if sharer.AppHolder != "tools" || sharer.AppID != 777 || sharer.InstallationID != 888 {
		t.Errorf("the sharing target resolved as %+v, want tools' App", sharer)
	}

	if got := sharer.KeyName("github-app-key"); got != "github-app-key-tools" {
		t.Errorf("the sharing target's key name is %q, want tools' leaf", got)
	}

	if got := cfg.AppSharers(DefaultTargetName); len(got) != 1 {
		t.Errorf("the github block's App serves %d targets, want only itself", len(got))
	}
}

func TestAnAppIsSharedOnlyBetweenRepositoriesOfOneOwner(t *testing.T) {
	for _, tc := range []struct {
		name, entry, want string
		body              func(string) string
	}{
		{
			name:  "identity beside app",
			entry: gadgetsSharing + "    app_id: 12345\n    installation_id: 67890\n",
			want:  "targets[gadgets].app_id is written beside app",
		},
		{
			name:  "installation id beside app",
			entry: gadgetsSharing + "    installation_id: 67890\n",
			want:  "targets[gadgets].installation_id is written beside app",
		},
		{
			name:  "key path beside app",
			entry: gadgetsSharing + "    private_key_path: /etc/billet/app.pem\n",
			want:  "targets[gadgets].private_key_path is written beside app",
		},
		{
			name:  "client id beside app",
			entry: gadgetsSharing + "    client_id: Iv1.abc\n",
			want:  "targets[gadgets].client_id is written beside app",
		},
		{
			name:  "unknown holder",
			entry: "  - name: gadgets\n    repository: acme/gadgets\n    app: nobody\n",
			want:  `targets[gadgets].app names "nobody", which is not another target`,
		},
		{
			name:  "itself",
			entry: "  - name: gadgets\n    repository: acme/gadgets\n    app: gadgets\n",
			want:  `targets[gadgets].app names "gadgets", which is not another target`,
		},
		{
			name: "a chain",
			entry: gadgetsSharing +
				"  - name: tools\n    repository: acme/tools\n    app: gadgets\n",
			want: `targets[tools].app names "gadgets", which is not another target`,
		},
		{
			name:  "the holder's own repository",
			entry: "  - name: gadgets\n    repository: Acme/Widgets\n    app: default\n",
			want:  "targets[gadgets].repository Acme/Widgets is already served by github",
		},
		{
			name: "two sharers of one repository",
			entry: gadgetsSharing +
				"  - name: gadgets-again\n    repository: acme/Gadgets\n    app: default\n",
			want: "targets[gadgets-again].repository acme/Gadgets is already served by targets[gadgets]",
		},
		{
			name:  "another owner",
			entry: "  - name: gadgets\n    repository: someone/gadgets\n    app: default\n",
			want:  "this repository belongs to someone",
		},
		{
			name:  "an organization sharer",
			entry: "  - name: gadgets\n    org: acme\n    app: default\n",
			want:  "targets[gadgets].app is written on an organization target",
		},
		{
			name:  "an organization holder",
			entry: gadgetsSharing,
			body: func(body string) string {
				return strings.Replace(body, "  repository: acme/widgets\n", "  org: acme\n", 1)
			},
			want: "names github, an organization target",
		},
		{
			name:  "the github block sharing",
			entry: gadgetsSharing,
			body: func(body string) string {
				return strings.Replace(body, "  repository: acme/widgets\n", "  repository: acme/widgets\n  app: gadgets\n", 1)
			},
			want: "github.app is written, and the github block always holds its own App",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := sharedAppConfig(t, tc.entry)
			if tc.body != nil {
				patched := tc.body(body)
				if patched == body {
					t.Fatal("the patch changed nothing")
				}

				body = patched
			}

			_, err := Load(writeConfig(t, body))
			if err == nil {
				t.Fatal("Load accepted the config")
			}

			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("the refusal does not say %q:\n%v", tc.want, err)
			}
		})
	}
}

// An unresolved reference leaves the sharer with no App to mint with, rather
// than a guess at one.
func TestAnUnresolvedAppLeavesTheTargetWithNoIdentity(t *testing.T) {
	cfg := &Config{
		GitHub: &GitHubConfig{Repository: "acme/widgets", AppID: 1, InstallationID: 2, PrivateKeyPath: "/k"},
		Targets: []GitHubConfig{
			{Name: "gadgets", Repository: "acme/gadgets", App: "nobody"},
			{Name: "tools", Repository: "acme/tools", App: "gadgets"},
		},
	}

	for _, name := range []string{"gadgets", "tools"} {
		target, _ := cfg.GitHubTarget(name)
		if target.AppID != 0 || target.InstallationID != 0 || target.PrivateKeyPath != "" ||
			target.AppHolder != "" || target.HoldsOwnApp() {
			t.Errorf("%s resolved as %+v, want no App at all", name, target)
		}

		if got := cfg.AppSharers(name); got != nil {
			t.Errorf("%s's App serves %+v, want none", name, got)
		}
	}
}

// Under the store backend a sharer names no path either, and the holder's
// parameter serves both.
func TestASharedAppUnderTheStoreBackendLoads(t *testing.T) {
	const identity = "  identity:\n    backend: aws-ssm\n    aws_ssm:\n      region: us-east-1\n      prefix: /billet/prod\n"

	body := strings.Replace(sharedAppConfig(t, gadgetsSharing),
		"  max_vcpu: 120\n", "  max_vcpu: 120\n"+identity, 1)
	body = strings.Replace(body, "  private_key_path: /etc/billet/app.pem\n", "", 1)

	cfg, err := Load(writeConfig(t, body))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if sharer, _ := cfg.GitHubTarget("gadgets"); sharer.KeyName("github-app-key") != "github-app-key" {
		t.Errorf("the sharer's parameter is %q, want the holder's", sharer.KeyName("github-app-key"))
	}
}
