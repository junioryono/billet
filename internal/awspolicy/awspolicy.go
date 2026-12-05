// Package awspolicy assembles the least-privilege IAM policy an ec2 billet node
// (or the AMI builder) needs, from the action constants each owning package
// declares.
//
// ONE GENERATOR, THREE CONSUMERS. `billet init iam` prints the policy for a
// deployment, a drift test pins the generator's output to a committed rendering,
// and the Terraform module consumes that same committed rendering. If the actions
// billet's code performs and the permissions its policy grants ever disagreed, a
// node would fail at runtime with a permission error that no config check could
// have caught — so the actions live beside the code that performs them
// (internal/provider/ec2, internal/store/ebss3) and this package is the only place
// that unions them into statements.
//
// THE OWNERSHIP BOUNDARY IS PER DEPLOYMENT WHEN THE OWNER IS KNOWN. Every
// destructive action is conditioned on billet's owner tag: on its exact VALUE
// (the deployment identity) when Inputs.Owner is set, or on mere PRESENCE when it
// is not. `billet init iam` reads the deployment id from the state directory and
// always sets it, so the policy it generates isolates ONE deployment from any
// other billet deployment sharing the AWS account — deployment A's role cannot
// terminate or delete deployment B's resources, because B's carry a different
// value. Presence remains the fallback for a caller that has no id yet, and is a
// sound boundary only when a single billet deployment runs in the account.
//
// The static value is safe because the id is stable and knowable at generation
// time; it needs no principal-tag on the role and so has no forgotten-tag footgun.
// Value-conditioning holds because a runtime role's CreateTags is restricted to
// create-time tagging (ec2:CreateAction) and a node never calls CreateTags on its
// own, so it can stamp an owner tag only on resources it is creating — and
// RunInstances also requires the request to carry the owner value where it can.
// The BUILDER's extra standalone CreateTags does not weaken that: it is scoped to
// image resources that already carry the per-build owner tag, so it can add a tag
// only to an AMI this builder made. Creates require the
// owner (by value) in the request; deletes, attach/detach and terminate require it
// on the resource; CreateSnapshot additionally requires the SOURCE volume to carry
// it, so a foreign volume cannot be copied into a billet-tagged snapshot.
// RunInstances is split by the resource types it authorizes (launchStatements): its
// instance and volumes need the owner in the request, its subnets and security
// groups are the node's own when the caller names them, and the rest stays
// unconditioned. The describes are not resource-scopable and stay on "*".
//
// THE TAG BOUNDARY IS DESTRUCTIVE INTEGRITY; CONFIDENTIALITY NEEDS THE KEY. Tag
// conditions stop one deployment terminating, deleting or wedging another's
// resources. ec2:CreateVolume from a snapshot authorizes the PARENT SNAPSHOT as
// well as the volume it creates — this file used to say the opposite, and the
// first real clone under the policy was refused for it (see
// BilletCacheCloneSource) — so the source is scoped by its owner tag in a
// statement of its own, which stops a role cloning a snapshot that carries no
// billet owner tag. It does not stop a role cloning ANOTHER billet deployment's
// snapshot in account-wide mode, where the condition is tag presence rather than
// value, and a tag is not a secret in any mode. A PER-DEPLOYMENT KMS KEY is
// what closes that read boundary: with Cache.KMSKeyARN set, every volume and
// snapshot is encrypted under the deployment's own key, and the policy's KMS
// statements are scoped to exactly that key — creating a volume from a FOREIGN
// deployment's snapshot then fails at the KMS grant EBS needs, before any data
// moves. Measured with iam:SimulateCustomPolicy against the generated policy:
// every KMS action on the deployment's own key through EBS (kms:ViaService) is
// allowed; every KMS action on another deployment's key is implicitly denied; a
// DIRECT KMS call (no ViaService) is denied even on the deployment's own key;
// and a grant not destined for an AWS service is denied. The boundary therefore
// holds exactly when each deployment has its OWN key — the terraform module's
// enable_kms mints one per module instance — and silently reopens if two
// deployments share a key, which nothing at policy level can detect. The
// protection is also STRICTLY OPT-IN PER DEPLOYMENT: a deployment that sets no
// key encrypts under the ACCOUNT's default EBS key — the AWS-managed aws/ebs
// unless the account configured another — and aws/ebs authorizes ANY principal
// in the account through EC2 without a kms: statement, so its snapshots stay
// readable no matter what keys the other deployments use (a shared customer
// default key is no better: shared is not per-deployment). Setting a key
// protects the deployment that sets it, not its neighbours — and only the
// snapshots created AFTER it was set: earlier ones remain under the old key
// and stay readable until re-snapshotted or evicted. The simulation proves the
// IDENTITY-policy decisions; that is decisive for keys whose own key policy
// delegates to IAM (the terraform module's default-policy keys do), while a
// key whose policy or grants admit foreign roles reopens the boundary on the
// key side, which no identity policy can see.
//
// A LAUNCH MAY NOT ATTACH A SNAPSHOT BILLET DOES NOT OWN — this deployment's, in
// per-deployment mode; any billet-owned one in account-wide mode, which is the
// same weaker boundary every other condition here falls back to without an id.
// RunInstances authorizes every snapshot a block-device mapping names, and the
// snapshot is among the resource types the launch grant leaves unconditioned, so
// without a bound the grant lets a node role launch an instance with ANY snapshot in the
// account attached and read it — in a shared account that is the control plane's
// own ledger snapshots, a volume holding the deployment identity and the node-wire
// CA key. The other two routes to a foreign snapshot are already closed by tag
// conditions (BilletCacheCloneSource on CreateVolume, BilletCacheAttach); this one
// is closed by an explicit DENY, the shape measured against EC2 itself below.
//
// MEASURED WITH iam:SimulateCustomPolicy, 2026-09-04, both modes and both
// directions each. Per-deployment (StringNotEquals on the owner value): a snapshot
// with no owner tag is an explicitDeny, one carrying ANOTHER deployment's owner is
// an explicitDeny, one carrying this deployment's own is allowed, and a plain
// launch (instance + image) is allowed. Account-wide (Null true, the tag absent):
// an untagged snapshot is an explicitDeny and a tagged one is allowed. The
// per-deployment case needs no second statement for the untagged snapshot, which
// is a property of IAM rather than of this document: a NEGATED operator evaluates
// true when the key is absent from the request context, so one StringNotEquals
// catches both the foreign owner and the missing tag.
//
// THE ACCOUNT FIELD IS A WILDCARD, NOT EMPTY, AND THE DIFFERENCE IS THE WHOLE
// GUARD. An EBS snapshot ARN is documented account-less and BilletCacheCloneSource
// matches exactly that shape — but a Deny must match every spelling the resource
// could take, and measured on the same day, `arn:aws:ec2:*::snapshot/*` answers
// ALLOWED for `arn:aws:ec2:us-west-2:<account>:snapshot/snap-…` while
// `arn:aws:ec2:*:*:snapshot/*` denies both. So this statement takes the wildcard,
// the same shape BilletCacheSnapshotCreate and BilletAMIBuilderImage already use.
//
// NOTHING BILLET SENDS IS DENIED BY IT: billet's own RunInstances names no
// snapshot (setBlockDevices writes DeleteOnTermination and VolumeSize, never a
// SnapshotId) and a cache clone goes through CreateVolume, which is a different
// action.
//
// ASKED OF EC2 ITSELF, 2026-09-04, three RunInstances --dry-run calls under a
// throwaway role holding exactly the rendering below, against the account's real
// control-plane ledger snapshot (untagged) and the AMI billet boots:
//
//	this policy, billet's own launch shape        DryRunOperation
//	this policy, that snapshot in a mapping       UnauthorizedOperation, explicit deny
//	the PREVIOUS policy, the same mapping         DryRunOperation
//
// The third line is what the guard is for: before this statement EC2 AUTHORIZED
// that request, and what it attaches is a volume holding the deployment identity
// and the CA key, to a machine that runs somebody's workflow. (A dry run answers
// the authorization question and no other, which is the question here; it says
// nothing about capacity.) The first line says billet's own launch is untouched,
// and it answers the AMI question a simulation cannot reach: that launch was
// allowed although the AMI's own backing snapshot is untagged, so the AMI's
// backing snapshot was not evaluated while a snapshot the mapping NAMES was. That
// is measured for the image the acceptance lane boots and the request billet
// sends, which is the case that matters — and if AWS ever changed it, the failure
// is a refused launch rather than a widened grant, which is the direction this
// package chooses everywhere. EC2's own refusal also names the resource it
// evaluated, `arn:aws:ec2:us-west-2::snapshot/snap-…` — account-less, as the
// section above says, which the wildcard account matches and would keep matching
// if that spelling ever changed.
//
// WHAT IT DOES NOT CLOSE, in account-wide mode, is another billet deployment's
// TAGGED snapshot — the same limitation BilletCacheCloneSource states one section
// up, for the same reason (presence is all a policy with no deployment id can
// ask), and closed by the same thing: a per-deployment KMS key.
//
// THE BUILDER IS SCOPED SEPARATELY. `billet ami build` tags its builder instance
// with a per-build owner (ec2.BuilderOwner), which carries the deployment id in
// value mode and not in account-wide mode, so the --builder statements match
// ec2.BuilderOwnerPattern by StringLike and carry their own Terminate — the
// runtime Terminate is scoped to the deployment's exact owner value and would
// not reach a builder.
// The snapshot deny above gets NO builder exemption, which is deliberate in both
// directions: a build launches from a base image and from the image it just made,
// and neither names a snapshot, so an exemption would authorize nothing it needs —
// and with the CreateImage request billet sends today it could not help anyway,
// because that request tags only the image, so a builder's own backing snapshots
// carry no owner tag for an exemption to match.
//
// VALIDATED AGAINST A LIVE AWS ACCOUNT with iam:SimulateCustomPolicy in both
// modes: every action billet performs is allowed for its own tagged resources with
// the right context; every boundary denies the foreign or wrong-context case; and
// with a value condition a DIFFERENT deployment's owner-tagged instance is denied,
// where under presence it was allowed. Access Analyzer reports the document clean.
// Re-run the simulation after changing a condition; see the drift goldens.
//
// THE THREE GRANTS THE VERIFICATION ADDED ARE SIMULATED TOO, on 2026-08-29, both
// directions each. Tagging on CreateImage: allowed with the grant, implicitDeny
// without it, and RunInstances tagging still allowed either way, so the
// difference is that one CreateAction rather than a broken policy.
// ec2:GetConsoleOutput on an instance carrying the builder prefix: allowed, and
// implicitDeny for a foreign owner. The standalone ec2:CreateTags on an image:
// the same pair. Re-run all of them after changing a condition.
//
// The policy is CAPABILITY-SCOPED: a compute-only node gets the runtime
// statements alone, and each of cache, spot, a builder, an instance profile and a
// KMS key adds exactly the statements it needs, scoped to the resource it names.
package awspolicy

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/junioryono/billet/internal/archivestore"
	"github.com/junioryono/billet/internal/awskms"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/contextstore"
	"github.com/junioryono/billet/internal/provider/codebuild"
	"github.com/junioryono/billet/internal/provider/ec2"
	"github.com/junioryono/billet/internal/store/ebss3"
)

// Policy is an AWS IAM policy document.
type Policy struct {
	Version   string      `json:"Version"`
	Statement []Statement `json:"Statement"`
}

// Statement is one rule. Every statement here is an Allow but one — the snapshot
// boundary the package comment describes, which is a Deny because the launch
// grant's resource types other than the four it scopes stay unconditioned.
// Condition is omitted when empty so an unconditioned statement does not render an
// empty object. Exactly one of Resource and NotResource is set, and NotResource
// only on the launch grant.
type Statement struct {
	Sid         string         `json:"Sid"`
	Effect      string         `json:"Effect"`
	Action      []string       `json:"Action"`
	Resource    []string       `json:"Resource,omitempty"`
	NotResource []string       `json:"NotResource,omitempty"`
	Condition   map[string]any `json:"Condition,omitempty"`
}

// Cache describes the cache storage a node's policy must permit.
type Cache struct {
	// Bucket holds the S3 pointer/lease/fencing state; Prefix isolates one
	// deployment inside it. Both name the S3 resources the statement scopes to,
	// and the prefix must be a literal — a `*` or `?` in it would widen the IAM
	// grant to sibling prefixes.
	Bucket string
	Prefix string
	// KMSKeyARN, when set, is the customer-managed key the cache's EBS volumes are
	// encrypted with. It must be a full key ARN, not an alias or bare id: IAM
	// resource scoping needs an ARN, and a bare `*` would grant every key.
	KMSKeyARN string
}

// Backup describes the archive store a control plane's policy must permit.
//
// THERE IS NO DELETE IN IT, AND THAT IS THE DESIGN RATHER THAN AN OVERSIGHT.
// billet never issues one — internal/archivestore has no delete at all — so
// granting the permission would leave the one host that holds the GitHub App
// private key and the node-wire CA able to destroy the off-site copies whose
// whole purpose is surviving the loss of that host. Retention belongs to the
// bucket: versioning and a lifecycle rule, which the Terraform module sets.
type Backup struct {
	// Bucket holds this deployment's archives; Prefix isolates it inside one.
	// Both land in an IAM Resource ARN, so both must be literal — a `*` widens
	// the grant to every sibling prefix, and every sibling prefix is another
	// deployment's App key.
	Bucket string
	Prefix string
	// KMSKeyARN, when set, is the customer-managed key the bucket encrypts with.
	// A full key ARN, not an alias or a bare id: IAM resource scoping needs one,
	// and a bare `*` would grant every key in the account.
	KMSKeyARN string
}

// BrowserContexts describes the bucket a control plane keeps browser contexts' sealed
// versions in (#1023).
//
// A DELETE IS GRANTED, unlike Backup's: removing a deleted context's versions and a
// superseded one is the store's own work. What makes a deleted context unopenable is
// its shredded data key, which lives in the ledger and is reached by no grant here.
type BrowserContexts struct {
	// Bucket and Prefix land in an IAM Resource ARN, so both must be literal.
	Bucket string
	Prefix string
	// Region is the bucket's, which a customer-managed key's ARN and its kms:ViaService
	// condition name; empty is the policy's own region.
	Region string
	// KMSKeyARN, when set, is the customer-managed key the bucket encrypts with.
	KMSKeyARN string
}

// Payload describes the bucket `billet ami build` stages its shared installers
// in, when they are too large for EC2's user-data limit to carry.
//
// THE GRANT IS SCOPED BY OBJECT NAME, NOT BY PREFIX, and that is stricter than a
// prefix would be. billet writes `billet-payload-<digest>-<nonce>.tar.gz` at the
// bucket root and refuses a key containing a slash, so the resource can name
// exactly the objects billet creates — an operator may keep anything else in the
// same bucket and this role cannot read, replace or delete it.
type Payload struct {
	// Bucket is where the archive is staged. It lands in an IAM Resource ARN, so
	// it must be literal: a `*` here would reach every bucket whose name shares
	// the prefix.
	Bucket string
}

// Identity describes what a CONTROL PLANE needs to reach this deployment's
// identity material in Parameter Store.
//
// THE MOST SENSITIVE GRANT BILLET GENERATES, and the prefix is the whole of the
// boundary. What lives under it is the GitHub App private key — which can mint
// tokens for an entire organization and which GitHub issues exactly once — and
// the node-wire certificate authority, which decides who may connect to this
// control plane. A `*` in the prefix reaches every sibling, and every sibling is
// another deployment's.
//
// THERE IS NO DELETE, deliberately, and for the reason `backup` states one level
// over: the credential on a host that also holds these must not be able to
// destroy them. Removing a parameter is a console or CLI action an operator takes
// knowing what it is.
type Identity struct {
	// Prefix is the Parameter Store path this deployment's identity lives under.
	// It lands in an IAM Resource ARN, so it must be literal.
	Prefix string
	// KMSKeyARN, when set, is the customer-managed key the SecureStrings are
	// encrypted with. A full key ARN, not an alias or a bare id.
	KMSKeyARN string
}

// CodeBuild describes what a codebuild NODE's role must permit.
//
// THE PROJECT IS THE OWNERSHIP BOUNDARY HERE, and that is forced rather than
// chosen: a CodeBuild build cannot be tagged — tags exist on projects and report
// groups, and StartBuild has no field that becomes one — so the
// `aws:ResourceTag/sh.billet.owner` condition every ec2 statement carries has no
// equivalent. What replaces it is scoping the build actions to exactly one project
// ARN, which is why that project must be billet's alone: StartBuild and StopBuild
// on a shared project is a way for billet to stop somebody else's build.
type CodeBuild struct {
	// ProjectARN is the one project this node may start and stop builds in. A full
	// ARN and a literal — a `*` in it would widen the grant to every project in the
	// account, which is the boundary this is.
	ProjectARN string
	// FleetARN, when set, is the reserved-capacity fleet the node describes for
	// `billet check`. Read-only; nothing here creates or changes a fleet.
	FleetARN string
	// ParameterPath is the Parameter Store path prefix the single-use runner
	// registration is written under, without a trailing slash. A literal, for the
	// reason a cache prefix is: it lands in an IAM Resource ARN, and on a shared
	// account the sibling paths a wildcard admits are other deployments'
	// registrations.
	ParameterPath string
	// KMSKeyARN, when set, is the customer-managed key those SecureString
	// parameters are encrypted with. A full key ARN, not an alias or bare id.
	KMSKeyARN string
}

// CodeBuildRole describes what the BUILD's own service role must permit.
//
// IT STARTS NOTHING AND DELETES NOTHING. This role runs inside the compute that
// executes a workflow, so every permission it holds is a permission that workflow
// holds: it reads the one parameter carrying its own registration, and writes its
// own logs. `ssm:DeleteParameter` is deliberately absent — cleanup is the node's job
// — and so is every codebuild action, because a role that could start a build, from
// inside a build, is how a job launches runners billet never escrowed capacity for.
type CodeBuildRole struct {
	// ParameterPath is the same prefix the node writes under, so the build can read
	// the registration staged for it and nothing else.
	ParameterPath string
	// KMSKeyARN, when set, is the key it needs kms:Decrypt on.
	KMSKeyARN string
	// LogGroupARN, when set, scopes the log grant to one group. Empty leaves logs
	// on "*", which is what CodeBuild's own default log group requires.
	LogGroupARN string
}

// CodeBuildSweep describes what the CONTROL PLANE must permit in order to remove
// the staged runner registrations a dead codebuild node never reaped.
//
// A THIRD PRINCIPAL BESIDE THE NODE AND THE BUILD, and the narrowest. It lists the
// names under one path and deletes the ones the LEDGER has proved dead: no
// GetParameter (it never reads a registration), no PutParameter (it stages none),
// no KMS (a listing that asks for no decryption calls no key), and nothing from
// codebuild at all. It is rendered separately so that reads at a glance.
//
// THE MISSING KMS ACTION DOES NOT, ON ITS OWN, KEEP A REGISTRATION OUT OF THIS
// PRINCIPAL. Measured under a real role holding exactly this statement: a listing
// that asked for decryption received plaintext, because the account's aws/ssm key
// authorises any principal reaching it through Parameter Store. What keeps the
// value out is billet's request never asking (codebuild.RegistrationSweeper), and a
// customer-managed key is what makes this grant decisive as well — measured: under
// one, the same role's decrypting listing was refused kms:Decrypt while its delete
// still succeeded.
type CodeBuildSweep struct {
	// ParameterPath is the prefix the node stages registrations under, without a
	// trailing slash. A literal, because it lands in an IAM Resource ARN.
	ParameterPath string
	// Account is the AWS account the parameters live in. Required because a
	// parameter ARN names one and this rendering has no other ARN to take it from.
	Account string
}

// Pool is the AWS bare-metal pool a control plane orders from: where its hosts are
// launched and from which images. Every id lands in a Resource ARN, so each is checked
// against its shape before it does.
type Pool struct {
	// Region is server.pool.aws_metal.region, which the image ARNs are in.
	Region string
	// SubnetID and SecurityGroupIDs are where a pool host is launched, bare ids.
	SubnetID         string
	SecurityGroupIDs []string
	// Images are the AMIs the pool's shapes launch, bare ids.
	Images []string
	// InstanceProfileRoleARN, when set, is the role inside the hosts' instance
	// profile, which a launch passes.
	InstanceProfileRoleARN string
	// KMSKeyARNs are the customer-managed keys the hosts' volumes are encrypted under
	// (each image's, or the account's EBS default), which EBS uses on the launching
	// principal's behalf. The AWS-managed aws/ebs key needs no grant.
	KMSKeyARNs []string
}

// Network names the subnets and security groups an ec2 node launches into. When
// set, the launch grant reaches exactly these and no other subnet or group in the
// account.
type Network struct {
	// SubnetIDs are the subnets launches go to: node.ec2.subnet_id, and a
	// builder's own when it has one. Bare ids, `subnet-` then hex.
	SubnetIDs []string
	// SecurityGroupIDs are every group a launch may attach: the trusted and the
	// untrusted groups, and a builder's own. Bare ids, `sg-` then hex.
	SecurityGroupIDs []string
}

// Inputs is the deployment a policy is built for. The zero value yields the
// runtime-only policy a compute-only node needs.
type Inputs struct {
	// Owner is the deployment identity (`billet init iam` reads it from the state
	// directory). When set, every ownership condition matches this exact value, so
	// the policy isolates ONE deployment from any other billet deployment sharing
	// the account. When empty the conditions fall back to tag PRESENCE, a boundary
	// sound only for a single billet deployment per account.
	Owner string
	// Partition is the AWS partition ("aws", "aws-cn", "aws-us-gov") the ARNs are
	// built in. Empty defaults to "aws".
	Partition string
	// DNSSuffix overrides the endpoint DNS suffix used in the kms:ViaService and
	// iam:PassRole service conditions. Empty derives it from Partition (amazonaws.com,
	// or amazonaws.com.cn for aws-cn). It exists so the Terraform module's committed
	// rendering can carry a substitutable sentinel independent of the region sentinel
	// — a real deployment never sets it and takes the partition's own suffix.
	DNSSuffix string
	// Region scopes the KMS kms:ViaService condition to this region's EC2 service.
	// Required when Cache.KMSKeyARN is set.
	Region string
	// Network, when non-nil, scopes the launch grant to these subnets and security
	// groups. Nil leaves both unscoped, which is what the terraform module's
	// committed rendering carries, because it names no ids (an operator who wants
	// the scoped document passes `billet init iam` output as iam_policy_json).
	// `billet init iam` always sets it from the node's config.
	Network *Network
	// Cache, when non-nil, adds the sticky-disk cache statements.
	Cache *Cache
	// SelfAttach adds what a Firecracker node on EC2 needs to attach its cache volumes
	// to its own instance (ADR-030): the instance half of AttachVolume and
	// DetachVolume, on an instance carrying this deployment's pool-owner tag, which
	// every pool host and no job instance carries, or its node-owner tag, which an
	// operator puts on a node's own instance that is no pool host (#1030). The volume
	// half is the cache's own attach statement. It needs Cache.
	SelfAttach bool
	// CodeBuild, when non-nil, adds the statements a codebuild NODE needs.
	//
	// A DIFFERENT PRINCIPAL FROM THE BUILD ITSELF, and that split is the whole
	// reason there are two structs. This one starts and stops builds and stages the
	// single-use runner registration; CodeBuildRole below is what runs INSIDE the
	// compute that executes somebody's job, and it may only read one parameter and
	// write logs. One role carrying both is the NoCompute mistake wearing different
	// clothes — a role that could start builds, running inside a build, is a way for
	// a job to launch runners billet never escrowed capacity for.
	CodeBuild *CodeBuild
	// CodeBuildRole, when non-nil, renders the BUILD's own service role. It
	// describes a different principal from everything else here.
	CodeBuildRole *CodeBuildRole
	// CodeBuildSweep, when non-nil, adds the statement the CONTROL PLANE needs to
	// sweep staged registrations under one path. A third principal again: it is
	// what `billet server` runs as, never the node and never the build.
	CodeBuildSweep *CodeBuildSweep
	// Backup, when non-nil, adds the archive-store statements the CONTROL PLANE
	// needs. On the recommended AWS topology the root module passes fleet-ec2's
	// instance profile to the co-located controller, so one role carries both;
	// a standalone controller gets a policy with this and nothing else.
	Backup *Backup
	// BrowserContexts, when non-nil, adds the statements the CONTROL PLANE needs to keep
	// an application's browser contexts in their bucket (#1023): only a controller seals
	// and keeps a version, and a node holds none.
	BrowserContexts *BrowserContexts
	// Homes, when non-nil, adds the statements the CONTROL PLANE needs to make and prove
	// workspace owners' homes on EFS and mint each one's credential (#1176, #1177): only a
	// controller holds them, and a node holds only the credential it is handed.
	Homes *Homes
	// Identity, when non-nil, adds the statements a CONTROL PLANE needs to read
	// and publish this deployment's identity material. Only a controller ever gets
	// these: a node holds no App key and no certificate authority.
	Identity *Identity
	// Pool, when non-nil, adds what the CONTROL PLANE's pool scaler needs to order,
	// read and release server.pool.aws_metal's hosts (ADR-030). A principal of its
	// own again: the controller orders hosts, and a node never does.
	Pool *Pool
	// Sealing, when non-nil, adds the use of the AWS KMS keys a CONTROL PLANE's sealing
	// keys are held in (#1024). Only a controller seals: a node holds no sealing key.
	Sealing *Sealing
	// SpotQueueARN, when set, adds the interruption-queue statement scoped to it.
	SpotQueueARN string
	// InstanceProfileRoleARN, when set, adds an iam:PassRole scoped to that role.
	// It must be the ROLE ARN, not an instance-profile name.
	InstanceProfileRoleARN string
	// Builder adds the ec2:CreateImage the AMI builder needs.
	Builder bool
	// Payload, when non-nil, adds the S3 statements `billet ami build
	// --payload-bucket` needs to stage the shared installers. It is meaningful
	// only for a BUILDER and is refused without one: nothing else billet does
	// touches that bucket, so granting it to a plain node role would widen the
	// role every job's instance is launched by for a command it never runs.
	Payload *Payload
	// NoCompute omits the runtime statements entirely, for a principal that
	// launches nothing.
	//
	// A CONTROL PLANE IS SUCH A PRINCIPAL, and this exists because the first
	// version of the backup policy did not have it: a standalone controller that
	// only puts archives in a bucket came out holding ec2:RunInstances and
	// ec2:TerminateInstances, on the one host in the deployment that also holds
	// the GitHub App private key. The zero value keeps meaning "the runtime-only
	// node policy", so nothing that does not ask for this changes.
	NoCompute bool
}

const policyVersion = "2012-10-17"

// PartitionForRegion returns the AWS partition an ARN in region belongs to. The
// commercial partition is "aws"; China and GovCloud are separate partitions whose
// ARNs would be malformed under "aws".
func PartitionForRegion(region string) string {
	switch {
	case strings.HasPrefix(region, "cn-"):
		return "aws-cn"
	case strings.HasPrefix(region, "us-gov-"):
		return "aws-us-gov"
	default:
		return "aws"
	}
}

// dnsSuffix is the endpoint DNS suffix for a partition, which the kms:ViaService
// and iam:PassedToService service names are built from. China's is
// amazonaws.com.cn, and a policy that hard-coded amazonaws.com would DENY a China
// node's KMS and PassRole operations.
func dnsSuffix(partition string) string {
	if partition == "aws-cn" {
		return "amazonaws.com.cn"
	}

	return "amazonaws.com"
}

// Build assembles the policy for these inputs, or reports why it cannot.
func (in Inputs) Build() (Policy, error) {
	partition := in.Partition
	if partition == "" {
		partition = "aws"
	}

	// THE PARTITION LANDS IN EVERY ARN, and in the launch grant's NotResource it
	// decides what is excluded: one carrying a `:` or a `*` would exclude an ARN no
	// resource has, and the unconditioned grant would then reach the instance and
	// the network the other two statements scope. Letters and hyphens are every
	// partition AWS has and the terraform module's sentinel.
	if !partitionPattern.MatchString(partition) {
		return Policy{}, fmt.Errorf("awspolicy: %q is not a partition (letters and hyphens, "+
			"such as aws, aws-cn or aws-us-gov)", partition)
	}

	suffix := in.DNSSuffix
	if suffix == "" {
		suffix = dnsSuffix(partition)
	}

	if in.InstanceProfileRoleARN != "" {
		if err := requireARN(in.InstanceProfileRoleARN, "iam", "role/", partition, ""); err != nil {
			return Policy{}, fmt.Errorf("instance profile role: %w", err)
		}
	}
	if in.SpotQueueARN != "" {
		// in.Region, when set, must match: a queue ARN in the wrong region grants a
		// permission the node's ReceiveMessage never uses, and denies the one it does.
		if err := requireARN(in.SpotQueueARN, "sqs", "", partition, in.Region); err != nil {
			return Policy{}, fmt.Errorf("spot queue: %w", err)
		}
	}

	if in.Network != nil {
		if in.NoCompute {
			return Policy{}, errors.New("awspolicy: a launch network is only meaningful for a " +
				"principal that launches; this one is NoCompute")
		}

		if err := in.Network.check(); err != nil {
			return Policy{}, err
		}
	}

	p := Policy{Version: policyVersion}

	ownerResource := ownerTagCondition("aws:ResourceTag/"+ec2.OwnerTagKey, in.Owner)

	if !in.NoCompute {
		p.Statement = append(p.Statement,
			// The describes cannot be resource-scoped.
			Statement{
				Sid: "BilletRuntimeRead", Effect: "Allow",
				Action: ec2.RuntimeDescribeIAMActions(), Resource: []string{"*"},
			},
		)
		p.Statement = append(p.Statement, launchStatements(partition, in)...)
		p.Statement = append(p.Statement,
			// AND THE ONE THING THAT LAUNCH MAY NOT ATTACH: a snapshot this deployment
			// does not own. RunInstances authorizes every snapshot a block-device
			// mapping names, so the launch grant's unconditioned half is also a read of
			// any snapshot in the account — the ledger's among them. The boundary stays
			// a Deny beside it rather than a scoped Allow, because that is what was
			// measured against EC2 itself, including that the AMI's own backing snapshot
			// is not evaluated. See the package comment for the simulation and for why
			// billet's own launches, which name no snapshot, are unaffected.
			Statement{
				Sid: "BilletRuntimeDenyForeignSnapshot", Effect: "Deny",
				Action:    ec2.RuntimeLaunchIAMActions(),
				Resource:  []string{"arn:" + partition + ":ec2:*:*:snapshot/*"},
				Condition: foreignOwnerCondition("aws:ResourceTag/"+ec2.OwnerTagKey, in.Owner),
			},
			// Tagging only as part of a create, AND — in per-deployment mode — only with
			// this deployment's own owner value. Without the value condition a role could
			// RunInstances tagging the instance with ANOTHER deployment's owner id, which
			// lands forged compute in that deployment's owner-filtered inventory and
			// wedges its reconciliation. Requiring the request tag to equal this
			// deployment (or the builder prefix when --builder, since the builder tags its
			// own instances) fails such a launch at CreateTags, which fails the whole
			// RunInstances. billet always sets the owner tag on the instance and volume it
			// creates, so its own launches keep working.
			Statement{
				Sid: "BilletRuntimeTag", Effect: "Allow",
				Action: ec2.RuntimeTagIAMActions(), Resource: []string{"*"},
				Condition: createTagCondition(in.Owner, in.Builder),
			},
			// Terminate only what carries billet's owner tag.
			Statement{
				Sid: "BilletRuntimeTerminate", Effect: "Allow",
				Action: ec2.RuntimeTerminateIAMActions(), Resource: []string{"*"},
				Condition: ownerResource,
			},
		)
	}

	if in.Cache != nil {
		stmts, err := cacheStatements(partition, suffix, in.Region, in.Owner, *in.Cache)
		if err != nil {
			return Policy{}, err
		}

		p.Statement = append(p.Statement, stmts...)
	}

	if in.SelfAttach {
		if in.Cache == nil {
			return Policy{}, errors.New("awspolicy: a node attaches cache volumes to its own instance " +
				"only for a cache; this policy has none")
		}

		// THE VOLUME HALF ONLY, from the cache's attach statement. On "*" it would also
		// allow any instance carrying billet's owner tag, an ec2 node's job among them, and
		// a narrower Allow beside it constrains nothing: the instance is this statement's.
		for i := range p.Statement {
			if p.Statement[i].Sid == "BilletCacheAttach" {
				p.Statement[i].Resource = []string{"arn:" + partition + ":ec2:*:*:volume/*"}
			}
		}

		// THE INSTANCE HALF. AttachVolume and DetachVolume authorize the volume and the
		// instance each, and the cache's attach statement scopes the volume by billet's
		// owner tag, which a pool host does not carry: it is launched with the pool's.
		p.Statement = append(p.Statement, Statement{
			Sid: "BilletCacheSelfAttach", Effect: "Allow",
			Action:    ebss3.SelfAttachIAMActions(),
			Resource:  []string{"arn:" + partition + ":ec2:*:*:instance/*"},
			Condition: ownerTagCondition("aws:ResourceTag/"+ec2.PoolOwnerTagKey, in.Owner),
		})

		// OR A NODE'S OWN INSTANCE THAT IS NO POOL HOST (#1030): a configured Firecracker
		// node on EC2, metal or nested, which its operator tags with the node-owner tag.
		// A statement of its own, because two keys in one condition must both hold.
		p.Statement = append(p.Statement, Statement{
			Sid: "BilletCacheSelfAttachNode", Effect: "Allow",
			Action:    ebss3.SelfAttachIAMActions(),
			Resource:  []string{"arn:" + partition + ":ec2:*:*:instance/*"},
			Condition: ownerTagCondition("aws:ResourceTag/"+ec2.NodeOwnerTagKey, in.Owner),
		})

		// AND THE TAGS A CREATE CARRIES, which EC2 authorizes as ec2:CreateTags of its
		// own. An ec2 node's runtime statement grants that; a metal node's role launches
		// nothing and has none, and its first CreateVolume was refused UnauthorizedOperation
		// under exactly this policy without this statement (2026-11-09). Only the two
		// creates the store makes, only on the volumes and snapshots they make, and only
		// with this deployment's owner tag.
		if in.NoCompute {
			tags := createTagConditionFor(in.Owner, false, []string{"CreateVolume", "CreateSnapshot"})
			p.Statement = append(p.Statement, Statement{
				Sid: "BilletCacheTag", Effect: "Allow",
				Action: ec2.RuntimeTagIAMActions(),
				Resource: []string{"arn:" + partition + ":ec2:*:*:volume/*",
					"arn:" + partition + ":ec2:*::snapshot/*"},
				Condition: tags,
			})
		}
	}

	if in.CodeBuild != nil {
		stmts, err := codeBuildStatements(partition, suffix, in.Region, *in.CodeBuild)
		if err != nil {
			return Policy{}, err
		}

		p.Statement = append(p.Statement, stmts...)
	}

	if in.CodeBuildRole != nil {
		stmts, err := codeBuildRoleStatements(partition, suffix, in.Region, *in.CodeBuildRole)
		if err != nil {
			return Policy{}, err
		}

		p.Statement = append(p.Statement, stmts...)
	}

	if in.CodeBuildSweep != nil {
		stmt, err := codeBuildSweepStatement(partition, in.Region, *in.CodeBuildSweep)
		if err != nil {
			return Policy{}, err
		}

		p.Statement = append(p.Statement, stmt)
	}

	if in.Identity != nil {
		stmts, err := identityStatements(partition, suffix, in.Region, *in.Identity)
		if err != nil {
			return Policy{}, err
		}

		p.Statement = append(p.Statement, stmts...)
	}

	if in.Sealing != nil {
		stmt, err := sealingStatement(partition, *in.Sealing)
		if err != nil {
			return Policy{}, err
		}

		p.Statement = append(p.Statement, stmt)
	}

	if in.Pool != nil {
		stmts, err := poolStatements(partition, suffix, in.Owner, *in.Pool)
		if err != nil {
			return Policy{}, err
		}

		p.Statement = append(p.Statement, stmts...)
	}

	if in.Backup != nil {
		stmts, err := backupStatements(partition, suffix, in.Region, *in.Backup)
		if err != nil {
			return Policy{}, err
		}

		p.Statement = append(p.Statement, stmts...)
	}

	if in.BrowserContexts != nil {
		stmts, err := browserContextStatements(partition, suffix, in.Region, in.Owner, *in.BrowserContexts)
		if err != nil {
			return Policy{}, err
		}

		p.Statement = append(p.Statement, stmts...)
	}

	if in.Homes != nil {
		stmts, err := homesStatements(partition, *in.Homes)
		if err != nil {
			return Policy{}, err
		}

		p.Statement = append(p.Statement, stmts...)
	}

	if in.SpotQueueARN != "" {
		p.Statement = append(p.Statement, Statement{
			Sid: "BilletSpotInterruptions", Effect: "Allow",
			Action: ec2.SpotIAMActions(), Resource: []string{in.SpotQueueARN},
		})
	}

	if in.Builder {
		// The builder is scoped to its OWN owner value, which carries the
		// deployment id in value mode and not in account-wide mode
		// (ec2.BuilderOwnerPattern, the same function `billet ami build` stamps
		// with). It gets its own Terminate for cleanup, because the runtime
		// Terminate above is conditioned on the deployment's EXACT owner value and
		// would not match a builder, whose value is a different string.
		//
		// CreateImage authorizes MULTIPLE resource types — the source instance, the
		// new image, and (for an EBS-backed builder) the snapshots it creates — so it
		// needs the same split as CreateSnapshot: a single conditioned statement on
		// "*" would apply the condition to the not-yet-existing image, which has no
		// tags, and deny the whole call. The source instance carries the builder tag
		// (the gate); the new image and snapshots are untagged at create.
		p.Statement = append(p.Statement,
			Statement{
				Sid: "BilletAMIBuilderSource", Effect: "Allow",
				Action:    ec2.BuilderIAMActions(),
				Resource:  []string{"arn:" + partition + ":ec2:*:*:instance/*"},
				Condition: builderOwnerCondition(in.Owner),
			},
			Statement{
				Sid: "BilletAMIBuilderImage", Effect: "Allow",
				Action: ec2.BuilderIAMActions(),
				// An AMI ARN has an empty account field; the backing snapshots do not.
				Resource: []string{
					"arn:" + partition + ":ec2:*::image/*",
					"arn:" + partition + ":ec2:*:*:snapshot/*",
				},
			},
			Statement{
				Sid: "BilletAMIBuilderTerminate", Effect: "Allow",
				Action:    ec2.RuntimeTerminateIAMActions(),
				Resource:  []string{"arn:" + partition + ":ec2:*:*:instance/*"},
				Condition: builderOwnerCondition(in.Owner),
			},
			// A build reads its builder's verdict, and then the verifier's report on
			// the image it produced, off the serial console. Scoped to instances
			// carrying the builder tag: console output is whatever the machine
			// printed, and on a job instance that is a runner's own log rather than
			// anything this role has business reading.
			//
			// AND THAT SCOPING WORKS, WHICH IS WORTH RECORDING BECAUSE A REVIEW SAID IT
			// DOES NOT. The claim was that GetConsoleOutput supports no resource type,
			// so an instance ARN with a tag condition grants nothing and every build
			// under this policy would be denied. It is wrong, and IAM says so:
			// simulated 2026-08-29, this statement answers ALLOWED for an instance
			// tagged billet-ami-build-* and implicitDeny for one owned by anybody else.
			// An unscopable action would have denied both.
			//
			// It also matches AWS's own practice — the service authorization data
			// lists GetConsoleOutput against an instance resource with the
			// ec2:ResourceTag key, and AWSApplicationMigrationService's service-linked
			// role grants it on `arn:aws:ec2:*:*:instance/*` under an aws:ResourceTag
			// condition, as does Elastic Disaster Recovery's console policy.
			//
			// The suggested fix was to widen this to "*", which would hand the role
			// every instance's console in the account. Worth the measurement.
			Statement{
				Sid: "BilletAMIBuilderConsole", Effect: "Allow",
				Action:    ec2.BuilderVerifyIAMActions(),
				Resource:  []string{"arn:" + partition + ":ec2:*:*:instance/*"},
				Condition: builderOwnerCondition(in.Owner),
			},
			// And the contract promotion, which is the one standalone CreateTags billet
			// makes. It is conditioned on the RESOURCE tag rather than the request tag —
			// the AMI already carries the per-build owner from CreateImage, so this
			// grant reaches only images this builder made, and nothing it did not.
			Statement{
				Sid: "BilletAMIBuilderPromote", Effect: "Allow",
				Action: ec2.BuilderPromoteIAMActions(),
				// An AMI ARN has an empty account field, as above.
				Resource:  []string{"arn:" + partition + ":ec2:*::image/*"},
				Condition: builderOwnerCondition(in.Owner),
			},
		)

		// THE CREATE-TIME TAG CHECK, FOR A BUILDER-ONLY POLICY.
		//
		// `billet ami build` sends a TagSpecification on CreateImage, and AWS
		// authorizes that as a SEPARATE ec2:CreateTags check keyed on
		// ec2:CreateAction — measured with --dry-run: the identical call is
		// refused `UnauthorizedOperation ... ec2:CreateTags` when nothing grants
		// it, and succeeds when something does. A policy that grants
		// ec2:CreateImage without it therefore cannot build at all.
		//
		// The RUNTIME statement is what normally satisfies it: createTagCondition
		// appends CreateImage to its CreateAction list when Builder is set. But a
		// NoCompute policy has no runtime statement, and that is exactly the shape
		// the terraform module attaches beside an unchanged node rendering — so
		// without this the module's `builder = true` would grant CreateImage and
		// still be denied, which is worse than not granting it, because the module
		// says the build now works. Emitted only for NoCompute, so a policy
		// carrying both blocks does not say the same thing twice.
		if in.NoCompute {
			tag := Statement{
				Sid: "BilletAMIBuilderTag", Effect: "Allow",
				Action: ec2.RuntimeTagIAMActions(), Resource: []string{"*"},
				Condition: map[string]any{
					"StringEquals": map[string]any{"ec2:CreateAction": []string{"CreateImage"}},
				},
			}

			// In per-deployment mode the tag it may stamp is THIS DEPLOYMENT's own
			// builder value and nothing else: this statement exists for `ami
			// build`, which always tags with it, so a wider allowance would let
			// this role stamp another deployment's builder onto an image it
			// created and then reach it through the statements above.
			if in.Owner != "" {
				tag.Condition["StringLike"] = map[string]any{
					"aws:RequestTag/" + ec2.OwnerTagKey: []string{
						ec2.BuilderOwnerPattern(in.Owner),
					},
				}
			}

			p.Statement = append(p.Statement, tag)
		}
	}

	// THE PAYLOAD BUCKET IS THE BUILDER'S, AND ONLY THE BUILDER'S. Refused
	// without Builder rather than ignored, because a caller who passed it meant
	// to grant something and silently dropping it is how a build fails on a
	// permission the operator believes they gave.
	if in.Payload != nil {
		if !in.Builder {
			return Policy{}, errors.New("awspolicy: a payload bucket is only meaningful for a " +
				"builder; `billet ami build` is the one command that stages installers in it")
		}

		if in.Payload.Bucket == "" {
			return Policy{}, errors.New("awspolicy: a payload policy needs the S3 bucket name")
		}

		if err := literalARNComponent("payload bucket", in.Payload.Bucket); err != nil {
			return Policy{}, err
		}

		// A SLASH MAKES IT A KEY RATHER THAN A BUCKET, and the resulting ARN is
		// structurally valid and matches nothing: the grant would be accepted,
		// reach no object, and the build would fail downloading its own payload
		// on a permission the operator believes they gave. No S3 bucket name
		// contains one, so this can only ever be a mistake.
		//
		// WHETHER BILLET CAN SIGN FOR THE NAME IS ASKED WHERE ONE IS TYPED, not
		// here. ec2.CheckPayloadBucket is the stager's own rule and demands
		// lowercase; this generator also renders for the terraform module, whose
		// committed policy carries an UPPERCASE sentinel precisely so no real
		// value can collide with it. So the two entry points an operator names a
		// bucket through — `billet init iam --payload-bucket` and the module's
		// own variable — apply that rule, and this keeps the ARN safe.
		if strings.Contains(in.Payload.Bucket, "/") {
			return Policy{}, fmt.Errorf("awspolicy: the payload bucket %q contains a slash, so it "+
				"names a key rather than a bucket; the grant would match no object at all",
				in.Payload.Bucket)
		}

		p.Statement = append(p.Statement, Statement{
			Sid: "BilletAMIBuilderPayload", Effect: "Allow",
			Action: ec2.BuilderPayloadIAMActions(),
			Resource: []string{
				"arn:" + partition + ":s3:::" + in.Payload.Bucket + "/" + ec2.BuilderPayloadKeyPrefix + "*",
			},
		})
	}

	if in.InstanceProfileRoleARN != "" {
		p.Statement = append(p.Statement, Statement{
			Sid: "BilletPassRole", Effect: "Allow",
			Action: []string{"iam:PassRole"}, Resource: []string{in.InstanceProfileRoleARN},
			// Pass the role only to EC2, so a leaked policy cannot hand it elsewhere.
			Condition: map[string]any{
				"StringEquals": map[string]any{"iam:PassedToService": "ec2." + suffix},
			},
		})
	}

	return p, nil
}

// cacheStatements are the EBS + S3 (+ optional KMS) rules the sticky-disk cache
// needs. Creates require the owner tag in the request; describes act on "*";
// attach/detach and deletes require the owner tag on the resource; S3 is scoped by
// bucket and prefix; KMS is scoped to the key and to EBS use.
func cacheStatements(partition, suffix, region, owner string, c Cache) ([]Statement, error) {
	if c.Bucket == "" {
		return nil, fmt.Errorf("awspolicy: a cache policy needs the S3 bucket name")
	}
	if c.Prefix == "" {
		return nil, fmt.Errorf("awspolicy: a cache policy needs the S3 prefix")
	}
	// The bucket and prefix both land in an IAM Resource ARN, so both are checked
	// here — Build is an exported entry point that may not have gone through
	// config.Load. A `*` or `?` widens the grant to sibling buckets/prefixes, and a
	// `${` would be interpolated by IAM as a policy variable rather than matched
	// literally.
	if err := literalARNComponent("bucket", c.Bucket); err != nil {
		return nil, err
	}
	if err := literalARNComponent("prefix", c.Prefix); err != nil {
		return nil, err
	}

	prefix := strings.TrimSuffix(c.Prefix, "/")
	bucketARN := fmt.Sprintf("arn:%s:s3:::%s", partition, c.Bucket)
	objectARN := bucketARN + "/" + prefix + "/*"
	var objectDeleteARNs []string
	for _, subtree := range ebss3.S3ObjectDeleteSubtrees() {
		objectDeleteARNs = append(objectDeleteARNs, bucketARN+"/"+prefix+"/owners/*/"+subtree+"/*")
	}

	ownerResource := ownerTagCondition("aws:ResourceTag/"+ec2.OwnerTagKey, owner)
	ownerRequest := ownerTagCondition("aws:RequestTag/"+ec2.OwnerTagKey, owner)

	stmts := []Statement{
		{
			Sid: "BilletCacheCreateVolume", Effect: "Allow",
			Action:   ebss3.VolumeCreateIAMActions(),
			Resource: []string{"*"},
			// Tag the new volume as billet's. The source snapshot (when cloning) is
			// not scoped HERE, because billet also creates FRESH volumes with no
			// source and a source condition would deny those; the clone's source is
			// the next statement.
			Condition: ownerRequest,
		},
		// CREATEVOLUME FROM A SNAPSHOT AUTHORIZES THE SNAPSHOT TOO, and the
		// statement above cannot grant it: aws:RequestTag is not in the context of
		// the snapshot's authorization, so its condition fails there and the whole
		// clone is refused. MEASURED on the first real warm reuse of an ebs-s3 cache
		// (2026-09-03): the node's clone answered UnauthorizedOperation and the job
		// ran cold, after every fake had accepted the request; with this statement
		// attached to the same role the next clone mounted the generation warm. It
		// also scopes the source by its owner tag, which is a boundary the package
		// comment above used to say tags could not draw. The ARN carries no
		// account, because EBS snapshot ARNs do not.
		{
			Sid: "BilletCacheCloneSource", Effect: "Allow",
			Action:    ebss3.VolumeCreateIAMActions(),
			Resource:  []string{"arn:" + partition + ":ec2:*::snapshot/*"},
			Condition: ownerResource,
		},
		// CreateSnapshot authorizes TWO resource types, and each needs its own
		// statement: a single statement combining aws:ResourceTag (the source volume)
		// and aws:RequestTag (the new snapshot) is ANDed against BOTH authorizations,
		// and the new snapshot — which has no resource tags yet — cannot satisfy
		// aws:ResourceTag, so billet's own snapshot would be denied. Split per AWS's
		// documented EBS pattern: the source volume must carry the owner tag, the new
		// snapshot must be created with it. Together they stop the role from copying a
		// foreign volume into a billet-tagged snapshot.
		{
			Sid: "BilletCacheSnapshotSource", Effect: "Allow",
			Action:    ebss3.SnapshotCreateIAMActions(),
			Resource:  []string{"arn:" + partition + ":ec2:*:*:volume/*"},
			Condition: ownerResource,
		},
		{
			Sid: "BilletCacheSnapshotCreate", Effect: "Allow",
			Action:    ebss3.SnapshotCreateIAMActions(),
			Resource:  []string{"arn:" + partition + ":ec2:*:*:snapshot/*"},
			Condition: ownerRequest,
		},
		{
			Sid: "BilletCacheDescribe", Effect: "Allow",
			Action:   union(ec2.CacheDescribeIAMActions(), ebss3.StorageDescribeIAMActions()),
			Resource: []string{"*"},
		},
		{
			Sid: "BilletCacheAttach", Effect: "Allow",
			Action: ec2.CacheAttachIAMActions(), Resource: []string{"*"},
			Condition: ownerResource,
		},
		{
			Sid: "BilletCacheDelete", Effect: "Allow",
			Action:   ebss3.StorageDeleteIAMActions(),
			Resource: []string{"*"},
			// Delete only what billet owns AND tagged as a cache resource: the owner
			// tag by value (or presence) plus the cache-owner tag present.
			Condition: withCacheOwnerPresent(ownerResource),
		},
		{
			Sid: "BilletCacheObjects", Effect: "Allow",
			Action: ebss3.S3ObjectIAMActions(), Resource: []string{objectARN},
		},
		{
			Sid: "BilletCacheList", Effect: "Allow",
			Action: ebss3.S3ListIAMActions(), Resource: []string{bucketARN},
			Condition: map[string]any{
				"StringLike": map[string]any{"s3:prefix": []string{prefix + "/*"}},
			},
		},
		// THE ARCHIVES AND ENTRIES ONLY, NEVER THE STATE OBJECTS: eviction goes by how
		// recently a job used something, which no lifecycle rule can see, and the
		// credential that does it cannot unpublish a sticky disk.
		{
			Sid: "BilletCacheObjectsEvict", Effect: "Allow",
			Action: ebss3.S3ObjectDeleteIAMActions(), Resource: objectDeleteARNs,
		},
		{
			Sid: "BilletCacheUploads", Effect: "Allow",
			Action: ebss3.S3ListMultipartIAMActions(), Resource: []string{bucketARN},
		},
	}

	if c.KMSKeyARN != "" {
		if region == "" {
			return nil, fmt.Errorf("awspolicy: a KMS-encrypted cache needs the region for the " +
				"kms:ViaService condition")
		}
		if err := requireARN(c.KMSKeyARN, "kms", "key/", partition, region); err != nil {
			return nil, fmt.Errorf("cache KMS key: %w", err)
		}

		viaService := fmt.Sprintf("ec2.%s.%s", region, suffix)
		stmts = append(stmts,
			Statement{
				Sid: "BilletCacheKMSUse", Effect: "Allow",
				Action: ebss3.KMSCryptoIAMActions(), Resource: []string{c.KMSKeyARN},
				// Only through EBS, never a direct call.
				Condition: map[string]any{
					"StringEquals": map[string]any{"kms:ViaService": viaService},
				},
			},
			Statement{
				Sid: "BilletCacheKMSGrant", Effect: "Allow",
				Action: ebss3.KMSGrantIAMActions(), Resource: []string{c.KMSKeyARN},
				// Grants for AWS services only, so the key cannot be delegated away.
				Condition: map[string]any{
					"Bool": map[string]any{"kms:GrantIsForAWSResource": "true"},
				},
			},
		)
	}

	return stmts, nil
}

// cachePurgeSids are the EC2 cache statements a purge exercises: it describes and
// deletes, and never creates, attaches or encrypts.
var cachePurgeSids = []string{"BilletCacheDescribe", "BilletCacheDelete"}

// CachePurge is what a teardown needs to purge one deployment's ebs-s3 cache when it
// does not run as that cache's node: a node's own describe and owner-tagged delete of its
// volumes and snapshots, for owner alone, and reading, deleting and listing the objects
// under ownerPrefix (ebss3.OwnerPrefix), that store's own keys and no other store's
// sharing the bucket. Nothing is written.
func CachePurge(region, owner string, c Cache, ownerPrefix string) ([]Statement, error) {
	// ONE OWNER'S, EXACTLY: the cache's prefix, `owners/` and one owner's digest, as
	// ebss3.OwnerPrefix lays it out, so no shorter prefix reaches every store's keys.
	own := regexp.MustCompile(`^` + regexp.QuoteMeta(strings.TrimSuffix(c.Prefix, "/")) + `/owners/[0-9a-f]{64}/$`)
	switch {
	case owner == "":
		return nil, errors.New("awspolicy: a cache purge is granted for one deployment, and none was named")
	case !own.MatchString(ownerPrefix):
		return nil, fmt.Errorf("awspolicy: %q is not one owner's prefix under the cache's %q", ownerPrefix, c.Prefix)
	}
	partition := PartitionForRegion(region)
	stmts, err := cacheStatements(partition, dnsSuffix(partition), region, owner, c)
	if err != nil {
		return nil, err
	}

	out := make([]Statement, 0, len(cachePurgeSids)+3)
	for _, st := range stmts {
		if slices.Contains(cachePurgeSids, st.Sid) {
			out = append(out, st)
		}
	}
	if len(out) != len(cachePurgeSids) {
		return nil, fmt.Errorf("awspolicy: the cache policy carries %d of the purge's %d statements",
			len(out), len(cachePurgeSids))
	}

	bucketARN := fmt.Sprintf("arn:%s:s3:::%s", partition, c.Bucket)
	out = append(out,
		Statement{
			Sid: "BilletPurgeObjects", Effect: "Allow",
			Action: []string{ebss3.IAMS3GetObject, ebss3.IAMS3DeleteObject, ebss3.IAMS3AbortMultipart,
				ebss3.IAMS3ListMultipartOne},
			Resource: []string{bucketARN + "/" + ownerPrefix + "*"},
		},
		Statement{
			Sid: "BilletPurgeList", Effect: "Allow",
			Action: ebss3.S3ListIAMActions(), Resource: []string{bucketARN},
			Condition: map[string]any{
				"StringLike": map[string]any{"s3:prefix": []string{ownerPrefix + "*"}},
			},
		},
		// THE UNFINISHED UPLOADS' LISTING IS BUCKET-WIDE, as a node's is: S3 evaluates
		// s3:prefix for an object listing only. It names keys; their parts and their abort
		// stay under ownerPrefix above.
		Statement{
			Sid: "BilletPurgeUploads", Effect: "Allow",
			Action: ebss3.S3ListMultipartIAMActions(), Resource: []string{bucketARN},
		},
	)

	return out, nil
}

// backupStatements is what a control plane needs to put its archives somewhere
// other than the disk it protects, and nothing else.
//
// READ AS WELL AS WRITE, because the fetch is the half that matters: on the day
// this is used the machine is new and holds the billet binary alone, and a
// write-only grant would leave an operator installing aws-cli during an outage.
// NEVER DELETE — see Backup.
// codeBuildStatements are what a codebuild NODE needs.
func codeBuildStatements(partition, suffix, region string, c CodeBuild) ([]Statement, error) {
	if c.ProjectARN == "" {
		return nil, errors.New("awspolicy: a codebuild policy needs the project ARN; the " +
			"project is the ownership boundary, because a build cannot be tagged")
	}

	if err := requireARN(c.ProjectARN, "codebuild", "project/", partition, region); err != nil {
		return nil, fmt.Errorf("codebuild project: %w", err)
	}

	if c.ParameterPath == "" {
		return nil, errors.New("awspolicy: a codebuild policy needs the parameter path the " +
			"single-use runner registration is staged under")
	}

	if err := literalARNComponent("codebuild parameter path", c.ParameterPath); err != nil {
		return nil, err
	}

	path := strings.TrimSuffix(c.ParameterPath, "/")

	// THE ACCOUNT COMES OUT OF THE PROJECT ARN rather than being a second input.
	//
	// The parameter ARN used a `*` for the account while the project beside it named
	// one, which is the inconsistency a reader has to stop and think about: it is
	// harmless in practice (a role acts only in the account it lives in) and it is
	// exactly the scoped-looking-but-not shape requireARN refuses everywhere else. One
	// value, taken from the ARN this statement is already scoped by, cannot disagree
	// with it — a separate Account field could.
	account := arnAccount(c.ProjectARN)

	stmts := []Statement{
		// SCOPED TO ONE PROJECT. There is no tag condition available for a build, so
		// this ARN is the entire boundary between billet's builds and anybody else's
		// — and List feeds a loop that STOPS builds.
		{
			Sid: "BilletCodeBuildRun", Effect: "Allow",
			Action:   codebuild.BuildIAMActions(),
			Resource: []string{c.ProjectARN},
		},
		{
			Sid: "BilletCodeBuildRead", Effect: "Allow",
			Action: union(codebuild.BuildDescribeIAMActions(),
				codebuild.ProjectDescribeIAMActions()),
			Resource: []string{c.ProjectARN},
		},
		// SCOPED TO ONE PATH, and the path is why node.codebuild.jit_parameter_path
		// refuses a wildcard: this Resource is where the value lands, and on a shared
		// account the sibling paths a `*` admits are other deployments' registrations.
		//
		// NO GetParameter. The node writes the registration and deletes it; it never
		// reads one back, and granting a read would let a compromised node recover a
		// credential it had already handed over for no operational benefit. The
		// BUILD's role is what reads it, and that is a different principal.
		{
			Sid: "BilletCodeBuildStageRegistration", Effect: "Allow",
			Action: codebuild.JITParameterIAMActions(),
			Resource: []string{
				fmt.Sprintf("arn:%s:ssm:%s:%s:parameter%s/*",
					partition, region, account, path),
			},
		},
	}

	if c.FleetARN != "" {
		if err := requireARN(c.FleetARN, "codebuild", "fleet/", partition, region); err != nil {
			return nil, fmt.Errorf("codebuild fleet: %w", err)
		}

		// READ ONLY. `billet check` reports a fleet's capacity and environment so an
		// operator can see what a macOS tier's macos_vm_limit should be; nothing in
		// billet creates, resizes or deletes a fleet, and granting that would put
		// standing cost under the control of a node process.
		stmts = append(stmts, Statement{
			Sid: "BilletCodeBuildFleetRead", Effect: "Allow",
			Action: codebuild.FleetDescribeIAMActions(), Resource: []string{c.FleetARN},
		})
	}

	if c.KMSKeyARN != "" {
		if region == "" {
			return nil, errors.New("awspolicy: a KMS-encrypted parameter path needs the region " +
				"for the kms:ViaService condition")
		}

		if err := requireARN(c.KMSKeyARN, "kms", "key/", partition, region); err != nil {
			return nil, fmt.Errorf("codebuild KMS key: %w", err)
		}

		// VIA PARAMETER STORE ONLY, the same shape the cache's EBS grant uses: the
		// grant cannot be used to decrypt anything else the key protects, which
		// matters because a per-deployment key is what keeps one deployment from
		// reading another's staged registrations.
		stmts = append(stmts, Statement{
			Sid: "BilletCodeBuildRegistrationKMS", Effect: "Allow",
			Action: codebuild.JITKMSIAMActions(), Resource: []string{c.KMSKeyARN},
			Condition: map[string]any{
				"StringEquals": map[string]any{
					"kms:ViaService": fmt.Sprintf("ssm.%s.%s", region, suffix),
				},
			},
		})
	}

	return stmts, nil
}

// codeBuildRoleStatements are what the BUILD's own service role needs.
//
// EVERY PERMISSION HERE IS ONE THE WORKFLOW HOLDS, because this role runs inside the
// compute that executes it. That is the whole reason it is a separate rendering with
// a separate drift test: it must read at a glance as "reads one parameter, writes
// logs", and anything that creeps into it is a capability handed to arbitrary job
// code.
func codeBuildRoleStatements(
	partition, suffix, region string, r CodeBuildRole,
) ([]Statement, error) {
	if r.ParameterPath == "" {
		return nil, errors.New("awspolicy: a codebuild build role needs the parameter path its " +
			"registration is staged under")
	}

	if err := literalARNComponent("codebuild parameter path", r.ParameterPath); err != nil {
		return nil, err
	}

	path := strings.TrimSuffix(r.ParameterPath, "/")

	// THE LOG GROUP IS REQUIRED HERE, and falling back to "*" was a real widening.
	//
	// This role RUNS THE WORKFLOW, so `logs:CreateLogGroup` on "*" is arbitrary job
	// code able to create and write any log group in the account — which contradicts
	// this function's own stated contract two comments up, and is the kind of creep it
	// exists to make visible. There is no honest default to fall back to either: the
	// group a build writes to is the one billet pins in logsConfigOverride, so a policy
	// that did not name it would be describing a different deployment.
	//
	// THE CALLER CAN ALWAYS SUPPLY IT, because CodeBuild's own default group for a
	// project is /aws/codebuild/<project> — cmd derives that when node.codebuild
	// names none, which is why this is a refusal rather than a fallback.
	if r.LogGroupARN == "" {
		return nil, errors.New("awspolicy: a codebuild build role needs the ARN of the log " +
			"group its builds write to; this role runs the workflow, so granting " +
			"logs:CreateLogGroup on every group would hand arbitrary job code the account's " +
			"logs")
	}

	if err := requireARN(r.LogGroupARN, "logs", "log-group:", partition, region); err != nil {
		return nil, fmt.Errorf("codebuild log group: %w", err)
	}

	logResource := r.LogGroupARN + ":*"

	// THE ACCOUNT COMES OUT OF THE LOG GROUP ARN, for the reason codeBuildStatements
	// gives: one value taken from an ARN this rendering is already scoped by cannot
	// disagree with it.
	account := arnAccount(r.LogGroupARN)

	stmts := []Statement{
		{
			// THE READ IS PREFIX-WIDE, AND THAT IS STRUCTURAL RATHER THAN AN
			// OVERSIGHT. CodeBuild resolves a PARAMETER_STORE environment variable
			// using the PROJECT's service role, before the build exists — so there is
			// no per-build identity to scope to, and one project's role must be able
			// to read any registration that project's builds may reference.
			//
			// WHAT IT COSTS, said plainly: a job in this deployment that learns
			// another concurrent job's parameter name could read that registration and
			// register a runner as that lease. It is bounded by the boundary this
			// backend already declares — untrusted work is REFUSED on codebuild
			// outright (ADR-007 finding 6), so every job here is one the operator
			// trusts, and those same jobs already share a reserved fleet's cache by
			// AWS's own design — and by the registration being single-use and deleted
			// as soon as consumption is established.
			//
			// CLOSING IT NEEDS A PER-BUILD CREDENTIAL, not a narrower prefix: a
			// per-build role, or an intermediary that hands back only the caller's own
			// parameter. Neither is in this change, and pretending the prefix is
			// narrow would be worse than recording that it is not.
			Sid: "BilletBuildReadRegistration", Effect: "Allow",
			Action: codebuild.BuildRoleParameterIAMActions(),
			Resource: []string{
				fmt.Sprintf("arn:%s:ssm:%s:%s:parameter%s/*",
					partition, region, account, path),
			},
		},
		{
			Sid: "BilletBuildLogs", Effect: "Allow",
			Action: codebuild.BuildRoleLogIAMActions(), Resource: []string{logResource},
		},
	}

	if r.KMSKeyARN != "" {
		if region == "" {
			return nil, errors.New("awspolicy: a KMS-encrypted parameter path needs the region " +
				"for the kms:ViaService condition")
		}

		if err := requireARN(r.KMSKeyARN, "kms", "key/", partition, region); err != nil {
			return nil, fmt.Errorf("codebuild build role KMS key: %w", err)
		}

		stmts = append(stmts, Statement{
			Sid: "BilletBuildRegistrationKMS", Effect: "Allow",
			Action: codebuild.BuildRoleKMSIAMActions(), Resource: []string{r.KMSKeyARN},
			Condition: map[string]any{
				"StringEquals": map[string]any{
					"kms:ViaService": fmt.Sprintf("ssm.%s.%s", region, suffix),
				},
			},
		})
	}

	return stmts, nil
}

// codeBuildSweepStatement is what the CONTROL PLANE needs to sweep one path.
//
// TWO RESOURCES FOR TWO ACTIONS. GetParametersByPath is authorised against the
// hierarchy it is asked about, so the path itself is named; DeleteParameter is
// authorised against each parameter, so the path's children are named. Naming only
// the children is the shape that looks scoped and lists nothing — MEASURED with
// iam:SimulateCustomPolicy on 2026-09-02: the children-only rendering is implicitly
// denied ssm:GetParametersByPath against the path ARN, and this one is allowed.
func codeBuildSweepStatement(partition, region string, c CodeBuildSweep) (Statement, error) {
	if c.ParameterPath == "" {
		return Statement{}, errors.New("awspolicy: a codebuild sweep policy needs the parameter " +
			"path the registrations are staged under")
	}

	if err := literalARNComponent("codebuild parameter path", c.ParameterPath); err != nil {
		return Statement{}, err
	}

	if c.Account == "" {
		return Statement{}, errors.New("awspolicy: a codebuild sweep policy needs the account the " +
			"parameters live in; a parameter ARN names one and a wildcard there is a grant " +
			"that looks scoped and is not")
	}

	if err := literalARNComponent("codebuild account", c.Account); err != nil {
		return Statement{}, err
	}

	if region == "" {
		return Statement{}, errors.New("awspolicy: a codebuild sweep policy needs the region the " +
			"parameters live in")
	}

	path := strings.TrimSuffix(c.ParameterPath, "/")

	return Statement{
		Sid: "BilletControllerSweepRegistrations", Effect: "Allow",
		Action: codebuild.SweepIAMActions(),
		Resource: []string{
			fmt.Sprintf("arn:%s:ssm:%s:%s:parameter%s", partition, region, c.Account, path),
			fmt.Sprintf("arn:%s:ssm:%s:%s:parameter%s/*", partition, region, c.Account, path),
		},
	}, nil
}

// identityStatements grants a control plane the two parameters that ARE this
// deployment.
//
// READ AND WRITE, AND NO DELETE. A controller reads the App key on every token
// mint and the authority at every start; it writes the authority when it rotates
// one and the App key exactly once, at onboarding. Deleting either is an
// operator's act taken knowing what it is — the same reasoning that keeps
// `s3:DeleteObject` off the backup grant, and sharper here, because the value is
// a credential GitHub will not re-issue.
//
// SCOPED TO THE PREFIX, WHICH IS THE WHOLE BOUNDARY. Every sibling path is
// another deployment's App key and another deployment's certificate authority, so
// a `*` reaching one of them is not a widened grant but a different deployment's
// identity.
func identityStatements(partition, suffix, region string, id Identity) ([]Statement, error) {
	if id.Prefix == "" {
		return nil, errors.New("awspolicy: an identity policy needs the Parameter Store prefix")
	}

	if !strings.HasPrefix(id.Prefix, "/") {
		return nil, fmt.Errorf(
			"awspolicy: the identity prefix must be absolute (got %q); a relative Parameter "+
				"Store name is a different parameter, so a policy built from one grants "+
				"access to something billet does not use", id.Prefix)
	}

	if err := literalARNComponent("identity prefix", id.Prefix); err != nil {
		return nil, err
	}

	// THE LEADING SLASH IS DROPPED FROM THE ARN. A Parameter Store name is
	// `/billet/prod/ca`, and its ARN is `…:parameter/billet/prod/ca` — the
	// resource part carries exactly one separator, so keeping both produces an ARN
	// that matches nothing and a policy that silently grants no access.
	path := strings.TrimSuffix(strings.TrimPrefix(id.Prefix, "/"), "/")

	stmts := []Statement{{
		Sid: "BilletIdentityParameters", Effect: "Allow",
		Action: []string{"ssm:GetParameter", "ssm:PutParameter"},
		Resource: []string{
			fmt.Sprintf("arn:%s:ssm:*:*:parameter/%s/*", partition, path),
		},
	}}

	if id.KMSKeyARN != "" {
		if region == "" {
			return nil, errors.New("awspolicy: a KMS-encrypted identity store needs the " +
				"region for the kms:ViaService condition")
		}

		if err := requireARN(id.KMSKeyARN, "kms", "key/", partition, region); err != nil {
			return nil, fmt.Errorf("identity KMS key: %w", err)
		}

		stmts = append(stmts, Statement{
			Sid: "BilletIdentityKMSUse", Effect: "Allow",
			Action:   []string{"kms:Decrypt", "kms:GenerateDataKey"},
			Resource: []string{id.KMSKeyARN},
			// ONLY THROUGH SSM, never a direct call: a compromised control-plane
			// role must not be able to use this key on anything else.
			Condition: map[string]any{
				"StringEquals": map[string]any{
					"kms:ViaService": fmt.Sprintf("ssm.%s.%s", region, suffix),
				},
			},
		})
	}

	return stmts, nil
}

func backupStatements(partition, suffix, region string, b Backup) ([]Statement, error) {
	if b.Bucket == "" {
		return nil, errors.New("awspolicy: a backup policy needs the S3 bucket name")
	}

	if b.Prefix == "" {
		return nil, errors.New("awspolicy: a backup policy needs the S3 prefix")
	}

	if err := literalARNComponent("backup bucket", b.Bucket); err != nil {
		return nil, err
	}

	if err := literalARNComponent("backup prefix", b.Prefix); err != nil {
		return nil, err
	}

	prefix := strings.TrimSuffix(b.Prefix, "/")
	bucketARN := fmt.Sprintf("arn:%s:s3:::%s", partition, b.Bucket)

	stmts := []Statement{
		{
			Sid: "BilletBackupObjects", Effect: "Allow",
			Action:   archivestore.ObjectIAMActions(),
			Resource: []string{bucketARN + "/" + prefix + "/*"},
		},
		{
			Sid: "BilletBackupList", Effect: "Allow",
			Action: archivestore.ListIAMActions(), Resource: []string{bucketARN},
			// SCOPED BY PREFIX, because a listing is how a restore finds an
			// archive when the machine has no deployment identity of its own —
			// and an unscoped one would enumerate the whole bucket.
			Condition: map[string]any{
				"StringLike": map[string]any{"s3:prefix": []string{prefix + "/*"}},
			},
		},
	}

	if b.KMSKeyARN != "" {
		if region == "" {
			return nil, errors.New("awspolicy: a KMS-encrypted backup bucket needs the region " +
				"for the kms:ViaService condition")
		}

		if err := requireARN(b.KMSKeyARN, "kms", "key/", partition, region); err != nil {
			return nil, fmt.Errorf("backup KMS key: %w", err)
		}

		stmts = append(stmts, Statement{
			Sid: "BilletBackupKMSUse", Effect: "Allow",
			Action: archivestore.KMSCryptoIAMActions(), Resource: []string{b.KMSKeyARN},
			// ONLY THROUGH S3, never a direct call: a compromised control-plane
			// role must not be able to use the key on anything else.
			Condition: map[string]any{
				"StringEquals": map[string]any{
					"kms:ViaService": fmt.Sprintf("s3.%s.%s", region, suffix),
				},
			},
		})
	}

	return stmts, nil
}

// browserContextStatements are what a control plane keeps browser contexts with: the
// objects under its prefix, and a customer-managed key through S3 alone.
func browserContextStatements(partition, suffix, region, owner string, b BrowserContexts) ([]Statement, error) {
	// THE COMPUTE'S REGION TOO, before a bucket's own replaces it: the partition this policy is
	// for was taken from it, and one billet derives no endpoint for was taken as aws.
	if region != "" {
		if _, supported := config.PartitionOf(region); !supported {
			return nil, fmt.Errorf("awspolicy: the policy's region %q is in a partition billet derives no endpoint "+
				"for, so no browser context bucket is granted under it", region)
		}
	}

	if b.Region != "" {
		region = b.Region
	}

	// A BUCKET IN ANOTHER PARTITION, OR ONE BILLET DERIVES NO ENDPOINT FOR, is none this policy
	// can grant, whether its region was named or taken from the compute's: its ARN would name
	// it in the compute's partition, which no bucket there is.
	if region != "" {
		got, supported := config.PartitionOf(region)

		switch {
		case !supported:
			return nil, fmt.Errorf("awspolicy: the browser context bucket's region %q is in a partition billet "+
				"derives no endpoint for", region)
		case got != partition:
			return nil, fmt.Errorf("awspolicy: the browser context bucket's region %q is in partition %s, and this "+
				"policy is for %s", region, got, partition)
		}
	}

	if b.Bucket == "" || b.Prefix == "" {
		return nil, errors.New("awspolicy: a browser context store needs its S3 bucket and prefix")
	}

	if err := literalARNComponent("browser context bucket", b.Bucket); err != nil {
		return nil, err
	}

	if err := literalARNComponent("browser context prefix", b.Prefix); err != nil {
		return nil, err
	}

	prefix := strings.TrimSuffix(b.Prefix, "/")

	// ONE DEPLOYMENT'S OWN VERSIONS, under its id, when the policy is a deployment's: two
	// sharing a bucket and its prefix never reach each other's, a delete included.
	deployment := owner
	if deployment == "" {
		deployment = "*"
	} else if err := literalARNComponent("deployment", deployment); err != nil {
		return nil, err
	}

	stmts := []Statement{{
		Sid: "BilletBrowserContextObjects", Effect: "Allow",
		Action: contextstore.ObjectIAMActions(),
		Resource: []string{fmt.Sprintf("arn:%s:s3:::%s/%s/%s/browser-contexts/*", partition, b.Bucket, prefix,
			deployment)},
	}}

	if b.KMSKeyARN != "" {
		if region == "" {
			return nil, errors.New("awspolicy: a KMS-encrypted browser context bucket needs the region for the " +
				"kms:ViaService condition")
		}

		if err := requireARN(b.KMSKeyARN, "kms", "key/", partition, region); err != nil {
			return nil, fmt.Errorf("browser context KMS key: %w", err)
		}

		// ONE LITERAL KEY, as the sealing key's grant requires: no empty id and no policy
		// variable, which IAM would read otherwise than S3 is sent.
		if !config.ValidKMSKeyARN(b.KMSKeyARN) {
			return nil, fmt.Errorf("awspolicy: the browser context KMS key %q is not one key's literal ARN", b.KMSKeyARN)
		}

		stmts = append(stmts, Statement{
			Sid: "BilletBrowserContextKMSUse", Effect: "Allow",
			Action: contextstore.KMSCryptoIAMActions(), Resource: []string{b.KMSKeyARN},
			Condition: map[string]any{
				"StringEquals": map[string]any{"kms:ViaService": fmt.Sprintf("s3.%s.%s", region, suffix)},
			},
		})
	}

	return stmts, nil
}

// arnAccount is the account field of an ARN, or "*" when there is none.
//
// THE FALLBACK IS ONLY REACHABLE FOR AN ARN THAT HAS ALREADY BEEN VALIDATED without
// one, which for these callers means never: both are checked by requireARN first, and
// requireARN refuses an empty account for every service but s3. It is a `*` rather
// than an error because this is a formatting helper and the refusal belongs where the
// ARN is checked — two places refusing the same thing is how one of them drifts.
func arnAccount(arn string) string {
	fields := strings.SplitN(arn, ":", 6)
	if len(fields) != 6 || fields[4] == "" {
		return "*"
	}

	return fields[4]
}

// requireARN checks that value is an ARN for the expected service
// resource kind: an alias, a bare id, a wildcard, or an ARN for the wrong service,
// partition or region would either fail to match at runtime or widen the grant to
// every resource of that kind. It parses the six ARN fields rather than substring
// matching, so a value that merely contains ":kms:" does not pass.
//
// wantPartition and wantRegion, when non-empty, must match the ARN's fields —
// enforced for a KMS key, whose grant is meaningless in the wrong region or
// partition. resourcePrefix, when set, must begin the resource field. An empty
// region field is allowed (a global service such as IAM writes no region).
func requireARN(value, service, resourcePrefix, wantPartition, wantRegion string) error {
	if strings.ContainsAny(value, "*?") {
		return fmt.Errorf("%q contains a wildcard; it must name one resource exactly", value)
	}

	fields := strings.SplitN(value, ":", 6)
	if len(fields) != 6 || fields[0] != "arn" {
		return fmt.Errorf("%q is not an ARN (arn:partition:service:region:account:resource)", value)
	}

	partition, svc, region, account, resource := fields[1], fields[2], fields[3], fields[4], fields[5]
	if svc != service {
		return fmt.Errorf("%q is a %q ARN, not %s", value, svc, service)
	}
	if partition == "" {
		return fmt.Errorf("%q has an empty partition", value)
	}
	if wantPartition != "" && partition != wantPartition {
		return fmt.Errorf("%q is in partition %q, not %q", value, partition, wantPartition)
	}
	if wantRegion != "" && region != wantRegion {
		return fmt.Errorf("%q is in region %q, not %q", value, region, wantRegion)
	}
	if account == "" && service != "s3" {
		return fmt.Errorf("%q has an empty account id", value)
	}
	if resource == "" || (resourcePrefix != "" && !strings.HasPrefix(resource, resourcePrefix)) {
		return fmt.Errorf("%q does not name a %s%s resource", value, service, resourcePrefix)
	}

	return nil
}

// Sealing describes the AWS KMS keys a control plane's sealing keys are held in
// (#1024). Its grant is the three operations billet calls (awskms.IAMActions) on
// exactly these keys, and nothing that describes, lists, disables, schedules the
// deletion of or deletes one: disabling a key, or scheduling its deletion, is an
// operator's act in AWS, never a credential's on the host that seals.
type Sealing struct {
	// KMSKeyARNs are the keys' full ARNs, never an alias or a bare id.
	KMSKeyARNs []string
}

// sealingStatement grants a control plane the use of its sealing keys in KMS.
func sealingStatement(partition string, s Sealing) (Statement, error) {
	if len(s.KMSKeyARNs) == 0 {
		return Statement{}, errors.New("awspolicy: a sealing policy needs the ARN of every KMS key it uses")
	}

	keys := slices.Clone(s.KMSKeyARNs)
	slices.Sort(keys)

	for _, arn := range keys {
		if err := requireARN(arn, "kms", "key/", partition, ""); err != nil {
			return Statement{}, fmt.Errorf("sealing KMS key: %w", err)
		}

		// ONE KEY'S LITERAL ARN, the rule the ledger holds it to: a concrete region,
		// account and id, and no IAM policy variable that resolves per principal.
		if !config.ValidKMSKeyARN(arn) {
			return Statement{}, fmt.Errorf("awspolicy: sealing KMS key %q is not one key's literal ARN", arn)
		}
	}

	return Statement{
		Sid: "BilletSealingKeys", Effect: "Allow", Action: awskms.IAMActions(), Resource: slices.Compact(keys),
	}, nil
}

// literalARNComponent refuses a value that would not be matched literally in an
// IAM Resource ARN: `*`/`?` are IAM wildcards, and `${...}` is a policy variable.
func literalARNComponent(field, value string) error {
	if strings.ContainsAny(value, "*?") {
		return fmt.Errorf("awspolicy: the S3 %s %q contains a wildcard, which would widen the "+
			"IAM grant beyond it; it must be a literal", field, value)
	}
	if strings.Contains(value, "${") {
		return fmt.Errorf("awspolicy: the S3 %s %q contains ${, which IAM would expand as a "+
			"policy variable rather than match literally", field, value)
	}

	return nil
}

// nullPresent renders the IAM condition "tag key is present" — Null:false means
// the key is NOT null, i.e. it exists.
func nullPresent(key string) map[string]any {
	return map[string]any{"Null": map[string]any{key: "false"}}
}

// ownerTagCondition matches billet's owner tag on the tag key given (a ResourceTag
// or a RequestTag). With a deployment id it demands that exact VALUE — the
// per-deployment boundary; without one it demands mere PRESENCE — the per-account
// boundary. This is the one place the two modes diverge.
func ownerTagCondition(key, owner string) map[string]any {
	if owner == "" {
		return nullPresent(key)
	}

	return map[string]any{"StringEquals": map[string]any{key: owner}}
}

// foreignOwnerCondition is ownerTagCondition's negation: it matches a resource
// this deployment does not own, which is what a DENY has to ask. With a deployment
// id that is StringNotEquals on the exact value; without one it is the tag being
// absent.
//
// ONE STATEMENT COVERS BOTH FOREIGN CASES IN VALUE MODE, and that is IAM's rule
// rather than this document's: a negated matching operator evaluates TRUE when the
// key is absent from the request context, so StringNotEquals denies an untagged
// resource as well as one carrying somebody else's owner. Measured with
// iam:SimulateCustomPolicy on 2026-09-04 rather than read — a policy that needed a
// second Null statement and did not have one would fail open on exactly the
// resource this guard is about.
func foreignOwnerCondition(key, owner string) map[string]any {
	if owner == "" {
		return map[string]any{"Null": map[string]any{key: "true"}}
	}

	return map[string]any{"StringNotEquals": map[string]any{key: owner}}
}

// withCacheOwnerPresent adds "the cache-owner tag is present" to an owner
// condition, so a delete requires BOTH the owner match and the cache-owner tag —
// the owner scopes to the deployment, the cache-owner marks it a cache resource.
func withCacheOwnerPresent(owner map[string]any) map[string]any {
	out := map[string]any{}
	for op, kv := range owner {
		out[op] = kv
	}

	cacheKey := "aws:ResourceTag/" + ebss3.CacheOwnerTagKey
	if null, ok := out["Null"].(map[string]any); ok {
		merged := map[string]any{cacheKey: "false"}
		for k, v := range null {
			merged[k] = v
		}

		out["Null"] = merged
	} else {
		out["Null"] = map[string]any{cacheKey: "false"}
	}

	return out
}

var (
	partitionPattern       = regexp.MustCompile(`^[A-Za-z]+(-[A-Za-z]+)*$`)
	subnetIDPattern        = regexp.MustCompile(`^subnet-[0-9a-z]+$`)
	securityGroupIDPattern = regexp.MustCompile(`^sg-[0-9a-z]+$`)
	imageIDPattern         = regexp.MustCompile(`^ami-[0-9a-f]+$`)
	regionPattern          = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-\d+$`)
)

// check refuses a network that would grant nothing or more than it names. An id
// lands in an IAM Resource ARN, so one carrying a `*`, a `?` or a separator would
// widen the grant to every subnet or group it matches. The id's own shape is
// EC2's to judge, so letters and digits are all this asks.
func (n Network) check() error {
	if len(n.SubnetIDs) == 0 || len(n.SecurityGroupIDs) == 0 {
		return errors.New("awspolicy: a launch network needs at least one subnet and one " +
			"security group; with neither named every launch would be refused")
	}

	for _, id := range n.SubnetIDs {
		if !subnetIDPattern.MatchString(id) {
			return fmt.Errorf("awspolicy: %q is not a subnet id (subnet- then lowercase "+
				"letters and digits)", id)
		}
	}

	for _, id := range n.SecurityGroupIDs {
		if !securityGroupIDPattern.MatchString(id) {
			return fmt.Errorf("awspolicy: %q is not a security group id (sg- then lowercase "+
				"letters and digits)", id)
		}
	}

	return nil
}

// launchStatements is the RunInstances grant, split by the resource types a launch
// authorizes, because one grant on "*" let a holder of the role launch into any
// subnet with any security group, and launch an instance carrying no owner tag,
// which no billet role can terminate or even list (#779).
//
// The instance and its volumes are allowed only when the request tags them with
// this deployment's owner, so a launch that tags nothing is refused rather than
// left as compute billet cannot see. The subnets and security groups are, when the
// caller names them, exactly those. Everything else a launch authorizes (the image,
// the network interface, a key pair, a placement group, a spot request) is granted
// by NotResource, so a resource type EC2 adds later is not refused; the snapshot
// among them stays bounded by the Deny beside this grant.
//
// MEASURED WITH iam:SimulateCustomPolicy, 2026-11-07, per resource, for a value-mode
// document naming one subnet and two groups: billet's own launch shape is allowed
// with either group; a launch requesting no owner tag, another deployment's, or
// a builder's under a runtime-only policy is denied on instance/* and volume/*
// alone; another subnet, or another group, is denied on that resource alone.
//
// AND ASKED OF EC2 ITSELF the same day, `billet check --authorize` under a real
// node role holding this rendering, which dry-runs billet's own launch request for
// a trusted and an untrusted tier on an arm64 AMI. Before: both authorized in the
// node's subnet AND in another subnet of the same VPC, which is the exposure. After,
// with launchTagCondition's exact tag key too: both authorized in the node's subnet,
// and both UnauthorizedOperation in the other.
func launchStatements(partition string, in Inputs) []Statement {
	arn := func(kind string) string { return "arn:" + partition + ":ec2:*:*:" + kind }

	scoped := []string{arn("instance/*"), arn("volume/*")}
	if in.Network != nil {
		scoped = append(scoped, arn("subnet/*"), arn("security-group/*"))
	}

	out := []Statement{
		{
			Sid: "BilletRuntimeLaunch", Effect: "Allow",
			Action: ec2.RuntimeLaunchIAMActions(), NotResource: scoped,
		},
		{
			Sid: "BilletRuntimeLaunchOwned", Effect: "Allow",
			Action:    ec2.RuntimeLaunchIAMActions(),
			Resource:  []string{arn("instance/*"), arn("volume/*")},
			Condition: launchTagCondition(in.Owner, in.Builder),
		},
	}

	if in.Network != nil {
		network := make([]string, 0, len(in.Network.SubnetIDs)+len(in.Network.SecurityGroupIDs))
		for _, id := range in.Network.SubnetIDs {
			network = append(network, arn("subnet/"+id))
		}

		for _, id := range in.Network.SecurityGroupIDs {
			network = append(network, arn("security-group/"+id))
		}

		out = append(out, Statement{
			Sid: "BilletRuntimeLaunchNetwork", Effect: "Allow",
			Action: ec2.RuntimeLaunchIAMActions(), Resource: network,
		})
	}

	return out
}

// poolStatements are the control plane's grant over its pool hosts (ec2.Hosts).
//
// EVERY RESOURCE A POOL LAUNCH TOUCHES IS NAMED, rather than the node's NotResource
// grant, because the pool's are all known: its subnet, its groups, its images, and the
// instance, volumes and network interface the launch creates. A block-device mapping
// naming a snapshot is then refused by omission, which is the guard the node's launch
// needs a Deny for.
//
// THE POOL MAY WRITE THE THREE TAGS A POOL LAUNCH WRITES AND NO OTHER. A pool host
// carrying the job instances' owner tag would sit in every ec2 node's owner-filtered
// inventory as a job instance whose Name names no lease, which fails that inventory
// whole (hosts.go); so the launch and its tags are allowed only when every tag key is
// one of Name, the pool owner and the pool order, and the pool owner is among them
// with this deployment's value. aws:TagKeys compares values case-sensitively, which the
// key inside aws:RequestTag/ does not (launchTagCondition).
//
// ASKED OF EC2 WITH --dry-run, 2026-11-08, under a role holding exactly this grant
// (docs/reference/records/bare-metal-hosts.md): billet's own pool launch is allowed
// on both architectures; another deployment's pool owner, the job owner tag beside the
// pool's, the owner key in another case, no tags, an unnamed image, subnet or group,
// another image's snapshot in a mapping, and an existing interface in another subnet,
// or in the pool's carrying an unnamed group, are each denied; terminate and the console
// read reach the pool-tagged instance and not an untagged one. The launched image's own
// backing snapshot named in a mapping is allowed, as 2026-09-04 found for the node.
func poolStatements(partition, suffix, owner string, pool Pool) ([]Statement, error) {
	switch {
	case !regionPattern.MatchString(pool.Region):
		return nil, fmt.Errorf("awspolicy: the pool's region %q is not a region", pool.Region)
	case !subnetIDPattern.MatchString(pool.SubnetID):
		return nil, fmt.Errorf("awspolicy: the pool's subnet %q is not a subnet id", pool.SubnetID)
	case len(pool.SecurityGroupIDs) == 0:
		return nil, errors.New("awspolicy: the pool names no security group, so its launch could attach none")
	case len(pool.Images) == 0:
		return nil, errors.New("awspolicy: the pool names no image, so its launch could start nothing")
	}
	if pool.InstanceProfileRoleARN != "" {
		if err := requireARN(pool.InstanceProfileRoleARN, "iam", "role/", partition, ""); err != nil {
			return nil, fmt.Errorf("the pool's instance profile role: %w", err)
		}
	}

	arn := func(kind string) string { return "arn:" + partition + ":ec2:" + pool.Region + ":*:" + kind }
	subnet := arn("subnet/" + pool.SubnetID)
	from := []string{subnet}
	for _, g := range pool.SecurityGroupIDs {
		if !securityGroupIDPattern.MatchString(g) {
			return nil, fmt.Errorf("awspolicy: the pool's security group %q is not a security group id", g)
		}
		from = append(from, arn("security-group/"+g))
	}
	for _, image := range pool.Images {
		if !imageIDPattern.MatchString(image) {
			return nil, fmt.Errorf("awspolicy: the pool's image %q is not an image id", image)
		}
		// An AMI ARN has an empty account field.
		from = append(from, "arn:"+partition+":ec2:"+pool.Region+"::image/"+image)
	}

	created := []string{arn("instance/*"), arn("volume/*")}
	requestTags := ownerTagCondition("aws:RequestTag/"+ec2.PoolOwnerTagKey, owner)
	requestTags["ForAllValues:StringEquals"] = map[string]any{
		"aws:TagKeys": []string{ec2.NameTagKey, ec2.PoolOwnerTagKey, ec2.PoolOrderTagKey},
	}
	requestTags["ForAnyValue:StringEquals"] = map[string]any{"aws:TagKeys": []string{ec2.PoolOwnerTagKey}}
	tagging := map[string]any{}
	for op, kv := range requestTags {
		tagging[op] = kv
	}
	if eq, ok := tagging["StringEquals"].(map[string]any); ok {
		merged := map[string]any{"ec2:CreateAction": []string{"RunInstances"}}
		for k, v := range eq {
			merged[k] = v
		}
		tagging["StringEquals"] = merged
	} else {
		tagging["StringEquals"] = map[string]any{"ec2:CreateAction": []string{"RunInstances"}}
	}
	ownedHost := ownerTagCondition("aws:ResourceTag/"+ec2.PoolOwnerTagKey, owner)

	out := []Statement{
		{Sid: "BilletPoolRead", Effect: "Allow", Action: ec2.PoolReadIAMActions(), Resource: []string{"*"}},
		{Sid: "BilletPoolLaunchFrom", Effect: "Allow", Action: ec2.PoolLaunchIAMActions(), Resource: from},
		// THE INTERFACE ONLY IN THE POOL'S SUBNET. A launch may name an interface that
		// already exists, which brings its own subnet and groups, so the interface a
		// launch creates or names is held to the pool's subnet by the key EC2 gives it.
		{
			Sid: "BilletPoolLaunchInterface", Effect: "Allow",
			Action: ec2.PoolLaunchIAMActions(), Resource: []string{arn("network-interface/*")},
			Condition: map[string]any{"ArnLike": map[string]any{"ec2:Subnet": subnet}},
		},
		{
			Sid: "BilletPoolLaunchHost", Effect: "Allow",
			Action: ec2.PoolLaunchIAMActions(), Resource: created, Condition: requestTags,
		},
		{Sid: "BilletPoolTag", Effect: "Allow", Action: ec2.PoolTagIAMActions(), Resource: created, Condition: tagging},
		{
			Sid: "BilletPoolTerminate", Effect: "Allow",
			Action: ec2.PoolTerminateIAMActions(), Resource: []string{arn("instance/*")}, Condition: ownedHost,
		},
		// The console is where a joining host writes its key's fingerprint, and on any
		// other instance it is whatever that machine printed, so it is read only on a
		// pool host. GetConsoleOutput scopes by instance and tag, simulated 2026-08-29
		// for the builder's console statement.
		{
			Sid: "BilletPoolConsole", Effect: "Allow",
			Action: ec2.PoolConsoleIAMActions(), Resource: []string{arn("instance/*")}, Condition: ownedHost,
		},
	}
	if pool.InstanceProfileRoleARN != "" {
		out = append(out, Statement{
			Sid: "BilletPoolPassRole", Effect: "Allow",
			Action: []string{"iam:PassRole"}, Resource: []string{pool.InstanceProfileRoleARN},
			Condition: map[string]any{"StringEquals": map[string]any{"iam:PassedToService": "ec2." + suffix}},
		})
	}
	// THE CACHE'S KMS SHAPE, which iam:SimulateCustomPolicy measured (package comment):
	// the key is used only through EC2 in the pool's region, and granted only to an AWS
	// resource, so the role can neither call it directly nor delegate it away.
	if len(pool.KMSKeyARNs) > 0 {
		var keys []string
		for _, key := range pool.KMSKeyARNs {
			if err := requireARN(key, "kms", "key/", partition, pool.Region); err != nil {
				return nil, fmt.Errorf("the pool's KMS key: %w", err)
			}
			if !slices.Contains(keys, key) {
				keys = append(keys, key)
			}
		}
		viaEC2 := map[string]any{"kms:ViaService": "ec2." + pool.Region + "." + suffix}
		out = append(out,
			Statement{
				Sid: "BilletPoolKMSUse", Effect: "Allow",
				Action: ebss3.KMSCryptoIAMActions(), Resource: keys,
				Condition: map[string]any{"StringEquals": viaEC2},
			},
			// AND THE GRANT THROUGH EC2 ALONE, so a controller that may call another
			// service cannot have it grant the key on its behalf.
			Statement{
				Sid: "BilletPoolKMSGrant", Effect: "Allow",
				Action: ebss3.KMSGrantIAMActions(), Resource: keys,
				Condition: map[string]any{
					"StringEquals": viaEC2,
					"Bool":         map[string]any{"kms:GrantIsForAWSResource": "true"},
				},
			},
		)
	}

	return out, nil
}

// launchTagCondition is what a launch's instance and volumes must be tagged with:
// this deployment's owner value, or one of its builders' when a builder shares the
// policy, or in account-wide mode an owner tag of any value. The same values
// createTagCondition admits, asked of every launch rather than only of one that
// sends tags.
//
// AND THE KEY IN EXACTLY BILLET'S SPELLING. IAM matches the tag key inside a
// condition key name case-insensitively, so `aws:RequestTag/sh.billet.owner` alone
// is satisfied by a tag `sh.billet.Owner`, which EC2 keeps as a different key and
// billet's owner-filtered inventory never finds. aws:TagKeys compares values, and
// StringEquals on a value is case-sensitive. Simulated 2026-11-07: billet's own
// keys are allowed; `sh.billet.Owner` in their place, or no owner key, is denied on
// instance/* and volume/*.
func launchTagCondition(owner string, builder bool) map[string]any {
	key := "aws:RequestTag/" + ec2.OwnerTagKey

	var cond map[string]any

	switch {
	case owner == "":
		cond = nullPresent(key)
	case builder:
		cond = map[string]any{"StringLike": map[string]any{
			key: []string{owner, ec2.BuilderOwnerPattern(owner)},
		}}
	default:
		cond = map[string]any{"StringEquals": map[string]any{key: owner}}
	}

	cond["ForAnyValue:StringEquals"] = map[string]any{"aws:TagKeys": []string{ec2.OwnerTagKey}}

	return cond
}

// createTagCondition is the condition on CreateTags: always restricted to
// create-time tagging, and in per-deployment mode also to this deployment's owner
// value in the request tag — so a role cannot stamp another deployment's owner tag
// onto a resource it launches. When a builder shares the policy, the per-build
// builder prefix is allowed too, since the builder tags its own instances with it.
func createTagCondition(owner string, builder bool) map[string]any {
	actions := []string{"RunInstances", "CreateVolume", "CreateSnapshot"}
	if builder {
		// CREATEIMAGE TAGS, AND WITHOUT THIS A BUILD UNDER THIS POLICY SHOULD BE
		// REFUSED OUTRIGHT.
		//
		// `billet ami build` sends a TagSpecification on CreateImage (the owner and
		// the billet that built it), and AWS authorizes create-time tags as a
		// SEPARATE ec2:CreateTags check keyed on ec2:CreateAction — "if the user
		// attempts to create a resource with tags, the request fails if the user
		// does not have permissions to use the ec2:CreateTags action". Under that
		// rule a policy granting ec2:CreateImage while leaving CreateImage out of
		// this list denies the whole call, which would mean the AMI stamp has been
		// unreachable since it landed.
		//
		// MEASURED, 2026-08-29, AND BY BOTH HALVES SEPARATELY. The policy half:
		// iam:SimulateCustomPolicy answers implicitDeny for ec2:CreateTags with
		// ec2:CreateAction=CreateImage without this entry and allowed with it, while
		// CreateAction=RunInstances stays allowed either way. The service half, which
		// a simulation cannot reach — EC2 asked with --dry-run under a role holding
		// this policy, against a real instance carrying the builder owner tag:
		//
		//	without a TagSpecification  DryRunOperation      "would have succeeded"
		//	with one, this entry absent UnauthorizedOperation "not authorized to
		//	                                                   perform: ec2:CreateTags"
		//	with one, this entry present DryRunOperation
		//
		// Same policy, same instance, the only difference being whether tags were
		// sent — and EC2 names ec2:CreateTags in the refusal. So the separate check
		// is real and this entry is what satisfies it.
		//
		// ONLY FOR THE BUILDER, so the three committed terraform renderings do not
		// move. A runtime role holds no ec2:CreateImage at all, so allowing the tag
		// action for a create it cannot perform would grant it nothing.
		actions = append(actions, "CreateImage")
	}

	return createTagConditionFor(owner, builder, actions)
}

// createTagConditionFor is createTagCondition for the create actions named: a role that
// makes only some of the resources a runtime role does is allowed to tag only those.
func createTagConditionFor(owner string, builder bool, actions []string) map[string]any {
	stringEquals := map[string]any{"ec2:CreateAction": actions}
	cond := map[string]any{"StringEquals": stringEquals}
	if owner == "" {
		return cond
	}

	key := "aws:RequestTag/" + ec2.OwnerTagKey
	if builder {
		// StringLike, so the exact owner AND this deployment's builders both
		// match. The builder half is the same pattern the builder statements use
		// and the same one `ami build` stamps, so a role in value mode cannot tag
		// a launch with another deployment's builder value.
		cond["StringLike"] = map[string]any{
			key: []string{owner, ec2.BuilderOwnerPattern(owner)},
		}
	} else {
		stringEquals[key] = owner
	}

	// The cache-owner tag (value "<owner>/<site>") must also stay within this
	// deployment when present, or a role could create a cache volume/snapshot tagged
	// with ANOTHER deployment's cache-owner — which lands in that deployment's
	// cache-owner-filtered listing and wedges its eviction sweep on a resource it
	// cannot delete. IfExists, because RunInstances and the builder set no
	// cache-owner tag and a plain condition on the missing key would deny them.
	cond["StringLikeIfExists"] = map[string]any{
		"aws:RequestTag/" + ebss3.CacheOwnerTagKey: []string{owner + "/*"},
	}

	return cond
}

// builderOwnerCondition matches the builder's own owner value, so the builder's
// permissions reach only builder instances — never a deployment's job instances,
// whatever mode the rest of the policy is in — and in VALUE mode only this
// deployment's builders.
//
// THE PATTERN COMES FROM THE PACKAGE THAT STAMPS IT. A policy and a tagger
// deciding this separately is what let two deployments in one account image,
// terminate, read the console of and stamp each other's builds while every job
// instance stayed isolated (issue #56).
//
// An empty owner is the account-wide mode and yields the bare prefix, reaching
// every builder in the account. That is correct there: the mode has no
// deployment to distinguish and its own documentation says so.
func builderOwnerCondition(owner string) map[string]any {
	return map[string]any{
		"StringLike": map[string]any{
			"aws:ResourceTag/" + ec2.OwnerTagKey: []string{ec2.BuilderOwnerPattern(owner)},
		},
	}
}

// union concatenates action lists preserving first-occurrence order and dropping
// duplicates — ec2 and ebss3 both list ec2:DescribeVolumes, and a policy must not
// name an action twice.
func union(lists ...[]string) []string {
	seen := make(map[string]struct{})

	var out []string

	for _, list := range lists {
		for _, a := range list {
			if _, dup := seen[a]; dup {
				continue
			}

			seen[a] = struct{}{}
			out = append(out, a)
		}
	}

	return out
}

// JSON renders the policy as indented, deterministic JSON. Struct fields marshal
// in declaration order and Go sorts map keys, so the same inputs always produce
// the same bytes — which is what the drift test and the Terraform rendering rely
// on.
func (p Policy) JSON() ([]byte, error) {
	return json.MarshalIndent(p, "", "  ")
}
