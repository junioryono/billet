package thinpool

import "syscall"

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
