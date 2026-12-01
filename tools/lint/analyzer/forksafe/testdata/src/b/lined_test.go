//line lined.go:1
package b

import "os"

// A //line DIRECTIVE NAMING A .go FILE DOES NOT TAKE A TEST FILE OUT OF SCOPE: the
// file is judged by its own name.
func lined(path string) error {
	return os.WriteFile(path, nil, 0o755) // want `writes an executable \(mode 0o755\)`
}
