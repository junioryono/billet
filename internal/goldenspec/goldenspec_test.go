package goldenspec

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

// theApplication is a declaration as the first application writes one: two compose files and
// an env file, warm services judged three ways, checkout services including one-shots, a
// warm-up, a start, the build's egress and a default network.
const theApplication = `version: 1
compose:
  files: [docker-compose.yml, docker-compose.dev-db.yml]
  project: app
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
  valkey: {class: warm, health: {tcp: 6379}}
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
		s.Compose.Project != "app", s.Compose.EnvFile != ".env.workspace":
		t.Errorf("compose reads %+v", s.Compose)
	case !slices.Equal(s.Build.WarmUp, []string{"bin/golden-warm-up", "--seed"}), s.Build.Timeout != 30*time.Minute,
		!slices.Equal(s.Build.Egress, []string{"registry.npmjs.org", "proxy.golang.org"}):
		t.Errorf("build reads %+v", s.Build)
	case !slices.Equal(s.Start.Argv, []string{"bin/stack", "up"}), s.Start.Timeout != 15*time.Minute:
		t.Errorf("start reads %+v", s.Start)
	case s.Network == nil || !slices.Equal(s.Network.PreviewPorts, []uint16{3000, 3001, 3002}):
		t.Errorf("network reads %+v", s.Network)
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
		"another version":                  {with("version: 1", "version: 2"), "version is 2"},
		"a key the format lacks":           {theApplication + "extra: 1\n", "extra"},
		"two documents":                    {theApplication + "---\nversion: 1\n", "more than one document"},
		"no compose file":                  {with("files: [docker-compose.yml, docker-compose.dev-db.yml]", "files: []"), "names no compose file"},
		"an absolute compose file":         {with("files: [docker-compose.yml,", "files: [/etc/compose.yml,"), "not a path inside the repository"},
		"a compose file that climbs":       {with("files: [docker-compose.yml,", "files: [../compose.yml,"), "not a clean path"},
		"a project name":                   {with("project: app", "project: App!"), "not a compose project name"},
		"an env file that climbs":          {with("env_file: .env.workspace", "env_file: a/../../b"), "compose.env_file"},
		"a build timeout too long":         {with("timeout: 30m", "timeout: 2h"), "build.timeout is 2h0m0s"},
		"a build timeout too short":        {with("timeout: 30m", "timeout: 10s"), "build.timeout is 10s"},
		"a timeout that is none":           {with("timeout: 30m", "timeout: soon"), "not a duration"},
		"a start timeout too long":         {with("timeout: 15m", "timeout: 31m"), "start.timeout is 31m0s"},
		"a warm-up naming nothing":         {with("warm_up: [bin/golden-warm-up, --seed]", `warm_up: [" "]`), "names no program"},
		"build egress unreadable":          {with("egress: [registry.npmjs.org, proxy.golang.org]", `egress: ["not a name!"]`), "build.egress"},
		"a network port twice":             {with("preview_ports: [3000, 3001, 3002]", "preview_ports: [3000, 3000]"), "twice"},
		"no service":                       {strings.Split(theApplication, "services:")[0] + "services: {}\n", "classes no service"},
		"a class neither":                  {with("postgres: {class: warm", "postgres: {class: hot"), "warm or checkout"},
		"no health check":                  {with("postgres: {class: warm, health: compose}", "postgres: {class: warm}"), "names no health check"},
		"a warm service judged by nothing": {with("postgres: {class: warm, health: compose}", "postgres: {class: warm, health: none}"), "a warm service is judged"},
		"a warm one-shot":                  {with("postgres: {class: warm, health: compose}", "postgres: {class: warm, health: {exited: 0}}"), "a warm service is judged"},
		"an http check off loopback":       {with(`http://127.0.0.1:4566`, `http://example.com:4566`), "loopback"},
		"an https check":                   {with(`http://127.0.0.1:4566`, `https://127.0.0.1:4566`), "http:// URL"},
		"a tcp check on port zero":         {with("{tcp: 6379}", "{tcp: 0}"), "names a port"},
		"two kinds in one check":           {with("{tcp: 6379}", "{tcp: 6379, exited: 0}"), "exactly one"},
		"a check word":                     {with("health: compose}", "health: healthy}"), "compose, none"},
		"an exit code past a byte":         {with("{exited: 0}", "{exited: 300}"), "0 to 255"},
		"a service name":                   {with("worker: {class", "-worker: {class"), "not a compose service's name"},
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

	for name, raw := range map[string]string{
		"a refused value": strings.Replace(string(a), `"project":"app"`, `"project":"App!"`, 1),
		"an unknown key":  strings.Replace(string(a), `{"version":1,`, `{"version":1,"extra":1,`, 1),
		"two values":      string(a) + string(a),
		"nothing":         "",
	} {
		if _, err := Decode([]byte(raw)); !errors.Is(err, ErrRefused) {
			t.Errorf("%s: Decode = %v, want ErrRefused", name, err)
		}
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
}

func FuzzParse(f *testing.F) {
	f.Add([]byte(theApplication))
	f.Add([]byte("version: 1\n"))
	f.Add([]byte("services:\n  a: {class: warm, health: {http: \"http://127.0.0.1/\"}}\n"))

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
