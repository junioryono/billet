package images

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/containerimage"
	"github.com/junioryono/billet/internal/imagesource"
)

// recordDocker writes an image of ubuntu-2404-x64 into the Docker pull's record.
func recordDocker(t *testing.T, d *dockerPull, generation string, builtAt time.Time, installed map[string]string) {
	t.Helper()

	if installed == nil {
		installed = map[string]string{}
	}

	if err := containerimage.Add(d.node, acceptanceDeployment, containerimage.Image{
		Name: "ubuntu-2404-x64", Generation: generation,
		ID:  "sha256:" + strings.Repeat(generation[len(generation)-1:], 64),
		Tag: "billet.invalid/x/ubuntu-2404-x64:" + generation, Machine: hostArch(),
		BuiltAt: builtAt, VerifiedAt: builtAt, RunnerVersion: fixtureRunner, GuestContract: "10",
		LeftOut: []string{"google-chrome"}, Installed: installed,
	}); err != nil {
		t.Fatal(err)
	}
}

func generationsOf(t *testing.T, d *dockerPull) []string {
	t.Helper()

	var out []string

	images := d.recorded(t)
	for i := range images {
		out = append(out, images[i].Generation)
	}

	slices.Sort(out)

	return out
}

// useDockerRefresh answers the channel with manifest and records each pull asked for.
func useDockerRefresh(t *testing.T, manifest *imagesource.Manifest) *[]string {
	t.Helper()

	fetch, pull := fetchImageManifest, refreshDockerPull
	t.Cleanup(func() { fetchImageManifest, refreshDockerPull = fetch, pull })

	var pulled []string

	fetchImageManifest = func(context.Context, cli.Env, *config.Config) (*imagesource.Manifest, error) {
		return manifest, nil
	}
	refreshDockerPull = func(_ context.Context, _ cli.Env, _, image string) error {
		pulled = append(pulled, image)

		return nil
	}

	return &pulled
}

// A DOCKER NODE'S REFRESH PULLS WHEN THE CHANNEL'S IMAGE IS NEWER THAN THE NEWEST IT
// MADE, OR WHEN WHAT IT ACCEPTS CHANGED, and not otherwise; a dry run pulls nothing.
func TestADockerRefreshPullsANewerImageOrAChangedAcceptance(t *testing.T) {
	built := time.Date(2026, 11, 23, 4, 17, 0, 0, time.UTC)

	for name, tc := range map[string]struct {
		accept    string
		recorded  bool
		installed map[string]string
		channel   time.Time
		dryRun    bool
		want      []string
	}{
		"none made":             {channel: built, want: []string{"ubuntu-2404-x64"}},
		"current":               {recorded: true, channel: built},
		"a newer channel image": {recorded: true, channel: built.Add(7 * 24 * time.Hour), want: []string{"ubuntu-2404-x64"}},
		"a dry run":             {recorded: true, channel: built.Add(7 * 24 * time.Hour), dryRun: true},
		"a newly accepted component": {accept: "google-chrome", recorded: true, channel: built,
			want: []string{"ubuntu-2404-x64"}},
		"a component no longer accepted": {recorded: true, channel: built,
			installed: map[string]string{"google-chrome": "1.0"}, want: []string{"ubuntu-2404-x64"}},
	} {
		t.Run(name, func(t *testing.T) {
			d := newDockerPull(t, tc.accept)
			if tc.recorded {
				recordDocker(t, d, "g20261123060000", built, tc.installed)
			}

			m := refreshManifest(tc.channel)
			leavingOut(m)

			pulled := useDockerRefresh(t, m)

			args := []string{"--config", d.fixture.cfgPath, "--keep", "0"}
			if tc.dryRun {
				args = append(args, "--dry-run")
			}

			if err := cmdImagesRefresh(t.Context(), processEnv(), args); err != nil {
				t.Fatalf("images refresh: %v", err)
			}

			if !slices.Equal(*pulled, tc.want) {
				t.Fatalf("pulled %v, want %v", *pulled, tc.want)
			}
		})
	}
}

// A REAP KEEPS THE NEWEST IT IS TOLD TO, never fewer than the newest, and an image
// docker will not remove, because a container still uses it, keeps its entry.
func TestADockerReapKeepsTheNewestAndWhatDockerKeeps(t *testing.T) {
	d := newDockerPull(t, "")

	built := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	for _, g := range []string{"g20261101060001", "g20261108060002", "g20261115060003", "g20261122060004"} {
		recordDocker(t, d, g, built, nil)
	}

	refusing := &refusingRemover{fakeTools: d.tools, refuse: "sha256:" + strings.Repeat("2", 64)}
	newContainerTools = func() containerTools { return refusing }

	err := cmdImagesReap(t.Context(), processEnv(), []string{"--config", d.fixture.cfgPath})
	if err == nil || !strings.Contains(err.Error(), "g20261108060002 was kept") {
		t.Fatalf("images reap = %v, want the image docker kept named", err)
	}

	if got, want := generationsOf(t, d), []string{"g20261108060002", "g20261115060003", "g20261122060004"}; !slices.Equal(got, want) {
		t.Fatalf("after the reap the record holds %v, want %v", got, want)
	}

	// --keep 0 STILL KEEPS THE NEWEST, which every tier runs.
	refusing.refuse = ""

	if err := cmdImagesReap(t.Context(), processEnv(), []string{"--config", d.fixture.cfgPath, "--keep", "0"}); err != nil {
		t.Fatal(err)
	}

	if got := generationsOf(t, d); !slices.Equal(got, []string{"g20261122060004"}) {
		t.Fatalf("--keep 0 left %v, want the newest alone", got)
	}
}

type refusingRemover struct {
	*fakeTools

	refuse string
}

func (r *refusingRemover) RemoveImage(ctx context.Context, ref string) (bool, error) {
	if ref == r.refuse {
		return false, errors.New("conflict: unable to remove repository reference (must force) - " +
			"container abc is using its referenced image")
	}

	return r.fakeTools.RemoveImage(ctx, ref)
}

// AN UNPROMOTE WITHDRAWS ONE IMAGE, so `@verified` runs the one before it, and refuses
// the only one, which would leave a tier nothing to run.
func TestADockerUnpromoteWithdrawsAndNeverLeavesNothing(t *testing.T) {
	d := newDockerPull(t, "")

	built := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	recordDocker(t, d, "g20261115060003", built, nil)
	recordDocker(t, d, "g20261122060004", built, nil)

	args := func(spec string) []string { return []string{"--config", d.fixture.cfgPath, spec} }

	if err := cmdImagesPromote(t.Context(), processEnv(), args("ubuntu-2404-x64@g20261122060004"), false); err != nil {
		t.Fatal(err)
	}

	newest, ok, err := containerimage.Newest(d.node, acceptanceDeployment, "ubuntu-2404-x64")
	if err != nil || !ok || newest.Generation != "g20261115060003" {
		t.Fatalf("@verified resolves to %s (%v, %v), want g20261115060003", newest.Generation, ok, err)
	}

	err = cmdImagesPromote(t.Context(), processEnv(), args("ubuntu-2404-x64@g20261115060003"), false)
	if err == nil || !strings.Contains(err.Error(), "is the only ubuntu-2404-x64") {
		t.Fatalf("unpromoting the only image answered %v", err)
	}

	if err := cmdImagesPromote(t.Context(), processEnv(), args("ubuntu-2404-x64@g20261115060003"), true); err == nil ||
		!strings.Contains(err.Error(), "`billet images pull` proves") {
		t.Fatalf("promote on a docker node answered %v", err)
	}
}

// `billet check` ON A DOCKER NODE SAYS WHAT EACH TIER'S IMAGE RESOLVES TO: none, with
// the command that makes one, or the image and what it lacks of what is accepted.
func TestTheCheckSaysWhatADockerTiersImageResolvesTo(t *testing.T) {
	d := newDockerPull(t, "google-chrome")

	cfg, err := config.Load(d.fixture.cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer

	ReportDockerImages(t.Context(), cli.Env{Stdout: &out}, cfg)

	if !strings.Contains(out.String(), "ubuntu-2404-x64@verified: none made on this node") ||
		!strings.Contains(out.String(), "sudo billet images pull") {
		t.Fatalf("with nothing made the check said %q", out.String())
	}

	recordDocker(t, d, "g20261122060004", time.Now().Add(-48*time.Hour), nil)
	out.Reset()

	ReportDockerImages(t.Context(), cli.Env{Stdout: &out}, cfg)

	if !strings.Contains(out.String(), "ubuntu-2404-x64@verified is g20261122060004") ||
		!strings.Contains(out.String(), "lacks google-chrome, which this deployment accepts") {
		t.Fatalf("the check said %q", out.String())
	}
}
