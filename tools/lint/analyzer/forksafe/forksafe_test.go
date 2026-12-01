package forksafe_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/junioryono/billet/tools/lint/analyzer/forksafe"
)

// AN ANALYZER THAT STOPS DETECTING ANYTHING STILL REPORTS ZERO, which reads
// exactly like a clean tree -- so the fixture carries both halves. Every `// want`
// in testdata's a_test.go is a write the analyzer must find: an execute bit in a
// literal, a named or a typed mode, os.OpenFile, a mode it cannot read, the
// function taken as a value, a closure inside a locked function, a write after
// the lock was released or before it was taken, a helper with no lock, and a
// stale directive. The cases after them must stay quiet: a data file, the
// canonical forkSafeWriteFile, a helper of another name that locks, a write
// nested under the lock, a reasoned suppression and a method of the same name.
// a.go is not a test file and writes an executable bare, and must stay quiet too.
func TestForkSafeFindsBareExecutableWritesAndStaysQuietOtherwise(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), forksafe.Analyzer, "a")
}
