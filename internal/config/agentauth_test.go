package config

import (
	"strings"
	"testing"
)

const serverHead = "server:\n  listen: 127.0.0.1:7717\n"

// withAgentAuth is validConfig with block appended to its server section.
func withAgentAuth(t *testing.T, block string) string {
	t.Helper()

	body := strings.Replace(validConfig, serverHead, serverHead+block, 1)
	if body == validConfig {
		t.Fatal("validConfig's server section has changed, so this case adds nothing")
	}

	return body
}

func TestABedrockBlockLoads(t *testing.T) {
	t.Parallel()

	cfg, err := Load(writeConfig(t, withAgentAuth(t,
		"  agent_auth:\n    bedrock:\n      region: us-west-2\n      endpoint: https://vpce-1.sts.us-west-2.vpce.amazonaws.com\n")))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	b := cfg.Server.AgentAuth.Bedrock
	if b == nil || b.Region != "us-west-2" {
		t.Fatalf("the bedrock block was not read: %+v", b)
	}
}

func TestABedrockBlockBilletCannotUseIsRefused(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ name, block, want string }{
		{"no region", "  agent_auth:\n    bedrock: {}\n", "server.agent_auth.bedrock.region"},
		{"a region without hyphens", "  agent_auth:\n    bedrock:\n      region: uswest2\n",
			"server.agent_auth.bedrock.region"},
		{"a plaintext endpoint", "  agent_auth:\n    bedrock:\n      region: us-west-2\n      endpoint: http://sts.example\n",
			"must use https"},
		{"an endpoint with a path", "  agent_auth:\n    bedrock:\n      region: us-west-2\n      endpoint: https://sts.example/v1\n",
			"no path"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, err := Load(writeConfig(t, withAgentAuth(t, tc.block)))
			if err == nil {
				t.Fatal("Load accepted it")
			}

			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("the error does not say %q: %v", tc.want, err)
			}
		})
	}
}
