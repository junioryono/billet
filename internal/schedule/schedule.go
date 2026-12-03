package schedule

import "time"

// Schedule is one schedule as the ledger holds it.
type Schedule struct {
	ID string
	// Owner and Organisation are names, words only; OwnerID, OrganisationID and
	// RepositoryID are GitHub's ids, which every proof of the owner asks by.
	Owner, Organisation     string
	OwnerID, OrganisationID int64
	Repository              string
	RepositoryID            int64
	Name                    string
	Ref                     string
	GoldenID                string
	Prompt                  string
	Agent                   Agent
	PermissionMode          PermissionMode
	TimeLimit               time.Duration
	End                     EndPolicy
	KeepHours               int
	Rule                    Rule
	Anchor                  time.Time
	Timezone                string
	NextSlot                time.Time
	PausedAt, DeletedAt     time.Time
	CreatedBy               string
	CreatedAt, UpdatedAt    time.Time
	Epoch                   int64
}

// Paused says s fires nothing until it is resumed.
func (s Schedule) Paused() bool { return !s.PausedAt.IsZero() }

// Deleted says s fires nothing again; its runs are its history.
func (s Schedule) Deleted() bool { return !s.DeletedAt.IsZero() }

// Run is one run of a schedule as the ledger holds it.
type Run struct {
	ID         string
	ScheduleID string
	OwnerID    int64
	Slot       time.Time
	// Manual is a run its owner asked now; Admitted one its owner's quotas counted.
	Manual, Admitted bool
	State            RunState
	Outcome          Outcome
	Reason           Reason
	Epoch            int64
	// TimeLimit, End and KeepHours are its schedule's when it fired.
	TimeLimit time.Duration
	End       EndPolicy
	KeepHours int
	// StartBy is when a run not yet running is failed.
	StartBy       time.Time
	WorkspaceID   string
	WorkspaceName string
	// Renamed says WorkspaceName carries a suffix, the first being taken.
	Renamed      bool
	Conversation string
	StartedAt    time.Time
	EndedAt      time.Time
	// AgentState, AgentEvent and AgentAt are the agent's state as its guest last reported
	// it, and AgentSeenAt when that was read: the guest's word.
	AgentState  string
	AgentEvent  string
	AgentAt     time.Time
	AgentSeenAt time.Time
	// Branch is the branch the run's checkout was on, its guest's claim; BranchPushed what
	// GitHub said of it (Pushed, NotPushed or Unknown), and PRNumber and PRURL the pull
	// request whose head GitHub said it is.
	Branch        string
	BranchPushed  string
	PRNumber      int
	PRURL         string
	Removal       Removal
	RemoveAfter   time.Time
	RemovalDetail string
	CreatedAt     time.Time
}

// What GitHub said of a run's branch.
const (
	Pushed    = "pushed"
	NotPushed = "not_pushed"
	Unknown   = "unknown"
)

// Open says r still has something to do.
func (r Run) Open() bool { return r.State != RunEnded }
