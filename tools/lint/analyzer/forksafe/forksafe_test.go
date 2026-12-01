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
// Each rule was broken once and this went red (#995): the //line file name; the
// goto check and its stop at a closure; a mention that ends the hold, before the
// write is judged, and a deferred Unlock that does not; a plain Unlock; an Unlock
// taken as plain without its function's Lock, or as a second release, a second
// Lock taken as plain, and a goto's lock statements taken as plain; the report of
// every unplain mention and a deferred Unlock counted as one; a lock matched by
// its name alone; the
// generated-file and test-file filters; go and defer, and a write they judge
// twice; the read-only open both ways, its access mask narrowed to write-only,
// its flags read unsigned or judged by sign, and unknown flags taken as
// read-only; the function value, at package level too; the spread call; the
// non-constant report; the execute bits narrowed to the owner's; os.Root's
// methods and a method expression's shifted mode and flags on both paths; the
// closure's own lock; and suppress's physical positions for indexing, for lookup
// and for both (package b maps lined_test.go's lines to 100 and up, and
// collide_test.go's two writes to one logical line).
func TestForkSafeFindsBareExecutableWritesAndStaysQuietOtherwise(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), forksafe.Analyzer, "a", "b")
}
