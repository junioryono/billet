// Package workspaces is `billet workspaces`: an operator's view of the workspaces
// and goldens a control plane runs (ADR-017), and the explicit requests an operator
// may make of them. Every request is recorded in the ledger, where the control
// plane's workspace controller carries it out; nothing here reaches a node.
//
// An owner's own commands are `billet ws` (#517).
package workspaces

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// listLimit is how many workspaces or goldens a listing shows.
const listLimit = 500

// Run is `billet workspaces`.
func Run(ctx context.Context, env cli.Env, args []string) error {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return list(ctx, env, args)
	}

	switch args[0] {
	case "ls", "list":
		return list(ctx, env, args[1:])
	case "show":
		return show(ctx, env, args[1:])
	case "destroy":
		return destroy(ctx, env, args[1:])
	case "suspend":
		return suspend(ctx, env, args[1:])
	case "resume":
		return resume(ctx, env, args[1:])
	case "force-gone":
		return forceGone(ctx, env, args[1:])
	case "forget-store":
		return forgetStore(ctx, env, args[1:])
	case "goldens":
		return goldens(ctx, env, args[1:])
	case "secrets":
		return secrets(ctx, env, args[1:])
	case "unshare":
		return unshare(ctx, env, args[1:])
	}

	return fmt.Errorf("unknown workspaces command %q; try ls, show, suspend, resume, destroy, force-gone, "+
		"forget-store, goldens, secrets or unshare", args[0])
}

func list(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet workspaces ls", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	all := fs.Bool("all", false, "include destroyed and failed workspaces")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	a, _, closeDB, err := app.OpenOperator(ctx, *cfgPath)
	if err != nil {
		return err
	}
	defer closeDB()

	list, err := a.Workspaces(ctx, *all, listLimit)
	if err != nil {
		return err
	}

	if len(list) == 0 {
		fmt.Fprintln(env.Stdout, "No workspaces.")

		return nil
	}

	w := tabwriter.NewWriter(env.Stdout, 0, 0, 3, ' ', 0)
	fmt.Fprintln(w, "WORKSPACE\tNAME\tOWNER\tREPOSITORY\tSTATE\tREQUEST\tCOMPUTE\tIDLE WARNED")

	for idx := range list {
		ws := &list[idx]
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", ws.ID, ws.Name, ws.Organisation+"/"+ws.Owner,
			ws.Repository, ws.ShownState(), dash(string(ws.Request)), dash(ws.CurrentCompute), dash(ws.IdleWarnedAt))
	}

	return w.Flush()
}

func show(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet workspaces show", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)

	id, err := oneID(fs, args, "billet workspaces show <workspace>")
	if err != nil {
		return err
	}

	// ONE READ OF THE CONFIGURATION, which opens the ledger and says what a start omits.
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}

	a, _, closeDB, err := app.OpenOperatorWith(ctx, cfg)
	if err != nil {
		return err
	}
	defer closeDB()

	ws, err := a.Workspace(ctx, id)
	if err != nil {
		return err
	}

	computes, err := a.WorkspaceComputesOf(ctx, id)
	if err != nil {
		return err
	}

	gens, err := a.Generations(ctx, id)
	if err != nil {
		return err
	}

	shares, err := a.WorkspaceShares(ctx, id)
	if err != nil {
		return err
	}

	events, err := a.WorkspaceShareEvents(ctx, id, shareEventsShown)
	if err != nil {
		return err
	}

	printWorkspace(env.Stdout, ws, computes, gens)
	printAgentHosts(env.Stdout, agentHostsOf(ctx, a, ws, workspacesNetworkOf(cfg)))
	printDenied(env.Stdout, workspacesNetworkOf(cfg))
	printShares(env.Stdout, shares, events)

	return nil
}

func printWorkspace(out io.Writer, ws workspace.Workspace, computes []workspace.Compute, gens []workspace.Generation) {
	fmt.Fprintf(out, "Workspace %s (%s)\n", ws.ID, ws.Name)
	fmt.Fprintf(out, "  owner:       %s in %s\n", ws.Owner, ws.Organisation)
	fmt.Fprintf(out, "  repository:  %s\n", ws.Repository)
	fmt.Fprintf(out, "  golden:      %s\n", ws.GoldenID)
	fmt.Fprintf(out, "  state:       %s\n", ws.ShownState())
	fmt.Fprintf(out, "  network:     %s\n", describeNetwork(ws.Network))

	if storage := ws.DestroyProof.Describe(); storage != "" {
		fmt.Fprintf(out, "  storage:     %s\n", storage)
	}

	if ws.Request != workspace.RequestNone {
		fmt.Fprintf(out, "  request:     %s, by %s at %s\n", ws.Request, ws.RequestedBy, ws.RequestedAt)
	}

	if ws.Recovery != "" {
		fmt.Fprintf(out, "  recovery:    %s\n", ws.Recovery)
	}

	if why := ws.TokenRefusal.Describe(); why != "" {
		fmt.Fprintf(out, "  repository token: none: %s\n", why)
	}

	if why := ws.SecretsRefusal.Describe(ws.GoldenID); why != "" {
		fmt.Fprintf(out, "  secrets:     %s\n", why)
	}

	if why := ws.HomePersistRefusal.Describe(ws.GoldenID); why != "" {
		fmt.Fprintf(out, "  persisted:   %s\n", why)
	}

	if line := workspace.DescribeClone(ws.Repository, ws.Ref, ws.Clone,
		ws.CloneRefusal.Describe(ws.Repository, ws.Ref, ws.GoldenID)); line != "" {
		fmt.Fprintf(out, "  checkout:    %s\n", line)
	}

	if ws.ForkedFrom != "" {
		fmt.Fprintf(out, "  forked from: %s, on branch %s\n", ws.ForkedFrom, ws.Branch)
	}

	if ws.IdleWarnedAt != "" {
		fmt.Fprintf(out, "  idle warned: %s (a suspension is recommended; nothing is stopped)\n", ws.IdleWarnedAt)
	}

	fmt.Fprintf(out, "  volume:      %s, held by %s\n", ws.Volume, dash(ws.VolumeHolder))

	if len(computes) > 0 {
		fmt.Fprintln(out, "\nCompute leases:")

		w := tabwriter.NewWriter(out, 0, 0, 3, ' ', 0)
		fmt.Fprintln(w, "  COMPUTE\tNODE\tSTORE\tVCPU\tMEMORY\tPHASE\tPROOF\tCREATED")

		for idx := range computes {
			c := &computes[idx]
			fmt.Fprintf(w, "  %s\t%s\t%s\t%d\t%s\t%s\t%s\t%s\n", c.ID, c.Node, dash(c.StoreID), c.VCPU, c.Memory,
				c.Phase, dash(string(c.GoneProof)), c.CreatedAt)
		}

		_ = w.Flush()
	}

	if len(gens) > 0 {
		fmt.Fprintln(out, "\nGenerations:")

		w := tabwriter.NewWriter(out, 0, 0, 3, ' ', 0)
		fmt.Fprintln(w, "  GENERATION\tNODE\tSTATE\tSOURCE\tCREATED")

		for idx := range gens {
			g := &gens[idx]
			fmt.Fprintf(w, "  %s\t%s\t%s\t%s\t%s\n", g.ID, g.Node, g.State, g.SourceCompute, g.CreatedAt)
		}

		_ = w.Flush()
	}
}

func suspend(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet workspaces suspend", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	by := fs.String("by", "", "who is asking, recorded with the request")

	id, err := oneID(fs, args, "billet workspaces suspend <workspace> [--by NAME]")
	if err != nil {
		return err
	}

	return request(ctx, env, *cfgPath, id, workspace.RequestSuspend, *by)
}

func resume(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet workspaces resume", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	by := fs.String("by", "", "who is asking, recorded with the request")

	id, err := oneID(fs, args, "billet workspaces resume <workspace> [--by NAME]")
	if err != nil {
		return err
	}

	return request(ctx, env, *cfgPath, id, workspace.RequestResume, *by)
}

func destroy(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet workspaces destroy", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	by := fs.String("by", "", "who is asking, recorded with the request")

	id, err := oneID(fs, args, "billet workspaces destroy <workspace> [--by NAME]")
	if err != nil {
		return err
	}

	return request(ctx, env, *cfgPath, id, workspace.RequestDestroy, *by)
}

// request records one explicit request that names a workspace.
func request(ctx context.Context, env cli.Env, cfgPath, id string, req workspace.Request, by string) error {
	a, _, closeDB, err := app.OpenOperator(ctx, cfgPath)
	if err != nil {
		return err
	}
	defer closeDB()

	if err := a.RequestWorkspace(ctx, id, req, operatorName(by)); err != nil {
		return err
	}

	fmt.Fprintf(env.Stdout, "Recorded a %s request for workspace %s. The control plane carries it out; "+
		"`billet workspaces show %s` says where it got.\n", req, id, id)

	return nil
}

// forceGone records an operator's assertion that a workspace compute on a host it
// has decommissioned is gone: the one case a proof can never arrive for.
func forceGone(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet workspaces force-gone", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	by := fs.String("by", "", "the operator asserting it, recorded with the release (required)")

	id, err := oneID(fs, args, "billet workspaces force-gone <compute> --by NAME")
	if err != nil {
		return err
	}

	if strings.TrimSpace(*by) == "" {
		return errors.New("an operator's assertion names the operator: pass --by NAME")
	}

	a, _, closeDB, err := app.OpenOperator(ctx, *cfgPath)
	if err != nil {
		return err
	}
	defer closeDB()

	c, err := a.WorkspaceCompute(ctx, id)
	if err != nil {
		return err
	}

	if err := a.MarkComputeGone(ctx, c.ID, c.Epoch, workspace.ProofOperatorForced, operatorName(*by)); err != nil {
		return err
	}

	fmt.Fprintf(env.Stdout, "Released compute %s on %s on your assertion that it is gone.\n", c.ID, c.Node)

	return nil
}

// forgetStore records an operator's acknowledgement that a store is gone for good
// (#1085): destroys waiting only on a discard in it then settle without one, shown as
// store_lost, never destroyed. Refused while any host not decommissioned registers the
// store; a registration naming it ends the acknowledgement.
func forgetStore(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet workspaces forget-store", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	by := fs.String("by", "", "the operator acknowledging it, recorded with it (required)")
	reason := fs.String("reason", "", "why the store is gone for good, recorded with it (required)")

	const usage = `billet workspaces forget-store <store> --by NAME --reason "..."`

	var store string

	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		store, args = args[0], args[1:]
	}

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	if store == "" && fs.NArg() == 1 {
		store = fs.Arg(0)
	} else if fs.NArg() > 0 || store == "" {
		return fmt.Errorf("usage: %s", usage)
	}

	if strings.TrimSpace(*by) == "" || strings.TrimSpace(*reason) == "" {
		return fmt.Errorf("an acknowledgement that a store is lost names who and why: %s", usage)
	}

	a, _, closeDB, err := app.OpenOperator(ctx, *cfgPath)
	if err != nil {
		return err
	}
	defer closeDB()

	ack, err := a.AcknowledgeLostStore(ctx, store, operatorName(*by), *reason)
	if err != nil {
		return err
	}

	fmt.Fprintf(env.Stdout, "Recorded store %s as lost (%s), on your acknowledgement. A workspace destroy waiting "+
		"only on a discard there now ends without it, shown as %s; a host registering the store ends this.\n",
		ack.Store, ack.ID, workspace.StoreLostState)

	return nil
}

func goldens(ctx context.Context, env cli.Env, args []string) error {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return listGoldens(ctx, env, args)
	}

	switch args[0] {
	case "ls", "list":
		return listGoldens(ctx, env, args[1:])
	case "build":
		return buildGolden(ctx, env, args[1:])
	case "show":
		return showGolden(ctx, env, args[1:])
	case "retire":
		return retireGolden(ctx, env, args[1:])
	case "cancel":
		return cancelGolden(ctx, env, args[1:])
	}

	return fmt.Errorf("unknown goldens command %q; try ls, show, build, cancel or retire", args[0])
}

func listGoldens(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet workspaces goldens ls", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	all := fs.Bool("all", false, "include removed and failed goldens")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	a, _, closeDB, err := app.OpenOperator(ctx, *cfgPath)
	if err != nil {
		return err
	}
	defer closeDB()

	list, err := a.Goldens(ctx, *all, listLimit)
	if err != nil {
		return err
	}

	if len(list) == 0 {
		fmt.Fprintln(env.Stdout, "No goldens.")

		return nil
	}

	w := tabwriter.NewWriter(env.Stdout, 0, 0, 3, ' ', 0)
	fmt.Fprintln(w, "GOLDEN\tSCOPE\tIMAGE\tVCPU\tMEMORY\tNODE\tSTATE\tPREVIEWS\tCOMPONENTS\tPUBLISHED")

	for idx := range list {
		g := &list[idx]
		fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%s\t%s\t%s\t%s\t%s\t%s\n", g.ID, g.Scope, g.Image, g.VCPU, g.Memory, g.Node,
			g.State, goldenPreviews(g.Network), goldenComponents(g.Components), dash(g.PublishedAt))
	}

	return w.Flush()
}

func buildGolden(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet workspaces goldens build", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	scope := fs.String("scope", "", "the repository the golden is for, owner/name (required, but for --browser)")
	browser := fs.Bool("browser", false, "a browser golden, which application browser sessions are restored from "+
		"and no workspace is: its image one server.browsers.golden_images names, and no --scope")
	image := fs.String("image", "", "the image the golden boots, one server.workspaces.golden_images names (required)")
	vcpu := fs.Int("vcpu", 0, "the golden's vCPUs, and every workspace's restored from it (required)")
	memory := fs.String("memory", "", "the golden's memory, such as 8GiB (required)")
	by := fs.String("by", "", "who is asking, recorded with the build")
	ref := fs.String("ref", "", "the branch or tag whose .billet/golden.yaml is read and held to every rule (#518); "+
		"empty is the default branch, where a repository without one builds a golden of its image alone; a "+
		"declaration that reads is built with its application's stack, on a node at wire 86 or newer")
	plain := fs.Bool("plain", false, "build the golden of its image alone: the repository's .billet/golden.yaml is "+
		"not read, and the golden records no application and no default network but --egress's, "+
		"--preview-port's or --empty-network's; not with --ref")

	var egress egressFlag

	var ports portsFlag

	fs.Var(&egress, "egress", "a destination every workspace created from the golden may reach by default, in a "+
		"tier's egress grammar (repeatable); with --preview-port it is the golden's default network, which a "+
		"create naming its own replaces whole, and either alone records the other half empty")
	fs.Var(&ports, "preview-port", "a port every workspace created from the golden serves previews on by default "+
		"(repeatable); see --egress")
	empty := fs.Bool("empty-network", false, "the golden's default network is no destination beyond GitHub's "+
		"runner endpoints and no preview port, rather than server.workspaces.network; not with --egress or "+
		"--preview-port")
	level := fs.String("egress-level", "", "the golden's default network's egress level (#1320): none, limited "+
		"(its --egress list) or full (every public destination), within server.workspaces.network's")
	packages := fs.String("package-managers", "", "true or false: under --egress-level limited, whether the "+
		"package managers' hosts are added at each start (on by default when the level is named)")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	shape, err := egressShape(*level, *packages)
	if err != nil {
		return err
	}

	mem, err := config.ParseByteSize(*memory)
	if err != nil {
		return fmt.Errorf("--memory: %w", err)
	}

	// A BROWSER GOLDEN IS NO REPOSITORY'S, refused before anything is read.
	if *browser && *scope != "" {
		return errors.New("--scope names a repository, and a browser golden is no repository's")
	}

	if *empty && (egress.set || ports.set) {
		return errors.New("--empty-network names a network of nothing, and --egress or --preview-port names " +
			"something in it")
	}

	// GIVEN AT ALL, an empty one included: --ref= names the default branch as where a
	// declaration is read.
	refGiven := false

	fs.Visit(func(f *flag.Flag) { refGiven = refGiven || f.Name == "ref" })

	if *plain && refGiven {
		return errors.New("--plain reads no declaration, and --ref names where one is read")
	}

	if *browser && *plain {
		return errors.New("--plain builds a repository's golden of its image alone, and a browser golden is no " +
			"repository's")
	}

	if *browser && *ref != "" {
		return errors.New("--ref names where a repository declares its golden, and a browser golden is no " +
			"repository's")
	}

	if *browser && (egress.set || ports.set || shape.set) {
		return errors.New("--egress, --preview-port, --egress-level and --package-managers name a workspace's " +
			"network, and a browser golden's sessions take none")
	}

	if *empty && shape.set {
		return errors.New("--empty-network names a network of nothing, and --egress-level or --package-managers " +
			"names how far it reaches")
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}

	if *browser {
		return buildBrowserGolden(ctx, env, cfg, *image, *vcpu, mem, operatorName(*by))
	}

	var block *config.WorkspacesConfig
	if cfg.Server != nil {
		block = cfg.Server.Workspaces
	}

	// THE ADMISSION A CONTROLLER'S BUILD TAKES, BEFORE THE LEDGER IS OPENED: the image, the
	// shape and the default network held to server.workspaces, and the repository named by
	// GitHub's id through the target's workspaces App (#512), every workspace restored from
	// it compared with that id. A refused build opens no ledger, and a GitHub slow to answer
	// holds none.
	admitted, err := workspacectl.AdmitGoldenBuild(ctx, block, app.NewWorkspaceAccess(cfg), alloc.GoldenBuildRequest{
		Scope: *scope, Image: *image, VCPU: *vcpu, Memory: mem, RequestedBy: operatorName(*by),
		Network: buildNetwork(egress, ports, *empty, shape),
	}, workspacectl.DeclarationRead{Ref: *ref, Plain: *plain})
	if err != nil {
		return err
	}

	// THE CONFIG ALREADY LOADED, not the path read again: the admission and the ledger the
	// build is recorded in are one deployment's.
	a, _, closeDB, err := app.OpenOperatorWith(ctx, cfg)
	if err != nil {
		return err
	}
	defer closeDB()

	g, _, err := a.RequestGoldenBuild(ctx, admitted)
	if err != nil {
		return err
	}

	fmt.Fprintf(env.Stdout, "Recorded golden %s of %s on %s; the control plane builds and publishes it.\n",
		g.ID, g.Scope, g.Node)

	return nil
}

// showGolden prints one golden: what it was built from, where it is, and the default
// network of every workspace created from it that names none of its own (#1013).
func showGolden(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet workspaces goldens show", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)

	id, err := oneID(fs, args, "billet workspaces goldens show <golden>")
	if err != nil {
		return err
	}

	// ONLY READS, so the ledger is opened to be read: a command run beside a control plane
	// of another release, or against a stopped one, moves nothing.
	a, closeDB, err := app.OpenReport(ctx, *cfgPath)
	if err != nil {
		return err
	}
	defer closeDB()

	g, err := a.Golden(ctx, id)
	if err != nil {
		return err
	}

	printGolden(env.Stdout, g)

	return nil
}

func printGolden(out io.Writer, g workspace.Golden) {
	kind := "repository"
	if g.Kind == workspace.GoldenBrowser {
		kind = "browser"
	}

	fmt.Fprintf(out, "Golden %s (%s)\n", g.ID, kind)
	fmt.Fprintf(out, "  scope:        %s\n", g.Scope)
	fmt.Fprintf(out, "  image:        %s\n", g.Image)
	fmt.Fprintf(out, "  shape:        %d vCPU, %s\n", g.VCPU, g.Memory)
	fmt.Fprintf(out, "  state:        %s\n", g.State)
	fmt.Fprintf(out, "  node:         %s, store %s, shared %t\n", dash(g.Node), dash(g.StoreID), g.Shared)
	fmt.Fprintf(out, "  builder:      %s\n", g.BuilderCompute)
	fmt.Fprintf(out, "  requested by: %s at %s\n", g.RequestedBy, g.CreatedAt)
	fmt.Fprintf(out, "  published:    %s\n", dash(g.PublishedAt))

	if g.Kind != workspace.GoldenBrowser {
		fmt.Fprintf(out, "  network:      %s\n", describeGoldenNetwork(g.Network))
	}

	if g.Detail != "" {
		fmt.Fprintf(out, "  detail:       %s\n", g.Detail)
	}
}

// describeGoldenNetwork is a golden's default network in words, or what its workspaces
// take when it declares none.
func describeGoldenNetwork(raw string) string {
	if raw == "" {
		return "none declared; its workspaces take server.workspaces.network unless they name their own"
	}

	return describeNetwork(raw) + " (the default of its workspaces that name none of their own)"
}

// describeNetwork is a recorded network in words: its egress list and its preview ports.
func describeNetwork(raw string) string {
	n, err := workspace.ParseNetwork(raw)
	if errors.Is(err, workspace.ErrNoNetwork) {
		return "none recorded"
	}

	if err != nil {
		return "unreadable: " + err.Error()
	}

	return "egress " + describeEgress(n) + "; preview ports " + portList(n.PreviewPorts)
}

// describeEgress is a network's egress in words, by its level (#1320): what it reaches, and
// for full what stays refused, since that is the claim full makes.
func describeEgress(n workspace.Network) string {
	switch n.Level.Effective() {
	case config.EgressFull:
		return "full: every public destination; internal, link-local and metadata ranges, the host's own " +
			"networks, other guests, outside resolvers and IPv6 refused"
	case config.EgressNone:
		return "none: only GitHub's runner endpoints, and its golden's coding agents' hosts"
	}

	list := "only GitHub's runner endpoints, and its golden's coding agents' hosts"
	if len(n.Allow) > 0 {
		list = strings.Join(n.Allow, ", ")
	}

	if n.PackageManagers {
		list += ", and the package managers' hosts"
	}

	if n.Level == "" {
		return list
	}

	return "limited: " + list
}

// goldenPreviews is a golden's default preview ports for a listing, "-" when it declares
// no network.
func goldenPreviews(raw string) string {
	if raw == "" {
		return "-"
	}

	n, err := workspace.ParseNetwork(raw)
	if err != nil {
		return "?"
	}

	return portList(n.PreviewPorts)
}

func portList(ports []uint16) string {
	if len(ports) == 0 {
		return "none"
	}

	out := make([]string, 0, len(ports))
	for _, p := range ports {
		out = append(out, strconv.Itoa(int(p)))
	}

	return strings.Join(out, ",")
}

// buildNetwork is the default network the build's flags name: nil when none was given,
// either alone the other half empty, and empty a network of nothing, never none.
func buildNetwork(egress egressFlag, ports portsFlag, empty bool, shape levelShape) *workspace.Network {
	if !egress.set && !ports.set && !empty && !shape.set {
		return nil
	}

	return &workspace.Network{Allow: egress.values, PreviewPorts: ports.values, Level: shape.level,
		PackageManagers: shape.packages}
}

// levelShape is --egress-level and --package-managers as a network records them.
type levelShape struct {
	level    config.EgressLevel
	packages bool
	set      bool
}

// egressShape reads --egress-level and --package-managers: a level of limited named alone adds
// the package managers' hosts, as the configuration's does; whether either is allowed under
// the level the admission says.
func egressShape(level, packages string) (levelShape, error) {
	shape := levelShape{level: config.EgressLevel(level), set: level != "" || packages != ""}

	if level != "" && !shape.level.Valid() {
		return levelShape{}, fmt.Errorf("--egress-level is %q, and is none, limited or full", level)
	}

	shape.packages = shape.level == config.EgressLimited

	if packages != "" {
		on, err := strconv.ParseBool(packages)
		if err != nil {
			return levelShape{}, fmt.Errorf("--package-managers is %q, and is true or false", packages)
		}

		shape.packages = on
	}

	return shape, nil
}

// egressFlag is a repeatable --egress, which says whether it was given at all.
type egressFlag struct {
	values []string
	set    bool
}

func (e *egressFlag) String() string { return strings.Join(e.values, ",") }

func (e *egressFlag) Set(v string) error {
	e.values, e.set = append(e.values, v), true

	return nil
}

// portsFlag is a repeatable --preview-port, which says whether it was given at all.
type portsFlag struct {
	values []uint16
	set    bool
}

func (p *portsFlag) String() string { return portList(p.values) }

func (p *portsFlag) Set(v string) error {
	n, err := strconv.ParseUint(v, 10, 16)
	if err != nil || n == 0 {
		return fmt.Errorf("a preview port is a port, 1 to 65535, not %q", v)
	}

	p.values, p.set = append(p.values, uint16(n)), true

	return nil
}

// buildBrowserGolden records a browser golden's build (#1022): an image server.browsers
// names, at a shape within it, and no repository.
func buildBrowserGolden(ctx context.Context, env cli.Env, cfg *config.Config, image string, vcpu int,
	mem config.ByteSize, by string,
) error {
	var block *config.BrowsersConfig
	if cfg.Server != nil {
		block = cfg.Server.Browsers
	}

	if !block.AllowsGoldenImage(image) {
		return fmt.Errorf("image %q is not in server.browsers.golden_images", image)
	}

	if err := block.FitsGoldenShape(vcpu, mem); err != nil {
		return err
	}

	a, _, closeDB, err := app.OpenOperatorWith(ctx, cfg)
	if err != nil {
		return err
	}
	defer closeDB()

	g, _, err := a.RequestGoldenBuild(ctx, alloc.GoldenBuildRequest{
		Kind: workspace.GoldenBrowser, Image: image, VCPU: vcpu, Memory: mem, RequestedBy: by,
	})
	if err != nil {
		return err
	}

	fmt.Fprintf(env.Stdout, "Recorded browser golden %s of %s on %s; the control plane builds and publishes it.\n",
		g.ID, g.Image, g.Node)

	return nil
}

func retireGolden(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet workspaces goldens retire", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)

	id, err := oneID(fs, args, "billet workspaces goldens retire <golden>")
	if err != nil {
		return err
	}

	a, _, closeDB, err := app.OpenOperator(ctx, *cfgPath)
	if err != nil {
		return err
	}
	defer closeDB()

	if err := a.RetireGolden(ctx, id); err != nil {
		return err
	}

	fmt.Fprintf(env.Stdout, "Retired golden %s: no new workspace starts from it, and it is removed once "+
		"nothing restored from it is still running.\n", id)

	return nil
}

// cancelGolden fails a golden that is still being built or published: its builder
// is then stopped by the control plane and released on proof, and the golden is
// never restored.
func cancelGolden(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet workspaces goldens cancel", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	by := fs.String("by", "", "who is cancelling it, recorded on the golden")

	id, err := oneID(fs, args, "billet workspaces goldens cancel <golden>")
	if err != nil {
		return err
	}

	a, _, closeDB, err := app.OpenOperator(ctx, *cfgPath)
	if err != nil {
		return err
	}
	defer closeDB()

	g, err := a.Golden(ctx, id)
	if err != nil {
		return err
	}

	if g.State != workspace.GoldenBuilding && g.State != workspace.GoldenPublishing {
		return fmt.Errorf("golden %s is %s; only one being built or published is cancelled (retire a published one)",
			id, g.State)
	}

	if err := a.FailGolden(ctx, id, g.State, "cancelled by "+operatorName(*by)); err != nil {
		return err
	}

	fmt.Fprintf(env.Stdout, "Cancelled golden %s; the control plane stops its builder and releases it on proof.\n", id)

	return nil
}

// oneID parses the flags and the one id a command names, which may come before or
// after them.
func oneID(fs *flag.FlagSet, args []string, usage string) (string, error) {
	// WHICHEVER SIDE OF THE FLAGS THE ID IS WRITTEN ON: Go's flag package stops at the first
	// positional, so `--config FILE <id>` would otherwise leave the id refused as unexpected.
	// After "--" nothing is a flag, so there the id is the one argument left.
	var id string

	if slices.Contains(args, "--") {
		if err := cli.ParseWithArgs(fs, args, 1); err != nil {
			return "", fmt.Errorf("usage: %s: %w", usage, err)
		}

		id = fs.Arg(0)
	} else {
		var err error
		if id, err = cli.ParseWithName(fs, args); err != nil {
			return "", fmt.Errorf("usage: %s: %w", usage, err)
		}
	}

	if err := workspace.CheckID(id); err != nil {
		return "", fmt.Errorf("usage: %s: %w", usage, err)
	}

	return id, nil
}

// operatorName is who a request is recorded as made by: the name given, or the
// operator in general.
func operatorName(by string) string {
	if by = strings.TrimSpace(by); by != "" {
		return "operator " + by
	}

	return "operator"
}

func dash(s string) string {
	if s == "" {
		return "-"
	}

	return s
}

// goldenComponents is a golden's components as the goldens list shows them: "-" for none
// recorded, "none" for a generation billet installed nothing into, and "?" for a record that
// does not read.
func goldenComponents(c workspace.GoldenComponents) string {
	components, recorded, err := c.Read()

	switch {
	case err != nil:
		return "?"
	case !recorded:
		return "-"
	case len(components) == 0:
		return "none"
	}

	names := make([]string, 0, len(components))
	for _, c := range components {
		names = append(names, string(c))
	}

	return strings.Join(names, ",")
}

// printDenied says the operator's deny list every workspace's start refuses (#1320), by the
// configuration file read.
func printDenied(out io.Writer, configured *config.WorkspaceNetwork) {
	if configured == nil || len(configured.Deny) == 0 {
		return
	}

	fmt.Fprintf(out, "  denied (by this configuration file, at every level): %s\n", strings.Join(configured.Deny, ", "))
}

// workspacesNetworkOf is cfg's server.workspaces.network, nil where it configures none.
func workspacesNetworkOf(cfg *config.Config) *config.WorkspaceNetwork {
	if cfg.Server == nil || cfg.Server.Workspaces == nil {
		return nil
	}

	return cfg.Server.Workspaces.Network
}

// agentHostsOf is the lines `show` says of the coding agents' hosts a workspace's next start
// adds to its egress (#1230), from its golden, its recorded network and the configuration
// file read now (configured), judged as that start judges them: a controller judges by the
// configuration it was started with, and a VMM running now was given what its own start
// judged.
func agentHostsOf(ctx context.Context, a *alloc.Allocator, ws workspace.Workspace,
	configured *config.WorkspaceNetwork,
) []string {
	if ws.GoldenID == "" {
		return nil
	}

	// THE LIST BEFORE THE GOLDEN, in the start's order: a list that does not read, or none,
	// is its start's refusal, whatever its golden says.
	network, err := workspace.ParseNetwork(ws.Network)
	if err != nil {
		return []string{fmt.Sprintf("refused: its next start would be refused: %v", err)}
	}

	// ITS LIST ONLY WHILE THE CONFIGURATION STILL COVERS IT, as its start judges it.
	if configured == nil || configured.Egress == nil {
		return []string{"refused: its next start would be refused: server.workspaces.network names no egress list"}
	}

	if err := network.Within(workspace.Configured(configured)); err != nil {
		return []string{fmt.Sprintf("refused: its next start would be refused: its recorded network is wider than "+
			"server.workspaces.network now: %v", err)}
	}

	g, err := a.Golden(ctx, ws.GoldenID)
	if err != nil {
		return []string{fmt.Sprintf("could not tell: golden %s could not be read: %v", ws.GoldenID, err)}
	}

	return agentHostLines(g, network, configured.OmitAgentHosts)
}

// agentHostLines is what the next start of a workspace with network, from g, adds for its
// golden's coding agents, as `show` says it.
func agentHostLines(g workspace.Golden, network workspace.Network, omit []config.ImageComponent) []string {
	components, recorded, err := g.Components.Read()
	if err != nil {
		return []string{fmt.Sprintf("could not tell: %v", err)}
	}

	if !recorded {
		return []string{fmt.Sprintf("none: golden %s records no components, so its starts add no coding agent's "+
			"hosts; build it again for them", g.ID)}
	}

	_, allowances, err := network.Effective(components, omit)
	if err != nil {
		return []string{fmt.Sprintf("refused: its next start would be refused: %v", err)}
	}

	if len(allowances) == 0 {
		return []string{"none: its golden carries no coding agent"}
	}

	lines := make([]string, 0, len(allowances))
	full := network.Level.Effective() == config.EgressFull

	for _, al := range allowances {
		switch {
		case full && al.Omitted:
			lines = append(lines, fmt.Sprintf("%s: omitted by server.workspaces.network.omit_agent_hosts, and "+
				"reached anyway through its full egress", al.Component))

			continue
		case full:
			lines = append(lines, fmt.Sprintf("%s: reached through its full egress", al.Component))

			continue
		case al.Omitted:
			lines = append(lines, fmt.Sprintf("%s: omitted by server.workspaces.network.omit_agent_hosts", al.Component))

			continue
		}

		var added []string

		for _, h := range al.Hosts {
			if !slices.Contains(al.Covered, h) {
				added = append(added, h)
			}
		}

		line := fmt.Sprintf("%s: %s (added at its next start, outside server.workspaces.network.egress)",
			al.Component, strings.Join(added, ", "))
		switch {
		case len(added) == 0:
			line = fmt.Sprintf("%s: %s, every one already in its list", al.Component, strings.Join(al.Covered, ", "))
		case len(al.Covered) > 0:
			line += "; " + strings.Join(al.Covered, ", ") + " already in its list"
		}

		lines = append(lines, line)
	}

	return lines
}

// printAgentHosts writes agentHostsOf's lines, said to be by the configuration file read.
func printAgentHosts(out io.Writer, lines []string) {
	for _, line := range lines {
		fmt.Fprintf(out, "  agent hosts (by this configuration file): %s\n", line)
	}
}
