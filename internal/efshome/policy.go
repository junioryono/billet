package efshome

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
)

// A Denial is one statement the file system's policy must hold: Deny, to every
// principal, the actions named, on the file system, under exactly the condition named
// (none for an unconditional one).
type Denial struct {
	// Sid names the statement in billet's own policy and in what the judge says.
	Sid string
	// Why is what the denial keeps out, for an operator reading the refusal.
	Why string
	// Actions must each be covered by the statement's actions.
	Actions []string
	// Operator, Key and Value are the one condition the statement carries, or none
	// when Operator is empty.
	Operator string
	Key      string
	Value    string
}

// RequiredDenials are the five statements every homes file system's policy holds
// (#1176). Without a policy at all EFS admits any client that reaches a mount target,
// anonymous or not, so each of these is what keeps one owner's credential to its own
// access point (https://docs.aws.amazon.com/efs/latest/ug/iam-access-control-nfs-efs.html,
// read 2026-12-02).
var RequiredDenials = []Denial{
	{
		Sid: "BilletDenyWithoutTLS", Why: "a client not over TLS, which IAM authorization needs",
		Actions:  []string{"elasticfilesystem:*"},
		Operator: "Bool", Key: "aws:SecureTransport", Value: "false",
	},
	{
		Sid: "BilletDenyEndpoints", Why: "EFS Endpoints, a port-443 path from outside the VPC that IAM alone opens",
		Actions: []string{"elasticfilesystem-endpoint:*"},
	},
	{
		Sid: "BilletDenyRoot", Why: "root access, which would pass every owner's 0700",
		Actions: []string{"elasticfilesystem:ClientRootAccess"},
	},
	{
		Sid: "BilletDenyWithoutAccessPoint", Why: "a mount not through an access point, which forces no uid",
		Actions:  []string{"elasticfilesystem:ClientMount", "elasticfilesystem:ClientWrite"},
		Operator: "Null", Key: "elasticfilesystem:AccessPointArn", Value: "true",
	},
	{
		Sid: "BilletDenyOutsideMountTargets", Why: "a client not on a mount target",
		Actions: []string{"elasticfilesystem:ClientMount", "elasticfilesystem:ClientWrite",
			"elasticfilesystem:ClientRootAccess"},
		Operator: "Bool", Key: "elasticfilesystem:AccessedViaMountTarget", Value: "false",
	},
}

// policyVersion is IAM's policy language version.
const policyVersion = "2012-10-17"

// policyStatement is a statement as billet writes one.
type policyStatement struct {
	Sid       string                       `json:"Sid"`
	Effect    string                       `json:"Effect"`
	Principal any                          `json:"Principal,omitempty"`
	Action    []string                     `json:"Action"`
	Resource  string                       `json:"Resource"`
	Condition map[string]map[string]string `json:"Condition,omitempty"`
}

type policyDocument struct {
	Version   string            `json:"Version"`
	Statement []policyStatement `json:"Statement"`
}

// DenyOnlyPolicy is the file-system policy billet's Terraform module writes and its
// judge holds every file system to: RequiredDenials on fileSystemARN, and no Allow.
func DenyOnlyPolicy(fileSystemARN string) (string, error) {
	if !fileSystemARNRe.MatchString(fileSystemARN) {
		return "", errors.New("efshome: not a file system's ARN")
	}

	doc := policyDocument{Version: policyVersion}

	for _, d := range RequiredDenials {
		st := policyStatement{Sid: d.Sid, Effect: "Deny", Principal: map[string]string{"AWS": "*"},
			Action: slices.Clone(d.Actions), Resource: fileSystemARN}
		if d.Operator != "" {
			st.Condition = map[string]map[string]string{d.Operator: {d.Key: d.Value}}
		}

		doc.Statement = append(doc.Statement, st)
	}

	return encode(doc)
}

// SessionPolicy is the session policy a workspace's credential is minted under: it
// may mount and, unless readOnly, write the file system only through the one access
// point, so the role's own wider grant (every access point) never reaches the node.
// The check's credential is readOnly.
func SessionPolicy(fileSystemARN, accessPointARN string, readOnly bool) (string, error) {
	if !fileSystemARNRe.MatchString(fileSystemARN) {
		return "", errors.New("efshome: not a file system's ARN")
	}

	if !accessPointARNRe.MatchString(accessPointARN) {
		return "", errors.New("efshome: not an access point's ARN")
	}

	fs, ap := fileSystemARNRe.FindStringSubmatch(fileSystemARN), accessPointARNRe.FindStringSubmatch(accessPointARN)
	if fs[1] != ap[1] || fs[2] != ap[2] || fs[3] != ap[3] {
		return "", errors.New("efshome: the access point is not in the file system's partition, region and account")
	}

	actions := []string{"elasticfilesystem:ClientMount"}
	if !readOnly {
		actions = append(actions, "elasticfilesystem:ClientWrite")
	}

	return encode(policyDocument{Version: policyVersion, Statement: []policyStatement{{
		Sid: "BilletHome", Effect: "Allow", Action: actions, Resource: fileSystemARN,
		Condition: map[string]map[string]string{"StringEquals": {"elasticfilesystem:AccessPointArn": accessPointARN}},
	}}})
}

func encode(doc policyDocument) (string, error) {
	var b bytes.Buffer

	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)

	if err := enc.Encode(doc); err != nil {
		return "", fmt.Errorf("efshome: encode a policy: %w", err)
	}

	return strings.TrimSuffix(b.String(), "\n"), nil
}

// ErrNoPolicy is a file system with no policy of its own: EFS then admits any client
// that reaches a mount target, anonymous or not, so it is refused like a policy
// missing every denial.
var ErrNoPolicy = errors.New("efshome: the file system has no policy, so EFS admits any client that reaches " +
	"a mount target")

// judgedStatement is a statement as a policy AWS returns may write it: one value or a
// list where IAM allows either.
type judgedStatement struct {
	Sid          string                    `json:"Sid"`
	Effect       string                    `json:"Effect"`
	Principal    json.RawMessage           `json:"Principal"`
	NotPrincipal json.RawMessage           `json:"NotPrincipal"`
	Action       stringOrList              `json:"Action"`
	NotAction    stringOrList              `json:"NotAction"`
	Resource     stringOrList              `json:"Resource"`
	NotResource  stringOrList              `json:"NotResource"`
	Condition    map[string]map[string]any `json:"Condition"`
}

type stringOrList []string

func (s *stringOrList) UnmarshalJSON(b []byte) error {
	var one string
	if err := json.Unmarshal(b, &one); err == nil {
		*s = []string{one}

		return nil
	}

	var many []string
	if err := json.Unmarshal(b, &many); err != nil {
		return errors.New("a value that is neither a string nor a list of strings")
	}

	*s = many

	return nil
}

// JudgePolicy holds a file system's policy to billet's: every one of RequiredDenials
// present on fileSystemARN, and no statement that allows anything.
//
// A STATEMENT SATISFIES A DENIAL ONLY WHOLE: Deny, to every principal, with no
// NotPrincipal, NotAction or NotResource (each of which exempts something), actions
// covering every one the denial names, a resource covering the file system, and exactly
// the denial's condition, since a further condition narrows when it applies.
//
// NO ALLOW AT ALL. Access is granted by the client role's identity policy, scoped to an
// access point; an Allow here (to an account, or to everyone) would grant beside it,
// whatever the session policy said. Its words name each statement by its Sid and never
// quote a principal.
func JudgePolicy(policy, fileSystemARN string) error {
	if strings.TrimSpace(policy) == "" {
		return ErrNoPolicy
	}

	var doc struct {
		Statement json.RawMessage `json:"Statement"`
	}
	if err := json.Unmarshal([]byte(policy), &doc); err != nil {
		return errors.New("efshome: the file system's policy is not a policy document")
	}

	var statements []judgedStatement
	if err := json.Unmarshal(doc.Statement, &statements); err != nil {
		var one judgedStatement
		if err := json.Unmarshal(doc.Statement, &one); err != nil {
			return errors.New("efshome: the file system's policy has no statements billet can read")
		}

		statements = []judgedStatement{one}
	}

	var errs []error

	for i := range statements {
		st := &statements[i]
		if !strings.EqualFold(st.Effect, "Deny") {
			errs = append(errs, fmt.Errorf("efshome: statement %s allows, and a homes file system's policy only "+
				"denies: access is the client role's, through one access point", nameOf(st, i)))
		}
	}

	for _, d := range RequiredDenials {
		if !slices.ContainsFunc(statements, func(st judgedStatement) bool { return d.satisfiedBy(st, fileSystemARN) }) {
			errs = append(errs, fmt.Errorf("efshome: the policy does not deny %s (billet's %s: Deny %s to every "+
				"principal%s)", d.Why, d.Sid, strings.Join(d.Actions, ", "), d.conditionText()))
		}
	}

	return errors.Join(errs...)
}

func nameOf(st *judgedStatement, i int) string {
	if st.Sid != "" {
		return fmt.Sprintf("%q", st.Sid)
	}

	return fmt.Sprintf("%d", i+1)
}

func (d Denial) conditionText() string {
	if d.Operator == "" {
		return ", unconditionally"
	}

	return fmt.Sprintf(" when %s %s is %s", d.Operator, d.Key, d.Value)
}

// satisfiedBy reports whether st is d, whole.
func (d Denial) satisfiedBy(st judgedStatement, fileSystemARN string) bool {
	if !strings.EqualFold(st.Effect, "Deny") || len(st.NotPrincipal) > 0 || len(st.NotAction) > 0 ||
		len(st.NotResource) > 0 || !everyPrincipal(st.Principal) {
		return false
	}

	for _, want := range d.Actions {
		if !slices.ContainsFunc(st.Action, func(a string) bool { return actionCovers(a, want) }) {
			return false
		}
	}

	if !slices.ContainsFunc(st.Resource, func(r string) bool { return globMatch(r, fileSystemARN) }) {
		return false
	}

	return d.conditionIs(st.Condition)
}

// conditionIs reports whether cond is exactly d's one condition, or none for none.
func (d Denial) conditionIs(cond map[string]map[string]any) bool {
	if d.Operator == "" {
		return len(cond) == 0
	}

	if len(cond) != 1 {
		return false
	}

	keys, ok := cond[d.Operator]
	if !ok || len(keys) != 1 {
		return false
	}

	for key, value := range keys {
		if !strings.EqualFold(key, d.Key) {
			return false
		}

		return valueIs(value, d.Value)
	}

	return false
}

// valueIs reports whether a condition's value is want, written as a string, a boolean
// or a one-element list of either.
func valueIs(v any, want string) bool {
	switch v := v.(type) {
	case string:
		return strings.EqualFold(v, want)
	case bool:
		return strings.EqualFold(fmt.Sprint(v), want)
	case []any:
		return len(v) == 1 && valueIs(v[0], want)
	}

	return false
}

// everyPrincipal reports whether a principal is everyone: "*", or {"AWS": "*"} (or a
// list holding only it).
func everyPrincipal(raw json.RawMessage) bool {
	var star string
	if err := json.Unmarshal(raw, &star); err == nil {
		return star == "*"
	}

	var byKind map[string]stringOrList
	if err := json.Unmarshal(raw, &byKind); err != nil || len(byKind) != 1 {
		return false
	}

	aws, ok := byKind["AWS"]

	return ok && len(aws) == 1 && aws[0] == "*"
}

// actionCovers reports whether a statement's action pattern covers every action want
// names, case ignored as IAM ignores it.
//
// A PATTERN IS NEVER MATCHED AGAINST A PATTERN. want "elasticfilesystem:*" names every
// action of a service, and a glob matched against it as a string reads its '*' as one
// character: "elasticfilesystem:?" matched it, and denies only actions named by one
// letter. So a want with a wildcard is covered only by "*" or by itself; a concrete want
// is matched by the statement's glob.
func actionCovers(pattern, want string) bool {
	pattern, want = strings.ToLower(pattern), strings.ToLower(want)

	if strings.ContainsAny(want, "*?") {
		return pattern == "*" || pattern == want
	}

	return globMatch(pattern, want)
}

// globMatch reports whether IAM's pattern (`*` any run, `?` one character) matches s.
// path.Match is that grammar but for `/`, which IAM's `*` crosses, so every `/` in
// both is replaced by a byte neither holds before matching.
func globMatch(pattern, s string) bool {
	const slash = "\x00"

	if strings.Contains(pattern, slash) || strings.Contains(s, slash) || strings.ContainsAny(pattern, `[\`) {
		return pattern == s
	}

	ok, err := path.Match(strings.ReplaceAll(pattern, "/", slash), strings.ReplaceAll(s, "/", slash))

	return err == nil && ok
}
