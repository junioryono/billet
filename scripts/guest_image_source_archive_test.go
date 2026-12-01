package scripts_test

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// sourceServer stands in for Launchpad, the PostgreSQL archive, Adoptium's
// releases and kernel.org at once: it serves each file at its path, answers 404
// for anything else, and records what was asked for. A held path sends its length
// and its first bytes and then nothing more, as a stalled transfer does; a silent
// one answers nothing at all to its first requests; a cut one declares its whole
// length to its first requests and ends after the bytes it is cut at.
type sourceServer struct {
	*httptest.Server

	mu     sync.Mutex
	files  map[string]string
	asked  []string
	held   map[string]int
	silent map[string]int
	cut    map[string][2]int
	broken map[string]int
	// once answers a path's next request with a status and a body of its own, each
	// framed exactly.
	once map[string]onceAnswer
	// late answers a path's next request after a wait.
	late map[string]time.Duration
	// slow sends a path's body in two halves, a pause between them.
	slow map[string]time.Duration
}

type onceAnswer struct {
	status int
	body   string
	// held declares the body's length and sends none of it, holding the answer open.
	held bool
	// again is how many more requests are answered the same way after this one.
	again int
}

func newSourceServer(t *testing.T) *sourceServer {
	t.Helper()

	s := &sourceServer{files: map[string]string{}, held: map[string]int{}, silent: map[string]int{}, cut: map[string][2]int{}, broken: map[string]int{}, once: map[string]onceAnswer{}, late: map[string]time.Duration{}, slow: map[string]time.Duration{}}
	// RELEASED BEFORE THE SERVER CLOSES, which waits for every handler.
	release := make(chan struct{})
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.asked = append(s.asked, r.URL.Path)
		body, ok := s.files[r.URL.Path]
		sent, held := s.held[r.URL.Path]
		quiet := s.silent[r.URL.Path] > 0
		if quiet {
			s.silent[r.URL.Path]--
		}
		first, answered := s.once[r.URL.Path]
		delete(s.once, r.URL.Path)
		if answered && first.again > 0 {
			s.once[r.URL.Path] = onceAnswer{status: first.status, body: first.body, held: first.held, again: first.again - 1}
		}
		wait := s.late[r.URL.Path]
		delete(s.late, r.URL.Path)
		pause := s.slow[r.URL.Path]
		broken := s.broken[r.URL.Path] > 0
		if broken {
			s.broken[r.URL.Path]--
		}
		cut, short := s.cut[r.URL.Path]
		if short {
			cut[0]--
			if cut[0] <= 0 {
				delete(s.cut, r.URL.Path)
			} else {
				s.cut[r.URL.Path] = cut
			}
		}
		s.mu.Unlock()
		if wait > 0 {
			select {
			case <-time.After(wait):
			case <-r.Context().Done():
				return
			}
		}
		if quiet {
			select {
			case <-r.Context().Done():
			case <-release:
			}

			return
		}
		if !ok {
			http.NotFound(w, r)

			return
		}
		if answered {
			w.Header().Set("Content-Length", strconv.Itoa(len(first.body)))
			w.WriteHeader(first.status)
			if !first.held {
				fmt.Fprint(w, first.body)

				return
			}
			if err := http.NewResponseController(w).Flush(); err != nil {
				return
			}
			select {
			case <-r.Context().Done():
			case <-release:
			}

			return
		}
		if short {
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			fmt.Fprint(w, body[:cut[1]])

			return
		}
		// A CHUNKED ANSWER THAT ENDS INSIDE ITS FIRST CHUNK, which no Go handler can
		// write through the ResponseWriter, so the connection is taken and written raw.
		if broken {
			conn, buf, err := http.NewResponseController(w).Hijack()
			if err != nil {
				return
			}
			defer conn.Close()
			fmt.Fprint(buf, "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n40\r\nhalf")
			_ = buf.Flush()

			return
		}
		if held {
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			fmt.Fprint(w, body[:sent])
			if err := http.NewResponseController(w).Flush(); err != nil {
				return
			}
			select {
			case <-r.Context().Done():
			case <-release:
			}

			return
		}
		if pause > 0 {
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			fmt.Fprint(w, body[:len(body)/2])
			if err := http.NewResponseController(w).Flush(); err != nil {
				return
			}
			select {
			case <-time.After(pause):
			case <-r.Context().Done():
				return
			}
			fmt.Fprint(w, body[len(body)/2:])

			return
		}
		fmt.Fprint(w, body)
	}))
	t.Cleanup(s.Close)
	t.Cleanup(func() { close(release) })

	return s
}

// hold makes PATH a transfer that stalls after its first SENT bytes.
func (s *sourceServer) hold(path string, sent int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.held[path] = sent
}

// shorten makes PATH end after its first AT bytes in its next N answers, each
// declaring the whole length.
func (s *sourceServer) shorten(path string, n, at int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cut[path] = [2]int{n, at}
}

// breakChunks makes PATH's next N answers chunked and ended inside their first chunk.
func (s *sourceServer) breakChunks(path string, n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.broken[path] = n
}

// answerOnce makes PATH's next answer STATUS with BODY, its length declared exactly.
func (s *sourceServer) answerOnce(path string, status int, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.once[path] = onceAnswer{status: status, body: body}
}

// answerTimes makes PATH's next N answers STATUS with BODY.
func (s *sourceServer) answerTimes(path string, status int, body string, n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.once[path] = onceAnswer{status: status, body: body, again: n - 1}
}

// answerOnceHeld makes PATH's next answer STATUS, declaring BODY's length and
// sending none of it until the client goes.
func (s *sourceServer) answerOnceHeld(path string, status int, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.once[path] = onceAnswer{status: status, body: body, held: true}
}

// timesAsked is how many times PATH was asked for.
func (s *sourceServer) timesAsked(path string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, p := range s.asked {
		if p == path {
			n++
		}
	}

	return n
}

// trickle makes PATH's body come in two halves, PAUSE between them.
func (s *sourceServer) trickle(path string, pause time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.slow[path] = pause
}

// delay makes PATH's next answer come after WAIT.
func (s *sourceServer) delay(path string, wait time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.late[path] = wait
}

// quiet makes PATH answer nothing to its next N requests.
func (s *sourceServer) quiet(path string, n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.silent[path] = n
}

func digest(body string) string {
	sum := sha256.Sum256([]byte(body))

	return hex.EncodeToString(sum[:])
}

// debianSource serves a source package at DIR: a .dsc naming FILES (name to
// body) under Checksums-Sha256, and each file.
func (s *sourceServer) debianSource(dir, dsc string, files map[string]string) {
	var b strings.Builder
	b.WriteString("Format: 3.0 (quilt)\nChecksums-Sha256:\n")
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		fmt.Fprintf(&b, " %s %d %s\n", digest(files[name]), len(files[name]), name)
	}
	// THE SAME FILES IN Files, as every .dsc has them, by their MD5.
	b.WriteString("Files:\n")
	for _, name := range names {
		fmt.Fprintf(&b, " %x %d %s\n", md5.Sum([]byte(files[name])), len(files[name]), name)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.files[dir+dsc] = b.String()
	for name, body := range files {
		s.files[dir+name] = body
	}
}

// serve and forget change what the server holds UNDER ITS LOCK. The handler reads
// files on the goroutine httptest serves the fetcher's request on, and the only
// thing between a test's write and that read is a socket, which the race detector
// does not count as an ordering: an unlocked write raced the read (CI run
// 42131056084).
func (s *sourceServer) serve(path, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.files[path] = body
}

func (s *sourceServer) forget(path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.files, path)
}

func (s *sourceServer) requested(path string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.asked {
		if strings.Contains(p, path) {
			return true
		}
	}

	return false
}

const sourcesHeader = "package\tarchitecture\tversion\tsource\tsource_version\torigin\tlicense\n"

// sourceFixture is a manifest, a server holding every source it needs, and the
// pin and review files the fetcher reads.
type sourceFixture struct {
	srv      *sourceServer
	manifest string
	pin      string
	reviewed string
	config   string
}

func newSourceFixture(t *testing.T) *sourceFixture {
	t.Helper()

	srv := newSourceServer(t)
	srv.debianSource("/ubuntu/+archive/primary/+sourcefiles/hello/2.10-3/", "hello_2.10-3.dsc", map[string]string{
		"hello_2.10.orig.tar.gz":     "hello upstream",
		"hello_2.10-3.debian.tar.xz": "hello packaging",
	})
	srv.debianSource("/ubuntu/+archive/primary/+sourcefiles/mystery/1.0-1/", "mystery_1.0-1.dsc", map[string]string{
		"mystery_1.0.orig.tar.gz": "mystery upstream",
	})
	srv.debianSource("/ubuntu/+archive/primary/+sourcefiles/foo/1:2.0-1/", "foo_2.0-1.dsc", map[string]string{
		"foo_2.0.orig.tar.gz": "foo under epoch 1",
	})
	srv.debianSource("/ubuntu/+archive/primary/+sourcefiles/foo/2:2.0-1/", "foo_2.0-1.dsc", map[string]string{
		"foo_2.0.orig.tar.gz": "foo under epoch 2",
	})
	srv.debianSource("/~git-core/+archive/ubuntu/ppa/+sourcefiles/git/1:2.55.0-0ppa1~ubuntu24.04.2/",
		"git_2.55.0-0ppa1~ubuntu24.04.2.dsc", map[string]string{
			"git_2.55.0.orig.tar.xz":                       "git upstream",
			"git_2.55.0-0ppa1~ubuntu24.04.2.debian.tar.xz": "git packaging",
		})
	srv.debianSource("/pool/main/p/postgresql-common/", "postgresql-common_293.pgdg24.04+1.dsc", map[string]string{
		"postgresql-common_293.pgdg24.04+1.tar.xz": "postgresql-common",
	})
	srv.debianSource("/pool/main/libp/libpgfoo/", "libpgfoo_1.2-1.pgdg24.04+1.dsc", map[string]string{
		"libpgfoo_1.2-1.pgdg24.04+1.tar.xz": "libpgfoo",
	})
	for path, body := range map[string]string{
		"/adoptium/temurin21-binaries/releases/download/jdk-21.0.12.1+1/OpenJDK21U-jdk-sources_21.0.12.1_1.tar.gz": "jdk21",
		"/adoptium/temurin17-binaries/releases/download/jdk-17.0.9+9/OpenJDK17U-jdk-sources_17.0.9_9.tar.gz":       "jdk17",
		"/adoptium/temurin8-binaries/releases/download/jdk8u504-b01/OpenJDK8U-jdk-sources_8u504b01.tar.gz":         "jdk8",
		"/linux-6.1.155.tar.xz": "linux",
	} {
		srv.serve(path, body)
		if strings.HasSuffix(path, ".tar.gz") {
			srv.serve(path+".sha256.txt", digest(body)+"  "+filepath.Base(path)+"\n")
		}
	}

	dir := t.TempDir()
	fx := &sourceFixture{
		srv:      srv,
		manifest: filepath.Join(dir, "IMAGE_SOURCES.tsv"),
		pin:      filepath.Join(dir, "linux.pin"),
		reviewed: filepath.Join(dir, "reviewed.tsv"),
		config:   filepath.Join(dir, "config"),
	}
	writeTreeFile(t, dir, "IMAGE_SOURCES.tsv", sourcesHeader+strings.Join([]string{
		"hello\tamd64\t2.10-3\thello\t2.10-3\tarchive.ubuntu.com\tgnu",
		"hello-doc\tall\t2.10-3\thello\t2.10-3\tarchive.ubuntu.com\tgnu",
		"git\tamd64\t1:2.55.0-0ppa1~ubuntu24.04.2\tgit\t1:2.55.0-0ppa1~ubuntu24.04.2\tnone\tgnu",
		"postgresql-common\tall\t293.pgdg24.04+1\tpostgresql-common\t293.pgdg24.04+1\tnone\tgnu",
		"libpgfoo1\tamd64\t1.2-1.pgdg24.04+1\tlibpgfoo\t1.2-1.pgdg24.04+1\tnone\tgnu",
		"temurin-21-jdk\tamd64\t21.0.12.1.0+1-0\ttemurin-21-jdk\t21.0.12.1.0+1-0\tnone\tgnu",
		"temurin-17-jdk\tamd64\t17.0.9.0.0+9\ttemurin-17-jdk\t17.0.9.0.0+9\tnone\tgnu",
		"temurin-8-jdk\tamd64\t8.0.504.0.0+1-0\ttemurin-8-jdk\t8.0.504.0.0+1-0\tnone\tgnu",
		"mystery\tamd64\t1.0-1\tmystery\t1.0-1\tarchive.ubuntu.com\tunclassified",
		"foo\tamd64\t1:2.0-1\tfoo\t1:2.0-1\tarchive.ubuntu.com\tgnu",
		"foo-tools\tamd64\t2:2.0-1\tfoo\t2:2.0-1\tarchive.ubuntu.com\tgnu",
		"gh\tamd64\t2.102.1\tgh\t2.102.1\tnone\tunclassified",
		"jq\tamd64\t1.7.1-3build1\tjq\t1.7.1-3build1\tarchive.ubuntu.com\tother",
	}, "\n")+"\n")
	writeTreeFile(t, dir, "linux.pin", "6.1.155 "+digest("linux")+"\n")
	writeTreeFile(t, dir, "reviewed.tsv", "source\tlicense\tevidence\treviewed\ngh\tMIT\thttps://example.test/LICENSE\t2026-10-21\n")
	writeTreeFile(t, dir, "config", "CONFIG_EXAMPLE=y\n")

	return fx
}

// run runs the fetcher against the fixture, and returns the directory it wrote,
// its output, and whether it succeeded.
func (fx *sourceFixture) run(t *testing.T, kernelVersion string) (string, string, bool) {
	t.Helper()

	return fx.runInto(t, kernelVersion, filepath.Join(t.TempDir(), "sources"))
}

// runInto runs the fetcher against the fixture into OUT.
func (fx *sourceFixture) runInto(t *testing.T, kernelVersion, out string, env ...string) (string, string, bool) {
	t.Helper()

	// A BOUND ON THE RUN, so a fetcher that never ends fails its test rather than
	// the suite's timeout.
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "python3", "fetch-image-sources.py", fx.manifest, kernelVersion, fx.config, out)
	cmd.Env = append(append(os.Environ(), env...),
		"BILLET_SOURCES_LAUNCHPAD="+fx.srv.URL,
		"BILLET_SOURCES_PGDG="+fx.srv.URL,
		"BILLET_SOURCES_ADOPTIUM="+fx.srv.URL,
		"BILLET_SOURCES_KERNEL="+fx.srv.URL,
		"BILLET_SOURCES_PIN="+fx.pin,
		"BILLET_SOURCES_REVIEWED="+fx.reviewed,
	)
	output, err := cmd.CombinedOutput()
	if exit := (*exec.ExitError)(nil); err != nil && !errors.As(err, &exit) {
		t.Fatalf("the fetcher did not run: %v\n%s", err, output)
	}

	return out, string(output), err == nil
}

// EVERY GNU-LICENSED SOURCE IS FETCHED AT ITS VERSION, FROM WHERE THAT VERSION IS
// KEPT, and verified: Ubuntu's archive and a PPA through Launchpad, the
// PostgreSQL archive by its pool, Adoptium's source tarball for a Temurin JDK, and
// the pinned kernel with its configuration. A package reviewed as under no GNU
// license and one classified other are left out; one unclassified and unreviewed
// is fetched.
func TestTheSourceArchiveHoldsEachSourceAtItsVersion(t *testing.T) {
	t.Parallel()

	fx := newSourceFixture(t)
	out, output, ok := fx.run(t, "6.1.155")
	if !ok {
		t.Fatalf("the fetcher failed:\n%s", output)
	}

	index, err := os.ReadFile(filepath.Join(out, "index.tsv"))
	if err != nil {
		t.Fatal(err)
	}
	// THE INDEX ACCOUNTS FOR EVERY SOURCE THE MANIFEST NEEDS: each file fetched,
	// with the source and version it is of, and the reviewed one as reviewed.
	// The directory carries the whole version, epoch included, so foo's two
	// epochs are two sources.
	want := "source\tversion\tstatus\tfile\tsha256\tsize\n"
	for _, f := range []struct{ source, version, dir, name, body string }{
		{"foo", "1:2.0-1", "foo_1:2.0-1", "foo_2.0-1.dsc", ""},
		{"foo", "1:2.0-1", "foo_1:2.0-1", "foo_2.0.orig.tar.gz", "foo under epoch 1"},
		{"foo", "2:2.0-1", "foo_2:2.0-1", "foo_2.0-1.dsc", ""},
		{"foo", "2:2.0-1", "foo_2:2.0-1", "foo_2.0.orig.tar.gz", "foo under epoch 2"},
		{"gh", "2.102.1", "", "", ""},
		{"git", "1:2.55.0-0ppa1~ubuntu24.04.2", "git_1:2.55.0-0ppa1~ubuntu24.04.2", "git_2.55.0-0ppa1~ubuntu24.04.2.debian.tar.xz", "git packaging"},
		{"git", "1:2.55.0-0ppa1~ubuntu24.04.2", "git_1:2.55.0-0ppa1~ubuntu24.04.2", "git_2.55.0-0ppa1~ubuntu24.04.2.dsc", ""},
		{"git", "1:2.55.0-0ppa1~ubuntu24.04.2", "git_1:2.55.0-0ppa1~ubuntu24.04.2", "git_2.55.0.orig.tar.xz", "git upstream"},
		{"guest-kernel", "6.1.155", "guest-kernel_6.1.155", "config", "CONFIG_EXAMPLE=y\n"},
		{"guest-kernel", "6.1.155", "guest-kernel_6.1.155", "linux-6.1.155.tar.xz", "linux"},
		{"hello", "2.10-3", "hello_2.10-3", "hello_2.10-3.debian.tar.xz", "hello packaging"},
		{"hello", "2.10-3", "hello_2.10-3", "hello_2.10-3.dsc", ""},
		{"hello", "2.10-3", "hello_2.10-3", "hello_2.10.orig.tar.gz", "hello upstream"},
		{"libpgfoo", "1.2-1.pgdg24.04+1", "libpgfoo_1.2-1.pgdg24.04+1", "libpgfoo_1.2-1.pgdg24.04+1.dsc", ""},
		{"libpgfoo", "1.2-1.pgdg24.04+1", "libpgfoo_1.2-1.pgdg24.04+1", "libpgfoo_1.2-1.pgdg24.04+1.tar.xz", "libpgfoo"},
		{"mystery", "1.0-1", "mystery_1.0-1", "mystery_1.0-1.dsc", ""},
		{"mystery", "1.0-1", "mystery_1.0-1", "mystery_1.0.orig.tar.gz", "mystery upstream"},
		{"postgresql-common", "293.pgdg24.04+1", "postgresql-common_293.pgdg24.04+1", "postgresql-common_293.pgdg24.04+1.dsc", ""},
		{"postgresql-common", "293.pgdg24.04+1", "postgresql-common_293.pgdg24.04+1", "postgresql-common_293.pgdg24.04+1.tar.xz", "postgresql-common"},
		{"temurin-17-jdk", "17.0.9.0.0+9", "temurin-17-jdk_17.0.9.0.0+9", "OpenJDK17U-jdk-sources_17.0.9_9.tar.gz", "jdk17"},
		{"temurin-21-jdk", "21.0.12.1.0+1-0", "temurin-21-jdk_21.0.12.1.0+1-0", "OpenJDK21U-jdk-sources_21.0.12.1_1.tar.gz", "jdk21"},
		{"temurin-8-jdk", "8.0.504.0.0+1-0", "temurin-8-jdk_8.0.504.0.0+1-0", "OpenJDK8U-jdk-sources_8u504b01.tar.gz", "jdk8"},
	} {
		if f.dir == "" {
			want += f.source + "\t" + f.version + "\treviewed\t-\t-\t-\n"

			continue
		}
		path := filepath.Join(out, f.dir, f.name)
		body, err := os.ReadFile(path)
		if err != nil {
			t.Errorf("%s/%s was not fetched: %v", f.dir, f.name, err)

			continue
		}
		if f.body != "" && string(body) != f.body {
			t.Errorf("%s/%s = %q, want %q", f.dir, f.name, body, f.body)
		}
		want += fmt.Sprintf("%s\t%s\tfetched\t%s/%s\t%s\t%d\n", f.source, f.version, f.dir, f.name, digest(string(body)), len(body))
	}
	if string(index) != want {
		t.Errorf("index.tsv is\n%s\nwant\n%s", index, want)
	}
	for _, never := range []string{"/gh/", "/jq/"} {
		if fx.srv.requested(never) {
			t.Errorf("the fetcher asked for %s, which needs no source", never)
		}
	}
}

// A SOURCE THAT CANNOT BE FETCHED AND VERIFIED FAILS THE RUN, naming it, and
// leaves no file that did not verify.
func TestTheSourceArchiveRefusesWhatItCannotVerify(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		stage  func(t *testing.T, fx *sourceFixture)
		kernel string
		want   string
		absent string
	}{
		{
			name: "a file that is not the one its .dsc describes",
			stage: func(t *testing.T, fx *sourceFixture) {
				t.Helper()

				// AS LONG AS THE ONE IT STANDS FOR, so its digest, not its length, refuses it.
				fx.srv.serve("/ubuntu/+archive/primary/+sourcefiles/hello/2.10-3/hello_2.10.orig.tar.gz", "tampered upstr")
			},
			want:   "hello 2.10-3: hello_2.10.orig.tar.gz: sha256",
			absent: "hello_2.10-3/hello_2.10.orig.tar.gz",
		},
		{
			name: "a source the archive no longer has",
			stage: func(t *testing.T, fx *sourceFixture) {
				t.Helper()

				fx.srv.forget("/~git-core/+archive/ubuntu/ppa/+sourcefiles/git/1:2.55.0-0ppa1~ubuntu24.04.2/git_2.55.0-0ppa1~ubuntu24.04.2.dsc")
			},
			want: "git 1:2.55.0-0ppa1~ubuntu24.04.2: ",
		},
		{
			name: "a Temurin tarball that is not the one its checksum names",
			stage: func(t *testing.T, fx *sourceFixture) {
				t.Helper()

				fx.srv.serve("/adoptium/temurin8-binaries/releases/download/jdk8u504-b01/OpenJDK8U-jdk-sources_8u504b01.tar.gz", "other")
			},
			want:   "temurin-8-jdk 8.0.504.0.0+1-0: OpenJDK8U-jdk-sources_8u504b01.tar.gz: sha256",
			absent: "temurin-8-jdk_8.0.504.0.0+1-0/OpenJDK8U-jdk-sources_8u504b01.tar.gz",
		},
		{
			name:   "a kernel that is not the pinned one",
			kernel: "6.1.156",
			want:   "the image's kernel is 6.1.156 and scripts/kernel/linux.pin pins 6.1.155",
		},
		{
			name: "a kernel tarball that is not the pinned one",
			stage: func(t *testing.T, fx *sourceFixture) {
				t.Helper()

				fx.srv.serve("/linux-6.1.155.tar.xz", "not linux")
			},
			want:   "linux 6.1.155: linux-6.1.155.tar.xz: sha256",
			absent: "guest-kernel_6.1.155/linux-6.1.155.tar.xz",
		},
		{
			name: "an unclassified package the review no longer names",
			stage: func(t *testing.T, fx *sourceFixture) {
				t.Helper()

				writeTreeFile(t, filepath.Dir(fx.reviewed), "reviewed.tsv", "source\tlicense\tevidence\treviewed\n")
			},
			want: "gh 2.102.1: ",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			fx := newSourceFixture(t)
			if tc.stage != nil {
				tc.stage(t, fx)
			}
			kernel := tc.kernel
			if kernel == "" {
				kernel = "6.1.155"
			}
			out, output, ok := fx.run(t, kernel)
			if ok || !strings.Contains(output, tc.want) {
				t.Fatalf("the fetcher did not fail naming %q:\n%s", tc.want, output)
			}
			if _, err := os.Stat(filepath.Join(out, "index.tsv")); err == nil {
				t.Error("the fetcher wrote an index for an archive that did not verify")
			}
			if tc.absent != "" {
				if _, err := os.Stat(filepath.Join(out, tc.absent)); err == nil {
					t.Errorf("%s, which did not verify, was kept", tc.absent)
				}
			}
		})
	}
}

// A USED OUTPUT DIRECTORY IS REFUSED: what an earlier run left in it, a partial
// download or a source an older manifest needed, would be indexed and published.
func TestTheSourceArchiveStartsFromAnEmptyDirectory(t *testing.T) {
	t.Parallel()

	fx := newSourceFixture(t)
	out := t.TempDir()
	writeTreeFile(t, out, "stale_1.0/stale_1.0.orig.tar.gz.part", "left over")
	if _, output, ok := fx.runInto(t, "6.1.155", out); ok || !strings.Contains(output, out+" is not empty") {
		t.Fatalf("the fetcher ran into a used directory:\n%s", output)
	}
	if _, err := os.Stat(filepath.Join(out, "index.tsv")); err == nil {
		t.Error("the fetcher indexed a used directory")
	}
}

// THE PUBLISHER COMPARES SOURCE SETS IN BYTE ORDER whatever locale it inherits:
// its sorts and its comm must collate alike, or comm misses an intersection.
func TestGuestReleasePublisherComparesInByteOrder(t *testing.T) {
	t.Parallel()

	comm, err := exec.LookPath("comm")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	seen := filepath.Join(t.TempDir(), "locale")
	writeExecutable(t, filepath.Join(bin, "comm"), "#!/bin/sh\nprintf '%s' \"$LC_ALL\" >\""+seen+"\"\nexec "+comm+" \"$@\"\n")

	manifest := `{"schema": 1, "rootfs": {"name": "rootfs.img.zst", "sha256": "DIGEST:rootfs.img.zst", "size": 1},
  "kernel": {"name": "vmlinux-billet", "sha256": "DIGEST:vmlinux-billet", "size": 1, "version": "6.1.155"}}`
	out, ok, _ := runPublisher(t, publishDir(t, manifest, "rootfs.img.zst", "vmlinux-billet"), "PATH="+bin, "LC_ALL=en_US.UTF-8")
	if !ok {
		t.Fatalf("the publication failed:\n%s", out)
	}
	got, err := os.ReadFile(seen)
	if err != nil || string(got) != "C" {
		t.Fatalf("comm ran with LC_ALL=%q (%v), want C", got, err)
	}
}

// THE PPAS THE FETCHER KNOWS ARE THE TEMPLATE'S, and every source the review
// leaves out is under a license that asks for no source.
func TestTheSourceArchivesTablesAreTheTemplatesAndTheReviews(t *testing.T) {
	t.Parallel()

	fetcher := readScriptFile(t, "fetch-image-sources.py")
	install, err := os.ReadFile(filepath.Join("runner-images", "upstream", "images", "ubuntu", "scripts", "build", "install-git.sh"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^GIT_REPO="ppa:([a-z0-9-]+)/([a-z0-9-]+)"$`).FindStringSubmatch(string(install))
	if m == nil {
		t.Fatal("install-git.sh no longer names its PPA as GIT_REPO=\"ppa:owner/name\"")
	}
	if want := `PPAS = {"git": "~` + m[1] + `/+archive/ubuntu/` + m[2] + `"}`; !strings.Contains(fetcher, "\n"+want+"\n") {
		t.Errorf("fetch-image-sources.py does not map git to the template's PPA (%s)", want)
	}

	reviewed, err := os.ReadFile(filepath.Join("runner-images", "reviewed-licenses.tsv"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(reviewed), "\n"), "\n")
	if len(lines) < 2 || lines[0] != "source\tlicense\tevidence\treviewed" {
		t.Fatalf("reviewed-licenses.tsv has no header or no row:\n%s", reviewed)
	}
	for _, line := range lines[1:] {
		cells := strings.Split(line, "\t")
		if len(cells) != 4 || !regexp.MustCompile(`^(Apache-2\.0|MIT|BSD-[23]-Clause)$`).MatchString(cells[1]) ||
			!strings.HasPrefix(cells[2], "https://") || !regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`).MatchString(cells[3]) {
			t.Errorf("reviewed-licenses.tsv row %q is not a source, a license that asks for no source, its evidence and a date", line)
		}
	}
}

// publishIndex is the source index of the publication publishDir writes: its one
// GNU-licensed package, bash, fetched, and the guest kernel.
var publishIndex = "source\tversion\tstatus\tfile\tsha256\tsize\n" +
	"bash\t5.2.21-2ubuntu4\tfetched\tbash_5.2.21-2ubuntu4/bash_5.2.21.orig.tar.xz\t" + digest("bash") + "\t4\n" +
	"guest-kernel\t6.1.155\tfetched\tguest-kernel_6.1.155/linux-6.1.155.tar.xz\t" + digest("linux") + "\t5\n"

// writeSourceArchive writes into DIR the corresponding source a publication
// carries: a tar holding INDEX as ./index.tsv and a file, INDEX again as
// image-sources-index.tsv, and image-sources.parts naming the tar, its sha256
// and size, and, when PARTS is above zero, the tar split into that many parts.
func writeSourceArchive(t *testing.T, dir, index string, parts int) {
	t.Helper()

	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	for _, f := range []struct{ name, body string }{
		{"./index.tsv", index},
		{"./bash_5.2.21-2ubuntu4/bash_5.2.21.orig.tar.xz", "bash"},
	} {
		if err := tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o644, Size: int64(len(f.body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(f.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	archive := b.Bytes()

	list := fmt.Sprintf("image-sources.tar %s %d\n", digest(string(archive)), len(archive))
	write := func(name string, body []byte) {
		if err := forkSafeWriteFile(filepath.Join(dir, name), body, 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	write("image-sources-index.tsv", []byte(index))
	if parts == 0 {
		write("image-sources.tar", archive)
	} else {
		step := (len(archive) + parts - 1) / parts
		for i := range parts {
			piece := archive[min(i*step, len(archive)):min((i+1)*step, len(archive))]
			name := fmt.Sprintf("image-sources.tar.part%03d", i)
			write(name, piece)
			list += name + " " + digest(string(piece)) + "\n"
		}
	}
	write("image-sources.parts", []byte(list))
}

// runPublisher runs publish-guest-release.sh against DIR with git and gh stubbed,
// and returns its output, whether it succeeded, and the calls it made. The calls
// end with release create's arguments, one per line, each prefixed "arg ", so a
// path split into two arguments shows as two lines.
func runPublisher(t *testing.T, dir string, env ...string) (string, bool, string) {
	t.Helper()

	publisher, err := filepath.Abs("publish-guest-release.sh")
	if err != nil {
		t.Fatal(err)
	}
	tools := t.TempDir()
	calls := filepath.Join(tools, "calls.log")
	writeExecutable(t, filepath.Join(tools, "git"), "#!/bin/sh\nprintf 'git %s\\n' \"$*\" >> \"$BILLET_TEST_CALLS\"\nexit 0\n")
	writeExecutable(t, filepath.Join(tools, "gh"), "#!/bin/sh\nprintf 'gh %s\\n' \"$*\" >> \"$BILLET_TEST_CALLS\"\n"+
		"if [ \"$1 $2\" = \"release create\" ]; then for a; do printf 'arg %s\\n' \"$a\" >> \"$BILLET_TEST_CALLS\"; done; fi\n"+
		"if [ \"$1 $2\" = \"release view\" ]; then printf 'true\\n'; exit 0; fi\nexit 0\n")
	cmd := exec.CommandContext(t.Context(), publisher, dir)
	cmd.Env = append(os.Environ(), "PATH="+tools+":"+os.Getenv("PATH"), "BILLET_TEST_CALLS="+calls,
		"GITHUB_REPOSITORY=junioryono/billet", "SOURCE_SHA="+strings.Repeat("a", 40), "TAG=guest-20260821-000000")
	for _, e := range env {
		if strings.HasPrefix(e, "PATH=") {
			e = "PATH=" + strings.TrimPrefix(e, "PATH=") + ":" + tools + ":" + os.Getenv("PATH")
		}
		cmd.Env = append(cmd.Env, e)
	}
	out, err := cmd.CombinedOutput()
	if exit := (*exec.ExitError)(nil); err != nil && !errors.As(err, &exit) {
		t.Fatalf("the publisher did not run: %v\n%s", err, out)
	}
	logged, readErr := os.ReadFile(calls)
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		t.Fatal(readErr)
	}

	return string(out), err == nil, string(logged)
}

// THE PUBLISHER HOLDS THE CORRESPONDING SOURCE WHOLE BEFORE IT TAGS: the parts the
// list names, joined in order, must be the archive its first line describes; the
// published index must be the one inside it; and the index must account for
// exactly the sources the manifest needs, the kernel's once.
func TestGuestReleasePublisherHoldsTheSourceArchiveWhole(t *testing.T) {
	t.Parallel()

	manifest := `{"schema": 1, "rootfs": {"name": "rootfs.img.zst", "sha256": "DIGEST:rootfs.img.zst", "size": 1},
  "kernel": {"name": "vmlinux-billet", "sha256": "DIGEST:vmlinux-billet", "size": 1, "version": "6.1.155"}}`
	fresh := func(t *testing.T) string {
		t.Helper()

		return publishDir(t, manifest, "rootfs.img.zst", "vmlinux-billet")
	}
	split := func(t *testing.T, parts int) string {
		t.Helper()

		dir := fresh(t)
		removeAll(t, filepath.Join(dir, "image-sources.tar"))
		writeSourceArchive(t, dir, publishIndex, parts)

		return dir
	}
	edit := func(t *testing.T, dir, name string, change func(string) string) string {
		t.Helper()

		body, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		changed := change(string(body))
		if changed == string(body) {
			t.Fatalf("the edit left %s unchanged", name)
		}
		if err := forkSafeWriteFile(filepath.Join(dir, name), []byte(changed), 0o600); err != nil {
			t.Fatal(err)
		}

		return dir
	}
	indexLines := strings.Split(strings.TrimSuffix(publishIndex, "\n"), "\n")

	for _, tc := range []struct {
		name    string
		dir     func(t *testing.T) string
		env     func(t *testing.T) []string
		ok      bool
		want    string
		uploads []string
		absent  []string
	}{
		{name: "one archive", dir: fresh, ok: true, uploads: []string{"/image-sources.tar", "/image-sources.parts", "/image-sources-index.tsv"}},
		{
			name: "an archive in parts", ok: true,
			dir: func(t *testing.T) string {
				t.Helper()

				return split(t, 3)
			},
			uploads: []string{"/image-sources.tar.part000", "/image-sources.tar.part001", "/image-sources.tar.part002"},
			absent:  []string{"/image-sources.tar"},
		},
		{
			name: "a list with no final newline", ok: true,
			dir: func(t *testing.T) string {
				t.Helper()

				return edit(t, split(t, 2), "image-sources.parts", func(s string) string { return strings.TrimSuffix(s, "\n") })
			},
			uploads: []string{"/image-sources.tar.part001"},
		},
		{
			name: "a list leaving out the last part",
			dir: func(t *testing.T) string {
				t.Helper()

				return edit(t, split(t, 3), "image-sources.parts", func(s string) string {
					kept, _, found := strings.Cut(s, "image-sources.tar.part002")
					if !found {
						t.Fatal("the fixture's list has no third part")
					}

					return kept
				})
			},
		},
		{
			name: "parts listed out of order",
			dir: func(t *testing.T) string {
				t.Helper()

				return edit(t, split(t, 2), "image-sources.parts", func(s string) string {
					lines := strings.Split(strings.TrimSuffix(s, "\n"), "\n")

					return lines[0] + "\n" + lines[2] + "\n" + lines[1] + "\n"
				})
			},
		},
		{
			// THE PART'S CONTENT IS THE WHOLE ARCHIVE, digest and all, so only the
			// name check stands between it and the release.
			name: "a part under a name not the archive's",
			dir: func(t *testing.T) string {
				t.Helper()

				dir := fresh(t)
				body, err := os.ReadFile(filepath.Join(dir, "image-sources.tar"))
				if err != nil {
					t.Fatal(err)
				}
				if err := forkSafeWriteFile(filepath.Join(dir, "elsewhere.tar"), body, 0o600); err != nil {
					t.Fatal(err)
				}
				removeAll(t, filepath.Join(dir, "image-sources.tar"))

				return edit(t, dir, "image-sources.parts", func(s string) string {
					return s + "elsewhere.tar " + digest(string(body)) + "\n"
				})
			},
		},
		{
			name: "a list of nothing but a space",
			dir: func(t *testing.T) string {
				t.Helper()

				return rewritten(t, fresh(t), "image-sources.parts", " ")
			},
		},
		{
			name: "an archive that is not the one the list describes",
			dir: func(t *testing.T) string {
				t.Helper()

				return edit(t, fresh(t), "image-sources.tar", func(s string) string { return s + "x" })
			},
		},
		{
			name: "a published index that is not the archive's",
			dir: func(t *testing.T) string {
				t.Helper()

				return edit(t, fresh(t), "image-sources-index.tsv", func(s string) string {
					return s + "bash\t5.2.21-2ubuntu4\tfetched\tbash_5.2.21-2ubuntu4/extra\t" + digest("x") + "\t1\n"
				})
			},
		},
		{
			name: "an index without a source the manifest needs",
			dir: func(t *testing.T) string {
				t.Helper()

				dir := fresh(t)
				writeSourceArchive(t, dir, indexLines[0]+"\n"+indexLines[2]+"\n", 0)

				return dir
			},
		},
		{
			name: "a GNU-licensed source marked reviewed",
			dir: func(t *testing.T) string {
				t.Helper()

				dir := fresh(t)
				writeSourceArchive(t, dir, indexLines[0]+"\nbash\t5.2.21-2ubuntu4\treviewed\t-\t-\t-\n"+indexLines[2]+"\n", 0)

				return dir
			},
		},
		{
			// THE OUTPUT DIRECTORY'S OWN PATH IS ANYTHING: only the part names
			// are checked, and the archive is read from inside it.
			name: "an archive in parts under a directory whose path has a space", ok: true,
			dir: func(t *testing.T) string {
				t.Helper()

				dir := split(t, 2)
				spaced := filepath.Join(t.TempDir(), "release files")
				if err := os.Rename(dir, spaced); err != nil {
					t.Fatal(err)
				}

				return spaced
			},
			uploads: []string{"/release files/image-sources.tar.part000", "/release files/image-sources.tar.part001"},
		},
		{
			name: "the source of a kernel other than the image's",
			dir: func(t *testing.T) string {
				t.Helper()

				return edit(t, fresh(t), "manifest.json", func(s string) string {
					return strings.Replace(s, `"version": "6.1.155"`, `"version": "6.1.156"`, 1)
				})
			},
		},
		{
			name: "a manifest naming no kernel version",
			dir: func(t *testing.T) string {
				t.Helper()

				return edit(t, fresh(t), "manifest.json", func(s string) string {
					return strings.Replace(s, `, "version": "6.1.155"`, ``, 1)
				})
			},
		},
		{
			// AN awk THAT FAILS INTO A SORT IS AN EMPTY SET under dash, and an
			// empty set of reviewed sources hides the GNU one marked reviewed.
			name: "an extraction that fails beside a GNU-licensed source marked reviewed",
			// THE REFUSAL IS THE EXTRACTION'S, not the comparison's that would
			// refuse this index anyway.
			want: "could not read the sources image-sources.tsv needs",
			dir: func(t *testing.T) string {
				t.Helper()

				dir := fresh(t)
				writeSourceArchive(t, dir, indexLines[0]+"\nbash\t5.2.21-2ubuntu4\treviewed\t-\t-\t-\n"+indexLines[2]+"\n", 0)

				return dir
			},
			env: func(t *testing.T) []string {
				t.Helper()

				awk, err := exec.LookPath("awk")
				if err != nil {
					t.Fatal(err)
				}
				bin := t.TempDir()
				writeExecutable(t, filepath.Join(bin, "awk"), "#!/bin/sh\n"+
					"case \"$*\" in *'$3 == \"reviewed\" {'*) exit 2 ;; esac\nexec "+awk+" \"$@\"\n")

				return []string{"PATH=" + bin}
			},
		},
		{
			// A comm THAT FAILS SAYS NOTHING, and nothing is not "no GNU source
			// marked reviewed".
			name: "a comparison that fails",
			dir:  fresh,
			env: func(t *testing.T) []string {
				t.Helper()

				bin := t.TempDir()
				writeExecutable(t, filepath.Join(bin, "comm"), "#!/bin/sh\nexit 2\n")

				return []string{"PATH=" + bin}
			},
		},
		{
			name: "one of two GNU-licensed sources marked reviewed",
			dir: func(t *testing.T) string {
				t.Helper()

				dir := fresh(t)
				dir = edit(t, dir, "image-sources.tsv", func(s string) string {
					return s + "zlib1g\tamd64\t1:1.3\tzlib\t1:1.3\tarchive.ubuntu.com\tgnu\n"
				})
				writeSourceArchive(t, dir, indexLines[0]+"\n"+indexLines[1]+"\n"+indexLines[2]+"\nzlib\t1:1.3\treviewed\t-\t-\t-\n", 0)

				return dir
			},
		},
		{
			name: "an index without the kernel's source",
			dir: func(t *testing.T) string {
				t.Helper()

				dir := fresh(t)
				writeSourceArchive(t, dir, indexLines[0]+"\n"+indexLines[1]+"\n", 0)

				return dir
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var env []string
			if tc.env != nil {
				env = tc.env(t)
			}
			out, ok, calls := runPublisher(t, tc.dir(t), env...)
			if ok != tc.ok {
				t.Fatalf("publication success = %v, want %v\n%s\n%s", ok, tc.ok, out, calls)
			}
			if !tc.ok {
				if tc.want != "" && !strings.Contains(out, tc.want) {
					t.Errorf("the publication was refused without saying %q:\n%s", tc.want, out)
				}
				for _, call := range []string{"git tag", "git push", "release create"} {
					if strings.Contains(calls, call) {
						t.Errorf("a refused publication still ran %q:\n%s", call, calls)
					}
				}

				return
			}
			var args []string
			for _, line := range strings.Split(calls, "\n") {
				if arg, ok := strings.CutPrefix(line, "arg "); ok {
					args = append(args, arg)
				}
			}
			uploaded := func(suffix string) bool {
				for _, arg := range args {
					if strings.HasSuffix(arg, suffix) {
						return true
					}
				}

				return false
			}
			for _, want := range tc.uploads {
				if !uploaded(want) {
					t.Errorf("the release was created without an argument ending %s:\n%s", want, strings.Join(args, "\n"))
				}
			}
			for _, never := range tc.absent {
				if uploaded(never) {
					t.Errorf("the release was created with an argument ending %s:\n%s", never, strings.Join(args, "\n"))
				}
			}
		})
	}
}

// A STALLED FETCH ENDS AT ITS DEADLINE, NAMING WHAT IT WAS FETCHING (#993): a
// transfer that sends its length and its first bytes and then nothing, slower
// than any socket timeout would notice, fails the run once the whole fetch passes
// its deadline, and the failure names the source, the URL, and what it received;
// the process ends although a worker is still blocked on that socket.
func TestTheSourceFetchFailsAtItsDeadlineNamingWhatItWasFetching(t *testing.T) {
	t.Parallel()

	fx := newSourceFixture(t)
	path := "/ubuntu/+archive/primary/+sourcefiles/hello/2.10-3/hello_2.10.orig.tar.gz"
	fx.srv.hold(path, 5)
	began := time.Now()
	// NO PROGRESS LINE in the run, so what names the stalled transfer is the deadline.
	_, output, ok := fx.runInto(t, "6.1.155", filepath.Join(t.TempDir(), "sources"),
		"BILLET_SOURCES_DEADLINE=3", "BILLET_SOURCES_TIMEOUT=60", "BILLET_SOURCES_PROGRESS=3600")
	took := time.Since(began)
	if ok || strings.Contains(output, "Traceback") {
		t.Fatalf("a stalled fetch succeeded, or failed by an exception:\n%s", output)
	}
	banner := strings.Index(output, "passed its deadline of 0 minutes with")
	named := strings.Index(output, "hello 2.10-3: "+fx.srv.URL+path+", 5 bytes in")
	if banner < 0 || named < banner || !strings.Contains(output, "still fetching:") ||
		strings.Contains(output, "sources done after") {
		t.Errorf("the deadline did not name the stalled transfer after its banner:\n%s", output)
	}
	// A GUARD, NOT THE CONDITION: a fetcher that waited on its blocked worker would
	// run until the test's own context ends it.
	if took > 30*time.Second {
		t.Errorf("the fetch took %v to end at a three-second deadline", took)
	}
}

// A CLOCK THAT CANNOT RUN IS REFUSED BEFORE ANYTHING IS FETCHED: a progress
// interval of nothing would say progress in a tight loop, and a deadline of nothing
// would end the run before it began.
func TestTheFetchRefusesAClockThatCannotRun(t *testing.T) {
	t.Parallel()

	fx := newSourceFixture(t)
	for _, setting := range []string{"BILLET_SOURCES_PROGRESS=0", "BILLET_SOURCES_PROGRESS=-1", "BILLET_SOURCES_DEADLINE=0",
		"BILLET_SOURCES_GRACE=-1", "BILLET_SOURCES_TIMEOUT=0", "BILLET_SOURCES_DEADLINE=soon", "BILLET_SOURCES_GRACE=inf"} {
		said, err := os.CreateTemp(t.TempDir(), "said")
		if err != nil {
			t.Fatal(err)
		}
		out := filepath.Join(t.TempDir(), "sources")
		err = fx.runFetchTo(t, out, said, setting)
		exit := (*exec.ExitError)(nil)
		if !errors.As(err, &exit) || exit.ExitCode() != 2 {
			t.Errorf("%s: the fetch ended %v, want status 2", setting, err)
		}
		if output, err := os.ReadFile(said.Name()); err != nil ||
			!strings.Contains(string(output), "the deadline, the timeout and the progress interval must be positive numbers") {
			t.Errorf("%s: the fetch said %q (%v), not why", setting, output, err)
		}
		if _, err := os.Stat(out); !os.IsNotExist(err) {
			t.Errorf("%s: the fetch made its output directory before refusing (%v)", setting, err)
		}
		said.Close()
	}
}

// A SOURCE BETWEEN ITS RETRIES IS NAMED AT THE DEADLINE TOO: its first two answers
// fail, and it waits two seconds and then four to ask again, with nothing in
// flight, when a four-second deadline passes; and another source's transfer, held
// open all the while, is named beside it rather than in its place.
func TestTheDeadlineNamesASourceBetweenItsRetries(t *testing.T) {
	t.Parallel()

	fx := newSourceFixture(t)
	path := "/ubuntu/+archive/primary/+sourcefiles/hello/2.10-3/hello_2.10.orig.tar.gz"
	fx.srv.answerTimes(path, http.StatusInternalServerError, "", 2)
	held := "/linux-6.1.155.tar.xz"
	fx.srv.hold(held, 3)
	_, output, ok := fx.runInto(t, "6.1.155", filepath.Join(t.TempDir(), "sources"),
		"BILLET_SOURCES_DEADLINE=4", "BILLET_SOURCES_PROGRESS=3600")
	if ok || !strings.Contains(output, "passed its deadline") {
		t.Fatalf("a fetch past its deadline did not say so:\n%s", output)
	}
	if !strings.Contains(output, "fetch-image-sources:   hello 2.10-3: nothing in flight, between its retries or not begun") {
		t.Errorf("the deadline did not name the source between its retries:\n%s", output)
	}
	if !strings.Contains(output, "fetch-image-sources:   guest-kernel 6.1.155: "+fx.srv.URL+held+", 3 bytes in") {
		t.Errorf("the deadline did not name the transfer still held open:\n%s", output)
	}
	// BETWEEN ITS RETRIES, NOT YET BEGUN: both failed answers were served.
	if asked := fx.srv.timesAsked(path); asked != 2 {
		t.Errorf("the source was asked for %d times by its deadline, want 2", asked)
	}
}

// THE FETCH ENDS EVEN WHEN NOTHING READS WHAT IT SAYS: its output is a pipe already
// full that nobody drains, so its deadline's printout blocks, and the hard stop a
// grace past the deadline ends it all the same.
func TestTheSourceFetchEndsWhenItsOutputIsHeld(t *testing.T) {
	t.Parallel()

	fx := newSourceFixture(t)
	fx.srv.hold("/ubuntu/+archive/primary/+sourcefiles/hello/2.10-3/hello_2.10.orig.tar.gz", 5)
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	// FULL BEFORE THE FETCHER STARTS: write until the pipe takes no more.
	if err := w.SetWriteDeadline(time.Now().Add(200 * time.Millisecond)); err != nil {
		t.Skipf("this platform's pipes take no deadline: %v", err)
	}
	for {
		if _, err := w.Write(make([]byte, 4096)); err != nil {
			break
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "python3", "fetch-image-sources.py", fx.manifest, "6.1.155", fx.config,
		filepath.Join(t.TempDir(), "sources"))
	cmd.Env = append(os.Environ(), "BILLET_SOURCES_LAUNCHPAD="+fx.srv.URL, "BILLET_SOURCES_PGDG="+fx.srv.URL,
		"BILLET_SOURCES_ADOPTIUM="+fx.srv.URL, "BILLET_SOURCES_KERNEL="+fx.srv.URL, "BILLET_SOURCES_PIN="+fx.pin,
		"BILLET_SOURCES_REVIEWED="+fx.reviewed, "BILLET_SOURCES_DEADLINE=2", "BILLET_SOURCES_GRACE=2",
		"BILLET_SOURCES_PROGRESS=3600", "BILLET_SOURCES_TIMEOUT=60")
	cmd.Stdout, cmd.Stderr = w, w
	err = cmd.Run()
	if ctx.Err() != nil {
		t.Fatalf("the fetch was still running a minute in, its output held")
	}
	// THE HARD STOP'S OWN STATUS: the deadline's exit is 1, and it was held.
	exit := (*exec.ExitError)(nil)
	if !errors.As(err, &exit) || exit.ExitCode() != 3 {
		t.Errorf("the fetch ended %v, want the hard stop's status 3", err)
	}
}

// AN ANSWER'S STATUS IS JUDGED BEFORE ITS BODY IS READ: a 206 whose body is held
// open is refused at once and asked for again, rather than read until the socket's
// timeout; and a tarball shorter than its description said is asked for again
// rather than refused by its digest once.
func TestAPartIsRefusedBeforeItIsRead(t *testing.T) {
	t.Parallel()

	fx := newSourceFixture(t)
	dsc := "/ubuntu/+archive/primary/+sourcefiles/hello/2.10-3/hello_2.10-3.dsc"
	orig := "/ubuntu/+archive/primary/+sourcefiles/hello/2.10-3/hello_2.10.orig.tar.gz"
	fx.srv.mu.Lock()
	body := fx.srv.files[dsc]
	fx.srv.mu.Unlock()
	// NO BYTE OF EITHER BODY IS SENT: a read before the status was judged would wait
	// out the socket's timeout, on the description's path and the tarball's alike.
	fx.srv.answerOnceHeld(dsc, http.StatusPartialContent, body)
	fx.srv.answerOnceHeld(orig, http.StatusPartialContent, "hello upstream")
	began := time.Now()
	out, output, ok := fx.runInto(t, "6.1.155", filepath.Join(t.TempDir(), "sources"), "BILLET_SOURCES_TIMEOUT=30")
	// A GUARD, NOT THE CONDITION: a part read before its status was judged would sit
	// out the thirty-second timeout first.
	if took := time.Since(began); took > 20*time.Second {
		t.Errorf("a held 206 took %v to be refused", took)
	}
	if !ok {
		t.Fatalf("the fetch failed:\n%s", output)
	}
	if got, err := os.ReadFile(filepath.Join(out, "hello_2.10-3", "hello_2.10.orig.tar.gz")); err != nil || string(got) != "hello upstream" {
		t.Errorf("the tarball holds %q (%v)", got, err)
	}
	for _, path := range []string{dsc, orig} {
		if asked := fx.srv.timesAsked(path); asked != 2 {
			t.Errorf("%s was asked for %d times, want 2", path, asked)
		}
	}
}

// A TARBALL SHORTER THAN ITS DESCRIPTION SAYS IS ASKED FOR AGAIN, rather than
// refused by its digest once.
func TestAShortTarballIsAskedForAgain(t *testing.T) {
	t.Parallel()

	fx := newSourceFixture(t)
	orig := "/ubuntu/+archive/primary/+sourcefiles/hello/2.10-3/hello_2.10.orig.tar.gz"
	fx.srv.answerOnce(orig, http.StatusOK, "hello upst")
	out, output, ok := fx.runInto(t, "6.1.155", filepath.Join(t.TempDir(), "sources"))
	if !ok {
		t.Fatalf("the fetch failed:\n%s", output)
	}
	if got, err := os.ReadFile(filepath.Join(out, "hello_2.10-3", "hello_2.10.orig.tar.gz")); err != nil || string(got) != "hello upstream" {
		t.Errorf("the tarball holds %q (%v)", got, err)
	}
	if asked := fx.srv.timesAsked(orig); asked != 2 {
		t.Errorf("the short tarball was asked for %d times, want 2", asked)
	}
}

// heldOutput is a pipe already full, its read end open and never drained.
func heldOutput(t *testing.T) *os.File {
	t.Helper()

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close(); w.Close() })
	if err := w.SetWriteDeadline(time.Now().Add(200 * time.Millisecond)); err != nil {
		t.Skipf("this platform's pipes take no deadline: %v", err)
	}
	for {
		if _, err := w.Write(make([]byte, 4096)); err != nil {
			break
		}
	}

	return w
}

// runFetchTo runs the fetcher against the fixture into OUT with its output on W,
// bounded by a minute, and returns how it ended.
func (fx *sourceFixture) runFetchTo(t *testing.T, out string, w *os.File, env ...string) error {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "python3", "fetch-image-sources.py", fx.manifest, "6.1.155", fx.config, out)
	cmd.Env = append(append(os.Environ(), "BILLET_SOURCES_LAUNCHPAD="+fx.srv.URL, "BILLET_SOURCES_PGDG="+fx.srv.URL,
		"BILLET_SOURCES_ADOPTIUM="+fx.srv.URL, "BILLET_SOURCES_KERNEL="+fx.srv.URL, "BILLET_SOURCES_PIN="+fx.pin,
		"BILLET_SOURCES_REVIEWED="+fx.reviewed), env...)
	cmd.Stdout, cmd.Stderr = w, w
	err := cmd.Run()
	if ctx.Err() != nil {
		t.Fatalf("the fetch was still running a minute in")
	}

	return err
}

// PROGRESS SAID INTO AN OUTPUT NOBODY DRAINS HOLDS ONLY ITSELF: a progress line falls
// due while a transfer is still under way, the transfer then finishes, and the run
// collects it, writes its index and ends as a success; and a run whose output was
// closed is done all the same.
func TestProgressNobodyReadsHoldsNothing(t *testing.T) {
	t.Parallel()

	fx := newSourceFixture(t)
	fx.srv.delay("/ubuntu/+archive/primary/+sourcefiles/hello/2.10-3/hello_2.10.orig.tar.gz", 1500*time.Millisecond)
	out := filepath.Join(t.TempDir(), "sources")
	if err := fx.runFetchTo(t, out, heldOutput(t), "BILLET_SOURCES_PROGRESS=0.3", "BILLET_SOURCES_DEADLINE=20",
		"BILLET_SOURCES_GRACE=1"); err != nil {
		t.Errorf("a run whose progress nobody read ended %v, want success", err)
	}
	if _, err := os.Stat(filepath.Join(out, "index.tsv")); err != nil {
		t.Errorf("no index was written: %v", err)
	}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	out = filepath.Join(t.TempDir(), "sources")
	if err := fx.runFetchTo(t, out, w, "BILLET_SOURCES_PROGRESS=3600"); err != nil {
		t.Errorf("a run whose output was closed ended %v, want success", err)
	}
	if _, err := os.Stat(filepath.Join(out, "index.tsv")); err != nil {
		t.Errorf("no index was written with the output closed: %v", err)
	}
}

// A TEMURIN DIGEST CUT SHORT IS ASKED FOR AGAIN: its answer framed exactly and
// holding part of the digest would otherwise be refused once, outside the retries.
func TestACutTemurinDigestIsAskedForAgain(t *testing.T) {
	t.Parallel()

	fx := newSourceFixture(t)
	sums := "/adoptium/temurin21-binaries/releases/download/jdk-21.0.12.1+1/OpenJDK21U-jdk-sources_21.0.12.1_1.tar.gz.sha256.txt"
	fx.srv.answerOnce(sums, http.StatusOK, digest("jdk21")[:20])
	if _, output, ok := fx.runInto(t, "6.1.155", filepath.Join(t.TempDir(), "sources")); !ok {
		t.Fatalf("a fetch whose first Temurin digest was cut failed:\n%s", output)
	}
	if asked := fx.srv.timesAsked(sums); asked != 2 {
		t.Errorf("the cut digest was asked for %d times, want 2", asked)
	}
}

// A REFUSAL BEFORE ANY TRANSFER ENDS THE RUN, WHOEVER READS IT: an output directory
// that is not empty is refused into an output already full, and the hard stop ends
// the run with its own status.
func TestAnEarlyRefusalEndsWhenItsOutputIsHeld(t *testing.T) {
	t.Parallel()

	fx := newSourceFixture(t)
	out := t.TempDir()
	writeTreeFile(t, out, "left", "from an earlier run\n")
	err := fx.runFetchTo(t, out, heldOutput(t), "BILLET_SOURCES_DEADLINE=1", "BILLET_SOURCES_GRACE=1")
	exit := (*exec.ExitError)(nil)
	if !errors.As(err, &exit) || exit.ExitCode() != 3 {
		t.Errorf("an early refusal into a held output ended %v, want the hard stop's status 3", err)
	}
}

// A FILE GIVEN THE OUTPUT'S DESCRIPTOR IS NEVER WRITTEN TO AS THE OUTPUT: with
// descriptor 1 closed when the run begins, a file a worker opens can be given it,
// and progress said while that file downloads would land in the source.
func TestProgressNeverLandsInADownload(t *testing.T) {
	t.Parallel()

	fx := newSourceFixture(t)
	path := "/ubuntu/+archive/primary/+sourcefiles/hello/2.10-3/hello_2.10.orig.tar.gz"
	fx.srv.trickle(path, time.Second)
	out := filepath.Join(t.TempDir(), "sources")
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", `exec python3 fetch-image-sources.py "$@" 1>&-`, "sh",
		fx.manifest, "6.1.155", fx.config, out)
	cmd.Env = append(os.Environ(), "BILLET_SOURCES_LAUNCHPAD="+fx.srv.URL, "BILLET_SOURCES_PGDG="+fx.srv.URL,
		"BILLET_SOURCES_ADOPTIUM="+fx.srv.URL, "BILLET_SOURCES_KERNEL="+fx.srv.URL, "BILLET_SOURCES_PIN="+fx.pin,
		"BILLET_SOURCES_REVIEWED="+fx.reviewed, "BILLET_SOURCES_PROGRESS=0.2")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("a fetch with its output closed failed: %v\n%s", err, output)
	}
	got, err := os.ReadFile(filepath.Join(out, "hello_2.10-3", "hello_2.10.orig.tar.gz"))
	if err != nil || string(got) != "hello upstream" {
		t.Errorf("the downloaded tarball holds %q (%v), want only what was served", got, err)
	}

	// WHICHEVER FILE IS GIVEN DESCRIPTOR 1: which one a run's workers are given
	// depends on their order, so the fetcher's own say() is asked to write with a
	// file it has been given there for certain.
	file := filepath.Join(t.TempDir(), "part")
	probe := `import importlib.util, os, sys
spec = importlib.util.spec_from_file_location("fetch", "fetch-image-sources.py")
fetch = importlib.util.module_from_spec(spec)
spec.loader.exec_module(fetch)
fd = os.open(sys.argv[1], os.O_WRONLY | os.O_CREAT, 0o600)
if fd != 1:
    sys.exit("the file was given descriptor %d, not 1" % fd)
fetch.say("fetch-image-sources: 0 of 1 sources done after 1 minutes; fetching:")
`
	if output, err := exec.CommandContext(ctx, "sh", "-c", `exec python3 -c "$1" "$2" 1>&-`, "sh", probe, file).
		CombinedOutput(); err != nil {
		t.Fatalf("the probe failed: %v\n%s", err, output)
	}
	if got, err := os.ReadFile(file); err != nil || len(got) != 0 {
		t.Errorf("a file given descriptor 1 holds %q (%v), want nothing", got, err)
	}
}

// A FETCH THAT IS DONE IS DONE, WHOEVER READS WHAT IT SAYS: every source fetched
// and the index written, a final line into an output already full that nobody
// drains ends the run as a success a grace later, rather than holding it.
func TestAFetchThatIsDoneEndsWhenItsOutputIsHeld(t *testing.T) {
	t.Parallel()

	fx := newSourceFixture(t)
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	if err := w.SetWriteDeadline(time.Now().Add(200 * time.Millisecond)); err != nil {
		t.Skipf("this platform's pipes take no deadline: %v", err)
	}
	for {
		if _, err := w.Write(make([]byte, 4096)); err != nil {
			break
		}
	}
	out := filepath.Join(t.TempDir(), "sources")
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "python3", "fetch-image-sources.py", fx.manifest, "6.1.155", fx.config, out)
	cmd.Env = append(os.Environ(), "BILLET_SOURCES_LAUNCHPAD="+fx.srv.URL, "BILLET_SOURCES_PGDG="+fx.srv.URL,
		"BILLET_SOURCES_ADOPTIUM="+fx.srv.URL, "BILLET_SOURCES_KERNEL="+fx.srv.URL, "BILLET_SOURCES_PIN="+fx.pin,
		"BILLET_SOURCES_REVIEWED="+fx.reviewed, "BILLET_SOURCES_GRACE=1", "BILLET_SOURCES_PROGRESS=3600")
	cmd.Stdout, cmd.Stderr = w, w
	err = cmd.Run()
	if ctx.Err() != nil {
		t.Fatalf("a fetch that was done was still saying so a minute in, its output held")
	}
	if err != nil {
		t.Errorf("a fetch that was done ended %v, want success", err)
	}
	if _, err := os.Stat(filepath.Join(out, "index.tsv")); err != nil {
		t.Errorf("no index was written: %v", err)
	}
}

// THE HARD STOP HOLDS THROUGH SAYING WHAT FAILED: every transfer ended, one source
// failed at once, and its report goes to an output already full that nobody
// drains; the run ends by the hard stop's own status all the same.
func TestTheHardStopHoldsThroughTheFailureReport(t *testing.T) {
	t.Parallel()

	fx := newSourceFixture(t)
	fx.srv.forget("/linux-6.1.155.tar.xz")
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	if err := w.SetWriteDeadline(time.Now().Add(200 * time.Millisecond)); err != nil {
		t.Skipf("this platform's pipes take no deadline: %v", err)
	}
	for {
		if _, err := w.Write(make([]byte, 4096)); err != nil {
			break
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "python3", "fetch-image-sources.py", fx.manifest, "6.1.155", fx.config,
		filepath.Join(t.TempDir(), "sources"))
	cmd.Env = append(os.Environ(), "BILLET_SOURCES_LAUNCHPAD="+fx.srv.URL, "BILLET_SOURCES_PGDG="+fx.srv.URL,
		"BILLET_SOURCES_ADOPTIUM="+fx.srv.URL, "BILLET_SOURCES_KERNEL="+fx.srv.URL, "BILLET_SOURCES_PIN="+fx.pin,
		"BILLET_SOURCES_REVIEWED="+fx.reviewed, "BILLET_SOURCES_DEADLINE=2", "BILLET_SOURCES_GRACE=1",
		"BILLET_SOURCES_PROGRESS=3600")
	cmd.Stdout, cmd.Stderr = w, w
	err = cmd.Run()
	if ctx.Err() != nil {
		t.Fatalf("the fetch was still saying what failed a minute in, its output held")
	}
	exit := (*exec.ExitError)(nil)
	if !errors.As(err, &exit) || exit.ExitCode() != 3 {
		t.Errorf("the fetch ended %v, want the hard stop's status 3", err)
	}
}

// A SILENT ANSWER FAILS ITS ATTEMPT BY THE SOCKET'S TIMEOUT, AND IS ASKED AGAIN: a
// server that answers nothing the first time a file is asked for costs one
// timeout and a retry, and the fetch completes.
func TestASilentAnswerIsAskedAgainAfterItsTimeout(t *testing.T) {
	t.Parallel()

	fx := newSourceFixture(t)
	path := "/ubuntu/+archive/primary/+sourcefiles/hello/2.10-3/hello_2.10.orig.tar.gz"
	fx.srv.quiet(path, 1)
	began := time.Now()
	out, output, ok := fx.runInto(t, "6.1.155", filepath.Join(t.TempDir(), "sources"),
		"BILLET_SOURCES_TIMEOUT=1", "BILLET_SOURCES_DEADLINE=120")
	// A GUARD, NOT THE CONDITION: a fetcher that ignored its timeout would wait on the
	// silent answer for as long as the server held it.
	if took := time.Since(began); took > 60*time.Second {
		t.Errorf("a one-second timeout and one retry took %v", took)
	}
	if !ok {
		t.Fatalf("a fetch whose first answer was silent failed:\n%s", output)
	}
	got, err := os.ReadFile(filepath.Join(out, "hello_2.10-3", "hello_2.10.orig.tar.gz"))
	if err != nil || string(got) != "hello upstream" {
		t.Fatalf("the retried file holds %q (%v)", got, err)
	}
	asked := 0
	fx.srv.mu.Lock()
	for _, p := range fx.srv.asked {
		if p == path {
			asked++
		}
	}
	fx.srv.mu.Unlock()
	if asked != 2 {
		t.Errorf("the silent file was asked for %d times, want 2", asked)
	}
}

// THE FETCH SAYS AS IT GOES WHAT IT IS FETCHING: a progress line names each transfer
// in flight with what it has received, here one held for as long as the run lasts,
// so a line cannot fall between its start and its end.
func TestTheSourceFetchSaysWhatItIsFetching(t *testing.T) {
	t.Parallel()

	fx := newSourceFixture(t)
	path := "/ubuntu/+archive/primary/+sourcefiles/hello/2.10-3/hello_2.10.orig.tar.gz"
	fx.srv.hold(path, 5)
	_, output, ok := fx.runInto(t, "6.1.155", filepath.Join(t.TempDir(), "sources"),
		"BILLET_SOURCES_DEADLINE=5", "BILLET_SOURCES_TIMEOUT=60", "BILLET_SOURCES_PROGRESS=0.5")
	progress := strings.Index(output, "sources done after 0 minutes; fetching:")
	named := strings.Index(output, "hello 2.10-3: "+fx.srv.URL+path+", 5 bytes in")
	deadline := strings.Index(output, "passed its deadline")
	// ENDED BY ITS OWN DEADLINE, after a progress line had named the transfer.
	if ok || deadline < 0 || progress < 0 || named < progress || named > deadline {
		t.Errorf("no progress line named the transfer in flight before the deadline ended the run:\n%s", output)
	}
}

// A CHUNKED ANSWER BROKEN OFF IS A FAILED ATTEMPT, ASKED FOR AGAIN: http.client
// raises its own protocol error for one, which the fetcher retries as it does a
// dropped connection, rather than letting it end the run, or the deadline's watch.
func TestABrokenChunkedAnswerIsAskedForAgain(t *testing.T) {
	t.Parallel()

	fx := newSourceFixture(t)
	path := "/ubuntu/+archive/primary/+sourcefiles/hello/2.10-3/hello_2.10.orig.tar.gz"
	fx.srv.breakChunks(path, 1)
	out, output, ok := fx.runInto(t, "6.1.155", filepath.Join(t.TempDir(), "sources"))
	if !ok || strings.Contains(output, "Traceback") {
		t.Fatalf("a fetch whose first answer was broken off failed:\n%s", output)
	}
	got, err := os.ReadFile(filepath.Join(out, "hello_2.10-3", "hello_2.10.orig.tar.gz"))
	if err != nil || string(got) != "hello upstream" {
		t.Fatalf("the retried file holds %q (%v)", got, err)
	}
}

// A DESCRIPTION THAT IS NOT WHOLE IS ASKED FOR AGAIN, HOWEVER EXACT ITS FRAMING, AND
// ONE THAT IS WHOLE IS TAKEN: a 206 of the whole unsigned description, a signed one
// missing only its closing armor line, and a signed one cut at a checksum row after
// a blank first line are each a failed attempt, and the fetch takes the whole .dsc
// and both its files on the second; a whole signed one with CRLF line endings is
// taken on the first. Each first answer declares its length exactly.
func TestADescriptionThatIsNotWholeIsAskedForAgain(t *testing.T) {
	t.Parallel()

	const armor = "-----BEGIN PGP SIGNATURE-----\n\niQIzBAEBCgAdFiEE\n-----END PGP SIGNATURE-----\n"
	for name, tc := range map[string]struct {
		first  func(unsigned, signed string) (int, string)
		served func(unsigned, signed string) string
		asked  int
	}{
		"a 206 of the whole description": {
			first:  func(unsigned, _ string) (int, string) { return http.StatusPartialContent, unsigned },
			served: func(unsigned, _ string) string { return unsigned },
			asked:  2,
		},
		"a signed .dsc missing its closing armor line": {
			first: func(_, signed string) (int, string) {
				return http.StatusOK, strings.TrimSuffix(signed, "-----END PGP SIGNATURE-----\n")
			},
			served: func(_, signed string) string { return signed },
			asked:  2,
		},
		"a signed .dsc after a blank line, cut at a row": {
			first: func(_, signed string) (int, string) {
				rows := strings.Index(signed, "Checksums-Sha256:\n") + len("Checksums-Sha256:\n")
				return http.StatusOK, "\n" + signed[:rows+strings.Index(signed[rows:], "\n")+1]
			},
			served: func(_, signed string) string { return signed },
			asked:  2,
		},
		"a whole signed .dsc with CRLF endings": {
			served: func(_, signed string) string { return strings.ReplaceAll(signed, "\n", "\r\n") },
			asked:  1,
		},
		"a signed .dsc whose last line ends its signature indented": {
			first: func(_, signed string) (int, string) {
				return http.StatusOK, strings.Replace(signed, "\n-----END PGP SIGNATURE-----", "\n  -----END PGP SIGNATURE-----", 1)
			},
			served: func(_, signed string) string { return signed },
			asked:  2,
		},
		"a signed .dsc ending a signature it never opened": {
			first: func(_, signed string) (int, string) {
				return http.StatusOK, strings.Replace(signed, "-----BEGIN PGP SIGNATURE-----\n", "", 1)
			},
			served: func(_, signed string) string { return signed },
			asked:  2,
		},
		"a signed .dsc with text after its signature": {
			first:  func(_, signed string) (int, string) { return http.StatusOK, signed + "Files:\n" },
			served: func(_, signed string) string { return signed },
			asked:  2,
		},
		"a description whose second row is tab-indented": {
			served: func(unsigned, _ string) string {
				rows := strings.Index(unsigned, "Checksums-Sha256:\n") + len("Checksums-Sha256:\n")
				second := rows + strings.Index(unsigned[rows:], "\n") + 1
				return unsigned[:second] + "\t" + unsigned[second+1:]
			},
			asked: 1,
		},
		"a description with a row it cannot read": {
			first: func(unsigned, _ string) (int, string) {
				return http.StatusOK, strings.Replace(unsigned, "Checksums-Sha256:\n ", "Checksums-Sha256:\n not-a-digest ", 1)
			},
			served: func(unsigned, _ string) string { return unsigned },
			asked:  2,
		},
		"a description whose second row lost its indent": {
			first: func(unsigned, _ string) (int, string) {
				rows := strings.Index(unsigned, "Checksums-Sha256:\n") + len("Checksums-Sha256:\n")
				second := rows + strings.Index(unsigned[rows:], "\n") + 1
				return http.StatusOK, unsigned[:second] + unsigned[second+1:]
			},
			served: func(unsigned, _ string) string { return unsigned },
			asked:  2,
		},
		"a signed .dsc that lost its opening": {
			first: func(_, signed string) (int, string) {
				return http.StatusOK, strings.TrimPrefix(signed, "-----BEGIN PGP SIGNED MESSAGE-----\nHash: SHA512\n\n")
			},
			served: func(_, signed string) string { return signed },
			asked:  2,
		},
		"a checksum header that ran into its first row": {
			first: func(unsigned, _ string) (int, string) {
				return http.StatusOK, strings.Replace(unsigned, "Checksums-Sha256:\n ", "Checksums-Sha256: ", 1)
			},
			served: func(unsigned, _ string) string { return unsigned },
			asked:  2,
		},
		"a description with a dashed line inside its checksums": {
			first: func(unsigned, _ string) (int, string) {
				rows := strings.Index(unsigned, "Checksums-Sha256:\n") + len("Checksums-Sha256:\n")
				second := rows + strings.Index(unsigned[rows:], "\n") + 1
				return http.StatusOK, unsigned[:second] + "-----\n" + unsigned[second:]
			},
			served: func(unsigned, _ string) string { return unsigned },
			asked:  2,
		},
		"a description whose file name is not UTF-8": {
			first: func(unsigned, _ string) (int, string) {
				return http.StatusOK, strings.Replace(unsigned, "hello_2.10.orig.tar.gz", "hello_2.10.orig\xff.tar.gz", 1)
			},
			served: func(unsigned, _ string) string { return unsigned },
			asked:  2,
		},
		"a description with a field Debian allows the name of": {
			served: func(unsigned, _ string) string {
				return strings.Replace(unsigned, "Files:\n", "X-Built_For.Billet: yes\nFiles:\n", 1)
			},
			asked: 1,
		},
		"a description whose field names are in another case": {
			served: func(unsigned, _ string) string {
				return strings.Replace(strings.Replace(unsigned, "Files:\n", "files:\n", 1),
					"Checksums-Sha256:\n", "CHECKSUMS-SHA256:\n", 1)
			},
			asked: 1,
		},
		"a description of two paragraphs, a list in each": {
			first: func(unsigned, _ string) (int, string) {
				return http.StatusOK, strings.Replace(unsigned, "Files:\n", "\nFiles:\n", 1)
			},
			served: func(unsigned, _ string) string { return unsigned },
			asked:  2,
		},
		"a description with the same blank line in both lists": {
			first: func(unsigned, _ string) (int, string) {
				for _, field := range []string{"Checksums-Sha256:\n", "Files:\n"} {
					rows := strings.Index(unsigned, field) + len(field)
					second := rows + strings.Index(unsigned[rows:], "\n") + 1
					unsigned = unsigned[:second] + "\n" + unsigned[second:]
				}
				return http.StatusOK, unsigned
			},
			served: func(unsigned, _ string) string { return unsigned },
			asked:  2,
		},
		"a description with a blank line between its checksums": {
			first: func(unsigned, _ string) (int, string) {
				rows := strings.Index(unsigned, "Checksums-Sha256:\n") + len("Checksums-Sha256:\n")
				second := rows + strings.Index(unsigned[rows:], "\n") + 1
				return http.StatusOK, unsigned[:second] + "\n" + unsigned[second:]
			},
			served: func(unsigned, _ string) string { return unsigned },
			asked:  2,
		},
		"an empty answer": {
			first:  func(_, _ string) (int, string) { return http.StatusOK, "" },
			served: func(unsigned, _ string) string { return unsigned },
			asked:  2,
		},
	} {
		fx := newSourceFixture(t)
		dsc := "/ubuntu/+archive/primary/+sourcefiles/hello/2.10-3/hello_2.10-3.dsc"
		fx.srv.mu.Lock()
		unsigned := fx.srv.files[dsc]
		fx.srv.mu.Unlock()
		signed := "-----BEGIN PGP SIGNED MESSAGE-----\nHash: SHA512\n\n" + unsigned + armor
		fx.srv.serve(dsc, tc.served(unsigned, signed))
		if tc.first != nil {
			status, body := tc.first(unsigned, signed)
			fx.srv.answerOnce(dsc, status, body)
		}

		out, output, ok := fx.runInto(t, "6.1.155", filepath.Join(t.TempDir(), "sources"))
		if !ok {
			t.Errorf("%s: the fetch failed:\n%s", name, output)

			continue
		}
		for _, file := range []string{"hello_2.10-3.debian.tar.xz", "hello_2.10.orig.tar.gz"} {
			if _, err := os.Stat(filepath.Join(out, "hello_2.10-3", file)); err != nil {
				t.Errorf("%s: %s was not fetched: %v", name, file, err)
			}
		}
		if asked := fx.srv.timesAsked(dsc); asked != tc.asked {
			t.Errorf("%s: the .dsc was asked for %d times, want %d", name, asked, tc.asked)
		}
		kept, err := os.ReadFile(filepath.Join(out, "hello_2.10-3", "hello_2.10-3.dsc"))
		if err != nil || string(kept) != tc.served(unsigned, signed) {
			t.Errorf("%s: the .dsc kept is not the whole one served (%v)", name, err)
		}
	}
}

// A DESCRIPTION CUT SHORT IS ASKED FOR AGAIN, NEVER READ AS A SHORTER ONE: a .dsc
// whose answer ends after its first checksum row, though it declared more, still
// parses, and would name one file of two; the fetcher refuses the short body as a
// failed attempt, asks again, and fetches both.
func TestADescriptionCutShortIsAskedForAgain(t *testing.T) {
	t.Parallel()

	fx := newSourceFixture(t)
	dsc := "/ubuntu/+archive/primary/+sourcefiles/hello/2.10-3/hello_2.10-3.dsc"
	fx.srv.mu.Lock()
	body := fx.srv.files[dsc]
	fx.srv.mu.Unlock()
	// CUT BY ITS LAST BYTE ALONE: both file lists are whole and agree, so only the
	// answer's own length says it is short.
	if !strings.HasSuffix(body, "\n") || !strings.Contains(body, "Files:\n ") {
		t.Fatalf("the fixture's .dsc is not one whose last byte its lists can lose:\n%s", body)
	}
	fx.srv.shorten(dsc, 1, len(body)-1)

	out, output, ok := fx.runInto(t, "6.1.155", filepath.Join(t.TempDir(), "sources"))
	if !ok {
		t.Fatalf("a fetch whose first .dsc was cut short failed:\n%s", output)
	}
	for _, name := range []string{"hello_2.10-3.debian.tar.xz", "hello_2.10.orig.tar.gz"} {
		if _, err := os.Stat(filepath.Join(out, "hello_2.10-3", name)); err != nil {
			t.Errorf("%s was not fetched after its .dsc was cut short: %v\n%s", name, err, output)
		}
	}
	asked := 0
	fx.srv.mu.Lock()
	for _, p := range fx.srv.asked {
		if p == dsc {
			asked++
		}
	}
	fx.srv.mu.Unlock()
	if asked != 2 {
		t.Errorf("the cut .dsc was asked for %d times, want 2", asked)
	}
}
