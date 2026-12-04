package thinpool

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// syscallStat is how many bytes a file holds on its filesystem.
type syscallStat struct{ bytes int64 }

// statBlocks reads the bytes path holds, by its allocated 512-byte blocks.
func statBlocks(path string, st *syscallStat) error {
	var raw syscall.Stat_t
	if err := syscall.Stat(path, &raw); err != nil {
		return err
	}

	st.bytes = raw.Blocks * 512

	return nil
}

// discardSectors is how many 512-byte sectors of discard a block device has
// completed, the fourteenth field of /sys/block/<name>/stat.
func discardSectors(t *testing.T, dev string) int64 {
	t.Helper()

	data, err := os.ReadFile("/sys/block/" + filepath.Base(dev) + "/stat")
	if err != nil {
		t.Fatal(err)
	}

	fields := strings.Fields(string(data))
	if len(fields) < 14 {
		t.Fatalf("%s's stat has %d fields: %q", dev, len(fields), data)
	}

	n, err := strconv.ParseInt(fields[13], 10, 64)
	if err != nil {
		t.Fatal(err)
	}

	return n
}
