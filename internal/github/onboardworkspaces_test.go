package github

import (
	"context"
	"maps"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A WORKSPACES APP IS CREATED BY THE SAME FLOW, asking for the workspaces set alone
// (the browser's manifest check holds the exact set), and verified against it.
func TestAWorkspacesAppIsOnboardedWithItsOwnPermissionSet(t *testing.T) {
	fake := newFakeGitHub(t)
	fake.role = RoleWorkspaces
	fake.permissions = WorkspacesPermissions()

	srv := httptest.NewServer(fake.handler())
	defer srv.Close()

	b := &browser{t: t, fake: fake, client: srv.Client()}

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	result, err := Onboard(ctx, OnboardOptions{
		Role:         RoleWorkspaces,
		Target:       OrganizationTarget("acme"),
		Name:         "billet-workspaces",
		OpenBrowser:  b.open,
		Log:          func(string, ...any) {},
		Client:       srv.Client(),
		InstallPoll:  20 * time.Millisecond,
		apiBase:      srv.URL,
		OnAppCreated: func(*App) error { return nil },
	})
	b.pending.Wait()

	if err != nil {
		t.Fatalf("Onboard: %v", err)
	}

	if result.Installation.ID != fake.installationID {
		t.Errorf("installation id = %d, want %d", result.Installation.ID, fake.installationID)
	}

	if b.manifests.Load() == 0 {
		t.Fatal("no manifest reached the browser, so its permission set was never checked")
	}
}

// AN INSTALLATION HOLDING THE RUNNER SET IS NOT A WORKSPACES APP, and the flow says
// so after the key is saved, as it does for a runner App holding too much.
func TestAWorkspacesOnboardingRefusesAnInstallationWithAnotherSet(t *testing.T) {
	fake := newFakeGitHub(t)
	fake.role = RoleWorkspaces
	fake.permissions = WorkspacesPermissions()
	fake.permissions["administration"] = "write"

	srv := httptest.NewServer(fake.handler())
	defer srv.Close()

	b := &browser{t: t, fake: fake, client: srv.Client()}

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	saved := false

	_, err := Onboard(ctx, OnboardOptions{
		Role:         RoleWorkspaces,
		Target:       OrganizationTarget("acme"),
		OpenBrowser:  b.open,
		Log:          func(string, ...any) {},
		Client:       srv.Client(),
		InstallPoll:  20 * time.Millisecond,
		apiBase:      srv.URL,
		OnAppCreated: func(*App) error { saved = true; return nil },
	})
	b.pending.Wait()

	if err == nil || !strings.Contains(err.Error(), "permission mismatch") {
		t.Fatalf("a workspaces App holding administration was accepted: %v", err)
	}

	if !saved {
		t.Error("the key was not saved before the refusal, so the App is orphaned")
	}
}

func TestAWorkspacesOnboardingAsksForNoActionsPermission(t *testing.T) {
	t.Parallel()

	_, err := Onboard(t.Context(), OnboardOptions{
		Role: RoleWorkspaces, Actions: ActionsRead, Target: OrganizationTarget("acme"),
		Log: func(string, ...any) {}, OnAppCreated: func(*App) error { return nil },
	})
	if err == nil || !strings.Contains(err.Error(), "asks for no actions permission") {
		t.Errorf("a workspaces onboarding asking for actions was not refused: %v", err)
	}
}

func TestTheWorkspacesSetIsExactlyWhatAWorkspaceNeeds(t *testing.T) {
	t.Parallel()

	want := map[string]string{"metadata": "read", "contents": "write", "pull_requests": "write"}
	if got := WorkspacesPermissions(); !maps.Equal(got, want) {
		t.Errorf("the workspaces set is %v, want %v", got, want)
	}

	m := NewWorkspacesManifest("w", "http://127.0.0.1:1/callback", "http://127.0.0.1:1/installed")
	if !maps.Equal(m.Permissions, want) || m.Public || m.HookAttributes == nil || m.HookAttributes.Active {
		t.Errorf("the workspaces manifest is not private, inactive and exactly the set: %+v", m)
	}

	// A COPY: a caller writing to it changes no later manifest.
	WorkspacesPermissions()["administration"] = "write"
	if _, leaked := WorkspacesPermissions()["administration"]; leaked {
		t.Error("WorkspacesPermissions handed out the package's own map")
	}
}

func TestAWorkspacesInstallationIsCheckedExactlyBothWays(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		perms map[string]string
		want  []string
	}{
		{"exact", WorkspacesPermissions(), nil},
		{"missing pull requests", map[string]string{"metadata": "read", "contents": "write"},
			[]string{"pull_requests: want write, not granted"}},
		{"read where write is needed", map[string]string{"metadata": "read", "contents": "read",
			"pull_requests": "write"}, []string{"contents: want write, granted read"}},
		{"actions read, which a runner App may hold", map[string]string{"metadata": "read", "contents": "write",
			"pull_requests": "write", "actions": "read"}, []string{"actions: granted read, but a workspaces App never needs it"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := (&Installation{Permissions: tc.perms}).WorkspacesPermissionMismatches()
			if strings.Join(got, "|") != strings.Join(tc.want, "|") {
				t.Errorf("mismatches = %q, want %q", got, tc.want)
			}
		})
	}
}
