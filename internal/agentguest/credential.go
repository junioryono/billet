package agentguest

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
)

// The shapes a key helper prints a credential in.
const (
	// FormatAPIKey is the key on one line, what an API key helper prints.
	FormatAPIKey = "api-key"
	// FormatAWSJSON is STS's own shape, {"Credentials": {...}}, what an AWS
	// credential-export helper prints.
	FormatAWSJSON = "aws-json"
	// FormatCredentialProcess is the AWS SDKs' credential_process shape, version 1.
	FormatCredentialProcess = "credential-process"
)

// ErrExpired is a Bedrock credential past its expiry: its node has not given the
// guest the next one, and printing it would fail the agent's next call with an
// error that names nothing billet did.
var ErrExpired = errors.New("agentguest: the model credential has expired, and its node has not given the next one")

// Print writes cred to w in format, the secret on stdout alone. now is the time the
// expiry is judged against.
func Print(w io.Writer, cred agentauth.ModelCredential, format string, now time.Time) error {
	if err := cred.Validate(); err != nil {
		return err
	}

	switch format {
	case FormatAPIKey:
		if cred.Kind != agentauth.KindAPIKey {
			return fmt.Errorf("agentguest: this guest was given a %s credential, which has no API key to print", cred.Kind)
		}

		_, err := io.WriteString(w, cred.APIKey.Reveal()+"\n")

		return err
	case FormatAWSJSON, FormatCredentialProcess:
		if cred.Kind != agentauth.KindBedrock {
			return fmt.Errorf("agentguest: this guest was given a %s credential, which is not an AWS one", cred.Kind)
		}

		b := cred.Bedrock
		if !now.Before(b.Expiration) {
			return ErrExpired
		}

		fields := map[string]any{
			"AccessKeyId":     b.Credentials.AccessKeyID,
			"SecretAccessKey": b.Credentials.SecretAccessKey,
			"SessionToken":    b.Credentials.SessionToken,
			"Expiration":      b.Expiration.UTC().Format(time.RFC3339),
		}

		var doc any = map[string]any{"Credentials": fields}
		if format == FormatCredentialProcess {
			fields["Version"] = 1
			doc = fields
		}

		out, err := json.Marshal(doc)
		if err != nil {
			return fmt.Errorf("agentguest: encode the credential: %w", err)
		}

		_, err = w.Write(append(out, '\n'))

		return err
	default:
		return fmt.Errorf("agentguest: a credential is printed as %s, %s or %s", FormatAPIKey, FormatAWSJSON,
			FormatCredentialProcess)
	}
}
