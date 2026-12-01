package node

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
)

// maxRunHintClaims bounds the token payload read for the run's id. The Actions
// runtime token's payload is a few hundred bytes; anything far longer is not one.
const maxRunHintClaims = 16 << 10

// actionsRunHint is the workflow run the job's own Actions token names, or zero.
//
// THE TOKEN IS THE CACHE SERVICE'S AUTHORIZATION, NOT BILLET'S. Only its payload's
// run_id claim is read, and it is not verified: the token is never kept, logged,
// quoted or sent anywhere, and the number only tells the control plane where to
// look. GitHub's record of that run, naming the runner billet minted for this
// lease, is what proves anything (#948, ADR-013).
func actionsRunHint(req *http.Request) int64 {
	scheme, token, ok := strings.Cut(req.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "bearer") {
		return 0
	}

	parts := strings.Split(token, ".")
	if len(parts) != 3 || len(parts[1]) > maxRunHintClaims {
		return 0
	}

	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return 0
	}

	var claims struct {
		RunID json.RawMessage `json:"run_id"`
	}
	if json.Unmarshal(payload, &claims) != nil || len(claims.RunID) == 0 {
		return 0
	}

	// A STRING OR A NUMBER, as issuers spell the claim either way.
	raw := strings.Trim(string(claims.RunID), `"`)
	run, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || run <= 0 {
		return 0
	}

	return run
}
