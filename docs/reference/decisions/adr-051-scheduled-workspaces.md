# ADR-051: Scheduled workspaces start their owner's coding agent on a prompt

Accepted, 2026-12-03. Issue #1321, building on [ADR-017](adr-017-workspaces.md) (a workspace is its owner's, and only an explicit request starts, suspends or removes one), #1037 (an agent starts on a conversation billet chose), #1039 (a removal without discard is carried out only on its guest's proof the checkout is saved) and #1324 (what a workspace's agent is doing, as its guest reports it). Built: the schedule leaf (`internal/schedule`), migration 117, the allocator's firing and run state machine, the schedule controller (`internal/schedulectl`), wire 79 (`VersionAgentPrompt`), the guest's `billet guest agent exec`, the API's and MCP's schedules, and `billet ws schedule`.

## Context

An owner wants billet to do recurring work for them while they are away: open a workspace of a repository at a ref, start its coding agent on a prompt they wrote once, let it work to a result (a pull request, a pushed branch, a report), record what it did, and end the workspace. ADR-017 holds that only an explicit request of its owner starts, suspends or removes a workspace, and that time only warns. A schedule changes that in one way: the owner's request is made in advance, recorded with its rule, and carried out at each slot by the controller. Everything else ADR-017 holds stays: the owner is proved able to write by GitHub's ids before each run's workspace is created, as at a create, and a removal without discard is still refused while the checkout holds work that is nowhere else.

What a run decides from is mixed. When it fires and whether its owner may write are the ledger's and GitHub's word. Whether its agent is done is only the guest's word: the workspace's account may become root in its guest, and its hooks record whatever that account tells them. Which pull request it opened is GitHub's.

## Decision

### A schedule is its owner's request made in advance

A schedule records its owner (by GitHub's ids, the names beside them words), its repository and ref, the golden it starts from (its newest when it names none), the prompt (at most 8 KiB, and at most 16 KiB as JSON writes it, so it fits Firecracker's metadata store beside the rest), the agent (Claude Code alone; Codex is #1325), a permission mode (`default`, `acceptEdits` or `bypassPermissions`), a time limit (5 minutes to 24 hours, an hour by default) and an end policy. Its rule is the reference editor's (every 1 to 12 days, weeks or months; a daily rule of 1 and a weekly one on named days; a monthly one on the first to fourth or last of a weekday, any day or a weekday; at a half hour), read in the deployment's timezone (`server.workspaces.schedules.timezone`), its intervals counted from the schedule's anchor as the reference's rrule counts them. A changed rule anchors it again. A deleted schedule fires nothing and keeps its runs' history.

The `default` mode is offered because it is Claude Code's own, and it is shown everywhere beside a note: an unattended run in it waits for an approval nobody gives. Claude Code names no mode `default` (2.1.335's `--help`, 2026-12-03), so the default is passed as no flag at all.

### A slot fires once, and could-not-tell holds a run, never doubles it

The controller fires a due slot in one transaction: the run is recorded and the schedule's next slot moved together, and a unique index over the schedule and its slot refuses a second run of one slot whatever the check before it missed. A slot the controller reaches later than its grace (15 minutes by default) is recorded `missed`, once for the whole stretch, and the schedule moves on. A slot while the schedule's last run is open is `skipped`. A slot past its owner's quotas (schedules held, runs open at once, runs in a day, by #1125's rule) is `refused`, naming the quota, and so is a slot whose owner never proved their home signed in (no workspace of theirs in the organisation ever proved its home mounted), since an agent with no claude.ai sign-in cannot start its Remote Control session.

A firing run's owner is proved again by GitHub's ids before its workspace is created, and the workspace, its task and the run's move to `starting` are one transaction fenced on the run's epoch: a controller replaced between the proof and the start leaves the run `firing`, which its successor proves and starts again, so a failover makes one workspace or none. Could-not-tell from GitHub, and a fleet with no room, hold a run `firing` until its grace has passed, then fail it; a run is never started late. GitHub's refusal, an owner or repository renamed away from the ids recorded, no golden, and the owner's workspace cap end it at once, each with its reason from a closed set.

Every state but `ended` is bounded, so one run held never silences its schedule through the overlap rule: a run not proved running by its start bound (30 minutes after its slot) is failed and its never-used workspace removed without its guard, since it never ran its owner's agent; a running run whose agent is never seen taking its prompt within ten minutes is failed; and every run ends at its time limit.

### The prompt rides the launch, and is asked once

The prompt and the permission mode ride a create's launch (wire 79), only beside a conversation that launch begins, never on a fork, a resume or a resumed conversation: a conversation is asked once. An older node decodes a command leniently and would drop the prompt, starting an agent waiting for a person nobody scheduled, so the plane hands such a launch only to a node at 79, the reconciler holds the start for an older target, and the create is placed only there. The node writes the task into the guest's metadata; the guest's start carries it in its root-written request; and the agent's command where the conversation begins is `billet guest agent exec`, which reads the prompt the start left root's and becomes Claude Code with the prompt as its last argument after `--`. tmux's command carries a path, never the prompt, which no shell quotes and which, beginning with `-`, is never a flag. A resume of a begin that ended at once carries the mode and no prompt.

### The guest's word ends only its own run; GitHub's says what it opened

A run ends `finished` only on its guest's report that its agent's hooks recorded it finished at a time after the run began (#1324), `timed_out` at its time limit, or `ended_early` when its owner suspended or removed its workspace, whose act no policy undoes. The guest's word decides nothing but this run's end, which is also bounded by its time limit whatever the guest says. At its end the run records the branch its checkout was on, the guest's claim, and asks GitHub, through the repository's workspaces App, whether the repository holds that branch and which pull request has it as its head in that very repository by id; GitHub not answering is `unknown`, never `not_pushed`.

### The end policy asks the guarded removal

`destroy` asks the workspace's guarded removal at the run's end; `keep_hours` asks it once the kept hours have passed; `keep` leaves the workspace to its owner. A guarded removal is ADR-017's and #1039's: carried out only on the guest's proof that the checkout holds nothing that is nowhere else, refused and reported otherwise, so a run never loses its own work. What became of it (removed, refused with why, or unread for a workspace no longer running) is recorded only once the ledger proves it. A workspace kept after a refusal counts against its owner's open workspaces, and a later run refused for that says so.

## Consequences

- ADR-017's invariant is widened in one place: an owner's explicit request may be made in advance, by a schedule, and is carried out by the controller at its slots. Nothing else starts, suspends or removes a workspace.
- A run is as trustworthy as its owner's home and permission mode: in `default` mode it waits for approvals, and a person who never signed in from a workspace has no run at all.
- The agent's state is the guest's word and can be forged by its owner; that only ends the owner's own run early or keeps it until its time limit.
- The web editor (#519) is a later change; the API, MCP and the command line drive the same records now.
