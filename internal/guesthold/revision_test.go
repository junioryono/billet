package guesthold

import (
	"io"
	"strconv"
	"strings"
	"testing"
	"time"
)

// A PROOF ANSWERS THE REVISION OF THE BARRIER IT RAN (#1008), which says what else the
// guest's billet does: an older guest's revision 1 is accepted and runs no receiver of
// secrets, and this billet's runs one.
func TestAProofAnswersItsBarriersRevision(t *testing.T) {
	t.Parallel()

	if BarrierRevision < SecretsRevision || BarrierRevision < CloneRevision {
		t.Fatalf("this billet's barrier is revision %d, below the receiver's %d or the clone's %d, which its "+
			"guest runs", BarrierRevision, SecretsRevision, CloneRevision)
	}

	// THE CLONE'S REVISION IS ITS OWN: a revision-2 guest receives secrets and clones
	// nothing, so its workspaces say their golden predates the clone.
	if ClonesCheckout(SecretsRevision) || !ClonesCheckout(CloneRevision) || ClonesCheckout(MinBarrierRevision) {
		t.Fatalf("ClonesCheckout(%d, %d, %d) = %t, %t, %t; want false, true, false", SecretsRevision, CloneRevision,
			MinBarrierRevision, ClonesCheckout(SecretsRevision), ClonesCheckout(CloneRevision),
			ClonesCheckout(MinBarrierRevision))
	}

	for revision, receives := range map[int]bool{MinBarrierRevision: false, SecretsRevision: true,
		SecretsRevision + 1: true} {
		asked := time.Now()
		said := "held\nunique " + anIdentity.String() + " barrier " + strconv.Itoa(revision) + "\nclock " +
			strconv.FormatInt(asked.Add(100*time.Millisecond).UnixNano(), 10) + "\n"

		times := []time.Time{asked, asked, asked.Add(200 * time.Millisecond)}
		now := func() time.Time {
			at := times[0]
			times = times[1:]

			return at
		}

		id, got, err := ProveUniqueRevision(struct {
			io.Reader
			io.Writer
		}{strings.NewReader(said), io.Discard}, now)
		if err != nil || id != anIdentity || got != revision {
			t.Errorf("a proof of revision %d = %v, %d, %v", revision, id, got, err)

			continue
		}

		if ReceivesSecrets(got) != receives {
			t.Errorf("a guest of revision %d receives secrets: %t, want %t", revision, ReceivesSecrets(got), receives)
		}
	}
}

// A SCHEDULED RUN'S PROMPT IS REVISION 7'S (#1321): a golden captured by a billet before then
// starts its agent asked nothing, so its node refuses the start before the fork is released.
func TestOnlyAGuestOfTheTaskRevisionTakesAnAgentTask(t *testing.T) {
	t.Parallel()

	if BarrierRevision < TaskRevision {
		t.Fatalf("this billet's barrier is revision %d, below the task's %d, which its start asks",
			BarrierRevision, TaskRevision)
	}

	for revision, takes := range map[int]bool{MinBarrierRevision: false, HomesRevision: false,
		ForkRevision: false, TokenRevision: false, 7: true, 8: true} {
		if TakesAgentTask(revision) != takes {
			t.Errorf("a guest of revision %d takes an agent task: %t, want %t", revision, TakesAgentTask(revision),
				takes)
		}
	}
}

// A HOME IS MOUNTED ONLY BY A GUEST WHOSE BARRIER SAYS ITS RECEIVER DOES (#513): a golden
// captured by a billet before then has a receiver that refuses a home it does not know,
// and its node refuses the start rather than wait on it.
func TestOnlyAGuestOfTheHomesRevisionMountsAHome(t *testing.T) {
	t.Parallel()

	if BarrierRevision < HomesRevision {
		t.Fatalf("this billet's barrier is revision %d, below the homes' %d, which its receiver mounts",
			BarrierRevision, HomesRevision)
	}

	// THE NUMBERS THEMSELVES, which goldens already captured carry in their proofs: a guest
	// of revision 4 mounts a home and one of 3 does not, whatever the constants become.
	if ReceivesHome(3) || !ReceivesHome(4) {
		t.Errorf("revision 3 mounts a home: %t, revision 4: %t; want false and true", ReceivesHome(3), ReceivesHome(4))
	}

	if !ClonesCheckout(3) || !ClonesCheckout(4) {
		t.Errorf("revision 3 clones: %t, revision 4: %t; want both", ClonesCheckout(3), ClonesCheckout(4))
	}

	// A GUEST THAT CLONES AND MOUNTS NO HOME (#1150's revision) is handed no key.
	if HomesRevision <= CloneRevision {
		t.Fatalf("the homes' revision %d is not past the clone's %d, whose guests mount no home", HomesRevision,
			CloneRevision)
	}

	for revision, mounts := range map[int]bool{MinBarrierRevision: false, SecretsRevision: false,
		CloneRevision: false, HomesRevision: true, HomesRevision + 1: true} {
		if ReceivesHome(revision) != mounts {
			t.Errorf("a guest of revision %d mounts a home: %t, want %t", revision, ReceivesHome(revision), mounts)
		}
	}
}

// A FORK'S HOLD AND COPY ARE REVISION 5'S (#1150): a guest of the revision before holds
// nothing for a view and copies nothing, so its node refuses rather than waits on it; this
// billet's guest does both.
func TestAGuestForksFromTheRevisionThatHoldsAndCopies(t *testing.T) {
	t.Parallel()

	if BarrierRevision < ForkRevision {
		t.Fatalf("this billet's barrier is revision %d, below the fork's %d, which its guest runs", BarrierRevision,
			ForkRevision)
	}

	for revision, forks := range map[int]bool{MinBarrierRevision: false, CloneRevision: false, HomesRevision: false,
		ForkRevision: true, ForkRevision + 1: true} {
		if ForksCheckout(revision) != forks {
			t.Errorf("a guest of revision %d forks: %t, want %t", revision, ForksCheckout(revision), forks)
		}
	}
}

// A REPOSITORY TOKEN IS HELD BY THE RECEIVER FROM REVISION 6 (#1191): a guest of the
// revision before reads its token from its metadata, which no token reaches any more, so its
// node gives it none; this billet's guest holds one.
func TestAGuestHoldsItsTokenFromTheRevisionThatReceivesIt(t *testing.T) {
	t.Parallel()

	if BarrierRevision < TokenRevision {
		t.Fatalf("this billet's barrier is revision %d, below the token's %d, which its guest runs", BarrierRevision,
			TokenRevision)
	}

	for revision, holds := range map[int]bool{MinBarrierRevision: false, SecretsRevision: false, HomesRevision: false,
		ForkRevision: false, TokenRevision: true, TokenRevision + 1: true} {
		if ReceivesToken(revision) != holds {
			t.Errorf("a guest of revision %d holds its token: %t, want %t", revision, ReceivesToken(revision), holds)
		}
	}
}

// A HOME'S PERSISTED DIRECTORIES ARE LINKED FROM REVISION 9 (#1339): a golden captured by a
// billet before then reads no list, so its node says its home persists nothing; this
// billet's guest links them.
func TestAGuestLinksItsHomesPersistedDirectoriesFromTheRevisionThatDoes(t *testing.T) {
	t.Parallel()

	if BarrierRevision < PersistRevision {
		t.Fatalf("this billet's barrier is revision %d, below the persisted directories' %d, which its start links",
			BarrierRevision, PersistRevision)
	}

	// THE NUMBERS THEMSELVES, which goldens already captured carry in their proofs.
	for revision, links := range map[int]bool{MinBarrierRevision: false, HomesRevision: false, TokenRevision: false,
		WarmStackRevision: false, 9: true, 10: true} {
		if PersistsHomeDirs(revision) != links {
			t.Errorf("a guest of revision %d links its home's persisted directories: %t, want %t", revision,
				PersistsHomeDirs(revision), links)
		}
	}
}

// A SCHEDULED RUN MAY START WITH NOBODY THERE FROM REVISION 10 (#1520, #1521): a golden
// captured by a billet before then neither trusts its checkout nor gives git its owner's
// identity, so its run would stop at a dialog or fail to commit; this billet's guest does
// both.
func TestAGuestRunsUnattendedFromTheRevisionThatTrustsAndIdentifies(t *testing.T) {
	t.Parallel()

	if BarrierRevision < UnattendedRevision {
		t.Fatalf("this billet's barrier is revision %d, below the unattended run's %d, which its start makes",
			BarrierRevision, UnattendedRevision)
	}

	// THE NUMBERS THEMSELVES, which goldens already captured carry in their proofs.
	for revision, runs := range map[int]bool{MinBarrierRevision: false, TaskRevision: false, PersistRevision: false,
		10: true, 11: true} {
		if RunsUnattended(revision) != runs {
			t.Errorf("a guest of revision %d runs unattended: %t, want %t", revision, RunsUnattended(revision), runs)
		}
	}
}
