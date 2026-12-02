package tfpolicy

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/awspolicy"
	"github.com/junioryono/billet/internal/efshome"
)

const homesPolicyDir = "../../terraform/modules/billet/modules/homes-efs/policy/"

// The homes module's sentinels: uppercase, which no partition, region, account id, file
// system id or role name the module substitutes can contain. The deny-only policy names
// no ARN but the file system's, so it carries a real-looking placeholder ARN, which the
// module replaces whole: efshome's builder takes only a well-formed one.
const (
	homesSentinelFS   = "arn:TFPARTITION:elasticfilesystem:TFREGION:TFACCOUNT:file-system/fs-TFFILESYSTEM"
	homesSentinelRole = "arn:TFPARTITION:iam::TFACCOUNT:role/TFCLIENTROLE"
	homesPlaceholder  = "arn:aws:elasticfilesystem:us-west-2:000000000000:file-system/fs-00000000000000000"
)

// homesRenderings are the homes module's committed policies, each as its generator makes
// it: the control plane's grant, the client role's own, and the file system's.
func homesRenderings(t *testing.T) map[string][]byte {
	t.Helper()

	render := func(p awspolicy.Policy, err error) []byte {
		t.Helper()

		if err != nil {
			t.Fatal(err)
		}

		body, err := p.JSON()
		if err != nil {
			t.Fatal(err)
		}

		return append(body, '\n')
	}

	deny, err := efshome.DenyOnlyPolicy(homesPlaceholder)
	if err != nil {
		t.Fatal(err)
	}

	return map[string][]byte{
		"control-plane-homes-policy.json": render(awspolicy.Inputs{Partition: "TFPARTITION", NoCompute: true,
			Homes: &awspolicy.Homes{FileSystemARN: homesSentinelFS, ClientRoleARN: homesSentinelRole}}.Build()),
		"homes-client-policy.json": render(awspolicy.HomesClientPolicy(homesSentinelFS)),
		"deny-only-policy.json":    append([]byte(deny), '\n'),
	}
}

// THE HOMES MODULE GRANTS AND DENIES EXACTLY WHAT BILLET'S GENERATORS SAY: the control
// plane's grant and the client role's are internal/awspolicy's, and the file system's
// policy is the deny-only one internal/efshome builds and billet check judges.
func TestTerraformHomesPoliciesMatchTheirGenerators(t *testing.T) {
	for name, got := range homesRenderings(t) {
		t.Run(name, func(t *testing.T) {
			path := homesPolicyDir + name
			if os.Getenv("UPDATE_TF_POLICY") == "1" {
				if err := os.WriteFile(path, got, 0o644); err != nil {
					t.Fatalf("write: %v", err)
				}

				return
			}

			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read %s: %v (regenerate with UPDATE_TF_POLICY=1)", path, err)
			}

			if !bytes.Equal(got, want) {
				t.Errorf("the homes module's %s no longer matches its generator. If intended, regenerate with "+
					"UPDATE_TF_POLICY=1 and review the diff.\nGot:\n%s", name, got)
			}
		})
	}
}

// NONE OF THE HOMES' GRANTS DELETES OR LAUNCHES ANYTHING, and the file system's policy
// allows nothing: an owner's home outlives their workspaces, and access is the client
// role's, through one access point.
func TestTheHomesPoliciesNeverDeleteAndTheFileSystemsNeverAllows(t *testing.T) {
	for name := range homesRenderings(t) {
		t.Run(name, func(t *testing.T) {
			body, err := os.ReadFile(homesPolicyDir + name)
			if err != nil {
				t.Fatalf("read: %v (regenerate with UPDATE_TF_POLICY=1)", err)
			}

			var doc struct {
				Statement []struct {
					Sid    string
					Effect string
					Action any
				}
			}

			if err := json.Unmarshal(body, &doc); err != nil {
				t.Fatalf("parse: %v", err)
			}

			if len(doc.Statement) == 0 {
				t.Fatal("the committed policy is empty, so the checks below prove nothing")
			}

			for _, s := range doc.Statement {
				actions, err := json.Marshal(s.Action)
				if err != nil {
					t.Fatal(err)
				}

				if name == "deny-only-policy.json" {
					if s.Effect != "Deny" {
						t.Errorf("the file system's policy %s %ss", s.Sid, s.Effect)
					}

					continue
				}

				if lower := strings.ToLower(string(actions)); strings.Contains(lower, "delete") ||
					strings.Contains(lower, "ec2:") {
					t.Errorf("%s grants %s", s.Sid, actions)
				}
			}
		})
	}
}

// THE GUARDS NO PLAN TEST CAN SEE ARE IN THE MODULE'S SOURCE: a mount target exists only
// after billet's deny-only policy, and neither the file system nor its policy is ever
// destroyed by an apply. A plan shows neither a depends_on nor a lifecycle guard, so this
// reads them where they are written.
func TestTheHomesModuleKeepsItsGuards(t *testing.T) {
	body, err := os.ReadFile("../../terraform/modules/billet/modules/homes-efs/main.tf")
	if err != nil {
		t.Fatal(err)
	}

	// THE WHOLE FILE AS TERRAFORM READS IT, before any block is found: a resource
	// commented out whole is no resource.
	live := liveHCL(string(body))

	block := func(header string) string {
		t.Helper()

		s := live

		i := strings.Index(s, header)
		if i < 0 {
			t.Fatalf("the module declares no %s", header)
		}

		j := strings.Index(s[i:], "\n}\n")
		if j < 0 {
			t.Fatalf("%s is not closed", header)
		}

		return s[i : i+j]
	}

	if mt := block(`resource "aws_efs_mount_target" "homes" {`); !strings.Contains(mt,
		"depends_on = [aws_efs_file_system_policy.homes]") {
		t.Errorf("a mount target can exist before billet's deny-only policy:\n%s", mt)
	}

	for _, header := range []string{`resource "aws_efs_file_system" "homes" {`,
		`resource "aws_efs_file_system_policy" "homes" {`} {
		if b := block(header); !strings.Contains(b, "prevent_destroy = true") {
			t.Errorf("%s carries no prevent_destroy:\n%s", header, b)
		}
	}
}

// liveHCL is what Terraform reads of src: every /* */ span and every # and // comment
// removed, and blank lines dropped, so a guard commented out in any of HCL's three ways is
// no guard. The module's strings carry no comment marker.
func liveHCL(src string) string {
	for {
		i := strings.Index(src, "/*")
		if i < 0 {
			break
		}

		j := strings.Index(src[i+2:], "*/")
		if j < 0 {
			src = src[:i]

			break
		}

		src = src[:i] + src[i+2+j+2:]
	}

	var live []string

	for line := range strings.SplitSeq(src, "\n") {
		code, _, _ := strings.Cut(line, "#")
		code, _, _ = strings.Cut(code, "//")

		if strings.TrimSpace(code) != "" {
			live = append(live, code)
		}
	}

	return strings.Join(live, "\n")
}

// A GUARD COMMENTED OUT IN ANY OF HCL'S WAYS IS NO GUARD.
func TestLiveHCLDropsEveryCommentStyle(t *testing.T) {
	src := "a = 1\n# depends_on = [x]\n// prevent_destroy = true\n/* depends_on = [y] */\nb = 2 # c\n" +
		"/*\nresource \"x\" \"old\" {\n  prevent_destroy = true\n}\n*/\n"
	if got := liveHCL(src); got != "a = 1\nb = 2 " {
		t.Errorf("liveHCL = %q", got)
	}
}
