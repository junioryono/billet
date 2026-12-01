package firecracker

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/junioryono/billet/internal/provider"
)

// plantJail makes a jail under base as a jailer and this package would: in an exec
// directory, under a lease's name, with owner's marker unless owner is empty.
func plantJail(t *testing.T, base, execDir, lease, owner string) {
	t.Helper()

	dir := filepath.Join(base, execDir, provider.InstanceName(lease))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	if owner != "" {
		if err := os.WriteFile(filepath.Join(dir, "billet-owner"), []byte(owner+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// A BASE'S JAILS ARE COUNTED IN EVERY DIRECTORY A JAILER BUILT, AND ONLY THIS
// DEPLOYMENT'S (#1085): another deployment's, a name that is no lease's and a directory
// no jailer made are not, a base that does not exist holds none, and a jail whose owner
// cannot be read is an error, never another's.
func TestJailsUnderCountsThisDeploymentsJailsWhereverAJailerPutThem(t *testing.T) {
	t.Parallel()

	const other = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	base := t.TempDir()
	plantJail(t, base, "firecracker-v1.15", "11111111111111111111111111111111", testDeployment)
	plantJail(t, base, "firecracker-v1.16", "22222222222222222222222222222222", testDeployment)
	plantJail(t, base, "firecracker-v1.16", "33333333333333333333333333333333", other)

	if err := os.MkdirAll(filepath.Join(base, "firecracker-v1.16", "not-a-lease"), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(filepath.Join(base, "elsewhere", provider.InstanceName("44444444444444444444444444444444")),
		0o755); err != nil {
		t.Fatal(err)
	}

	if n, err := JailsUnder(base, testDeployment); err != nil || n != 2 {
		t.Errorf("JailsUnder = %d, %v; want this deployment's two", n, err)
	}

	if n, err := JailsUnder(filepath.Join(base, "absent"), testDeployment); err != nil || n != 0 {
		t.Errorf("JailsUnder of a base that does not exist = %d, %v; want none", n, err)
	}

	linked := t.TempDir()
	plantJail(t, linked, "firecracker-v1.17", "66666666666666666666666666666666", testDeployment)

	if err := os.Symlink(filepath.Join(linked, "firecracker-v1.17"), filepath.Join(base, "firecracker-v1.17")); err != nil {
		t.Fatal(err)
	}

	if n, err := JailsUnder(base, testDeployment); err == nil {
		t.Errorf("JailsUnder with an exec directory that is a link = %d, want an error", n)
	}

	if err := os.Remove(filepath.Join(base, "firecracker-v1.17")); err != nil {
		t.Fatal(err)
	}

	plantJail(t, base, "firecracker-v1.16", "55555555555555555555555555555555", "")

	if n, err := JailsUnder(base, testDeployment); err == nil {
		t.Errorf("JailsUnder with a jail whose owner cannot be read = %d, want an error", n)
	}
}
