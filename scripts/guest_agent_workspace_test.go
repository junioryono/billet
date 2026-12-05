package scripts_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// A WORKSPACE'S AGENT MOUNTS ITS CHECKOUT ONLY AFTER THE HOST PROVED THE SWAP (#976):
// it waits for checkout-bytes, then for /dev/vdb to have exactly that size, formats it
// only when blkid finds nothing on it, and mounts it at /workspace. A guest that is not
// a workspace goes on to the runner; anything it cannot prove mounts nothing. The block
// is executed against a fetch, a size file and a blkid, mkfs.ext4, mount and chown that
// record what they were asked.
func TestTheWorkspaceAgentMountsItsCheckoutOnlyAfterTheSwap(t *testing.T) {
	t.Parallel()

	block := agentBlock(t, "BILLET_AGENT_WORKSPACE")

	const size = "34359738368" // 32 GiB

	for _, tc := range []struct {
		name string
		// workload is what the metadata says, "" for no such key and "?" for a read
		// that got no answer; bytes the same for checkout-bytes, "-" for a host that
		// says it after one 404.
		workload, bytes string
		// sectors is what /sys/block/vdb/size reads.
		sectors string
		// blkid is what blkid exits with, and what it prints on 0.
		blkid int
		fs    string
		// never is a host that never writes checkout-bytes, waited for a second; every other
		// case waits as production does, without a bound. Within the second the key is
		// asked as often as the clock allows, so that case's asks are compared as the
		// distinct calls in the order each was first made.
		never bool
		// deliveries is what the metadata says for deliveries, "" for no such key.
		deliveries string
		// checkoutDir is what the metadata says for checkout-dir, "/work/acme/web" when
		// empty and "-" for no such key.
		checkoutDir string
		// bounded waits three seconds where production waits without a bound, for a case
		// whose wait a broken agent would otherwise never end.
		bounded bool
		// chownFails is a chown that exits 1.
		chownFails bool
		// cmp is what comparing the device's first MiB with zeros exits with: 0 for a
		// blank device, 1 for one holding something, 2 for one that could not be read.
		cmp int
		// unique is a fork its hold marked unique (/run/billet/unique); billet is billet's
		// own binary in the guest, which git is told to ask; gitFails is a git config
		// that exits 1.
		unique, billet, gitFails bool
		// describes is a host that names the workspace whole (#518), which the guest writes
		// once its checkout is mounted; every other case names none of it. staleDir is a
		// directory an earlier workspace left at workspace.json and at previews.env, which no
		// removal takes. rmFailsOnce is a removal of an earlier description that removes it
		// and still fails. previews is what the metadata says for previews, "" for none.
		describes, staleDir, rmFailsOnce bool
		previews                         string
		want                             []string
		exit                             int
	}{
		{name: "a job's guest", want: []string{"fetch workload", "after"}},
		{name: "another workload", workload: "job", want: []string{"fetch workload", "after"}},
		{name: "a workload read that got no answer, then a job's", workload: "?-job",
			want: []string{"fetch workload", "remint", "fetch workload", "after"}},
		{name: "a workload read that got no answer, then a workspace's", workload: "?-workspace", bytes: size,
			sectors: "67108864", fs: "ext4", want: []string{"fetch workload", "remint", "fetch workload",
				"fetch deliveries", "fetch owner", "fetch owner-id", "git config --system --unset-all user.name",
				"git config --system --unset-all user.email", "fetch checkout-dir", "fetch checkout-bytes", "blkid", "mount /dev/vdb", "chown runner:runner", "fetch workspace", "fetch repository", "fetch checkout-dir", "fetch workspace-name", "fetch golden", "fetch previews"}},
		{name: "a new checkout", workload: "workspace", bytes: size, sectors: "67108864", blkid: 2,
			want: []string{"fetch workload", "fetch deliveries", "fetch owner", "fetch owner-id", "git config --system --unset-all user.name",
				"git config --system --unset-all user.email", "fetch checkout-dir", "fetch checkout-bytes", "blkid", "cmp -s -n 1048576 /dev/vdb /dev/zero", "mkfs.ext4 /dev/vdb",
				"mount /dev/vdb", "chown runner:runner", "fetch workspace", "fetch repository", "fetch checkout-dir", "fetch workspace-name", "fetch golden", "fetch previews"}},
		// BLKID'S 2 IS ALSO A DEVICE IT COULD NOT READ: a checkout is formatted only on a
		// whole read of zeros.
		{name: "a checkout blkid could not read", workload: "workspace", bytes: size, sectors: "67108864",
			blkid: 2, cmp: 2, want: []string{"fetch workload", "fetch deliveries", "fetch owner", "fetch owner-id", "git config --system --unset-all user.name",
				"git config --system --unset-all user.email", "fetch checkout-dir", "fetch checkout-bytes", "blkid", "cmp -s -n 1048576 /dev/vdb /dev/zero"},
			exit: 1},
		{name: "a checkout holding what blkid does not name", workload: "workspace", bytes: size,
			sectors: "67108864", blkid: 2, cmp: 1,
			want: []string{"fetch workload", "fetch deliveries", "fetch owner", "fetch owner-id", "git config --system --unset-all user.name",
				"git config --system --unset-all user.email", "fetch checkout-dir", "fetch checkout-bytes", "blkid", "cmp -s -n 1048576 /dev/vdb /dev/zero"}, exit: 1},
		{name: "a checkout from an earlier VMM", workload: "workspace", bytes: size, sectors: "67108864",
			fs: "ext4", want: []string{"fetch workload", "fetch deliveries", "fetch owner", "fetch owner-id", "git config --system --unset-all user.name",
				"git config --system --unset-all user.email", "fetch checkout-dir", "fetch checkout-bytes", "blkid", "mount /dev/vdb",
				"chown runner:runner", "fetch workspace", "fetch repository", "fetch checkout-dir", "fetch workspace-name", "fetch golden", "fetch previews"}},
		{name: "a host that says it later", workload: "workspace", bytes: "-", sectors: "67108864", fs: "ext4",
			want: []string{"fetch workload", "fetch deliveries", "fetch owner", "fetch owner-id", "git config --system --unset-all user.name",
				"git config --system --unset-all user.email", "fetch checkout-dir", "fetch checkout-bytes", "fetch checkout-bytes", "blkid",
				"mount /dev/vdb", "chown runner:runner", "fetch workspace", "fetch repository", "fetch checkout-dir", "fetch workspace-name", "fetch golden", "fetch previews"}},
		{name: "a host that never says it", workload: "workspace", sectors: "67108864", blkid: 2, never: true,
			want: []string{"fetch workload", "fetch deliveries", "fetch owner", "fetch owner-id", "git config --system --unset-all user.name",
				"git config --system --unset-all user.email", "fetch checkout-dir", "fetch checkout-bytes"}, exit: 1},
		// A READ THAT GOT NO ANSWER IS ASKED AGAIN, AFTER A FRESH TOKEN, and the answer that
		// follows is taken: what a wait that outlived its token gets.
		{name: "a read that got no answer, then one", workload: "workspace", bytes: "?-", sectors: "67108864",
			fs: "ext4", bounded: true, want: []string{"fetch workload", "fetch deliveries", "fetch owner", "fetch owner-id", "git config --system --unset-all user.name",
				"git config --system --unset-all user.email", "fetch checkout-dir", "fetch checkout-bytes", "remint", "fetch checkout-bytes",
				"blkid", "mount /dev/vdb", "chown runner:runner", "fetch workspace", "fetch repository", "fetch checkout-dir", "fetch workspace-name", "fetch golden", "fetch previews"}},
		// AND WAITED OUT, as production does without a bound.
		{name: "a checkout-bytes that could not be read", workload: "workspace", bytes: "?", sectors: "67108864",
			never: true, want: []string{"fetch workload", "fetch deliveries", "fetch owner", "fetch owner-id", "git config --system --unset-all user.name",
				"git config --system --unset-all user.email", "fetch checkout-dir", "fetch checkout-bytes", "remint"}, exit: 1},
		{name: "a size that is not one", workload: "workspace", bytes: "0", sectors: "0",
			want: []string{"fetch workload", "fetch deliveries", "fetch owner", "fetch owner-id", "git config --system --unset-all user.name",
				"git config --system --unset-all user.email", "fetch checkout-dir", "fetch checkout-bytes"}, exit: 1},
		{name: "the placeholder still in the slot", workload: "workspace", bytes: size, sectors: "0", blkid: 2,
			want: []string{"fetch workload", "fetch deliveries", "fetch owner", "fetch owner-id", "git config --system --unset-all user.name",
				"git config --system --unset-all user.email", "fetch checkout-dir", "fetch checkout-bytes"}, exit: 1},
		{name: "another size in the slot", workload: "workspace", bytes: size, sectors: "2097152", blkid: 2,
			want: []string{"fetch workload", "fetch deliveries", "fetch owner", "fetch owner-id", "git config --system --unset-all user.name",
				"git config --system --unset-all user.email", "fetch checkout-dir", "fetch checkout-bytes"}, exit: 1},
		{name: "a probe that could not tell", workload: "workspace", bytes: size, sectors: "67108864", blkid: 8,
			want: []string{"fetch workload", "fetch deliveries", "fetch owner", "fetch owner-id", "git config --system --unset-all user.name",
				"git config --system --unset-all user.email", "fetch checkout-dir", "fetch checkout-bytes", "blkid"}, exit: 1},
		{name: "a chown that fails", workload: "workspace", bytes: size, sectors: "67108864", fs: "ext4",
			chownFails: true, want: []string{"fetch workload", "fetch deliveries", "fetch owner", "fetch owner-id", "git config --system --unset-all user.name",
				"git config --system --unset-all user.email", "fetch checkout-dir", "fetch checkout-bytes", "blkid", "mount /dev/vdb",
				"chown runner:runner"}, exit: 1},
		{name: "a filesystem that is not ext4", workload: "workspace", bytes: size, sectors: "67108864",
			fs: "xfs", want: []string{"fetch workload", "fetch deliveries", "fetch owner", "fetch owner-id", "git config --system --unset-all user.name",
				"git config --system --unset-all user.email", "fetch checkout-dir", "fetch checkout-bytes", "blkid"}, exit: 1},
		// THE DELIVERY STAGE, FIRST IN THE WORKSPACE'S BRANCH: an empty list delivers
		// nothing and the checkout follows; a delivery the guest does not receive is refused
		// before the checkout is asked about.
		{name: "an empty delivery list", workload: "workspace", deliveries: "[]", bytes: size,
			sectors: "67108864", fs: "ext4", want: []string{"fetch workload", "fetch deliveries",
				"fetch owner", "fetch owner-id", "git config --system --unset-all user.name",
				"git config --system --unset-all user.email", "fetch checkout-dir", "fetch checkout-bytes", "blkid", "mount /dev/vdb", "chown runner:runner", "fetch workspace", "fetch repository", "fetch checkout-dir", "fetch workspace-name", "fetch golden", "fetch previews"}},
		{name: "a deliveries read that got no answer, then none", workload: "workspace", deliveries: "?-[]",
			bytes: size, sectors: "67108864", fs: "ext4", want: []string{"fetch workload", "fetch deliveries",
				"remint", "fetch deliveries", "fetch owner", "fetch owner-id", "git config --system --unset-all user.name",
				"git config --system --unset-all user.email", "fetch checkout-dir", "fetch checkout-bytes", "blkid", "mount /dev/vdb",
				"chown runner:runner", "fetch workspace", "fetch repository", "fetch checkout-dir", "fetch workspace-name", "fetch golden", "fetch previews"}},
		// WHERE THE HOST SAYS, AND ONLY A PATH OF THE SHAPE IT MAKES: none, or one outside
		// /work/<owner>/<name>, mounts nothing and touches no device.
		{name: "no checkout directory", workload: "workspace", checkoutDir: "-", bytes: size,
			sectors: "67108864", fs: "ext4", want: []string{"fetch workload", "fetch deliveries",
				"fetch owner", "fetch owner-id", "git config --system --unset-all user.name",
				"git config --system --unset-all user.email", "fetch checkout-dir"}, exit: 1},
		{name: "a checkout directory that climbs out", workload: "workspace", checkoutDir: "/work/../etc",
			bytes: size, sectors: "67108864", fs: "ext4", want: []string{"fetch workload", "fetch deliveries",
				"fetch owner", "fetch owner-id", "git config --system --unset-all user.name",
				"git config --system --unset-all user.email", "fetch checkout-dir"}, exit: 1},
		{name: "a checkout directory with a dot half", workload: "workspace", checkoutDir: "/work/acme/..",
			bytes: size, sectors: "67108864", fs: "ext4", want: []string{"fetch workload", "fetch deliveries",
				"fetch owner", "fetch owner-id", "git config --system --unset-all user.name",
				"git config --system --unset-all user.email", "fetch checkout-dir"}, exit: 1},
		{name: "a dotted repository's checkout", workload: "workspace", checkoutDir: "/work/acme/.github",
			bytes: size, sectors: "67108864", fs: "ext4", want: []string{"fetch workload", "fetch deliveries",
				"fetch owner", "fetch owner-id", "git config --system --unset-all user.name",
				"git config --system --unset-all user.email", "fetch checkout-dir", "fetch checkout-bytes", "blkid", "mount /dev/vdb", "chown runner:runner", "fetch workspace", "fetch repository", "fetch checkout-dir", "fetch workspace-name", "fetch golden", "fetch previews"}},
		{name: "a checkout directory naming the workspace", workload: "workspace", checkoutDir: "/workspace",
			bytes: size, sectors: "67108864", fs: "ext4", want: []string{"fetch workload", "fetch deliveries",
				"fetch owner", "fetch owner-id", "git config --system --unset-all user.name",
				"git config --system --unset-all user.email", "fetch checkout-dir"}, exit: 1},
		{name: "a delivery before the fork is unique", workload: "workspace",
			deliveries: `[{"kind":"repository-token"}]`, bytes: size, sectors: "67108864", fs: "ext4",
			want: []string{"fetch workload", "fetch deliveries"}, exit: 1},
		// A REPOSITORY TOKEN (#1001), RECEIVED ONLY ON A FORK MADE UNIQUE: the checkout
		// follows; a kind this guest does not receive is refused even there.
		{name: "a repository token on a fork made unique", workload: "workspace", unique: true,
			deliveries: `[{"kind":"repository-token"}]`, bytes: size, sectors: "67108864", fs: "ext4",
			want: []string{"fetch workload", "fetch deliveries", "fetch owner", "fetch owner-id", "git config --system --unset-all user.name",
				"git config --system --unset-all user.email", "fetch checkout-dir", "fetch checkout-bytes", "blkid",
				"mount /dev/vdb", "chown runner:runner", "fetch workspace", "fetch repository", "fetch checkout-dir", "fetch workspace-name", "fetch golden", "fetch previews"}},
		{name: "a kind this guest does not receive", workload: "workspace", unique: true,
			deliveries: `[{"kind":"model-credential"}]`, bytes: size, sectors: "67108864", fs: "ext4",
			want: []string{"fetch workload", "fetch deliveries"}, exit: 1},
		{name: "a token and another kind", workload: "workspace", unique: true,
			deliveries: `[{"kind":"repository-token"},{"kind":"model-credential"}]`, bytes: size,
			sectors: "67108864", fs: "ext4", want: []string{"fetch workload", "fetch deliveries"}, exit: 1},
		// GIT ASKS THE GUEST'S BILLET FOR THE TOKEN, in every workspace, before the checkout
		// is mounted; a git that cannot be told is said and passed over.
		{name: "git told to ask billet", workload: "workspace", billet: true, bytes: size, sectors: "67108864",
			fs: "ext4", want: []string{"fetch workload", "fetch deliveries",
				"git config --system --replace-all credential.https://github.com.helper",
				"git config --system --replace-all credential.https://github.com.useHttpPath",
				"fetch owner", "fetch owner-id", "git config --system --unset-all user.name",
				"git config --system --unset-all user.email", "fetch checkout-dir", "fetch checkout-bytes", "blkid", "mount /dev/vdb", "chown runner:runner",
				"fetch workspace", "fetch repository", "fetch checkout-dir", "fetch workspace-name", "fetch golden",
				"fetch checkout-clone", "fetch checkout-fork", "fetch home-persist", "fetch guest-browser",
				"fetch guest-attach",
				"fetch previews"}},
		// WHICH WORKSPACE IT IS (#518), written once the checkout is mounted, of the directory
		// mount_checkout mounted under its root.
		{name: "a workspace that says which it is", workload: "workspace", describes: true, bytes: size,
			sectors: "67108864", fs: "ext4", want: []string{"fetch workload", "fetch deliveries",
				"fetch owner", "fetch owner-id", "git config --system --unset-all user.name",
				"git config --system --unset-all user.email", "fetch checkout-dir", "fetch checkout-bytes", "blkid", "mount /dev/vdb", "chown runner:runner",
				"fetch workspace", "fetch repository", "fetch checkout-dir", "fetch workspace-name", "fetch golden",
				"fetch previews"}},
		// AN EARLIER ONE THAT CANNOT BE REMOVED ends nothing, a job's guest's or a workspace's,
		// and nothing of this workspace's is written beside it.
		{name: "a job's guest beside what cannot be removed", staleDir: true, want: []string{"fetch workload", "after"}},
		{name: "a workspace beside what cannot be removed", workload: "workspace", describes: true, staleDir: true,
			bytes: size, sectors: "67108864", fs: "ext4", want: []string{"fetch workload", "fetch deliveries",
				"fetch owner", "fetch owner-id", "git config --system --unset-all user.name",
				"git config --system --unset-all user.email", "fetch checkout-dir", "fetch checkout-bytes", "blkid", "mount /dev/vdb", "chown runner:runner",
				"fetch workspace", "fetch repository", "fetch checkout-dir", "fetch workspace-name", "fetch golden",
				"fetch previews"}},
		{name: "a workspace whose earlier description was removed by a removal that failed", workload: "workspace",
			describes: true, rmFailsOnce: true, bytes: size, sectors: "67108864", fs: "ext4",
			want: []string{"fetch workload", "fetch deliveries", "fetch owner", "fetch owner-id", "git config --system --unset-all user.name",
				"git config --system --unset-all user.email", "fetch checkout-dir", "fetch checkout-bytes", "blkid",
				"mount /dev/vdb", "chown runner:runner", "fetch workspace", "fetch repository", "fetch checkout-dir",
				"fetch workspace-name", "fetch golden", "fetch previews"}},
		// PREVIEWS OVER WHAT CANNOT BE REMOVED are written nowhere, whatever the host says, and
		// the branch goes on.
		{name: "previews beside what cannot be removed", workload: "workspace", describes: true, staleDir: true,
			previews: `[{"port":3000,"url":"https://p3000.previews.example"}]`, bytes: size, sectors: "67108864",
			fs: "ext4", want: []string{"fetch workload", "fetch deliveries", "fetch owner", "fetch owner-id", "git config --system --unset-all user.name",
				"git config --system --unset-all user.email", "fetch checkout-dir",
				"fetch checkout-bytes", "blkid", "mount /dev/vdb", "chown runner:runner", "fetch workspace",
				"fetch repository", "fetch checkout-dir", "fetch workspace-name", "fetch golden", "fetch previews"}},
		{name: "previews no guest takes beside what cannot be removed", workload: "workspace", staleDir: true,
			previews: `not a list`, bytes: size, sectors: "67108864", fs: "ext4", want: []string{"fetch workload",
				"fetch deliveries", "fetch owner", "fetch owner-id", "git config --system --unset-all user.name",
				"git config --system --unset-all user.email", "fetch checkout-dir", "fetch checkout-bytes", "blkid", "mount /dev/vdb",
				"chown runner:runner", "fetch workspace", "fetch repository", "fetch checkout-dir",
				"fetch workspace-name", "fetch golden", "fetch previews"}},
		{name: "a git that cannot be told", workload: "workspace", billet: true, gitFails: true, bytes: size,
			sectors: "67108864", fs: "ext4", want: []string{"fetch workload", "fetch deliveries",
				"git config --system --replace-all credential.https://github.com.helper",
				"fetch owner", "fetch owner-id", "git config --system --unset-all user.name",
				"git config --system --unset-all user.email", "fetch checkout-dir", "fetch checkout-bytes", "blkid", "mount /dev/vdb", "chown runner:runner",
				"fetch workspace", "fetch repository", "fetch checkout-dir", "fetch workspace-name", "fetch golden",
				"fetch checkout-clone", "fetch checkout-fork", "fetch home-persist", "fetch guest-browser",
				"fetch guest-attach",
				"fetch previews"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			calls := filepath.Join(dir, "calls")
			bin := filepath.Join(dir, "bin")

			if err := os.Mkdir(bin, 0o755); err != nil {
				t.Fatal(err)
			}

			for name, body := range map[string]string{
				"blkid":     "echo blkid >>\"$CALLS\"\nif [ \"$BLKID\" -eq 0 ]; then echo \"$FS\"; fi\nexit \"$BLKID\"\n",
				"mkfs.ext4": "echo \"mkfs.ext4 ${*: -1}\" >>\"$CALLS\"\n",
				"mount":     "echo \"mount $3\" >>\"$CALLS\"\necho \"$4\" >>\"$MOUNTED_AT\"\n",
				"cmp":       "echo \"cmp $*\" >>\"$CALLS\"\nexit \"$CMP\"\n",
				"chown":     "echo \"chown $1\" >>\"$CALLS\"\necho \"$2\" >>\"$CHOWNED_AT\"\nexit \"$CHOWN\"\n",
				"git":       "echo \"git $1 $2 $3 $4\" >>\"$CALLS\"\necho \"$5\" >>\"$GIT_VALUES\"\nexit \"$GIT\"\n",
				// NEVER THE HOST'S UNITS: what the branch starts is its own tests' to judge.
				"systemctl": "exit 0\n",
			} {
				if err := forkSafeWriteFile(filepath.Join(bin, name), []byte("#!/bin/bash\n"+body), 0o755); err != nil {
					t.Fatal(err)
				}
			}

			sectors := filepath.Join(dir, "size")
			if err := os.WriteFile(sectors, []byte(tc.sectors+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			script := `set -euo pipefail
log() { echo "billet-agent: $*" >&2; }
remint() {
	echo remint >>"$CALLS"
	: >"` + filepath.Join(dir, "reminted") + `"
}
sleep() { command sleep 0.1; }
rm() {
	if [ "$RM_FAILS_ONCE" = 1 ] && [[ "$*" == *workspace.json* ]] && [ ! -e "$RM_FAILED" ]; then
		: >"$RM_FAILED"
		command rm "$@"
		return 1
	fi
	command rm "$@"
}
checkout_dev=/dev/vdb
checkout_size="` + sectors + `"
checkout_root="` + filepath.Join(dir, "root") + `"
checkout_within=$WITHIN
checkout_settle=1
GUEST_BILLET=$GUEST_BILLET_PATH
asked="` + filepath.Join(dir, "asked") + `"
fetch() {
	echo "fetch $1" >>"$CALLS"
	local value name
	# WHAT AN EARLIER WORKSPACE LEFT, AS THE GUEST FIRST ASKS WHAT IT RUNS: it must be gone
	# by then, but for what no removal takes.
	if [ "$1" = workload ] && [ ! -e "$FIRST_READ" ]; then
		: >"$FIRST_READ"
		for name in workspace.json workspace.env .workspace.json.tmp .workspace.env.tmp previews.json \
			.previews.json.tmp .previews.env.tmp; do
			if [ -e "$BILLET_DESCRIPTOR_DIR/$name" ] || [ -L "$BILLET_DESCRIPTOR_DIR/$name" ]; then
				echo "$name" >>"$FIRST_READ"
			fi
		done
	fi
	case "$1" in
	workload) value=$WORKLOAD ;;
	checkout-bytes) value=$BYTES ;;
	deliveries) value=$DELIVERIES ;;
	checkout-dir) value=$CHECKOUT_DIR ;;
	workspace) value=$WS_ID ;;
	repository) value=$WS_REPOSITORY ;;
	workspace-name) value=$WS_NAME ;;
	golden) value=$WS_GOLDEN ;;
	previews) value=$PREVIEWS ;;
	*) return 3 ;;
	esac
	if [ "$value" = "?" ]; then
		return 1
	fi
	case "$value" in
	'?-'*)
		# REFUSED UNTIL A FRESH TOKEN IS ASKED FOR, as an expired one is, and then what
		# follows the "?-", or the size.
		if [ ! -e "` + filepath.Join(dir, "reminted") + `" ]; then
			return 1
		fi
		value=${value#'?-'}
		if [ -z "$value" ]; then
			value=` + size + `
		fi
		;;
	esac
	if [ "$value" = "-" ]; then
		if [ ! -e "$asked" ]; then
			: >"$asked"
			return 3
		fi
		value=` + size + `
	fi
	if [ -z "$value" ]; then
		return 3
	fi
	printf '%s' "$value"
}
` + block + `
echo after >>"$CALLS"
`

			checkoutDir := tc.checkoutDir

			switch checkoutDir {
			case "":
				checkoutDir = "/work/acme/web"
			case "-":
				checkoutDir = ""
			}

			within := "0"

			switch {
			case tc.never:
				within = "1"
			case tc.bounded:
				within = "3"
			}

			guestBillet := filepath.Join(dir, "no-billet")
			if tc.billet {
				guestBillet = filepath.Join(dir, "billet")
				if err := forkSafeWriteFile(guestBillet, []byte("#!/bin/bash\nexit 0\n"), 0o755); err != nil {
					t.Fatal(err)
				}
			}

			uniqueMark := filepath.Join(dir, "unique")
			if tc.unique {
				if err := os.WriteFile(uniqueMark, nil, 0o644); err != nil {
					t.Fatal(err)
				}
			}

			cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
			// ANOTHER WORKSPACE'S PREVIEW URLS, as a fork restored from its snapshot holds them.
			previewsDir := filepath.Join(dir, "run", "billet")
			if err := os.MkdirAll(previewsDir, 0o755); err != nil {
				t.Fatal(err)
			}

			// AND ANOTHER WORKSPACE'S DESCRIPTION OF ITSELF (#518), whole and half written.
			for _, name := range []string{"previews.json", "previews.env", ".previews.json.tmp", ".previews.env.tmp",
				"workspace.json", "workspace.env", ".workspace.json.tmp", ".workspace.env.tmp"} {
				if (name == "workspace.json" || name == "previews.env") && tc.staleDir {
					if err := os.MkdirAll(filepath.Join(previewsDir, name, "held"), 0o755); err != nil {
						t.Fatal(err)
					}

					continue
				}

				if err := os.WriteFile(filepath.Join(previewsDir, name), []byte("theirs"), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			firstRead := filepath.Join(dir, "first-read")

			describe := map[string]string{"WS_ID": "", "WS_REPOSITORY": "", "WS_NAME": "", "WS_GOLDEN": ""}
			if tc.describes {
				describe = map[string]string{
					"WS_ID": "fedcba9876543210fedcba9876543210", "WS_REPOSITORY": "acme/web", "WS_NAME": "feature-x",
					"WS_GOLDEN": "0123456789abcdef0123456789abcdef",
				}
			}

			// AN EARLIER AGENT'S REQUEST, in the test's own directory, never the host's.
			request := filepath.Join(dir, "run", "billet", "agent-start.json")
			for _, name := range []string{request, request + ".tmp"} {
				if err := os.WriteFile(name, []byte("{}"), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			// NO CODING AGENT IN THIS GUEST, whatever the machine running the test holds: its
			// start is its own test's (guest_agent_home_test.go).
			cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "CALLS="+calls,
				"BILLET_AGENT_CLAUDE="+filepath.Join(dir, "no-claude"), "BILLET_AGENT_REQUEST="+request,
				"BILLET_PREVIEWS_DIR="+filepath.Join(dir, "run", "billet"),
				"BILLET_DESCRIPTOR_DIR="+filepath.Join(dir, "run", "billet"),
				// NEVER THE HOST'S AGENT RECORDS: the agent's state and its supervisor's, in the test's
				// own directory, which the branch clears before it starts either.
				"BILLET_AGENT_DIR="+filepath.Join(dir, "run", "billet", "agent"),
				"BILLET_AGENT_ATTEMPT_FILE="+filepath.Join(dir, "run", "billet", "agent-attempt"),
				"BILLET_AGENT_SUPERVISION_FILE="+filepath.Join(dir, "run", "billet", "agent-supervision"),
				"BILLET_AGENT_RESTART_FILE="+filepath.Join(dir, "run", "billet", "agent-restart"),
				"WORKLOAD="+tc.workload, "BYTES="+tc.bytes, "BLKID="+map[int]string{0: "0", 2: "2", 8: "8"}[tc.blkid],
				"FS="+tc.fs, "WITHIN="+within, "DELIVERIES="+tc.deliveries, "CHECKOUT_DIR="+checkoutDir,
				"MOUNTED_AT="+filepath.Join(dir, "mounted-at"), "CHOWNED_AT="+filepath.Join(dir, "chowned-at"),
				"CHOWN="+map[bool]string{false: "0", true: "1"}[tc.chownFails],
				"CMP="+map[int]string{0: "0", 1: "1", 2: "2"}[tc.cmp],
				"GUEST_BILLET_PATH="+guestBillet, "BILLET_UNIQUE_MARK="+uniqueMark,
				"GIT="+map[bool]string{false: "0", true: "1"}[tc.gitFails], "GIT_VALUES="+filepath.Join(dir, "git-values"))

			for k, v := range describe {
				cmd.Env = append(cmd.Env, k+"="+v)
			}

			cmd.Env = append(cmd.Env, "FIRST_READ="+firstRead, "PREVIEWS="+tc.previews,
				"RM_FAILS_ONCE="+map[bool]string{false: "0", true: "1"}[tc.rmFailsOnce],
				"RM_FAILED="+filepath.Join(dir, "rm-failed"))

			out, err := cmd.CombinedOutput()

			exit := 0
			if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
				exit = exitErr.ExitCode()
			} else if err != nil {
				t.Fatalf("run the workspace block: %v\n%s", err, out)
			}

			if exit != tc.exit {
				t.Errorf("the block exited %d, want %d\n%s", exit, tc.exit, out)
			}

			raw, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}

			// GONE WHATEVER THE GUEST TURNED OUT TO RUN, a branch that failed and a guest that is
			// no workspace's included: they are removed before the first read of the metadata.
			for _, name := range []string{"previews.json", "previews.env", ".previews.json.tmp", ".previews.env.tmp",
				".workspace.json.tmp", ".workspace.env.tmp"} {
				if name == "previews.env" && tc.staleDir {
					continue
				}

				if _, err := os.Stat(filepath.Join(previewsDir, name)); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("the agent left another workspace's %s (%v)", name, err)
				}
			}

			// REMOVED BEFORE THE GUEST ASKED WHAT IT RUNS, but for what no removal takes.
			if seen, err := os.ReadFile(firstRead); err != nil {
				t.Errorf("the guest never asked what it runs: %v", err)
			} else if want := map[bool]string{false: "", true: "workspace.json"}[tc.staleDir]; strings.TrimSpace(string(seen)) != want {
				t.Errorf("as the guest first asked what it runs, an earlier workspace's %q were still there, want %q",
					strings.TrimSpace(string(seen)), want)
			}

			// WHAT NO REMOVAL TAKES IS LEFT AS IT WAS, and nothing of this workspace's written beside it.
			if tc.staleDir {
				if entries, err := os.ReadDir(filepath.Join(previewsDir, "previews.env")); err != nil || len(entries) != 1 {
					t.Errorf("the directory at previews.env became %v (%v)", entries, err)
				}

				if _, err := os.Lstat(filepath.Join(previewsDir, "previews.json")); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("previews.json was written beside what could not be removed (%v)", err)
				}

				if entries, err := os.ReadDir(filepath.Join(previewsDir, "workspace.json")); err != nil || len(entries) != 1 {
					t.Errorf("the directory at workspace.json became %v (%v)", entries, err)
				}

				if _, err := os.Lstat(filepath.Join(previewsDir, "workspace.env")); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("workspace.env was written beside what could not be removed (%v)", err)
				}
			}

			// THIS WORKSPACE'S DESCRIPTION, AND ONLY WHERE ITS HOST NAMED IT WHOLE; never the one
			// another workspace left.
			for _, name := range []string{"workspace.json", "workspace.env"} {
				if tc.staleDir {
					continue
				}

				got, err := os.ReadFile(filepath.Join(previewsDir, name))

				written := tc.describes && !tc.rmFailsOnce

				switch {
				case !written && !errors.Is(err, os.ErrNotExist):
					t.Errorf("the agent left %s holding %q (%v)", name, got, err)
				case written && (err != nil || !strings.Contains(string(got), "fedcba9876543210fedcba9876543210") ||
					!strings.Contains(string(got), "/work/acme/web")):
					t.Errorf("the agent wrote %s as %q (%v), want this workspace's", name, got, err)
				}
			}

			// AN EARLIER AGENT'S REQUEST IS GONE from a workspace that mounted its checkout.
			if tc.exit == 0 && tc.workload == "workspace" {
				for _, name := range []string{request, request + ".tmp"} {
					if _, err := os.Stat(name); !errors.Is(err, os.ErrNotExist) {
						t.Errorf("the workspace's branch left an earlier agent request %s (%v)", filepath.Base(name), err)
					}
				}
			}

			got := strings.Split(strings.TrimSpace(string(raw)), "\n")
			if tc.never {
				var distinct []string
				for _, call := range got {
					if !slices.Contains(distinct, call) {
						distinct = append(distinct, call)
					}
				}

				got = distinct
			}

			if !slices.Equal(got, tc.want) {
				t.Errorf("the block asked %v, want %v\n%s", got, tc.want, out)
			}

			// GIT ASKS THE GUEST'S OWN BILLET, AND ONLY FOR ITS PATH, whenever it was told to.
			if slices.Contains(tc.want, "git config --system --replace-all credential.https://github.com.helper") {
				values, err := os.ReadFile(filepath.Join(dir, "git-values"))
				if err != nil {
					t.Fatal(err)
				}

				wantValues := []string{"!" + guestBillet + " guest repository-token"}
				if !tc.gitFails {
					wantValues = append(wantValues, "true")
				}

				if got := strings.Split(strings.TrimSpace(string(values)), "\n"); !slices.Equal(got, wantValues) {
					t.Errorf("git was told %q, want %q", got, wantValues)
				}
			}

			// WHERE IT MOUNTS, AND WHAT IT GIVES THE RUNNER: the host's path under the test's
			// root, and nowhere else.
			wantAt := filepath.Join(dir, "root") + checkoutDir

			for _, step := range []struct{ call, file string }{{"mount ", "mounted-at"}, {"chown ", "chowned-at"}} {
				if !slices.ContainsFunc(tc.want, func(c string) bool { return strings.HasPrefix(c, step.call) }) {
					continue
				}

				at, err := os.ReadFile(filepath.Join(dir, step.file))
				if err != nil || strings.TrimSpace(string(at)) != wantAt {
					t.Errorf("the checkout's %s was at %q (%v), want %q", strings.TrimSpace(step.call),
						strings.TrimSpace(string(at)), err, wantAt)
				}
			}
		})
	}
}

// A WORKSPACE READS NO REGISTRATION: its block comes after the hold, so what it reads is
// the fork's own, and before the runner's registration and anything else per-job, which
// it leaves by exiting.
func TestTheWorkspaceBranchComesBeforeAnythingOfAJob(t *testing.T) {
	t.Parallel()

	body := guestAgentBody(t)

	hold := strings.Index(body, "BILLET_AGENT_HOLD_END")
	begin := strings.Index(body, "BILLET_AGENT_WORKSPACE_BEGIN")
	end := strings.Index(body, "BILLET_AGENT_WORKSPACE_END")
	jit := strings.Index(body, "jit=$(fetch jit-config)")

	if hold < 0 || begin < 0 || end < 0 || jit < 0 {
		t.Fatal("the agent no longer marks its hold, its workspace block or its registration")
	}

	if hold >= begin || end >= jit {
		t.Error("the workspace block is not between the hold and the registration")
	}

	// AND THE PUBLICATION GATE REFUSES AN IMAGE WITHOUT IT.
	gate, err := os.ReadFile("check-guest-image.sh")
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(string(gate), "grep -Fq 'if ! receive_deliveries; then' \"$AGENT\"") {
		t.Error("check-guest-image.sh no longer refuses an image whose agent has no delivery stage")
	}

	// THE DELIVERY STAGE SITS WHERE #938'S BARRIER GOES: after the hold's release and
	// the workload check, before the checkout, and before anything of a job.
	agent := guestAgentBody(t)
	last := -1

	for _, marker := range []string{"BILLET_AGENT_HOLD_END", "workload=$(fetch workload)",
		"if ! receive_deliveries; then", "if ! mount_checkout; then", "jit=$(fetch jit-config)"} {
		at := strings.Index(agent, marker)
		if at < 0 || at < last {
			t.Errorf("%q is not in its place in the agent's order (at %d, after %d)", marker, at, last)
		}

		last = at
	}

	// PRODUCTION WAITS FOR THE HOST WITHOUT A BOUND, which the executed test above sets
	// for itself: a node may attach after any time.
	if !strings.Contains(body, "\ncheckout_within=0\n") {
		t.Error("the agent no longer waits for the host without a bound (checkout_within=0)")
	}

	for _, key := range []string{"jit-config", "command", "cache-token", "registry-mirrors"} {
		if strings.Contains(body[begin:end], key) {
			t.Errorf("the workspace block reads %s, which is a job's", key)
		}
	}
}

// THE AGENT'S OWN remint, EXECUTED: a fresh token is asked for with a PUT carrying the
// 21600 s lifetime, and it replaces the one every later fetch sends; a service that does
// not answer leaves the old token and the agent running, since a wait must outlive it.
func TestTheAgentsRemintReplacesTheTokenOnlyWithAFreshOne(t *testing.T) {
	t.Parallel()

	body := guestAgentBody(t)

	_, rest, found := strings.Cut(body, "\nremint() {\n")
	if !found {
		t.Fatal("the agent no longer defines remint")
	}

	fn, _, found := strings.Cut(rest, "\n}\n")
	if !found {
		t.Fatal("remint has no end")
	}

	for _, tc := range []struct {
		name      string
		answers   bool
		wantToken string
	}{
		{name: "the service answers", answers: true, wantToken: "fresh-token"},
		{name: "the service does not answer", wantToken: "old-token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			bin := filepath.Join(dir, "bin")
			asked := filepath.Join(dir, "asked")

			if err := os.Mkdir(bin, 0o755); err != nil {
				t.Fatal(err)
			}

			curl := "#!/bin/bash\nprintf '%s\\n' \"$@\" >\"$ASKED\"\n" +
				"if [ \"$ANSWERS\" = 1 ]; then printf fresh-token; exit 0; fi\nexit 7\n"
			if err := forkSafeWriteFile(filepath.Join(bin, "curl"), []byte(curl), 0o755); err != nil {
				t.Fatal(err)
			}

			script := "set -euo pipefail\nMMDS=169.254.169.254\ntoken=old-token\nremint() {\n" + fn +
				"\n}\nremint\nprintf '%s' \"$token\"\n"

			answers := "0"
			if tc.answers {
				answers = "1"
			}

			cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
			cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "ASKED="+asked, "ANSWERS="+answers)

			out, err := cmd.Output()
			if err != nil {
				t.Fatalf("remint ended the agent: %v", err)
			}

			if string(out) != tc.wantToken {
				t.Errorf("after remint the token is %q, want %q", out, tc.wantToken)
			}

			raw, err := os.ReadFile(asked)
			if err != nil {
				t.Fatalf("remint never asked the service: %v", err)
			}

			args := strings.Split(strings.TrimSpace(string(raw)), "\n")
			for _, want := range []string{"PUT", "http://169.254.169.254/latest/api/token",
				"X-metadata-token-ttl-seconds: 21600"} {
				if !slices.Contains(args, want) {
					t.Errorf("remint asked curl %q, which lacks %q", args, want)
				}
			}
		})
	}
}

// THE BROWSER ENGINE STARTS ONLY WHEN THE HOST ASKS (#1021): guest-browser=1 starts its
// unit without waiting on it, anything else, an absent key or one that could not be read
// starts nothing, a guest without billet asks nothing, and an engine that does not start
// leaves the workspace's branch to finish. The block is executed against a fetch and a
// systemctl that record what they were asked.
func TestTheWorkspaceAgentStartsTheBrowserOnlyWhenAsked(t *testing.T) {
	t.Parallel()

	block := agentBlock(t, "BILLET_GUEST_BROWSER_START")

	for _, tc := range []struct {
		name string
		// value is what the metadata says for guest-browser, "" for no such key and "?" for
		// a read that got no answer.
		value       string
		noBillet    bool
		startFails  bool
		hardenFails bool
		want        []string
	}{
		{name: "asked", value: "1", want: []string{"fetch guest-browser", harden,
			"systemctl start --no-block billet-guest-browser.service"}},
		// CHROME'S PATH NOT TAKEN, THE ENGINE STILL STARTS: its own check refuses Chrome on
		// that path and says so, which ends the fork, rather than leave its node waiting on
		// an engine that never listens.
		{name: "a path that cannot be taken", value: "1", hardenFails: true,
			want: []string{"fetch guest-browser", harden, "systemctl start --no-block billet-guest-browser.service"}},
		{name: "not asked", want: []string{"fetch guest-browser"}},
		{name: "asked otherwise", value: "true", want: []string{"fetch guest-browser"}},
		{name: "a read that got no answer, then the answer", value: "?-1", want: []string{"fetch guest-browser",
			"remint", "fetch guest-browser", harden, "systemctl start --no-block billet-guest-browser.service"}},
		{name: "a read that got no answer, then none", value: "?-", want: []string{"fetch guest-browser",
			"remint", "fetch guest-browser"}},
		{name: "no billet in the guest", value: "1", noBillet: true},
		{name: "an engine that does not start", value: "1", startFails: true,
			want: []string{"fetch guest-browser", harden, "systemctl start --no-block billet-guest-browser.service"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			calls := filepath.Join(dir, "calls")

			billet := filepath.Join(dir, "billet")
			if !tc.noBillet {
				// THE GUEST'S BILLET RECORDS WHAT IT WAS ASKED, and fails its hardening where the
				// case says.
				program := "#!/bin/sh\necho \"billet $*\" >>\"$CALLS\"\nexit \"$HARDEN\"\n"
				if err := forkSafeWriteFile(billet, []byte(program), 0o755); err != nil {
					t.Fatal(err)
				}
			}

			// systemctl IS A FUNCTION, so no program the test writes is run while others fork.
			script := `set -euo pipefail
log() { echo "billet-agent: $*" >&2; }
systemctl() {
	echo "systemctl $*" >>"$CALLS"
	return "$START"
}
remint() {
	echo remint >>"$CALLS"
	: >"$REMINTED"
}
sleep() { :; }
fetch() {
	echo "fetch $1" >>"$CALLS"
	[ "$1" = guest-browser ] || return 3
	local value=$VALUE
	case "$value" in
	'?-'*)
		# REFUSED UNTIL A FRESH TOKEN IS ASKED FOR, then what follows.
		[ -e "$REMINTED" ] || return 1
		value=${value#'?-'}
		;;
	esac
	[ -n "$value" ] || return 3
	printf '%s' "$value"
}
` + block + `
start_browser_engine
echo after >>"$CALLS"
`

			cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
			cmd.Env = append(os.Environ(), "CALLS="+calls, "VALUE="+tc.value, "REMINTED="+filepath.Join(dir, "reminted"),
				"GUEST_BILLET="+billet, "START="+map[bool]string{false: "0", true: "1"}[tc.startFails],
				"HARDEN="+map[bool]string{false: "0", true: "1"}[tc.hardenFails])

			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("the block failed the workspace's branch: %v\n%s", err, out)
			}

			raw, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}

			got := strings.Split(strings.TrimSpace(string(raw)), "\n")
			if want := append(slices.Clone(tc.want), "after"); !slices.Equal(got, want) {
				t.Errorf("the block asked %v, want %v", got, want)
			}
		})
	}
}

// THE ENGINE STARTS ONLY IN A WORKSPACE'S BRANCH, after its checkout is mounted and before
// the branch ends, and in a browser session's (#1022): never in a job's guest, and never
// for a fork whose checkout failed. The start is one function, called from those two
// places and no other.
func TestTheBrowserStartsOnlyInAWorkspaceAfterItsCheckoutOrInABrowserSession(t *testing.T) {
	t.Parallel()

	workspace := agentBlock(t, "BILLET_AGENT_WORKSPACE")

	raw, err := os.ReadFile("build-guest-image.sh")
	if err != nil {
		t.Fatal(err)
	}

	if n := strings.Count(string(raw), "systemctl start --no-block billet-guest-browser.service"); n != 1 {
		t.Fatalf("the build starts the browser engine %d times, want once", n)
	}

	if n := strings.Count(string(raw), "\tstart_browser_engine\n"); n != 2 {
		t.Fatalf("the agent calls start_browser_engine %d times, want twice: a workspace's and a browser's", n)
	}

	branch := strings.Index(workspace, `[ "$workload" = workspace ]; then`)
	mounted := strings.Index(workspace, "if ! mount_checkout; then")
	started := strings.LastIndex(workspace, "start_browser_engine\n")
	terminal := strings.Index(workspace, "guest_attach=$(fetch guest-attach")
	ended := strings.LastIndex(workspace, "exit 0")

	// AND BEFORE THE TERMINAL, the first thing of the owner's a workspace runs: Chrome's
	// path is taken, and waited for, before any account but root's can have it (#1022).
	if branch < 0 || mounted < branch || started < mounted || terminal < started || ended < started {
		t.Errorf("the engine is started at %d of the workspace's branch (%d), want after its checkout (%d), "+
			"before its terminal (%d) and before it ends (%d)", started, branch, mounted, terminal, ended)
	}

	// THE HARDENING RUNS BEFORE THE ENGINE'S UNIT, waited for, and stops it.
	engine := agentBlock(t, "BILLET_GUEST_BROWSER_START")
	hardened := strings.Index(engine, `guest browser harden; then`)
	unit := strings.Index(engine, "systemctl start --no-block billet-guest-browser.service")

	if hardened < 0 || unit < hardened || !strings.Contains(engine, "if ! \"${GUEST_BILLET:-/usr/libexec/billet/billet}\" "+
		"guest browser harden; then") || strings.Contains(engine, "--no-block billet-guest-browser.service &") {
		t.Errorf("Chrome's path is not taken, and waited for, before the engine starts:\n%s", engine)
	}

	browser := agentBlock(t, "BILLET_AGENT_BROWSER")
	if !strings.Contains(browser, `[ "$workload" = browser ]; then`) ||
		!strings.Contains(browser, "start_browser_engine\nexit 0") {
		t.Errorf("the browser session's branch does not start the engine and end:\n%s", browser)
	}
}

// harden is what the agent asks the guest's billet before it starts the engine.
const harden = "billet guest browser harden"

// A BROWSER SESSION'S BRANCH, EXECUTED (#1022): a guest the host says is a browser session
// starts its engine and ends there, reading nothing of a job's or a workspace's, taking no
// checkout and serving no terminal; any other workload passes it by.
func TestABrowserSessionsBranchStartsItsEngineAndNothingElse(t *testing.T) {
	t.Parallel()

	block := agentBlock(t, "BILLET_AGENT_BROWSER")

	for _, tc := range []struct {
		name     string
		workload string
		read     int
		want     []string
	}{
		{name: "a browser session", workload: "browser", want: []string{"start_browser_engine", "exit"}},
		{name: "a workspace", workload: "workspace", want: []string{"after"}},
		{name: "a job", read: 3, want: []string{"after"}},
		{name: "a browser whose workload was not read", workload: "browser", read: 1, want: []string{"after"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			calls := filepath.Join(dir, "calls")

			// EVERYTHING THE BRANCH COULD REACH IS A FUNCTION THAT RECORDS IT, so a call it
			// should not make is seen.
			script := `set -euo pipefail
start_browser_engine() { echo start_browser_engine >>"$CALLS"; }
receive_deliveries() { echo receive_deliveries >>"$CALLS"; }
mount_checkout() { echo mount_checkout >>"$CALLS"; }
fetch() { echo "fetch $1" >>"$CALLS"; return 3; }
systemctl() { echo "systemctl $*" >>"$CALLS"; }
trap 'echo exit >>"$CALLS"' EXIT
workload=$WORKLOAD
workload_read=$READ
` + block + `
trap - EXIT
echo after >>"$CALLS"
`

			cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
			cmd.Env = append(os.Environ(), "CALLS="+calls, "WORKLOAD="+tc.workload, "READ="+strconv.Itoa(tc.read))

			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("the branch failed: %v\n%s", err, out)
			}

			raw, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}

			if got := strings.Split(strings.TrimSpace(string(raw)), "\n"); !slices.Equal(got, tc.want) {
				t.Errorf("the branch did %v, want %v", got, tc.want)
			}
		})
	}
}

// A WORKSPACE'S TERMINAL STARTS ONLY WHEN THE HOST ASKS, AND IN ITS CHECKOUT (#511):
// guest-attach=1 points the unit's link at the mounted checkout and starts the unit
// without waiting on it; anything else, an absent key, one that could not be read, a guest
// without billet or a branch with no checkout mounted starts nothing; and a terminal that
// does not start leaves the workspace's branch to finish. The block is executed against a
// fetch and a systemctl that record what they were asked.
func TestTheWorkspaceAgentStartsItsTerminalOnlyWhenAsked(t *testing.T) {
	t.Parallel()

	block := agentBlock(t, "BILLET_GUEST_WORKSPACE_ATTACH_START")

	for _, tc := range []struct {
		name string
		// value is what the metadata says for guest-attach, "" for no such key and "?" for
		// a read that got no answer.
		value      string
		noBillet   bool
		noCheckout bool
		startFails bool
		// occupied is a directory already at the link's path.
		occupied bool
		want     []string
		linked   bool
	}{
		{name: "asked", value: "1", linked: true,
			want: []string{"fetch guest-attach", "systemctl start --no-block billet-guest-attach-workspace.service"}},
		{name: "not asked", want: []string{"fetch guest-attach"}},
		{name: "asked otherwise", value: "true", want: []string{"fetch guest-attach"}},
		{name: "a read that got no answer, then the answer", value: "?-1", linked: true, want: []string{
			"fetch guest-attach", "remint", "fetch guest-attach",
			"systemctl start --no-block billet-guest-attach-workspace.service"}},
		{name: "a read that got no answer, then none", value: "?-", want: []string{"fetch guest-attach",
			"remint", "fetch guest-attach"}},
		{name: "no billet in the guest", value: "1", noBillet: true},
		{name: "no checkout mounted", value: "1", noCheckout: true},
		{name: "a directory where the link goes", value: "1", occupied: true, want: []string{"fetch guest-attach"}},
		{name: "a terminal that does not start", value: "1", startFails: true, linked: true,
			want: []string{"fetch guest-attach", "systemctl start --no-block billet-guest-attach-workspace.service"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			calls := filepath.Join(dir, "calls")
			checkout := filepath.Join(dir, "work", "acme", "web")
			link := filepath.Join(dir, "run", "billet", "checkout")

			if err := os.MkdirAll(checkout, 0o755); err != nil {
				t.Fatal(err)
			}

			billet := filepath.Join(dir, "billet")
			if !tc.noBillet {
				if err := forkSafeWriteFile(billet, []byte("#!/bin/sh\n"), 0o755); err != nil {
					t.Fatal(err)
				}
			}

			mounted := checkout
			if tc.noCheckout {
				mounted = ""
			}

			if tc.occupied {
				if err := os.MkdirAll(link, 0o755); err != nil {
					t.Fatal(err)
				}
			}

			// systemctl IS A FUNCTION, so no program the test writes is run while others fork.
			script := `set -euo pipefail
log() { echo "billet-agent: $*" >&2; }
systemctl() {
	echo "systemctl $*" >>"$CALLS"
	return "$START"
}
remint() {
	echo remint >>"$CALLS"
	: >"$REMINTED"
}
sleep() { :; }
fetch() {
	echo "fetch $1" >>"$CALLS"
	[ "$1" = guest-attach ] || return 3
	local value=$VALUE
	case "$value" in
	'?-'*)
		# REFUSED UNTIL A FRESH TOKEN IS ASKED FOR, then what follows.
		[ -e "$REMINTED" ] || return 1
		value=${value#'?-'}
		;;
	esac
	[ -n "$value" ] || return 3
	printf '%s' "$value"
}
workspace_checkout=$MOUNTED
` + block + `
echo after >>"$CALLS"
`

			cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
			cmd.Env = append(os.Environ(), "CALLS="+calls, "VALUE="+tc.value, "REMINTED="+filepath.Join(dir, "reminted"),
				"GUEST_BILLET="+billet, "MOUNTED="+mounted, "BILLET_ATTACH_LINK="+link,
				"START="+map[bool]string{false: "0", true: "1"}[tc.startFails])

			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("the block failed the workspace's branch: %v\n%s", err, out)
			}

			raw, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}

			got := strings.Split(strings.TrimSpace(string(raw)), "\n")
			if want := append(slices.Clone(tc.want), "after"); !slices.Equal(got, want) {
				t.Errorf("the block asked %v, want %v", got, want)
			}

			// A DIRECTORY LEFT AS IT WAS, with no link made inside it.
			if tc.occupied {
				if entries, err := os.ReadDir(link); err != nil || len(entries) != 0 {
					t.Errorf("the directory at the link's path holds %v, %v, want it left empty", entries, err)
				}

				return
			}

			target, err := os.Readlink(link)
			switch {
			case tc.linked && (err != nil || target != checkout):
				t.Errorf("the terminal's link leads to %q (%v), want the checkout %q", target, err, checkout)
			case !tc.linked && !errors.Is(err, os.ErrNotExist):
				t.Errorf("a terminal not started left its link: %q, %v", target, err)
			}
		})
	}
}

// THE TERMINAL STARTS ONLY IN A WORKSPACE'S BRANCH, after its checkout is mounted and before
// the branch ends; mount_checkout says where it mounted it only once it has.
func TestTheWorkspaceTerminalStartsOnlyAfterItsCheckout(t *testing.T) {
	t.Parallel()

	workspace := agentBlock(t, "BILLET_AGENT_WORKSPACE")

	raw, err := os.ReadFile("build-guest-image.sh")
	if err != nil {
		t.Fatal(err)
	}

	if n := strings.Count(string(raw), "systemctl start --no-block billet-guest-attach-workspace.service"); n != 1 {
		t.Fatalf("the build starts a workspace's terminal %d times, want once", n)
	}

	mounted := strings.Index(workspace, "if ! mount_checkout; then")
	started := strings.Index(workspace, "systemctl start --no-block billet-guest-attach-workspace.service")
	ended := strings.LastIndex(workspace, "exit 0")

	if mounted < 0 || started < 0 || ended < 0 || mounted >= started || started >= ended {
		t.Errorf("the terminal is started at %d of the workspace's branch, want after its checkout (%d) and before "+
			"it ends (%d)", started, mounted, ended)
	}

	body := string(raw)
	said := strings.Index(body, `log "the checkout is mounted at $checkout_dir"`)
	set := strings.Index(body, "\tworkspace_checkout=$checkout_dir\n")

	if said < 0 || set < 0 || set < said {
		t.Error("mount_checkout does not say where it mounted the checkout once it has")
	}
}

// THE WORKSPACE'S PREVIEW URLS ARE WRITTEN AFRESH AT EVERY START, from its own metadata: a
// list of ports and origins is written to previews.json and previews.env, anything else
// nowhere, and the files a fork's snapshot carried from another workspace are removed
// whatever this one's metadata says.
func TestTheWorkspaceAgentWritesItsOwnPreviewURLs(t *testing.T) {
	t.Parallel()

	block := agentBlock(t, "BILLET_GUEST_WORKSPACE_PREVIEWS")
	ours := `[{"port":3000,"url":"https://p3000-ours.previews.example"},` +
		`{"port":8080,"url":"https://p8080-ours.previews.example:8443"}]`

	for _, tc := range []struct {
		name string
		// value is what the metadata says for previews, "" for no such key and a "?-"
		// prefix for a read that got no answer until a fresh token was asked for.
		value     string
		wantJSON  string
		wantEnv   string
		wantCalls []string
		// envMoveFails is a rename of previews.env into place that fails once previews.json
		// is in place, which takes both back.
		envMoveFails bool
	}{
		{name: "its own", value: ours, wantJSON: ours,
			wantEnv: "BILLET_PREVIEW_URL_3000=https://p3000-ours.previews.example\n" +
				"BILLET_PREVIEW_URL_8080=https://p8080-ours.previews.example:8443\n",
			wantCalls: []string{"fetch previews"}},
		{name: "none", wantCalls: []string{"fetch previews"}},
		{name: "after a fresh token", value: "?-" + ours, wantJSON: ours,
			wantEnv: "BILLET_PREVIEW_URL_3000=https://p3000-ours.previews.example\n" +
				"BILLET_PREVIEW_URL_8080=https://p8080-ours.previews.example:8443\n",
			wantCalls: []string{"fetch previews", "remint", "fetch previews"}},
		{name: "a URL with a path", value: `[{"port":3000,"url":"https://a.example/x"}]`,
			wantCalls: []string{"fetch previews"}},
		{name: "a URL a shell would expand", value: `[{"port":3000,"url":"https://$(id).example"}]`,
			wantCalls: []string{"fetch previews"}},
		{name: "a line break", value: `[{"port":3000,"url":"https://a.example\nX=1"}]`,
			wantCalls: []string{"fetch previews"}},
		{name: "port zero", value: `[{"port":0,"url":"https://a.example"}]`, wantCalls: []string{"fetch previews"}},
		{name: "a port twice", value: `[{"port":3000,"url":"https://a.example"},{"port":3000,"url":"https://b.example"}]`,
			wantCalls: []string{"fetch previews"}},
		{name: "another key", value: `[{"port":3000,"url":"https://a.example","x":1}]`,
			wantCalls: []string{"fetch previews"}},
		{name: "not a list", value: `{"port":3000}`, wantCalls: []string{"fetch previews"}},
		// JQ'S STATUS IS ITS LAST VALUE'S: a second, good value must not pass a first that failed.
		{name: "two values, the second bad", value: `[{"port":3000,"url":"https://a.example"}] ` +
			`[{"port":3000,"url":"https://$(id).example"}]`, wantCalls: []string{"fetch previews"}},
		{name: "two values", value: `[{"port":3000,"url":"https://$(id).example"}] []`,
			wantCalls: []string{"fetch previews"}},
		{name: "a line break at the end", value: `[{"port":3000,"url":"https://a.example\n"}]`,
			wantCalls: []string{"fetch previews"}},
		{name: "a port past range", value: `[{"port":3000,"url":"https://a.example:70000"}]`,
			wantCalls: []string{"fetch previews"}},
		{name: "an environment that cannot be put in place", value: ours, envMoveFails: true,
			wantCalls: []string{"fetch previews", "previews.json in place"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			calls := filepath.Join(dir, "calls")
			run := filepath.Join(dir, "run", "billet")

			// ANOTHER WORKSPACE'S FILES, as a fork restored from its snapshot holds them.
			if err := os.MkdirAll(run, 0o755); err != nil {
				t.Fatal(err)
			}

			for _, name := range []string{"previews.json", "previews.env"} {
				if err := os.WriteFile(filepath.Join(run, name), []byte("theirs"), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			script := `set -euo pipefail
log() { echo "billet-agent: $*" >&2; }
remint() {
	echo remint >>"$CALLS"
	: >"$REMINTED"
}
sleep() { :; }
mv() {
	local dest=${!#}
	if [ "$ENV_MOVE_FAILS" = 1 ] && [[ "$dest" == */previews.env ]]; then
		if [ -e "${dest%/*}/previews.json" ]; then
			echo "previews.json in place" >>"$CALLS"
		fi
		return 1
	fi
	command mv "$@"
}
fetch() {
	echo "fetch $1" >>"$CALLS"
	[ "$1" = previews ] || return 3
	local value=$VALUE
	case "$value" in
	'?-'*)
		[ -e "$REMINTED" ] || return 1
		value=${value#'?-'}
		;;
	esac
	[ -n "$value" ] || return 3
	printf '%s' "$value"
}
` + block + `
echo after >>"$CALLS"
`

			cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
			cmd.Env = append(os.Environ(), "CALLS="+calls, "VALUE="+tc.value, "REMINTED="+filepath.Join(dir, "reminted"),
				"BILLET_PREVIEWS_DIR="+run, "ENV_MOVE_FAILS="+map[bool]string{false: "0", true: "1"}[tc.envMoveFails])

			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("the block failed the workspace's branch: %v\n%s", err, out)
			}

			raw, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}

			if got, want := strings.Split(strings.TrimSpace(string(raw)), "\n"),
				append(slices.Clone(tc.wantCalls), "after"); !slices.Equal(got, want) {
				t.Errorf("the block asked %v, want %v", got, want)
			}

			for name, want := range map[string]string{"previews.json": tc.wantJSON, "previews.env": tc.wantEnv} {
				got, err := os.ReadFile(filepath.Join(run, name))

				switch {
				case want == "" && !errors.Is(err, os.ErrNotExist):
					t.Errorf("%s holds %q (%v), want none", name, got, err)
				case want != "" && strings.TrimSpace(string(got)) != strings.TrimSpace(want):
					t.Errorf("%s holds %q (%v), want %q", name, got, err, want)
				}
			}

			if leftovers, _ := filepath.Glob(filepath.Join(run, ".previews.*")); len(leftovers) != 0 { //nolint:errcheck // a bad pattern finds nothing
				t.Errorf("the block left %v", leftovers)
			}
		})
	}
}
