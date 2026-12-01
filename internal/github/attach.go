package github

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
)

// AttachRecords reads what deciding who may open a terminal in a job's VM over SSH needs
// from GitHub's record of the run (#744, ADR-038): which attempt the job ran in, who
// triggered that attempt, and what that person may do to the repository now.
//
// THE ATTEMPT'S OWN RECORD, NEVER THE RUN'S. The run's record is its latest attempt, so a
// re-run by somebody else would hand them a terminal in the VM an earlier attempt's job
// left held. Needs the App's `actions: read` for the attempt and `metadata: read` for the
// permission, measured on 2026-11-30 (docs/reference/records/ssh-attach.md).
type AttachRecords interface {
	WorkflowJob(ctx context.Context, owner, repository string, jobID int64) (WorkflowJobRecord, error)
	RunAttempt(ctx context.Context, owner, repository string, runID, attempt int64) (RunAttemptRecord, error)
	RepositoryPermission(ctx context.Context, owner, repository, login string) (string, error)
}

// Actor is a GitHub account as a run's record names it.
type Actor struct {
	Login string
	ID    int64
	// Type is GitHub's: `User` for a person, `Bot` for an App's account.
	Type string
}

// WorkflowJobRecord is the part of one workflow job's record that says which attempt of its
// run it was, and on which runner.
type WorkflowJobRecord struct {
	ID         int64
	RunID      int64
	RunAttempt int64
	// RunnerName is empty while the job has no runner.
	RunnerName string
}

// RunAttemptRecord is the part of one attempt's record an SSH attach is decided from.
// Every field is required; a record missing one is refused rather than read as empty.
type RunAttemptRecord struct {
	RunID   int64
	Attempt int64
	Event   string
	// Repository and HeadRepository are full names; they differ for a fork's pull
	// request.
	Repository     string
	HeadRepository string
	// TriggeringActor started this attempt: the pusher on the first, whoever re-ran it
	// on a later one.
	TriggeringActor Actor
}

// The permissions GitHub answers for a collaborator, as its legacy field spells them:
// maintain reads as write and triage as read there.
const (
	PermissionAdmin = "admin"
	PermissionWrite = "write"
	PermissionRead  = "read"
	PermissionNone  = "none"
)

var _ AttachRecords = (*runnerGroupPolicyClient)(nil)

// errAttachRecordsUnavailable says the client was built without the credentials to read
// anything.
var errAttachRecordsUnavailable = errors.New("github: attach records are not configured")

// WorkflowJob reads one workflow job: one read whatever the size of its run, where its
// run's job list is paged.
func (c *runnerGroupPolicyClient) WorkflowJob(
	ctx context.Context, owner, repository string, jobID int64,
) (WorkflowJobRecord, error) {
	if !c.configured() {
		return WorkflowJobRecord{}, errAttachRecordsUnavailable
	}
	if jobID <= 0 {
		return WorkflowJobRecord{}, fmt.Errorf("github: a workflow job needs a positive id, not %d", jobID)
	}
	endpoint, err := repositoryEndpoint(c.base, owner, repository)
	if err != nil {
		return WorkflowJobRecord{}, err
	}

	var body struct {
		ID         *int64  `json:"id"`
		RunID      *int64  `json:"run_id"`
		RunAttempt *int64  `json:"run_attempt"`
		RunnerName *string `json:"runner_name"`
	}
	if err := c.getJSON(ctx, endpoint+"/actions/jobs/"+strconv.FormatInt(jobID, 10), "read workflow job",
		&body); err != nil {
		return WorkflowJobRecord{}, err
	}

	if body.ID == nil || body.RunID == nil || body.RunAttempt == nil || *body.RunID <= 0 || *body.RunAttempt <= 0 {
		return WorkflowJobRecord{}, errors.New("github: the workflow job response was incomplete")
	}
	if *body.ID != jobID {
		return WorkflowJobRecord{}, fmt.Errorf("github: asked for job %d and was answered with job %d", jobID,
			*body.ID)
	}

	record := WorkflowJobRecord{ID: *body.ID, RunID: *body.RunID, RunAttempt: *body.RunAttempt}
	if body.RunnerName != nil {
		record.RunnerName = *body.RunnerName
	}

	return record, nil
}

// RunAttempt reads one attempt of a run.
func (c *runnerGroupPolicyClient) RunAttempt(
	ctx context.Context, owner, repository string, runID, attempt int64,
) (RunAttemptRecord, error) {
	if !c.configured() {
		return RunAttemptRecord{}, errAttachRecordsUnavailable
	}
	if runID <= 0 || attempt <= 0 {
		return RunAttemptRecord{}, fmt.Errorf("github: a run attempt needs a positive run and attempt, not %d and %d",
			runID, attempt)
	}
	endpoint, err := repositoryEndpoint(c.base, owner, repository)
	if err != nil {
		return RunAttemptRecord{}, err
	}

	var body struct {
		ID             *int64  `json:"id"`
		RunAttempt     *int64  `json:"run_attempt"`
		Event          *string `json:"event"`
		HeadRepository *struct {
			FullName *string `json:"full_name"`
		} `json:"head_repository"`
		Repository *struct {
			FullName *string `json:"full_name"`
		} `json:"repository"`
		TriggeringActor *struct {
			Login *string `json:"login"`
			ID    *int64  `json:"id"`
			Type  *string `json:"type"`
		} `json:"triggering_actor"`
	}
	if err := c.getJSON(ctx, endpoint+"/actions/runs/"+strconv.FormatInt(runID, 10)+"/attempts/"+
		strconv.FormatInt(attempt, 10), "read run attempt", &body); err != nil {
		return RunAttemptRecord{}, err
	}

	actor := body.TriggeringActor
	if body.ID == nil || body.RunAttempt == nil || body.Event == nil ||
		body.HeadRepository == nil || body.HeadRepository.FullName == nil ||
		body.Repository == nil || body.Repository.FullName == nil ||
		actor == nil || actor.Login == nil || actor.ID == nil || actor.Type == nil ||
		*actor.Login == "" || *actor.ID <= 0 {
		return RunAttemptRecord{}, errors.New("github: the run attempt response was incomplete")
	}
	if *body.ID != runID || *body.RunAttempt != attempt {
		return RunAttemptRecord{}, fmt.Errorf("github: asked for attempt %d of run %d and was answered with "+
			"attempt %d of run %d", attempt, runID, *body.RunAttempt, *body.ID)
	}

	return RunAttemptRecord{
		RunID: *body.ID, Attempt: *body.RunAttempt, Event: *body.Event,
		Repository: *body.Repository.FullName, HeadRepository: *body.HeadRepository.FullName,
		TriggeringActor: Actor{Login: *actor.Login, ID: *actor.ID, Type: *actor.Type},
	}, nil
}

// RepositoryPermission reads what login may do to a repository now: one of the
// Permission words. A word GitHub might add is refused rather than guessed at, and so is
// any answer but 200: measured on 2026-11-30, an account with no access is answered 200
// with `none`, so a 404 is the repository unseen, which says nothing of the account.
func (c *runnerGroupPolicyClient) RepositoryPermission(
	ctx context.Context, owner, repository, login string,
) (string, error) {
	if !c.configured() {
		return "", errAttachRecordsUnavailable
	}
	if err := CheckLogin(login); err != nil {
		return "", err
	}
	endpoint, err := repositoryEndpoint(c.base, owner, repository)
	if err != nil {
		return "", err
	}

	var body struct {
		Permission *string `json:"permission"`
	}
	if err := c.getJSON(ctx, endpoint+"/collaborators/"+url.PathEscape(login)+"/permission",
		"read repository permission", &body); err != nil {
		return "", err
	}
	if body.Permission == nil {
		return "", errors.New("github: the repository permission response named no permission")
	}

	switch *body.Permission {
	case PermissionAdmin, PermissionWrite, PermissionRead, PermissionNone:
		return *body.Permission, nil
	default:
		return "", errors.New("github: the repository permission response named a permission billet does not know")
	}
}

// CheckLogin refuses what cannot be a GitHub login: 1 to 39 ASCII letters, digits and
// hyphens, not starting with a hyphen. Checked before a login reaches a path or a URL.
func CheckLogin(login string) error {
	if login == "" || len(login) > 39 || login[0] == '-' {
		return errors.New("github: not a GitHub login")
	}
	for _, r := range login {
		if !loginRune(r) {
			return errors.New("github: not a GitHub login")
		}
	}

	return nil
}

// loginRune reports whether r may be in a GitHub login.
func loginRune(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-'
}
