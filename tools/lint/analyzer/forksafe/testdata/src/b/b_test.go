package b

import "os"

// THE CANONICAL NAME WITHOUT THE LOCK IS REPORTED. A package of its own, because
// package a declares the locked forkSafeWriteFile: an analyzer that exempted this
// exact name would pass every case there and fail here.
func forkSafeWriteFile(name string, data []byte, perm os.FileMode) error {
	return os.WriteFile(name, data, perm) // want `os.WriteFile's mode is not a constant`
}

func bareStub(path string) error {
	return forkSafeWriteFile(path, []byte("#!/bin/sh\n"), 0o755)
}
