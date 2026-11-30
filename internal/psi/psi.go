// Package psi reads the kernel's pressure-stall information
// (/proc/pressure/{cpu,io,memory}): the one parser the Ceph store's purge pacing
// and the node's memory guard share. A leaf: the standard library only.
package psi

import (
	"bufio"
	"io"
	"os"
	"strconv"
	"strings"
)

// The kernel's pressure-stall files.
const (
	IOPath     = "/proc/pressure/io"
	MemoryPath = "/proc/pressure/memory"
)

// Full is the avg10 of a pressure file's `full` line, in percent: the share of
// the last ten seconds in which every task that wanted the resource was stalled
// on it. False when the file names no such line or a value that is not a
// non-negative number.
func Full(r io.Reader) (float64, bool) {
	lines := bufio.NewScanner(r)
	for lines.Scan() {
		fields := strings.Fields(lines.Text())
		if len(fields) == 0 || fields[0] != "full" {
			continue
		}
		for _, field := range fields[1:] {
			value, found := strings.CutPrefix(field, "avg10=")
			if !found {
				continue
			}
			parsed, err := strconv.ParseFloat(value, 64)
			if err != nil || parsed < 0 {
				return 0, false
			}

			return parsed, true
		}
	}

	return 0, false
}

// ReadFull is Full of the file at path, and false when it cannot be read: a
// kernel without pressure-stall information, or a host that is not Linux.
func ReadFull(path string) (float64, bool) {
	file, err := os.Open(path) //nolint:gosec // one of this package's fixed kernel paths, or a test's.
	if err != nil {
		return 0, false
	}
	defer func() { _ = file.Close() }()

	return Full(file)
}
