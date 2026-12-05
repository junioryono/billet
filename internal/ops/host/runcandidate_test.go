package host

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/hostupgrade"
)

// usageHandler is what a candidate script prints for `-h`, the way every
// generation of the real binary does: its flags on stdout and exit zero. Whether
// the hold flag is among them is how the parent tells the two protocols apart,
// so each script declares its generation here and behaves accordingly below.
func usageHandler(listsHold bool) string {
	return usageHandlerThatAlso(listsHold, "")
}

// usageHandlerThatAlso is usageHandler with extra shell run inside the -h branch
// before it exits, for a candidate whose usage misbehaves.
func usageHandlerThatAlso(listsHold bool, extra string) string {
	hold := ""
	if listsHold {
		hold = "  echo '  -" + holdFlagName + "'\n"
	}

	return "if [ \"$2\" = -h ]; then\n" +
		"  echo 'Usage of billet server:'\n" +
		"  echo '  -upgrade-probe'\n" + hold + extra +
		"  exit 0\n" +
		"fi\n"
}

// candidateScript stands the installed binary in for one test: a shell script
// that behaves the way one generation of probe does. EXECUTED, not modelled,
// because the defect this covers lived in the relationship between two real
// processes and a fake of either half would have carried the same assumption.
func candidateScript(t *testing.T, listsHold bool, body string) {
	t.Helper()

	path := filepath.Join(t.TempDir(), "billet")
	script := "#!/bin/sh\n" + usageHandler(listsHold) + body + "\n"

	if err := forkSafeWriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	previous := installedBinary
	installedBinary = path

	t.Cleanup(func() { installedBinary = previous })
}

// legacyCandidate is a release through v0.9.0: it does not list the hold flag.
func legacyCandidate(t *testing.T, body string) { t.Helper(); candidateScript(t, false, body) }

// fixedCandidate is a release from v0.9.1: it lists the hold flag.
func fixedCandidate(t *testing.T, body string) { t.Helper(); candidateScript(t, true, body) }

func shortDeadline(t *testing.T, d time.Duration) {
	t.Helper()

	previous := candidateProbeDeadline
	candidateProbeDeadline = d

	t.Cleanup(func() { candidateProbeDeadline = previous })
}

// shortOutputGrace cuts the wait for the output to close to two seconds, for the
// tests whose candidate leaves a holder on it on purpose.
func shortOutputGrace(t *testing.T) {
	t.Helper()

	previous := probeOutputGrace
	probeOutputGrace = 2 * time.Second

	t.Cleanup(func() { probeOutputGrace = previous })
}

// shortUsageBounds cuts the usage question's deadline and its waits, for the
// tests whose -h leaves a holder on its output on purpose.
func shortUsageBounds(t *testing.T) {
	t.Helper()

	previousDeadline, previousDelay := probeUsageDeadline, probeUsageWaitDelay
	probeUsageDeadline, probeUsageWaitDelay = 2*time.Second, 1*time.Second

	t.Cleanup(func() { probeUsageDeadline, probeUsageWaitDelay = previousDeadline, previousDelay })
}

func recordedPID(t *testing.T, path string) int {
	t.Helper()

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("the candidate did not record the pid: %v", err)
	}

	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatalf("recorded pid %q: %v", raw, err)
	}

	return pid
}

// killLater kills a process the candidate left behind, because the parent will
// not: it signals nothing by number. A kill that finds nobody is the outcome
// wanted.
func killLater(t *testing.T, pid int) {
	t.Helper()

	t.Cleanup(func() {
		if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			t.Errorf("killing the leftover process %d: %v", pid, err)
		}
	})
}

// A RELEASE THROUGH v0.9.0 SAYS IT IS READY AND THEN WAITS TO BE STOPPED, and
// answers the stop by exiting zero, which is what its lifecycle context does on
// SIGTERM. A parent that only waited for exit sat behind it forever with the
// services stopped; this one reads the line, knows from the candidate's own usage
// that the line means "stop me", stops it, and reads the zero.
func TestRunCandidateStopsALegacyProbeThatReportsReadyAndWaits(t *testing.T) {
	legacyCandidate(t, "trap 'exit 0' TERM\necho '"+ServerProbeReadyLine+"'\n"+
		"while :; do sleep 0.2; done")

	started := time.Now()

	if err := (&ledgerHost{}).runCandidate(t.Context(), "server"); err != nil {
		t.Fatalf("a legacy ready probe was refused: %v", err)
	}

	if took := time.Since(started); took > 15*time.Second {
		t.Fatalf("a legacy ready probe held the transaction for %s; it should have been stopped "+
			"at once", took)
	}
}

// A RELEASE FROM v0.9.1 SAYS NOTHING AND EXITS ZERO, and that is the whole answer.
func TestRunCandidateAcceptsAFixedProbeThatExitsZero(t *testing.T) {
	fixedCandidate(t, "exit 0")

	if err := (&ledgerHost{}).runCandidate(t.Context(), "server"); err != nil {
		t.Fatalf("a probe that exited zero was refused: %v", err)
	}
}

// A REFUSAL IS A REFUSAL, and its words reach the operator.
func TestRunCandidateFailsAProbeThatRefuses(t *testing.T) {
	fixedCandidate(t, "echo 'cannot open what it inherited: watermark' >&2\nexit 3")

	err := (&ledgerHost{}).runCandidate(t.Context(), "server")
	if err == nil {
		t.Fatal("a probe that exited 3 passed")
	}

	if !strings.Contains(err.Error(), "watermark") {
		t.Fatalf("the refusal's words did not reach the error: %v", err)
	}
}

// ALL OF A REFUSAL'S WORDS REACH THE OPERATOR, not the part that happened to be
// copied before the exit was noticed: the verdict waits for the output to close.
func TestRunCandidateKeepsTheWholeRefusal(t *testing.T) {
	fixedCandidate(t, "i=0; while [ $i -lt 400 ]; do echo \"refusal line $i of the candidate's account\" >&2; "+
		"i=$((i+1)); done\necho 'LAST WORD: the ledger is fenced' >&2\nexit 3")

	err := (&ledgerHost{}).runCandidate(t.Context(), "server")
	if err == nil {
		t.Fatal("a probe that exited 3 passed")
	}

	if !strings.Contains(err.Error(), "LAST WORD: the ledger is fenced") {
		t.Fatalf("the refusal's last line was lost to the race between exit and drain: %.200s...",
			err.Error())
	}
}

// A FIXED CANDIDATE THAT PRINTS THE READINESS LINE HAS BROKEN ITS OWN PROTOCOL,
// and is refused for it whether it then holds or exits: no stop is sent, because a
// stop is no verdict and this needs one. Deterministic, with no timer to race.
func TestRunCandidateRefusesAFixedProbeThatPrintsTheLineAndHolds(t *testing.T) {
	fixedCandidate(t, "echo '"+ServerProbeReadyLine+"'\nexec sleep 60")
	shortDeadline(t, 2*time.Second)
	shortOutputGrace(t)

	err := (&ledgerHost{}).runCandidate(t.Context(), "server")
	if err == nil {
		t.Fatal("a fixed candidate that printed the readiness line passed")
	}

	if !strings.Contains(err.Error(), "without being told to hold") {
		t.Fatalf("the broken protocol was misread: %v", err)
	}
}

func TestRunCandidateRefusesAFixedProbeThatPrintsTheLineAndExits(t *testing.T) {
	fixedCandidate(t, "echo '"+ServerProbeReadyLine+"'\nexit 3")

	err := (&ledgerHost{}).runCandidate(t.Context(), "server")
	if err == nil {
		t.Fatal("a fixed candidate that printed the readiness line and exited 3 passed")
	}

	if !strings.Contains(err.Error(), "without being told to hold") ||
		!strings.Contains(err.Error(), "exit status 3") {
		t.Fatalf("the broken protocol was misread: %v", err)
	}
}

// AND A CLEAN EXIT DOES NOT LAUNDER THE LINE. The line is read from the closed
// output after the candidate has gone, not from which channel a select happened
// to pick while it ran, so a candidate that printed it and exited zero in the
// same instant is refused every time, which is what running it many times shows.
func TestRunCandidateRefusesAFixedProbeThatPrintsTheLineAndExitsZero(t *testing.T) {
	fixedCandidate(t, "echo '"+ServerProbeReadyLine+"'\nexit 0")

	for i := range 10 {
		err := (&ledgerHost{}).runCandidate(t.Context(), "server")
		if err == nil {
			t.Fatalf("run %d: a fixed candidate that printed the readiness line and exited 0 passed", i)
		}

		if !strings.Contains(err.Error(), "without being told to hold") {
			t.Fatalf("run %d: the broken protocol was misread: %v", i, err)
		}
	}
}

// THE WORDS INSIDE A REFUSAL ARE NOT THE ANSWER. The readiness line is matched as
// the whole line a probe prints, so an error that quotes it cannot pass.
func TestRunCandidateIgnoresTheWordsInsideARefusal(t *testing.T) {
	fixedCandidate(t, "echo 'never reached "+upgradeProbeReady+" because the ledger is fenced' >&2\n"+
		"exec sleep 60")
	shortDeadline(t, 2*time.Second)

	err := (&ledgerHost{}).runCandidate(t.Context(), "server")
	if err == nil {
		t.Fatal("a refusal that quoted the readiness words passed as readiness")
	}

	if !strings.Contains(err.Error(), "neither ready nor finished") {
		t.Fatalf("the quoted words were read as readiness: %v", err)
	}
}

// A LINE THAT BEGINS WITH THE SENTENCE AND GOES ON IS NOT THE SENTENCE.
func TestRunCandidateIgnoresAReadinessPrefix(t *testing.T) {
	fixedCandidate(t, "echo '"+ServerProbeReadyLine+" but initialisation then failed'\nexec sleep 60")
	shortDeadline(t, 2*time.Second)

	err := (&ledgerHost{}).runCandidate(t.Context(), "server")
	if err == nil {
		t.Fatal("a line that merely began with the readiness sentence passed as readiness")
	}

	if !strings.Contains(err.Error(), "neither ready nor finished") {
		t.Fatalf("the prefix was read as readiness: %v", err)
	}
}

// A LARGE LEDGER'S PROBE IS GIVEN WHAT ITS SCAN IS GIVEN BEYOND THE FLOOR (#1553):
// a candidate slower than the probe's own deadline passes beside a ledger whose
// cold scan may take that long, and the same candidate beside a small one is
// still given up on.
func TestRunCandidateWaitsForALargeLedgersScan(t *testing.T) {
	fixedCandidate(t, "sleep 1\nexit 0")
	shortDeadline(t, 300*time.Millisecond)

	large := &ledgerHost{cfg: &config.Config{Server: &config.ServerConfig{IdentityDir: largeLedger(t)}}}
	if err := large.runCandidate(t.Context(), "server"); err != nil {
		t.Fatalf("a probe beside a large ledger was given only the floor's deadline: %v", err)
	}

	// A NODE'S PROBE OPENS NO LEDGER, and is given nothing for one.
	if err := large.runCandidate(t.Context(), "node"); err == nil ||
		!strings.Contains(err.Error(), "neither ready nor finished within 300ms") {
		t.Fatalf("a slow node probe beside a large ledger was waited for: %v", err)
	}

	small := &ledgerHost{cfg: &config.Config{Server: &config.ServerConfig{IdentityDir: t.TempDir()}}}
	if err := small.runCandidate(t.Context(), "server"); err == nil ||
		!strings.Contains(err.Error(), "neither ready nor finished within 300ms") {
		t.Fatalf("a slow probe beside a small ledger was not given up on at its 300ms deadline: %v", err)
	}

	// A POSTGRESQL CONTROLLER SCANS NO FILE: a billet.db left in its identity
	// directory lengthens nothing.
	postgres := &ledgerHost{cfg: &config.Config{Server: &config.ServerConfig{IdentityDir: largeLedger(t),
		State: &config.StateConfig{Backend: config.StatePostgres}}}}
	if err := postgres.runCandidate(t.Context(), "server"); err == nil ||
		!strings.Contains(err.Error(), "neither ready nor finished within 300ms") {
		t.Fatalf("a slow probe beside a PostgreSQL controller's leftover file was waited for: %v", err)
	}
}

// A PROBE GIVEN UP ON SAYS THE DEADLINE IT WAS GIVEN, which beside a large ledger is
// longer than the floor's (#1553), whether it reported ready or not.
func TestAProbeGivenUpOnSaysItsOwnDeadline(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()

	for _, ready := range []bool{false, true} {
		out := &probeOutput{mark: cli.NewRefusalMark(), ready: make(chan struct{})}

		err := judgeExit(ctx, "server", 7*time.Minute+30*time.Second, nil, out, ready)
		if err == nil || !strings.Contains(err.Error(), "within 7m30s") {
			t.Errorf("ready=%t: a probe given 7m30s was given up on saying %v", ready, err)
		}
	}
}

// A PROBE THAT NEITHER ANSWERS NOR EXITS IS A COULD-NOT-TELL, and could-not-tell
// fails the probe inside the deadline rather than holding the host forever.
func TestRunCandidateGivesUpOnASilentProbe(t *testing.T) {
	fixedCandidate(t, "exec sleep 60")
	shortDeadline(t, 500*time.Millisecond)

	started := time.Now()

	err := (&ledgerHost{}).runCandidate(t.Context(), "server")
	if err == nil {
		t.Fatal("a silent probe passed")
	}

	if !strings.Contains(err.Error(), "neither ready nor finished") {
		t.Fatalf("a silent probe failed for the wrong reason: %v", err)
	}

	if took := time.Since(started); took > 20*time.Second {
		t.Fatalf("a silent probe held the transaction for %s past a half-second deadline", took)
	}
}

// A LEGACY PROBE THAT IGNORES SIGTERM IS KILLED, AND REFUSED. A real release
// answers the stop by exiting zero; one that had to be killed has not proved it
// can stop, and its death by signal is the status it is judged by.
func TestRunCandidateRefusesALegacyProbeThatIgnoresTheStop(t *testing.T) {
	legacyCandidate(t, "trap '' TERM\necho '"+ServerProbeReadyLine+"'\nwhile :; do sleep 1; done")

	previous := probeStopGrace
	probeStopGrace = 500 * time.Millisecond

	t.Cleanup(func() { probeStopGrace = previous })

	started := time.Now()

	err := (&ledgerHost{}).runCandidate(t.Context(), "server")
	if err == nil {
		t.Fatal("a legacy probe that ignored SIGTERM and had to be killed passed")
	}

	if !strings.Contains(err.Error(), "signal: killed") {
		t.Fatalf("the kill was not the verdict: %v", err)
	}

	if took := time.Since(started); took > 15*time.Second {
		t.Fatalf("killing a legacy probe took %s", took)
	}
}

// A LEGACY PROBE THAT DIES BY SIGNAL ON ITS OWN IS REFUSED TOO, whichever channel
// the scheduler picked: the stop this probe sends is answered with a zero, so a
// signalled death is never something the stop explains.
func TestRunCandidateRefusesALegacyProbeThatDiesBySignalAfterReadiness(t *testing.T) {
	legacyCandidate(t, "echo '"+ServerProbeReadyLine+"'\nkill -TERM $$")

	for i := range 10 {
		err := (&ledgerHost{}).runCandidate(t.Context(), "server")
		if err == nil {
			t.Fatalf("run %d: a legacy probe that killed itself after readiness passed", i)
		}

		if !strings.Contains(err.Error(), "signal: terminated") {
			t.Fatalf("run %d: the self-inflicted death was misread: %v", i, err)
		}
	}
}

// AN OPEN OUTPUT OUTRANKS EVERY PROTOCOL VERDICT. A fixed candidate that printed
// the forbidden line, and a legacy candidate that never printed it, are each a
// refusal on their own; with a descendant still holding the output they are a
// cordon, because nothing may be restored over a process the pipe proves alive.
func TestRunCandidateCordonsAFixedProbeThatPrintsTheLineBehindAHolder(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "holder.pid")
	t.Setenv("BILLET_TEST_GRANDCHILD_PIDFILE", pidFile)

	fixedCandidate(t, "sleep 60 &\necho $! > \"$BILLET_TEST_GRANDCHILD_PIDFILE\"\n"+
		"echo '"+ServerProbeReadyLine+"'\nexit 0")
	shortDeadline(t, 2*time.Second)
	shortOutputGrace(t)

	err := (&ledgerHost{}).runCandidate(t.Context(), "server")

	killLater(t, recordedPID(t, pidFile))

	if !errors.Is(err, hostupgrade.ErrUnsafeToRestore) {
		t.Fatalf("a broken protocol with a live descendant behind it did not cordon: %v", err)
	}
}

func TestRunCandidateCordonsASilentLegacyProbeBehindAHolder(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "holder.pid")
	t.Setenv("BILLET_TEST_GRANDCHILD_PIDFILE", pidFile)

	legacyCandidate(t, "sleep 60 &\necho $! > \"$BILLET_TEST_GRANDCHILD_PIDFILE\"\nexit 0")
	// A SILENT LEGACY EXIT WITH A HOLDER REACHES NEITHER THE LINE NOR THE CLOSE, so
	// the probe waits for its deadline before it can look; shortened here.
	shortDeadline(t, 2*time.Second)
	shortOutputGrace(t)

	err := (&ledgerHost{}).runCandidate(t.Context(), "server")

	killLater(t, recordedPID(t, pidFile))

	if !errors.Is(err, hostupgrade.ErrUnsafeToRestore) {
		t.Fatalf("a silent legacy exit with a live descendant behind it did not cordon: %v", err)
	}
}

// A CHILD THAT KEEPS THE CANDIDATE'S OUTPUT CORDONS THE HOST, and is not hunted:
// the parent signals nothing by number, so a process it did not start is not one
// it will kill; and the open output proves that process is alive, so the
// transaction may not restore the ledger over it. The test kills the child
// afterwards.
func TestRunCandidateRefusesAProbeWhoseChildHoldsItsOutput(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	t.Setenv("BILLET_TEST_GRANDCHILD_PIDFILE", pidFile)

	legacyCandidate(t, "sleep 60 &\necho $! > \"$BILLET_TEST_GRANDCHILD_PIDFILE\"\n"+
		"echo '"+ServerProbeReadyLine+"'\nexec sleep 60")
	shortOutputGrace(t)

	// THE CHILD KEEPS THE OUTPUT OPEN, so the stop is followed by the whole stop
	// grace before the kill and the whole output grace before the verdict;
	// shortened here so the test does not sit through them.
	previousStop := probeStopGrace
	probeStopGrace = 500 * time.Millisecond

	t.Cleanup(func() { probeStopGrace = previousStop })

	err := (&ledgerHost{}).runCandidate(t.Context(), "server")

	killLater(t, recordedPID(t, pidFile))

	if err == nil {
		t.Fatal("a probe whose child held its output open passed")
	}

	if !strings.Contains(err.Error(), "still holds its output") {
		t.Fatalf("the held output was misread: %v", err)
	}

	if !errors.Is(err, hostupgrade.ErrUnsafeToRestore) {
		t.Fatalf("a live descendant was reported as an ordinary refusal, which rolls back over "+
			"it: %v", err)
	}
}

// A CANDIDATE THAT CANNOT PRINT ITS OWN USAGE IS REFUSED BEFORE IT IS PROBED, and
// the refusal names the question it could not answer.
func TestRunCandidateRefusesACandidateWhoseUsageFails(t *testing.T) {
	path := filepath.Join(t.TempDir(), "billet")
	if err := forkSafeWriteFile(path, []byte("#!/bin/sh\necho 'no such command' >&2\nexit 2\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	previous := installedBinary
	installedBinary = path

	t.Cleanup(func() { installedBinary = previous })

	err := (&ledgerHost{}).runCandidate(t.Context(), "server")
	if err == nil {
		t.Fatal("a candidate whose -h exited 2 was probed and passed")
	}

	if !strings.Contains(err.Error(), "usage could not be read") {
		t.Fatalf("the usage failure was misread: %v", err)
	}
}

// A RELEASE THROUGH v0.9.0 PROVES READINESS ONLY BY SAYING SO. One that exits zero
// without the line has proved nothing, and a zero here is a could-not-tell, which
// never passes.
func TestRunCandidateRefusesALegacyProbeThatExitsWithoutTheLine(t *testing.T) {
	legacyCandidate(t, "exit 0")

	err := (&ledgerHost{}).runCandidate(t.Context(), "server")
	if err == nil {
		t.Fatal("a legacy candidate that exited zero without the readiness line passed")
	}

	if !strings.Contains(err.Error(), "proves readiness only by printing") {
		t.Fatalf("the silent exit was misread: %v", err)
	}
}

// THE USAGE QUESTION IS BOUNDED TOO. A candidate whose -h leaves a process on its
// output would otherwise hold the transaction before the probe even ran, with the
// services already stopped. The test kills the holder afterwards.
func TestRunCandidateRefusesACandidateWhoseUsageLeavesAProcessOnItsOutput(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "holder.pid")
	t.Setenv("BILLET_TEST_GRANDCHILD_PIDFILE", pidFile)

	path := filepath.Join(t.TempDir(), "billet")
	script := "#!/bin/sh\n" + usageHandlerThatAlso(true,
		"  sleep 60 &\n  echo $! > \"$BILLET_TEST_GRANDCHILD_PIDFILE\"\n") + "exit 0\n"

	if err := forkSafeWriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	previous := installedBinary
	installedBinary = path

	t.Cleanup(func() { installedBinary = previous })
	shortUsageBounds(t)

	started := time.Now()

	err := (&ledgerHost{}).runCandidate(t.Context(), "server")

	killLater(t, recordedPID(t, pidFile))

	if err == nil {
		t.Fatal("a candidate whose -h left a process on its output was probed and passed")
	}

	if !strings.Contains(err.Error(), "still holds its output") {
		t.Fatalf("the held usage output was misread: %v", err)
	}

	if !errors.Is(err, hostupgrade.ErrUnsafeToRestore) {
		t.Fatalf("a live descendant of the usage was reported as an ordinary refusal: %v", err)
	}

	if took := time.Since(started); took > 20*time.Second {
		t.Fatalf("the usage question held the transaction for %s past a one-second bound", took)
	}
}

// AND A FAILED USAGE WITH SOMETHING STILL ALIVE BEHIND IT CORDONS TOO. The
// non-zero exit is the smaller fact; the live descendant is the one the
// transaction has to act on.
func TestRunCandidateCordonsWhenAFailedUsageLeavesAProcessOnItsOutput(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "holder.pid")
	t.Setenv("BILLET_TEST_GRANDCHILD_PIDFILE", pidFile)

	path := filepath.Join(t.TempDir(), "billet")
	script := "#!/bin/sh\nif [ \"$2\" = -h ]; then\n  sleep 60 &\n" +
		"  echo $! > \"$BILLET_TEST_GRANDCHILD_PIDFILE\"\n  echo 'no such command' >&2\n  exit 2\nfi\nexit 0\n"

	if err := forkSafeWriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	previous := installedBinary
	installedBinary = path

	t.Cleanup(func() { installedBinary = previous })
	shortUsageBounds(t)

	err := (&ledgerHost{}).runCandidate(t.Context(), "server")

	killLater(t, recordedPID(t, pidFile))

	if !errors.Is(err, hostupgrade.ErrUnsafeToRestore) {
		t.Fatalf("a failed usage with a live descendant did not cordon: %v", err)
	}
}

// THE DEADLINE IS THE PROBE'S OWN, NEVER exec.CommandContext's. exec's deadline
// kill runs beside its Wait, and on a kernel without pidfd that is a signal to a
// number the Wait may just have freed; the two functions that run the candidate
// keep the deadline themselves and send every signal through the handle before
// the one Wait. Asserted on the source, because a pid reuse cannot be staged.
func TestTheCandidateIsNeverRunUnderExecsOwnDeadline(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "hostupgrade.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}

	seen := map[string]bool{}

	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || (fn.Name.Name != "runCandidate" && fn.Name.Name != "candidateHoldsOnFlag") {
			continue
		}

		seen[fn.Name.Name] = true

		ast.Inspect(fn.Body, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}

			if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "exec" && sel.Sel.Name == "CommandContext" {
				t.Errorf("%s runs the candidate under exec.CommandContext, whose deadline kill races "+
					"its Wait", fn.Name.Name)
			}

			return true
		})
	}

	for _, name := range []string{"runCandidate", "candidateHoldsOnFlag"} {
		if !seen[name] {
			t.Errorf("%s was not found in hostupgrade.go", name)
		}
	}
}

// mainsRefusal is the shell for what cli.Main writes for a failed command: a
// newline, the mark it was handed and a newline, then the error.
func mainsRefusal(lines ...string) string {
	body := "[ -n \"$BILLET_REFUSAL_MARK\" ] && printf '\\n%s\\n' \"$BILLET_REFUSAL_MARK\" >&2\n"
	for _, line := range lines {
		body += "echo '" + line + "' >&2\n"
	}

	return body
}

// A FAILED CHECK'S OWN REFUSAL LEADS ITS FAILURE (#1255), and all of it: the
// check prints its report first and cli.Main writes the error last, after the
// mark it was handed, so the refusal is what follows the mark, a joined error
// whose later member also begins "billet: " included, and a report line that
// begins so is not taken for it. Everything the candidate said follows, without
// the mark.
func TestRunCandidateLeadsWithTheCandidatesOwnRefusal(t *testing.T) {
	fixedCandidate(t, "echo 'config   /etc/billet/billet.yaml'\n"+
		"echo 'billet: a report line that only looks like a refusal'\n"+
		"echo 'listen   127.0.0.1:8443'\n"+
		mainsRefusal("billet: server state: the ledger refused the probe",
			"(if this run IS the quiescent probe, pass --maintenance-probe)",
			"billet: the identity artefacts could not be handed back")+
		"exit 1")

	err := (&ledgerHost{}).runCandidate(t.Context(), "check", "--maintenance-probe")
	if err == nil {
		t.Fatal("a check that exited 1 passed")
	}

	const refusal = "billet: server state: the ledger refused the probe\n" +
		"(if this run IS the quiescent probe, pass --maintenance-probe)\n" +
		"billet: the identity artefacts could not be handed back"

	want := "check: exit status 1: " + refusal + "\n--- its whole output ---\n" +
		"config   /etc/billet/billet.yaml\nbillet: a report line that only looks like a refusal\n" +
		"listen   127.0.0.1:8443\n" + refusal + "\n"
	if err.Error() != want {
		t.Fatalf("the failure is not the candidate's own refusal and then everything it said:\ngot  %q\nwant %q",
			err.Error(), want)
	}
}

// A REPORT WHOSE LAST LINE HAS NO NEWLINE still leaves the mark on a line of its
// own, since cli.Main writes one before it, and the line keeps its words.
func TestRunCandidateFindsTheMarkAfterAnUnfinishedLine(t *testing.T) {
	fixedCandidate(t, "printf 'listen   127.0.0.1:8443'\n"+
		mainsRefusal("billet: server state: the ledger refused the probe",
			"billet: the identity artefacts could not be handed back")+"exit 1")

	err := (&ledgerHost{}).runCandidate(t.Context(), "check")

	const refusal = "billet: server state: the ledger refused the probe\n" +
		"billet: the identity artefacts could not be handed back"

	want := "check: exit status 1: " + refusal + "\n--- its whole output ---\nlisten   127.0.0.1:8443\n" + refusal + "\n"
	if err == nil || err.Error() != want {
		t.Fatalf("got %v\nwant %q", err, want)
	}
}

// A CANDIDATE KILLED BY A SIGNAL WROTE NO REFUSAL, so a line of its report that
// begins "billet: " is not taken for one: it is quoted as it said it.
func TestRunCandidateTakesNoReportLineForTheRefusalOfOneKilledByASignal(t *testing.T) {
	fixedCandidate(t, "echo 'billet: a report line that only looks like a refusal'\nkill -9 $$")

	err := (&ledgerHost{}).runCandidate(t.Context(), "check")

	if want := "check: signal: killed: billet: a report line that only looks like a refusal\n"; err == nil ||
		err.Error() != want {
		t.Fatalf("got %v\nwant %q", err, want)
	}
}

// A CANDIDATE THAT WRITES NO MARK, a release before it, is read by its last line
// beginning "billet: ", which is where cli.Main has always written its error,
// whether or not the output ends in a newline.
func TestRunCandidateReadsAnOlderCandidatesRefusalFromItsLastLine(t *testing.T) {
	fixedCandidate(t, "echo 'config   /etc/billet/billet.yaml'\n"+
		"echo 'billet: a report line that only looks like a refusal'\n"+
		"printf 'billet: server state: the ledger refused the probe' >&2\nexit 1")

	err := (&ledgerHost{}).runCandidate(t.Context(), "check")

	want := "check: exit status 1: billet: server state: the ledger refused the probe\n--- its whole output ---\n" +
		"config   /etc/billet/billet.yaml\nbillet: a report line that only looks like a refusal\n" +
		"billet: server state: the ledger refused the probe"
	if err == nil || err.Error() != want {
		t.Fatalf("got %v\nwant %q", err, want)
	}
}

// WHAT cli.Main REALLY WRITES, read the way runCandidate reads it: a joined
// error whose later member begins "billet: " is the refusal whole, the report
// before it is not, and the mark is gone from what the candidate said.
func TestTheRefusalIsWhatCliMainWritesAfterItsMark(t *testing.T) {
	t.Parallel()

	out := &probeOutput{mark: cli.NewRefusalMark(), ready: make(chan struct{})}

	failed := errors.Join(errors.New("server state: the ledger refused the probe"),
		errors.New("billet: the identity artefacts could not be handed back"))
	tree := func(*cli.Lifecycle) []cli.Command {
		return []cli.Command{{Name: "check", Run: func(_ context.Context, env cli.Env, _ []string) error {
			fmt.Fprint(env.Stdout, "config   /etc/billet/billet.yaml\nbillet: a report line\nlisten   unfinished")

			return failed
		}}}
	}

	cli.Main([]string{"check"}, cli.Env{Stdout: out, Stderr: out, RefusalMark: out.mark}, tree, func(int) {})

	const refusal = "billet: server state: the ledger refused the probe\n" +
		"billet: the identity artefacts could not be handed back"
	if got := out.refusal(true); got != refusal {
		t.Errorf("the refusal is %q, want %q", got, refusal)
	}

	if want := "config   /etc/billet/billet.yaml\nbillet: a report line\nlisten   unfinished\n" + refusal + "\n"; out.String() != want {
		t.Errorf("what the candidate said is %q, want %q", out.String(), want)
	}
}

// AND A CANDIDATE THAT WROTE NO REFUSAL OF ITS OWN is quoted as it said it, and
// an older one whose refusal is its first line is read from there.
func TestRunCandidateQuotesAFailureWithoutARefusalAsItSaidIt(t *testing.T) {
	fixedCandidate(t, "echo 'config   /etc/billet/billet.yaml'\necho 'killed by something else' >&2\nexit 2")

	err := (&ledgerHost{}).runCandidate(t.Context(), "check")
	if err == nil {
		t.Fatal("a check that exited 2 passed")
	}

	if want := "check: exit status 2: config   /etc/billet/billet.yaml\nkilled by something else\n"; err.Error() != want {
		t.Fatalf("got %q, want %q", err.Error(), want)
	}

	fixedCandidate(t, "echo 'billet: config: no such file' >&2\nexit 1")

	err = (&ledgerHost{}).runCandidate(t.Context(), "check")
	if want := "check: exit status 1: billet: config: no such file\n--- its whole output ---\n" +
		"billet: config: no such file\n"; err == nil || err.Error() != want {
		t.Fatalf("got %v, want %q", err, want)
	}
}
