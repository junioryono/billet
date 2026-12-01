package forksafe_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/junioryono/billet/tools/lint/analyzer/forksafe"
)

// AN ANALYZER THAT STOPS DETECTING ANYTHING STILL REPORTS ZERO, which reads
// exactly like a clean tree -- so the fixture carries both halves. Every `// want`
// in testdata is a write the analyzer must find: an execute bit for the owner, the
// group or others alone, in a literal, a named or a typed mode; os.OpenFile and
// os.Root's methods; a mode it cannot read, or that a spread call hides; the
// function taken as a value; a closure inside a locked function; a write in a go
// or defer statement under the lock; a write after the lock was released, before
// it was taken, after a conditional Unlock, past a goto, or under an alias or a
// read lock; a stale directive; package b's unlocked helper with exactly the
// canonical name; and a test file a //line directive renames. The cases after
// them must stay quiet: a data file, the canonical forkSafeWriteFile, a helper of
// another name that locks, a write nested under the lock, a read-only open, a
// reasoned suppression and a method of the same name. a.go is not a test file and
// writes an executable bare, and must stay quiet too.
//
// Each rule was broken once and this went red (#995): the //line file name, the
// plain-shape and goto checks, go and defer, the read-only open both ways, the
// spread call, the execute bits narrowed to the owner's, os.Root's methods, the
// closure's own lock, the function value and a plain Unlock.
func TestForkSafeFindsBareExecutableWritesAndStaysQuietOtherwise(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), forksafe.Analyzer, "a", "b")
}
