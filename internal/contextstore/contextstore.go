// Package contextstore keeps the sealed versions of an application's browser
// contexts (#1023): one object per version, in an S3 bucket billet reaches with its
// own signer or in a directory on the control plane's host.
//
// IT HOLDS CIPHERTEXT AND NOTHING ELSE. Every object is a stream internal/sealing
// sealed under its context's data key before it reached this package, so a copy of the
// store opens nothing without the ledger's data key and the key-encryption key that
// wraps it, and a context whose data key was destroyed (crypto-shredded) opens from no
// copy of the store at all. Deleting an object is housekeeping, not the guarantee.
//
// THREE ANSWERS, NEVER TWO. An object is present, proved absent (S3's NoSuchKey, a
// directory's ENOENT), or could not be told; only the second is ErrNoSuchObject, and a
// delete answers nil only on a proof that the object is gone.
//
// Only internal/app imports it (depguard's contextstoreconsumers), so nothing else
// holds the store's credential.
package contextstore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
)

// Store keeps sealed versions by key.
type Store interface {
	// Put writes size bytes of body, whose SHA-256 is sha256hex, at key. A key already
	// written is ErrObjectExists: a version's key is written once, and a retried put
	// that finds its object leaves the caller's read-back to judge it.
	Put(ctx context.Context, key string, body *os.File, size int64, sha256hex string) error
	// Get opens the object at key for reading, with its size; the caller closes it. An
	// absent object is ErrNoSuchObject.
	Get(ctx context.Context, key string) (io.ReadCloser, int64, error)
	// Delete removes the object at key, answering nil once it is proved gone, whether
	// this removed it or it was not there.
	Delete(ctx context.Context, key string) error
	// String names where the store is, never a credential.
	String() string
	// Identity names the store durably (its kind and where it is, never a credential): a
	// version records the store it was kept in, and is read or removed only through that
	// one, never through another a later configuration names.
	Identity() string
}

// The store's sentinels.
var (
	// ErrNoSuchObject is an object proved absent.
	ErrNoSuchObject = errors.New("contextstore: no such object")
	// ErrObjectExists is a key already written.
	ErrObjectExists = errors.New("contextstore: the object is already written")
	// ErrNotAVersion is an object the store answered whole whose size no sealed version has
	// (empty, or past MaxObject): a proof about that object, not a read that failed.
	ErrNotAVersion = errors.New("contextstore: the object is no version's size")
)

// MaxObject bounds an object either backend reads or writes: a sealed pack of the
// engine's largest, with room for its segments' tags.
const MaxObject = 257 << 20

// idShape is a context's and a version's id as the ledger writes them.
var idShape = regexp.MustCompile(`^[0-9a-f]{32}$`)

// Key is where a context's version is kept, below a deployment's own prefix so two
// deployments may share a bucket and an IAM policy is scoped to one.
func Key(deployment, contextID, versionID string) (string, error) {
	for _, id := range []string{deployment, contextID, versionID} {
		if !idShape.MatchString(id) {
			return "", fmt.Errorf("contextstore: %q is not an id a key is made of", id)
		}
	}

	return deployment + "/browser-contexts/" + contextID + "/" + versionID, nil
}

// checkKey refuses a key Key did not make: the one name either backend turns into a
// path or a URL.
func checkKey(key string) error {
	if !keyShape.MatchString(key) {
		return fmt.Errorf("contextstore: %q is not a key billet makes", key)
	}

	return nil
}

var keyShape = regexp.MustCompile(`^[0-9a-f]{32}/browser-contexts/[0-9a-f]{32}/[0-9a-f]{32}$`)
