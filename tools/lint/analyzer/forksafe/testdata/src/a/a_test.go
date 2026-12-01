package a

import (
	"io/fs"
	"os"
	"sync"
	"syscall"
)

// EVERY EXPECTATION BELOW IS A WRITE THE ANALYZER MUST FIND, and the cases after
// them are shapes it must stay quiet about. Both halves are here because an
// analyzer that stopped detecting would report zero, which reads exactly like a
// clean tree.

func bare(path string) error {
	return os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755) // want `os.WriteFile writes an executable \(mode 0o755\) without holding syscall.ForkLock.*through this package.s forkSafeWriteFile \(forksafe_test.go`
}

func ownerOnly(path string) error {
	return os.WriteFile(path, nil, 0o700) // want `writes an executable \(mode 0o700\)`
}

// ANY EXECUTE BIT, not only the usual modes.
func ownerExecutesOthersRead(path string) error {
	return os.WriteFile(path, nil, 0o744) // want `writes an executable \(mode 0o744\)`
}

// THE GROUP'S OR OTHERS' EXECUTE BIT ALONE IS ENOUGH: every mode above has the
// owner's, so these are what an analyzer testing only 0o100 would miss.
func groupOrOthersExecute(path string) error {
	if err := os.WriteFile(path, nil, 0o610); err != nil { // want `writes an executable \(mode 0o610\)`
		return err
	}

	return os.WriteFile(path, nil, 0o601) // want `writes an executable \(mode 0o601\)`
}

// A NAMED OR TYPED CONSTANT IS THE SAME QUESTION, read from its value.
func named(path string) error {
	if err := os.WriteFile(path, nil, os.ModePerm); err != nil { // want `writes an executable \(mode 0o777\)`
		return err
	}

	return os.WriteFile(path, nil, fs.FileMode(0o755)) // want `writes an executable \(mode 0o755\)`
}

// os.OpenFile CREATES WITH A MODE TOO, and its descriptor stays open longer.
func opened(path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o700) // want `os.OpenFile writes an executable \(mode 0o700\)`
	if err != nil {
		return err
	}

	return f.Close()
}

// A MODE THAT IS NOT A CONSTANT CANNOT BE SHOWN SAFE. A helper taking the mode as
// a parameter is how a bare executable write hides from a grep.
func writeFile(path string, mode os.FileMode) error {
	return os.WriteFile(path, nil, mode) // want `os.WriteFile's mode is not a constant`
}

// A CALL SPREADING ANOTHER FUNCTION'S RESULTS has no mode expression of its own
// to read, for either writer.
func fixture() (string, []byte, os.FileMode) { return "x", nil, 0o755 }

func openFixture() (string, int, os.FileMode) { return "x", os.O_CREATE | os.O_WRONLY, 0o755 }

func spread() error {
	if err := os.WriteFile(fixture()); err != nil { // want `os.WriteFile's mode is not a constant`
		return err
	}

	f, err := os.OpenFile(openFixture()) // want `os.OpenFile's mode is not a constant`
	if err != nil {
		return err
	}

	return f.Close()
}

// os.Root's WriteFile AND OpenFile CREATE WITH A MODE TOO, at the same argument.
func throughARoot(dir string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}

	if err := root.WriteFile("run.sh", nil, 0o755); err != nil { // want `\(\*os.Root\).WriteFile writes an executable \(mode 0o755\).*Hold syscall.ForkLock across this call.*write outside the root`
		return err
	}

	f, err := root.OpenFile("other.sh", os.O_CREATE|os.O_WRONLY, 0o700) // want `\(\*os.Root\).OpenFile writes an executable \(mode 0o700\)`
	if err != nil {
		return err
	}

	return f.Close()
}

// A METHOD EXPRESSION PASSES THE RECEIVER FIRST, so every other argument moves
// along by one: read from the old indices, OpenFile's flags would be its mode and
// WriteFile's data would be one it cannot read.
func throughAMethodExpression(root *os.Root) error {
	if err := (*os.Root).WriteFile(root, "run.sh", nil, 0o755); err != nil { // want `\(\*os.Root\).WriteFile writes an executable \(mode 0o755\)`
		return err
	}

	if err := (*os.Root).WriteFile(root, "data", nil, 0o644); err != nil {
		return err
	}

	f, err := (*os.Root).OpenFile(root, "other.sh", os.O_CREATE|os.O_RDWR, 0o755) // want `\(\*os.Root\).OpenFile writes an executable \(mode 0o755\)`
	if err != nil {
		return err
	}

	return f.Close()
}

// A METHOD EXPRESSION AS THE CALL OF A go OR defer STATEMENT is judged on that
// statement's own path, under a lock it ignores, which shifts the mode and the
// flags along by the receiver too: unshifted, the go's mode would be the nil data
// and the diagnostic would not name 0o755, and the defer's flags would be the
// name, so its read-only open would be judged by a mode it cannot read.
func methodExpressionInAGoroutine(root *os.Root, mode os.FileMode) {
	syscall.ForkLock.Lock()
	defer syscall.ForkLock.Unlock()

	go (*os.Root).WriteFile(root, "run.sh", nil, 0o755) // want `\(\*os.Root\).WriteFile writes an executable \(mode 0o755\)`
	defer (*os.Root).OpenFile(root, "data", os.O_RDONLY, mode)
}

// A METHOD EXPRESSION'S FLAGS SHIFT TOO: read unshifted they would be the name,
// which is no constant, and this read-only open would be judged by its mode.
func readOnlyThroughAMethodExpression(root *os.Root, mode os.FileMode) error {
	f, err := (*os.Root).OpenFile(root, "data", os.O_RDONLY, mode)
	if err != nil {
		return err
	}

	return f.Close()
}

// NEGATIVE FLAGS ARE STILL A SET OF BITS, and -4 asks for no writing; with
// O_WRONLY set they do. O_CREATE asks for no writing either, and flags it cannot
// read are not taken as read-only.
func negativeFlags(path string, flags int) error {
	if f, err := os.OpenFile(path, -4, 0o755); err == nil {
		f.Close()
	}

	if f, err := os.OpenFile(path, os.O_RDONLY|os.O_CREATE, 0o755); err == nil {
		f.Close()
	}

	if f, err := os.OpenFile(path, -4|os.O_WRONLY, 0o755); err == nil { // want `os.OpenFile writes an executable \(mode 0o755\)`
		f.Close()
	}

	f, err := os.OpenFile(path, flags, 0o755) // want `os.OpenFile writes an executable \(mode 0o755\)`
	if err != nil {
		return err
	}

	return f.Close()
}

// AN OPEN FOR READING AND WRITING makes a write descriptor as surely as one for
// writing only.
func readWrite(path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o755) // want `os.OpenFile writes an executable \(mode 0o755\)`
	if err != nil {
		return err
	}

	return f.Close()
}

// TAKEN AS A VALUE AT PACKAGE LEVEL, injected for the tests to call, its mode is
// chosen by each of them.
var openForTest = os.OpenFile // want `os.OpenFile taken as a value`

// TAKEN AS A VALUE, its mode is chosen wherever it is called.
func asAValue() func(string, []byte, os.FileMode) error {
	return os.WriteFile // want `os.WriteFile taken as a value`
}

func handedOver(write func(string, []byte, os.FileMode) error) {}

func handing() {
	handedOver(os.WriteFile) // want `os.WriteFile taken as a value`
}

// A CLOSURE IS ITS OWN FUNCTION. One handed to t.Cleanup or a goroutine runs after
// the parent's lock is gone, so the parent's lock does not cover it.
func inAClosure(path string) func() error {
	syscall.ForkLock.Lock()
	defer syscall.ForkLock.Unlock()

	return func() error {
		return os.WriteFile(path, nil, 0o755) // want `writes an executable \(mode 0o755\)`
	}
}

// A LOCK RELEASED BEFORE THE WRITE COVERS NOTHING.
func afterUnlock(path string) error {
	syscall.ForkLock.Lock()
	syscall.ForkLock.Unlock()

	return os.WriteFile(path, nil, 0o755) // want `writes an executable \(mode 0o755\)`
}

// A WRITE BEFORE THE LOCK IS TAKEN IS NOT UNDER IT.
func beforeLock(path string) error {
	err := os.WriteFile(path, nil, 0o755) // want `writes an executable \(mode 0o755\)`

	syscall.ForkLock.Lock()
	defer syscall.ForkLock.Unlock()

	return err
}

// A WRITE THAT IS THE CALL OF A go STATEMENT runs whenever the goroutine starts,
// which may be after the Unlock.
func inAGoroutine(path string) {
	syscall.ForkLock.Lock()
	defer syscall.ForkLock.Unlock()

	go os.WriteFile(path, nil, 0o755) // want `writes an executable \(mode 0o755\)`
}

// A DEFERRED WRITE runs after a `defer syscall.ForkLock.Unlock()` declared later,
// because defers run last in, first out.
func deferredWrite(path string) {
	syscall.ForkLock.Lock()
	defer os.WriteFile(path, nil, 0o755) // want `writes an executable \(mode 0o755\)`
	defer syscall.ForkLock.Unlock()
}

// AN UNLOCK INSIDE A BLOCK may have run, so nothing after it is credited.
func conditionalUnlock(path string, early bool) error {
	syscall.ForkLock.Lock()

	if early {
		syscall.ForkLock.Unlock() // want `syscall.ForkLock used other than as a top-level`
	}

	return os.WriteFile(path, nil, 0o755) // want `writes an executable \(mode 0o755\)`
}

// A JUMP CAN SKIP THE LOCK, so a function with a goto is credited nothing.
func jumpsOverTheLock(path string, skip bool) error {
	if skip {
		goto write
	}

	syscall.ForkLock.Lock()         // want `syscall.ForkLock used other than as a top-level`
	defer syscall.ForkLock.Unlock() // want `syscall.ForkLock used other than as a top-level`

write:
	return os.WriteFile(path, nil, 0o755) // want `writes an executable \(mode 0o755\)`
}

// THE LOCK THROUGH AN ALIAS is not the plain shape, and is credited nothing.
func throughAnAlias(path string) error {
	l := &syscall.ForkLock // want `syscall.ForkLock used other than as a top-level`
	l.Lock()
	defer l.Unlock()

	return os.WriteFile(path, nil, 0o755) // want `writes an executable \(mode 0o755\)`
}

// AN UNLOCK THROUGH AN ALIAS after a plain Lock is a mention of the lock that is
// not the plain shape, so the plain Lock above it is credited nothing.
func lockedThenReleasedThroughAnAlias(path string) error {
	syscall.ForkLock.Lock()

	l := &syscall.ForkLock // want `syscall.ForkLock used other than as a top-level`
	l.Unlock()

	return os.WriteFile(path, nil, 0o755) // want `writes an executable \(mode 0o755\)`
}

// AN ALIAS AN ENCLOSING FUNCTION TOOK is the lock by another name, and a closure
// that unlocks through it mentions syscall.ForkLock only in its plain Lock, so its
// write is credited. The alias is reported where it is taken instead, which fails
// the gate whatever the closure does with it.
func capturedAlias(path string) func() error {
	mu := &syscall.ForkLock // want `syscall.ForkLock used other than as a top-level`

	return func() error {
		syscall.ForkLock.Lock()
		mu.Unlock()

		return os.WriteFile(path, nil, 0o755)
	}
}

// AN ALIAS OF THE POINTER TYPE, A SLICE OF POINTERS, A METHOD VALUE, A LOCKER OR
// A PACKAGE-LEVEL ALIAS is the lock by another name all the same, and each is
// reported where it is taken.
type lockPtr = *sync.RWMutex

func aliasedAndIndexed(path string) (func() error, func() error) {
	var mu lockPtr = &syscall.ForkLock // want `syscall.ForkLock used other than as a top-level`

	locks := []*sync.RWMutex{&syscall.ForkLock} // want `syscall.ForkLock used other than as a top-level`

	return func() error {
			syscall.ForkLock.Lock()
			mu.Unlock()

			return os.WriteFile(path, nil, 0o755)
		}, func() error {
			syscall.ForkLock.Lock()
			locks[0].Unlock()

			return os.WriteFile(path, nil, 0o755)
		}
}

// A PACKAGE-LEVEL ALIAS taken in another file, which writes nothing, releases the
// lock here; this function's own mentions are plain, and the alias is reported
// where it is taken, in alias_test.go.
func throughAPackageAlias(path string) error {
	syscall.ForkLock.Lock()
	packageUnlock()

	return os.WriteFile(path, nil, 0o755)
}

func methodValueAndLocker() (func(), sync.Locker) {
	unlock := syscall.ForkLock.Unlock // want `syscall.ForkLock used other than as a top-level`

	var l sync.Locker = &syscall.ForkLock // want `syscall.ForkLock used other than as a top-level`

	return unlock, l
}

// A LOCK THAT IS NOT syscall's, BUT IS NAMED ForkLock, guards nothing a fork takes.
var ForkLock sync.RWMutex

func lookalikeLock(path string) error {
	ForkLock.Lock()
	defer ForkLock.Unlock()

	return os.WriteFile(path, nil, 0o755) // want `writes an executable \(mode 0o755\)`
}

// A SUBTEST DECLARED AFTER THE WRITE AND ITS UNLOCK takes nothing from it, even
// when it locks for itself: the write before it was under the lock.
func parentThenSubtest(path string, run func(func())) error {
	syscall.ForkLock.Lock()
	err := os.WriteFile(path, nil, 0o755)
	syscall.ForkLock.Unlock()

	run(func() {
		_ = os.WriteFile(path, nil, 0o700) // want `writes an executable \(mode 0o700\)`

		syscall.ForkLock.Lock()
		defer syscall.ForkLock.Unlock()

		_ = os.WriteFile(path, nil, 0o755)
	})

	return err
}

// A GOTO IN A SUBTEST cannot jump into its parent, so the parent's write keeps
// the lock it held.
func parentThenSubtestWithAGoto(path string, run func(func())) error {
	syscall.ForkLock.Lock()
	err := os.WriteFile(path, nil, 0o755)
	syscall.ForkLock.Unlock()

	run(func() {
		tries := 0
	retry:
		tries++
		if tries < 2 {
			goto retry
		}
	})

	return err
}

// A CLOSURE THAT ONLY RELEASES, defined before the Lock and called after it, ends
// a hold no statement of the caller shows ending, so its Unlock is no plain one.
func releasedByAClosureDefinedFirst(path string) error {
	release := func() { syscall.ForkLock.Unlock() } // want `syscall.ForkLock used other than as a top-level`

	syscall.ForkLock.Lock()
	release()

	return os.WriteFile(path, nil, 0o755)
}

// A CLOSURE THAT JUMPS OVER ITS OWN LOCK to an Unlock releases its caller's, so a
// function with a goto has no plain lock statement at all.
func jumpsOverItsOwnLock(path string) error {
	finish := func(alreadyLocked bool) {
		if alreadyLocked {
			goto release
		}

		syscall.ForkLock.Lock() // want `syscall.ForkLock used other than as a top-level`

	release:
		syscall.ForkLock.Unlock() // want `syscall.ForkLock used other than as a top-level`
	}

	syscall.ForkLock.Lock()
	finish(true)

	return os.WriteFile(path, nil, 0o755)
}

// ONE LOCK RELEASED TWICE, by a deferred Unlock and a plain one, releases whoever
// holds the lock when the defer runs; and a second Lock before an Unlock
// deadlocks. Only the first release, and only the first Lock, is plain.
func releasedTwice(ready chan<- struct{}) {
	syscall.ForkLock.Lock()
	defer syscall.ForkLock.Unlock()
	syscall.ForkLock.Unlock() // want `syscall.ForkLock used other than as a top-level`

	ready <- struct{}{}
}

func lockedTwice() {
	syscall.ForkLock.Lock()
	syscall.ForkLock.Lock() // want `syscall.ForkLock used other than as a top-level`
	syscall.ForkLock.Unlock()
}

// LOCK, RELEASE, LOCK AGAIN AND RELEASE AGAIN is two plain holds.
func twoHolds(path string) error {
	syscall.ForkLock.Lock()
	err := os.WriteFile(path, nil, 0o755)
	syscall.ForkLock.Unlock()

	if err != nil {
		return err
	}

	syscall.ForkLock.Lock()
	defer syscall.ForkLock.Unlock()

	return os.WriteFile(path, nil, 0o700)
}

// A CLOSURE INVOKED ON THE SPOT INSIDE THE SAME STATEMENT AS THE WRITE ends the
// hold for that whole statement.
func unlockedInsideAnIf(path string, ok bool) error {
	syscall.ForkLock.Lock()

	if ok {
		func() { syscall.ForkLock.Unlock() }() // want `syscall.ForkLock used other than as a top-level`

		return os.WriteFile(path, nil, 0o755) // want `writes an executable \(mode 0o755\)`
	}

	return nil
}

// A CLOSURE INVOKED ON THE SPOT THAT UNLOCKS ends the hold before the write.
func unlockedByAnImmediateClosure(path string) error {
	syscall.ForkLock.Lock()
	func() { syscall.ForkLock.Unlock() }() // want `syscall.ForkLock used other than as a top-level`

	return os.WriteFile(path, nil, 0o755) // want `writes an executable \(mode 0o755\)`
}

// A FUNCTION VALUE TAKEN UNDER THE LOCK is called after it, when the deferred
// Unlock has run.
func valueTakenUnderTheLock(root *os.Root) func(string, []byte, os.FileMode) error {
	syscall.ForkLock.Lock()
	defer syscall.ForkLock.Unlock()

	return root.WriteFile // want `\(\*os.Root\).WriteFile taken as a value`
}

// AN UNLOCKED go OR defer WRITE is reported once, by its own path, and not again
// by the ordinary walk of the call inside it.
func unlockedGoAndDefer(path string) {
	go os.WriteFile(path, nil, 0o755)    // want `writes an executable \(mode 0o755\)`
	defer os.WriteFile(path, nil, 0o700) // want `writes an executable \(mode 0o700\)`
}

// A CLOSURE THAT TAKES THE LOCK ITSELF EARNS IT, whatever pointers it captures: an
// analyzer that refused every closure, or every pointer, would report this.
func closureThatLocks(root *os.Root) func() error {
	return func() error {
		syscall.ForkLock.Lock()
		defer syscall.ForkLock.Unlock()

		return root.WriteFile("run.sh", nil, 0o755)
	}
}

// A READ LOCK is not the shape billet's helpers take. forkExec takes the write
// side, so a read lock would exclude it too, but the convention is Lock and the
// analyzer credits nothing else.
func readLocked(path string) error {
	syscall.ForkLock.RLock()         // want `syscall.ForkLock used other than as a top-level`
	defer syscall.ForkLock.RUnlock() // want `syscall.ForkLock used other than as a top-level`

	return os.WriteFile(path, nil, 0o755) // want `writes an executable \(mode 0o755\)`
}

// A HELPER NAMED LIKE THE CANONICAL ONE THAT FORGOT THE LOCK IS STILL REPORTED:
// the rule is the lock, never the name.
func forkSafeWriteFileWithoutTheLock(name string, data []byte, perm os.FileMode) error {
	return os.WriteFile(name, data, perm) // want `os.WriteFile's mode is not a constant`
}

// AN UNUSED DIRECTIVE IS REPORTED, because one that covers no finding is a standing
// exemption for whatever lands on that line next.
func staleDirective(path string) error {
	//billet:ignore forksafe // want `suppresses nothing here`
	return os.WriteFile(path, nil, 0o644)
}

// ---- and the shapes it must stay quiet about ----

// A DATA FILE IS NOT AN EXECUTABLE.
func data(path string) error {
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		return err
	}

	return os.WriteFile(path, nil, 0o600)
}

// THE CANONICAL HELPER: the lock held across the write, released by a defer. Its
// mode is a parameter, and that is fine, because the lock is what makes any mode
// safe.
func forkSafeWriteFile(name string, data []byte, perm os.FileMode) error {
	syscall.ForkLock.Lock()
	defer syscall.ForkLock.Unlock()

	return os.WriteFile(name, data, perm)
}

// A HELPER OF ANOTHER NAME THAT LOCKS, WRITES AND UNLOCKS is as safe, which is why
// the rule is the lock and not the name.
func writeStub(path string) error {
	syscall.ForkLock.Lock()
	err := os.WriteFile(path, nil, 0o700)
	syscall.ForkLock.Unlock()

	return err
}

// A WRITE NESTED IN A STATEMENT OF A LOCKED FUNCTION is under the lock.
func nested(path string) error {
	syscall.ForkLock.Lock()
	defer syscall.ForkLock.Unlock()

	if err := os.WriteFile(path, nil, 0o755); err != nil {
		return err
	}

	return nil
}

// AN OPEN FOR READING ONLY makes no write descriptor, whatever its mode says.
func readOnly(path string, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_RDONLY, mode)
	if err != nil {
		return err
	}

	return f.Close()
}

// A REASONED SUPPRESSION IS ACCEPTED.
func suppressed(path string, mode os.FileMode) error {
	//billet:ignore forksafe // every caller passes 0o644, and the helper refuses an execute bit before it writes
	return os.WriteFile(path, nil, mode)
}

// A METHOD CALLED WriteFile IS NOT os.WriteFile.
type store struct{}

func (store) WriteFile(name string, data []byte, perm os.FileMode) error { return nil }

func throughAMethod(s store, path string) error {
	return s.WriteFile(path, nil, 0o755)
}
