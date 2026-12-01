package websocket

import "time"

// ShortenCloseWait sets closeWait for a test, and answers what restores it.
func ShortenCloseWait(d time.Duration) func() {
	was := closeWait.Swap(int64(d))

	return func() { closeWait.Store(was) }
}
