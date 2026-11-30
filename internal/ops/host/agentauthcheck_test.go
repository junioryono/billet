package host

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/awssts"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
)

func bedrockConfig() *config.Config {
	return &config.Config{Server: &config.ServerConfig{AgentAuth: &config.AgentAuthConfig{
		Bedrock: &config.BedrockAuthConfig{Region: "us-west-2"}}}}
}

// THE CHECK NAMES THE PRINCIPAL AN OWNER'S TRUST POLICY MUST NAME, says so plainly
// when it cannot ask, and asks nothing during maintenance or without the block.
func TestTheCheckNamesThePrincipalOwnersRolesTrust(t *testing.T) {
	t.Parallel()

	asked := 0
	whoami := func(_ context.Context, b *config.BedrockAuthConfig) (awssts.Identity, error) {
		asked++

		if b.Region != "us-west-2" {
			t.Errorf("asked in %s", b.Region)
		}

		return awssts.Identity{Account: "123456789012", ARN: "arn:aws:sts::123456789012:assumed-role/plane/i-1"}, nil
	}

	var out bytes.Buffer

	env := cli.Env{Stdout: &out}

	reportBedrockPrincipal(t.Context(), env, bedrockConfig(), false, whoami)

	if !strings.Contains(out.String(), "assumes owners' roles as arn:aws:sts::123456789012:assumed-role/plane/i-1") {
		t.Errorf("the check said %q", out.String())
	}

	out.Reset()
	reportBedrockPrincipal(t.Context(), env, bedrockConfig(), false,
		func(context.Context, *config.BedrockAuthConfig) (awssts.Identity, error) {
			return awssts.Identity{}, errors.New("no credentials")
		})

	if !strings.Contains(out.String(), "UNCHECKED") || !strings.Contains(out.String(), "no credentials") {
		t.Errorf("a credential it could not find was not said: %q", out.String())
	}

	out.Reset()
	reportBedrockPrincipal(t.Context(), env, bedrockConfig(), true, whoami)
	reportBedrockPrincipal(t.Context(), env, &config.Config{Server: &config.ServerConfig{}}, false, whoami)

	if asked != 1 || strings.Contains(out.String(), "assumes") {
		t.Errorf("STS was asked %d times, and the check said %q", asked, out.String())
	}
}
