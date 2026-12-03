package firecracker

import "testing"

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
