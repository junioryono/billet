package images

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/provider/docker"
)

// hostContainerTools is containerTools on this host: mount(8), tar and the docker CLI.
//
// THE CLI, as the docker provider uses it, so what a pull does is what an operator can
// reproduce by hand, and billet links no container client.
type hostContainerTools struct {
	docker string
}

// toolWaitDelay bounds how long a cancelled command's pipes may hold its Wait, because
// a process the command started can keep them open after it is killed.
const toolWaitDelay = 10 * time.Second

// maxToolStderr is how much of a host tool's own diagnostics an error carries.
const maxToolStderr = 2 << 10

// imageIDPattern is what `docker import` answers.
var imageIDPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// errOutputTooLarge is a command whose output passed the bound its caller set.
var errOutputTooLarge = errors.New("the command wrote more than billet reads")

func (h hostContainerTools) command(ctx context.Context, name string, args ...string) *exec.Cmd {
	// #nosec G204 -- every argument is built here from billet's own values: paths it
	// made, the image's environment it parsed and checked, and fixed flags. No shell.
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = toolWaitDelay

	return cmd
}

// run runs one command and returns at most limit bytes of its standard output (0 is
// unbounded only when discard is set). quoteStderr says whether its diagnostics may
// be quoted in an error: never for a container's own process, whose stderr docker
// relays and the image wrote.
func (h hostContainerTools) run(cmd *exec.Cmd, limit int64, quoteStderr bool) ([]byte, error) {
	var stdout boundedBuffer

	stdout.limit = limit

	var stderr boundedBuffer

	stderr.limit = maxToolStderr
	stderr.truncate = true

	if limit == 0 {
		cmd.Stdout = io.Discard
	} else {
		cmd.Stdout = &stdout
	}

	cmd.Stderr = &stderr

	err := cmd.Run()
	if stdout.over {
		return nil, fmt.Errorf("%s: %w", cmd.Args[0], errOutputTooLarge)
	}

	if err != nil {
		if quoteStderr {
			return stdout.Bytes(), fmt.Errorf("%s %s: %w: %s", cmd.Args[0], firstArg(cmd.Args), err,
				strings.TrimSpace(stderr.String()))
		}

		return stdout.Bytes(), fmt.Errorf("%s %s: %w", cmd.Args[0], firstArg(cmd.Args), err)
	}

	return stdout.Bytes(), nil
}

func firstArg(args []string) string {
	if len(args) > 1 {
		return args[1]
	}

	return ""
}

func (h hostContainerTools) MountReadOnly(ctx context.Context, raw, dir string) error {
	// noload: a read-only mount of ext4 still replays a journal otherwise, which writes.
	_, err := h.run(h.command(ctx, "mount", "-t", "ext4", "-o", "loop,ro,noload", raw, dir), 0, true)

	return err
}

func (h hostContainerTools) Unmount(ctx context.Context, dir string) error {
	// THE LOOP DEVICE GOES WITH IT: mount(8) sets autoclear on a device it attached.
	_, err := h.run(h.command(ctx, "umount", dir), 0, true)

	// NOTHING MOUNTED IS NOTHING TO UNDO, which a mount that failed before it mounted
	// leaves; umount(8) says so in these words.
	if err != nil && strings.Contains(err.Error(), "not mounted") {
		return nil
	}

	return err
}

func (h hostContainerTools) Import(ctx context.Context, root string, excludes, changes []string,
	tag string,
) (string, error) {
	args := make([]string, 0, 8+len(excludes))
	args = append(args, "--create", "--file=-", "--numeric-owner", "--one-file-system",
		"--xattrs", "--xattrs-include=security.capability", "--directory="+root)

	for _, e := range excludes {
		args = append(args, "--exclude="+e)
	}

	args = append(args, ".")

	// THE TAR'S DIAGNOSTICS MAY BE QUOTED: they name files of billet's own signed image.
	return h.pipeIntoImport(ctx, h.command(ctx, "tar", args...), changes, tag, true)
}

func (h hostContainerTools) ExportImport(ctx context.Context, container string, changes []string,
	tag string,
) (string, error) {
	// NOT QUOTED: the archive is of a container a vendor's installer wrote, and its
	// diagnostics name what that installer made.
	return h.pipeIntoImport(ctx, h.command(ctx, h.docker, "export", container), changes, tag, false)
}

// pipeIntoImport runs producer's archive into `docker import`.
//
// BOTH STATUSES ARE VERDICTS. An archive cut short is a valid tar to docker, which
// imports what it got, so an import that succeeded beside a producer that failed is an
// image of part of the filesystem: it is removed again and the pull refused.
func (h hostContainerTools) pipeIntoImport(ctx context.Context, producer *exec.Cmd, changes []string,
	tag string, quoteStderr bool,
) (string, error) {
	args := make([]string, 0, 3+2*len(changes))
	args = append(args, "import")

	for _, c := range changes {
		args = append(args, "--change", c)
	}

	args = append(args, "-", tag)

	consumer := h.command(ctx, h.docker, args...)

	r, w, err := os.Pipe()
	if err != nil {
		return "", fmt.Errorf("make the pipe into docker import: %w", err)
	}

	producer.Stdout = w
	consumer.Stdin = r

	var producerErr boundedBuffer

	producerErr.limit = maxToolStderr
	producerErr.truncate = true
	producer.Stderr = &producerErr

	var stdout, stderr boundedBuffer

	stdout.limit = 4 << 10
	stderr.limit = maxToolStderr
	stderr.truncate = true
	consumer.Stdout = &stdout
	consumer.Stderr = &stderr

	if err := consumer.Start(); err != nil {
		_ = r.Close()
		_ = w.Close()

		return "", fmt.Errorf("start docker import: %w", err)
	}

	startErr := producer.Start()

	// THE PARENT'S ENDS GO, so the consumer sees the end of the archive when the
	// producer exits, and the producer a broken pipe if the consumer does.
	_ = w.Close()
	_ = r.Close()

	quoted := func(b *boundedBuffer) string {
		if !quoteStderr {
			return "its diagnostics are not quoted"
		}

		return strings.TrimSpace(b.String())
	}

	var prodErr error
	if startErr != nil {
		prodErr = fmt.Errorf("start %s: %w", producer.Args[0], startErr)
	} else if err := producer.Wait(); err != nil {
		prodErr = fmt.Errorf("%s: %w: %s", producer.Args[0], err, quoted(&producerErr))
	}

	consErr := consumer.Wait()
	if consErr != nil {
		consErr = fmt.Errorf("docker import: %w: %s", consErr, quoted(&stderr))
	}

	if stdout.over {
		consErr = errors.Join(consErr, fmt.Errorf("docker import: %w", errOutputTooLarge))
	}

	id := strings.TrimSpace(stdout.String())

	if prodErr != nil || consErr != nil {
		// WHATEVER THE IMPORT MADE OF A PART IS REMOVED, by the tag it was given, even
		// when docker failed: the daemon may have committed the image before the CLI
		// could say so. An image that was never made is proof enough.
		if gone, rmErr := h.RemoveImage(context.WithoutCancel(ctx), tag); rmErr != nil || !gone {
			prodErr = errors.Join(prodErr, fmt.Errorf("and whatever docker imported as %s was not "+
				"removed: %w", tag, rmErr))
		}

		return "", errors.Join(prodErr, consErr)
	}

	if !imageIDPattern.MatchString(id) {
		_, rmErr := h.RemoveImage(context.WithoutCancel(ctx), tag)

		return "", errors.Join(errors.New("docker import did not answer with an image id"), rmErr)
	}

	return id, nil
}

func (h hostContainerTools) Inspect(ctx context.Context, id string) (imageConfig, error) {
	out, err := h.run(h.command(ctx, h.docker, "image", "inspect", "--format", "{{json .Config}}", id),
		1<<20, true)
	if err != nil {
		return imageConfig{}, err
	}

	var cfg imageConfig
	if err := json.Unmarshal(out, &cfg); err != nil {
		return imageConfig{}, fmt.Errorf("docker image inspect answered something that is not an "+
			"image's configuration: %w", err)
	}

	return cfg, nil
}

func (h hostContainerTools) Run(ctx context.Context, args []string, limit int64) ([]byte, error) {
	return h.run(h.command(ctx, h.docker, append([]string{"run"}, args...)...), limit, false)
}

func (h hostContainerTools) CopyOut(ctx context.Context, container, path string, limit int64) ([]byte, error) {
	return h.run(h.command(ctx, h.docker, "cp", container+":"+path, "-"), limit, true)
}

func (h hostContainerTools) RemoveContainer(ctx context.Context, name string) (bool, error) {
	_, err := h.run(h.command(ctx, h.docker, "rm", "--force", "--volumes", name), 0, true)
	if err == nil || docker.ContainerGone(err) {
		return true, nil
	}

	return false, err
}

func (h hostContainerTools) RemoveImage(ctx context.Context, ref string) (bool, error) {
	// NEVER --force: docker refuses an image a container still uses, which is the
	// answer a reap wants.
	_, err := h.run(h.command(ctx, h.docker, "image", "rm", ref), 0, true)
	if err == nil || imageGone(err) {
		return true, nil
	}

	return false, err
}

// imageGone reports whether a removal failed because there was no such image, in
// docker's and podman's phrasings; anything else is not proof of absence.
func imageGone(err error) bool {
	msg := strings.ToLower(err.Error())

	for _, phrase := range []string{"no such image", "image not known"} {
		if strings.Contains(msg, phrase) {
			return true
		}
	}

	return false
}

func (h hostContainerTools) ImagesLabelled(ctx context.Context, label, value string) ([]string, error) {
	out, err := h.run(h.command(ctx, h.docker, "image", "ls", "--all", "--no-trunc", "--filter",
		"label="+label+"="+value, "--format", "{{.ID}}"), 1<<20, true)
	if err != nil {
		return nil, err
	}

	var ids []string

	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" {
			continue
		}

		// AN ANSWER THAT IS NOT AN ID IS NOT ONE BILLET CAN ACT ON, and a short list
		// read as complete would leave an image the sweep should have taken.
		if !imageIDPattern.MatchString(line) {
			return nil, errors.New("docker image ls answered a line that is not an image id")
		}

		if !slices.Contains(ids, line) {
			ids = append(ids, line)
		}
	}

	return ids, nil
}

func (h hostContainerTools) ContainersLabelled(ctx context.Context, label, value string) ([]string, error) {
	out, err := h.run(h.command(ctx, h.docker, "ps", "--all", "--filter", "label="+label+"="+value,
		"--format", "{{.Names}}"), 1<<20, true)
	if err != nil {
		return nil, err
	}

	var names []string

	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line != "" {
			names = append(names, line)
		}
	}

	return names, nil
}

// boundedBuffer keeps at most limit bytes. Past it, a truncating buffer keeps the
// first limit bytes and drops the rest; any other marks itself over, which its
// reader treats as a failure, never as a shorter answer.
//
// THE BUFFER IS A FIELD, NOT EMBEDDED: an embedded bytes.Buffer brings its ReadFrom,
// which io.Copy (and so exec) prefers to Write, and which reads without a bound.
type boundedBuffer struct {
	buf bytes.Buffer

	limit    int64
	truncate bool
	over     bool
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	room := b.limit - int64(b.buf.Len())
	if int64(len(p)) > room {
		if !b.truncate {
			b.over = true
		}

		if room > 0 {
			b.buf.Write(p[:room])
		}

		return len(p), nil
	}

	return b.buf.Write(p)
}

func (b *boundedBuffer) String() string { return b.buf.String() }

func (b *boundedBuffer) Bytes() []byte { return b.buf.Bytes() }
