package scripts_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A WORKSPACE'S GUEST SAYS WHICH WORKSPACE IT IS (#518), from its own metadata, where its
// application's scripts read it: workspace.env and workspace.json name the workspace, its
// name, its repository, its checkout and its golden. A value outside the host's grammar, a
// checkout other than the one mounted, or anything already at either name writes neither,
// and the workspace's branch goes on whatever happens here. (That what an earlier workspace
// left is removed before the first read is TestTheWorkspaceAgentMountsItsCheckoutOnlyAfterTheSwap's.)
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

	// with is good with key set to value, or without key when value is "".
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

	whole := map[string]string{
		"workspace": id, "name": "feature-x", "repository": "Acme/Widgets", "checkout": "/work/acme/widgets",
		"golden": golden,
	}
	wholeEnv := "BILLET_WORKSPACE_ID=" + id + "\nBILLET_WORKSPACE_NAME=feature-x\nBILLET_REPOSITORY=Acme/Widgets\n" +
		"BILLET_CHECKOUT=/work/acme/widgets\nBILLET_GOLDEN_ID=" + golden + "\n"

	const mounted = "/work/acme/widgets"

	for _, tc := range []struct {
		name string
		meta map[string]string
		// expired is a session token the metadata service refuses until a fresh one is
		// minted: every read answers nothing until then.
		expired bool
		// mounted is where mount_checkout mounted the checkout, "" for nowhere.
		mounted string
		// left is what is already at the block's names (a removal that failed): "dir" for a
		// directory at workspace.env, "file" for a file at workspace.json, "dangling" for a
		// link at workspace.env to nothing, "dangling-json" for one at workspace.json, "tmp"
		// for a file at .workspace.env.tmp, "jsontmp" for one at .workspace.json.tmp, and
		// "tmplink" and "envtmplink" for a link at .workspace.json.tmp or .workspace.env.tmp,
		// which a redirection would follow.
		left string
		// unclean is an earlier removal of what another workspace left that failed.
		unclean bool
		// printfFails is a write of the environment that fails part-way, jqFails a jq that
		// cannot write, and jsonMoveFails a rename of the description into place that fails
		// once the environment's has: each way what was begun is removed.
		printfFails, jqFails, jsonMoveFails bool
		wantJSON                            map[string]string
		wantEnv                             string
	}{
		{name: "its own", meta: good, mounted: mounted, wantJSON: whole, wantEnv: wholeEnv},
		{name: "after a fresh token, minted once", meta: good, expired: true, mounted: mounted, wantJSON: whole,
			wantEnv: wholeEnv},
		{name: "no golden", meta: with("golden", ""), mounted: mounted,
			wantJSON: map[string]string{"workspace": id, "name": "feature-x", "repository": "Acme/Widgets",
				"checkout": mounted},
			wantEnv: "BILLET_WORKSPACE_ID=" + id + "\nBILLET_WORKSPACE_NAME=feature-x\n" +
				"BILLET_REPOSITORY=Acme/Widgets\nBILLET_CHECKOUT=/work/acme/widgets\n"},
		{name: "no name", meta: with("workspace-name", ""), mounted: mounted,
			wantJSON: map[string]string{"workspace": id, "repository": "Acme/Widgets", "checkout": mounted,
				"golden": golden},
			wantEnv: "BILLET_WORKSPACE_ID=" + id + "\nBILLET_REPOSITORY=Acme/Widgets\n" +
				"BILLET_CHECKOUT=/work/acme/widgets\nBILLET_GOLDEN_ID=" + golden + "\n"},
		{name: "no workspace", meta: with("workspace", ""), mounted: mounted},
		{name: "no repository", meta: with("repository", ""), mounted: mounted},
		{name: "no checkout", meta: with("checkout-dir", ""), mounted: mounted},
		{name: "not mounted", meta: good},
		{name: "another checkout than the one mounted", meta: good, mounted: "/work/acme/other"},
		{name: "a workspace id a shell would expand", meta: with("workspace", "$(id)"), mounted: mounted},
		{name: "an upper-case workspace id", meta: with("workspace", strings.ToUpper(id)), mounted: mounted},
		{name: "a workspace id and more", meta: with("workspace", id+"0"), mounted: mounted},
		{name: "a workspace id and a line", meta: with("workspace", id+"\nBILLET_X=1"), mounted: mounted},
		{name: "a line break in the name", meta: with("workspace-name", "a\nBILLET_X=1"), mounted: mounted},
		{name: "a name that is no label", meta: with("workspace-name", "-x"), mounted: mounted},
		{name: "an upper-case name", meta: with("workspace-name", "Feature-x"), mounted: mounted},
		// THE GRAMMAR ALONE DECIDES THESE: the checkout is the one the repository names.
		{name: "a repository with a space", meta: map[string]string{"workspace": id, "repository": "acme/a b",
			"checkout-dir": "/work/acme/a b"}, mounted: "/work/acme/a b"},
		{name: "a repository not the checkout's", meta: with("repository", "Acme/Other"), mounted: mounted},
		// THE DOT HALVES ALONE DECIDE THESE: the repository is the one the checkout is named for.
		{name: "a checkout that climbs", meta: map[string]string{"workspace": id, "repository": "../etc",
			"checkout-dir": "/work/../etc"}, mounted: "/work/../etc"},
		{name: "a checkout with a dot half", meta: map[string]string{"workspace": id, "repository": "./widgets",
			"checkout-dir": "/work/./widgets"}, mounted: "/work/./widgets"},
		{name: "a checkout of one segment", meta: map[string]string{"workspace": id, "repository": "acme",
			"checkout-dir": "/work/acme"}, mounted: "/work/acme"},
		{name: "a golden that is no id", meta: with("golden", "gold-1"), mounted: mounted},
		{name: "an upper-case golden", meta: with("golden", strings.ToUpper(golden)), mounted: mounted},
		{name: "a golden and a line", meta: with("golden", golden+"\nBILLET_X=1"), mounted: mounted},
		{name: "a directory where its environment goes", meta: good, mounted: mounted, left: "dir"},
		{name: "a file where its description goes", meta: good, mounted: mounted, left: "file"},
		{name: "a link to nothing where its environment goes", meta: good, mounted: mounted, left: "dangling"},
		{name: "a link to nothing where its description goes", meta: good, mounted: mounted, left: "dangling-json"},
		{name: "a temporary file left", meta: good, mounted: mounted, left: "tmp"},
		{name: "a temporary description left", meta: good, mounted: mounted, left: "jsontmp"},
		{name: "a link where its temporary environment goes", meta: good, mounted: mounted, left: "envtmplink"},
		{name: "a link where its temporary description goes", meta: good, mounted: mounted, left: "tmplink"},
		{name: "an environment that cannot be written", meta: good, mounted: mounted, printfFails: true},
		{name: "an earlier one not removed", meta: good, mounted: mounted, unclean: true},
		{name: "a description that cannot be written", meta: good, mounted: mounted, jqFails: true},
		{name: "a description that cannot be put in place", meta: good, mounted: mounted, jsonMoveFails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			run := filepath.Join(dir, "run", "billet")

			for _, d := range []string{run, filepath.Join(dir, "meta")} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}

			for k, v := range tc.meta {
				if err := os.WriteFile(filepath.Join(dir, "meta", k), []byte(v), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			switch tc.left {
			case "dir":
				if err := os.Mkdir(filepath.Join(run, "workspace.env"), 0o755); err != nil {
					t.Fatal(err)
				}
			case "file":
				if err := os.WriteFile(filepath.Join(run, "workspace.json"), []byte("theirs"), 0o644); err != nil {
					t.Fatal(err)
				}
			case "dangling":
				if err := os.Symlink(filepath.Join(dir, "nowhere"), filepath.Join(run, "workspace.env")); err != nil {
					t.Fatal(err)
				}
			case "dangling-json":
				if err := os.Symlink(filepath.Join(dir, "nowhere"), filepath.Join(run, "workspace.json")); err != nil {
					t.Fatal(err)
				}
			case "tmp":
				if err := os.WriteFile(filepath.Join(run, ".workspace.env.tmp"), []byte("theirs"), 0o644); err != nil {
					t.Fatal(err)
				}
			case "jsontmp":
				if err := os.WriteFile(filepath.Join(run, ".workspace.json.tmp"), []byte("theirs"), 0o644); err != nil {
					t.Fatal(err)
				}
			case "tmplink", "envtmplink":
				name := map[string]string{"tmplink": ".workspace.json.tmp", "envtmplink": ".workspace.env.tmp"}[tc.left]
				if err := os.Symlink(filepath.Join(dir, "elsewhere"), filepath.Join(run, name)); err != nil {
					t.Fatal(err)
				}
			}

			// THE TOKEN IS THE SHELL'S: a fresh one minted where its reads do not see it (a
			// subshell) leaves every later read refused, and is minted again for each, and the
			// read after the block finds it stale. Every rename is recorded in order.
			script := `set -euo pipefail
umask 077
log() { echo "billet-agent: $*" >&2; }
token=stale
remint() {
	echo remint >>"$CALLS"
	token=fresh
}
sleep() { :; }
fetch() {
	if [ "$EXPIRED" = 1 ] && [ "$token" != fresh ]; then
		return 1
	fi
	[ -e "$META/$1" ] || return 3
	cat "$META/$1"
}
if [ "$JQ_FAILS" = 1 ]; then
	jq() { echo jq >>"$CALLS"; return 1; }
fi
printf() {
	if [ "$PRINTF_FAILS" = 1 ] && [[ "${2-}" == BILLET_WORKSPACE_ID=* ]]; then
		echo "printf failed" >>"$CALLS"
		builtin printf '%s' "BILLET_WORK"
		return 1
	fi
	builtin printf "$@"
}
mv() {
	local dest=${!#}
	echo "mv $dest" >>"$CALLS"
	if [ "$JSON_MOVE_FAILS" = 1 ] && [[ "$dest" == */workspace.json ]]; then
		return 1
	fi
	command mv "$@"
}
checkout_root=
workspace_checkout=$MOUNTED
descriptor_unclean=$UNCLEAN
` + block + `
if [ "$EXPIRED" = 1 ] && [ "$token" != fresh ]; then
	echo "the shell's token was lost"
fi
echo after
`

			flag := map[bool]string{false: "0", true: "1"}

			expired := "0"
			if tc.expired {
				expired = "1"
			}

			calls := filepath.Join(dir, "calls")

			cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
			cmd.Env = append(os.Environ(), "META="+filepath.Join(dir, "meta"), "EXPIRED="+expired,
				"MOUNTED="+tc.mounted, "CALLS="+calls, "BILLET_DESCRIPTOR_DIR="+run, "UNCLEAN="+flag[tc.unclean],
				"JQ_FAILS="+flag[tc.jqFails], "JSON_MOVE_FAILS="+flag[tc.jsonMoveFails],
				"PRINTF_FAILS="+flag[tc.printfFails])

			out, err := cmd.CombinedOutput()
			if err != nil || !strings.HasSuffix(strings.TrimSpace(string(out)), "after") {
				t.Fatalf("the block ended the workspace's branch: %v\n%s", err, out)
			}

			if strings.Contains(string(out), "the shell's token was lost") {
				t.Errorf("the block's fresh token did not reach the shell that runs it\n%s", out)
			}

			raw, err := os.ReadFile(calls)
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}

			if want := map[bool]int{false: 0, true: 1}[tc.expired]; strings.Count(string(raw), "remint") != want {
				t.Errorf("a fresh token was minted %d times, want %d", strings.Count(string(raw), "remint"), want)
			}

			// A FAILURE PROVED HAPPENED, where the case says one does.
			for _, failure := range []struct {
				on   bool
				call string
			}{
				{tc.jqFails, "jq"}, {tc.printfFails, "printf failed"},
				{tc.jsonMoveFails, "mv " + filepath.Join(run, "workspace.json")},
			} {
				if failure.on && !strings.Contains(string(raw), failure.call) {
					t.Errorf("the case's failure (%s) was never reached: %q", failure.call, raw)
				}
			}

			// THE ENVIRONMENT BEFORE THE DESCRIPTION, whose presence says both are there.
			if tc.wantJSON != nil {
				env := strings.Index(string(raw), "mv "+filepath.Join(run, "workspace.env"))
				desc := strings.Index(string(raw), "mv "+filepath.Join(run, "workspace.json"))

				if env < 0 || desc < 0 || env > desc {
					t.Errorf("the renames were %q, want workspace.env's before workspace.json's", raw)
				}
			}

			checkWritten(t, run, tc.wantJSON, tc.wantEnv, tc.left)
		})
	}
}

// checkWritten holds what the block left in run to what it should have written: the
// description and the environment (none when wantJSON is nil), each mode 0644, and no
// temporary file; and, where something was already at its names, that left untouched.
func checkWritten(t *testing.T, run string, wantJSON map[string]string, wantEnv, left string) {
	t.Helper()

	jsonPath, envPath := filepath.Join(run, "workspace.json"), filepath.Join(run, "workspace.env")

	switch {
	case left == "file":
		if got, err := os.ReadFile(jsonPath); err != nil || string(got) != "theirs" {
			t.Errorf("what was at workspace.json became %q (%v)", got, err)
		}

		if _, err := os.Lstat(envPath); !os.IsNotExist(err) {
			t.Errorf("workspace.env was written beside what was already at workspace.json (%v)", err)
		}
	case left == "dir":
		if entries, err := os.ReadDir(envPath); err != nil || len(entries) != 0 {
			t.Errorf("something was written into the directory at workspace.env: %v (%v)", entries, err)
		}

		if _, err := os.Lstat(jsonPath); !os.IsNotExist(err) {
			t.Errorf("workspace.json was written beside a directory at workspace.env (%v)", err)
		}
	case left == "dangling" || left == "dangling-json":
		link, other := envPath, jsonPath
		if left == "dangling-json" {
			link, other = jsonPath, envPath
		}

		if info, err := os.Lstat(link); err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Errorf("the link at %s was replaced (%v)", filepath.Base(link), err)
		}

		if _, err := os.Lstat(filepath.Join(filepath.Dir(filepath.Dir(run)), "nowhere")); !os.IsNotExist(err) {
			t.Errorf("something was written where the link at %s points (%v)", filepath.Base(link), err)
		}

		if _, err := os.Lstat(other); !os.IsNotExist(err) {
			t.Errorf("%s was written beside a link at %s (%v)", filepath.Base(other), filepath.Base(link), err)
		}
	case left == "tmplink" || left == "envtmplink":
		name := map[string]string{"tmplink": ".workspace.json.tmp", "envtmplink": ".workspace.env.tmp"}[left]
		elsewhere := filepath.Join(filepath.Dir(filepath.Dir(run)), "elsewhere")

		if _, err := os.Lstat(elsewhere); !os.IsNotExist(err) {
			t.Errorf("something was written where the link at %s points (%v)", name, err)
		}

		if target, err := os.Readlink(filepath.Join(run, name)); err != nil || target != elsewhere {
			t.Errorf("the link at %s now points at %q (%v), want it left as it was", name, target, err)
		}

		for _, p := range []string{jsonPath, envPath} {
			if _, err := os.Lstat(p); !os.IsNotExist(err) {
				t.Errorf("%s was written beside a link at %s (%v)", filepath.Base(p), name, err)
			}
		}
	case left == "tmp" || left == "jsontmp":
		name := map[string]string{"tmp": ".workspace.env.tmp", "jsontmp": ".workspace.json.tmp"}[left]

		if got, err := os.ReadFile(filepath.Join(run, name)); err != nil || string(got) != "theirs" {
			t.Errorf("what was at %s became %q (%v), want it left as it was", name, got, err)
		}

		for _, p := range []string{jsonPath, envPath} {
			if _, err := os.Lstat(p); !os.IsNotExist(err) {
				t.Errorf("%s was written beside what was at %s (%v)", filepath.Base(p), name, err)
			}
		}
	case wantJSON == nil:
		for _, p := range []string{jsonPath, envPath} {
			if _, err := os.Lstat(p); !os.IsNotExist(err) {
				t.Errorf("%s is there (%v), want none", filepath.Base(p), err)
			}
		}
	default:
		rawJSON, err := os.ReadFile(jsonPath)
		if err != nil {
			t.Fatalf("workspace.json was not written: %v", err)
		}

		var got map[string]string
		if err := json.Unmarshal(rawJSON, &got); err != nil || len(got) != len(wantJSON) {
			t.Errorf("workspace.json holds %s, want %v", rawJSON, wantJSON)
		}

		for k, v := range wantJSON {
			if got[k] != v {
				t.Errorf("workspace.json says %s %q, want %q", k, got[k], v)
			}
		}

		if rawEnv, err := os.ReadFile(envPath); err != nil || string(rawEnv) != wantEnv {
			t.Errorf("workspace.env holds %q (%v), want %q", rawEnv, err, wantEnv)
		}

		for _, p := range []string{jsonPath, envPath} {
			info, err := os.Stat(p)
			if err != nil {
				t.Errorf("%s: %v", filepath.Base(p), err)

				continue
			}

			if info.Mode().Perm() != 0o644 {
				t.Errorf("%s is mode %v, want 0644", filepath.Base(p), info.Mode().Perm())
			}
		}
	}

	entries, err := os.ReadDir(run)
	if err != nil {
		t.Fatal(err)
	}

	for _, e := range entries {
		// WHAT WAS LEFT BEFORE THE BLOCK RAN is the earlier removal's to report, not this
		// block's to remove.
		if (left == "tmp" && e.Name() == ".workspace.env.tmp") || (left == "jsontmp" && e.Name() == ".workspace.json.tmp") ||
			(left == "tmplink" && e.Name() == ".workspace.json.tmp") ||
			(left == "envtmplink" && e.Name() == ".workspace.env.tmp") {
			continue
		}

		if strings.HasPrefix(e.Name(), ".") {
			t.Errorf("the block left %s behind", e.Name())
		}
	}
}
