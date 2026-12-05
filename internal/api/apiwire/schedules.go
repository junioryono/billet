package apiwire

// ScheduleRule is when a schedule runs (#1321), as the editor offers it: every Interval (1
// to 12) Units (day, week or month); for a day rule of interval 1 or a week rule, on Days
// (monday to sunday); for a month rule, on the Position (first, second, third, fourth or
// last) Day (monday to sunday, day or weekday); at At, a half hour as HH:MM in the
// deployment's timezone.
type ScheduleRule struct {
	Interval int      `json:"interval"`
	Unit     string   `json:"unit"`
	Days     []string `json:"days,omitempty"`
	Position string   `json:"position,omitempty"`
	Day      string   `json:"day,omitempty"`
	At       string   `json:"at"`
}

// ScheduleRequest is a new schedule of the caller's: a workspace of Repository at Ref (empty
// for its default branch), from Golden (empty for its newest), whose agent is asked Prompt in
// PermissionMode (default, acceptEdits or bypassPermissions) and given TimeLimit (a Go
// duration, empty for an hour); the run's workspace is then ended by End (destroy,
// keep_hours or keep), KeepHours for keep_hours.
type ScheduleRequest struct {
	Name           string       `json:"name"`
	Repository     string       `json:"repository"`
	Ref            string       `json:"ref,omitempty"`
	Golden         string       `json:"golden,omitempty"`
	Prompt         string       `json:"prompt"`
	Agent          string       `json:"agent,omitempty"`
	PermissionMode string       `json:"permission_mode,omitempty"`
	TimeLimit      string       `json:"time_limit,omitempty"`
	End            string       `json:"end,omitempty"`
	KeepHours      int          `json:"keep_hours,omitempty"`
	Rule           ScheduleRule `json:"rule"`
}

// ScheduleEdit changes a schedule: each member given replaces the schedule's, each absent
// keeps it. Paused pauses or resumes it.
type ScheduleEdit struct {
	Ref            *string       `json:"ref,omitempty"`
	Golden         *string       `json:"golden,omitempty"`
	Prompt         *string       `json:"prompt,omitempty"`
	PermissionMode *string       `json:"permission_mode,omitempty"`
	TimeLimit      *string       `json:"time_limit,omitempty"`
	End            *string       `json:"end,omitempty"`
	KeepHours      *int          `json:"keep_hours,omitempty"`
	Rule           *ScheduleRule `json:"rule,omitempty"`
	Paused         *bool         `json:"paused,omitempty"`
}

// ScheduleResponse is one of the caller's schedules.
type ScheduleResponse struct {
	ID             string       `json:"id"`
	Name           string       `json:"name"`
	Repository     string       `json:"repository"`
	Ref            string       `json:"ref,omitempty"`
	Golden         string       `json:"golden,omitempty"`
	Prompt         string       `json:"prompt"`
	Agent          string       `json:"agent"`
	PermissionMode string       `json:"permission_mode"`
	TimeLimit      string       `json:"time_limit"`
	End            string       `json:"end"`
	KeepHours      int          `json:"keep_hours,omitempty"`
	Rule           ScheduleRule `json:"rule"`
	// Description is the rule as the editor's row reads.
	Description string `json:"description"`
	// Timezone is the zone the rule is read in, the deployment's.
	Timezone string `json:"timezone"`
	Paused   bool   `json:"paused"`
	Deleted  bool   `json:"deleted,omitempty"`
	// NextRunAt is the next slot, RFC 3339 in UTC, empty when paused; NextRunIn says how far
	// it is in the editor's words, "in 14 hours".
	NextRunAt string `json:"next_run_at,omitempty"`
	NextRunIn string `json:"next_run_in,omitempty"`
	// PermissionNote is said beside the default permission mode, which an unattended run
	// waits in.
	PermissionNote string `json:"permission_note,omitempty"`
	CreatedAt      string `json:"created_at"`
	UpdatedAt      string `json:"updated_at"`
}

// ScheduleList is the caller's schedules, by name.
type ScheduleList struct {
	Schedules []ScheduleResponse `json:"schedules" nullable:"false"`
}

// RunResponse is one run of one of the caller's schedules.
type RunResponse struct {
	ID         string `json:"id"`
	ScheduleID string `json:"schedule_id"`
	// Slot is the run's slot, RFC 3339 in UTC; Manual a run its owner asked now.
	Slot   string `json:"slot"`
	Manual bool   `json:"manual,omitempty"`
	// State is firing, starting, running, ending or ended; Outcome and Reason how it ended,
	// each from a closed set.
	State   string `json:"state"`
	Outcome string `json:"outcome,omitempty"`
	Reason  string `json:"reason,omitempty"`
	// WorkspaceID and WorkspaceName are the run's workspace, Renamed its name suffixed past
	// one taken.
	WorkspaceID   string `json:"workspace_id,omitempty"`
	WorkspaceName string `json:"workspace_name,omitempty"`
	Renamed       bool   `json:"renamed,omitempty"`
	// Conversation is the agent's conversation; SessionTitle what its Remote Control session
	// is called in the owner's claude.ai/code list, which SessionURL opens.
	Conversation string `json:"conversation,omitempty"`
	SessionTitle string `json:"session_title,omitempty"`
	SessionURL   string `json:"session_url,omitempty"`
	StartedAt    string `json:"started_at,omitempty"`
	EndedAt      string `json:"ended_at,omitempty"`
	// AgentState is what the agent's hooks last recorded, as its guest reported it.
	AgentState string `json:"agent_state,omitempty"`
	// AgentRestarts is how many times its guest's supervisor started its agent again after a
	// crash, each told to go on with its task (#1464), and AgentOwnerStarts how many times its
	// owner started it again (#1462): the guest's word, and none omitted.
	AgentRestarts    int `json:"agent_restarts,omitempty"`
	AgentOwnerStarts int `json:"agent_owner_starts,omitempty"`
	// Branch is the branch its checkout was on, its guest's claim; BranchPushed what GitHub
	// said of it (pushed, not_pushed or unknown); PRNumber and PRURL the pull request whose
	// head GitHub said it is.
	Branch       string `json:"branch,omitempty"`
	BranchPushed string `json:"branch_pushed,omitempty"`
	PRNumber     int    `json:"pr_number,omitempty"`
	PRURL        string `json:"pr_url,omitempty"`
	// Removal is what became of its workspace's removal (requested, removed, refused or
	// unread), RemovalDetail why one was refused, and RemoveAfter when a kept one is due.
	Removal       string `json:"removal,omitempty"`
	RemovalDetail string `json:"removal_detail,omitempty"`
	RemoveAfter   string `json:"remove_after,omitempty"`
	// Suspension is what became of the suspend that stops the agent of a run billet ended
	// before its agent finished, whose workspace stays (due, requested, done or refused): a
	// workspace its run suspended stays, counted against its owner's workspace cap, until
	// they resume or remove it.
	Suspension string `json:"suspension,omitempty"`
	CreatedAt  string `json:"created_at"`
}

// RunList is one schedule's runs, newest first.
type RunList struct {
	Runs []RunResponse `json:"runs" nullable:"false"`
}
