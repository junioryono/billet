package config

import "fmt"

// AgentAuthConfig is how the control plane obtains the model credentials a
// workspace's agent is given, for a user who brings no subscription login (ADR-017,
// #513). A user who signs in to their own subscription needs none of this: the agent
// writes its login into the owner's credential home, and billet never reads it.
type AgentAuthConfig struct {
	// Bedrock, when set, lets the control plane mint short-lived Bedrock credentials
	// by assuming a role the workspace's owner names. Nil mints none, and a request
	// for one is refused naming this key.
	Bedrock *BedrockAuthConfig `yaml:"bedrock,omitempty"`
}

// BedrockAuthConfig is where the control plane asks STS for a user's role.
//
// THE CONTROL PLANE'S OWN CREDENTIAL IS THE STANDARD CHAIN (environment, then the
// instance's role), the one every other AWS client in billet uses. A role is assumed
// with an external id billet derives from the deployment and the owner, so a user who
// names someone else's role is refused by that role's own trust policy.
type BedrockAuthConfig struct {
	// Region is the STS region asked, and the region the credential is for.
	Region string `yaml:"region"`
	// Endpoint overrides STS's regional endpoint, for a VPC interface endpoint.
	Endpoint string `yaml:"endpoint,omitempty"`
}

// validateAgentAuth checks `server.agent_auth`.
func (c *Config) validateAgentAuth() []error {
	if c.Server == nil || c.Server.AgentAuth == nil || c.Server.AgentAuth.Bedrock == nil {
		return nil
	}

	b := c.Server.AgentAuth.Bedrock

	var errs []error

	if !awsRegionRe.MatchString(b.Region) {
		errs = append(errs, fmt.Errorf("server.agent_auth.bedrock.region %q is not an AWS region "+
			"such as us-east-1", b.Region))
	}

	if err := checkSignedEndpoint("server.agent_auth.bedrock.endpoint", b.Endpoint); err != nil {
		errs = append(errs, err)
	}

	return errs
}
