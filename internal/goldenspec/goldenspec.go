// Package goldenspec is an application's golden as its repository declares it (#518):
// `.billet/golden.yaml`, which names the application's own Docker Compose files, classes
// each compose service warm (started in the golden and kept running in every workspace
// forked from it) or checkout (started from each workspace's own checkout after its
// restore), says how each is judged healthy, and how the stack is warmed up, started and
// networked.
//
// THE WORDS AND THE RULES, NOTHING ELSE: the control plane parses the file it read through
// the workspaces App at a pinned commit and records the canonical encoding; the node carries
// that encoding to the build's guest; the guest reads it back and acts on it. Each holds it
// to the same rules here. A leaf: the standard library, the YAML parser config already uses,
// and config for the egress grammar a network is held to.
package goldenspec

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"gopkg.in/yaml.v3"

	"github.com/junioryono/billet/internal/config"
)

// Path is where a repository declares its golden.
const Path = ".billet/golden.yaml"

// MaxFile bounds the file: a declaration, never a payload.
const MaxFile = 64 << 10

// Version is the one version of the format this billet reads.
const Version = 1

// The bounds a declaration is held to.
const (
	maxComposeFiles = 8
	maxProfiles     = 16
	maxServices     = 64
	maxArgs         = 64
	maxArg          = 4096
	maxPath         = 256

	// DefaultBuildTimeout and MaxBuildTimeout bound a golden build's whole run in its
	// guest: the clone, the pulls, the stack's start, the warm-up and the health checks.
	DefaultBuildTimeout = 20 * time.Minute
	MaxBuildTimeout     = 60 * time.Minute
	minTimeout          = time.Minute

	// DefaultStartTimeout and MaxStartTimeout bound a workspace's start of its checkout
	// services after its restore, the health checks included.
	DefaultStartTimeout = 10 * time.Minute
	MaxStartTimeout     = 30 * time.Minute
)

// Class is what becomes of a compose service across a golden's capture.
type Class string

const (
	// ClassWarm is a service started in the golden, healthy before its capture, and kept
	// running in every workspace forked from it: checkout-independent (a database, a
	// cache, a queue), its state on docker's own local volumes, named or anonymous and made
	// with no option, never bind-mounting the checkout or any other path.
	ClassWarm Class = "warm"
	// ClassCheckout is a service started from each workspace's own checkout after its
	// restore. In the golden it is built and may run for the warm-up, and is removed
	// before the capture.
	ClassCheckout Class = "checkout"
)

// HealthKind is how a service is judged healthy.
type HealthKind string

const (
	// HealthCompose is the service's own compose healthcheck reporting healthy.
	HealthCompose HealthKind = "compose"
	// HealthHTTP is an HTTP GET on the guest's loopback answering 2xx or 3xx.
	HealthHTTP HealthKind = "http"
	// HealthTCP is a TCP connection on the guest's loopback accepted.
	HealthTCP HealthKind = "tcp"
	// HealthExited is a one-shot that exited with its code.
	HealthExited HealthKind = "exited"
	// HealthNone judges nothing: allowed only for a checkout service.
	HealthNone HealthKind = "none"
)

// Health is how one service is judged healthy.
type Health struct {
	Kind HealthKind `json:"kind"`
	URL  string     `json:"url,omitempty"`
	Port uint16     `json:"port,omitempty"`
	Code int        `json:"code,omitempty"`
}

// Service is one compose service as the file classes it.
type Service struct {
	Class  Class  `json:"class"`
	Health Health `json:"health"`
	// KeepProcess keeps a warm service's process running across a fork's release, where it
	// is otherwise restarted (ADR-017): every fork then shares what the process held in
	// memory when the golden was captured, its random state and any secret it made among it.
	// Only a warm service may say so, and the golden records that it did.
	KeepProcess bool `json:"keep_process,omitempty"`
}

// Compose names the application's own compose files and project.
type Compose struct {
	Files    []string `json:"files"`
	Project  string   `json:"project"`
	Profiles []string `json:"profiles,omitempty"`
	EnvFile  string   `json:"env_file,omitempty"`
}

// Build is how the golden's build warms the stack.
type Build struct {
	// WarmUp is run in the checkout, as the workspace account, once every warm service is
	// healthy: migrations, seeding, caches. Empty runs nothing.
	WarmUp []string `json:"warm_up,omitempty"`
	// Timeout bounds the whole build in its guest.
	Timeout time.Duration `json:"timeout"`
	// Egress is what the build's guest may reach, in a tier's egress grammar. Its grammar is
	// held here; the control plane holds it to the configured workspaces' ceiling when it
	// admits the build.
	Egress []string `json:"egress,omitempty"`
	// Registries are the container registries the build pulls from (#1513), each reaching
	// its hosts (config.RegistryHosts) beside Egress, as written and each once. Encoded only
	// where named, so a declaration from before them encodes as it did.
	Registries []config.Registry `json:"registries,omitempty"`
}

// Hosts is everything the build's guest may reach by its declaration: Egress, then each
// registry's hosts that no entry before it already reaches, in the order written. What its
// node compiles and its control plane holds to the configured network.
func (b Build) Hosts() []string {
	hosts := slices.Clone(b.Egress)

	var listed []config.EgressEntry

	for _, raw := range b.Egress {
		if e, err := config.ParseEgressEntry(raw); err == nil {
			listed = append(listed, e)
		}
	}

	for _, r := range b.Registries {
		registry, _ := config.RegistryHosts(r)
		for _, h := range registry {
			e, err := config.ParseEgressEntry(h)
			if err != nil || slices.ContainsFunc(listed, func(l config.EgressEntry) bool { return l.Covers(e) }) {
				continue
			}

			hosts = append(hosts, h)
			listed = append(listed, e)
		}
	}

	return hosts
}

// Start is how a workspace starts its checkout services after its restore.
type Start struct {
	// Argv is run in the checkout, as the workspace account, once the checkout, its
	// secrets and its preview URLs are in place; empty starts the checkout services with
	// compose.
	Argv []string `json:"argv,omitempty"`
	// Timeout bounds the start and the health checks after it.
	Timeout time.Duration `json:"timeout"`
}

// Network is the default network of every workspace created from the golden (#1013): what
// its guest may reach and the preview ports it serves. Level and PackageManagers (#1320) are
// encoded only where they are named, so a declaration from before them encodes as it did.
type Network struct {
	Egress          []string           `json:"egress"`
	PreviewPorts    []uint16           `json:"preview_ports"`
	Level           config.EgressLevel `json:"level,omitempty"`
	PackageManagers bool               `json:"package_managers,omitempty"`
}

// Spec is a repository's golden as declared.
type Spec struct {
	Version  int                `json:"version"`
	Compose  Compose            `json:"compose"`
	Build    Build              `json:"build"`
	Start    Start              `json:"start"`
	Services map[string]Service `json:"services"`
	Network  *Network           `json:"network,omitempty"`
}

// ErrRefused is a declaration the rules refuse; the error it wraps says which rule.
var ErrRefused = errors.New("goldenspec: the golden's declaration is refused")

// The file as written: durations and health checks in their YAML spellings.
type file struct {
	Version  int                    `yaml:"version"`
	Compose  fileCompose            `yaml:"compose"`
	Build    fileBuild              `yaml:"build"`
	Start    fileStart              `yaml:"start"`
	Services map[string]fileService `yaml:"services"`
	Network  *fileNetwork           `yaml:"network"`
}

type fileCompose struct {
	Files    []string `yaml:"files"`
	Project  string   `yaml:"project"`
	Profiles []string `yaml:"profiles"`
	EnvFile  string   `yaml:"env_file"`
}

type fileBuild struct {
	WarmUp     []string `yaml:"warm_up"`
	Timeout    string   `yaml:"timeout"`
	Egress     []string `yaml:"egress"`
	Registries []string `yaml:"registries"`
}

type fileStart struct {
	Argv    []string `yaml:"argv"`
	Timeout string   `yaml:"timeout"`
}

type fileService struct {
	Class  Class      `yaml:"class"`
	Health fileHealth `yaml:"health"`
	// KeepProcess is read as written: the decoder would take the string "on" for true.
	KeepProcess yaml.Node `yaml:"keep_process"`
}

type fileNetwork struct {
	Egress          []string `yaml:"egress"`
	PreviewPorts    []uint16 `yaml:"preview_ports"`
	Level           string   `yaml:"level"`
	PackageManagers *bool    `yaml:"package_managers"`
}

// fileHealth is a health check as written: `compose` or `none`, or one of {http: url},
// {tcp: port} or {exited: code}.
type fileHealth struct {
	Health
	set bool
}

func (h *fileHealth) UnmarshalYAML(node *yaml.Node) error {
	h.set = true

	switch node.Kind {
	case yaml.ScalarNode:
		switch HealthKind(node.Value) {
		case HealthCompose, HealthNone:
			h.Kind = HealthKind(node.Value)

			return nil
		}

		return fmt.Errorf("line %d: a health check is compose, none, or one of {http: url}, {tcp: port} or "+
			"{exited: code}, not %q", node.Line, bounded(node.Value))
	case yaml.MappingNode:
		var m struct {
			HTTP   *string `yaml:"http"`
			TCP    *uint16 `yaml:"tcp"`
			Exited *int    `yaml:"exited"`
		}

		dec := yaml.Node{Kind: yaml.MappingNode, Content: node.Content, Line: node.Line}
		if err := decodeStrict(&dec, &m); err != nil {
			return fmt.Errorf("line %d: a health check: %w", node.Line, err)
		}

		set := 0

		if m.HTTP != nil {
			h.Kind, h.URL = HealthHTTP, *m.HTTP
			set++
		}

		if m.TCP != nil {
			h.Kind, h.Port = HealthTCP, *m.TCP
			set++
		}

		if m.Exited != nil {
			h.Kind, h.Code = HealthExited, *m.Exited
			set++
		}

		if set != 1 {
			return fmt.Errorf("line %d: a health check names exactly one of http, tcp or exited", node.Line)
		}

		return nil
	}

	return fmt.Errorf("line %d: a health check is a word or a map of one key", node.Line)
}

// decodeStrict decodes a node refusing a key the target does not name.
func decodeStrict(node *yaml.Node, v any) error {
	raw, err := yaml.Marshal(node)
	if err != nil {
		return err
	}

	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)

	return dec.Decode(v)
}

// Parse reads a repository's `.billet/golden.yaml` and holds it to every rule. One document,
// no key the format does not name, at most MaxFile bytes, and nothing written as an anchor,
// an alias or a fraction.
func Parse(raw []byte) (Spec, error) {
	if len(raw) > MaxFile {
		return Spec{}, fmt.Errorf("%w: %s is %d bytes, past %d", ErrRefused, Path, len(raw), MaxFile)
	}

	// UTF-8, AND NO DIRECTIVE, before the parser reads a byte: a %TAG directive's prefix is
	// copied into every node it tags as the tree is built, so 64 KiB of one allocates hundreds
	// of megabytes (measured: 273 MB) before any rule here could refuse it; and the parser
	// would read UTF-16 too, where no byte scan finds a directive. A declaration needs neither.
	if !utf8.Valid(raw) {
		return Spec{}, fmt.Errorf("%w: %s is not UTF-8", ErrRefused, Path)
	}

	// EVERY LINE BREAK THE PARSER KNOWS IS A LINE FEED, so the scan below sees every line it
	// will: a carriage return alone, a next-line, a line or a paragraph separator each break a
	// line for it, and a declaration needs none of them written raw (a quoted escape writes one).
	if bytes.ContainsAny(raw, "\u0085\u2028\u2029") || loneCR(raw) {
		return Spec{}, fmt.Errorf("%w: %s breaks a line other than with a line feed", ErrRefused, Path)
	}

	for line := range bytes.Lines(raw) {
		if bytes.HasPrefix(bytes.TrimPrefix(line, []byte("\ufeff")), []byte("%")) {
			return Spec{}, fmt.Errorf("%w: %s holds a directive (a line beginning %%), which a declaration "+
				"needs none of", ErrRefused, Path)
		}
	}

	// THE FILE AS WRITTEN, before anything is decoded from it: an alias expands what the
	// bound on the file holds to whatever its anchor repeats, so a declaration, which needs
	// neither, carries none; and a number written as a fraction would be truncated into
	// an integer field with a meaning nobody wrote.
	var tree yaml.Node
	if err := yaml.Unmarshal(raw, &tree); err != nil {
		return Spec{}, fmt.Errorf("%w: %s does not read: %w", ErrRefused, Path, boundedErr(err))
	}

	if tree.Kind != yaml.DocumentNode || len(tree.Content) == 0 {
		return Spec{}, fmt.Errorf("%w: %s is empty", ErrRefused, Path)
	}

	if err := plainTree(&tree); err != nil {
		return Spec{}, fmt.Errorf("%w: %s: %w", ErrRefused, Path, err)
	}

	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)

	var f file
	if err := dec.Decode(&f); err != nil {
		return Spec{}, fmt.Errorf("%w: %s does not read: %w", ErrRefused, Path, boundedErr(err))
	}

	var extra yaml.Node
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return Spec{}, fmt.Errorf("%w: %s holds more than one document", ErrRefused, Path)
	}

	s := Spec{
		Version: f.Version,
		Compose: Compose{Files: f.Compose.Files, Project: f.Compose.Project, Profiles: f.Compose.Profiles,
			EnvFile: f.Compose.EnvFile},
		Build:    Build{WarmUp: f.Build.WarmUp, Egress: f.Build.Egress, Registries: registriesOf(f.Build.Registries)},
		Start:    Start{Argv: f.Start.Argv},
		Services: make(map[string]Service, len(f.Services)),
	}

	var err error
	if s.Build.Timeout, err = timeout("build.timeout", f.Build.Timeout, DefaultBuildTimeout); err != nil {
		return Spec{}, err
	}

	if s.Start.Timeout, err = timeout("start.timeout", f.Start.Timeout, DefaultStartTimeout); err != nil {
		return Spec{}, err
	}

	for _, name := range slices.Sorted(maps.Keys(f.Services)) {
		svc := f.Services[name]
		if !svc.Health.set {
			return Spec{}, fmt.Errorf("%w: service %q names no health check (compose, none, or one of "+
				"{http: url}, {tcp: port} or {exited: code})", ErrRefused, bounded(name))
		}

		keep := false

		if k := svc.KeepProcess; k.Kind != 0 {
			switch {
			case k.Kind != yaml.ScalarNode || k.Tag != "!!bool" || (k.Value != "true" && k.Value != "false"):
				return Spec{}, fmt.Errorf("%w: service %q: keep_process is true or false, written so",
					ErrRefused, bounded(name))
			case svc.Class != ClassWarm:
				return Spec{}, fmt.Errorf("%w: service %q: keep_process is a warm service's, and a checkout "+
					"service is started in every workspace", ErrRefused, bounded(name))
			}

			keep = k.Value == "true"
		}

		s.Services[name] = Service{Class: svc.Class, Health: svc.Health.Health, KeepProcess: keep}
	}

	if f.Network != nil {
		// A LEVEL OF LIMITED GIVEN ALONE ADDS THE PACKAGE MANAGERS' HOSTS, as the configuration's
		// does; a list given with no level reads as it always has.
		level := config.EgressLevel(f.Network.Level)

		packages := level == config.EgressLimited
		if f.Network.PackageManagers != nil {
			packages = *f.Network.PackageManagers
		}

		s.Network = &Network{Egress: nonNil(f.Network.Egress), PreviewPorts: nonNilPorts(f.Network.PreviewPorts),
			Level: level, PackageManagers: packages}
	}

	if err := s.Check(); err != nil {
		return Spec{}, err
	}

	// A DECLARED DEFAULT NETWORK IS ADMITTED AS A WORKSPACE'S LIST, room kept in it for its
	// coding agents' hosts (#1230).
	if s.Network != nil {
		if errs := config.CheckWorkspaceEgress("network", s.Network.Level, s.Network.PackageManagers,
			s.Network.Egress, s.Network.PreviewPorts); len(errs) > 0 {
			return Spec{}, fmt.Errorf("%w: %w", ErrRefused, errors.Join(errs...))
		}
	}

	// WHAT PARSES READS BACK, by construction: JSON may spend more on a value than the file
	// did (a quote, a line break), and the encoding is what Decode bounds.
	enc, err := s.Encode()
	if err != nil {
		return Spec{}, err
	}

	if len(enc) > MaxEncoded {
		return Spec{}, fmt.Errorf("%w: %s encodes to %d bytes, past the %d a declaration is carried in", ErrRefused,
			Path, len(enc), MaxEncoded)
	}

	return s, nil
}

// MaxEncoded bounds a declaration's canonical encoding, which Parse holds what it accepts to,
// and to which every reader of a recorded declaration reads.
const MaxEncoded = 2 * MaxFile

// loneCR reports a carriage return not followed by a line feed.
func loneCR(raw []byte) bool {
	for i, c := range raw {
		if c == '\r' && (i+1 == len(raw) || raw[i+1] != '\n') {
			return true
		}
	}

	return false
}

// plainTags are the only tags a declaration's values carry: a string, a whole number, a
// boolean, a mapping and a list. A null is refused by name: in a list the decoder drops it,
// so a command would run with an argument fewer than written. A fraction is refused by name; a binary scalar
// would put bytes no string here holds into one.
var plainTags = map[string]bool{"!!str": true, "!!int": true, "!!bool": true, "!!map": true, "!!seq": true}

// maxTreeEntries bounds every list a declaration holds (the longest is an egress list) and
// maxTreePairs every mapping (the largest is services).
const (
	maxTreeEntries = config.MaxEgressEntries
	maxTreePairs   = 2 * maxServices
)

// plainTree refuses, anywhere in a parsed document: an anchor; a value of any tag but a
// plain one; a list or a mapping past its bound; and a mapping that names a key twice or by
// anything but a plain string.
//
// AN ALIAS NAMES AN ANCHOR met before it, and YAML refuses one that names none, so refusing
// every anchor refuses every alias. AND A KEY TWICE IS REFUSED HERE, before the decode, which
// records one refusal for every pair of equal keys in a mapping: thirteen thousand of one key
// fit in the file's bound, and their pairs would be eighty-four million refusals.
func plainTree(n *yaml.Node) error {
	switch {
	case n.Anchor != "":
		return fmt.Errorf("line %d: an anchor; a declaration names each value where it is used", n.Line)
	case n.Kind == yaml.ScalarNode && n.Tag == "!!null":
		return fmt.Errorf("line %d: a value left empty or null; write it, or leave its key out", n.Line)
	case n.Kind == yaml.ScalarNode && n.Tag == "!!float":
		return fmt.Errorf("line %d: a fraction, where every number here is a whole one", n.Line)
	case n.Kind != yaml.DocumentNode && !plainTags[n.Tag]:
		return fmt.Errorf("line %d: a value tagged %s, where a declaration holds strings, whole numbers, "+
			"booleans, lists and mappings", n.Line, bounded(n.Tag))
	case n.Kind == yaml.SequenceNode && len(n.Content) > maxTreeEntries:
		return fmt.Errorf("line %d: a list of %d entries, past %d", n.Line, len(n.Content), maxTreeEntries)
	case n.Kind == yaml.MappingNode && len(n.Content) > 2*maxTreePairs:
		return fmt.Errorf("line %d: a mapping of %d keys, past %d", n.Line, len(n.Content)/2, maxTreePairs)
	}

	if n.Kind == yaml.MappingNode {
		seen := make(map[string]bool, len(n.Content)/2)

		for i := 0; i < len(n.Content); i += 2 {
			key := n.Content[i]
			if key.Kind != yaml.ScalarNode || key.Tag != "!!str" {
				return fmt.Errorf("line %d: a key that is not a plain string", key.Line)
			}

			if seen[key.Value] {
				return fmt.Errorf("line %d: the key %q twice", key.Line, bounded(key.Value))
			}

			seen[key.Value] = true
		}
	}

	for _, c := range n.Content {
		if err := plainTree(c); err != nil {
			return err
		}
	}

	return nil
}

// boundedErr is err in words no longer than a refusal needs: a decode lists every value of
// the wrong type, one line each, and quotes a name it does not know (an alias's, a field's)
// whole.
func boundedErr(err error) error {
	const limit = 512

	if s := err.Error(); len(s) > limit {
		return errors.New(strings.ToValidUTF8(s[:limit], "") + "...")
	}

	return err
}

// timeout reads a duration as written, raw empty being def.
func timeout(where, raw string, def time.Duration) (time.Duration, error) {
	if raw == "" {
		return def, nil
	}

	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("%w: %s %q is not a duration such as 20m", ErrRefused, where, bounded(raw))
	}

	return d, nil
}

// Rules each value is held to.
var (
	projectRule = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)
	serviceRule = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,62}$`)
	profileRule = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,62}$`)
	pathRule    = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)
	portRule    = regexp.MustCompile(`^[1-9]\d{0,4}$`)
)

// Check holds a spec to every rule: what Parse refuses, and what a canonical encoding read
// back must still pass.
func (s Spec) Check() error {
	var errs []error

	refuse := func(format string, args ...any) {
		errs = append(errs, fmt.Errorf(format, args...))
	}

	if s.Version != Version {
		refuse("version is %d, and this billet reads version %d", s.Version, Version)
	}

	switch n := len(s.Compose.Files); {
	case n == 0:
		refuse("compose.files names no compose file")
	case n > maxComposeFiles:
		refuse("compose.files names %d files, past %d", n, maxComposeFiles)
	}

	for i, f := range s.Compose.Files {
		if err := checkPath(f); err != nil {
			refuse("compose.files: %v", err)
		} else if slices.Contains(s.Compose.Files[:i], f) {
			refuse("compose.files names %q twice", f)
		}
	}

	if !projectRule.MatchString(s.Compose.Project) {
		refuse("compose.project %q is not a compose project name: lower-case letters, digits, '-' and '_', "+
			"beginning with a letter or digit, at most 63", bounded(s.Compose.Project))
	}

	if len(s.Compose.Profiles) > maxProfiles {
		refuse("compose.profiles names %d profiles, past %d", len(s.Compose.Profiles), maxProfiles)
	}

	for i, p := range s.Compose.Profiles {
		if !profileRule.MatchString(p) {
			refuse("compose.profiles: %q is not a profile's name", bounded(p))
		} else if slices.Contains(s.Compose.Profiles[:i], p) {
			refuse("compose.profiles names %q twice", p)
		}
	}

	if s.Compose.EnvFile != "" {
		if err := checkPath(s.Compose.EnvFile); err != nil {
			refuse("compose.env_file: %v", err)
		}
	}

	if err := checkArgv("build.warm_up", s.Build.WarmUp); err != nil {
		errs = append(errs, err)
	}

	if err := checkArgv("start.argv", s.Start.Argv); err != nil {
		errs = append(errs, err)
	}

	if s.Build.Timeout < minTimeout || s.Build.Timeout > MaxBuildTimeout {
		refuse("build.timeout is %s, and is %s to %s", s.Build.Timeout, minTimeout, MaxBuildTimeout)
	}

	if s.Start.Timeout < minTimeout || s.Start.Timeout > MaxStartTimeout {
		refuse("start.timeout is %s, and is %s to %s", s.Start.Timeout, minTimeout, MaxStartTimeout)
	}

	// A BUILD IS GIVEN NO CODING AGENT'S HOSTS, so its list is held to a node's bound; a
	// declared default network is held to it here too, as an encoding read back must still
	// pass, and to a workspace's own bound by Parse, which admits it.
	errs = append(errs, config.CheckWorkspaceNetworkWithin("build", s.Build.Egress, nil, config.MaxEgressEntries)...)
	errs = append(errs, checkRegistries(s.Build)...)

	if s.Network != nil {
		errs = append(errs, config.CheckRecordedWorkspaceEgress("network", s.Network.Level,
			s.Network.PackageManagers, s.Network.Egress, s.Network.PreviewPorts)...)
	}

	switch n := len(s.Services); {
	case n == 0:
		refuse("services classes no service; every service of the compose project is named, warm or checkout")
	case n > maxServices:
		refuse("services names %d services, past %d", n, maxServices)
	}

	for _, name := range s.ServiceNames() {
		if err := checkService(name, s.Services[name]); err != nil {
			errs = append(errs, err)
		}
	}

	// A FEW REFUSALS SAY WHAT IS WRONG; a thousand say nothing more and cost what they
	// quote.
	const maxReported = 8
	if len(errs) > maxReported {
		errs = append(errs[:maxReported:maxReported], fmt.Errorf("and %d more", len(errs)-maxReported))
	}

	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("%w: %w", ErrRefused, err)
	}

	return nil
}

// checkRegistries holds build.registries to registries billet names, each once, and the
// build's whole list, its own entries and its registries' hosts, to a node's bound.
func checkRegistries(b Build) []error {
	var errs []error

	if len(b.Registries) > len(config.Registries()) {
		return []error{fmt.Errorf("build.registries names %d registries, and there are %d", len(b.Registries),
			len(config.Registries()))}
	}

	for i, r := range b.Registries {
		switch {
		case !r.Valid():
			errs = append(errs, fmt.Errorf("build.registries: %q is no registry billet names; it names %s",
				bounded(string(r)), registryNames()))
		case slices.Contains(b.Registries[:i], r):
			errs = append(errs, fmt.Errorf("build.registries names %s twice", r))
		}
	}

	return errs
}

// CheckReach holds a build's whole reach, its own list and its registries' hosts, to a node's
// bound: the control plane's, at its admission and its launch, which send the node that reach.
// No reader holds it, neither Parse, which a build's guest runs too, nor Decode: each holds the
// registries' closed names to their rules, never their hosts to its own billet's list of them,
// which another billet may lengthen.
func (b Build) CheckReach() error {
	if n := len(b.Hosts()); n > config.MaxEgressEntries {
		return fmt.Errorf("%w: build.egress and the hosts of build.registries come to %d entries, past the %d a "+
			"build may have", ErrRefused, n, config.MaxEgressEntries)
	}

	return nil
}

// registryNames is every registry billet names, in words.
func registryNames() string {
	names := make([]string, 0, len(config.Registries()))
	for _, r := range config.Registries() {
		names = append(names, string(r))
	}

	return strings.Join(names, ", ")
}

// registriesOf is build.registries as written, nil for none.
func registriesOf(raw []string) []config.Registry {
	if len(raw) == 0 {
		return nil
	}

	out := make([]config.Registry, 0, len(raw))
	for _, r := range raw {
		out = append(out, config.Registry(r))
	}

	return out
}

func checkService(name string, svc Service) error {
	if !serviceRule.MatchString(name) {
		return fmt.Errorf("services: %q is not a compose service's name", bounded(name))
	}

	switch svc.Class {
	case ClassWarm, ClassCheckout:
	default:
		return fmt.Errorf("service %s: class %q is warm or checkout", name, bounded(string(svc.Class)))
	}

	if svc.KeepProcess && svc.Class != ClassWarm {
		return fmt.Errorf("service %s: keep_process is a warm service's, and a checkout service is started in "+
			"every workspace", name)
	}

	h := svc.Health

	// ONLY ITS OWN KIND'S FIELD: a url on a tcp check, or a port on a compose one, is a check
	// that says two things.
	if (h.URL != "" && h.Kind != HealthHTTP) || (h.Port != 0 && h.Kind != HealthTCP) ||
		(h.Code != 0 && h.Kind != HealthExited) {
		return fmt.Errorf("service %s: a %s health check carries a field of another kind", name, bounded(string(h.Kind)))
	}

	switch h.Kind {
	case HealthCompose:
	case HealthNone, HealthExited:
		// A WARM SERVICE STAYS RUNNING IN EVERY FORK: one judged by nothing, or one that
		// exits, is no warm service.
		if svc.Class == ClassWarm {
			return fmt.Errorf("service %s: a warm service is judged healthy while it runs, by compose, http or "+
				"tcp, never %s", name, h.Kind)
		}

		if h.Kind == HealthExited && (h.Code < 0 || h.Code > 255) {
			return fmt.Errorf("service %s: an exit code is 0 to 255, not %d", name, h.Code)
		}
	case HealthHTTP:
		if err := CheckLoopbackURL(h.URL); err != nil {
			return fmt.Errorf("service %s: %w", name, err)
		}
	case HealthTCP:
		if h.Port == 0 {
			return fmt.Errorf("service %s: a tcp health check names a port, 1 to 65535", name)
		}
	default:
		return fmt.Errorf("service %s: health %q is compose, http, tcp, exited or none", name, bounded(string(h.Kind)))
	}

	return nil
}

// CheckLoopbackURL holds an HTTP health check to the guest's own loopback: http, a loopback
// host, an optional port, a path, nothing else. The declaration, the warm stack's record
// and the one probe that asks it all hold a URL to it.
func CheckLoopbackURL(raw string) error {
	// A USER AND A PASSWORD ARE REFUSED BEFORE ANYTHING QUOTES THE URL, whose words they are.
	if strings.Contains(raw, "@") {
		return errors.New("an http health check's URL names a user, which a check on the guest's loopback has none of")
	}

	rest, ok := strings.CutPrefix(raw, "http://")
	if !ok || len(raw) > 512 {
		return fmt.Errorf("an http health check is an http:// URL on the guest's loopback, not %q", bounded(raw))
	}

	hostport, _, _ := strings.Cut(rest, "/")

	host := hostport
	if h, port, found := strings.Cut(hostport, ":"); found {
		host = h

		n, err := strconv.Atoi(port)
		if !portRule.MatchString(port) || err != nil || n > 65535 {
			return fmt.Errorf("an http health check's port in %q is not one", bounded(raw))
		}
	}

	if host != "127.0.0.1" && host != "localhost" {
		return fmt.Errorf("an http health check reaches the guest's loopback (127.0.0.1 or localhost), not %q",
			bounded(host))
	}

	for _, r := range raw {
		if r <= 0x20 || r >= 0x7f || strings.ContainsRune(`"<>\\^`+"`"+`{|}`, r) {
			return fmt.Errorf("an http health check's URL %q holds a character no URL does", bounded(raw))
		}
	}

	// A PATH AND NOTHING ELSE, its escapes whole: a query or a fragment a client would send or
	// drop is not the check written.
	for i := range len(raw) {
		switch {
		case raw[i] == '?' || raw[i] == '#':
			return fmt.Errorf("an http health check's URL %q holds a query or a fragment; it is a path alone",
				bounded(raw))
		case raw[i] == '%' && (i+2 >= len(raw) || !isHex(raw[i+1]) || !isHex(raw[i+2])):
			return fmt.Errorf("an http health check's URL %q holds an escape that is not one", bounded(raw))
		}
	}

	return nil
}

func isHex(c byte) bool { return '0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F' }

// checkPath holds a path to one inside the repository: relative, clean, no "..", no leading
// "-", in a plain alphabet.
func checkPath(p string) error {
	switch {
	case p == "" || p == "." || len(p) > maxPath:
		return fmt.Errorf("a path names a file, 1 to %d bytes", maxPath)
	case !pathRule.MatchString(p):
		return fmt.Errorf("%q holds a character a path here does not", bounded(p))
	case strings.HasPrefix(p, "/") || strings.HasPrefix(p, "-"):
		return fmt.Errorf("%q is not a path inside the repository", bounded(p))
	case path.Clean(p) != p || slices.Contains(strings.Split(p, "/"), ".."):
		return fmt.Errorf("%q is not a clean path inside the repository", bounded(p))
	}

	return nil
}

// isControl is a character an argument does not hold: every control but a tab and a line
// feed (a carriage return rewrites what a terminal shows), and the line and paragraph
// separators.
func isControl(r rune) bool {
	return (unicode.IsControl(r) && r != '\t' && r != '\n') || r == '\u2028' || r == '\u2029'
}

// checkArgv holds a command to what a guest can run as written: empty, or at most maxArgs
// arguments of at most maxArg bytes and maxArg*4 in all, none holding a control character
// but a tab or a line feed, nor a line or paragraph separator, the first not empty or padded.
func checkArgv(where string, argv []string) error {
	if len(argv) == 0 {
		return nil
	}

	if len(argv) > maxArgs {
		return fmt.Errorf("%s has %d arguments, past %d", where, len(argv), maxArgs)
	}

	if argv[0] == "" || strings.TrimSpace(argv[0]) != argv[0] {
		return fmt.Errorf("%s names no program, or one padded with space", where)
	}

	total := 0

	for _, a := range argv {
		if len(a) > maxArg || strings.IndexFunc(a, isControl) >= 0 {
			return fmt.Errorf("%s holds an argument past %d bytes, or with a control character other than a "+
				"tab or a line feed", where, maxArg)
		}

		total += len(a)
	}

	if total > maxArg*4 {
		return fmt.Errorf("%s is %d bytes, past %d", where, total, maxArg*4)
	}

	return nil
}

// ServiceNames is every service the file classes, in order.
func (s Spec) ServiceNames() []string {
	names := make([]string, 0, len(s.Services))
	for name := range s.Services {
		names = append(names, name)
	}

	slices.Sort(names)

	return names
}

// Services of one class, in order.
func (s Spec) ofClass(c Class) []string {
	var out []string

	for _, name := range s.ServiceNames() {
		if s.Services[name].Class == c {
			out = append(out, name)
		}
	}

	return out
}

// WarmServices is every warm service, in order.
func (s Spec) WarmServices() []string { return s.ofClass(ClassWarm) }

// CheckoutServices is every checkout service, in order.
func (s Spec) CheckoutServices() []string { return s.ofClass(ClassCheckout) }

// Encode is the spec's canonical encoding: what the ledger records and the node and the
// guest carry, the same bytes for the same spec (map keys in order, nothing escaped that
// JSON does not require).
func (s Spec) Encode() ([]byte, error) {
	// ONE ENCODING FOR ONE SPEC: a network's empty list is written as one, never as null.
	written := s
	if s.Network != nil {
		written.Network = &Network{Egress: nonNil(s.Network.Egress), PreviewPorts: nonNilPorts(s.Network.PreviewPorts),
			Level: s.Network.Level, PackageManagers: s.Network.PackageManagers}
	}

	var buf bytes.Buffer

	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)

	if err := enc.Encode(written); err != nil {
		return nil, fmt.Errorf("goldenspec: encode the golden's declaration: %w", err)
	}

	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// Decode reads a canonical encoding back and holds it to every rule again: what the ledger
// recorded, or what a node or a guest was handed, is never trusted to have been checked.
func Decode(raw []byte) (Spec, error) {
	if len(raw) == 0 || len(raw) > MaxEncoded {
		return Spec{}, fmt.Errorf("%w: an encoded declaration is 1 to %d bytes", ErrRefused, MaxEncoded)
	}

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()

	var s Spec
	if err := dec.Decode(&s); err != nil {
		return Spec{}, fmt.Errorf("%w: the encoded declaration does not read: %w", ErrRefused, boundedErr(err))
	}

	if err := s.Check(); err != nil {
		return Spec{}, err
	}

	// THE CANONICAL BYTES OR NONE: what Encode writes, and nothing a decoder would read the
	// same while it says something else (a key in another case, a key twice, a field of
	// another kind, anything after the value).
	canonical, err := s.Encode()
	if err != nil {
		return Spec{}, err
	}

	if !bytes.Equal(canonical, raw) {
		return Spec{}, fmt.Errorf("%w: the encoded declaration is not its canonical encoding", ErrRefused)
	}

	return s, nil
}

// FileDigest is the digest of the file's bytes as read, which the build's guest compares
// with the file it clones: the plane admitted that file, and no other.
func FileDigest(raw []byte) string {
	sum := sha256.Sum256(raw)

	return "sha256:" + hex.EncodeToString(sum[:])
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}

	return s
}

func nonNilPorts(p []uint16) []uint16 {
	if p == nil {
		return []uint16{}
	}

	return p
}

// bounded keeps a value quoted in an error short.
func bounded(s string) string {
	const limit = 64
	if len(s) <= limit {
		return s
	}

	return strings.ToValidUTF8(s[:limit], "") + "..."
}
