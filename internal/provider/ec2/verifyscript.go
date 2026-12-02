package ec2

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/junioryono/billet/internal/guestassets"
	"github.com/junioryono/billet/internal/runnerimages"
)

// The report's frame.
//
// A NONCE MINTED PER RUN, AND IT BRACKETS THE BLOCK RATHER THAN SIGNING IT. What
// it buys is that the block billet reads is THIS verification's: a console buffer
// holds 64 KiB of whatever the machine printed, so a fixed marker could be
// satisfied by an image that echoes it, or by a stale read of an earlier run. It
// buys nothing against an image that is lying on purpose — see VerifyImage, where
// that limit is stated rather than papered over.
const (
	reportBegin = "billet-verify-begin"
	reportEnd   = "billet-verify-end"
)

// reportVerdictKey is the one field that decides the outcome; reportStepKey names
// the check that was running when the script stopped.
//
// FROM A CLOSED SET BILLET ITSELF WROTE INTO THE SCRIPT, which is the same rule
// the tart backend follows for its launch status file: whatever a machine prints
// is the machine's to choose, so what billet renders back to an operator is a
// token out of a vocabulary billet emitted, never a line lifted off the console.
const (
	reportVerdictKey = "verdict"
	reportStepKey    = "step"
)

// The two verdicts the script can write. Anything else is a machine saying
// something billet has no word for, and is discarded rather than rendered.
const (
	verdictOK   = "ok"
	verdictFail = "fail"
)

// reportSchema is exactly what billet will read out of a console: the keys the
// script it sent emits, and the step labels that script can report.
//
// BUILT WHILE THE SCRIPT IS WRITTEN, NOT BESIDE IT. A key shape alone is not an
// allowlist — `secret=…` matches it perfectly — and a hand-kept list of names is a
// second reading of what the emitter does, which drifts silently the first time a
// field is added. So every writer below records what it emitted, and this is
// simply what came back.
//
// PASSED BY VALUE AND STILL RECORDED INTO, because the two maps are what the
// struct is: a copy shares them, so a writer given a copy adds to the same sets
// the caller will read. Said out loud because a value receiver that mutates reads
// like a mistake, and the alternative — threading a pointer through five writers
// — buys nothing but a chance to pass a nil one.
//
// A ZERO reportSchema ALLOWS NOTHING, which is the safe direction for the value a
// caller gets from a var declaration or a failed construction. verifyScript's own
// error paths do NOT return a zero one — they return whatever had been recorded
// by then, which for a gate failure is already several keys and labels — and no
// caller may use it, because a schema is only meaningful beside the script it was
// built from. Every caller discards it when generation fails.
type reportSchema struct {
	// begin and end frame the block: the verifier's report or the build's verdict.
	begin string
	end   string
	keys  map[string]struct{}
	steps map[string]struct{}
}

func newReportSchema(begin, end string) reportSchema {
	return reportSchema{
		begin: begin,
		end:   end,
		keys:  map[string]struct{}{},
		steps: map[string]struct{}{},
	}
}

// allows reports whether a report line is one this script could have written.
//
// THE VERDICT AND THE STEP ARE CHECKED BY VALUE, not merely by name, because they
// are the two fields billet acts on and renders. Every other field is data for an
// operator to read, bounded by the key set and the printable-ASCII rule.
func (s reportSchema) allows(key, value string) bool {
	if _, ok := s.keys[key]; !ok {
		return false
	}

	switch key {
	case reportVerdictKey:
		return value == verdictOK || value == verdictFail
	case reportStepKey:
		_, ok := s.steps[value]

		return ok
	}

	return true
}

// verifyStepVar is the shell variable holding that label.
const verifyStepVar = "billet_step"

// verifyRunAsRunner is the shell function every tool is executed through.
//
// UNDER THE JOB'S OWN PRIVILEGE DROP, WHICH IS MOST OF THE POINT OF DOING THIS AT
// ALL. The in-build gate runs each binary as root with the builder's environment
// inherited, and that answers a question no job asks. A job reaches the toolcache
// as the unprivileged runner account under `env -i` carrying only the image's own
// declared variables, so present on disk is not the same as findable by a job: a
// directory only root can traverse, a variable only root's environment carried,
// or a missing supplementary group are each invisible to the build and fatal to a
// workflow.
const verifyRunAsRunner = "billet_as_runner"

// verifyDwellRounds and verifyDwellSeconds are how long the verifier keeps
// re-announcing its answer before it powers off.
//
// IT REPEATS BECAUSE THE CONSOLE LAGS. EC2 posts buffered console output around a
// state transition rather than continuously, and the live read (`Latest`) is
// documented as Nitro-only. Running the procedure by hand while this verifier was
// written, two probes powered off before AWS had flushed and their answers were
// lost — which is the worst shape a check can have: an empty console is
// indistinguishable from a boot that printed nothing, so the failure is
// intermittent and teaches whoever meets it to re-run rather than to look.
//
// MEASURED NOW, ON A REAL BUILD: `Latest=true` was accepted on the c7i.large this
// picks — refusedLatestConsole never fired, so nothing fell back to the buffered
// read — and billet had a complete block 4m40s after RunInstances, terminating the
// verifier immediately. The dwell was nowhere near spent. What that 4m40s does NOT
// separate is boot from gate from console lag: the script runs about twenty-five
// tool invocations through the privilege drop and a `du` over 5.1GiB of toolcache
// before it prints anything, so most of it is work rather than waiting, and the
// console's own latency is still unmeasured.
//
// SO THE VERIFIER OUTLIVES ITS OWN ANSWER. billet terminates it the moment it
// reads a complete block, so the dwell costs nothing on the path where everything
// works; what it buys is that the instance is still RUNNING while billet reads,
// which is the state both console paths can answer from.
//
// AND THE POWEROFF AT THE END IS TWO THINGS AT ONCE.
//
// It is MOST of a leak bound: the verifier launches with
// InstanceInitiatedShutdownBehavior=terminate — the opposite of the builder,
// which has to leave a disk behind to snapshot — so an instance billet loses
// track of between RunInstances and its terminate usually ends itself rather than
// running until somebody notices. It is not ALL of one, and the gap is exactly
// the case this command exists for: an image whose cloud-init is broken, or that
// panics on boot, never reaches this script. That instance is found the same way
// a leaked builder is, by the per-build owner tag; see VerifyImage.
//
// And on the BUFFERED console path the shutdown is expected to be the flush. AWS
// documents that buffer as posted around a state transition rather than
// continuously, so a shape with no live read should answer little while the
// machine runs and more once it stops. That is a reading of the documentation,
// not something billet has measured, which is why the dwell is deliberately
// SHORTER than verifyWindow rather than tuned: whichever path delivers, the
// report lands with minutes of billet's poll still to run.
const (
	verifyDwellRounds  = 24
	verifyDwellSeconds = 20
)

// minVerifiedFreeGiB is what a booted image must have left on its root.
//
// THE CHECK WITHOUT IT PROVED ONLY THAT df ANSWERED. A verifier that reads a
// number and compares it to nothing passes an image with one kilobyte free, which
// then fails every job on ENOSPC — and the standalone `billet ami verify` takes an
// image id from an operator, so the image is not necessarily one this billet just
// sized.
//
// FOUR, AND THE MEASUREMENT IT IS SET AGAINST IS THIS VERIFICATION'S OWN REPORT.
// A live build on 2026-08-28 read, from a machine booted off the AMI it had just
// produced: root_total_kib=29378688, root_used_kib=10785452,
// root_free_kib=18576852 — 28GiB usable, 10.3 used, 17.7 free, with the toolcache
// alone at 5.1GiB. So the floor sits far below what a real image leaves.
//
// AND IT IS NOT THE UNGROWN-FILESYSTEM ARGUMENT, WHICH THAT MEASUREMENT KILLED.
// The first version of this reasoned that cloud-init failing to grow the root onto
// the larger volume leaves Canonical's declared 8GiB holding the same content, and
// that 4 separates the two. It does not: 10.3GiB of content does not fit on an
// 8GiB root at all, so that build fails long before anything boots it. The honest
// statement is narrower — this catches an artifact whose root is nearly full,
// which is a state `billet ami verify` can be handed by an operator and a build
// cannot produce. A number derived from a story the numbers do not support is the
// proxy mistake one line down, so it is corrected rather than kept.
//
// NOT minBuilderFreeGiB, WHICH MEASURES A DIFFERENT THING. That is what the BUILD
// needs before it starts unpacking; this is what the finished artifact must have
// left. Reusing one for the other is the proxy-for-the-property mistake this
// package keeps finding.
const minVerifiedFreeGiB = 4

// verifyNonce is what may be interpolated into the script's marker lines.
//
// CHECKED EVEN THOUGH BILLET MINTS IT. It reaches a script that runs as root on a
// machine billet pays for, and this package has already had one injection through
// a value that "could only be" well-formed: --runner-version reached a URL
// through strconv.Quote, which is GO quoting, and `$(poweroff)` ran.
var verifyNonce = regexp.MustCompile(`^[0-9a-f]{32}$`)

// reportKey is what a report line's key must look like before billet will render
// it. Lowercase, because the toolcache names it is derived from are not.
var reportKey = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

// toolcacheName is what a toolcache directory named by the declaration may be
// before it is interpolated into the script. The digest on the declaration proves
// provenance, not that its strings are safe shell syntax.
var toolcacheName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_+-]{0,31}$`)

// componentsFile is where the build records the components it installed, one
// line of `name:version` joined by commas; the verifier reports it back and the
// promotion stamps it.
const componentsFile = "/etc/billet-image-components"

// componentPaths is what each component leaves in an image that a job runs or
// reads: an executable marked x, a directory d. A test holds it to
// check-guest-component.sh's own list, which the build's `present` asked; the
// verifier asks the runner to execute each x and read each d, and componentRuns
// what a path alone cannot prove.
var componentPaths = map[string][]string{
	"android-sdk": {"d /usr/local/lib/android/sdk", "x /usr/local/lib/android/sdk/cmdline-tools/latest/bin/sdkmanager"},
	"claude-code": {"x /usr/local/bin/claude"},
	"codeql":      {"d /opt/hostedtoolcache/CodeQL"},
	"codex":       {"x /usr/local/bin/codex"},
	"firefox":     {"x /usr/bin/firefox", "d /usr/local/share/gecko_driver", "x /usr/bin/geckodriver"},
	"google-chrome": {"x /usr/bin/google-chrome", "d /opt/google/chrome",
		"d /usr/local/share/chromedriver-linux64", "x /usr/bin/chromedriver",
		"d /usr/local/share/chromium", "x /usr/bin/chromium"},
	"microsoft-edge": {"x /usr/bin/microsoft-edge", "d /usr/local/share/edge_driver", "x /usr/bin/msedgedriver"},
}

// componentVariables is what each component's installer adds to the job's
// environment, line for line, and componentVariablePrefixes the lines whose value
// goes on with a version, by the path it starts with. An image that records the
// component carries each; one that does not names none of them. A test holds both
// to check-guest-component.sh's own lists, which the build's `present` and `absent`
// asked.
var (
	componentVariables = map[string][]string{
		"android-sdk": {"ANDROID_HOME=/usr/local/lib/android/sdk",
			"ANDROID_SDK_ROOT=/usr/local/lib/android/sdk"},
		"claude-code": nil,
		"codeql":      nil,
		"codex":       nil,
		"firefox":     {"GECKOWEBDRIVER=/usr/local/share/gecko_driver"},
		"google-chrome": {"CHROME_BIN=/usr/bin/google-chrome",
			"CHROMEWEBDRIVER=/usr/local/share/chromedriver-linux64"},
		"microsoft-edge": {"EDGEWEBDRIVER=/usr/local/share/edge_driver"},
	}
	componentVariablePrefixes = map[string][]string{
		"android-sdk": {"ANDROID_NDK=/usr/local/lib/android/sdk/ndk/",
			"ANDROID_NDK_HOME=/usr/local/lib/android/sdk/ndk/",
			"ANDROID_NDK_ROOT=/usr/local/lib/android/sdk/ndk/",
			"ANDROID_NDK_LATEST_HOME=/usr/local/lib/android/sdk/ndk/"},
		"claude-code":    nil,
		"codeql":         nil,
		"codex":          nil,
		"firefox":        nil,
		"google-chrome":  nil,
		"microsoft-edge": nil,
	}
)

// componentVariableNames is every variable a component's installer sets.
func componentVariableNames(name string) []string {
	lines := slices.Concat(componentVariables[name], componentVariablePrefixes[name])
	out := make([]string, 0, len(lines))

	for _, line := range lines {
		variable, _, _ := strings.Cut(line, "=")
		out = append(out, variable)
	}

	return out
}

// componentRuns is what the runner executes for a component whose paths prove
// nothing about whether it works. CodeQL's only path is the toolcache directory,
// which an empty or broken entry also satisfies, so its bundle is run.
//
// EACH RUNS AS `sh -c RUN sh "$billet_root"`, so a path in it is under "$1".
var componentRuns = map[string]string{
	"codeql": "for c in \"$1\"/opt/hostedtoolcache/CodeQL/*/x64/codeql/codeql; do " +
		"\"$c\" version >/dev/null 2>&1 && exit 0; done; exit 1",
}

// toolchain is one toolchain a job finds on PATH, and the arguments that make it
// say its version.
type toolchain struct {
	name string
	args string
}

// toolchainsFor is what the verifier runs through the job's own path on an image
// of arch: the languages GitHub's template installs that a workflow calls by name
// rather than through a setup action (ADR-022). Haskell is x64's alone, because
// GitHub's arm64 image has none.
func toolchainsFor(arch string) []toolchain {
	out := []toolchain{
		{"rustc", "--version"},
		{"cargo", "--version"},
		{"swift", "--version"},
		{"go", "version"},
		{"node", "--version"},
		{"python3", "--version"},
		{"java", "-version"},
		{"dotnet", "--version"},
		{"pwsh", "--version"},
	}

	if arch == "x64" {
		out = append(out, toolchain{"ghc", "--version"})
	}

	return out
}

// verifyScript is what a machine booted from the produced AMI runs.
//
// NO `set -x`, AND THAT IS NOT A STYLE CHOICE. EC2 keeps the last 64 KiB of
// console output; a trace of the toolcache gate would push the report out of that
// window and leave billet reading a boot log with no answer in it.
func verifyScript(arch string, contract int, nonce string) (string, reportSchema, error) {
	schema := newReportSchema(reportBegin, reportEnd)

	if arch != "x64" && arch != "arm64" {
		return "", schema, fmt.Errorf("ec2: cannot verify an image for architecture %q, which "+
			"is not x64 or arm64", arch)
	}

	if !verifyNonce.MatchString(nonce) {
		return "", schema, fmt.Errorf("ec2: %q is not a verification nonce", nonce)
	}

	var (
		b     strings.Builder
		tools []toolReport
	)

	if contract >= 2 {
		ts, err := runnerimages.LoadFor(arch)
		if err != nil {
			return "", schema, fmt.Errorf("ec2: %w", err)
		}

		if tools, err = toolReports(ts); err != nil {
			return "", schema, err
		}
	}

	// ONE WRITER FOR THE STEP LABEL, so a label that reaches the script is the same
	// string that reaches the schema. Two of these — one emitting and one listing —
	// is how a reader ends up refusing a label the script really does write.
	step := func(label string) {
		schema.steps[label] = struct{}{}
		b.WriteString(verifyStepVar + "='" + label + "'\n")
	}

	b.WriteString("#!/bin/sh\nset -eu\n")

	// THE VERDICT IS fail UNTIL THE LAST LINE SETS IT, so every way out of this
	// script that is not "reached the end" reports a failure. `set -e` plus an EXIT
	// trap is what makes that true of an assertion that aborts as well as one that
	// returns; checking each command's status instead is a list that has to stay
	// complete, and this script's whole job is to be complete.
	b.WriteString("billet_verdict=" + verdictFail + "\n")

	writeVerifyReport(&b, schema, nonce, tools)

	step("start")

	b.WriteString("trap billet_dwell EXIT\n")

	writeRunAsRunner(&b)

	// FREE SPACE, WHICH ONLY A BOOTED MACHINE CAN ANSWER. cloud-init's growpart and
	// resizefs run in the `init` stage of a FIRST boot, so what the builder measured
	// says nothing about what an instance launched from the image is given.
	step("disk")
	b.WriteString("billet_root_total_kib=$(df -Pk / | awk 'NR == 2 { print $2 }')\n")
	b.WriteString("billet_root_used_kib=$(df -Pk / | awk 'NR == 2 { print $3 }')\n")
	b.WriteString("billet_root_free_kib=$(df -Pk / | awk 'NR == 2 { print $4 }')\n")

	// A VALUE THAT IS NOT A NUMBER MUST FAIL, NOT PASS — the same rule, and the same
	// measured reason, as the builder's own free-space gate. `[ "$x" -lt N ]` exits
	// 2 on garbage, and a `case` in front of it is what stops that being read as
	// "not less than".
	b.WriteString("case \"${billet_root_free_kib:-}\" in\n")
	b.WriteString("  ''|*[!0-9]*)\n")
	b.WriteString("    echo \"df reported '${billet_root_free_kib:-}' free on this image's " +
		"root, which is not a number\" >&2\n")
	b.WriteString("    exit 1 ;;\n")
	b.WriteString("esac\n")

	// AND THE NUMBER IS COMPARED TO SOMETHING. See minVerifiedFreeGiB: a check that
	// reads a value and compares it to nothing proves that df ran.
	b.WriteString("if [ \"$billet_root_free_kib\" -lt " +
		strconv.Itoa(minVerifiedFreeGiB*1024*1024) + " ]; then\n")
	b.WriteString("  echo \"this image has ${billet_root_free_kib}KiB free on its root and a " +
		"job needs at least " + strconv.Itoa(minVerifiedFreeGiB) + "GiB; the filesystem was " +
		"probably never grown onto the volume (growpart, resizefs)\" >&2\n")
	b.WriteString("  exit 1\n")
	b.WriteString("fi\n")

	// THE RUNNER EXECUTES, THROUGH THE PATH A JOB TAKES. A missing libicu, a file
	// the snapshot lost, or a permission the builder had and the runner account does
	// not all land here rather than on somebody's first job.
	//
	// ASSERTED SEPARATELY FROM WHAT IT PRINTED, because a pipeline's status is the
	// LAST command's: `v=$(cmd | head -1)` reports head's success whatever cmd did,
	// so the assertion has to be the bare invocation.
	step("runner")
	b.WriteString(verifyRunAsRunner +
		" /opt/actions-runner/bin/Runner.Listener --version >/dev/null\n")
	b.WriteString("billet_runner=$(" + verifyRunAsRunner +
		" /opt/actions-runner/bin/Runner.Listener --version 2>&1 | head -1)\n")

	if contract >= 3 {
		writeVerifyEntryPoint(&b, step)
	}

	if contract >= 1 {
		writeVerifyDocker(&b, step)
	}

	if contract >= 2 {
		step("toolcache")
		b.WriteString("billet_toolcache_kib=$(du -sk " + toolcacheDir +
			" 2>/dev/null | awk '{ print $1 }')\n")

		writeVerifyToolcacheInventory(&b, tools)
	}

	if contract >= 4 {
		writeVerifyToolchains(&b, step, arch)
		writeVerifyComponents(&b, step)
	}

	if contract >= 5 {
		writeVerifyGuestCaches(&b, step)

		// THE RECORD NAMES THE RUNNER THAT RUNS, because the cache conformance
		// workflow refuses a candidate image by it, and a record of another version
		// would pass an image that is not the one under test. Here, under the root
		// the components step set, so a test points it at a fixture.
		step("image record")
		b.WriteString("test \"$(sed -n 's/^RUNNER_VERSION=//p' \"$billet_root\"" + imageRecordPath +
			")\" = \"$billet_runner\"\n")
		b.WriteString("test \"$(sed -n 's/^AMI_CONTRACT=//p' \"$billet_root\"" + imageRecordPath +
			")\" = '" + strconv.Itoa(contract) + "'\n")
	}

	step("done")
	b.WriteString("billet_verdict=" + verdictOK + "\n")

	return b.String(), schema, nil
}

// toolReport is one toolcache directory the report lists, under a name that is a
// legal shell variable and a legal report key.
//
// NEITHER IS FREE. The declaration's own names carry capitals and a hyphen —
// `Java_Temurin-Hotspot_jdk` is not a shell identifier at all, and
// `billet_tc_Java_Temurin-Hotspot_jdk=…` is a command, not an assignment. So the
// path keeps the declaration's spelling and the variable and key get a derived
// one, checked rather than assumed to fit.
type toolReport struct {
	dir string
	key string
}

func toolReports(ts runnerimages.Toolset) ([]toolReport, error) {
	names := make([]string, 0, len(ts.Toolcache)+1)

	for _, entry := range ts.Toolcache {
		if !slices.Contains(names, entry.Name) {
			names = append(names, entry.Name)
		}
	}

	if len(ts.Java.Versions) > 0 && !slices.Contains(names, "Java_Temurin-Hotspot_jdk") {
		names = append(names, "Java_Temurin-Hotspot_jdk")
	}

	out := make([]toolReport, 0, len(names))

	for _, name := range names {
		if !toolcacheName.MatchString(name) {
			return nil, fmt.Errorf("ec2: %q is not a toolcache name this verification will "+
				"look for", name)
		}

		key := "tc_" + strings.Map(func(r rune) rune {
			switch {
			case r >= 'A' && r <= 'Z':
				return r + ('a' - 'A')
			case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
				return r
			default:
				return '_'
			}
		}, name)

		// REFUSED RATHER THAN DROPPED. A key billet cannot render is a line the
		// report would silently lose, and a silently shorter report reads exactly
		// like a passing one.
		if !reportKey.MatchString(key) {
			return nil, fmt.Errorf("ec2: the toolcache name %q becomes the report key %q, which "+
				"billet will not render", name, key)
		}

		// AND REFUSED WHEN TWO NAMES SHARE A KEY. The parser refuses a report that
		// names a key twice, so a collision would leave every verification with no
		// report at all, timing out rather than saying why.
		for _, earlier := range out {
			if earlier.key == key {
				return nil, fmt.Errorf("ec2: the toolcache names %q and %q both become the report "+
					"key %q", earlier.dir, name, key)
			}
		}

		out = append(out, toolReport{dir: name, key: key})
	}

	return out, nil
}

// writeRunAsRunner emits the function that runs a command exactly as a job's
// first process runs it.
//
// ONE INVOCATION, SHARED WITH THE ENTRY POINT THE IMAGE CARRIES. privilegeDrop is
// what /usr/local/bin/billet-runner execs through and imageEnvFile is where it
// reads its variables; spelling either a second way here would let this pass
// while every job failed, which is exactly what a hand-written second copy of
// privilegeDrop caused once already. writeRunnerEnv builds the environment the
// way the entry point builds it, so billet-exec-env is proved on the artifact too.
func writeRunAsRunner(b *strings.Builder) {
	b.WriteString(verifyRunAsRunner + "() {\n")
	writeRunnerEnv(b, "  ")
	b.WriteString("  " + privilegeDrop + " \"$@\"" + runnerEnvStream)
	b.WriteString("}\n")
}

// writeVerifyDocker asserts what AMIContract 1 is about, on the daemon the image
// actually starts.
//
// THIS IS THE CHECK THE WHOLE VERIFIER IS ABOUT. The in-build version asserted a
// driver on a daemon apt had already started before daemon.json was written, read
// `overlayfs` where the image itself reports `overlay2`, and failed every build
// against a correct artifact. Restarting fixed the build; asking a machine booted
// FROM the image is what makes the answer about the image.
//
// THE DATA ROOT FIRST AND THE DRIVER LAST, which is the in-build gate's ordering
// and its reason: the cache attaches a fenced filesystem at /var/lib/docker, so
// where the bytes land is the property and the driver string is Docker's to
// rename. Both sides are canonicalised because a LEXICAL comparison accepts
// /var/lib/docker/../containerd, which resolves to exactly the directory this
// exists to keep Docker out of.
func writeVerifyDocker(b *strings.Builder, step func(string)) {
	step("docker")

	// A FRESH BOOT IS ALLOWED TO BE SLOW. A verification run of a finished image
	// measured docker inactive at the instant a check ran and a container running
	// seven seconds later, so without this the assertion is about a daemon that has
	// not started yet — a flake that reports a good image as broken.
	b.WriteString("i=0\n")
	b.WriteString("while [ $i -lt 120 ] && ! docker info >/dev/null 2>&1; do\n")
	b.WriteString("  i=$((i+1)); sleep 1\n")
	b.WriteString("done\n")
	b.WriteString("docker info >/dev/null\n")

	// AND THE RUNNER CAN REACH IT, WHICH IS A DIFFERENT QUESTION FROM WHETHER IT IS
	// UP. Everything else here is a property of the DAEMON and reads the same
	// whoever asks; this is a property of the IMAGE's accounts, and it is the one a
	// job depends on. The build does `usermod -aG docker runner`, and a supplementary
	// group that did not take is invisible to every check that runs as root — an
	// image where `docker info` is perfect and every workflow dies on "permission
	// denied while trying to connect to the Docker daemon socket".
	//
	// `docker ps` RATHER THAN `docker info`, because info answers from the client
	// for some fields and this has to be a request the daemon serves: talking to the
	// socket is the whole content of the check.
	b.WriteString(verifyRunAsRunner + " docker ps -q >/dev/null\n")

	b.WriteString("billet_docker_server=$(docker info -f '{{.ServerVersion}}')\n")
	b.WriteString("billet_docker_driver=$(docker info -f '{{.Driver}}')\n")
	b.WriteString("billet_docker_root=$(realpath -m \"$(docker info -f '{{.DockerRootDir}}')\")\n")
	b.WriteString("billet_cache_root=$(realpath -m /var/lib/docker)\n")
	b.WriteString("case \"$billet_docker_root\" in\n")
	b.WriteString("  \"$billet_cache_root\"|\"$billet_cache_root\"/*) ;;\n")
	b.WriteString("  *) echo \"docker data root $billet_docker_root resolves outside " +
		"$billet_cache_root, so the cache would publish without the images\" >&2; " +
		"exit 1 ;;\n")
	b.WriteString("esac\n")
	b.WriteString("test \"$billet_docker_driver\" = overlay2\n")

	// BOTH HALVES, because they answer different questions: the file is what the
	// snapshot preserved and therefore what the AMI carries, and `docker info` is
	// that file having taken effect on a daemon that read it at start.
	b.WriteString("jq -e '.features[\"containerd-snapshotter\"] == false and " +
		".[\"storage-driver\"] == \"overlay2\"' /etc/docker/daemon.json >/dev/null\n")
}

// writeVerifyEntryPoint asserts what AMIContract 3 is about: the entry point every
// job runs is exactly entryPointScript, which starts the runner through
// billet-exec-env. That the helper works is proved by each billet_as_runner call,
// which brings its own launch; that the installed file launches correctly is a
// fact about the file, and a text search for the launch line passes a file whose
// privilege drop or environment stream is damaged around it.
//
// AND THE HELPER, for the same reason: each billet_as_runner call proves it
// launches a command, not that it keeps every value out of an argument list.
//
// BY DIGEST, because the verification script is user data with a budget and the
// two files would take half of it. A failed read stops the script under `set -e`:
// the assignment takes the substitution's status.
func writeVerifyEntryPoint(b *strings.Builder, step func(string)) {
	step("entrypoint")

	for _, f := range []struct{ path, body string }{
		{entryPointPath, entryPointScript()},
		{execEnvPath, guestassets.ExecEnvScript},
	} {
		sum := sha256.Sum256([]byte(f.body))
		b.WriteString("test -x " + f.path + "\n")
		b.WriteString("billet_sum=$(sha256sum <" + f.path + ")\n")
		b.WriteString("case \"$billet_sum\" in\n")
		b.WriteString("  '" + hex.EncodeToString(sum[:]) + "  -') ;;\n")
		b.WriteString("  *) echo \"" + f.path + " is not the file this billet installs\" >&2; " +
			"exit 1 ;;\n")
		b.WriteString("esac\n")
	}
}

// guestCacheFiles are the files of the guest half of every cache, in the order the
// verifier digests them.
func guestCacheFiles() ([]struct{ path, body string }, error) {
	library, err := guestCachesLibrary()
	if err != nil {
		return nil, err
	}

	return []struct{ path, body string }{
		{guestCachesPath, library},
		{"/usr/local/bin/billet-actions-proxy", guestassets.ActionsProxyScript},
		{"/usr/local/bin/billet-dns-upstreams", guestassets.DNSUpstreamsScript},
		// The host's copy under bash, the one a job container mounts under sh (#746).
		{"/usr/local/bin/docker", guestassets.DockerHostShimScript},
		{"/opt/billet/bin/docker", guestassets.DockerShimScript},
		{"/usr/local/lib/billet/container-hook/index.js", guestassets.ContainerHookScript},
	}, nil
}

// writeVerifyGuestCaches asserts what AMIContract 5 is about: the image carries the
// guest half of every cache, byte for byte, and what it runs runs.
//
// ONE DIGEST OVER ALL OF THEM, because the verification script is user data with a
// budget, and a failure this far into a verification is a rebuild whichever file it
// was. `cat` of a missing file changes the digest as surely as a changed one.
func writeVerifyGuestCaches(b *strings.Builder, step func(string)) {
	step("guest caches")

	files, err := guestCacheFiles()
	if err != nil {
		b.WriteString("echo 'this billet cannot say what its guest caches are' >&2; exit 1\n")

		return
	}

	digest := sha256.New()
	paths := make([]string, 0, len(files))
	for _, f := range files {
		digest.Write([]byte(f.body))
		paths = append(paths, "\"$billet_root"+f.path+"\"")
	}
	b.WriteString("billet_sum=$(cat " + strings.Join(paths, " ") + " | sha256sum)\n")
	b.WriteString("case \"$billet_sum\" in\n")
	b.WriteString("  '" + hex.EncodeToString(digest.Sum(nil)) + "  -') ;;\n")
	b.WriteString("  *) echo 'the guest caches are not the files this billet installs' >&2; exit 1 ;;\n")
	b.WriteString("esac\n")

	// WHAT THEY RUN, the way a job's step runs it: an image whose helper cannot start
	// has a Go cache that fails every build.
	b.WriteString("test -x \"$billet_root/usr/sbin/dnsmasq\"\n")
	b.WriteString("test -s \"$billet_root/usr/local/lib/billet/container-hook/upstream.js\"\n")
	b.WriteString("test -x \"$billet_root/opt/billet/bin/bazel-credential-helper\"\n")
	b.WriteString(verifyRunAsRunner + " \"$billet_root" + guestBilletPath + "\" version >/dev/null\n")
}

// writeVerifyToolchains runs each of arch's toolchains the way a job's step
// does: as the runner, under `env -i`, finding it on the image's own PATH.
//
// GITHUB'S PESTER SUITE, RUN DURING THE BUILD, IS THE PARITY GATE (ADR-014). This
// is the other half, which no build-time test can be: the toolchains on a machine
// booted from the produced image, reached through the entry point's privilege
// drop and environment rather than root's.
//
// `sh -c`, BECAUSE THE PREFIX ENDS IN env, WHICH CAN ONLY EXEC A FILE: the command
// word is resolved by a shell inside the runner's environment, which is the lookup
// a workflow's `run:` makes.
func writeVerifyToolchains(b *strings.Builder, step func(string), arch string) {
	for _, tc := range toolchainsFor(arch) {
		step("toolchain " + tc.name)

		b.WriteString(verifyRunAsRunner + " sh -c '" + tc.name + " " + tc.args +
			"' >/dev/null 2>&1 || { echo '" + tc.name + " does not run as the runner' >&2; exit 1; }\n")
	}
}

// writeVerifyComponents reports the components the build recorded and proves each
// one is there for the runner: its executables run-ready, its directories readable,
// through the job's own path, and its variables in the job's environment.
//
// THE RECORD MUST EXIST, EMPTY OR NOT. An image with no record is one no contract-4
// build finished, and "none" and "unknown" are different answers.
func writeVerifyComponents(b *strings.Builder, step func(string)) {
	step("components")

	b.WriteString("test -r " + componentsFile + "\n")

	// ONE LINE OF A LIST OR NOTHING REACHES THE REPORT: the record is the image's
	// text, and a second line of it would be a report line of its own choosing. A
	// newline is outside the list's characters, so the one check refuses both.
	b.WriteString("billet_record=$(cat " + componentsFile + ")\n")
	b.WriteString("case \"$billet_record\" in *[!A-Za-z0-9:.,+~_-]*) " +
		"echo 'the components record is not a list of name:version' >&2; exit 1 ;; esac\n")
	b.WriteString("billet_components=$billet_record\n")

	// TWO QUESTIONS OF THE JOB'S ENVIRONMENT, asked of the runner, so the answer is
	// the value a job receives rather than a line of the file, which a later line or
	// a last line without its newline would make a different thing: whether NAME is
	// VALUE, and whether it is one directory directly under PREFIX, compared as
	// text, that is not a link and whose source.properties (every NDK package has
	// one) the runner can read, which a directory closed to it is not. Functions, because the script has a size to keep.
	// billet_root is empty here and lets a test point the paths at a fixture.
	b.WriteString("billet_root=''\n")
	b.WriteString("billet_says() { [ \"$(" + verifyRunAsRunner + " printenv \"$1\")\" = \"$2\" ]; }\n")
	b.WriteString("billet_sets() { billet_v=$(" + verifyRunAsRunner + " printenv \"$1\") || return 1; " +
		"case \"$billet_v\" in \"$2\".|\"$2\"..|\"$2\"*/*) false ;; \"$2\"?*) " + verifyRunAsRunner +
		" test ! -L \"$billet_root$billet_v\" && " + verifyRunAsRunner +
		" test -r \"$billet_root$billet_v/source.properties\" ;; *) false ;; esac; }\n")

	// A PATH, AS THE RUNNER, under billet_root: an executable that runs (an
	// executable that does not is still executable, so each says its version) and a
	// directory it can read (one it cannot is still a directory). Functions, for the
	// script's size, and so a test points every path at its fixture through
	// billet_root alone, whoever asks.
	b.WriteString("billet_x() { " + verifyRunAsRunner + " test -x \"$billet_root$1\" && " +
		verifyRunAsRunner + " \"$billet_root$1\" --version >/dev/null 2>&1; }\n")
	b.WriteString("billet_d() { " + verifyRunAsRunner + " test -d \"$billet_root$1\" && " +
		verifyRunAsRunner + " test -r \"$billet_root$1\"; }\n")

	// SPLIT BY THE SHELL ITSELF: a command splitting it could fail with nothing
	// printed, and `for` would then check no component and fail nothing. The list's
	// characters hold no glob, and IFS is the shell's own again inside the loop.
	b.WriteString("billet_ifs=$IFS\n")
	b.WriteString("IFS=,\n")
	b.WriteString("for billet_c in $billet_components; do\n")
	b.WriteString("  IFS=$billet_ifs\n")
	b.WriteString("  case \"${billet_c%%:*}\" in\n")

	names := make([]string, 0, len(componentPaths))
	for name := range componentPaths {
		names = append(names, name)
	}

	slices.Sort(names)

	for _, name := range names {
		var checks []string

		for _, entry := range componentPaths[name] {
			kind, path, _ := strings.Cut(entry, " ")

			switch {
			case kind == "d":
				checks = append(checks, "billet_d "+path)
			// sdkmanager IS THE EXCEPTION, a script whose --version needs the
			// network and a JDK it finds on its own.
			case strings.HasSuffix(path, "/sdkmanager"):
				checks = append(checks, verifyRunAsRunner+" test -x \"$billet_root\""+path)
			default:
				checks = append(checks, "billet_x "+path)
			}
		}

		if run, ok := componentRuns[name]; ok {
			checks = append(checks, verifyRunAsRunner+" sh -c '"+run+"' sh \"$billet_root\"")
		}

		// AND THE JOB IS TOLD WHERE IT IS, as GitHub's installer tells it: a
		// component a workflow cannot find through its variable is not one it has.
		for _, line := range componentVariables[name] {
			variable, value, _ := strings.Cut(line, "=")
			checks = append(checks, "billet_says "+variable+" "+value)
		}

		for _, line := range componentVariablePrefixes[name] {
			variable, prefix, _ := strings.Cut(line, "=")
			checks = append(checks, "billet_sets "+variable+" "+prefix)
		}

		b.WriteString("    " + name + ") " + strings.Join(checks, " && ") + " ;;\n")
	}

	b.WriteString("    *) false ;;\n")
	b.WriteString("  esac || { echo \"the image records $billet_c and does not carry it for the runner\" >&2; exit 1; }\n")
	b.WriteString("done\n")
	b.WriteString("IFS=$billet_ifs\n")

	// AND WHAT IT DOES NOT RECORD, IT DOES NOT CARRY. A base image may hold a
	// component nobody accepted, and the record would then be a claim the image
	// does not meet. Looked for as root, under billet_root.

	// grep's status is three-valued, and a file it could not read names nothing
	// only by accident, so the file is proved readable and a status 2 is present.
	b.WriteString("test -r \"$billet_root\"" + imageEnvFile + " || " +
		"{ echo 'the job environment cannot be read' >&2; exit 1; }\n")
	b.WriteString("billet_names() { grep -q \"^$1=\" \"$billet_root\"" + imageEnvFile + "; [ $? -ne 1 ]; }\n")
	b.WriteString("billet_has() { [ -e \"$billet_root$1\" ] || [ -L \"$billet_root$1\" ]; }\n")

	for _, name := range names {
		var present []string

		for _, entry := range componentPaths[name] {
			_, path, _ := strings.Cut(entry, " ")
			present = append(present, "billet_has "+path)
		}

		// AND THE JOB'S ENVIRONMENT NAMES NONE OF ITS VARIABLES, as the build's own
		// absence check asked: a variable pointing at nothing is what a job reads.
		for _, variable := range componentVariableNames(name) {
			present = append(present, "billet_names "+variable)
		}

		b.WriteString("case \",$billet_components,\" in *\"," + name + ":\"*) ;; *) if " +
			strings.Join(present, " || ") + "; then echo \"the image carries " + name +
			", which it does not record\" >&2; exit 1; fi ;; esac\n")
	}
}

// writeVerifyToolcacheInventory records what the image holds, per tool.
//
// FOR THE OPERATOR TO READ, NOT FOR THE VERDICT. GitHub's own tests decided, during
// the build, whether each declared line resolves and runs; this lists the entries so
// a report says "node 22.23.2 24.20.0" rather than only "ok", which is the
// difference between a check and something worth looking at.
func writeVerifyToolcacheInventory(b *strings.Builder, tools []toolReport) {
	for _, t := range tools {
		b.WriteString("billet_" + t.key + "=$(ls " + toolcacheDir + "/" + t.dir +
			" 2>/dev/null | tr '\\n' ' ')\n")
	}
}

// writeVerifyReport emits the function that announces the answer, over and over,
// and then ends the machine.
//
// TO /dev/console EXPLICITLY. cloud-init's own output goes to its log and to
// whatever systemd does with the unit's stdout, neither of which is reliably the
// serial device EC2 captures. Writing to the console is the one path that is
// about the thing being read.
//
// AND IT RUNS UNDER `set +e`, because it is the EXIT trap: the ordinary way to
// arrive here is an assertion that failed, and a report that aborts halfway
// through collecting facts reports nothing at all.
//
// EVERY FIELD IS ${x:-}, because the trap can fire before the variable that would
// have held it was ever assigned — which is precisely the case worth reporting.
func writeVerifyReport(b *strings.Builder, schema reportSchema, nonce string, tools []toolReport) {
	b.WriteString("billet_report() {\n")
	b.WriteString("  set +e\n")
	b.WriteString("  echo '" + reportBegin + " " + nonce + "'\n")

	schema.keys[reportVerdictKey] = struct{}{}
	b.WriteString("  echo \"" + reportVerdictKey + "=$billet_verdict\"\n")

	schema.keys[reportStepKey] = struct{}{}
	b.WriteString("  echo \"" + reportStepKey + "=$" + verifyStepVar + "\"\n")

	for _, field := range []string{
		"root_total_kib", "root_used_kib", "root_free_kib",
		"docker_server", "docker_driver", "docker_root",
		"toolcache_kib", "runner", buildComponentsKey,
	} {
		schema.keys[field] = struct{}{}
		b.WriteString("  echo \"" + field + "=${billet_" + field + ":-}\"\n")
	}

	for _, t := range tools {
		schema.keys[t.key] = struct{}{}
		b.WriteString("  echo \"" + t.key + "=${billet_" + t.key + ":-}\"\n")
	}

	b.WriteString("  echo '" + reportEnd + " " + nonce + "'\n")
	b.WriteString("}\n")

	b.WriteString("billet_dwell() {\n")
	b.WriteString("  set +e\n")
	b.WriteString("  billet_round=0\n")
	b.WriteString("  while [ $billet_round -lt " + strconv.Itoa(verifyDwellRounds) + " ]; do\n")
	// STDOUT AS WELL AS THE CONSOLE, because a machine whose /dev/console cannot be
	// written to would otherwise report nothing at all and look like an image that
	// never booted.
	b.WriteString("    billet_report > /dev/console 2>&1 || billet_report\n")
	b.WriteString("    billet_round=$((billet_round+1))\n")
	b.WriteString("    sleep " + strconv.Itoa(verifyDwellSeconds) + "\n")
	b.WriteString("  done\n")
	b.WriteString("  poweroff\n")
	b.WriteString("}\n")
}
