// Package a is the forksafe analyzer's fixture.
package a

import "os"

// A FILE THAT IS NOT A TEST IS NOT LOOKED AT. The race is between parallel tests
// in one test binary, so production code writing an executable is out of scope,
// and this bare write must stay quiet.
func install(path string, body []byte) error {
	return os.WriteFile(path, body, 0o755)
}
