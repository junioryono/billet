package initconfig

import (
	"bytes"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/junioryono/billet/internal/config"
)

// A HOMES BLOCK IS PRINTED ONLY WHEN BILLET WOULD LOAD IT: each backend with its own block
// and never the other's, a cephfs block billet's checks pass, and the printed text reads
// back, strictly, as the block it was made from (#1157).
func TestAHomesBlockIsPrintedOnlyAsBilletLoadsIt(t *testing.T) {
	t.Parallel()

	cephfs := func() *config.CephFSHomesConfig {
		return &config.CephFSHomesConfig{FS: "homes", Group: "billet", User: config.DefaultHomesUser("homes", "billet"),
			Size: config.DefaultCephHomeSize}
	}
	efs := &config.EFSHomesConfig{Region: "us-west-2", FileSystemID: "fs-0123456789abcdef0",
		ClientRoleARN: "arn:aws:iam::123456789012:role/billet-homes-client"}

	for _, tc := range []struct {
		name    string
		backend string
		e       *config.EFSHomesConfig
		c       *config.CephFSHomesConfig
		want    string
	}{
		{"efs with a cephfs block", config.HomesEFS, efs, cephfs(), "names no CephFS volume"},
		{"cephfs with no block", config.HomesCephFS, nil, nil, "needs its volume and group"},
		{"cephfs with an efs block", config.HomesCephFS, efs, cephfs(), "names no EFS file system"},
		{"cephfs billet refuses", config.HomesCephFS, nil, &config.CephFSHomesConfig{FS: "homes", Group: "a-b",
			User: "u", Size: config.DefaultCephHomeSize}, "neither '-' nor '_'"},
	} {
		if _, err := HomesBlock(tc.backend, tc.e, tc.c); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: HomesBlock = %v, want a refusal saying %q", tc.name, err, tc.want)
		}
	}

	out, err := HomesBlock(config.HomesCephFS, nil, cephfs())
	if err != nil {
		t.Fatalf("HomesBlock: %v", err)
	}

	var doc struct {
		Homes config.HomesConfig `yaml:"homes"`
	}

	dec := yaml.NewDecoder(bytes.NewReader([]byte(out)))
	dec.KnownFields(true)

	if err := dec.Decode(&doc); err != nil {
		t.Fatalf("the printed block does not read back: %v\n%s", err, out)
	}

	if doc.Homes.Backend != config.HomesCephFS || doc.Homes.CephFS == nil || *doc.Homes.CephFS != *cephfs() ||
		doc.Homes.EFS != nil {
		t.Fatalf("the printed block reads back as %+v, want the block it was made from:\n%s", doc.Homes, out)
	}

	if errs := config.CheckCephFSHomes(*doc.Homes.CephFS, ""); len(errs) > 0 {
		t.Fatalf("the printed block is one billet refuses: %v", errs)
	}
}
