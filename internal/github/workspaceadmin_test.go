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

	proof, err := f.tokens(t, OrganizationTarget("acme")).ProveRepositoryAdmin(t.Context(), adaOnWidgets)
	if err != nil {
		t.Fatalf("an admin: %v", err)
	}

	if proof != (AdminProof{RepositoryID: fakeRepoID, Repository: "acme/widgets", OrgID: fakeOrgID,
		UserID: fakeUserID, Login: "ada"}) {
		t.Errorf("the proof is %+v", proof)
	}

	// WITH NO FLAGS AT ALL, the role alone answers: the record measured the role.
	f = newWorkspacesFake(t)
	f.perm = map[string]any{"permission": "admin", "user": map[string]any{"id": fakeUserID}}

	if _, err := f.tokens(t, OrganizationTarget("acme")).ProveRepositoryAdmin(t.Context(), adaOnWidgets); err != nil {
		t.Errorf("an admin answered without flags: %v", err)
	}

	for role, push := range map[string]bool{"write": true, "read": false, "none": false, "maintain": true} {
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
		adaOnWidgets); err == nil || Undecided(err) {
		t.Errorf("an account that is not a person: %v, want a refusal", err)
	}
}
