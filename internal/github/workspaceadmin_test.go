package github

import (
	"errors"
	"testing"
)

// ONLY AN ADMIN IS PROVED AN ADMIN: write (which is maintain too), read and none each
// refuse as a refusal, never as could-not-tell; and the proof names the repository
// and the login as GitHub spells them.
func TestOnlyAnAdminIsProvedAnAdmin(t *testing.T) {
	t.Parallel()

	f := newWorkspacesFake(t)
	f.perm = map[string]any{"permission": "admin", "user": map[string]any{"id": fakeUserID,
		"permissions": map[string]any{"push": true, "admin": true}}}
	f.repo["full_name"] = "Acme/Widgets"

	proof, err := f.tokens(t, OrganizationTarget("acme")).ProveRepositoryAdmin(t.Context(), adaOnWidgets)
	if err != nil {
		t.Fatalf("an admin: %v", err)
	}

	// THE REPOSITORY AS GITHUB SPELLS IT, never as the request did.
	if proof != (AdminProof{RepositoryID: fakeRepoID, Repository: "Acme/Widgets", OrgID: fakeOrgID,
		UserID: fakeUserID, Login: "ada"}) {
		t.Errorf("the proof is %+v", proof)
	}

	// WITH NO FLAGS AT ALL, the role alone answers: the record measured the role.
	f = newWorkspacesFake(t)
	f.perm = map[string]any{"permission": "admin", "user": map[string]any{"id": fakeUserID}}

	if _, err := f.tokens(t, OrganizationTarget("acme")).ProveRepositoryAdmin(t.Context(), adaOnWidgets); err != nil {
		t.Errorf("an admin answered without flags: %v", err)
	}

	// MAINTAIN IS ANSWERED AS WRITE, so write stands for it.
	for role, push := range map[string]bool{"write": true, "read": false, "none": false} {
		f := newWorkspacesFake(t)
		f.perm = map[string]any{"permission": role, "user": map[string]any{"id": fakeUserID,
			"permissions": map[string]any{"push": push, "admin": false}}}

		_, err := f.tokens(t, OrganizationTarget("acme")).ProveRepositoryAdmin(t.Context(), adaOnWidgets)
		if !errors.Is(err, ErrNotAdmin) || Undecided(err) {
			t.Errorf("role %s: %v, want ErrNotAdmin and not could-not-tell", role, err)
		}
	}
}

// AN ADMIN ROLE WHOSE FLAGS DISAGREE, or another role claiming the admin flag, and an
// answer about someone else, are could-not-tell, never a proof and never a refusal.
func TestAnAdminAnswerThatContradictsItselfIsUndecided(t *testing.T) {
	t.Parallel()

	for name, perm := range map[string]map[string]any{
		"admin without its flag": {"permission": "admin", "user": map[string]any{"id": fakeUserID,
			"permissions": map[string]any{"push": true, "admin": false}}},
		"admin without push": {"permission": "admin", "user": map[string]any{"id": fakeUserID,
			"permissions": map[string]any{"push": false, "admin": true}}},
		"write with the admin flag": {"permission": "write", "user": map[string]any{"id": fakeUserID,
			"permissions": map[string]any{"push": true, "admin": true}}},
		"about another user": {"permission": "admin", "user": map[string]any{"id": fakeUserID + 1,
			"permissions": map[string]any{"push": true, "admin": true}}},
		"write without push": {"permission": "write", "user": map[string]any{"id": fakeUserID,
			"permissions": map[string]any{"push": false, "admin": false}}},
		"read with push": {"permission": "read", "user": map[string]any{"id": fakeUserID,
			"permissions": map[string]any{"push": true, "admin": false}}},
		"an admin flag that is no boolean": {"permission": "write", "user": map[string]any{"id": fakeUserID,
			"permissions": map[string]any{"push": true, "admin": "yes"}}},
		"an admin with a null push": {"permission": "admin", "user": map[string]any{"id": fakeUserID,
			"permissions": map[string]any{"push": nil, "admin": true}}},
		"a writer with a null admin flag": {"permission": "write", "user": map[string]any{"id": fakeUserID,
			"permissions": map[string]any{"push": true, "admin": nil}}},
		"an admin whose permissions are null": {"permission": "admin", "user": map[string]any{"id": fakeUserID,
			"permissions": nil}},
		"a role the record never measured": {"permission": "triage", "user": map[string]any{"id": fakeUserID}},
		"an admin who reads nothing": {"permission": "admin", "user": map[string]any{"id": fakeUserID,
			"permissions": map[string]any{"pull": false, "push": true, "admin": true}}},
		"no role that maintains": {"permission": "none", "user": map[string]any{"id": fakeUserID,
			"permissions": map[string]any{"maintain": true}}},
		"a reader who maintains": {"permission": "read", "user": map[string]any{"id": fakeUserID,
			"permissions": map[string]any{"maintain": true}}},
		"an admin who does not maintain": {"permission": "admin", "user": map[string]any{"id": fakeUserID,
			"permissions": map[string]any{"maintain": false, "admin": true}}},
		"no role that triages": {"permission": "none", "user": map[string]any{"id": fakeUserID,
			"permissions": map[string]any{"triage": true}}},
		"a writer who does not triage": {"permission": "write", "user": map[string]any{"id": fakeUserID,
			"permissions": map[string]any{"triage": false}}},
		"an admin who does not triage": {"permission": "admin", "user": map[string]any{"id": fakeUserID,
			"permissions": map[string]any{"triage": false, "admin": true}}},
		"a maintain flag that is no boolean": {"permission": "write", "user": map[string]any{"id": fakeUserID,
			"permissions": map[string]any{"maintain": "yes"}}},
		"no role that reads": {"permission": "none", "user": map[string]any{"id": fakeUserID,
			"permissions": map[string]any{"pull": true, "push": false, "admin": false}}},
		"an admin whose pull flag is null": {"permission": "admin", "user": map[string]any{"id": fakeUserID,
			"permissions": map[string]any{"pull": nil, "push": true, "admin": true}}},
	} {
		f := newWorkspacesFake(t)
		f.perm = perm

		_, err := f.tokens(t, OrganizationTarget("acme")).ProveRepositoryAdmin(t.Context(), adaOnWidgets)
		if !Undecided(err) || errors.Is(err, ErrNotAdmin) {
			t.Errorf("%s: %v, want could-not-tell", name, err)
		}
	}
}

// A REPOSITORY OF ANOTHER ACCOUNT, one GitHub answers for under another id, and an
// account that is not a person are never proved, whatever the role.
func TestAnAdminOfARepositoryElsewhereIsNotProved(t *testing.T) {
	t.Parallel()

	admin := map[string]any{"permission": "admin", "user": map[string]any{"id": fakeUserID}}

	f := newWorkspacesFake(t)
	f.perm = admin

	other := adaOnWidgets
	other.OrgID = fakeOrgID + 1

	if _, err := f.tokens(t, OrganizationTarget("acme")).ProveRepositoryAdmin(t.Context(), other); !errors.Is(err,
		ErrOutsideTarget) {
		t.Errorf("a repository of another account: %v, want ErrOutsideTarget", err)
	}

	f = newWorkspacesFake(t)
	f.perm = admin
	f.repo["id"] = fakeRepoID + 1

	if _, err := f.tokens(t, OrganizationTarget("acme")).ProveRepositoryAdmin(t.Context(),
		adaOnWidgets); !Undecided(err) {
		t.Errorf("an answer for another repository: %v, want could-not-tell", err)
	}

	f = newWorkspacesFake(t)
	f.perm = admin
	f.user["type"] = "Organization"

	if _, err := f.tokens(t, OrganizationTarget("acme")).ProveRepositoryAdmin(t.Context(),
		adaOnWidgets); !errors.Is(err, ErrNoWriteAccess) || Undecided(err) {
		t.Errorf("an account that is not a person: %v, want ErrNoWriteAccess", err)
	}
}

// THE WRITE PROOF NEVER READS THE ADMIN FLAG, so one that is malformed changes
// nothing it decides.
func TestAMalformedAdminFlagChangesNoWriteProof(t *testing.T) {
	t.Parallel()

	f := newWorkspacesFake(t)
	f.perm = map[string]any{"permission": "write", "user": map[string]any{"id": fakeUserID,
		"permissions": map[string]any{"push": true, "admin": "yes"}}}

	if _, err := f.tokens(t, OrganizationTarget("acme")).ProveWriteAccess(t.Context(), adaOnWidgets); err != nil {
		t.Errorf("a writer whose admin flag is malformed: %v", err)
	}
}

// AN ANSWER WHOSE MAINTAIN AND TRIAGE FLAGS AGREE WITH ITS ROLE is judged by its role:
// an admin holding every flag is proved, and a writer or a maintainer (answered as
// write) or a reader, each with what its role holds, is refused, never could-not-tell.
func TestFlagsThatAgreeWithTheRoleAreJudgedByIt(t *testing.T) {
	t.Parallel()

	f := newWorkspacesFake(t)
	f.perm = map[string]any{"permission": "admin", "user": map[string]any{"id": fakeUserID,
		"permissions": map[string]any{"admin": true, "maintain": true, "push": true, "triage": true, "pull": true}}}

	if _, err := f.tokens(t, OrganizationTarget("acme")).ProveRepositoryAdmin(t.Context(), adaOnWidgets); err != nil {
		t.Errorf("an admin holding every flag: %v", err)
	}

	for name, perms := range map[string]map[string]any{
		"a writer": {"permission": "write", "user": map[string]any{"id": fakeUserID, "permissions": map[string]any{
			"admin": false, "maintain": false, "push": true, "triage": true, "pull": true}}},
		"a maintainer": {"permission": "write", "user": map[string]any{"id": fakeUserID, "permissions": map[string]any{
			"admin": false, "maintain": true, "push": true, "triage": true, "pull": true}}},
		"a reader": {"permission": "read", "user": map[string]any{"id": fakeUserID, "permissions": map[string]any{
			"admin": false, "maintain": false, "push": false, "triage": false, "pull": true}}},
		"a triager": {"permission": "read", "user": map[string]any{"id": fakeUserID, "permissions": map[string]any{
			"admin": false, "maintain": false, "push": false, "triage": true, "pull": true}}},
	} {
		f := newWorkspacesFake(t)
		f.perm = perms

		_, err := f.tokens(t, OrganizationTarget("acme")).ProveRepositoryAdmin(t.Context(), adaOnWidgets)
		if !errors.Is(err, ErrNotAdmin) || Undecided(err) {
			t.Errorf("%s: %v, want ErrNotAdmin", name, err)
		}
	}
}
