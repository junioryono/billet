package a

import (
	"io/fs"
	"os"
	"syscall"
)

// EVERY EXPECTATION BELOW IS A WRITE THE ANALYZER MUST FIND, and the cases after
// them are shapes it must stay quiet about. Both halves are here because an
// analyzer that stopped detecting would report zero, which reads exactly like a
// clean tree.

func bare(path string) error {
	return os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755) // want `os.WriteFile writes an executable \(mode 0o755\) without holding syscall.ForkLock`
}

func ownerOnly(path string) error {
	return os.WriteFile(path, nil, 0o700) // want `writes an executable \(mode 0o700\)`
}

// ANY EXECUTE BIT, not only the usual modes.
func ownerExecutesOthersRead(path string) error {
	return os.WriteFile(path, nil, 0o744) // want `writes an executable \(mode 0o744\)`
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
