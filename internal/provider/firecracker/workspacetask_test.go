package firecracker

import (
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/junioryono/billet/internal/guesthold"
)

// A FORK WHOSE PROOF SAYS ITS GUEST TAKES NO TASK IS REFUSED ITS PROMPT BEFORE IT IS RELEASED
// (#1321): its golden would start its agent asked nothing, so the start fails naming the
// golden to build again and the fork is ended; the same golden without a prompt starts.
func TestAForkThatTakesNoTaskIsRefusedItsPrompt(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		revision int
		prompt   string
		refused  error
	}{
		"an older golden asked a prompt": {guesthold.ForkRevision, "Fix the flaky test.", errTaskUnsupported},
		"an older golden asked nothing":  {guesthold.ForkRevision, "", nil},
		"a golden that takes a task but neither trusts nor identifies, asked a prompt": {guesthold.UnattendedRevision - 1,
			"Fix the flaky test.", errUnattendedUnsupported},
		"a golden that takes a task but neither trusts nor identifies, asked nothing": {guesthold.UnattendedRevision - 1,
			"", nil},
		"this billet's golden asked a prompt": {guesthold.UnattendedRevision, "Fix the flaky test.", nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h, _, launch := homeHarness(t)

			var released atomic.Int32

			h.hold.mu.Lock()
			h.hold.revision = c.revision
			h.hold.beforeRelease = func(string) { released.Add(1) }
			h.hold.mu.Unlock()

			spec := aHomeSpec(t)
			spec.Workspace.AgentConversation = "550e8400-e29b-41d4-a716-446655440000"
			spec.Workspace.AgentPrompt = c.prompt

			_, err := launch(spec)

			refused := c.refused != nil

			switch {
			case refused && (!errors.Is(err, c.refused) || !strings.Contains(err.Error(), "build the golden again")):
				t.Errorf("the start answered %v, want %v", err, c.refused)
			case !refused && err != nil:
				t.Errorf("the start answered %v, want it started", err)
			}

			if _, found, ferr := h.p.Find(t.Context(), theInstance); ferr != nil || found == refused {
				t.Errorf("the fork is found %t (%v), want %t", found, ferr, !refused)
			}

			// A REFUSED FORK IS NEVER RELEASED, so its agent never starts.
			if want := map[bool]int32{true: 0, false: 1}[refused]; released.Load() != want {
				t.Errorf("the fork was released %d times, want %d", released.Load(), want)
			}
		})
	}
}

// THE OWNER'S GITHUB ID REACHES THE GUEST BESIDE THEIR LOGIN (#1521), from which it gives git
// their identity; a workspace with no id recorded is given none.
func TestTheOwnersIDReachesTheMetadataBesideTheirLogin(t *testing.T) {
	t.Parallel()

	for name, id := range map[string]int64{"recorded": 583231, "none recorded": 0} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, r, launch := homeHarness(t)

			spec := aHomeSpec(t)
			spec.Workspace.Owner, spec.Workspace.OwnerID = "octocat", id

			if _, err := launch(spec); err != nil {
				t.Fatalf("LaunchWorkspace: %v", err)
			}

			body, ok := r.vmm().bodyPut("/mmds")
			if !ok {
				t.Fatal("the restore placed no metadata")
			}

			if got := metadataValue(body, "owner"); got != "octocat" {
				t.Errorf("the metadata names the owner %q", got)
			}

			got, has := billetKeys(body)["owner-id"]

			switch {
			case id > 0 && got != "583231":
				t.Errorf("the metadata names the owner's id %v, want 583231 as a string", got)
			case id == 0 && has:
				t.Errorf("a workspace with no id recorded was given one: %v", got)
			}
		})
	}
}

// A SCHEDULED RUN'S TASK REACHES ITS GUEST'S METADATA ONLY WHERE ITS CONVERSATION BEGINS
// (#1321): the prompt and the mode beside a conversation begun, characters JSON escapes
// among them; neither beside one resumed.
func TestATasksPromptReachesTheMetadataOnlyWhereItsConversationBegins(t *testing.T) {
	t.Parallel()

	for name, resume := range map[string]bool{"begun": false, "resumed": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, r, launch := homeHarness(t)

			spec := aHomeSpec(t)
			spec.Workspace.AgentConversation, spec.Workspace.AgentResume = "550e8400-e29b-41d4-a716-446655440000",
				resume
			spec.Workspace.AgentPrompt, spec.Workspace.AgentPermissionMode = "Fix <it> & \"quote\"\n", "acceptEdits"

			if _, err := launch(spec); err != nil {
				t.Fatalf("LaunchWorkspace: %v", err)
			}

			body, ok := r.vmm().bodyPut("/mmds")
			if !ok {
				t.Fatal("the restore placed no metadata")
			}

			prompt, mode := metadataValue(body, "agent-prompt"), metadataValue(body, "agent-permission-mode")
			_, hasPrompt := billetKeys(body)["agent-prompt"]

			switch {
			case !resume && (prompt != spec.Workspace.AgentPrompt || mode != "acceptEdits"):
				t.Errorf("a begun conversation's metadata asks %q in mode %q, want the task as sent", prompt, mode)
			case resume && (hasPrompt || mode != ""):
				t.Errorf("a resumed conversation's metadata asks %q in mode %q, want nothing", prompt, mode)
			}
		})
	}
}
