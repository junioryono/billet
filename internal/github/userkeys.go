package github

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// UserKeys reads the SSH public keys a GitHub account lists, from `github.com/<login>.keys`
// (#744): what a job's triggering user proves who they are with, so billet keeps no accounts
// of its own for SSH attach.
//
// MEASURED ON 2026-11-30 (docs/reference/records/ssh-attach.md): one key a line as `type
// base64`, with no comment; an account with no keys is an empty 200; an unknown login is a
// 404; a login is matched whatever its case. The page is GitHub's web host, not its REST
// API, so it needs no token and draws nothing from an installation's budget.
type UserKeys struct {
	base   string
	client *http.Client
}

// The bounds on one read.
const (
	userKeysTimeout = 10 * time.Second
	// maxUserKeysBody bounds the page: a hundred 4096-bit RSA keys are about 75 KiB.
	maxUserKeysBody = 128 << 10
	// MaxUserKeys is the most keys one account's page may list.
	MaxUserKeys = 100
)

// ErrNoSuchUser says GitHub knows no account by that login.
var ErrNoSuchUser = errors.New("github: no such account")

// NewUserKeys reads keys from base, empty meaning github.com, over a client of its own
// bounded as the policy client's is. It follows no redirect: a page that moves is not the
// account's page.
func NewUserKeys(base string) *UserKeys {
	if base == "" {
		base = "https://github.com"
	}

	client := newPolicyHTTPClient(defaultPolicyBounds)
	client.Timeout = userKeysTimeout
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	return &UserKeys{base: strings.TrimRight(base, "/"), client: client}
}

// Keys reads the keys login lists, each line as GitHub served it. An account with none
// answers none and no error. NOTHING THE PAGE HELD IS QUOTED in an error: it is another
// party's text.
func (u *UserKeys) Keys(ctx context.Context, login string) ([]string, error) {
	if err := CheckLogin(login); err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.base+"/"+url.PathEscape(login)+".keys", http.NoBody)
	if err != nil {
		return nil, err
	}

	resp, err := u.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("github: read an account's SSH keys: %w", err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return nil, ErrNoSuchUser
	default:
		return nil, fmt.Errorf("github: read an account's SSH keys: answered %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxUserKeysBody+1))
	if err != nil {
		return nil, fmt.Errorf("github: read an account's SSH keys: %w", err)
	}
	if len(body) > maxUserKeysBody {
		return nil, fmt.Errorf("github: an account's SSH keys are longer than %d bytes", maxUserKeysBody)
	}

	var keys []string

	scanner := bufio.NewScanner(bytes.NewReader(body))
	scanner.Buffer(make([]byte, 0, 16<<10), maxUserKeysBody)

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if len(keys) == MaxUserKeys {
			return nil, fmt.Errorf("github: an account lists more than %d SSH keys", MaxUserKeys)
		}
		keys = append(keys, line)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("github: read an account's SSH keys: %w", err)
	}

	return keys, nil
}
