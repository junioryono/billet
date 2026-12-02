package setup

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/junioryono/billet/internal/config"
)

const homesOutputs = `{
  "homes_file_system_id": {"sensitive": false, "type": "string", "value": "fs-0123456789abcdef0"},
  "homes_region": {"sensitive": false, "type": "string", "value": "us-west-2"},
  "homes_client_role_arn": {"sensitive": false, "type": "string", "value": "arn:aws:iam::123456789012:role/billet-homes-client"},
  "region": {"sensitive": false, "type": "string", "value": "us-west-2"}
}`

func writeHomesOutputs(t *testing.T, body string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "outputs.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	return path
}

// AN EFS HOMES BLOCK IS FILLED FROM THE MODULE'S OUTPUTS AND LOADS AS BILLET READS IT: the
// printed block, under a server with workspaces, is the file system, region and client
// role the apply wrote, and nothing an operator typed.
func TestInitHomesFillsTheEFSBlockFromTheModulesOutputs(t *testing.T) {
	out := capture(t, func() {
		if err := Init(t.Context(), processEnv(), []string{"homes", "--backend", config.HomesEFS,
			"--terraform-output", writeHomesOutputs(t, homesOutputs)}); err != nil {
			t.Fatalf("init homes: %v", err)
		}
	})

	// THE BLOCK IS homes: ALONE, which goes under server.workspaces, decoded as billet
	// decodes it, and naming nothing the outputs did not fill.
	var doc struct {
		Homes config.HomesConfig `yaml:"homes"`
	}

	dec := yaml.NewDecoder(strings.NewReader(out))
	dec.KnownFields(true)

	if err := dec.Decode(&doc); err != nil {
		t.Fatalf("the printed block does not decode as a homes block: %v\n%s", err, out)
	}

	want := config.EFSHomesConfig{Region: "us-west-2", FileSystemID: "fs-0123456789abcdef0",
		ClientRoleARN: "arn:aws:iam::123456789012:role/billet-homes-client"}
	if doc.Homes.Backend != config.HomesEFS || doc.Homes.EFS == nil || *doc.Homes.EFS != want {
		t.Errorf("the printed block is %+v, want backend efs with %+v", doc.Homes, want)
	}

	if strings.Contains(out, "server:") || strings.Contains(out, "uid_range") || strings.Contains(out, "endpoint") {
		t.Errorf("the printed block names a level or a field it should not:\n%s", out)
	}
}

// AN APPLY WITH THE HOMES OFF, A ROOT THAT COMPOSES NONE, A CEPHFS BLOCK GIVEN OUTPUTS,
// AND AN EFS BLOCK GIVEN NONE ARE EACH REFUSED, saying which.
func TestInitHomesRefusesWhatItCannotFill(t *testing.T) {
	off := strings.Replace(homesOutputs, `"value": "fs-0123456789abcdef0"`, `"value": ""`, 1)
	none := `{"region": {"value": "us-west-2"}}`
	bad := strings.Replace(homesOutputs, "fs-0123456789abcdef0", "fs-NOTHEX", 1)

	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"the homes off":                   {[]string{"--backend", "efs", "--terraform-output", writeHomesOutputs(t, off)}, "enable_homes off"},
		"a root with no homes":            {[]string{"--backend", "efs", "--terraform-output", writeHomesOutputs(t, none)}, "does not export the homes"},
		"a file system id billet refuses": {[]string{"--backend", "efs", "--terraform-output", writeHomesOutputs(t, bad)}, "file_system_id"},
		"efs with no outputs":             {[]string{"--backend", "efs"}, "needs --terraform-output"},
		"cephfs given outputs":            {[]string{"--backend", "cephfs", "--terraform-output", writeHomesOutputs(t, homesOutputs)}, "cephfs homes"},
		"no backend":                      {nil, "say where owners' homes live"},
	} {
		err := Init(t.Context(), processEnv(), append([]string{"homes"}, tc.args...))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: init homes = %v, want a refusal naming %q", name, err, tc.want)
		}
	}
}

// A CEPHFS BLOCK NAMES ITS BACKEND ALONE: each node's node.ceph.homes is where it lives.
func TestInitHomesPrintsACephFSBlock(t *testing.T) {
	out := capture(t, func() {
		if err := Init(t.Context(), processEnv(), []string{"homes", "--backend", config.HomesCephFS}); err != nil {
			t.Fatalf("init homes: %v", err)
		}
	})

	if !strings.Contains(out, "backend: cephfs") || strings.Contains(out, "efs:") {
		t.Errorf("the cephfs block is:\n%s", out)
	}
}
