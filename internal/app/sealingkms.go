package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"sync"

	"github.com/junioryono/billet/internal/awscreds"
	"github.com/junioryono/billet/internal/awskms"
	"github.com/junioryono/billet/internal/sealing"
)

// kmsKeyService is the key-management service a sealing ring is given for the keys
// the ledger records in AWS KMS: billet's own KMS client under the process's AWS
// credentials. A variable so a test can stand a fake in for KMS.
var kmsKeyService = func() sealing.KeyService { return newKMSService(awscreds.Default()) }

// kmsService is the AWS KMS key provider (#1024): sealing.KeyService over billet's own
// KMS client, one client a region, the region read from each key's ARN.
type kmsService struct {
	creds awscreds.Source

	mu      sync.Mutex
	clients map[string]*awskms.Client
}

func newKMSService(creds awscreds.Source) *kmsService {
	return &kmsService{creds: creds, clients: map[string]*awskms.Client{}}
}

func (s *kmsService) client(ref string) (*awskms.Client, error) {
	region, err := awskms.RegionOf(ref)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	c, ok := s.clients[region]
	if !ok {
		c = awskms.New(region, s.creds)
		s.clients[region] = c
	}

	return c, nil
}

// NewDataKey asks KMS for a new data key under ref, bound to binding.
func (s *kmsService) NewDataKey(ctx context.Context, ref string, binding map[string]string) (sealing.Key, string,
	error,
) {
	c, err := s.client(ref)
	if err != nil {
		return sealing.Key{}, "", err
	}

	plaintext, blob, err := c.GenerateDataKey(ctx, ref, binding)
	if err != nil {
		return sealing.Key{}, "", kmsError(err)
	}

	raw := plaintext.Reveal()
	defer clear(raw)

	k, err := sealing.KeyFromBytes(raw)
	if err != nil {
		return sealing.Key{}, "", err
	}

	return k, base64.StdEncoding.EncodeToString(blob), nil
}

// Wrap asks KMS to wrap dek under ref, bound to binding.
func (s *kmsService) Wrap(ctx context.Context, ref string, dek sealing.Key, binding map[string]string) (string,
	error,
) {
	c, err := s.client(ref)
	if err != nil {
		return "", err
	}

	raw := dek.Reveal()
	defer clear(raw)

	blob, err := c.Encrypt(ctx, ref, awskms.NewPlaintext(raw), binding)
	if err != nil {
		return "", kmsError(err)
	}

	return base64.StdEncoding.EncodeToString(blob), nil
}

// Unwrap asks KMS to open a data key wrapped under ref for binding.
func (s *kmsService) Unwrap(ctx context.Context, ref, wrapped string, binding map[string]string) (sealing.Key,
	error,
) {
	blob, err := base64.StdEncoding.Strict().DecodeString(wrapped)
	if err != nil || len(blob) == 0 {
		return sealing.Key{}, fmt.Errorf("%w: a data key KMS wraps is base64 of its ciphertext", sealing.ErrWrongKey)
	}

	c, err := s.client(ref)
	if err != nil {
		return sealing.Key{}, err
	}

	plaintext, err := c.Decrypt(ctx, ref, blob, binding)
	if err != nil {
		return sealing.Key{}, kmsError(err)
	}

	raw := plaintext.Reveal()
	defer clear(raw)

	return sealing.KeyFromBytes(raw)
}

// kmsError says a KMS refusal in sealing's words: a ciphertext KMS proves is not the
// key's for this place is a wrong key, a key KMS will not use is unusable, and
// anything else (a denial, a throttle, a timeout) says nothing of either.
func kmsError(err error) error {
	switch {
	case errors.Is(err, awskms.ErrWrongCiphertext):
		return fmt.Errorf("%w: %w", sealing.ErrWrongKey, err)
	case errors.Is(err, awskms.ErrKeyUnusable):
		return fmt.Errorf("%w: %w", sealing.ErrKeyUnusable, err)
	default:
		return err
	}
}

// probeKMSKey proves this host can use the key held in KMS under ref: a data key asked
// for under a probe binding is opened again and is the key KMS made. Two of the three
// operations a key in KMS is granted; nothing describes the key.
func probeKMSKey(ctx context.Context, service sealing.KeyService, ref, deployment, id string) error {
	binding := map[string]string{"billet": "probe/1", "deployment": deployment, "key": id}

	made, wrapped, err := service.NewDataKey(ctx, ref, binding)
	if err != nil {
		return fmt.Errorf("key %s in KMS: %w", id, err)
	}

	opened, err := service.Unwrap(ctx, ref, wrapped, binding)
	if err != nil {
		return fmt.Errorf("key %s in KMS: %w", id, err)
	}

	a, b := made.Reveal(), opened.Reveal()
	defer clear(a)
	defer clear(b)

	if !bytes.Equal(a, b) {
		return fmt.Errorf("%w: key %s in KMS opened another data key than the one it made", sealing.ErrWrongKey, id)
	}

	return nil
}
