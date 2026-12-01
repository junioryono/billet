package scaleset

import (
	"context"
	"fmt"

	billetgithub "github.com/junioryono/billet/internal/github"
)

// THE SSH GATEWAY'S READS (#744) go through the target's App client like every other read
// of GitHub's records, so they draw on the installation's budget the same way and a
// deployment on a token broker needs nothing of its own for them.
var _ billetgithub.AttachRecords = (*Client)(nil)

// WorkflowJob reads one workflow job through the target's App client.
func (c *Client) WorkflowJob(ctx context.Context, owner, repository string, jobID int64,
) (billetgithub.WorkflowJobRecord, error) {
	records, err := c.attachRecords()
	if err != nil {
		return billetgithub.WorkflowJobRecord{}, err
	}
	record, err := records.WorkflowJob(ctx, owner, repository, jobID)
	if err != nil {
		return billetgithub.WorkflowJobRecord{}, fmt.Errorf("scaleset: %w", err)
	}

	return record, nil
}

// RunAttempt reads one attempt of a run through the target's App client.
func (c *Client) RunAttempt(
	ctx context.Context, owner, repository string, runID, attempt int64,
) (billetgithub.RunAttemptRecord, error) {
	records, err := c.attachRecords()
	if err != nil {
		return billetgithub.RunAttemptRecord{}, err
	}
	record, err := records.RunAttempt(ctx, owner, repository, runID, attempt)
	if err != nil {
		return billetgithub.RunAttemptRecord{}, fmt.Errorf("scaleset: %w", err)
	}

	return record, nil
}

// RepositoryPermission reads what an account may do to a repository now, through the
// target's App client.
func (c *Client) RepositoryPermission(ctx context.Context, owner, repository, login string) (string, error) {
	records, err := c.attachRecords()
	if err != nil {
		return "", err
	}
	permission, err := records.RepositoryPermission(ctx, owner, repository, login)
	if err != nil {
		return "", fmt.Errorf("scaleset: %w", err)
	}

	return permission, nil
}

func (c *Client) attachRecords() (billetgithub.AttachRecords, error) {
	records, ok := c.policy.(billetgithub.AttachRecords)
	if c.policy == nil || !ok {
		return nil, billetgithub.ErrRunEvidenceUnavailable
	}

	return records, nil
}
