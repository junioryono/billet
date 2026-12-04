package host

import (
	"bytes"
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/drivewear"
)

// driveHost is what the drive check is told of a host: its controllers (or a listing
// error), its drives (or a reading error) and the controller holding the root pool's
// data ("" for none it can place).
type driveHost struct {
	controllers []string
	listErr     error
	drives      []drivewear.Drive
	readErr     error
	poolDrive   string
	// identities is what each controller carries now; a controller it does not name
	// carries what its reading says.
	identities map[string]string
}

// checkDrives runs the drive check over host, answering what it printed and returned.
func checkDrives(t *testing.T, cfg *config.Config, root bool, host driveHost) (string, error) {
	t.Helper()

	var out bytes.Buffer

	err := checkDriveWear(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, cfg, root, driveWearOps{
		controllers: func() ([]string, error) { return host.controllers, host.listErr },
		read: func(context.Context) ([]drivewear.Drive, error) {
			if !root {
				t.Error("the drives were read without root")
			}

			return slices.Clone(host.drives), host.readErr
		},
		poolDrive: func(data string) (string, error) {
			if data != "/dev/disk/by-partlabel/billet-thin-data" {
				t.Errorf("the pool's drive was asked of %s", data)
			}

			if host.poolDrive == "" {
				return "", errors.New("on no NVMe controller's disk")
			}

			return host.poolDrive, nil
		},
		identity: func(controller string) (string, error) {
			if id, ok := host.identities[controller]; ok {
				if id == "" {
					return "", errors.New("no identity")
				}

				return id, nil
			}

			for _, d := range host.drives {
				if d.Controller == controller {
					return d.ID, nil
				}
			}

			return "", errors.New("no such controller")
		},
	})

	return out.String(), err
}

var checkedDrives = []drivewear.Drive{
	{Controller: "nvme0", ID: "Samsung_SSD_990_PRO_4TB_A", PercentageUsed: 44, AvailableSpare: 100, WrittenBytes: 8.1e14},
	{Controller: "nvme4", ID: "Samsung_SSD_990_PRO_4TB_P", PercentageUsed: 81, AvailableSpare: 97, WrittenBytes: 2e15},
	{Controller: "nvme5", ID: "Samsung_SSD_990_PRO_4TB_U", Err: errors.New("smartctl could not use nvme5")},
}

var checkedHost = driveHost{controllers: []string{"nvme0", "nvme4", "nvme5"}, drives: checkedDrives, poolDrive: "nvme4"}

// EACH DRIVE IS SAID BY ITS OWN HEALTH LOG, the root pool's marked, a drive past the
// replacement wear said so, and one that could not be read said unread, never unworn.
func TestTheDriveCheckSaysEachDrivesWear(t *testing.T) {
	t.Parallel()

	out, err := checkDrives(t, pooledConfig, true, checkedHost)
	if err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{
		"drive    nvme0 Samsung_SSD_990_PRO_4TB_A: 44% of its rated endurance used, 100% spare, 810.0 TB written\n",
		"drive    nvme4 Samsung_SSD_990_PRO_4TB_P (the root pool's): 81% of its rated endurance used, 97% spare, " +
			"2000.0 TB written; due for replacement, past 80%\n",
		"drive    nvme5 Samsung_SSD_990_PRO_4TB_U: its wear cannot be told: smartctl could not use nvme5\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the check printed\n%s\nwithout\n%s", out, want)
		}
	}

	if strings.Count(out, "root pool's") != 1 {
		t.Errorf("the root pool's drive was not marked once:\n%s", out)
	}

	// AN UNREAD DRIVE IS SAID ONCE, AS UNREAD, and never shown with a wear of zero.
	if strings.Count(out, "drive    nvme5 ") != 1 {
		t.Errorf("the unread drive was not said exactly once:\n%s", out)
	}
}

// A FAILING DRIVE FAILS THE CHECK ONLY WHEN IT IS, OR MAY BE, THE ROOT POOL'S: the
// node's guests write to it. Another drive failing is said and fails nothing, and on a
// node with no pool nothing fails it.
func TestOnlyAFailingDriveThatMayBeTheRootPoolsFailsTheCheck(t *testing.T) {
	t.Parallel()

	other := checkedHost
	other.drives = slices.Clone(checkedDrives)
	other.drives[0].Failing, other.drives[0].CriticalWarning = true, 4

	out, err := checkDrives(t, pooledConfig, true, other)
	if err != nil || !strings.Contains(out, "it says it is FAILING (critical warning 0x04)") {
		t.Fatalf("another drive failing answered %v and printed\n%s", err, out)
	}

	pool := other
	pool.drives = slices.Clone(other.drives)
	pool.drives[1].Failing = true

	if _, err := checkDrives(t, pooledConfig, true, pool); err == nil ||
		!strings.Contains(err.Error(), "the root pool's drive nvme4") {
		t.Fatalf("the root pool's drive failing answered %v", err)
	}

	// A POOL WHOSE DRIVE CANNOT BE PLACED is never taken to be on another drive.
	unplaced := other
	unplaced.poolDrive = ""

	if _, err := checkDrives(t, pooledConfig, true, unplaced); err == nil ||
		!strings.Contains(err.Error(), "whether it holds the root pool cannot be told") {
		t.Fatalf("a failing drive beside a pool that cannot be placed answered %v", err)
	}

	if _, err := checkDrives(t, &config.Config{Node: &config.NodeConfig{}}, true, pool); err != nil {
		t.Fatalf("a node without a root pool failed on its drives: %v", err)
	}

	// THE POOL'S DRIVE IS A DRIVE, NOT A PATH: another controller reaching it and
	// saying it is failing fails the check.
	paths := checkedHost
	paths.controllers = append(slices.Clone(checkedHost.controllers), "nvme6")
	paths.drives = append(slices.Clone(checkedDrives), drivewear.Drive{Controller: "nvme6",
		ID: "Samsung_SSD_990_PRO_4TB_P", PercentageUsed: 81, Failing: true, CriticalWarning: 8})

	if _, err := checkDrives(t, pooledConfig, true, paths); err == nil ||
		!strings.Contains(err.Error(), "the root pool's drive nvme6") {
		t.Fatalf("the pool's drive failing through another controller answered %v", err)
	}

	// AND A POOL CONTROLLER WHOSE IDENTITY COULD NOT BE READ places no drive.
	nameless := other
	nameless.drives = slices.Clone(other.drives)
	nameless.drives[1] = drivewear.Drive{Controller: "nvme4", Err: errors.New("no identity")}

	if _, err := checkDrives(t, pooledConfig, true, nameless); err == nil ||
		!strings.Contains(err.Error(), "whether it holds the root pool cannot be told") {
		t.Fatalf("a failing drive beside a pool controller with no identity answered %v", err)
	}

	// AND A CONTROLLER THAT CARRIES ANOTHER DRIVE NOW, or whose identity cannot be read
	// now, places no drive: its name went to whatever the kernel attached since.
	for _, tc := range []struct{ name, now, said string }{
		{"another drive", "Samsung_SSD_990_PRO_4TB_NEW", "nvme4 carried Samsung_SSD_990_PRO_4TB_P when read, and " +
			"carries Samsung_SSD_990_PRO_4TB_NEW now"},
		{"no identity", "", "which drive holds the root pool cannot be told: no identity"},
	} {
		moved := other
		moved.identities = map[string]string{"nvme4": tc.now}

		out, err := checkDrives(t, pooledConfig, true, moved)
		if err == nil || !strings.Contains(err.Error(), "whether it holds the root pool cannot be told") ||
			strings.Contains(out, "root pool's)") || !strings.Contains(out, tc.said) {
			t.Fatalf("a pool controller carrying %s now answered %v and printed\n%s", tc.name, err, out)
		}
	}
}

// COULD NOT TELL IS SAID AND FAILS NOTHING: no root on a host with NVMe drives, a
// listing or a reading that failed, and a pool whose drive cannot be placed; a host
// with no NVMe drive says so, root or not.
func TestADriveCheckThatCannotTellSaysSo(t *testing.T) {
	t.Parallel()

	none := driveHost{poolDrive: "nvme4"}
	unlisted := checkedHost
	unlisted.listErr = errors.New("permission denied")
	unread := checkedHost
	unread.readErr = errors.New("listing failed")
	unplaced := checkedHost
	unplaced.poolDrive = ""

	for _, tc := range []struct {
		name string
		root bool
		host driveHost
		want string
	}{
		{"not root", false, checkedHost, "the wear of 3 NVMe drive(s) cannot be read without root"},
		{"no NVMe drive, not root", false, none, "no NVMe drive on this host reports its wear"},
		{"no NVMe drive", true, none, "no NVMe drive on this host reports its wear"},
		{"a listing that failed", true, unlisted, "the NVMe drives' wear cannot be told: permission denied"},
		{"a reading that failed", true, unread, "the NVMe drives' wear cannot be told: listing failed"},
		{"a pool on no NVMe drive", true, unplaced, "which drive holds the root pool cannot be told"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			out, err := checkDrives(t, pooledConfig, tc.root, tc.host)
			if err != nil || !strings.Contains(out, tc.want) {
				t.Fatalf("answered %v and printed\n%s\nwant %q", err, out, tc.want)
			}

			if !tc.root && strings.Contains(out, "% of its rated endurance") {
				t.Errorf("a check without root reported a wear:\n%s", out)
			}
		})
	}
}

// THE NODE CHECK SAYS THE DRIVES WITH THE REPORT EVERY PATH PRINTS, on the host, as
// root when it is, and carries the drives' failure in the error every return joins:
// asserted on the source, since the check needs a configured node.
func TestTheNodeCheckSaysTheDrivesOnEveryPath(t *testing.T) {
	t.Parallel()

	fset := token.NewFileSet()

	file, err := parser.ParseFile(fset, "check.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}

	const want = "cacheFailure = errors.Join(cacheFailure, checkDriveWear(ctx, env, cfg, isRoot(), hostDriveWearOps))"

	found := 0

	ast.Inspect(file, func(n ast.Node) bool {
		assign, ok := n.(*ast.AssignStmt)
		if !ok || len(assign.Lhs) != 1 {
			return true
		}

		if name, ok := assign.Lhs[0].(*ast.Ident); !ok || name.Name != "printNodeReport" {
			if printed(t, fset, assign) == want {
				found++
			}

			return true
		}

		// THE CALL IS IN THE CLOSURE THAT PRINTS THE NODE'S REPORT, which every path
		// out of the node's check runs before it returns.
		lit, ok := assign.Rhs[0].(*ast.FuncLit)
		if !ok {
			t.Fatal("printNodeReport is no closure")
		}

		// A STATEMENT OF THE CLOSURE ITSELF, under the one condition that it runs on the
		// host, never nested deeper.
		inClosure := false

		for _, stmt := range lit.Body.List {
			cond, ok := stmt.(*ast.IfStmt)
			if !ok || printed(t, fset, cond.Cond) != "cfg.Node.Provider.RunsOnHost()" || len(cond.Body.List) != 1 {
				continue
			}

			if s, ok := cond.Body.List[0].(*ast.AssignStmt); ok && printed(t, fset, s) == want {
				inClosure = true
			}
		}

		if !inClosure {
			t.Errorf("printNodeReport does not run %s", want)
		}

		return true
	})

	if found != 1 {
		t.Errorf("check.go runs %q %d times, want once, in printNodeReport", want, found)
	}

	// AND THE REPORT IS PRINTED ON BOTH PATHS OUT OF THE NODE'S IDENTITY, each call the
	// statement that leads into its path: just before the return a node with no
	// identity takes, and just after the header every other path prints.
	paths := map[string]bool{}

	ast.Inspect(file, func(n ast.Node) bool {
		block, ok := n.(*ast.BlockStmt)
		if !ok {
			return true
		}

		for i, stmt := range block.List {
			text := printed(t, fset, stmt)

			switch {
			case strings.HasPrefix(text, `return report, errors.Join(cacheFailure, fmt.Errorf("node identity: `) &&
				i > 0 && printed(t, fset, block.List[i-1]) == "printNodeReport()":
				paths["identity"] = true
			case strings.HasPrefix(text, `fmt.Fprintf(env.Stdout, "node     %s at %s via %s -> %s\n"`) &&
				i+1 < len(block.List) && printed(t, fset, block.List[i+1]) == "printNodeReport()":
				paths["header"] = true
			}
		}

		return true
	})

	for _, path := range []string{"identity", "header"} {
		if !paths[path] {
			t.Errorf("the %s path of the node's check does not print its report, and with it the drives", path)
		}
	}

	// AND ONLY THERE, so no path reads the drives twice.
	calls := 0

	ast.Inspect(file, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok && printed(t, fset, call) == "printNodeReport()" {
			calls++
		}

		return true
	})

	if calls != 2 {
		t.Errorf("check.go calls printNodeReport() %d times, want the two paths' once each", calls)
	}
}

// EVERY QUESTION THE HOST'S DRIVE CHECK ASKS HAS AN ANSWER: a field left nil compiles
// and panics the first `billet check` that reaches it.
func TestTheHostsDriveCheckAnswersEveryQuestion(t *testing.T) {
	t.Parallel()

	ops := reflect.ValueOf(hostDriveWearOps)
	for i := range ops.NumField() {
		if ops.Field(i).IsNil() {
			t.Errorf("hostDriveWearOps.%s is nil", ops.Type().Field(i).Name)
		}
	}
}

func printed(t *testing.T, fset *token.FileSet, n ast.Node) string {
	t.Helper()

	var b bytes.Buffer
	if err := printer.Fprint(&b, fset, n); err != nil {
		t.Fatal(err)
	}

	return b.String()
}
