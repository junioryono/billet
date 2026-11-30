package host

import (
	"bytes"
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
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

	if !strings.Contains(out.String(), "assumes owners' roles as arn:aws:sts::123456789012:assumed-role/plane/i-1") ||
		!strings.Contains(out.String(), "trusts arn:aws:iam::123456789012:role/plane (with its path") {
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

// THE PRINCIPAL A TRUST POLICY NAMES IS THE ROLE, NOT ONE OF ITS SESSIONS; anything
// else is printed as STS gave it.
func TestTheTrustedPrincipalIsTheRole(t *testing.T) {
	t.Parallel()

	for arn, want := range map[string]string{
		"arn:aws:sts::123456789012:assumed-role/plane/i-1":   "arn:aws:iam::123456789012:role/plane (with its path",
		"arn:aws-cn:sts::123456789012:assumed-role/plane/s":  "arn:aws-cn:iam::123456789012:role/plane (with its path",
		"arn:aws:iam::123456789012:user/alice":               "arn:aws:iam::123456789012:user/alice",
		"arn:aws:sts::123456789012:federated-user/bob":       "arn:aws:sts::123456789012:federated-user/bob",
		"arn:aws:sts::123456789012:assumed-role/only-a-role": "arn:aws:sts::123456789012:assumed-role/only-a-role",
	} {
		if got := trustedPrincipal(arn); !strings.HasPrefix(got, want) {
			t.Errorf("%s: %q, want %q", arn, got, want)
		}
	}
}

// `billet check` ASKS FOR THE PRINCIPAL ONCE, in runCheck, with the real STS client.
func TestBilletCheckReportsTheBedrockPrincipal(t *testing.T) {
	t.Parallel()

	file, err := parser.ParseFile(token.NewFileSet(), "check.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}

	calls, inRunCheck := 0, 0

	var runCheck *ast.FuncDecl

	ast.Inspect(file, func(n ast.Node) bool {
		if fn, ok := n.(*ast.FuncDecl); ok && fn.Name.Name == "runCheck" {
			runCheck = fn
		}

		return true
	})

	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}

		if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "reportBedrockPrincipal" {
			calls++

			if runCheck != nil && call.Pos() >= runCheck.Pos() && call.End() <= runCheck.End() {
				if last, ok := call.Args[len(call.Args)-1].(*ast.Ident); ok && last.Name == "bedrockWhoami" {
					inRunCheck++
				}
			}
		}

		return true
	})

	if calls != 1 || inRunCheck != 1 {
		t.Fatalf("check.go calls reportBedrockPrincipal %d times, %d of them in runCheck with bedrockWhoami; want one",
			calls, inRunCheck)
	}
}
