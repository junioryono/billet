package awspolicy

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

const (
	homesFS   = "arn:aws:elasticfilesystem:us-west-2:123456789012:file-system/fs-0123456789abcdef0"
	homesRole = "arn:aws:iam::123456789012:role/billet-homes-client"
)

// A CONTROL PLANE'S HOMES GRANT IS THE EFS CALLS BILLET MAKES ON ITS ONE FILE SYSTEM AND
// THAT FILE SYSTEM'S ACCOUNT'S ACCESS POINTS, and assuming the one client role: no delete
// of anything, no other file system, no other role, and nothing of compute.
func TestAControlPlanesHomesGrantIsItsFileSystemAndItsClientRole(t *testing.T) {
	t.Parallel()

	p, err := Inputs{NoCompute: true, Homes: &Homes{FileSystemARN: homesFS, ClientRoleARN: homesRole}}.Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	byID := map[string]Statement{}
	for _, st := range p.Statement {
		byID[st.Sid] = st
	}

	if len(p.Statement) != 3 {
		t.Fatalf("the policy is %d statements, want the homes' three alone: %+v", len(p.Statement), p.Statement)
	}

	ap := byID["BilletHomesAccessPoints"]
	if want := []string{homesFS, "arn:aws:elasticfilesystem:us-west-2:123456789012:access-point/*"}; !slices.Equal(
		ap.Resource, want) || ap.Condition != nil {
		t.Errorf("the access points' statement is on %v, want %v", ap.Resource, want)
	}

	for _, a := range ap.Action {
		if strings.Contains(a, "Delete") || !strings.HasPrefix(a, "elasticfilesystem:") {
			t.Errorf("the homes grant carries %s", a)
		}
	}

	if !slices.Contains(ap.Action, "elasticfilesystem:CreateAccessPoint") {
		t.Errorf("the homes grant cannot make an owner's access point: %v", ap.Action)
	}

	// A TAG ONLY IN THE CREATE THAT MAKES THE ACCESS POINT: never a tag write of its own,
	// which could rewrite another deployment's ownership tags.
	if slices.Contains(ap.Action, "elasticfilesystem:TagResource") {
		t.Errorf("the access points' statement tags unconditionally: %v", ap.Action)
	}

	tag := byID["BilletHomesTagOnCreate"]

	cond, err := json.Marshal(tag.Condition)
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(tag.Action, []string{"elasticfilesystem:TagResource"}) ||
		!slices.Equal(tag.Resource, []string{homesFS, "arn:aws:elasticfilesystem:us-west-2:123456789012:access-point/*"}) ||
		string(cond) != `{"StringEquals":{"elasticfilesystem:CreateAction":"CreateAccessPoint"}}` {
		t.Errorf("the tag statement is %+v (%s), want TagResource on access points only as they are created", tag, cond)
	}

	mint := byID["BilletHomesMint"]
	if !slices.Equal(mint.Action, []string{"sts:AssumeRole"}) || !slices.Equal(mint.Resource, []string{homesRole}) {
		t.Errorf("the mint statement is %+v, want sts:AssumeRole on the client role alone", mint)
	}
}

// A FILE SYSTEM OR A ROLE THAT IS NOT ONE LITERAL ARN IS REFUSED: a wildcard, another
// service's ARN, another partition's or a bare id would grant every one of them, or none.
func TestAHomesGrantNamesOneFileSystemAndOneRole(t *testing.T) {
	t.Parallel()

	for name, h := range map[string]Homes{
		"a wildcard file system": {FileSystemARN: "arn:aws:elasticfilesystem:us-west-2:123456789012:file-system/*", ClientRoleARN: homesRole},
		"a bare file system id":  {FileSystemARN: "fs-0123456789abcdef0", ClientRoleARN: homesRole},
		"an access point":        {FileSystemARN: "arn:aws:elasticfilesystem:us-west-2:123456789012:access-point/fsap-1", ClientRoleARN: homesRole},
		"another partition's":    {FileSystemARN: strings.Replace(homesFS, "arn:aws:", "arn:aws-cn:", 1), ClientRoleARN: homesRole},
		"no region":              {FileSystemARN: "arn:aws:elasticfilesystem::123456789012:file-system/fs-0123456789abcdef0", ClientRoleARN: homesRole},
		"a wildcard role":        {FileSystemARN: homesFS, ClientRoleARN: "arn:aws:iam::123456789012:role/*"},
		"a user, not a role":     {FileSystemARN: homesFS, ClientRoleARN: "arn:aws:iam::123456789012:user/someone"},
		"no role":                {FileSystemARN: homesFS},
	} {
		if _, err := (Inputs{NoCompute: true, Homes: &h}).Build(); err == nil {
			t.Errorf("%s: a homes grant was built", name)
		}
	}
}

// THE CLIENT ROLE MOUNTS AND WRITES ITS FILE SYSTEM ONLY THROUGH AN ACCESS POINT OF ITS
// ACCOUNT, and nothing else: no root access and no mount without an access point.
func TestTheHomesClientMountsOnlyThroughAnAccessPoint(t *testing.T) {
	t.Parallel()

	p, err := HomesClientPolicy(homesFS)
	if err != nil {
		t.Fatalf("HomesClientPolicy: %v", err)
	}

	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}

	want := `{"Version":"2012-10-17","Statement":[{"Sid":"BilletHomesClient","Effect":"Allow",` +
		`"Action":["elasticfilesystem:ClientMount","elasticfilesystem:ClientWrite"],"Resource":["` + homesFS + `"],` +
		`"Condition":{"StringLike":{"elasticfilesystem:AccessPointArn":` +
		`"arn:aws:elasticfilesystem:us-west-2:123456789012:access-point/*"}}}]}`
	if string(raw) != want {
		t.Errorf("the client policy is\n%s\nwant\n%s", raw, want)
	}

	if _, err := HomesClientPolicy("arn:aws:elasticfilesystem:us-west-2:123456789012:file-system/*"); err == nil {
		t.Error("a client policy over every file system was built")
	}
}
