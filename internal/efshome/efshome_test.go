package efshome

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/awssig"
)

const (
	testFS    = "fs-0123456789abcdef0"
	testAP    = "fsap-0123456789abcdef0"
	testFSARN = "arn:aws:elasticfilesystem:us-west-2:123456789012:file-system/" + testFS
	testAPARN = "arn:aws:elasticfilesystem:us-west-2:123456789012:access-point/" + testAP
	testRole  = "arn:aws:iam::123456789012:role/billet-homes-client"
)

var testOwner = agentauth.Owner{Org: 42, User: 7}

func provedPoint() AccessPoint {
	return AccessPoint{
		ID: testAP, ARN: testAPARN, FileSystemID: testFS, LifeCycleState: LifeCycleAvailable,
		PosixUser: &PosixUser{UID: 1000000001, GID: 1000000001}, RootPath: "/homes/42/7",
		CreationInfo: &CreationInfo{OwnerUID: 1000000001, OwnerGID: 1000000001, Permissions: "0700"},
	}
}

func TestRootPathAndTheClientTokenAreTheOwnersIDs(t *testing.T) {
	t.Parallel()

	if got := RootPath(testOwner); got != "/homes/42/7" {
		t.Errorf("RootPath = %q", got)
	}

	a, b := ClientToken("d1", testFS, testOwner, 0), ClientToken("d1", testFS, agentauth.Owner{Org: 42, User: 8}, 0)
	if a == b || a != ClientToken("d1", testFS, testOwner, 0) || a == ClientToken("d2", testFS, testOwner, 0) ||
		a == ClientToken("d1", "fs-11111111111111111", testOwner, 0) {
		t.Errorf("the client token is not one per deployment, file system and owner: %q %q", a, b)
	}

	if len(ClientToken("d1", testFS, testOwner, MaxTokenGenerations)) > 64 || len(CheckClientToken("d1", testFS)) > 64 {
		t.Errorf("a client token is longer than EFS's 64")
	}

	for gen, want := range map[int]bool{0: true, 1: true, MaxTokenGenerations: true} {
		if got := TokenOwnedBy(ClientToken("d1", testFS, testOwner, gen), "d1", testFS, testOwner); got != want {
			t.Errorf("generation %d's token owned = %v", gen, got)
		}
	}

	for _, token := range []string{b, a + "-0", a + "-01", a + "-x", a + "x", ClientToken("d1", testFS, testOwner, 1) + "-1",
		ClientToken("d1", testFS, testOwner, MaxTokenGenerations+1)} {
		if TokenOwnedBy(token, "d1", testFS, testOwner) {
			t.Errorf("%q read as the owner's", token)
		}
	}
}

func TestAnAccessPointThatIsTheOwnersHomeIsProved(t *testing.T) {
	t.Parallel()

	if err := HomeSpec(testFS, testOwner, 1000000001).Prove(provedPoint()); err != nil {
		t.Fatalf("Prove: %v", err)
	}
}

// EVERY WIDENING IS REFUSED, one field at a time from a point Prove accepts, so each
// case fails for its field alone.
func TestAnAccessPointWiderThanTheHomeIsRefused(t *testing.T) {
	t.Parallel()

	spec := HomeSpec(testFS, testOwner, 1000000001)

	for name, mutate := range map[string]func(*AccessPoint){
		"another file system":    func(ap *AccessPoint) { ap.FileSystemID = "fs-00000000000000000" },
		"not an access point":    func(ap *AccessPoint) { ap.ID = "fs-0123456789abcdef0" },
		"an ARN naming another":  func(ap *AccessPoint) { ap.ARN = strings.Replace(testAPARN, "abcdef0", "abcdef1", 1) },
		"no ARN":                 func(ap *AccessPoint) { ap.ARN = "" },
		"creating":               func(ap *AccessPoint) { ap.LifeCycleState = "creating" },
		"no forced user":         func(ap *AccessPoint) { ap.PosixUser = nil },
		"another uid":            func(ap *AccessPoint) { ap.PosixUser.UID = 1000000002 },
		"another gid":            func(ap *AccessPoint) { ap.PosixUser.GID = 0 },
		"a secondary group":      func(ap *AccessPoint) { ap.PosixUser.SecondaryGIDs = []int64{1000000002} },
		"another root":           func(ap *AccessPoint) { ap.RootPath = "/homes/42" },
		"the file system's root": func(ap *AccessPoint) { ap.RootPath = "/" },
		"no creation info":       func(ap *AccessPoint) { ap.CreationInfo = nil },
		"a wider mode":           func(ap *AccessPoint) { ap.CreationInfo.Permissions = "0750" },
		"a root owned by root":   func(ap *AccessPoint) { ap.CreationInfo.OwnerUID = 0 },
		"a root another's group": func(ap *AccessPoint) { ap.CreationInfo.OwnerGID = 1000000002 },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ap := provedPoint()
			mutate(&ap)

			if err := spec.Prove(ap); err == nil {
				t.Fatal("Prove accepted it")
			}
		})
	}
}

func TestASpecNoHomeCouldBeIsRefused(t *testing.T) {
	t.Parallel()

	for name, s := range map[string]Spec{
		"root's uid":           {FileSystemID: testFS, UID: 0, Root: "/homes/42/7"},
		"the file system root": {FileSystemID: testFS, UID: 5, Root: "/"},
		"a dotted root":        {FileSystemID: testFS, UID: 5, Root: "/homes/42/../7"},
		"not a file system":    {FileSystemID: "nfs", UID: 5, Root: "/homes/42/7"},
	} {
		if err := s.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}

	if err := CheckSpec(testFS, 1999999999).Validate(); err != nil {
		t.Errorf("the check's spec is refused: %v", err)
	}
}

// BILLET'S OWN POLICY PASSES ITS OWN JUDGE, and names the file system it was made for.
func TestTheDenyOnlyPolicyIsJudgedWhole(t *testing.T) {
	t.Parallel()

	policy, err := DenyOnlyPolicy(testFSARN)
	if err != nil {
		t.Fatalf("DenyOnlyPolicy: %v", err)
	}

	if err := JudgePolicy(policy, testFSARN); err != nil {
		t.Fatalf("billet's own policy is refused: %v", err)
	}

	if strings.Contains(policy, `"Allow"`) {
		t.Errorf("the policy allows something: %s", policy)
	}

	if err := JudgePolicy(policy, strings.Replace(testFSARN, "abcdef0", "abcdef1", 1)); err == nil {
		t.Error("a policy for another file system passed")
	}
}

func TestNoPolicyIsRefused(t *testing.T) {
	t.Parallel()

	if err := JudgePolicy("", testFSARN); !errors.Is(err, ErrNoPolicy) {
		t.Fatalf("JudgePolicy(\"\") = %v, want ErrNoPolicy", err)
	}
}

// editPolicy is billet's policy with one statement changed.
func editPolicy(t *testing.T, sid string, edit func(st map[string]any)) string {
	t.Helper()

	policy, err := DenyOnlyPolicy(testFSARN)
	if err != nil {
		t.Fatal(err)
	}

	var doc map[string]any
	if err := json.Unmarshal([]byte(policy), &doc); err != nil {
		t.Fatal(err)
	}

	found := false

	statements, ok := doc["Statement"].([]any)
	if !ok {
		t.Fatal("the policy has no statement list")
	}

	for _, raw := range statements {
		st, ok := raw.(map[string]any)
		if !ok {
			t.Fatal("a statement is not an object")
		}

		if st["Sid"] == sid {
			edit(st)

			found = true
		}
	}

	if !found {
		t.Fatalf("no statement %s", sid)
	}

	out, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}

	return string(out)
}

// EACH REQUIRED DENIAL IS NEEDED, AND NEEDED WHOLE: every case breaks one statement of
// billet's own policy one way, and the judge names that denial.
func TestAPolicyMissingADenialIsRefusedNamingIt(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, sid string
		edit      func(st map[string]any)
	}{
		{"TLS removed", "BilletDenyWithoutTLS", func(st map[string]any) { st["Sid"] = "x"; st["Effect"] = "Deny"; st["Action"] = []any{"s3:*"} }},
		{"TLS denial narrowed to mounts", "BilletDenyWithoutTLS", func(st map[string]any) { st["Action"] = []any{"elasticfilesystem:ClientMount"} }},
		{"TLS denial with a second condition", "BilletDenyWithoutTLS", func(st map[string]any) {
			st["Condition"].(map[string]any)["StringEquals"] = map[string]any{"aws:SourceVpc": "vpc-1"} //nolint:errcheck,forcetypeassert // billet's own policy, a panic fails the test
		}},
		{"TLS denial on true", "BilletDenyWithoutTLS", func(st map[string]any) {
			st["Condition"] = map[string]any{"Bool": map[string]any{"aws:SecureTransport": "true"}}
		}},
		// A GLOB THAT MATCHES THE REQUIRED '*' AS A CHARACTER denies only one-letter actions.
		{"TLS denial on one-letter actions", "BilletDenyWithoutTLS", func(st map[string]any) {
			st["Action"] = []any{"elasticfilesystem:?"}
		}},
		{"endpoints on one-letter actions", "BilletDenyEndpoints", func(st map[string]any) {
			st["Action"] = "elasticfilesystem-endpoint:?"
		}},
		{"TLS denial on Client actions", "BilletDenyWithoutTLS", func(st map[string]any) {
			st["Action"] = "elasticfilesystem:Client*"
		}},
		{"endpoints only for writes", "BilletDenyEndpoints", func(st map[string]any) { st["Action"] = []any{"elasticfilesystem-endpoint:ClientWrite"} }},
		{"endpoints made conditional", "BilletDenyEndpoints", func(st map[string]any) {
			st["Condition"] = map[string]any{"Bool": map[string]any{"aws:SecureTransport": "false"}}
		}},
		{"root to one principal", "BilletDenyRoot", func(st map[string]any) {
			st["Principal"] = map[string]any{"AWS": "arn:aws:iam::123456789012:root"}
		}},
		{"root with a NotPrincipal", "BilletDenyRoot", func(st map[string]any) {
			st["NotPrincipal"] = map[string]any{"AWS": "arn:aws:iam::123456789012:role/admin"}
		}},
		{"root by NotAction", "BilletDenyRoot", func(st map[string]any) {
			delete(st, "Action")
			st["NotAction"] = []any{"elasticfilesystem:ClientMount"}
		}},
		{"access point denial missing writes", "BilletDenyWithoutAccessPoint", func(st map[string]any) {
			st["Action"] = []any{"elasticfilesystem:ClientMount"}
		}},
		{"access point denial on another key", "BilletDenyWithoutAccessPoint", func(st map[string]any) {
			st["Condition"] = map[string]any{"Null": map[string]any{"aws:SourceIp": "true"}}
		}},
		{"mount targets on another resource", "BilletDenyOutsideMountTargets", func(st map[string]any) {
			st["Resource"] = "arn:aws:elasticfilesystem:us-west-2:123456789012:file-system/fs-11111111111111111"
		}},
		{"mount targets without root", "BilletDenyOutsideMountTargets", func(st map[string]any) {
			st["Action"] = []any{"elasticfilesystem:ClientMount", "elasticfilesystem:ClientWrite"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			err := JudgePolicy(editPolicy(t, tc.sid, tc.edit), testFSARN)
			if err == nil {
				t.Fatal("the judge passed it")
			}

			if !strings.Contains(err.Error(), "billet's "+tc.sid) {
				t.Errorf("the refusal does not name %s: %v", tc.sid, err)
			}
		})
	}
}

// WIDER STATEMENTS STILL SATISFY A DENIAL: a wildcard action, every resource, a
// principal written "*", a condition written as a boolean or a one-element list, and a
// statement that is one object rather than a list.
func TestEquivalentSpellingsOfADenialPass(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, sid string
		edit      func(st map[string]any)
	}{
		{"every action", "BilletDenyRoot", func(st map[string]any) { st["Action"] = "*" }},
		{"Client* for mount targets", "BilletDenyOutsideMountTargets", func(st map[string]any) {
			st["Action"] = "elasticfilesystem:Client*"
		}},
		{"every resource", "BilletDenyEndpoints", func(st map[string]any) { st["Resource"] = "*" }},
		{"a bare star", "BilletDenyEndpoints", func(st map[string]any) { st["Principal"] = "*" }},
		{"a boolean condition", "BilletDenyWithoutTLS", func(st map[string]any) {
			st["Condition"] = map[string]any{"Bool": map[string]any{"aws:SecureTransport": false}}
		}},
		{"a listed condition", "BilletDenyWithoutAccessPoint", func(st map[string]any) {
			st["Condition"] = map[string]any{"Null": map[string]any{"elasticfilesystem:AccessPointArn": []any{"true"}}}
		}},
	} {
		if err := JudgePolicy(editPolicy(t, tc.sid, tc.edit), testFSARN); err != nil {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

// AN ALLOW ANYWHERE IS REFUSED, naming the statement, even beside every denial.
func TestAPolicyThatAllowsIsRefused(t *testing.T) {
	t.Parallel()

	policy, err := DenyOnlyPolicy(testFSARN)
	if err != nil {
		t.Fatal(err)
	}

	withAllow := strings.Replace(policy, `"Statement":[`, `"Statement":[{"Sid":"Everyone","Effect":"Allow",`+
		`"Principal":{"AWS":"*"},"Action":"elasticfilesystem:ClientMount","Resource":"*"},`, 1)

	err = JudgePolicy(withAllow, testFSARN)
	if err == nil || !strings.Contains(err.Error(), `"Everyone" allows`) {
		t.Fatalf("an Allow was not refused by name: %v", err)
	}
}

func TestASessionPolicyNamesOneAccessPoint(t *testing.T) {
	t.Parallel()

	for _, readOnly := range []bool{false, true} {
		policy, err := SessionPolicy(testFSARN, testAPARN, readOnly)
		if err != nil {
			t.Fatalf("SessionPolicy: %v", err)
		}

		var doc struct {
			Statement []struct {
				Effect    string
				Action    []string
				Resource  string
				Condition map[string]map[string]string
			}
		}
		if err := json.Unmarshal([]byte(policy), &doc); err != nil {
			t.Fatal(err)
		}

		if len(doc.Statement) != 1 {
			t.Fatalf("%d statements", len(doc.Statement))
		}

		st := doc.Statement[0]

		want := []string{"elasticfilesystem:ClientMount", "elasticfilesystem:ClientWrite"}
		if readOnly {
			want = want[:1]
		}

		if st.Effect != "Allow" || strings.Join(st.Action, ",") != strings.Join(want, ",") || st.Resource != testFSARN ||
			st.Condition["StringEquals"]["elasticfilesystem:AccessPointArn"] != testAPARN || len(st.Condition) != 1 {
			t.Errorf("readOnly=%v: the session policy is not one access point's: %s", readOnly, policy)
		}

		if strings.Contains(policy, "ClientRootAccess") || strings.Contains(policy, "*") {
			t.Errorf("readOnly=%v: the session policy reaches more: %s", readOnly, policy)
		}
	}

	if _, err := SessionPolicy(testFSARN, strings.Replace(testAPARN, "123456789012", "210987654321", 1), false); err == nil {
		t.Error("an access point in another account was accepted")
	}
}

func TestTheSessionNameKeepsTheOwnerWhole(t *testing.T) {
	t.Parallel()

	ws := strings.Repeat("ab", 16)

	got, err := SessionName(testOwner, ws)
	if err != nil || got != "billet-42-7-"+ws {
		t.Fatalf("SessionName = %q, %v", got, err)
	}

	long := agentauth.Owner{Org: 1234567890123456789, User: 1234567890123456789}

	got, err = SessionName(long, ws)
	if err != nil || len(got) != 64 || !strings.HasPrefix(got, "billet-1234567890123456789-1234567890123456789-") {
		t.Fatalf("SessionName = %q (%d), %v", got, len(got), err)
	}

	if _, err := SessionName(testOwner, "ABC"); err == nil {
		t.Error("a workspace id that is not one was accepted")
	}
}

type assumer struct {
	role, session, policy string
	duration              time.Duration
	expires               time.Time
	err                   error
}

func (a *assumer) AssumeRoleWithPolicy(_ context.Context, role, session, policy string, d time.Duration,
) (awssig.Credentials, time.Time, error) {
	a.role, a.session, a.policy, a.duration = role, session, policy, d

	return awssig.Credentials{AccessKeyID: "ASIAEXAMPLE", SecretAccessKey: "SECRET-DO-NOT-LEAK",
		SessionToken: "TOKEN-DO-NOT-LEAK"}, a.expires, a.err
}

func TestMintAsksForTheOneAccessPointForAnHour(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	sts := &assumer{expires: now.Add(time.Hour)}

	cred, err := Mint(t.Context(), sts, MintRequest{RoleARN: testRole, AccessPointARN: testAPARN,
		FileSystemARN: testFSARN, SessionName: "billet-42-7-abcdefgh", Now: now})
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}

	want, err := SessionPolicy(testFSARN, testAPARN, false)
	if err != nil {
		t.Fatal(err)
	}

	if sts.role != testRole || sts.session != "billet-42-7-abcdefgh" || sts.policy != want || sts.duration != time.Hour {
		t.Errorf("STS was asked %+v", sts)
	}

	if !cred.Expiration.Equal(now.Add(time.Hour)) || cred.Credentials.SessionToken != "TOKEN-DO-NOT-LEAK" {
		t.Errorf("the credential is not STS's: %s", cred)
	}
}

func TestMintRefusesAnAnswerThatIsNotThisRequests(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	req := MintRequest{RoleARN: testRole, AccessPointARN: testAPARN, FileSystemARN: testFSARN, SessionName: "s", Now: now}

	for name, sts := range map[string]*assumer{
		"dying before the renewal": {expires: now.Add(30 * time.Minute)},
		"longer than asked":        {expires: now.Add(3 * time.Hour)},
		"refused":                  {expires: now.Add(time.Hour), err: errors.New("AccessDenied")},
	} {
		if _, err := Mint(t.Context(), sts, req); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}

	for name, bad := range map[string]MintRequest{
		"no role":             {AccessPointARN: testAPARN, FileSystemARN: testFSARN, SessionName: "s"},
		"a file system's ARN": {RoleARN: testRole, AccessPointARN: testFSARN, FileSystemARN: testFSARN, SessionName: "s"},
		"a file system in another account": {RoleARN: testRole, AccessPointARN: testAPARN,
			FileSystemARN: strings.Replace(testFSARN, "123456789012", "210987654321", 1), SessionName: "s"},
		"a file system in another region": {RoleARN: testRole, AccessPointARN: testAPARN,
			FileSystemARN: strings.Replace(testFSARN, "us-west-2", "us-east-1", 1), SessionName: "s"},
		"a partition apart":       {RoleARN: strings.Replace(testRole, "arn:aws:", "arn:aws-cn:", 1), AccessPointARN: testAPARN, FileSystemARN: testFSARN, SessionName: "s"},
		"no session name":         {RoleARN: testRole, AccessPointARN: testAPARN, FileSystemARN: testFSARN},
		"a session name too long": {RoleARN: testRole, AccessPointARN: testAPARN, FileSystemARN: testFSARN, SessionName: strings.Repeat("s", 65)},
	} {
		sts := &assumer{expires: now.Add(time.Hour)}
		if _, err := Mint(t.Context(), sts, bad); err == nil {
			t.Errorf("%s: accepted", name)
		}

		if sts.role != "" {
			t.Errorf("%s: STS was asked", name)
		}
	}
}

// A CREDENTIAL RENDERS REDACTED on every path a log or an error could take.
func TestACredentialNeverRenders(t *testing.T) {
	t.Parallel()

	c := Credential{Credentials: &awssig.Credentials{AccessKeyID: "ASIAEXAMPLE", SecretAccessKey: "SECRET-DO-NOT-LEAK",
		SessionToken: "TOKEN-DO-NOT-LEAK"}, Expiration: time.Now()}

	var logged strings.Builder

	slog.New(slog.NewJSONHandler(&logged, nil)).Info("x", "c", c, "p", &c)

	js, err := json.Marshal(struct{ C Credential }{c})
	if err != nil {
		t.Fatal(err)
	}

	// THE VERBS FMT REFUSES turn every method off and print what they were given as it is,
	// so they are given through a variable format, which vet does not judge.
	var refused string
	for _, verb := range []string{"%p", "%t", "%d", "%w"} {
		refused += fmt.Sprintf(verb, c)
	}

	for _, out := range []string{c.String(), fmt.Sprintf("%v %+v %#v %s %q %x", c, c, c, c, c, c), refused,
		fmt.Sprintf("%v", struct{ C *Credential }{&c}),
		fmt.Sprintf("%+v", struct{ C Credential }{c}), string(js), logged.String()} {
		if strings.Contains(out, "SECRET-DO-NOT-LEAK") || strings.Contains(out, "TOKEN-DO-NOT-LEAK") {
			t.Errorf("a rendering carries the secret: %s", out)
		}
	}
}
