package thinpool

import "testing"

// A CHARACTER DEVICE HAS NO PLACE IN A POOL'S TABLE: its numbers overlap block
// devices', so reading one as a pool device could match the wrong pool.
func TestACharacterDeviceHasNoBlockNumber(t *testing.T) {
	t.Parallel()

	if n, err := deviceNumber("/dev/null"); err == nil {
		t.Fatalf("a character device read as block device %s", n)
	}

	if n, err := deviceNumber(t.TempDir()); err == nil {
		t.Fatalf("a directory read as block device %s", n)
	}
}
