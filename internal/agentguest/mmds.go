// Package agentguest is the guest's half of a workspace agent's authentication
// (#513): mounting the owner's credential home its receiver was handed, with the
// agents' directories in it, and reading the repository token from the metadata
// service for git's helper. Only `billet guest` imports it; the words both halves
// share are internal/agentauth.
//
// IT RUNS IN THE GUEST, AS ROOT, AND TRUSTS WHAT IT IS HANDED ONLY FOR WHAT THE NODE
// PUT THERE: every document is parsed strictly and validated before anything acts on
// it, and nothing here writes a secret anywhere but the one place it is for (the
// kernel's mount call, or the helper's stdout).
package agentguest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// DefaultMMDS is where a Firecracker guest's metadata service answers.
const DefaultMMDS = "http://169.254.169.254"

// ErrNotSent is a key the metadata service says it does not hold: the node gave
// this guest no such thing, which is an answer, kept apart from could-not-ask.
var ErrNotSent = errors.New("agentguest: the node gave this guest no such key")

const (
	// tokenTTL is how long a metadata session lasts, in seconds; one read needs one.
	tokenTTL = "60"
	// maxValue bounds what is read back, over the largest document billet writes.
	maxValue = 32 << 10
	// defaultBudget is how long a read that gets no answer is asked again: an HTTP
	// answer is final, and a service that did not answer says nothing about the key,
	// as the guest's shell agent treats it.
	defaultBudget = 30 * time.Second
	retryEvery    = 500 * time.Millisecond
)

// MMDS reads the node's keys from the guest's metadata service, version 2.
type MMDS struct {
	// Base is the service's address; empty is DefaultMMDS.
	Base string
	// Client is the HTTP client; nil is one with a short timeout and no proxy, so
	// a guest's proxy settings never see a session token.
	Client *http.Client
	// Budget bounds the retries of a read that got no answer; zero is the default.
	Budget time.Duration
}

func (m MMDS) client() *http.Client {
	if m.Client != nil {
		return m.Client
	}

	return &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{Proxy: nil}}
}

// Read returns the value the node put under latest/meta-data/billet/key.
func (m MMDS) Read(ctx context.Context, key string) (string, error) {
	budget := m.Budget
	if budget == 0 {
		budget = defaultBudget
	}

	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	for {
		value, answered, err := m.readOnce(ctx, key)
		if answered {
			return value, err
		}

		wait := time.NewTimer(retryEvery)

		select {
		case <-ctx.Done():
			wait.Stop()

			return "", fmt.Errorf("agentguest: the metadata service never answered: %w", err)
		case <-wait.C:
		}
	}
}

// readOnce asks once, saying whether the service answered at all.
func (m MMDS) readOnce(ctx context.Context, key string) (string, bool, error) {
	base := strings.TrimRight(m.Base, "/")
	if base == "" {
		base = DefaultMMDS
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPut, base+"/latest/api/token", http.NoBody)
	if err != nil {
		return "", true, err
	}

	req.Header.Set("X-Metadata-Token-Ttl-Seconds", tokenTTL)

	token, status, err := m.do(req)
	if err != nil {
		// AN ANSWER THAT WAS TOO LARGE IS AN ANSWER; one that never arrived, or
		// arrived cut short, is asked again.
		return "", status != 0, err
	}

	if status != http.StatusOK || token == "" {
		return "", true, fmt.Errorf("agentguest: the metadata service refused a session (http %d)", status)
	}

	req, err = http.NewRequestWithContext(ctx, http.MethodGet, base+"/latest/meta-data/billet/"+key, http.NoBody)
	if err != nil {
		return "", true, err
	}

	req.Header.Set("X-Metadata-Token", token)

	value, status, err := m.do(req)
	if err != nil {
		// AN ANSWER THAT WAS TOO LARGE IS AN ANSWER; one that never arrived, or
		// arrived cut short, is asked again.
		return "", status != 0, err
	}

	switch status {
	case http.StatusOK:
		return value, true, nil
	case http.StatusNotFound:
		return "", true, ErrNotSent
	default:
		return "", true, fmt.Errorf("agentguest: the metadata service answered http %d for %s", status, key)
	}
}

// do sends one request and reads a bounded body. A body over the bound is refused,
// never truncated into something that parses.
func (m MMDS) do(req *http.Request) (string, int, error) {
	resp, err := m.client().Do(req) //nolint:gosec // G704: the guest's own metadata service, named by the command's flag; nothing billet holds is sent there.
	if err != nil {
		return "", 0, err
	}

	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxValue+1))
	if err != nil {
		// A 200 WHOSE BODY DID NOT ARRIVE WHOLE is not an answer about the key.
		return "", 0, err
	}

	if len(body) > maxValue {
		return "", resp.StatusCode, fmt.Errorf("agentguest: the metadata service answered over %d bytes", maxValue)
	}

	return string(body), resp.StatusCode, nil
}
