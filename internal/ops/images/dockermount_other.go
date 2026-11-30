//go:build !linux

package images

import "errors"

// reclaimRecordedMount is Linux's alone, as the mount a pull takes is.
func reclaimRecordedMount(string) error {
	return errors.New("only Linux mounts billet's guest image, so only Linux takes such a mount down")
}

// mountOrigin is Linux's alone.
var mountOrigin = func() (string, string, error) {
	return "", "", errors.New("only Linux mounts billet's guest image")
}

// namespaceHeld is Linux's alone.
var namespaceHeld = func(string) (bool, error) {
	return false, errors.New("only Linux mounts billet's guest image")
}
