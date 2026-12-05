package setup

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/awspolicy"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/deploymentid"
	"github.com/junioryono/billet/internal/provider/ec2"
	"github.com/junioryono/billet/internal/state"
)

// cmdInitIAM prints the IAM policy an ec2 node's role needs, derived from the
// config so the grant matches the deployment exactly.
//
// WHY DERIVE IT RATHER THAN ASK. The permissions a node needs are decided by what
// its config declares — a compute-only node needs the runtime set, a cache node
// adds EBS and S3, a spot node adds its queue, an instance profile adds PassRole.
// A hand-written policy drifts from the config the day either changes; this reads
// the config and emits precisely what that config will exercise, scoped to the
// resources it names. `--builder` adds what `billet ami build` needs beyond a
// node's runtime — snapshotting an image, tagging it at create, reading the
// verifier's console, and stamping the contract a verified image proved.
//
// TWO IDENTIFIERS THE CONFIG HOLDS ARE NOT ARNS, and IAM scoping needs ARNs:
// node.ec2.instance_profile is an instance-profile NAME (the role it contains may
// be named differently), and node.ebs_s3.kms_key_id may be a bare key id or an
// alias. So --role-arn and --kms-key-arn supply those exact ARNs; without them a
// policy would be scoped to the wrong thing or to everything.
func cmdInitIAM(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet init iam", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	builder := fs.Bool("builder", false,
		"also grant what `billet ami build` needs: ec2:CreateImage, tagging the image it "+
			"creates, ec2:GetConsoleOutput to read the verification's report, and the "+
			"ec2:CreateTags that stamps a verified image's contract")
	payloadBucket := fs.String("payload-bucket", "",
		"the S3 bucket `billet ami build --payload-bucket` stages the shared installers in, "+
			"needed once they outgrow EC2's user-data limit; grants put, get and delete on the "+
			"object names billet writes there and nothing else (requires --builder)")
	builderSubnet := fs.String("builder-subnet", "",
		"the subnet `billet ami build --subnet` launches into, when it is not node.ec2's "+
			"(requires --builder); the launch grant names it beside node.ec2.subnet_id")
	builderGroup := fs.String("builder-security-group", "",
		"the security group `billet ami build --security-group` attaches, when it is not one "+
			"of node.ec2's (requires --builder); the launch grant names it beside them")
	roleARN := fs.String("role-arn", "",
		"the IAM role ARN the instance_profile contains, for iam:PassRole scoping")
	var kmsKeys keyARNs
	fs.Var(&kmsKeys, "kms-key-arn",
		"the full KMS key ARN, when the configured key is a bare id or alias — "+
			"node.ebs_s3.kms_key_id for an ec2 node, node.codebuild.jit_kms_key_id for a "+
			"codebuild one; with --pool, a customer-managed key the pool's hosts' volumes are "+
			"encrypted under, repeated for each")
	deployment := fs.String("deployment", "",
		"this deployment's identity, scoping the policy to only its own resources "+
			"(defaults to the id in the config's state directory)")
	accountWide := fs.Bool("account-wide", false,
		"scope by tag presence instead of the deployment id — only safe when this is "+
			"the single billet deployment in the account")
	account := fs.String("account", "",
		"the 12-digit AWS account id the project and its log group live in (codebuild "+
			"only) — `aws sts get-caller-identity --query Account --output text`")
	buildRole := fs.Bool("build-role", false,
		"print the policy for the BUILD's own service role instead of the node's "+
			"(codebuild only) — the role a build runs AS, so every permission in it is "+
			"one the workflow holds")
	controllerSweep := fs.Bool("controller-sweep", false,
		"print the policy the CONTROL PLANE's role needs to sweep staged runner "+
			"registrations a dead node left under this node's parameter path (codebuild "+
			"only) — list and delete under the path, nothing else")

	pool := fs.Bool("pool", false,
		"print the policy the CONTROL PLANE's role needs to order, read and release "+
			"server.pool.aws_metal's hosts (launch, describe, console read and terminate, each "+
			"scoped to the pool's own tag, subnet, groups and images) instead of a node's; "+
			"--role-arn names the role inside aws_metal.instance_profile, and --kms-key-arn a "+
			"customer-managed key the hosts' volumes are encrypted under")

	withoutHomes := fs.Bool("without-homes", false,
		"leave the control plane's EFS homes grant out of the node policy, for a fleet whose "+
			"Terraform attaches it as a managed policy of its own (the homes module does)")
	homesClient := fs.Bool("homes-client", false,
		"print the policy the homes CLIENT role (server.workspaces.homes.efs.client_role_arn) carries "+
			"instead of a node's: mount and write the homes file system only through an access point, "+
			"which every workspace's credential narrows again to its owner's (#1177)")

	controlPlaneHomes := fs.Bool("control-plane-homes", false,
		"print the CONTROL PLANE's grant for owners' EFS homes alone, from a config whose "+
			"server.workspaces.homes is on efs and which may have no node: block: make, describe and "+
			"tag access points and read the file system, its policy and its mount targets on the one "+
			"file system, and assume the client role (#1176, #1177)")

	controlPlaneSealing := fs.Bool("control-plane-sealing", false,
		"print the CONTROL PLANE's grant for its sealing keys held in AWS KMS alone (#1024, #1060): "+
			"kms:Decrypt, kms:Encrypt and kms:GenerateDataKey on exactly the keys the ledger's registry "+
			"names that values still wait on, read from the ledger this config names")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return fmt.Errorf("load %s: %w", *cfgPath, err)
	}

	if *controlPlaneSealing {
		if *controlPlaneHomes || *homesClient || *withoutHomes || *pool || *builder || *payloadBucket != "" ||
			*builderSubnet != "" || *builderGroup != "" || *roleARN != "" || len(kmsKeys) > 0 || *deployment != "" ||
			*accountWide || *account != "" || *buildRole || *controllerSweep {
			return errors.New("--control-plane-sealing prints the control plane's sealing grant alone, read from " +
				"its ledger, and takes no other flag")
		}

		return printControlPlaneSealingIAM(ctx, env, cfg)
	}

	if *controlPlaneHomes {
		if *homesClient || *pool || *builder || *payloadBucket != "" || *builderSubnet != "" || *builderGroup != "" ||
			*roleARN != "" || len(kmsKeys) > 0 || *deployment != "" || *accountWide || *account != "" ||
			*buildRole || *controllerSweep {
			return errors.New("--control-plane-homes prints the control plane's homes grant alone, and takes no other " +
				"flag")
		}

		return printControlPlaneHomesIAM(env, cfg)
	}

	if *homesClient {
		if *pool || *builder || *payloadBucket != "" || *builderSubnet != "" || *builderGroup != "" ||
			*roleARN != "" || len(kmsKeys) > 0 || *deployment != "" || *accountWide || *account != "" ||
			*buildRole || *controllerSweep {
			return errors.New("--homes-client prints the homes client role's policy alone, and takes no other flag")
		}

		return printHomesClientIAM(env, cfg)
	}

	if *pool {
		if *builder || *payloadBucket != "" || *builderSubnet != "" || *builderGroup != "" ||
			*account != "" || *buildRole || *controllerSweep {
			return errors.New("--pool prints the control plane's pool grant alone; it takes --role-arn, " +
				"--kms-key-arn, --deployment and --account-wide, and no flag of a node's or a builder's")
		}

		return printPoolIAM(env, cfg, *roleARN, kmsKeys, *deployment, *accountWide)
	}

	if len(kmsKeys) > 1 {
		return errors.New("--kms-key-arn names one key for a node; it is repeated only with --pool")
	}
	kmsKeyARN := new(string)
	if len(kmsKeys) == 1 {
		*kmsKeyARN = kmsKeys[0]
	}

	if cfg.Node == nil {
		return errors.New("`billet init iam` describes a node's AWS role and this config " +
			"declares no `node:` block at all, so there is no backend to describe one for")
	}

	// THE REFUSAL NAMES WHAT DOES APPLY, because the gate is no longer about one
	// backend: it asks whether the node's compute runs on this machine, and an
	// operator who reaches it needs to know which providers it is asking about rather
	// than being told what theirs is not.
	// A FIRECRACKER NODE ON EC2 CALLS ONE AWS API, its site's ebs-s3 store, which it
	// reaches with its instance profile, a pool host's or a configured node's, on metal
	// or a nested-virtualisation type (ADR-030, #1030).
	if cfg.Node.Provider == config.ProviderFirecracker && cfg.Node.EBSS3 != nil {
		if *builder || *payloadBucket != "" || *builderSubnet != "" || *builderGroup != "" ||
			*roleARN != "" || *buildRole || *controllerSweep || *account != "" {
			return errors.New("a Firecracker node's role holds its cache store alone; it takes " +
				"--kms-key-arn, --deployment and --account-wide, and no flag of an ec2 node's or a builder's")
		}

		return printMetalCacheIAM(env, cfg, *kmsKeyARN, *deployment, *accountWide)
	}

	if cfg.Node.Provider.RunsOnHost() {
		return fmt.Errorf("`billet init iam` describes a REMOTE node's role, but node.provider "+
			"is %s, which runs work on this host — an IAM policy is only meaningful for a "+
			"backend that calls an AWS API, which means %s or %s, or a firecracker node "+
			"with node.ebs_s3 on EC2",
			cfg.Node.Provider, config.ProviderEC2, config.ProviderCodeBuild)
	}

	// A CODEBUILD NODE IS A DIFFERENT PRINCIPAL WITH A DIFFERENT BOUNDARY, so it gets
	// its own path rather than a flag on the ec2 one. The ec2 statements are scoped by
	// an owner TAG on each instance; a CodeBuild build cannot be tagged at all, so the
	// boundary is the project ARN plus the parameter path — and the deployment
	// identity, which every ec2 condition turns on, appears in none of it.
	if cfg.Node.Provider == config.ProviderCodeBuild {
		if *controllerSweep {
			return printCodeBuildSweepIAM(env, cfg, *buildRole, *kmsKeyARN, *account)
		}

		return printCodeBuildIAM(env, cfg, *buildRole, *kmsKeyARN, *account)
	}

	if *controllerSweep {
		return fmt.Errorf("--controller-sweep describes the control plane's grant over a codebuild "+
			"node's parameter path, and node.provider is %s", cfg.Node.Provider)
	}

	if cfg.Node.EC2 == nil {
		return errors.New("`billet init iam` needs node.ec2 for an ec2 node")
	}

	owner, err := resolveDeploymentOwner(cfg, *deployment, *accountWide)
	if err != nil {
		return err
	}

	in, err := iamInputsFromConfig(cfg, *builder, *roleARN, *kmsKeyARN, *payloadBucket)
	if err != nil {
		return err
	}

	if *withoutHomes {
		in.Homes = nil
	}

	in.Network, err = launchNetwork(cfg.Node.EC2, *builder, *builderSubnet, *builderGroup)
	if err != nil {
		return err
	}

	in.Owner = owner

	policy, err := in.Build()
	if err != nil {
		return err
	}

	body, err := policy.JSON()
	if err != nil {
		return fmt.Errorf("render the policy: %w", err)
	}

	fmt.Fprintln(env.Stdout, string(body))

	return nil
}

// printMetalCacheIAM prints the role a Firecracker node's instance profile carries on
// EC2, a pool host's or a configured node's: its site's ebs-s3 store, and attaching that
// store's volumes to its own instance (ADR-030). It launches nothing, so it is NoCompute.
// A node that is no pool host attaches to itself only once its instance carries the
// node-owner tag, which it says on stderr, since the policy is the document on stdout.
func printMetalCacheIAM(env cli.Env, cfg *config.Config, kmsKeyARN, deployment string, accountWide bool) error {
	owner, err := resolveDeploymentOwner(cfg, deployment, accountWide)
	if err != nil {
		return err
	}

	store := cfg.Node.EBSS3
	key := kmsKeyARN
	if key == "" {
		key = store.KMSKeyID
	}
	if key != "" && !strings.HasPrefix(key, "arn:") {
		return fmt.Errorf("node.ebs_s3.kms_key_id is %q, which is not a key ARN; IAM resource "+
			"scoping needs the full ARN, so pass --kms-key-arn arn:aws:kms:<region>:<account>:key/<id> "+
			"(the EBS config may keep the short form)", key)
	}

	in := awspolicy.Inputs{
		Owner:      owner,
		Partition:  awspolicy.PartitionForRegion(store.Region),
		Region:     store.Region,
		NoCompute:  true,
		Cache:      &awspolicy.Cache{Bucket: store.Bucket, Prefix: store.Prefix, KMSKeyARN: key},
		SelfAttach: true,
	}

	policy, err := in.Build()
	if err != nil {
		return err
	}

	body, err := policy.JSON()
	if err != nil {
		return fmt.Errorf("render the policy: %w", err)
	}

	fmt.Fprintln(env.Stdout, string(body))
	fmt.Fprintf(env.Stderr, "a node that is no pool host attaches its cache volumes to itself only once its own "+
		"instance carries the tag %s=%s (a pool host carries %s instead)\n", ec2.NodeOwnerTagKey, owner,
		ec2.PoolOwnerTagKey)

	return nil
}

// printPoolIAM prints the control plane's grant over its AWS pool
// (ADR-030): a NoCompute policy carrying the pool statements and nothing else, scoped
// to this deployment's pool-owner tag.
//
// A CUSTOMER-MANAGED KEY IS NOT IN THE CONFIG: the hosts' volumes are encrypted under
// their image's key or the account's EBS default, so --kms-key-arn names it when it is
// not AWS's own aws/ebs, which needs no grant.
func printPoolIAM(env cli.Env, cfg *config.Config, roleARN string, kmsKeys []string, deployment string,
	accountWide bool,
) error {
	var metal *config.PoolAWSMetal
	if cfg.Server != nil && cfg.Server.Pool != nil {
		metal = cfg.Server.Pool.AWSMetal
	}
	if metal == nil {
		return errors.New("--pool describes the grant over server.pool.aws_metal's hosts, and this config " +
			"names no server.pool.aws_metal")
	}

	switch {
	case metal.InstanceProfile != "" && roleARN == "":
		return fmt.Errorf("server.pool.aws_metal.instance_profile is %q, an instance-profile name, not the "+
			"IAM role ARN iam:PassRole must be scoped to; pass --role-arn arn:aws:iam::<account>:role/<role> "+
			"(the role that instance profile contains)", metal.InstanceProfile)
	case metal.InstanceProfile == "" && roleARN != "":
		return errors.New("--role-arn is only meaningful when server.pool.aws_metal names an " +
			"instance_profile; this config does not, so no iam:PassRole is needed")
	}

	owner, err := resolveDeploymentOwner(cfg, deployment, accountWide)
	if err != nil {
		return err
	}

	images := make([]string, 0, len(metal.Images))
	for _, arch := range slices.Sorted(maps.Keys(metal.Images)) {
		if !slices.Contains(images, metal.Images[arch]) {
			images = append(images, metal.Images[arch])
		}
	}

	in := awspolicy.Inputs{
		Owner:     owner,
		Partition: awspolicy.PartitionForRegion(metal.Region),
		NoCompute: true,
		Pool: &awspolicy.Pool{
			Region: metal.Region, SubnetID: metal.SubnetID, SecurityGroupIDs: metal.SecurityGroupIDs,
			Images: images, InstanceProfileRoleARN: roleARN, KMSKeyARNs: kmsKeys,
		},
	}

	policy, err := in.Build()
	if err != nil {
		return err
	}

	body, err := policy.JSON()
	if err != nil {
		return fmt.Errorf("render the policy: %w", err)
	}

	fmt.Fprintln(env.Stdout, string(body))

	return nil
}

// keyARNs is a flag that may be repeated, each value one key's ARN.
type keyARNs []string

func (k *keyARNs) String() string { return strings.Join(*k, ",") }

func (k *keyARNs) Set(v string) error {
	*k = append(*k, v)

	return nil
}

// resolveDeploymentOwner determines the deployment identity the policy is scoped
// to, so it isolates this deployment from any other billet deployment in the
// account. Precedence: --deployment with --account-wide is refused as
// contradictory; --account-wide then wins (explicit opt-out to the per-account
// boundary, so it overrides an id that happens to be on disk); then an explicit
// --deployment; then the id already in the config's state directory (a control
// plane mints it on first run, a node adopts it at enrollment). With none of
// those the command refuses rather than silently generating a per-account policy.
func resolveDeploymentOwner(cfg *config.Config, flag string, accountWide bool) (string, error) {
	// The two explicit choices conflict: --deployment scopes to a value, --account-wide
	// to tag presence. Refuse rather than silently pick one.
	if flag != "" && accountWide {
		return "", errors.New("--deployment and --account-wide are contradictory: one scopes the " +
			"policy to a deployment value, the other to tag presence — pass only one")
	}

	// --account-wide is an explicit opt-out to the per-account boundary, so it wins
	// over an id that happens to be on disk; otherwise the flag would do nothing on
	// an enrolled host.
	if accountWide {
		return "", nil
	}

	if flag != "" {
		if err := deploymentid.Validate(flag); err != nil {
			return "", fmt.Errorf("--deployment: %w", err)
		}

		return flag, nil
	}

	for _, dir := range cfg.DeploymentStateDirs() {
		id, found, err := state.PeekDeploymentID(dir)
		if err != nil {
			return "", err
		}
		if found {
			return id, nil
		}
	}

	return "", errors.New("could not determine this deployment's identity: it is not in the " +
		"config's state directory yet and no --deployment was given. Run `billet server` once to " +
		"mint it (or `billet ca issue`/enroll a node), then re-run; or pass --deployment <id>. To " +
		"scope the policy by tag presence instead — only safe if this is the single billet " +
		"deployment in the account — pass --account-wide")
}

// launchNetwork is every subnet and security group the node's launches use: the
// config's subnet, its trusted and untrusted groups, and a builder's own when it
// names one. The launch grant reaches these and nothing else in the account (#779),
// so a builder launching somewhere the config does not name says so here or is
// refused at RunInstances.
func launchNetwork(
	ec2cfg *config.EC2Config, builder bool, builderSubnet, builderGroup string,
) (*awspolicy.Network, error) {
	if !builder && (builderSubnet != "" || builderGroup != "") {
		return nil, errors.New("--builder-subnet and --builder-security-group are only " +
			"meaningful with --builder: they name where `billet ami build` launches")
	}

	n := &awspolicy.Network{SubnetIDs: []string{ec2cfg.SubnetID}}
	if builderSubnet != "" && builderSubnet != ec2cfg.SubnetID {
		n.SubnetIDs = append(n.SubnetIDs, builderSubnet)
	}

	for _, g := range append(append(append([]string{}, ec2cfg.SecurityGroupIDs...),
		ec2cfg.UntrustedSecurityGroupIDs...), builderGroup) {
		if g != "" && !slices.Contains(n.SecurityGroupIDs, g) {
			n.SecurityGroupIDs = append(n.SecurityGroupIDs, g)
		}
	}

	return n, nil
}

// iamInputsFromConfig reads the deployment's shape out of the loaded config,
// resolving the two identifiers that must be ARNs from their flags.
func iamInputsFromConfig(
	cfg *config.Config, builder bool, roleARN, kmsKeyARN, payloadBucket string,
) (awspolicy.Inputs, error) {
	ec2cfg := cfg.Node.EC2

	in := awspolicy.Inputs{
		Partition: awspolicy.PartitionForRegion(ec2cfg.Region),
		Region:    ec2cfg.Region,
		Builder:   builder,
	}

	// THE PAYLOAD BUCKET IS A FLAG BECAUSE IT IS NOT IN THE CONFIG. It is an
	// argument to `billet ami build`, not something billet.yaml names, so this
	// command cannot derive it — and a build that stages installers without the
	// grant fails fetching its own payload.
	if payloadBucket != "" {
		if !builder {
			return awspolicy.Inputs{}, errors.New("--payload-bucket is only meaningful with " +
				"--builder: it is where `billet ami build` stages the shared installers, and " +
				"nothing else billet does touches that bucket")
		}

		// THE RULE THE STAGER ITSELF ENFORCES, asked of the package that performs
		// the request. A dot is the case worth catching: legal in S3, unusable
		// here, because the virtual-hosted host it produces is not covered by
		// S3's wildcard certificate. Printing a policy for a bucket the build
		// will refuse is a grant that reads correctly and never works.
		if err := ec2.CheckPayloadBucket(payloadBucket); err != nil {
			return awspolicy.Inputs{}, fmt.Errorf("--payload-bucket: %w", err)
		}

		in.Payload = &awspolicy.Payload{Bucket: payloadBucket}
	}

	// PassRole is needed only when the config names an instance profile, and it
	// must be scoped to the ROLE that profile contains — which the config does not
	// hold. The name is not the ARN, so --role-arn is required rather than guessed.
	switch {
	case ec2cfg.InstanceProfile != "":
		if roleARN == "" {
			return awspolicy.Inputs{}, fmt.Errorf("this config names node.ec2.instance_profile %q, "+
				"which is an instance-profile name, not the IAM role ARN iam:PassRole must be scoped "+
				"to; pass --role-arn arn:aws:iam::<account>:role/<role> (the role that instance "+
				"profile contains)", ec2cfg.InstanceProfile)
		}

		in.InstanceProfileRoleARN = roleARN
	case roleARN != "":
		return awspolicy.Inputs{}, errors.New("--role-arn is only meaningful when the config names " +
			"node.ec2.instance_profile; this config does not, so no iam:PassRole is needed")
	}

	if cfg.Node.EBSS3 == nil && kmsKeyARN != "" {
		return awspolicy.Inputs{}, errors.New("--kms-key-arn is only meaningful when the config " +
			"names node.ebs_s3 (the cache that uses a KMS-encrypted volume); this config has no " +
			"cache, so no KMS statement is needed")
	}

	if cfg.Node.EBSS3 != nil {
		key := kmsKeyARN
		if key == "" {
			key = cfg.Node.EBSS3.KMSKeyID
		}

		if key != "" && !strings.HasPrefix(key, "arn:") {
			return awspolicy.Inputs{}, fmt.Errorf("node.ebs_s3.kms_key_id is %q, which is not a key "+
				"ARN; IAM resource scoping needs the full ARN, so pass --kms-key-arn "+
				"arn:aws:kms:<region>:<account>:key/<id> (the EBS config may keep the short form)", key)
		}

		in.Cache = &awspolicy.Cache{
			Bucket:    cfg.Node.EBSS3.Bucket,
			Prefix:    cfg.Node.EBSS3.Prefix,
			KMSKeyARN: key,
		}
	}

	if ec2cfg.Spot {
		arn, err := sqsQueueARN(ec2cfg.InterruptionQueueURL, in.Partition, ec2cfg.Region)
		if err != nil {
			return awspolicy.Inputs{}, err
		}

		in.SpotQueueARN = arn
	}

	// THE IDENTITY STORE, WHEN THIS DEPLOYMENT USES ONE.
	//
	// A CONTROL-PLANE GRANT, and it appears here because the recommended AWS
	// topology gives the controller the fleet's instance profile — so one role
	// carries both. A deployment whose controller has a role of its own gets a
	// policy with this and nothing else, exactly as `backup` already does.
	if ssm := cfg.Server.IdentitySSM(); ssm != nil {
		key := ssm.KMSKeyID
		if key != "" && !strings.HasPrefix(key, "arn:") {
			return awspolicy.Inputs{}, fmt.Errorf(
				"server.identity.aws_ssm.kms_key_id is %q, which is not a key ARN; IAM resource "+
					"scoping needs the full ARN, so pass --kms-key-arn "+
					"arn:aws:kms:<region>:<account>:key/<id> (the identity config may keep the "+
					"short form)", key)
		}

		in.Identity = &awspolicy.Identity{Prefix: ssm.Prefix, KMSKeyARN: key}

		// THE REGION FOR THE kms:ViaService CONDITION comes from the identity block
		// rather than from the compute one: a deployment whose controller and fleet
		// are in different regions would otherwise confine the key to a service
		// endpoint nothing calls.
		if key != "" && in.Region == "" {
			in.Region = ssm.Region
		}
	}

	// THE BROWSER CONTEXT STORE, WHEN IT IS A BUCKET (#1023): a control-plane grant
	// like the identity store's, since only a controller seals and keeps a version.
	if cfg.Server != nil && cfg.Server.Browsers != nil {
		if s3 := cfg.Server.Browsers.Contexts.ContextStoreS3(); s3 != nil && s3.Endpoint == "" {
			if s3.KMSKeyID != "" && !strings.HasPrefix(s3.KMSKeyID, "arn:") {
				return awspolicy.Inputs{}, fmt.Errorf("server.browsers.contexts.store.s3.kms_key_id is %q, which "+
					"is not a key ARN; IAM resource scoping needs the full ARN", s3.KMSKeyID)
			}

			in.BrowserContexts = &awspolicy.BrowserContexts{Bucket: s3.Bucket, Prefix: s3.Prefix, Region: s3.Region,
				KMSKeyARN: s3.KMSKeyID}
		}
	}

	// OWNERS' HOMES ON EFS (#1176, #1177): a control-plane grant, since only a controller
	// makes an access point and mints a credential; a node holds only what it is handed.
	if cfg.HomesBackend() == config.HomesEFS {
		arn, err := homesFileSystemARN(*cfg.Server.Workspaces.Homes.EFS)
		if err != nil {
			return awspolicy.Inputs{}, err
		}

		in.Homes = &awspolicy.Homes{FileSystemARN: arn, ClientRoleARN: cfg.Server.Workspaces.Homes.EFS.ClientRoleARN}
	}

	return in, nil
}

// printControlPlaneHomesIAM prints a control plane's grant for its EFS homes alone, for a
// controller that runs no node and so has no node policy to carry it.
func printControlPlaneHomesIAM(env cli.Env, cfg *config.Config) error {
	if cfg.HomesBackend() != config.HomesEFS {
		return errors.New("--control-plane-homes needs server.workspaces.homes on efs")
	}

	e := *cfg.Server.Workspaces.Homes.EFS

	arn, err := homesFileSystemARN(e)
	if err != nil {
		return err
	}

	policy, err := awspolicy.Inputs{Partition: awspolicy.PartitionForRegion(e.Region), NoCompute: true,
		Homes: &awspolicy.Homes{FileSystemARN: arn, ClientRoleARN: e.ClientRoleARN}}.Build()
	if err != nil {
		return err
	}

	body, err := policy.JSON()
	if err != nil {
		return fmt.Errorf("render the policy: %w", err)
	}

	fmt.Fprintln(env.Stdout, string(body))

	return nil
}

// printControlPlaneSealingIAM prints a control plane's grant for its sealing keys held in
// AWS KMS, read from the ledger's own registry rather than typed again (#1060).
//
// THE KEYS VALUES WAIT ON, as a backup judges them: every key in KMS the registry has not
// retired, and a retired one the ledger still wraps a data key under or whose use was not
// read, since a ledger writer can put a data key back under a retired key. A retired key
// that wraps nothing is left out, because its retirement told the operator it may be
// destroyed. A data key naming a key the registry does not hold is refused, as `billet
// sealing key status` refuses it: a grant written without that key could not open it.
func printControlPlaneSealingIAM(ctx context.Context, env cli.Env, cfg *config.Config) error {
	if cfg.Server == nil {
		return errors.New("--control-plane-sealing describes a control plane's grant, and this config has no " +
			"server: block")
	}

	a, closeDB, err := app.OpenReportWith(ctx, cfg)
	if err != nil {
		return err
	}
	defer closeDB()

	keys, dangling, err := a.SealingKeysInUse(ctx)
	if err != nil {
		return err
	}

	if len(dangling) > 0 {
		return fmt.Errorf("the ledger holds data keys wrapped under %q, which its registry does not name; "+
			"`billet sealing key status` says more, and no grant is printed until that is resolved", dangling)
	}

	var arns []string

	for i := range keys {
		k := &keys[i]

		switch k.Provider {
		case alloc.SealingAWSKMS:
			if app.WaitedOn(*k) {
				arns = append(arns, k.Ref)
			}
		case alloc.SealingLocal:
		default:
			// A PROVIDER BILLET DOES NOT KNOW could hold a key in KMS by another name: a grant
			// written without it is could-not-tell, never a grant of everything values need.
			return fmt.Errorf("the ledger names sealing key %s with a provider this billet does not know (%q), so "+
				"whether its control plane needs a grant for it cannot be told; no grant is printed", k.ID, k.Provider)
		}
	}

	if len(arns) == 0 {
		return errors.New("the ledger names no sealing key held in AWS KMS that values wait on, so its control " +
			"plane needs no KMS grant for sealing yet; a key file under the identity directory needs none. Before " +
			"`billet sealing key init --kms` or `key rotate --kms`, grant the new key first (its ARN in the " +
			"Terraform module's sealing_kms_key_arns, or the statement in docs/operating/sealing.md): both ask KMS " +
			"for a data key under it before the ledger names it")
	}

	slices.Sort(arns)
	arns = slices.Compact(arns)

	// THE PARTITION IS THE KEYS' OWN, which every resource of the grant shares; a key in
	// another partition is refused by the build.
	partition, _, _ := strings.Cut(strings.TrimPrefix(arns[0], "arn:"), ":")

	policy, err := awspolicy.Inputs{Partition: partition, NoCompute: true,
		Sealing: &awspolicy.Sealing{KMSKeyARNs: arns}}.Build()
	if err != nil {
		return err
	}

	body, err := policy.JSON()
	if err != nil {
		return fmt.Errorf("render the policy: %w", err)
	}

	// A POLICY CUT SHORT IS NO POLICY: an automation reading it must see the failure.
	if _, err := fmt.Fprintln(env.Stdout, string(body)); err != nil {
		return fmt.Errorf("write the policy: %w", err)
	}

	// THE TERRAFORM MODULE TAKES AT MOST maxModuleSealingKeys, which bounds its policy; the
	// statement printed is whole either way, and retiring previous keys brings it back
	// within the module.
	if len(arns) > maxModuleSealingKeys {
		fmt.Fprintf(env.Stderr, "billet: %d sealing keys in KMS are granted, and the Terraform module's "+
			"sealing_kms_key_arns takes at most %d: retire the previous keys that wrap nothing (`billet sealing key "+
			"retire`), or attach this statement to the control plane's role yourself\n", len(arns),
			maxModuleSealingKeys)
	}

	return nil
}

// maxModuleSealingKeys is the most sealing keys the Terraform modules' sealing_kms_key_arns
// takes (their variables' validation).
const maxModuleSealingKeys = 16

// printHomesClientIAM prints the homes client role's own policy, for the file system the
// config names.
func printHomesClientIAM(env cli.Env, cfg *config.Config) error {
	if cfg.HomesBackend() != config.HomesEFS {
		return errors.New("--homes-client needs server.workspaces.homes on efs")
	}

	arn, err := homesFileSystemARN(*cfg.Server.Workspaces.Homes.EFS)
	if err != nil {
		return err
	}

	policy, err := awspolicy.HomesClientPolicy(arn)
	if err != nil {
		return err
	}

	body, err := policy.JSON()
	if err != nil {
		return fmt.Errorf("render the policy: %w", err)
	}

	fmt.Fprintln(env.Stdout, string(body))

	return nil
}

// homesFileSystemARN is the homes file system's ARN, in the client role's account. ITS
// ACCOUNT IS THE ROLE'S: billet's file-system policy denies and never allows, so a role
// in another account could never mount it, and a file system there is none billet
// serves.
func homesFileSystemARN(e config.EFSHomesConfig) (string, error) {
	fields := strings.SplitN(e.ClientRoleARN, ":", 6)
	if len(fields) != 6 || !awsAccountID.MatchString(fields[4]) {
		return "", fmt.Errorf("server.workspaces.homes.efs.client_role_arn %q names no account", e.ClientRoleARN)
	}

	return fmt.Sprintf("arn:%s:elasticfilesystem:%s:%s:file-system/%s", fields[1], e.Region, fields[4],
		e.FileSystemID), nil
}

// awsAccountID matches a 12-digit AWS account id; sqsQueueName matches the SQS
// queue-name grammar (alphanumerics, hyphen and underscore, up to 80 chars, with
// an optional .fifo suffix). Both guard against a malformed URL producing a
// wrong-but-plausible ARN.
var (
	awsAccountID = regexp.MustCompile(`^\d{12}$`)
	sqsQueueName = regexp.MustCompile(`^(?:[A-Za-z0-9_-]{1,80}|[A-Za-z0-9_-]{1,75}\.fifo)$`)
)

// sqsQueueARN turns a validated SQS queue URL into its ARN, scoped to that one
// queue rather than every queue in the account.
//
// THE REGION COMES FROM THE CONFIG, NOT THE HOST. config already proved the queue
// is in node.ec2.region AND in that region's partition, and within that the host
// still varies — sqs.<region>.<suffix>, a legacy <region>.queue.<suffix>, or a VPC
// endpoint under .sqs.<region>.vpce.<suffix> — so only the ACCOUNT and NAME are read
// from the URL path, which is the same across all of them, and both are checked
// against their grammars.
//
// THE PARTITION HERE AND THE SUFFIX THERE COME FROM THE SAME REGION, which is the
// point rather than a coincidence: this renders arn:aws-cn:sqs:... for a cn- region,
// and a validator that admitted the commercial host for one would authorise a queue
// the node then failed to resolve.
func sqsQueueARN(queueURL, partition, region string) (string, error) {
	u, err := url.Parse(queueURL)
	if err != nil {
		return "", fmt.Errorf("parse the interruption queue URL: %w", err)
	}

	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) != 2 {
		return "", fmt.Errorf("interruption queue URL path %q is not /<account>/<name>", u.Path)
	}

	account, name := parts[0], parts[1]
	if !awsAccountID.MatchString(account) {
		return "", fmt.Errorf("interruption queue URL account %q is not a 12-digit AWS account id", account)
	}
	if !sqsQueueName.MatchString(name) {
		return "", fmt.Errorf("interruption queue URL name %q is not a valid SQS queue name", name)
	}

	return fmt.Sprintf("arn:%s:sqs:%s:%s:%s", partition, region, account, name), nil
}
