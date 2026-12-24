// Package mcp is the control plane's MCP endpoint (ADR-017, #517): the tools an
// agent uses to list, create, fork, inspect, suspend, resume, recover and remove its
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

	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/webauth"
)

// maxBody bounds a request's body: a tool call names a workspace and a few words.
const maxBody = 64 << 10

// instructions is what a client is told the server is for.
const instructions = "These tools act on your own billet workspaces: long-lived VMs, each holding a checkout of " +
	"one repository with its application running. A workspace is created from a golden snapshot of its " +
	"repository, and only you may see or change yours. Creating, forking, resuming and recovering a workspace " +
	"each check with GitHub that you may write to its repository. Suspending, recovering and removing happen " +
	"only when you ask; the control plane carries a request out and get_workspace says where it got."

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

func (e refusal) Error() string { return string(e.r.Code) + ": " + e.r.Message }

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
	suspendArgs struct {
		ID         string `json:"id" jsonschema:"the workspace's id, 32 lowercase hexadecimal digits"`
		EndHolders bool   `json:"end_holders,omitempty" jsonschema:"true ends the processes holding your home rather than have the suspension refused for them"`
	}

	requestGoldenArgs struct {
		Repository string `json:"repository" jsonschema:"the repository, owner/name, one you may write that has no golden of its own"`
		Note       string `json:"note,omitempty" jsonschema:"your words to the operator who decides it, at most 512 bytes"`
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
		Prompt          string  `json:"prompt,omitempty" jsonschema:"a task for the new workspace's agent, at most 8 KiB; recorded waiting for the workspace's owner to confirm outside MCP, never asked of the agent from here"`
		PermissionMode  string  `json:"permission_mode,omitempty" jsonschema:"with prompt, auto (the default) or acceptEdits, the mode the task runs in once confirmed; never bypassPermissions from here"`
		Host            string  `json:"host,omitempty" jsonschema:"the host this create first places it on, by its node name: placed there or refused (host_full, host_no_golden or host_unavailable), never placed elsewhere by this create; a later resume or recovery places it as any other; empty places it on any host with room"`
		Size            string  `json:"size,omitempty" jsonschema:"the size of the repository's golden it starts from, by the name its .billet/golden.yaml declares it by; not with golden; empty is the first declared size with a golden, or the newest where none is declared"`
	}
	taskArgs struct {
		ID             string `json:"id" jsonschema:"the id of one of your workspaces"`
		Prompt         string `json:"prompt" jsonschema:"the task for its agent, at most 8 KiB"`
		PermissionMode string `json:"permission_mode,omitempty" jsonschema:"auto (the default) or acceptEdits, the mode the task runs in once confirmed; never bypassPermissions from here"`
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
			"last recorded; unknown, with why, when the guest could not be asked); and, for one restored from the " +
			"deployment's base golden (golden_base), what became of its repository's setup as its guest reports it " +
			"(setup: not asked, none declared, running, ran, or failed with its reason and step), for one from an " +
			"application's golden what became of its stack as its guest reports it (stack: not started, starting, " +
			"healthy, unhealthy, failed or timed out, each declared service's state, and its start command's end and " +
			"last lines), whether your home's storage answers as its guest reports it (home_storage: answering, " +
			"not answering since a time, when work that needs the home waits and goes on when it is back, or " +
			"reconnected at a time, when the last few seconds of work may be missing; you may have to restart an " +
			"agent that reports file errors, which nothing does by itself), and its " +
			"repository's request for a golden of its own (golden_request), or that one may be asked " +
			"(request_golden); and, when its repository has a golden newer than the one it was restored from, which " +
			"a new workspace starts from, that golden (newer_golden).",
			Annotations: &sdk.ToolAnnotations{Title: "Inspect a workspace", ReadOnlyHint: true,
				OpenWorldHint: boolPtr(false)}},
			func(ctx context.Context, g *webauth.Grant, in idArgs) (api.WorkspaceResponse, *api.Refusal) {
				return ops.Get(ctx, g, in.ID)
			}),
		add(sdk.Tool{Name: "create_workspace", Description: "Create a workspace of a repository you may write " +
			"to, from its newest golden or the one named, or, for a repository with none of its own, the " +
			"deployment's base golden, which then runs the repository's setup in its guest; its checkout a clone " +
			"of the repository at the ref named or its default branch. With resume, its agent resumes that conversation of yours, one a removed " +
			"workspace held, never --continue. The control plane starts it; get_workspace says when it runs, what " +
			"became of its clone, and which conversation its agent was asked to start on. A prompt is a task for " +
			"its agent that is NOT asked of it from here: an agent is asked nothing on a connector's word alone, so " +
			"the task is recorded waiting for the workspace's owner, who confirms or discards it in billet's app, " +
			"through the API, or with `billet ws agent task confirm`; get_workspace shows it waiting.",
			Annotations: &sdk.ToolAnnotations{Title: "Create a workspace", DestructiveHint: boolPtr(false),
				OpenWorldHint: boolPtr(false)}},
			func(ctx context.Context, g *webauth.Grant, in createArgs) (api.WorkspaceResponse, *api.Refusal) {
				if refused := taskModeHere(in.Prompt, in.PermissionMode); refused != nil {
					return api.WorkspaceResponse{}, refused
				}

				// RECORDED, NEVER GIVEN: a prompt waits for the workspace's owner (#1623).
				return ops.CreateAsking(ctx, g, api.CreateWorkspaceRequest{Repository: in.Repository, Name: in.Name,
					Golden: in.Golden, Ref: in.Ref, Resume: in.Resume, AcceptUnsettled: in.AcceptUnsettled,
					Prompt: in.Prompt, PermissionMode: api.AskedMode(in.PermissionMode), Host: in.Host, Size: in.Size})
			}),
		add(sdk.Tool{Name: "give_workspace_task", Description: "Ask a task of the agent of one of your workspaces. " +
			"It is NOT asked of the agent from here: an agent is asked nothing on a connector's word alone, so the " +
			"task is recorded waiting for the workspace's owner, who confirms or discards it in billet's app, " +
			"through the API, or with `billet ws agent task confirm`; one task waits at a time, and get_workspace " +
			"shows it.",
			Annotations: &sdk.ToolAnnotations{Title: "Ask a workspace's agent a task", DestructiveHint: boolPtr(false),
				OpenWorldHint: boolPtr(false)}},
			func(ctx context.Context, g *webauth.Grant, in taskArgs) (api.WaitingTask, *api.Refusal) {
				if refused := taskModeHere(in.Prompt, in.PermissionMode); refused != nil {
					return api.WaitingTask{}, refused
				}

				return ops.AskTask(ctx, g, in.ID, in.Prompt, in.PermissionMode)
			}),
		add(sdk.Tool{Name: "fork_workspace", Description: "Fork one of your running workspaces: a new workspace " +
			"with a copy of its checkout, on a branch of its own.",
			Annotations: &sdk.ToolAnnotations{Title: "Fork a workspace", DestructiveHint: boolPtr(false),
				OpenWorldHint: boolPtr(false)}},
			func(ctx context.Context, g *webauth.Grant, in forkArgs) (api.WorkspaceResponse, *api.Refusal) {
				return ops.Fork(ctx, g, in.ID, api.ForkWorkspaceRequest{Name: in.Name, Branch: in.Branch})
			}),
		add(sdk.Tool{Name: "suspend_workspace", Description: "Suspend one of your running workspaces: its " +
			"memory and disks are kept and its compute released, until you resume it. It is refused while " +
			"processes hold your home, which get_workspace's suspend_holders then names as its guest named them, " +
			"unless end_holders is true, which ends them first; suspend_ended names those it ended. One its host " +
			"can no longer carry out is answered, the workspace running on, and get_workspace's suspend_refusal " +
			"says why.",
			Annotations: &sdk.ToolAnnotations{Title: "Suspend a workspace", DestructiveHint: boolPtr(true),
				IdempotentHint: true, OpenWorldHint: boolPtr(false)}},
			func(ctx context.Context, g *webauth.Grant, in suspendArgs) (api.WorkspaceResponse, *api.Refusal) {
				return ops.Suspend(ctx, g, in.ID, api.SuspendWorkspaceRequest{EndHolders: in.EndHolders})
			}),
		add(sdk.Tool{Name: "resume_workspace", Description: "Resume one of your suspended workspaces.",
			Annotations: &sdk.ToolAnnotations{Title: "Resume a workspace", DestructiveHint: boolPtr(false),
				IdempotentHint: true, OpenWorldHint: boolPtr(false)}},
			func(ctx context.Context, g *webauth.Grant, in idArgs) (api.WorkspaceResponse, *api.Refusal) {
				return ops.Resume(ctx, g, in.ID)
			}),
		add(sdk.Tool{Name: "recover_workspace", Description: "Start again one of your workspaces that needs " +
			"recovery (get_workspace's recovery says why: a suspension that can never resume or was not proved " +
			"undone, or a VM that ended), from a current golden on its old checkout, checked with GitHub as a " +
			"resume is. Its memory, its system disk (a database's changes among them) and its suspensions are " +
			"given up for good; its checkout and your home are kept. Its agent starts again on its conversation " +
			"where your home kept it settled, otherwise on a new one, which get_workspace names, and never with a " +
			"scheduled run's prompt; from the deployment's base golden its repository's setup is not run again. It " +
			"needs acknowledge_loss, which only the person whose workspace it is should give, and is refused for a " +
			"workspace that does not need recovery.",
			Annotations: &sdk.ToolAnnotations{Title: "Recover a workspace", DestructiveHint: boolPtr(true),
				IdempotentHint: true, OpenWorldHint: boolPtr(false)}},
			func(ctx context.Context, g *webauth.Grant, in recoverArgs) (api.WorkspaceResponse, *api.Refusal) {
				// ALWAYS ACKNOWLEDGED THROUGH MCP, whatever client the token was minted to: billet's command
				// line can mint one for /mcp, which the API would take as its owner's own hand.
				if !in.Ack {
					return api.WorkspaceResponse{}, refuseRecoverUnacknowledged
				}

				return ops.Recover(ctx, g, in.ID, api.RecoverWorkspaceRequest{AcknowledgeLoss: true})
			}),
		add(sdk.Tool{Name: "remove_workspace", Description: "Ask to remove one of your workspaces for good: its VM is " +
			"stopped and its checkout discarded, and the workspace's state and storage say how its removal ended. " +
			"Refused while the checkout holds uncommitted changes or commits not on the " +
			"remote, or while what it holds cannot be read, unless discard is true; suspend_workspace keeps everything. " +
			"Without discard the checkout is read again, its writes held, when the removal is carried out, and the " +
			"removal is refused if it changed, or if what the workspace last wrote to its owner's home cannot be " +
			"written back: get_workspace's removal_refusal then says why, and the workspace runs on.",
			Annotations: &sdk.ToolAnnotations{Title: "Remove a workspace", DestructiveHint: boolPtr(true),
				IdempotentHint: true, OpenWorldHint: boolPtr(false)}},
			func(ctx context.Context, g *webauth.Grant, in removeArgs) (api.WorkspaceResponse, *api.Refusal) {
				return ops.Remove(ctx, g, in.ID, in.Discard)
			}),
		add(sdk.Tool{Name: "request_golden", Description: "Ask for the first golden of a repository you may " +
			"write that has none of its own (its workspaces start from the deployment's base golden meanwhile): " +
			"an operator approves it by building it, or the deployment builds it as it is asked where it " +
			"pre-approves the repository. It grants nothing: the golden is built from the repository's own " +
			".billet/golden.yaml at its default branch, as its operator's build would be. A second request while " +
			"one is open answers that one, pending; get_workspace's golden_request shows where it is.",
			Annotations: &sdk.ToolAnnotations{Title: "Request a repository's golden", DestructiveHint: boolPtr(false),
				IdempotentHint: true, OpenWorldHint: boolPtr(false)}},
			func(ctx context.Context, g *webauth.Grant, in requestGoldenArgs) (api.GoldenRequestResponse,
				*api.Refusal,
			) {
				return ops.RequestGolden(ctx, g, api.GoldenRequestBody{Repository: in.Repository, Note: in.Note})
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
				return ops.Share(ctx, g, in.ID, api.ShareRequest{Login: in.Login, Writers: in.Writers, Role: api.ShareRole(in.Role),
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
