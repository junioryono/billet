// Package mcp is the control plane's MCP endpoint (ADR-017, #517): the tools an
// agent uses to list, create, fork, inspect, suspend, resume and remove its
// person's own workspaces, served at /mcp behind the edge.
//
// THE ONLY IMPORTER OF THE MCP SDK (github.com/modelcontextprotocol/go-sdk),
// which depguard holds, as internal/scaleset is the only importer of the scale-set
// client: the SDK's types stop here.
//
// EVERY CALL IS AUTHORISED BY THE EDGE'S GRANT, NEVER BY AN SDK SESSION. The
// handler is stateless: no Mcp-Session-Id is issued or read, and a server is built
// for each request, closed over the grant the edge put in that request's context,
// so a tool never acts for anybody but the person whose token the request carried.
// What a tool may do is decided by internal/api's WorkspaceOps, the same code the
// HTTP routes call.
package mcp

import (
	"context"
	"net/http"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/webauth"
)

// maxBody bounds a request's body: a tool call names a workspace and a few words.
const maxBody = 64 << 10

// instructions is what a client is told the server is for.
const instructions = "These tools act on your own billet workspaces: long-lived VMs, each holding a checkout of " +
	"one repository with its application running. A workspace is created from a golden snapshot of its " +
	"repository, and only you may see or change yours. Creating, forking and resuming a workspace each " +
	"check with GitHub that you may write to its repository. Suspending and removing happen only when you " +
	"ask; the control plane carries a request out and get_workspace says where it got."

// Handler is the MCP endpoint over ops, for the edge to serve behind its
// authentication. version names this billet to a client.
//
// DNS REBINDING IS THE EDGE'S TO REFUSE, by the request's Origin against the public
// origin; the SDK's own check is off because it refuses every request on a loopback
// listener whose Host is not loopback, which is every request through the
// TLS-terminating proxy on the same host that ADR-035 recommends.
func Handler(ops *api.WorkspaceOps, schedules *api.ScheduleOps, version string) http.Handler {
	return sdk.NewStreamableHTTPHandler(func(r *http.Request) *sdk.Server {
		g, ok := webauth.GrantFrom(r.Context())
		if !ok {
			return nil
		}

		return newServer(ops, schedules, g, version)
	}, &sdk.StreamableHTTPOptions{Stateless: true, JSONResponse: true, DisableLocalhostProtection: true,
		MaxRequestBodyBytes: maxBody})
}

// newServer is one request's server: every tool of the table, acting for g.
func newServer(ops *api.WorkspaceOps, schedules *api.ScheduleOps, g *webauth.Grant, version string) *sdk.Server {
	s := sdk.NewServer(&sdk.Implementation{Name: "billet", Title: "billet workspaces", Version: version},
		&sdk.ServerOptions{Instructions: instructions})

	for _, t := range append(tools(ops), scheduleTools(schedules)...) {
		t(s, g)
	}

	return s
}

// tool adds one tool to a request's server, acting for its grant.
type tool func(*sdk.Server, *webauth.Grant)

// add is one tool: its definition and the operation it calls, typed, with a
// refusal answered as the tool's error in billet's words rather than as a protocol
// error, and the call ending when the grant does.
func add[In, Out any](def sdk.Tool, call func(context.Context, *webauth.Grant, In) (Out, *api.Refusal)) tool {
	return func(s *sdk.Server, g *webauth.Grant) {
		t := def
		sdk.AddTool(s, &t, func(ctx context.Context, _ *sdk.CallToolRequest, in In) (*sdk.CallToolResult, Out, error) {
			ctx, cancel := g.Bind(ctx)
			defer cancel()

			out, refused := call(ctx, g, in)
			if refused != nil {
				var none Out

				return nil, none, refusal{refused}
			}

			return nil, out, nil
		})
	}
}

// refusal is a tool's error: billet's words, and the code a program reads.
type refusal struct{ r *api.Refusal }

func (e refusal) Error() string { return e.r.Code + ": " + e.r.Message }

func boolPtr(b bool) *bool { return &b }

// The tools' arguments.
type (
	listArgs struct {
		All    bool `json:"all,omitempty" jsonschema:"true includes destroyed and failed workspaces"`
		Shared bool `json:"shared,omitempty" jsonschema:"true lists the workspaces others shared with you instead of your own"`
	}
	shareArgs struct {
		ID      string `json:"id" jsonschema:"the workspace's id, 32 lowercase hexadecimal digits"`
		Login   string `json:"login,omitempty" jsonschema:"the GitHub login of the person to share it with; leave out with writers"`
		Writers bool   `json:"writers,omitempty" jsonschema:"true shares it with everyone GitHub says may write its repository, each proved when they use it"`
		Role    string `json:"role" jsonschema:"viewer (the workspace and its previews) or collaborator (a terminal too, which drives its agent on your sign-in, reads and writes your home and reads the workspace's secrets)"`
		Ack     bool   `json:"acknowledge_owner_access,omitempty" jsonschema:"true, and required, for a collaborator: the owner acknowledges a collaborator drives their agent on their sign-in, can read and write their home and read every secret the workspace receives, and that what they leave there keeps running after they are revoked"`
	}
	unshareArgs struct {
		ID       string `json:"id" jsonschema:"the workspace's id, 32 lowercase hexadecimal digits"`
		Login    string `json:"login,omitempty" jsonschema:"the GitHub login the share names; give this, github_id or writers"`
		GitHubID int64  `json:"github_id,omitempty" jsonschema:"GitHub's id for the person the share names, as get_workspace shows it; what a login renamed and taken cannot confuse"`
		Writers  bool   `json:"writers,omitempty" jsonschema:"true revokes the share with everyone who may write its repository"`
	}
	idArgs struct {
		ID string `json:"id" jsonschema:"the workspace's id, 32 lowercase hexadecimal digits"`
	}
	removeArgs struct {
		ID      string `json:"id" jsonschema:"the workspace's id, 32 lowercase hexadecimal digits"`
		Discard bool   `json:"discard,omitempty" jsonschema:"true removes it whatever its checkout holds that is nowhere else; without it, uncommitted changes, unpushed commits or a checkout that cannot be read refuse the removal"`
	}
	createArgs struct {
		Repository      string  `json:"repository,omitempty" jsonschema:"the repository, owner/name; may be left out with resume, which is resumed in its own workspace's repository"`
		Name            string  `json:"name" jsonschema:"a lowercase DNS label naming the workspace"`
		Golden          string  `json:"golden,omitempty" jsonschema:"the golden to start from; empty is the newest of the repository"`
		Ref             string  `json:"ref,omitempty" jsonschema:"the branch, tag or whole commit the checkout is cloned at; empty is the repository's default branch, or with resume the branch its workspace's guest last said it was on"`
		Resume          *string `json:"resume,omitempty" jsonschema:"a conversation of yours, by its id (a UUID), that the new workspace's agent resumes; one none of your open workspaces still holds"`
		AcceptUnsettled bool    `json:"accept_unsettled,omitempty" jsonschema:"with resume, go on from what your home holds of a conversation whose workspace was stopped before its home was written back, whose latest turns may be missing; without it, such a resume is refused"`
	}
	forkArgs struct {
		ID     string `json:"id" jsonschema:"the id of the running workspace to fork"`
		Name   string `json:"name" jsonschema:"a lowercase DNS label naming the fork"`
		Branch string `json:"branch,omitempty" jsonschema:"the fork's new branch; empty is billet/<name>"`
	}
)

// tools is the table of every tool, in the order a client lists them. A tool
// that rides the relay (exec, sync, port-forward, screen) is a row like these,
// added once the edge serves its stream (#511).
func tools(ops *api.WorkspaceOps) []tool {
	return []tool{
		add(sdk.Tool{Name: "list_workspaces", Description: "List your own workspaces, newest first, or with " +
			"shared those others shared with you.",
			Annotations: &sdk.ToolAnnotations{Title: "List workspaces", ReadOnlyHint: true,
				OpenWorldHint: boolPtr(false)}},
			func(ctx context.Context, g *webauth.Grant, in listArgs) (api.WorkspaceList, *api.Refusal) {
				if in.Shared {
					return ops.ListShared(ctx, g, in.All)
				}

				return ops.List(ctx, g, in.All)
			}),
		add(sdk.Tool{Name: "get_workspace", Description: "Show one of your workspaces, or one shared with you: " +
			"its state, any request not yet carried out, the role you reach it as, and, while it runs, what its " +
			"coding agent is doing as its guest reports it (agent: whether its session is up and what its hooks " +
			"last recorded; unknown, with why, when the guest could not be asked).",
			Annotations: &sdk.ToolAnnotations{Title: "Inspect a workspace", ReadOnlyHint: true,
				OpenWorldHint: boolPtr(false)}},
			func(ctx context.Context, g *webauth.Grant, in idArgs) (api.WorkspaceResponse, *api.Refusal) {
				return ops.Get(ctx, g, in.ID)
			}),
		add(sdk.Tool{Name: "create_workspace", Description: "Create a workspace of a repository you may write " +
			"to, from its newest golden or the one named, its checkout a clone of the repository at the ref named " +
			"or its default branch. With resume, its agent resumes that conversation of yours, one a removed " +
			"workspace held, never --continue. The control plane starts it; get_workspace says when it runs, what " +
			"became of its clone, and which conversation its agent was asked to start on.",
			Annotations: &sdk.ToolAnnotations{Title: "Create a workspace", DestructiveHint: boolPtr(false),
				OpenWorldHint: boolPtr(false)}},
			func(ctx context.Context, g *webauth.Grant, in createArgs) (api.WorkspaceResponse, *api.Refusal) {
				return ops.Create(ctx, g, api.CreateWorkspaceRequest{Repository: in.Repository, Name: in.Name,
					Golden: in.Golden, Ref: in.Ref, Resume: in.Resume, AcceptUnsettled: in.AcceptUnsettled})
			}),
		add(sdk.Tool{Name: "fork_workspace", Description: "Fork one of your running workspaces: a new workspace " +
			"with a copy of its checkout, on a branch of its own.",
			Annotations: &sdk.ToolAnnotations{Title: "Fork a workspace", DestructiveHint: boolPtr(false),
				OpenWorldHint: boolPtr(false)}},
			func(ctx context.Context, g *webauth.Grant, in forkArgs) (api.WorkspaceResponse, *api.Refusal) {
				return ops.Fork(ctx, g, in.ID, api.ForkWorkspaceRequest{Name: in.Name, Branch: in.Branch})
			}),
		add(sdk.Tool{Name: "suspend_workspace", Description: "Suspend one of your running workspaces: its " +
			"memory and disks are kept and its compute released, until you resume it.",
			Annotations: &sdk.ToolAnnotations{Title: "Suspend a workspace", DestructiveHint: boolPtr(false),
				IdempotentHint: true, OpenWorldHint: boolPtr(false)}},
			func(ctx context.Context, g *webauth.Grant, in idArgs) (api.WorkspaceResponse, *api.Refusal) {
				return ops.Suspend(ctx, g, in.ID)
			}),
		add(sdk.Tool{Name: "resume_workspace", Description: "Resume one of your suspended workspaces.",
			Annotations: &sdk.ToolAnnotations{Title: "Resume a workspace", DestructiveHint: boolPtr(false),
				IdempotentHint: true, OpenWorldHint: boolPtr(false)}},
			func(ctx context.Context, g *webauth.Grant, in idArgs) (api.WorkspaceResponse, *api.Refusal) {
				return ops.Resume(ctx, g, in.ID)
			}),
		add(sdk.Tool{Name: "remove_workspace", Description: "Ask to remove one of your workspaces for good: its VM is " +
			"stopped and its checkout discarded, and the workspace's state and storage say how its removal ended. " +
			"Refused while the checkout holds uncommitted changes or commits not on the " +
			"remote, or while what it holds cannot be read, unless discard is true; suspend_workspace keeps everything. " +
			"Without discard the checkout is read again, its writes held, when the removal is carried out, and the " +
			"removal is refused if it changed: get_workspace's removal_refusal then says why, and the workspace runs on.",
			Annotations: &sdk.ToolAnnotations{Title: "Remove a workspace", DestructiveHint: boolPtr(true),
				IdempotentHint: true, OpenWorldHint: boolPtr(false)}},
			func(ctx context.Context, g *webauth.Grant, in removeArgs) (api.WorkspaceResponse, *api.Refusal) {
				return ops.Remove(ctx, g, in.ID, in.Discard)
			}),
		add(sdk.Tool{Name: "share_workspace", Description: "Share one of your workspaces with a person by their " +
			"GitHub login, or with everyone who may write its repository, as viewer (the workspace and its " +
			"previews) or collaborator (a terminal too). A collaborator drives your agent on your sign-in, can read " +
			"and write your home and read every secret the workspace receives, and what they leave there keeps " +
			"running after they are revoked; a collaborator share needs acknowledge_owner_access, which only the " +
			"person whose workspace it is should give. A person must have signed in to this control plane, and " +
			"GitHub must say they may read the repository, or write it for a collaborator.",
			Annotations: &sdk.ToolAnnotations{Title: "Share a workspace", DestructiveHint: boolPtr(true),
				IdempotentHint: true, OpenWorldHint: boolPtr(true)}},
			func(ctx context.Context, g *webauth.Grant, in shareArgs) (api.ShareResponse, *api.Refusal) {
				return ops.Share(ctx, g, in.ID, api.ShareRequest{Login: in.Login, Writers: in.Writers, Role: in.Role,
					AcknowledgeOwnerAccess: in.Ack})
			}),
		add(sdk.Tool{Name: "unshare_workspace", Description: "Revoke a share of one of your workspaces: the " +
			"person's previews and terminals in it end at once.",
			Annotations: &sdk.ToolAnnotations{Title: "Revoke a workspace's share", DestructiveHint: boolPtr(true),
				IdempotentHint: false, OpenWorldHint: boolPtr(false)}},
			func(ctx context.Context, g *webauth.Grant, in unshareArgs) (api.ShareResponse, *api.Refusal) {
				return ops.Unshare(ctx, g, in.ID, api.UnshareCall{Login: in.Login, GitHubID: in.GitHubID,
					Writers: in.Writers})
			}),
		startAgentTool(ops),
	}
}
