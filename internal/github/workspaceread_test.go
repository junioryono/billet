package github

import (
	"errors"
	"testing"
)

// READ, WRITE AND ADMIN ARE PROVED ABLE TO READ, and none refuses as a refusal, never as
// could-not-tell (#1322).
func TestAReaderAWriterAndAnAdminAreProvedAbleToRead(t *testing.T) {
	t.Parallel()

	for role, flags := range map[string]map[string]any{
		"admin": {"pull": true, "push": true, "admin": true},
		"write": {"pull": true, "push": true, "admin": false},
		"read":  {"pull": true, "push": false, "admin": false},
	} {
		f := newWorkspacesFake(t)
		f.perm = map[string]any{"permission": role, "user": map[string]any{"id": fakeUserID, "permissions": flags}}

		proof, err := f.tokens(t, OrganizationTarget("acme")).ProveReadAccess(t.Context(), adaOnWidgets)
		if err != nil {
			t.Errorf("role %s: %v", role, err)

			continue
		}

		if proof != (ReadProof{RepositoryID: fakeRepoID, UserID: fakeUserID, Login: "ada", Permission: role}) {
			t.Errorf("role %s: the proof is %+v", role, proof)
		}
	}

	f := newWorkspacesFake(t)
	f.perm = map[string]any{"permission": "none", "user": map[string]any{"id": fakeUserID,
		"permissions": map[string]any{"pull": false, "push": false, "admin": false}}}

	_, err := f.tokens(t, OrganizationTarget("acme")).ProveReadAccess(t.Context(), adaOnWidgets)
	if !errors.Is(err, ErrNoReadAccess) || Undecided(err) {
		t.Errorf("role none: %v, want ErrNoReadAccess and not could-not-tell", err)
	}

	// AN ACCOUNT THAT IS NOT A PERSON reads nothing, as a refusal.
	f = newWorkspacesFake(t)
	f.perm = map[string]any{"permission": "read", "user": map[string]any{"id": fakeUserID}}
	f.user["type"] = "Organization"

	if _, err := f.tokens(t, OrganizationTarget("acme")).ProveReadAccess(t.Context(), adaOnWidgets); !errors.Is(err,
		ErrNoReadAccess) || Undecided(err) {
		t.Errorf("an account that is not a person: %v, want ErrNoReadAccess", err)
	}
}

// A READ ANSWER THAT CONTRADICTS ITSELF, names a role no record measured, or is about
// someone else, is could-not-tell, never a proof and never a refusal.
func TestAReadAnswerThatContradictsItselfIsUndecided(t *testing.T) {
	t.Parallel()

	for name, perm := range map[string]map[string]any{
		"a reader who does not pull": {"permission": "read", "user": map[string]any{"id": fakeUserID,
			"permissions": map[string]any{"pull": false}}},
		"no role that pulls": {"permission": "none", "user": map[string]any{"id": fakeUserID,
			"permissions": map[string]any{"pull": true}}},
		"a reader who pushes": {"permission": "read", "user": map[string]any{"id": fakeUserID,
			"permissions": map[string]any{"pull": true, "push": true}}},
		"a role the record never measured": {"permission": "triage", "user": map[string]any{"id": fakeUserID}},
		"permissions written as null": {"permission": "read", "user": map[string]any{"id": fakeUserID,
			"permissions": nil}},
		"a pull flag that is no boolean": {"permission": "read", "user": map[string]any{"id": fakeUserID,
			"permissions": map[string]any{"pull": "yes"}}},
		"about another user": {"permission": "read", "user": map[string]any{"id": fakeUserID + 1}},
	} {
		f := newWorkspacesFake(t)
		f.perm = perm

		_, err := f.tokens(t, OrganizationTarget("acme")).ProveReadAccess(t.Context(), adaOnWidgets)
		if !Undecided(err) || errors.Is(err, ErrNoReadAccess) {
			t.Errorf("%s: %v, want could-not-tell", name, err)
		}
	}

	// A REPOSITORY OF ANOTHER ACCOUNT is never proved.
	f := newWorkspacesFake(t)
	f.perm = map[string]any{"permission": "read", "user": map[string]any{"id": fakeUserID}}

	other := adaOnWidgets
	other.OrgID = fakeOrgID + 1

	if _, err := f.tokens(t, OrganizationTarget("acme")).ProveReadAccess(t.Context(), other); !errors.Is(err,
		ErrOutsideTarget) {
		t.Errorf("a repository of another account: %v, want ErrOutsideTarget", err)
	}
}
