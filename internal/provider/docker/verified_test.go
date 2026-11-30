package docker

import (
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/provider"
)

// A `<name>@verified` RUNS THE IMAGE THIS NODE MADE, BY ID, AND NEVER PULLS: the
// image exists here or nowhere, and a registry asked for it could answer with
// anything. A registry reference is handed to docker as before, and may pull.
//
// Not parallel: fork+execs a stub (see stubPrinting's ETXTBSY note).
func TestAVerifiedImageRunsByIDAndNeverPulls(t *testing.T) {
	id := "sha256:" + strings.Repeat("c", 64)

	for name, tc := range map[string]struct {
		image     string
		wantImage string
		pullNever bool
	}{
		"the toolset image": {image: "ubuntu-2404-x64@verified", wantImage: id, pullNever: true},
		"a registry image": {image: "ghcr.io/actions/actions-runner:latest",
			wantImage: "ghcr.io/actions/actions-runner:latest"},
	} {
		t.Run(name, func(t *testing.T) {
			stub, argvFile := stubDocker(t)

			var asked []string

			p := New("billet-test", WithBinary(stub), WithVerifiedImages(func(n string) (VerifiedImage, bool, error) {
				asked = append(asked, n)

				return VerifiedImage{ID: id, Generation: "g20261130060000"}, true, nil
			}))

			if _, err := p.Launch(t.Context(), provider.Spec{
				Name: "billet-runner-1", Image: tc.image, Trust: provider.TrustTrusted,
				JITConfig: "jit", Command: []string{"./run.sh"},
			}); err != nil {
				t.Fatalf("Launch: %v", err)
			}

			argv, err := os.ReadFile(argvFile)
			if err != nil {
				t.Fatal(err)
			}

			fields := strings.Fields(string(argv))
			if got := fields[len(fields)-2]; got != tc.wantImage {
				t.Fatalf("docker was handed %q as the image, want %q\nargv: %s", got, tc.wantImage, argv)
			}

			pull := strings.Contains(string(argv), "--pull\nnever\n")
			if pull != tc.pullNever {
				t.Fatalf("--pull never is %v, want %v\nargv: %s", pull, tc.pullNever, argv)
			}

			if tc.pullNever && (len(asked) != 1 || asked[0] != "ubuntu-2404-x64") {
				t.Fatalf("the record was asked for %v, want the published image's name", asked)
			}
		})
	}
}

// AN IMAGE THE NODE CANNOT RESOLVE IS A REFUSAL, before any registration is written or
// docker is asked: none recorded names the command that makes one, and a record that
// cannot be read is never read as "none" or as a guess.
func TestAVerifiedImageTheNodeCannotResolveIsRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		resolve func(string) (VerifiedImage, bool, error)
		says    string
	}{
		"none recorded": {
			resolve: func(string) (VerifiedImage, bool, error) { return VerifiedImage{}, false, nil },
			says:    "run `sudo billet images pull`",
		},
		"an unreadable record": {
			resolve: func(string) (VerifiedImage, bool, error) {
				return VerifiedImage{}, false, errors.New("schema 9")
			},
			says: "could not be read: schema 9",
		},
		"no record at all": {says: "keeps no record"},
	} {
		t.Run(name, func(t *testing.T) {
			stub, argvFile := stubDocker(t)

			opts := []Option{WithBinary(stub)}
			if tc.resolve != nil {
				opts = append(opts, WithVerifiedImages(tc.resolve))
			}

			_, err := New("billet-test", opts...).Launch(t.Context(), provider.Spec{
				Name: "billet-runner-1", Image: "ubuntu-2404-x64@verified", Trust: provider.TrustTrusted,
				JITConfig: "jit", Command: []string{"./run.sh"},
			})
			if err == nil || !strings.Contains(err.Error(), tc.says) {
				t.Fatalf("Launch answered %v, want a refusal saying %q", err, tc.says)
			}

			if _, err := os.Stat(argvFile); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("docker was run for an image the node could not resolve (%v)", err)
			}
		})
	}
}
