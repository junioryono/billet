//go:build linux

package firecracker

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/sealing"
)

// THE PROBE FOR #514's SCRATCH (nnjhfi-b0, 2026-12-03): can a jailed Firecracker write a
// suspension's memory and state onto an ext4 over a dm-crypt device whose key is held
// only in memory, and can a fresh Firecracker map that memory back and run the guest? It
// measures the capture, the seal and the open per GiB, and proves the backing file holds
// no plaintext. It names everything it makes from the sandbox's tag and removes only that.
//
// It runs only where BILLET_TEST_SUSPEND_PROBE is set, on a prepared host, in its sandbox.
func TestRealProbeSuspendScratch(t *testing.T) {
	if os.Getenv("BILLET_TEST_SUSPEND_PROBE") == "" {
		t.Skip("set BILLET_TEST_SUSPEND_PROBE=1 to probe #514's scratch on a prepared host")
	}

	env, ok := requireRealHost(t)
	if !ok {
		return
	}

	tag := os.Getenv("BILLET_TEST_SANDBOX_TAG")
	if len(tag) != 6 {
		t.Fatal("the probe names what it makes from BILLET_TEST_SANDBOX_TAG")
	}

	prefix := "s514-" + tag

	golden, err := New(selftestDeployment, env.cfg, env.disk, WithBootWait(20*time.Second))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	goldenName := provider.InstanceName(env.lease)
	const memGiB = 2

	t.Cleanup(func() {
		ctx, cancel := teardownContext(t)
		defer cancel()

		if _, err := golden.Destroy(ctx, goldenName); err != nil {
			t.Errorf("cleanup the golden build: %v", err)
		}
	})

	if _, err := golden.Launch(t.Context(), provider.Spec{
		Name: goldenName, Image: env.image, VCPU: 2, Memory: memGiB * config.GiB,
		Trust: provider.TrustTrusted, Workload: provider.WorkloadGoldenBuild,
	}); err != nil {
		t.Fatalf("Launch the golden build: %v", err)
	}

	if err := golden.awaitHold(t.Context(), goldenName); err != nil {
		t.Fatalf("the golden build did not reach its hold: %v", err)
	}

	j := golden.jailFor(goldenName)
	api := golden.apiFor(j.socket())

	var root unix.Stat_t
	if err := unix.Stat(j.rootDiskPath(), &root); err != nil {
		t.Fatalf("stat the jail's root disk node: %v", err)
	}

	uid, gid := int(root.Uid), int(root.Gid)

	pid, err := golden.vmmPID(j)
	if err != nil {
		t.Fatalf("the golden's VMM pid: %v", err)
	}

	scratchDir := filepath.Join(env.cfg.ChrootBase, prefix)
	if err := os.Mkdir(scratchDir, 0o700); err != nil {
		t.Fatalf("make the probe's own directory: %v", err)
	}

	t.Cleanup(func() {
		if err := os.Remove(scratchDir); err != nil {
			t.Errorf("remove the probe's directory: %v", err)
		}
	})

	// THE SCRATCH: a sparse file, a loop device and a crypt target over it, its key in
	// this process alone, every name the probe's own and removed by that name.
	size := int64(memGiB)<<30 + 512<<20
	file, loop, dm := makeScratch(t, scratchDir, prefix+"-a", size)

	s514run(t, "mkfs.ext4", "-q", "-F", "-E", "lazy_itable_init=0,nodiscard", dm)

	// VARIANT 1, A MOUNT MADE IN THIS PROCESS'S NAMESPACE after the VMM started, at a path
	// inside the jail whose directory the jailed account cannot write: an invisible
	// mount refuses the write rather than landing it on the host's disk.
	mnt := "s514fs"
	hostMount := filepath.Join(j.root(), mnt)

	if err := os.Mkdir(hostMount, 0o755); err != nil {
		t.Fatalf("make the mount point: %v", err)
	}

	t.Cleanup(func() {
		if err := os.Remove(hostMount); err != nil {
			t.Errorf("remove the mount point: %v", err)
		}
	})

	s514run(t, "mount", "-o", "nosuid,nodev,noexec", dm, hostMount)

	mounted := true

	t.Cleanup(func() {
		if mounted {
			// A CLEANUP RUNS ONCE THE TEST'S CONTEXT IS CANCELLED, so it asks with one that is not.
			if out, err := exec.CommandContext(context.WithoutCancel(t.Context()), "umount",
				hostMount).CombinedOutput(); err != nil {
				t.Errorf("unmount the scratch: %v: %s", err, out)
			}
		}
	})

	if err := os.Chown(hostMount, uid, gid); err != nil {
		t.Fatalf("give the scratch's root to the jailed account: %v", err)
	}

	files := snapshotFiles{State: "/" + mnt + "/state", Memory: "/" + mnt + "/memory"}

	readDir, inVMMNamespace := hostMount, false

	started := time.Now()
	captureErr := capture(t.Context(), api, files)
	captureTook := time.Since(started)
	t.Logf("variant 1 (a mount made after the VMM started): capture %v in %s", captureErr, captureTook)

	if captureErr != nil {
		// VARIANT 2, THE MOUNT MADE INSIDE THE VMM'S OWN MOUNT NAMESPACE, of a device node
		// placed in the jail as the root disk's is.
		if out, err := exec.CommandContext(t.Context(), "umount", hostMount).CombinedOutput(); err != nil {
			t.Fatalf("unmount variant 1's scratch: %v: %s", err, out)
		}

		mounted = false

		var st unix.Stat_t
		if err := unix.Stat(dm, &st); err != nil {
			t.Fatal(err)
		}

		node := filepath.Join(j.root(), "s514dev")
		if err := unix.Mknod(node, unix.S_IFBLK|0o600, int(st.Rdev)); err != nil {
			t.Fatalf("mknod the scratch into the jail: %v", err)
		}

		t.Cleanup(func() {
			if err := os.Remove(node); err != nil {
				t.Errorf("remove the scratch's node: %v", err)
			}
		})

		// THE JAIL HOLDS NO mount OR chown TO EXEC, so the mount is made from a thread of this
		// process that joins the VMM's mount namespace and is never handed back.
		if err := mountInNamespace(pid, "/s514dev", "/"+mnt, uid, gid); err != nil {
			t.Fatalf("mount the scratch inside the VMM's namespace: %v", err)
		}

		// THE FAILED CAPTURE LEFT IT PAUSED: resumed, so the next capture pauses it itself.
		if err := api.patch(t.Context(), "/vm", map[string]string{"state": stateResumed}); err != nil {
			t.Logf("resume before variant 2: %v", err)
		}

		started = time.Now()
		captureErr = capture(t.Context(), api, files)
		captureTook = time.Since(started)
		t.Logf("variant 2 (mounted inside the VMM's namespace): capture %v in %s", captureErr, captureTook)

		if captureErr != nil {
			t.Fatalf("neither variant captured: %v", captureErr)
		}

		// READ THROUGH THE VMM'S OWN VIEW while it lives: its namespace holds the mount
		// read-write, so the host mounts it only once the VMM has ended.
		readDir = fmt.Sprintf("/proc/%d/root/%s", pid, mnt)
		inVMMNamespace = true
	}

	t.Logf("captured a %d GiB guest into the scratch in %s (%.2f s/GiB)", memGiB, captureTook,
		captureTook.Seconds()/memGiB)

	memory := filepath.Join(readDir, "memory")
	state := filepath.Join(readDir, "state")

	// THE POSITIVE CONTROL AND THE PROOF: the kernel's banner is in the plaintext memory,
	// and nowhere in the backing file.
	marker := []byte("Linux version")
	if !fileHolds(t, memory, marker) {
		t.Fatal("the captured memory does not hold the kernel's banner; the scan proves nothing")
	}

	s514run(t, "sync")

	if fileHolds(t, file, marker) {
		t.Error("THE BACKING FILE HOLDS PLAINTEXT: the kernel's banner is in it")
	} else {
		t.Log("the backing file holds no plaintext banner")
	}

	// THE SEAL AND THE OPEN, per GiB, through the sealing the node will use.
	measureSealing(t, memory, scratchDir, prefix, memGiB)

	// THE RESTORE: the captured VMM ended (proved, by pidfd), its jail and devices kept;
	// a fresh Firecracker chrooted there loads the scratch's files and must run.
	killProved(t, golden, j, pid)

	// THE VMM'S NAMESPACE GOES WITH IT, and its mount with that: the host mounts the
	// scratch for the restore once the device is free.
	if inVMMNamespace {
		deadline := time.Now().Add(20 * time.Second)

		for {
			out, err := exec.CommandContext(t.Context(), "mount", "-o", "nosuid,nodev,noexec", dm,
				hostMount).CombinedOutput()
			if err == nil {
				mounted = true

				break
			}

			if time.Now().After(deadline) {
				t.Fatalf("mount the scratch on the host after the VMM ended: %v: %s", err, out)
			}

			time.Sleep(250 * time.Millisecond)
		}
	}

	restoreFrom(t, golden, j, files, memGiB)

	_ = state
	_ = loop
}

func makeScratch(t *testing.T, dir, name string, size int64) (string, string, string) {
	t.Helper()

	file := filepath.Join(dir, name+".img")

	f, err := os.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("make the sparse file: %v", err)
	}

	if err := f.Truncate(size); err != nil {
		t.Fatal(err)
	}

	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := os.Remove(file); err != nil {
			t.Errorf("remove the sparse file: %v", err)
		}
	})

	out, err := exec.CommandContext(t.Context(), "losetup", "--find", "--show", file).Output()
	if err != nil {
		t.Fatalf("losetup: %v", err)
	}

	loop := strings.TrimSpace(string(out))

	t.Cleanup(func() {
		if out, err := exec.CommandContext(context.WithoutCancel(t.Context()), "losetup", "-d",
			loop).CombinedOutput(); err != nil {
			t.Errorf("detach %s: %v: %s", loop, err, out)
		}
	})

	key := make([]byte, 64)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}

	table := fmt.Sprintf("0 %d crypt aes-xts-plain64 %s 0 %s 0\n", size/512, hex.EncodeToString(key), loop)
	clear(key)

	create := exec.CommandContext(t.Context(), "dmsetup", "create", name)
	create.Stdin = strings.NewReader(table)

	if out, err := create.CombinedOutput(); err != nil {
		t.Fatalf("dmsetup create %s: %v: %s", name, err, out)
	}

	t.Cleanup(func() {
		if out, err := exec.CommandContext(context.WithoutCancel(t.Context()), "dmsetup", "remove",
			name).CombinedOutput(); err != nil {
			t.Errorf("dmsetup remove %s: %v: %s", name, err, out)
		}
	})

	return file, loop, "/dev/mapper/" + name
}

func s514run(t *testing.T, name string, args ...string) {
	t.Helper()

	if out, err := exec.CommandContext(t.Context(), name, args...).CombinedOutput(); err != nil {
		t.Fatalf("%s %s: %v: %s", name, strings.Join(args, " "), err, out)
	}
}

// fileHolds says path holds needle, read in chunks that overlap by its length.
func fileHolds(t *testing.T, path string, needle []byte) bool {
	t.Helper()

	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer f.Close()

	buf := make([]byte, 8<<20)
	carry := 0

	for {
		n, err := f.Read(buf[carry:])
		if bytes.Contains(buf[:carry+n], needle) {
			return true
		}

		if err == io.EOF {
			return false
		}

		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}

		keep := len(needle) - 1
		if carry+n > keep {
			copy(buf, buf[carry+n-keep:carry+n])
			carry = keep
		}
	}
}

func measureSealing(t *testing.T, memory, dir, prefix string, memGiB int) {
	t.Helper()

	dek, err := sealing.NewKey()
	if err != nil {
		t.Fatal(err)
	}

	place := sealing.ValuePlace{Domain: sealing.DomainBrowserContexts, Owner: "probe", DataKeyID: prefix,
		Fields: []sealing.Field{{Name: "field", Value: "memory"}}}

	sealed := filepath.Join(dir, prefix+".sealed")

	src, err := os.Open(memory)
	if err != nil {
		t.Fatal(err)
	}

	dst, err := os.OpenFile(sealed, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := os.Remove(sealed); err != nil {
			t.Errorf("remove the sealed probe file: %v", err)
		}
	})

	started := time.Now()

	w, err := sealing.SealStream(dek, selftestDeployment, place, dst)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := io.Copy(w, src); err != nil {
		t.Fatalf("seal: %v", err)
	}

	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	if err := dst.Sync(); err != nil {
		t.Fatal(err)
	}

	sealTook := time.Since(started)

	_ = src.Close()
	_ = dst.Close()

	in, err := os.Open(sealed)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()

	started = time.Now()

	r, err := sealing.OpenStream(dek, selftestDeployment, place, in)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := io.Copy(io.Discard, r); err != nil {
		t.Fatalf("open: %v", err)
	}

	openTook := time.Since(started)

	t.Logf("sealed %d GiB in %s (%.2f s/GiB, written and fsynced), opened in %s (%.2f s/GiB)", memGiB,
		sealTook, sealTook.Seconds()/float64(memGiB), openTook, openTook.Seconds()/float64(memGiB))
}

// killProved ends the VMM the jail's pid file names, once vmmPID proves it is the jail's.
func killProved(t *testing.T, p *Provider, j jail, pid int) {
	t.Helper()

	again, err := p.vmmPID(j)
	if err != nil || again != pid {
		t.Fatalf("the VMM is not the one proved before: %d, %v", again, err)
	}

	fd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		t.Fatalf("pidfd of the VMM: %v", err)
	}
	defer unix.Close(fd)

	if err := unix.PidfdSendSignal(fd, unix.SIGKILL, nil, 0); err != nil {
		t.Fatalf("kill the VMM: %v", err)
	}

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if err := unix.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}

		time.Sleep(100 * time.Millisecond)
	}

	t.Fatal("the VMM did not end within 10 s of its SIGKILL")
}

// restoreFrom starts a fresh Firecracker chrooted into j's root, loads files, resumes it
// and checks it runs, then ends it.
func restoreFrom(t *testing.T, p *Provider, j jail, files snapshotFiles, memGiB int) {
	t.Helper()

	sock := "/s514.sock"
	// ITS OWN CLEANUP ENDS IT, which runs once the test's context is cancelled.
	cmd := exec.CommandContext(context.WithoutCancel(t.Context()), "chroot", j.root(), "/"+j.execName, "--api-sock",
		sock)
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}

	if err := cmd.Start(); err != nil {
		t.Fatalf("start the restoring firecracker: %v", err)
	}

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	t.Cleanup(func() {
		if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			t.Errorf("kill the restoring firecracker: %v", err)
		}

		<-done
		_ = os.Remove(filepath.Join(j.root(), strings.TrimPrefix(sock, "/")))
	})

	api := p.apiFor(filepath.Join(j.root(), strings.TrimPrefix(sock, "/")))

	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := api.info(t.Context()); err == nil {
			break
		}

		if time.Now().After(deadline) {
			t.Fatal("the restoring firecracker's API never answered")
		}

		time.Sleep(100 * time.Millisecond)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()

	load := map[string]any{
		"snapshot_path":  files.State,
		"mem_backend":    map[string]string{"backend_path": files.Memory, "backend_type": "File"},
		"resume_vm":      false,
		"vsock_override": map[string]string{"uds_path": "/s514v.sock"},
	}

	started := time.Now()

	if err := api.put(ctx, "/snapshot/load", load); err != nil {
		t.Fatalf("load from the scratch: %v", err)
	}

	loadTook := time.Since(started)

	if err := api.patch(ctx, "/vm", map[string]string{"state": stateResumed}); err != nil {
		t.Fatalf("resume the restored guest: %v", err)
	}

	time.Sleep(3 * time.Second)

	info, err := api.info(ctx)
	if err != nil || info.State != stateRunning {
		t.Fatalf("the restored guest reports %+v, %v; want it running", info, err)
	}

	t.Logf("RESTORED a %d GiB guest from the scratch: load %s, running 3 s later", memGiB, loadTook)

	_ = os.Remove(filepath.Join(j.root(), "s514v.sock"))
}

// mountInNamespace mounts device on target, both paths inside the mount namespace of
// pid, and gives target's root to uid and gid. Its thread joins that namespace and is
// never unlocked, so it ends with its goroutine and nothing else runs in it.
func mountInNamespace(pid int, device, target string, uid, gid int) error {
	errs := make(chan error, 1)

	go func() {
		runtime.LockOSThread()

		errs <- func() error {
			if err := unix.Unshare(unix.CLONE_FS); err != nil {
				return fmt.Errorf("unshare the thread's filesystem attributes: %w", err)
			}

			fd, err := unix.Open(fmt.Sprintf("/proc/%d/ns/mnt", pid), unix.O_RDONLY|unix.O_CLOEXEC, 0)
			if err != nil {
				return fmt.Errorf("open the VMM's mount namespace: %w", err)
			}
			defer unix.Close(fd)

			if err := unix.Setns(fd, unix.CLONE_NEWNS); err != nil {
				return fmt.Errorf("join the VMM's mount namespace: %w", err)
			}

			if err := unix.Mount(device, target, "ext4", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, ""); err != nil {
				return fmt.Errorf("mount %s on %s: %w", device, target, err)
			}

			return unix.Chown(target, uid, gid)
		}()
	}()

	return <-errs
}
