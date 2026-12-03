package mcp

import (
	"context"
	"net/http"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/webauth"
)

// The schedule tools' arguments (#1321).
type (
	scheduleListArgs struct {
		All bool `json:"all,omitempty" jsonschema:"true includes deleted schedules"`
	}
	scheduleIDArgs struct {
		ID string `json:"id" jsonschema:"the schedule's id, 32 lowercase hexadecimal digits"`
	}
	scheduleRunArgs struct {
		ID  string `json:"id" jsonschema:"the schedule's id, 32 lowercase hexadecimal digits"`
		Run string `json:"run" jsonschema:"the run's id, 32 lowercase hexadecimal digits"`
	}
	scheduleEditArgs struct {
		ID   string           `json:"id" jsonschema:"the schedule's id, 32 lowercase hexadecimal digits"`
		Edit api.ScheduleEdit `json:"edit" jsonschema:"each member given replaces the schedule's; paused pauses or resumes it"`
	}
)

// answer is a schedule operation's answer as a tool's: its error as one refusal.
func answer[Out any](out Out, err error) (Out, *api.Refusal) {
	return out, api.RefusalOf(err)
}

// refuseBypass refuses the mode that lets an unattended agent do anything, asked through MCP:
// a tool call may be an agent's own, reading what someone else wrote, so a schedule that
// runs one with every permission is set only by its owner's own command line or API call.
func refuseBypass(mode string) *api.Refusal {
	if mode != api.PermissionBypass {
		return nil
	}

	return &api.Refusal{Status: http.StatusForbidden, Code: api.CodeForbidden,
		Message: "a schedule's bypassPermissions mode is set only from billet ws schedule or the API, never " +
			"through MCP"}
}

// refuseBypassSchedule refuses, through MCP, to fire a schedule in bypassPermissions: what it
// asks was set by its owner's own hand, and is fired at its slots or by that hand alone.
func refuseBypassSchedule(ctx context.Context, ops *api.ScheduleOps, g *webauth.Grant, id string) *api.Refusal {
	s, err := ops.Get(ctx, g, id)
	if err != nil {
		return api.RefusalOf(err)
	}

	return refuseBypass(s.PermissionMode)
}

// refuseBypassEdit refuses, through MCP, an edit that leaves a schedule in bypassPermissions
// with anything else of it changed: what such a schedule asks is set only by its owner's own
// hand. Pausing it, or moving it to another mode, is never refused.
func refuseBypassEdit(ctx context.Context, ops *api.ScheduleOps, g *webauth.Grant, id string,
	edit api.ScheduleEdit,
) *api.Refusal {
	if edit.PermissionMode != nil {
		return refuseBypass(*edit.PermissionMode)
	}

	if edit.Paused != nil && *edit.Paused && edit == (api.ScheduleEdit{Paused: edit.Paused}) {
		return nil
	}

	return refuseBypassSchedule(ctx, ops, g, id)
}

// scheduleTools is the table of the schedule tools, over ops: a person's own schedules, each
// opening a workspace of a repository and starting its coding agent on a prompt at each slot
// of its rule (#1321).
func scheduleTools(ops *api.ScheduleOps) []tool {
	return []tool{
		add(sdk.Tool{Name: "list_schedules", Description: "List your own schedules, by name: each one's rule as " +
			"the editor reads it and its next run.",
			Annotations: &sdk.ToolAnnotations{Title: "List schedules", ReadOnlyHint: true,
				OpenWorldHint: boolPtr(false)}},
			func(ctx context.Context, g *webauth.Grant, in scheduleListArgs) (api.ScheduleList, *api.Refusal) {
				return answer(ops.List(ctx, g, in.All))
			}),
		add(sdk.Tool{Name: "get_schedule", Description: "Show one of your schedules.",
			Annotations: &sdk.ToolAnnotations{Title: "Inspect a schedule", ReadOnlyHint: true,
				OpenWorldHint: boolPtr(false)}},
			func(ctx context.Context, g *webauth.Grant, in scheduleIDArgs) (api.ScheduleResponse, *api.Refusal) {
				return answer(ops.Get(ctx, g, in.ID))
			}),
		add(sdk.Tool{Name: "create_schedule", Description: "Create a schedule of a repository you may write to: " +
			"at each slot of its rule (every 1 to 12 days, weeks or months, at a half hour in the deployment's " +
			"timezone) a workspace of it is opened and its coding agent, Claude Code, asked the prompt in the " +
			"permission mode named; the default mode waits for an approval nobody gives an unattended run. The " +
			"run ends when its agent finishes or its time limit passes, and its workspace by the end policy. " +
			"bypassPermissions is set only from billet ws schedule or the API, never here.",
			Annotations: &sdk.ToolAnnotations{Title: "Create a schedule", DestructiveHint: boolPtr(true),
				OpenWorldHint: boolPtr(false)}},
			func(ctx context.Context, g *webauth.Grant, in api.ScheduleRequest) (api.ScheduleResponse, *api.Refusal) {
				if r := refuseBypass(in.PermissionMode); r != nil {
					return api.ScheduleResponse{}, r
				}

				return answer(ops.Create(ctx, g, in))
			}),
		add(sdk.Tool{Name: "update_schedule", Description: "Change, pause or resume one of your schedules; a " +
			"changed rule counts its intervals from now. bypassPermissions is set only from billet ws schedule or " +
			"the API, never here.",
			Annotations: &sdk.ToolAnnotations{Title: "Change a schedule", DestructiveHint: boolPtr(true),
				OpenWorldHint: boolPtr(false)}},
			func(ctx context.Context, g *webauth.Grant, in scheduleEditArgs) (api.ScheduleResponse, *api.Refusal) {
				if r := refuseBypassEdit(ctx, ops, g, in.ID, in.Edit); r != nil {
					return api.ScheduleResponse{}, r
				}

				return answer(ops.Edit(ctx, g, in.ID, in.Edit))
			}),
		add(sdk.Tool{Name: "run_schedule_now", Description: "Fire one of your schedules now; the run is recorded " +
			"whatever your quotas say, and list_schedule_runs says what became of it.",
			Annotations: &sdk.ToolAnnotations{Title: "Run a schedule now", DestructiveHint: boolPtr(false),
				OpenWorldHint: boolPtr(false)}},
			func(ctx context.Context, g *webauth.Grant, in scheduleIDArgs) (api.RunResponse, *api.Refusal) {
				if r := refuseBypassSchedule(ctx, ops, g, in.ID); r != nil {
					return api.RunResponse{}, r
				}

				return answer(ops.RunNow(ctx, g, in.ID))
			}),
		add(sdk.Tool{Name: "delete_schedule", Description: "Delete one of your schedules: it fires nothing " +
			"again, and its runs' history is kept.",
			Annotations: &sdk.ToolAnnotations{Title: "Delete a schedule", DestructiveHint: boolPtr(true),
				OpenWorldHint: boolPtr(false)}},
			func(ctx context.Context, g *webauth.Grant, in scheduleIDArgs) (api.ScheduleResponse, *api.Refusal) {
				return answer(ops.Delete(ctx, g, in.ID))
			}),
		add(sdk.Tool{Name: "list_schedule_runs", Description: "List one of your schedules' runs, newest first: " +
			"each one's outcome, its workspace and the Remote Control session claude.ai/code lists it as, the " +
			"branch its guest said its checkout was on, and the pull request GitHub says it opened.",
			Annotations: &sdk.ToolAnnotations{Title: "List a schedule's runs", ReadOnlyHint: true,
				OpenWorldHint: boolPtr(false)}},
			func(ctx context.Context, g *webauth.Grant, in scheduleIDArgs) (api.RunList, *api.Refusal) {
				return answer(ops.Runs(ctx, g, in.ID))
			}),
		add(sdk.Tool{Name: "get_schedule_run", Description: "Show one run of one of your schedules.",
			Annotations: &sdk.ToolAnnotations{Title: "Inspect a scheduled run", ReadOnlyHint: true,
				OpenWorldHint: boolPtr(false)}},
			func(ctx context.Context, g *webauth.Grant, in scheduleRunArgs) (api.RunResponse, *api.Refusal) {
				return answer(ops.Run(ctx, g, in.ID, in.Run))
			}),
	}
}
