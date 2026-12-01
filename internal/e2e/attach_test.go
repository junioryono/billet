package e2e

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/guestattach"
	"github.com/junioryono/billet/internal/ops/ws"
	"github.com/junioryono/billet/internal/relay"
	"github.com/junioryono/billet/internal/workspace"
)

// THE OWNER'S `billet ws attach` REACHES THEIR WORKSPACE'S TERMINAL THROUGH THE EDGE AND
// THE NODE'S RELAY CHANNEL (#511, ADR-040), and a suspend ends it.
//
// The real command line, signed in through the edge's authorisation server as #517's
// suite signs it in, attaches to a running workspace: what it types reaches the guest's
// terminal, the guest's largest frame and its output come back to it, and the shell's exit
// status is the command's. A second attach, to a terminal that never exits, is ended by a
// suspend: the edge closes it as moved, the command reads the workspace again, and stops
// because it no longer runs.
func TestTheOwnersCLIAttachesToTheirWorkspace(t *testing.T) {
	o := newOwnerStack(t)
	stop := o.run(t)
	defer stop()

	buildGolden(t, o.stack)

	b := o.browser(t)

	status, session := b.signIn()
	if status != http.StatusSeeOther || session == nil {
		t.Fatalf("octocat's sign-in: %d", status)
	}

	out := &lockedBuffer{}
	env := wsEnv(t, out)
	loginDone := make(chan error, 1)

	go func() {
		loginDone <- ws.Run(t.Context(), env, []string{"login", "--server", o.origin, "--ca-file", o.certPath,
			"--no-browser"})
	}()

	var start string

	waitUntil(t, "login to print the address", func() bool {
		start = printedStart.FindString(out.String())

		return start != ""
	})

	back := b.approve(openStart(t, start), session)

	resp, err := http.Get(back) //nolint:noctx // the person's browser following the edge's redirect
	if err != nil {
		t.Fatalf("the browser returning to the command: %v", err)
	}
	_ = resp.Body.Close()

	select {
	case err := <-loginDone:
		if err != nil {
			t.Fatalf("login: %v\n%s", err, out)
		}
	case <-time.After(time.Minute):
		t.Fatalf("login did not end after its approval:\n%s", out)
	}

	printed, err := wsRun(t, env, "new", "--repository", "acme/test", "--name", "attached", "--wait",
		"--timeout", "2m", "--json")
	if err != nil {
		t.Fatalf("ws new: %v\n%s", err, printed)
	}

	id := workspaceID(t, printed)

	// THE GUEST'S TERMINAL: it reads what was typed, answers with a frame of the largest
	// size and a line, and exits 7.
	big := bytes.Repeat([]byte("x"), relay.MaxFrame)
	o.host.ServeGuest(id, guestattach.Port, func(conn net.Conn) {
		defer func() { _ = conn.Close() }()

		for {
			f, err := relay.ReadFrame(conn)
			if err != nil {
				return
			}

			if f.Kind == relay.KindData && strings.Contains(string(f.Payload), "ping") {
				break
			}
		}

		if relay.WriteFrame(conn, relay.KindData, big) != nil ||
			relay.WriteFrame(conn, relay.KindData, []byte("pong from the guest\n")) != nil ||
			relay.WriteFrame(conn, relay.KindExit, []byte{0, 0, 0, 7}) != nil {
			return
		}

		_, _ = io.Copy(io.Discard, conn) //nolint:errcheck // the guest drains until the edge closes it
	})

	shown := &lockedBuffer{}
	attachEnv := cli.Env{Stdout: shown, Stderr: shown, Stdin: strings.NewReader("ping\n"), Getenv: env.Getenv}

	err = ws.Run(t.Context(), attachEnv, []string{"attach", id})
	if exit, ok := errors.AsType[*cli.ExitError](err); !ok || exit.Code != 7 {
		t.Fatalf("ws attach ended with %v, want the shell's status 7:\n%s", err, shown)
	}

	if text := shown.String(); !strings.Contains(text, "pong from the guest") ||
		strings.Count(text, "x") < relay.MaxFrame {
		t.Errorf("ws attach showed %d bytes without the guest's whole answer", len(text))
	}

	// A SUSPEND ENDS AN OPEN TERMINAL: the guest's next terminal never exits.
	reached := make(chan struct{}, 1)
	o.host.ServeGuest(id, guestattach.Port, func(conn net.Conn) {
		defer func() { _ = conn.Close() }()

		if relay.WriteFrame(conn, relay.KindData, []byte("ready\n")) != nil {
			return
		}

		reached <- struct{}{}
		_, _ = io.Copy(io.Discard, conn) //nolint:errcheck // the guest drains until the edge closes it
	})

	held, stdin := io.Pipe()
	defer func() { _ = stdin.Close() }()

	ended := make(chan error, 1)

	go func() {
		ended <- ws.Run(t.Context(), cli.Env{Stdout: &lockedBuffer{}, Stderr: shown, Stdin: held,
			Getenv: env.Getenv}, []string{"attach", id})
	}()

	select {
	case <-reached:
	case <-time.After(time.Minute):
		t.Fatalf("the second attach never reached the guest:\n%s", shown)
	}

	if err := o.scheduler.Workspaces().Request(t.Context(), id, workspace.RequestSuspend, "octocat"); err != nil {
		t.Fatalf("suspend: %v", err)
	}

	select {
	case err := <-ended:
		if err == nil || !strings.Contains(err.Error(), "attach reaches a running one") {
			t.Fatalf("ws attach to a suspended workspace ended with %v, want it told the workspace no longer runs:\n%s",
				err, shown)
		}
	case <-time.After(time.Minute):
		t.Fatalf("a suspend did not end the open terminal:\n%s", shown)
	}

	if !strings.Contains(shown.String(), "the workspace moved") {
		t.Errorf("the command was not told the workspace moved:\n%s", shown)
	}
}

// workspaceID is the id `billet ws new --json` printed.
func workspaceID(t *testing.T, printed string) string {
	t.Helper()

	var created api.WorkspaceResponse
	if err := json.Unmarshal([]byte(printed), &created); err != nil || workspace.CheckID(created.ID) != nil {
		t.Fatalf("ws new printed no workspace: %s", printed)
	}

	return created.ID
}
