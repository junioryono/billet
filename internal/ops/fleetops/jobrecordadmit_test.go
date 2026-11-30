package fleetops

import (
	"database/sql"
	"errors"
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/jobrecord"
	"github.com/junioryono/billet/internal/state"
)

// A READER WHO MAY NOT SEE A JOB LEARNS NOTHING OF IT, ITS FAILURES INCLUDED,
// and a reader who may is shown the record or a refusal, never a record with a
// part the ledger could not read worded into it.
//
// The job's egress row is broken so that reading it fails. Admit is asked
// before any part is read, so a refused reader gets ErrNotAdmitted and never
// that failure; a strict read by an admitted one fails on it; and the
// operator's read, neither, words it into the record.
func TestAReaderIsAdmittedBeforeAPartIsReadAndAStrictReadRefusesWhatFailed(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	lease := seedJob(t, stateDir, jobSeed{requestID: 9, job: &alloc.HistoryJob{
		JobID: "61001", Owner: "acme", Repository: "api", Event: "push",
		WorkflowRef: "acme/api/.github/workflows/ci.yml@refs/heads/main", Name: "test",
	}, egress: &alloc.JobEgress{Queries: 7}})

	db, err := state.Open(t.Context(), stateDir)
	if err != nil {
		t.Fatalf("open the ledger: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close the ledger: %v", err)
		}
	})
	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE job_egress SET report = 'nope' WHERE lease_id = $1`, lease)

		return err
	}); err != nil {
		t.Fatalf("break the egress row: %v", err)
	}

	tier := config.Tier{
		Label: "billet-2vcpu", Provider: config.ProviderDocker, GuestOS: config.GuestLinux,
		VCPU: 2, Memory: 8 * config.GiB, Image: "ubuntu:24.04",
	}
	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 8, MaxMemory: 32 * config.GiB}, []config.Tier{tier})
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	var asked []string
	refuse := func(repo string) bool {
		asked = append(asked, repo)

		return false
	}
	for _, strict := range []bool{false, true} {
		asked = nil
		_, err := jobrecord.Read(t.Context(), a, lease, jobrecord.ReadOptions{Admit: refuse, Strict: strict})
		if !errors.Is(err, jobrecord.ErrNotAdmitted) {
			t.Errorf("strict %v: a refused reader got %v, not ErrNotAdmitted", strict, err)
		}
		if len(asked) != 1 || asked[0] != "acme/api" {
			t.Errorf("strict %v: Admit was asked about %q, not once about the job's repository", strict, asked)
		}
	}

	admit := func(string) bool { return true }
	if _, err := jobrecord.Read(t.Context(), a, lease, jobrecord.ReadOptions{Admit: admit, Strict: true}); err == nil ||
		errors.Is(err, jobrecord.ErrNotAdmitted) {
		t.Errorf("a strict read of a job whose egress row is broken: %v, not the read's failure", err)
	}

	rec, err := jobrecord.Read(t.Context(), a, lease, jobrecord.ReadOptions{Admit: admit})
	if err != nil {
		t.Fatalf("the operator's read: %v", err)
	}
	if rec.EgressUnreadable == "" || rec.Egress != nil {
		t.Errorf("the operator's read does not say the egress row could not be read: %q, %+v",
			rec.EgressUnreadable, rec.Egress)
	}
}
