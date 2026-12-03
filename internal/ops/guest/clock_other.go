//go:build !linux

package guest

import (
	"errors"
	"time"
)

// setClock refuses: only a Linux guest's clock is set.
func setClock(time.Time) error {
	return errors.New("billet guest: the clock is set only inside a Linux guest")
}
