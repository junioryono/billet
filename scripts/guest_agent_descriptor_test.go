package scripts_test

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A WORKSPACE'S GUEST SAYS WHICH WORKSPACE IT IS (#518), written afresh at every start from
// its own metadata where its application's scripts read it: workspace.json and
// workspace.env name the workspace, its name, its repository, its checkout and its golden.
// What a fork's snapshot carried from another workspace is removed whatever this one's
// metadata says, a value outside the host's grammar writes neither file, and a checkout
// other than the one mounted is never named.
func TestTheWorkspaceAgentSaysWhichWorkspaceItIs(t *testing.T) {
	t.Parallel()

	block := agentBlock(t, "BILLET_GUEST_WORKSPACE_DESCRIPTOR")

	const (
		id     = "fedcba9876543210fedcba9876543210"
		golden = "0123456789abcdef0123456789abcdef"
	)

	good := map[string]string{
		"workspace": id, "workspace-name": "feature-x", "repository": "Acme/Widgets",
		"checkout-dir": "/work/acme/widgets", "golden": golden,
	}

	with := func(key, value string) map[string]string {
		m := make(map[string]string, len(good))
		for k, v := range good {
			m[k] = v
		}

		if value == "" {
			delete(m, key)
		} else {
			m[key] = value
		}

		return m
	}

	wholeJSON := `{"workspace":"` + id + `","name":"feature-x","repository":"Acme/Widgets",` +
		`"checkout":"/work/acme/widgets","golden":"` + golden + `"}`
	wholeEnv := "BILLET_WORKSPACE_ID=" + id + "\nBILLET_WORKSPACE_NAME=feature-x\nBILLET_REPOSITORY=Acme/Widgets\n" +
		"BILLET_CHECKOUT=/work/acme/widgets\nBILLET_GOLDEN_ID=" + golden + "\n"

	for _, tc := range []struct {
		name  string
		meta  map[string]string
		unans string // a key whose first read gets no answer until a fresh token
		// mounted is where mount_checkout mounted the checkout, "" for nowhere.
		mounted  string
		wantJSON string
		wantEnv  string
	}{
		{name: "its own", meta: good, mounted: "/work/acme/widgets", wantJSON: wholeJSON, wantEnv: wholeEnv},
		{name: "after a fresh token", meta: good, unans: "repository", mounted: "/work/acme/widgets",
			wantJSON: wholeJSON, wantEnv: wholeEnv},
		{name: "no golden", meta: with("golden", ""), mounted: "/work/acme/widgets",
			wantJSON: `{"workspace":"` + id + `","name":"feature-x","repository":"Acme/Widgets",` +
				`"checkout":"/work/acme/widgets"}`,
			wantEnv: "BILLET_WORKSPACE_ID=" + id + "\nBILLET_WORKSPACE_NAME=feature-x\n" +
				"BILLET_REPOSITORY=Acme/Widgets\nBILLET_CHECKOUT=/work/acme/widgets\n"},
		{name: "no name", meta: with("workspace-name", ""), mounted: "/work/acme/widgets",
			wantJSON: `{"workspace":"` + id + `","repository":"Acme/Widgets",` +
				`"checkout":"/work/acme/widgets","golden":"` + golden + `"}`,
			wantEnv: "BILLET_WORKSPACE_ID=" + id + "\nBILLET_REPOSITORY=Acme/Widgets\n" +
				"BILLET_CHECKOUT=/work/acme/widgets\nBILLET_GOLDEN_ID=" + golden + "\n"},
		{name: "no workspace", meta: with("workspace", ""), mounted: "/work/acme/widgets"},
		{name: "no repository", meta: with("repository", ""), mounted: "/work/acme/widgets"},
		{name: "no checkout", meta: with("checkout-dir", ""), mounted: "/work/acme/widgets"},
		{name: "not mounted", meta: good},
		{name: "another checkout than the one mounted", meta: good, mounted: "/work/acme/other"},
		{name: "a workspace id a shell would expand", meta: with("workspace", "$(id)"), mounted: "/work/acme/widgets"},
		{name: "an upper-case id", meta: with("workspace", strings.ToUpper(id)), mounted: "/work/acme/widgets"},
		{name: "a line break in the name", meta: with("workspace-name", "a\nBILLET_X=1"), mounted: "/work/acme/widgets"},
		{name: "a name that is no label", meta: with("workspace-name", "-x"), mounted: "/work/acme/widgets"},
		{name: "a repository with a space", meta: with("repository", "acme/a b"), mounted: "/work/acme/widgets"},
		{name: "a checkout that climbs", meta: with("checkout-dir", "/work/../etc"), mounted: "/work/../etc"},
		{name: "a checkout of one segment", meta: with("checkout-dir", "/work/acme"), mounted: "/work/acme"},
		{name: "a golden that is no id", meta: with("golden", "gold-1"), mounted: "/work/acme/widgets"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			run := filepath.Join(dir, "run", "billet")

			// ANOTHER WORKSPACE'S FILES, as a fork restored from its snapshot holds them.
			if err := os.MkdirAll(run, 0o755); err != nil {
				t.Fatal(err)
			}

			for _, name := range []string{"workspace.json", "workspace.env", ".workspace.env.tmp"} {
				if err := os.WriteFile(filepath.Join(run, name), []byte("theirs"), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			metaDir := filepath.Join(dir, "meta")
			if err := os.MkdirAll(metaDir, 0o755); err != nil {
				t.Fatal(err)
			}

			for k, v := range tc.meta {
				if err := os.WriteFile(filepath.Join(metaDir, k), []byte(v), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			script := `set -euo pipefail
log() { echo "billet-agent: $*" >&2; }
remint() { : >"$REMINTED"; }
sleep() { :; }
fetch() {
	if [ "$1" = "$UNANSWERED" ] && [ ! -e "$REMINTED" ]; then
		return 1
	fi
	[ -e "$META/$1" ] || return 3
	cat "$META/$1"
}
checkout_root=
workspace_checkout=$MOUNTED
` + block + `
echo after
`

			cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
			cmd.Env = append(os.Environ(), "META="+metaDir, "UNANSWERED="+tc.unans, "MOUNTED="+tc.mounted,
				"REMINTED="+filepath.Join(dir, "reminted"), "BILLET_DESCRIPTOR_DIR="+run)

			out, err := cmd.CombinedOutput()
			if err != nil || !strings.HasSuffix(strings.TrimSpace(string(out)), "after") {
				t.Fatalf("the block failed the workspace's branch: %v\n%s", err, out)
			}

			for name, want := range map[string]string{"workspace.json": tc.wantJSON, "workspace.env": tc.wantEnv} {
				got, err := os.ReadFile(filepath.Join(run, name))

				switch {
				case want == "" && !errors.Is(err, os.ErrNotExist):
					t.Errorf("%s holds %q (%v), want none", name, got, err)
				case want != "" && err != nil:
					t.Errorf("%s was not written: %v", name, err)
				case want != "" && name == "workspace.json" && !sameJSON(t, got, want):
					t.Errorf("%s holds %s, want %s", name, got, want)
				case want != "" && name == "workspace.env" && string(got) != want:
					t.Errorf("%s holds %q, want %q", name, got, want)
				}

				if want != "" {
					info, err := os.Stat(filepath.Join(run, name))
					if err != nil || info.Mode().Perm() != 0o644 {
						t.Errorf("%s is mode %v (%v), want 0644", name, info.Mode().Perm(), err)
					}
				}
			}

			left, err := os.ReadDir(run)
			if err != nil {
				t.Fatal(err)
			}

			for _, e := range left {
				if strings.HasPrefix(e.Name(), ".") {
					t.Errorf("the block left %s behind", e.Name())
				}
			}

			if _, err := os.Stat(filepath.Join(dir, "reminted")); tc.unans != "" && err != nil {
				t.Error("a read that got no answer was asked again without a fresh token")
			}
		})
	}
}

func sameJSON(t *testing.T, got []byte, want string) bool {
	t.Helper()

	var g, w map[string]string
	if err := json.Unmarshal(got, &g); err != nil {
		return false
	}

	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatalf("the test's own JSON: %v", err)
	}

	if len(g) != len(w) {
		return false
	}

	for k, v := range w {
		if g[k] != v {
			return false
		}
	}

	return true
}
