package edge

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/api"
)

// A WORKSPACE SECRET'S VALUE IS THE ONE BODY READ PAST THE EDGE'S DEFAULT, up to the
// bound the API names; every other route stops at the default.
func TestOnlyASecretsValueIsReadPastTheDefaultBody(t *testing.T) {
	r := newRig(t, nil)

	read := func(method, target string, n int64) (int64, error) {
		t.Helper()

		var (
			got int64
			err error
		)

		h := r.srv.guarded(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
			got, err = io.Copy(io.Discard, req.Body)
		}))

		req := httptest.NewRequestWithContext(t.Context(), method, origin+target,
			bytes.NewReader(bytes.Repeat([]byte("a"), int(n))))
		h.ServeHTTP(httptest.NewRecorder(), req)

		return got, err
	}

	value := "/api/v1/secrets/" + strings.Repeat("a", 32) + "/value"

	if got, err := read(http.MethodPut, value, api.MaxSecretValueBody); err != nil || got != api.MaxSecretValueBody {
		t.Errorf("a value at the bound: read %d, %v", got, err)
	}

	if _, err := read(http.MethodPut, value, api.MaxSecretValueBody+1); !isTooLarge(err) {
		t.Errorf("a value past the bound: %v, want it refused", err)
	}

	for _, c := range []struct{ method, target string }{
		{http.MethodPost, "/api/v1/workspaces"},
		{http.MethodPost, value},
		{http.MethodPut, "/api/v1/secrets/" + strings.Repeat("a", 32) + "/repositories"},
		// AN ESCAPED SEPARATOR is one segment to the router, so no value route.
		{http.MethodPut, "/api/v1/secrets%2F" + strings.Repeat("a", 32) + "/value"},
	} {
		if got, err := read(c.method, c.target, maxRequestBody); err != nil || got != maxRequestBody {
			t.Errorf("%s %s at the default: read %d, %v", c.method, c.target, got, err)
		}

		if _, err := read(c.method, c.target, maxRequestBody+1); !isTooLarge(err) {
			t.Errorf("%s %s past the default: %v, want it refused", c.method, c.target, err)
		}
	}
}

func isTooLarge(err error) bool {
	var tooLarge *http.MaxBytesError

	return errors.As(err, &tooLarge)
}
