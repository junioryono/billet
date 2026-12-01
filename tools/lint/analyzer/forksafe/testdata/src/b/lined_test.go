//line lined.go:100
package b

import "os"

// A //line DIRECTIVE NAMING A .go FILE DOES NOT TAKE A TEST FILE OUT OF SCOPE: the
// file is judged by its own name.
func lined(path string) error {
	return os.WriteFile(path, nil, 0o755) // want `writes an executable \(mode 0o755\)`
}

// A SUPPRESSION UNDER A //line DIRECTIVE IS INDEXED BY ITS PHYSICAL POSITION. A
// directive with no column makes every column after it 0, and reading the
// directive's line from that column sliced past its own offset and panicked.
func suppressedUnderALineDirective(path string, mode os.FileMode) error {
	//billet:ignore forksafe // every caller passes 0o644; this case is about the directive's position
	return os.WriteFile(path, nil, mode)
}
