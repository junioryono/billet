package config

import (
	"slices"
	"strings"
	"testing"
)

func TestAHomesPersistListLoads(t *testing.T) {
	t.Parallel()

	cfg, err := Load(writeConfig(t, withEFSHomes(t, goodEFSHomes+"  persist: [.aws/sso, .config/gcloud]\n")))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if got, want := cfg.Server.Workspaces.Homes.Persist, []string{".aws/sso", ".config/gcloud"}; !slices.Equal(got, want) {
		t.Fatalf("persist is %q, want %q", got, want)
	}
}

func TestAHomesPersistListBilletCannotLinkIsRefused(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ name, list, want string }{
		{"empty entry", `[""]`, "an entry is empty"},
		{"absolute", `[/etc/aws]`, "is absolute"},
		{"tilde", `["~/.aws/sso"]`, "names ~ itself"},
		{"dot dot", `[.aws/../.ssh]`, `a ".." component`},
		{"dot", `[./.aws]`, `a "." component`},
		{"trailing slash", `[.aws/sso/]`, "an empty component"},
		{"double slash", `[.aws//sso]`, "an empty component"},
		{"newline", `[".aws\nsso"]`, "other characters"},
		{"nul", `[".aws\0sso"]`, "other characters"},
		{"a C1 control", `[".aws\u0085sso"]`, "other characters"},
		{"not ASCII", `[".aws/sø"]`, "other characters"},
		{"a space", `[".aws/s so"]`, "other characters"},
		{"padded, never trimmed", `[" .aws/sso"]`, "other characters"},
		{"a quote", `[".aws/s\"o"]`, "other characters"},
		{"a component too long", `["` + strings.Repeat("a", 256) + `"]`, "a component of 256 bytes, over 255"},
		{"git's own", `[.config/git]`, "which billet sets itself"},
		{"beneath git's own", `[.config/git/hooks]`, "which billet sets itself"},
		{"reserved", `[.ssh]`, "which billet sets itself"},
		{"beneath reserved", `[.claude/settings]`, "which billet sets itself"},
		{"at reserved", `[.billet]`, "which billet sets itself"},
		{"above reserved", `[.config]`, "which billet sets itself"},
		{"beneath kept", `[.aws/credentials/x]`, "never long-lived keys"},
		{"git credentials", `[.git-credentials]`, "which billet sets itself"},
		{"aws keys", `[.aws/credentials]`, "never long-lived keys"},
		{"aws config", `[.aws/config]`, "never long-lived keys"},
		{"all of aws", `[.aws]`, "never long-lived keys"},
		{"twice", `[.aws/sso, .aws/sso]`, "named twice"},
		{"one inside another", `[.local, .local/share]`, "one inside the other"},
		{"another inside one", `[.local/share, .local]`, "one inside the other"},
		{"too long", `["` + strings.Repeat("a/", MaxHomePersistEntry/2) + `a"]`, "over 256"},
		{"too many", `[` + strings.TrimSuffix(strings.Repeat("a, ", MaxHomePersist+1), ", ") + `]`, "at most 16"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, err := Load(writeConfig(t, withEFSHomes(t, goodEFSHomes+"  persist: "+tc.list+"\n")))
			if err == nil || !strings.Contains(err.Error(), "server.workspaces.homes.persist") ||
				!strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Load = %v, want a refusal of server.workspaces.homes.persist naming %q", err, tc.want)
			}
		})
	}
}

// A NAME THAT ONLY BEGINS LIKE A RESERVED ONE, or like another entry, is its own path.
func TestAHomesPersistEntryThatOnlySharesAPrefixLoads(t *testing.T) {
	t.Parallel()

	if err := CheckHomePersist([]string{".sshrc", ".aws/sso", ".aws/ssologin", ".aws/configs", ".aws/cli", ".claude-tools",
		".billetx", ".config/gitx", ".config/gcloud", ".local/share/pnpm_v-1.2"}); err != nil {
		t.Fatalf("CheckHomePersist refused paths that only share a prefix: %v", err)
	}

	if err := CheckHomePersist(nil); err != nil {
		t.Fatalf("CheckHomePersist refused no list: %v", err)
	}

	if err := CheckHomePersist(make([]string, 0, MaxHomePersist)); err != nil {
		t.Fatalf("CheckHomePersist refused an empty list: %v", err)
	}
}
