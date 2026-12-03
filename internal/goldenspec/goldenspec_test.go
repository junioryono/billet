package goldenspec

import (
	"bytes"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
)

// theApplication is a declaration as the first application writes one: two compose files and
// an env file, warm services judged three ways, checkout services including one-shots, a
// warm-up, a start, the build's egress and a default network.
const theApplication = `version: 1
compose:
  files: [docker-compose.yml, docker-compose.dev-db.yml]
  project: app
  profiles: [dev]
  env_file: .env.workspace
build:
  warm_up: [bin/golden-warm-up, --seed]
  timeout: 30m
  egress: [registry.npmjs.org, proxy.golang.org]
start:
  argv: [bin/stack, up]
  timeout: 15m
services:
  postgres: {class: warm, health: compose}
  valkey: {class: warm, health: {tcp: 6379}, keep_process: true}
  aws: {class: warm, health: {http: "http://127.0.0.1:4566/_localstack/health"}}
  migrate: {class: checkout, health: {exited: 0}}
  api: {class: checkout, health: {http: "http://localhost:3000/healthz"}}
  worker: {class: checkout, health: none}
network:
  egress: [registry.npmjs.org]
  preview_ports: [3000, 3001, 3002]
`

// A DECLARATION AS AN APPLICATION WRITES ONE READS AS IT WAS WRITTEN, every value carried.
func TestADeclarationReadsAsWritten(t *testing.T) {
	t.Parallel()

	s, err := Parse([]byte(theApplication))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}

	switch {
	case !slices.Equal(s.Compose.Files, []string{"docker-compose.yml", "docker-compose.dev-db.yml"}),
		s.Compose.Project != "app", s.Compose.EnvFile != ".env.workspace", !slices.Equal(s.Compose.Profiles, []string{"dev"}):
		t.Errorf("compose reads %+v", s.Compose)
	case !slices.Equal(s.Build.WarmUp, []string{"bin/golden-warm-up", "--seed"}), s.Build.Timeout != 30*time.Minute,
		!slices.Equal(s.Build.Egress, []string{"registry.npmjs.org", "proxy.golang.org"}):
		t.Errorf("build reads %+v", s.Build)
	case !slices.Equal(s.Start.Argv, []string{"bin/stack", "up"}), s.Start.Timeout != 15*time.Minute:
		t.Errorf("start reads %+v", s.Start)
	case s.Network == nil || !slices.Equal(s.Network.PreviewPorts, []uint16{3000, 3001, 3002}),
		!slices.Equal(s.Network.Egress, []string{"registry.npmjs.org"}):
		t.Errorf("network reads %+v", s.Network)
	}

	if !s.Services["valkey"].KeepProcess || s.Services["postgres"].KeepProcess {
		t.Errorf("keep_process reads valkey %t, postgres %t", s.Services["valkey"].KeepProcess,
			s.Services["postgres"].KeepProcess)
	}

	if got := s.WarmServices(); !slices.Equal(got, []string{"aws", "postgres", "valkey"}) {
		t.Errorf("warm services %v", got)
	}

	if got := s.CheckoutServices(); !slices.Equal(got, []string{"api", "migrate", "worker"}) {
		t.Errorf("checkout services %v", got)
	}

	for name, want := range map[string]Health{
		"postgres": {Kind: HealthCompose},
		"valkey":   {Kind: HealthTCP, Port: 6379},
		"aws":      {Kind: HealthHTTP, URL: "http://127.0.0.1:4566/_localstack/health"},
		"migrate":  {Kind: HealthExited},
		"api":      {Kind: HealthHTTP, URL: "http://localhost:3000/healthz"},
		"worker":   {Kind: HealthNone},
	} {
		if got := s.Services[name].Health; got != want {
			t.Errorf("%s's health reads %+v, want %+v", name, got, want)
		}
	}
}

// A FILE WRITTEN WITH CRLF, AND A URL WITH AN ESCAPE IN EITHER CASE, PARSE.
func TestADeclarationWrittenOnWindowsParses(t *testing.T) {
	t.Parallel()

	raw := strings.ReplaceAll(strings.Replace(theApplication, `/_localstack/health"`, `/a%2Fb%2fc"`, 1), "\n", "\r\n")

	s, err := Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}

	if got := s.Services["aws"].Health.URL; got != "http://127.0.0.1:4566/a%2Fb%2fc" {
		t.Errorf("the URL reads %q", got)
	}
}

// A COMMAND MAY HOLD A TAB AND A LINE FEED, which a shell's script carries.
func TestACommandMayHoldATabAndALineFeed(t *testing.T) {
	t.Parallel()

	raw := strings.Replace(theApplication, "warm_up: [bin/golden-warm-up, --seed]",
		`warm_up: [sh, -c, "set -e\n\tmake seed\n"]`, 1)

	s, err := Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}

	if got := s.Build.WarmUp[2]; got != "set -e\n\tmake seed\n" {
		t.Errorf("the script reads %q", got)
	}
}

// WHAT IS NOT WRITTEN TAKES ITS DEFAULT: the bounds' defaults, and no network.
func TestWhatIsNotWrittenTakesItsDefault(t *testing.T) {
	t.Parallel()

	s, err := Parse([]byte("version: 1\ncompose: {files: [compose.yaml], project: p}\n" +
		"services:\n  db: {class: warm, health: compose}\n"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}

	if s.Build.Timeout != DefaultBuildTimeout || s.Start.Timeout != DefaultStartTimeout || s.Network != nil ||
		len(s.Build.WarmUp) != 0 || len(s.Start.Argv) != 0 {
		t.Errorf("defaults read %+v", s)
	}
}

// EVERY RULE REFUSES, naming what it refused, and a refusal is ErrRefused.
func TestEveryRuleRefuses(t *testing.T) {
	t.Parallel()

	with := func(old, repl string) string {
		if !strings.Contains(theApplication, old) {
			t.Fatalf("the declaration holds no %q", old)
		}

		return strings.Replace(theApplication, old, repl, 1)
	}

	for name, tc := range map[string]struct{ raw, want string }{
		"another version":                     {with("version: 1", "version: 2"), "version is 2"},
		"a key the format lacks":              {theApplication + "extra: 1\n", "extra"},
		"two documents":                       {theApplication + "---\nversion: 1\n", "more than one document"},
		"no compose file":                     {with("files: [docker-compose.yml, docker-compose.dev-db.yml]", "files: []"), "names no compose file"},
		"an absolute compose file":            {with("files: [docker-compose.yml,", "files: [/etc/compose.yml,"), "not a path inside the repository"},
		"a compose file that climbs":          {with("files: [docker-compose.yml,", "files: [../compose.yml,"), "not a clean path"},
		"a project name":                      {with("project: app", "project: App!"), "not a compose project name"},
		"an env file that climbs":             {with("env_file: .env.workspace", "env_file: a/../../b"), "compose.env_file"},
		"a build timeout too long":            {with("timeout: 30m", "timeout: 2h"), "build.timeout is 2h0m0s"},
		"a build timeout too short":           {with("timeout: 30m", "timeout: 10s"), "build.timeout is 10s"},
		"a timeout that is none":              {with("timeout: 30m", "timeout: soon"), "not a duration"},
		"a start timeout too long":            {with("timeout: 15m", "timeout: 31m"), "start.timeout is 31m0s"},
		"a warm-up naming nothing":            {with("warm_up: [bin/golden-warm-up, --seed]", `warm_up: [" "]`), "names no program"},
		"build egress unreadable":             {with("egress: [registry.npmjs.org, proxy.golang.org]", `egress: ["not a name!"]`), "build.egress"},
		"a network port twice":                {with("preview_ports: [3000, 3001, 3002]", "preview_ports: [3000, 3000]"), "twice"},
		"no service":                          {strings.Split(theApplication, "services:")[0] + "services: {}\n", "classes no service"},
		"a class neither":                     {with("postgres: {class: warm", "postgres: {class: hot"), "warm or checkout"},
		"no health check":                     {with("postgres: {class: warm, health: compose}", "postgres: {class: warm}"), "names no health check"},
		"a warm service judged by nothing":    {with("postgres: {class: warm, health: compose}", "postgres: {class: warm, health: none}"), "a warm service is judged"},
		"a warm one-shot":                     {with("postgres: {class: warm, health: compose}", "postgres: {class: warm, health: {exited: 0}}"), "a warm service is judged"},
		"an http check off loopback":          {with(`http://127.0.0.1:4566`, `http://example.com:4566`), "loopback"},
		"an https check":                      {with(`http://127.0.0.1:4566`, `https://127.0.0.1:4566`), "http:// URL"},
		"a tcp check on port zero":            {with("{tcp: 6379}", "{tcp: 0}"), "names a port"},
		"two kinds in one check":              {with("{tcp: 6379}", "{tcp: 6379, exited: 0}"), "exactly one"},
		"a check word":                        {with("health: compose}", "health: healthy}"), "compose, none"},
		"an exit code past a byte":            {with("{exited: 0}", "{exited: 300}"), "0 to 255"},
		"a service name":                      {with("worker: {class", "-worker: {class"), "not a compose service's name"},
		"a port that is no number":            {with(`http://localhost:3000/healthz`, `http://localhost:1x/`), "port in"},
		"a port past 65535":                   {with(`http://localhost:3000/healthz`, `http://localhost:99999/`), "port in"},
		"a host that is not loopback's":       {with(`http://localhost:3000/healthz`, `http://localhost@example.com/`), "loopback"},
		"a URL holding a space":               {with(`/_localstack/health"`, `/_local stack"`), "a character no URL does"},
		"a URL holding a control":             {with(`/_localstack/health"`, `/\x01"`), "a character no URL does"},
		"a compose file not clean":            {with("files: [docker-compose.yml,", "files: [./compose.yml,"), "not a clean path"},
		"a compose file as an option":         {with("files: [docker-compose.yml,", "files: [-f.yml,"), "not a path inside"},
		"a compose file's alphabet":           {with("files: [docker-compose.yml,", "files: [a$b.yml,"), "holds a character"},
		"a compose file that is the root":     {with("files: [docker-compose.yml,", "files: [.,"), "a path names a file"},
		"too many compose files":              {with("files: [docker-compose.yml, docker-compose.dev-db.yml]", "files: [a, b, c, d, e, f, g, h, i]"), "9 files"},
		"a profile's name":                    {with("profiles: [dev]", "profiles: [-x]"), "not a profile's name"},
		"too many profiles":                   {with("profiles: [dev]", "profiles: ["+strings.Repeat("p,", 16)+"p]"), "17 profiles"},
		"a start naming nothing":              {with("argv: [bin/stack, up]", `argv: [" "]`), "start.argv names no program"},
		"a program padded with space":         {with("warm_up: [bin/golden-warm-up, --seed]", `warm_up: [" bin/x"]`), "padded"},
		"too many arguments":                  {with("warm_up: [bin/golden-warm-up, --seed]", "warm_up: [x"+strings.Repeat(", a", 64)+"]"), "65 arguments"},
		"an argument holding a NUL":           {with("warm_up: [bin/golden-warm-up, --seed]", `warm_up: ["a\0b"]`), "control character"},
		"an argument holding an escape":       {with("warm_up: [bin/golden-warm-up, --seed]", `warm_up: ["a\eb"]`), "control character"},
		"a command too long":                  {with("warm_up: [bin/golden-warm-up, --seed]", "warm_up: [x"+strings.Repeat(", "+strings.Repeat("a", 4096), 5)+"]"), "past 16384"},
		"a start timeout too short":           {with("timeout: 15m", "timeout: 10s"), "start.timeout is 10s"},
		"too many services":                   {strings.Split(theApplication, "services:")[0] + "services:\n" + manyServices(65), "65 services"},
		"a key a health check lacks":          {with("{tcp: 6379}", "{tcp: 6379, foo: 1}"), "foo"},
		"a negative exit code":                {with("{exited: 0}", "{exited: -1}"), "0 to 255"},
		"an anchor":                           {with("postgres: {class: warm, health: compose}", "postgres: &p {class: warm, health: compose}"), "an anchor"},
		"a version as a fraction":             {with("version: 1", "version: 1.0"), "a fraction"},
		"a port as a fraction":                {with("{tcp: 6379}", "{tcp: 6379.9}"), "a fraction"},
		"a preview port as a fraction":        {with("preview_ports: [3000, 3001, 3002]", "preview_ports: [3000.5]"), "a fraction"},
		"a key twice":                         {with("valkey: {class", "postgres: {class"), `the key "postgres" twice`},
		"a null in a command":                 {with("argv: [bin/stack, up]", "argv: [bin/stack, null, up]"), "left empty or null"},
		"a null beside a health check":        {with("{tcp: 6379}", "{tcp: 6379, http: null}"), "left empty or null"},
		"a value left empty":                  {with("env_file: .env.workspace", "env_file:"), "left empty or null"},
		"an escape that is none":              {with(`/_localstack/health"`, `/%zz"`), "an escape that is not one"},
		"an escape cut short":                 {with(`/_localstack/health"`, `/%4"`), "an escape that is not one"},
		"a URL with a query":                  {with(`/_localstack/health"`, `/health?ready=1"`), "a query or a fragment"},
		"a URL with a fragment":               {with(`/_localstack/health"`, `/ready#ignored"`), "a query or a fragment"},
		"keep_process as a word":              {with("keep_process: true", `keep_process: "on"`), "true or false, written so"},
		"keep_process as a list":              {with("keep_process: true", "keep_process: [true]"), "true or false, written so"},
		"a checkout service not kept":         {with("migrate: {class: checkout, health: {exited: 0}}", "migrate: {class: checkout, health: {exited: 0}, keep_process: false}"), "keep_process is a warm service's"},
		"an argument holding a DEL":           {with("warm_up: [bin/golden-warm-up, --seed]", `warm_up: ["a\x7fb"]`), "control character"},
		"an argument holding a C1 control":    {with("warm_up: [bin/golden-warm-up, --seed]", `warm_up: ["a\x85b"]`), "control character"},
		"a checkout service kept":             {with("migrate: {class: checkout, health: {exited: 0}}", "migrate: {class: checkout, health: {exited: 0}, keep_process: true}"), "keep_process is a warm service's"},
		"a URL holding a quote":               {with(`/_localstack/health"`, `/a\"b"`), "a character no URL does"},
		"a URL holding a brace":               {with(`/_localstack/health"`, `/a{b}"`), "a character no URL does"},
		"a URL holding an angle":              {with(`/_localstack/health"`, `/a<b"`), "a character no URL does"},
		"a URL holding a letter past ASCII":   {with(`/_localstack/health"`, `/caf\u00e9"`), "a character no URL does"},
		"a paragraph separator in a command":  {with("warm_up: [bin/golden-warm-up, --seed]", `warm_up: ["a\Pb"]`), "control character"},
		"a TAG directive":                     {"%TAG !x! tag:example.com:\n---\n" + theApplication, "a directive"},
		"a directive after a carriage return": {"#c\r%TAG !x! tag:example.com:\r---\r" + theApplication, "other than with a line feed"},
		"a next-line":                         {"#c\u0085" + theApplication, "other than with a line feed"},
		"a line separator":                    {"#c\u2028" + theApplication, "other than with a line feed"},
		"a paragraph separator":               {"#c\u2029" + theApplication, "other than with a line feed"},
		"a URL naming a user":                 {with(`http://127.0.0.1:4566`, `http://u:secret@127.0.0.1:4566`), "names a user"},
		"a compose file twice":                {with("files: [docker-compose.yml, docker-compose.dev-db.yml]", "files: [docker-compose.yml, docker-compose.yml]"), "twice"},
		"a profile twice":                     {with("profiles: [dev]", "profiles: [dev, dev]"), "twice"},
		"keep_process quoted":                 {with("keep_process: true", `keep_process: "true"`), "true or false, written so"},
		"a YAML directive":                    {"%YAML 1.2\n---\n" + theApplication, "a directive"},
		"UTF-16":                              {"\xff\xfev\x00e\x00r\x00", "not UTF-8"},
		"an empty file":                       {"", "is empty"},
		"a file of comments":                  {"# nothing yet\n", "is empty"},
		"a carriage return in a command":      {with("warm_up: [bin/golden-warm-up, --seed]", `warm_up: ["a\rb"]`), "control character"},
		"a line separator in a command":       {with("warm_up: [bin/golden-warm-up, --seed]", `warm_up: ["a\Lb"]`), "control character"},
		"a binary value":                      {with("warm_up: [bin/golden-warm-up, --seed]", `warm_up: [!!binary "/w=="]`), "tagged !!binary"},
		"a tag of its own":                    {with("project: app", "project: !app app"), "tagged !app"},
		"a key that is a number":              {with("valkey: {class", "7: {class"), "not a plain string"},
		"a list past its bound":               {with("egress: [registry.npmjs.org, proxy.golang.org]", "egress: [a"+strings.Repeat(", a", 256)+"]"), "a list of 257 entries"},
		"a mapping past its bound":            {strings.Split(theApplication, "services:")[0] + "services:\n" + manyServices(129), "a mapping of 129 keys"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := Parse([]byte(tc.raw))
			if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Parse = %v, want ErrRefused naming %q", err, tc.want)
			}
		})
	}
}

// manyServices is n checkout services, each named apart.
func manyServices(n int) string {
	var b strings.Builder

	for i := range n {
		fmt.Fprintf(&b, "  s%d: {class: checkout, health: none}\n", i)
	}

	return b.String()
}

// A DECLARATION CANNOT MAKE ITS REFUSAL LARGER THAN ITSELF: an anchor repeated through aliases
// is refused before anything expands it, and a declaration wrong a thousand ways is refused in
// a few words (measured before: 250 MB of error and 2.8 GB allocated from 64 KiB).
func TestARefusalIsNoLargerThanItsDeclaration(t *testing.T) {
	t.Parallel()

	big := strings.Repeat("x", 30<<10)

	var aliased strings.Builder
	aliased.WriteString(strings.Split(theApplication, "build:")[0] + "build:\n  egress: [&a \"" + big + "\"")

	for range maxTreeEntries - 1 {
		aliased.WriteString(", *a")
	}

	aliased.WriteString("]\n")

	var keys strings.Builder
	keys.WriteString("version: 1\nx: &a \"" + strings.Repeat("y", 20<<10) + "\"\nz:\n")

	for keys.Len() < MaxFile-16 {
		keys.WriteString("  ? *a\n  : 1\n")
	}

	var wrong strings.Builder
	wrong.WriteString(strings.Split(theApplication, "build:")[0] + "build:\n  egress: [")

	for i := range 200 {
		if i > 0 {
			wrong.WriteString(", ")
		}

		fmt.Fprintf(&wrong, "\"%s!\"", strings.Repeat("w", 250))
	}

	wrong.WriteString("]\nservices:\n" + manyServices(1))

	for name, raw := range map[string]string{
		"an anchor aliased":             aliased.String(),
		"a key aliased":                 keys.String(),
		"a list wrong in each item":     wrong.String(),
		"a list of the wrong type":      strings.Replace(theApplication, "preview_ports: [3000, 3001, 3002]", "preview_ports: [a"+strings.Repeat(", a", 249)+"]", 1),
		"a key thirteen thousand times": "version: 1\n" + strings.Repeat("a: 1\n", 13000),
		"an unknown alias, long":        "version: 1\nx: *" + strings.Repeat("n", 60<<10) + "\n",
	} {
		if len(raw) > MaxFile {
			t.Fatalf("%s: the fixture is %d bytes, past the bound it means to stay inside", name, len(raw))
		}

		_, err := Parse([]byte(raw))
		if strings.Contains(name, "aliased") && !strings.Contains(fmt.Sprint(err), "an anchor") {
			t.Errorf("%s: Parse = %v, want it refused for its anchor", name, err)
		}

		if !errors.Is(err, ErrRefused) || len(err.Error()) > 8<<10 {
			t.Errorf("%s: Parse = ErrRefused %t, %d bytes of error, want a refusal of a few KiB at most", name,
				errors.Is(err, ErrRefused), len(fmt.Sprint(err)))
		}
	}
}

// A DIRECTIVE IS REFUSED BEFORE THE PARSER BUILDS ANYTHING OF IT: one %TAG's prefix, copied
// into each node it tags, made 273 MB of 64 KiB.
//
// NOT PARALLEL: the allocation it bounds is the whole process's, so it is read alone.
func TestADirectiveIsRefusedUnread(t *testing.T) {
	var b strings.Builder
	b.WriteString("%TAG !x! tag:" + strings.Repeat("p", 30<<10) + ":\n---\nx: [")

	for b.Len() < MaxFile-16 {
		b.WriteString("!x!a 1, ")
	}

	b.WriteString("1]\n")

	var before, after runtime.MemStats

	runtime.ReadMemStats(&before)
	_, err := Parse([]byte(b.String()))
	runtime.ReadMemStats(&after)

	if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "a directive") {
		t.Errorf("Parse = %v, want the directive refused", err)
	}

	// A FAILURE GUARD, generous: refused unread, it allocates a few times the file.
	if spent := after.TotalAlloc - before.TotalAlloc; spent > 32<<20 {
		t.Errorf("refusing a %d-byte file allocated %d MB", b.Len(), spent>>20)
	}
}

// A FILE PAST ITS BOUND IS REFUSED UNREAD.
func TestAFilePastItsBoundIsRefused(t *testing.T) {
	t.Parallel()

	_, err := Parse([]byte(theApplication + "# " + strings.Repeat("x", MaxFile) + "\n"))
	if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "past") {
		t.Errorf("Parse = %v, want it refused for its size", err)
	}
}

// THE CANONICAL ENCODING IS THE SAME BYTES FOR THE SAME SPEC, and reads back to it; one the
// rules refuse, or one with a key the format lacks, is refused when read back.
func TestTheEncodingIsCanonicalAndCheckedWhenRead(t *testing.T) {
	t.Parallel()

	s, err := Parse([]byte(theApplication))
	if err != nil {
		t.Fatal(err)
	}

	a, err := s.Encode()
	if err != nil {
		t.Fatal(err)
	}

	again, err := Parse([]byte(theApplication))
	if err != nil {
		t.Fatal(err)
	}

	b, err := again.Encode()
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(a, b) {
		t.Fatalf("one spec encoded twice:\n%s\n%s", a, b)
	}

	back, err := Decode(a)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}

	c, err := back.Encode()
	if err != nil || !bytes.Equal(c, a) {
		t.Fatalf("read back and encoded again: %s (%v), want %s", c, err, a)
	}

	long := strings.Replace(string(a), `{"version":1,`, `{"version":1,"`+strings.Repeat("f", 100<<10)+`":1,`, 1)
	if _, err := Decode([]byte(long)); !errors.Is(err, ErrRefused) || len(err.Error()) > 4<<10 {
		t.Errorf("a long unknown field: Decode = %d bytes of error, want a short refusal", len(fmt.Sprint(err)))
	}

	// ONLY THE CANONICAL BYTES: anything a decoder would read the same while it says
	// something else is refused.
	for name, raw := range map[string]string{
		"a refused value":         strings.Replace(string(a), `"project":"app"`, `"project":"App!"`, 1),
		"an unknown key":          strings.Replace(string(a), `{"version":1,`, `{"version":1,"extra":1,`, 1),
		"two values":              string(a) + string(a),
		"nothing":                 "",
		"a key in another case":   strings.Replace(string(a), `{"version":1,`, `{"VERSION":1,`, 1),
		"a key twice":             strings.Replace(string(a), `{"version":1,`, `{"version":1,"version":1,`, 1),
		"a space after it":        string(a) + " ",
		"a field of another kind": strings.Replace(string(a), `"kind":"tcp","port":6379`, `"kind":"tcp","url":"http://example.com/","port":6379`, 1),
		"past its bound":          string(a) + strings.Repeat(" ", 2*MaxFile),
		"a list as null":          strings.Replace(string(a), `"preview_ports":[3000,3001,3002]`, `"preview_ports":null`, 1),
	} {
		if name == "a field of another kind" && !strings.Contains(string(a), `"kind":"tcp","port":6379`) {
			t.Fatalf("the encoding holds no tcp port to add a field beside: %s", a)
		}

		_, err := Decode([]byte(raw))
		if !errors.Is(err, ErrRefused) {
			t.Errorf("%s: Decode = %v, want ErrRefused", name, err)
		}

		if name == "past its bound" && !strings.Contains(err.Error(), "1 to 131072 bytes") {
			t.Errorf("%s: Decode = %v, want its bound named", name, err)
		}
	}
}

// WHAT PARSES READS BACK, at the most JSON spends on it: two commands at their bound, every
// byte of them a quote JSON writes in two, and both egress lists full. Its encoding is past
// the file's own bound, and Decode still reads it.
func TestADeclarationAtItsBoundsReadsBack(t *testing.T) {
	t.Parallel()

	quotes := "'" + strings.Repeat(`"`, 4000) + "'"
	argv := "[x" + strings.Repeat(", "+quotes, 4) + "]"

	list := func(prefix string) string {
		n := config.MaxWorkspaceEgressEntries
		if prefix == "b" {
			// A BUILD IS GIVEN NO CODING AGENT'S HOSTS, so its list takes a node's whole bound.
			n = config.MaxEgressEntries
		}

		names := make([]string, n)
		for i := range names {
			names[i] = fmt.Sprintf("%s%03d-%s.example.com", prefix, i, strings.Repeat("e", 40))
		}

		return "[" + strings.Join(names, ", ") + "]"
	}

	raw := strings.NewReplacer(
		"warm_up: [bin/golden-warm-up, --seed]", "warm_up: "+argv,
		"argv: [bin/stack, up]", "argv: "+argv,
		"egress: [registry.npmjs.org, proxy.golang.org]", "egress: "+list("b"),
		"egress: [registry.npmjs.org]", "egress: "+list("n"),
	).Replace(theApplication)

	if len(raw) > MaxFile {
		t.Fatalf("the declaration is %d bytes, past the file's bound it means to stay inside", len(raw))
	}

	s, err := Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}

	enc, err := s.Encode()
	if err != nil {
		t.Fatal(err)
	}

	if len(enc) <= MaxFile {
		t.Fatalf("the encoding is %d bytes, within the file's bound, so it holds nothing past it", len(enc))
	}

	if _, err := Decode(enc); err != nil {
		t.Errorf("a declaration Parse accepted does not read back (%d bytes encoded): %v", len(enc), err)
	}
}

// THE FILE'S DIGEST IS ITS BYTES', so a file changed by a byte is another file.
func TestTheFilesDigestIsItsBytes(t *testing.T) {
	t.Parallel()

	a := FileDigest([]byte(theApplication))
	if !strings.HasPrefix(a, "sha256:") || len(a) != len("sha256:")+64 {
		t.Fatalf("digest %q is not a sha256", a)
	}

	if FileDigest([]byte(theApplication+" ")) == a {
		t.Error("two files' bytes share a digest")
	}

	// THE DIGEST IS A CONTRACT BETWEEN VERSIONS: what the plane records, the guest compares.
	const want = "sha256:09bfcc6a14b83e2192b8673677725c84883ee9cd0c70e45c9ec09daa8f2b2847"
	if got := FileDigest([]byte("version: 1\n")); got != want {
		t.Errorf("FileDigest(%q) = %s, want %s", "version: 1\n", got, want)
	}
}

func FuzzParse(f *testing.F) {
	f.Add([]byte(theApplication))
	f.Add([]byte("version: 1\n"))
	f.Add([]byte("services:\n  a: {class: warm, health: {http: \"http://127.0.0.1/\"}}\n"))
	// A WARM-UP WHOSE EVERY BYTE JSON MIGHT ESCAPE, and one of escapes JSON writes in six bytes:
	// what parses must still read back.
	f.Add([]byte(strings.Replace(theApplication, "warm_up: [bin/golden-warm-up, --seed]",
		"warm_up: [x"+strings.Repeat(`, "`+strings.Repeat(`\e`, 2000)+`"`, 4)+"]", 1)))
	f.Add([]byte(strings.Replace(theApplication, "warm_up: [bin/golden-warm-up, --seed]",
		"warm_up: [x"+strings.Repeat(", "+strings.Repeat("<", 4000), 3)+"]", 1)))

	f.Fuzz(func(t *testing.T, raw []byte) {
		s, err := Parse(raw)
		if err != nil {
			if !errors.Is(err, ErrRefused) {
				t.Fatalf("a refusal that is not ErrRefused: %v", err)
			}

			return
		}

		// WHATEVER PARSES ENCODES AND READS BACK TO THE SAME BYTES, and passes the rules again.
		enc, err := s.Encode()
		if err != nil {
			t.Fatalf("Encode: %v", err)
		}

		back, err := Decode(enc)
		if err != nil {
			t.Fatalf("a parsed spec does not read back: %v\n%s", err, enc)
		}

		again, err := back.Encode()
		if err != nil || !bytes.Equal(again, enc) {
			t.Fatalf("read back, it encodes as %s, want %s", again, enc)
		}
	})
}

// A DECLARED DEFAULT NETWORK KEEPS ROOM FOR ITS WORKSPACES' CODING AGENTS' HOSTS (#1230): Parse
// refuses one past a workspace's own bound, which a build's list, given none of them, is not
// held to; and an encoding an earlier billet wrote with one at a node's bound still decodes.
func TestADeclaredNetworkKeepsRoomForItsAgentsHosts(t *testing.T) {
	t.Parallel()

	names := make([]string, config.MaxWorkspaceEgressEntries+1)
	for i := range names {
		names[i] = fmt.Sprintf("n%03d.example.com", i)
	}

	raw := strings.Replace(theApplication, "egress: [registry.npmjs.org]\n",
		"egress: ["+strings.Join(names, ", ")+"]\n", 1)
	if raw == theApplication {
		t.Fatal("the declaration has changed, so this edit tests nothing")
	}

	if _, err := Parse([]byte(raw)); !errors.Is(err, ErrRefused) ||
		!strings.Contains(err.Error(), fmt.Sprintf("over the %d a workspace may have", config.MaxWorkspaceEgressEntries)) {
		t.Fatalf("a declared network of %d entries answered %v, want refused", len(names), err)
	}

	s, err := Parse([]byte(theApplication))
	if err != nil {
		t.Fatal(err)
	}

	s.Network.Egress = names

	enc, err := s.Encode()
	if err != nil {
		t.Fatal(err)
	}

	if _, err := Decode(enc); err != nil {
		t.Errorf("an encoding with a declared network of %d entries no longer decodes: %v", len(names), err)
	}
}

// A DECLARED DEFAULT NETWORK NAMES ITS LEVEL (#1320): read as written, a level of limited alone
// adding the package managers' hosts, encoded only where it is named and read back as itself;
// and a level a workspace's egress cannot mean is refused.
func TestADeclaredNetworkNamesItsLevel(t *testing.T) {
	t.Parallel()

	with := func(network string) string {
		raw := strings.Replace(theApplication, "  egress: [registry.npmjs.org]\n", network, 1)
		if raw == theApplication {
			t.Fatal("the declaration has changed, so this edit tests nothing")
		}

		return raw
	}

	for name, c := range map[string]struct {
		network  string
		level    config.EgressLevel
		packages bool
		encoded  string
	}{
		"full":            {"  level: full\n", config.EgressFull, false, `"level":"full"`},
		"limited, a list": {"  level: limited\n  egress: [a.example.com]\n", config.EgressLimited, true, `"level":"limited","package_managers":true`},
		"no level":        {"  egress: [a.example.com]\n", "", false, `"egress":["a.example.com"],"preview_ports":[3000,3001,3002]}`},
	} {
		s, err := Parse([]byte(with(c.network)))
		if err != nil {
			t.Errorf("%s: refused: %v", name, err)

			continue
		}

		if s.Network.Level != c.level || s.Network.PackageManagers != c.packages {
			t.Errorf("%s: read as level %q, packages %v", name, s.Network.Level, s.Network.PackageManagers)
		}

		enc, err := s.Encode()
		if err != nil || !strings.Contains(string(enc), c.encoded) {
			t.Errorf("%s: encoded as %s (%v), want it to hold %s", name, enc, err, c.encoded)
		}

		if back, err := Decode(enc); err != nil || back.Network.Level != c.level ||
			back.Network.PackageManagers != c.packages {
			t.Errorf("%s: read back as %+v (%v)", name, back.Network, err)
		}
	}

	for name, c := range map[string]struct{ network, want string }{
		"full with a list":   {"  level: full\n  egress: [a.example.com]\n", "level full takes no list"},
		"none with packages": {"  level: none\n  package_managers: true\n", "package_managers is level limited's"},
		"no such level":      {"  level: open\n", `level is "open"`},
	} {
		if _, err := Parse([]byte(with(c.network))); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: answered %v, want refused saying %q", name, err, c.want)
		}
	}

	// A LIMITED LIST WITH THE PACKAGE MANAGERS' HOSTS KEEPS ROOM FOR THEM: admitted to its bound,
	// and refused one past it.
	room := config.MaxWorkspaceEgressEntries - config.PackageHostsReserve
	hosts := func(n int) string {
		names := make([]string, n)
		for i := range names {
			names[i] = fmt.Sprintf("h%d.example.com", i)
		}

		return "  level: limited\n  egress: [" + strings.Join(names, ", ") + "]\n"
	}

	if _, err := Parse([]byte(with(hosts(room)))); err != nil {
		t.Errorf("a limited list of %d with the package managers' hosts was refused: %v", room, err)
	}

	if _, err := Parse([]byte(with(hosts(room + 1)))); !errors.Is(err, ErrRefused) ||
		!strings.Contains(err.Error(), fmt.Sprintf("over the %d a workspace may have with package_managers", room)) {
		t.Errorf("a limited list of %d with the package managers' hosts answered %v, want refused", room+1, err)
	}

	// AN ENCODING READ BACK IS HELD TO THE SAME LEVELS.
	full, err := Parse([]byte(with("  level: full\n")))
	if err != nil {
		t.Fatal(err)
	}

	enc, err := full.Encode()
	if err != nil {
		t.Fatal(err)
	}

	for name, c := range map[string]struct{ from, to, want string }{
		"no such level":      {`"level":"full"`, `"level":"open"`, `level is "open"`},
		"full with packages": {`"level":"full"`, `"level":"full","package_managers":true`, "package_managers is level limited's"},
	} {
		bad := strings.Replace(string(enc), c.from, c.to, 1)
		if bad == string(enc) {
			t.Fatalf("%s: the encoding has changed, so this edit tests nothing", name)
		}

		if _, err := Decode([]byte(bad)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: Decode answered %v, want refused saying %q", name, err, c.want)
		}
	}
}
