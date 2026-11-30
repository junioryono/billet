package host

import (
	"context"
	"fmt"

	"github.com/junioryono/billet/internal/awssts"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
)

// whoamiFunc asks STS who the control plane's AWS credential is.
type whoamiFunc func(ctx context.Context, b *config.BedrockAuthConfig) (awssts.Identity, error)

// bedrockWhoami is the regional client on the standard chain.
func bedrockWhoami(ctx context.Context, b *config.BedrockAuthConfig) (awssts.Identity, error) {
	return awssts.New(b.Region, b.Endpoint, nil, nil).Whoami(ctx)
}

// reportBedrockPrincipal says which AWS principal this control plane assumes a
// workspace owner's role as (server.agent_auth.bedrock, #513): the principal every
// owner's trust policy names. ADVISORY, as the backup's age is: a credential it
// cannot find is said, plainly, and decides nothing about whether the deployment
// runs; a mint fails on its own when it is asked.
func reportBedrockPrincipal(ctx context.Context, env cli.Env, cfg *config.Config, skipNetwork bool, whoami whoamiFunc) {
	if cfg.Server == nil || cfg.Server.AgentAuth == nil || cfg.Server.AgentAuth.Bedrock == nil {
		return
	}

	b := cfg.Server.AgentAuth.Bedrock

	if skipNetwork {
		fmt.Fprintf(env.Stdout, "bedrock  %s (the principal is not asked during maintenance)\n", b.Region)

		return
	}

	id, err := whoami(ctx, b)
	if err != nil {
		fmt.Fprintf(env.Stdout, "bedrock  UNCHECKED: could not ask STS in %s who this control plane is, so it "+
			"could mint no workspace a Bedrock credential: %v\n", b.Region, err)

		return
	}

	fmt.Fprintf(env.Stdout, "bedrock  assumes owners' roles as %s (account %s) in %s; each owner's role trusts "+
		"it with the external id billet-<deployment>-<org id>-<user id>\n", id.ARN, id.Account, b.Region)
}
