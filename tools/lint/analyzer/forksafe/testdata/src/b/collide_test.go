package b

import "os"

// TWO PHYSICAL LINES A DIRECTIVE MAPS TO ONE LOGICAL LINE KEEP THEIR OWN
// SUPPRESSIONS. Both writes below read as the same line of collide.go, and the
// directive covers only the first: keyed by the logical line, it would cover both.
func collide(path string) error {
	/*line collide.go:50:1*/
	//billet:ignore forksafe // the first write only; the second must still be reported
	if err := os.WriteFile(path, nil, 0o700); err != nil {
		return err
	}

	/*line collide.go:50:1*/
	// The same logical line as the first write.
	return os.WriteFile(path, nil, 0o711) // want `writes an executable \(mode 0o711\)`
}
