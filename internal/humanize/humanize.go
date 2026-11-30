// Package humanize words numbers the way a person reads them. It is a leaf: the
// command line and the job record, which the control plane's API serves too,
// both word a size through it, so it imports nothing of billet's.
package humanize

import "fmt"

// Bytes renders a size the way an operator reads one: whole bytes under a KiB,
// and one decimal place of the largest binary unit at or under it above that.
func Bytes(n int64) string {
	const unit = 1024

	if n < unit {
		return fmt.Sprintf("%d B", n)
	}

	div, exp := int64(unit), 0

	for size := n / unit; size >= unit; size /= unit {
		div *= unit
		exp++
	}

	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
