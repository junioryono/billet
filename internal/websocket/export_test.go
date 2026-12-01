package websocket

import "time"

// ShortenCloseWait sets closeWait for a test, and answers what restores it. Tests that
// call it do not run in parallel with others of this package that close.
func ShortenCloseWait(d time.Duration) func() {
	was := closeWait
	closeWait = d

	return func() { closeWait = was }
}
