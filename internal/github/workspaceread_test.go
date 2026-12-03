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

// A GRANTEE'S WRITE PROOF IS HELD TO EVERY FLAG OF THEIR ROLE (#1322): admin and write
// prove; read refuses as ErrNoWriteAccess; a write role that pulls nothing, or a role no
// record measured, is could-not-tell; an archived repository refuses.
func TestAGranteesWriteIsProvedOnEveryFlag(t *testing.T) {
	t.Parallel()

	// NO ROLE AT ALL is a refusal to write that says reading is refused too.
	none := newWorkspacesFake(t)
	none.perm = map[string]any{"permission": "none", "user": map[string]any{"id": fakeUserID,
		"permissions": map[string]any{"pull": false, "push": false}}}

	if _, err := none.tokens(t, OrganizationTarget("acme")).ProveGranteeWrite(t.Context(), adaOnWidgets); !errors.Is(err,
		ErrNoWriteAccess) || !errors.Is(err, ErrNoReadAccess) {
		t.Errorf("no role at all: %v, want both ErrNoWriteAccess and ErrNoReadAccess", err)
	}

	// AN ACCOUNT THAT IS NOT A PERSON, asked whether it writes, is told it reads nothing too.
	org := newWorkspacesFake(t)
	org.perm = map[string]any{"permission": "write", "user": map[string]any{"id": fakeUserID}}
	org.user["type"] = "Organization"

	if _, err := org.tokens(t, OrganizationTarget("acme")).ProveGranteeWrite(t.Context(), adaOnWidgets); !errors.Is(err,
		ErrNoWriteAccess) || !errors.Is(err, ErrNoReadAccess) || !errors.Is(err, ErrNoSuchPerson) || Undecided(err) {
		t.Errorf("an account that is not a person: %v, want ErrNoWriteAccess, ErrNoReadAccess and ErrNoSuchPerson",
			err)
	}

	for role, want := range map[string]string{"admin": "yes", "write": "yes", "read": "no"} {
		f := newWorkspacesFake(t)
		f.perm = map[string]any{"permission": role, "user": map[string]any{"id": fakeUserID,
			"permissions": map[string]any{"pull": true, "push": role != "read", "admin": role == "admin"}}}

		_, err := f.tokens(t, OrganizationTarget("acme")).ProveGranteeWrite(t.Context(), adaOnWidgets)

		switch {
		case want == "yes" && err != nil:
			t.Errorf("role %s: %v", role, err)
		case want == "no" && (!errors.Is(err, ErrNoWriteAccess) || errors.Is(err, ErrNoReadAccess) || Undecided(err)):
			t.Errorf("role %s: %v, want ErrNoWriteAccess", role, err)
		}
	}

	for name, perm := range map[string]map[string]any{
		"a writer who pulls nothing": {"permission": "write", "user": map[string]any{"id": fakeUserID,
			"permissions": map[string]any{"pull": false, "push": true}}},
		"a role no record measured": {"permission": "triage", "user": map[string]any{"id": fakeUserID}},
	} {
		f := newWorkspacesFake(t)
		f.perm = perm

		_, err := f.tokens(t, OrganizationTarget("acme")).ProveGranteeWrite(t.Context(), adaOnWidgets)
		if !Undecided(err) || errors.Is(err, ErrNoWriteAccess) {
			t.Errorf("%s: %v, want could-not-tell", name, err)
		}
	}

	f := newWorkspacesFake(t)
	f.perm = map[string]any{"permission": "admin", "user": map[string]any{"id": fakeUserID}}
	f.repo["archived"] = true

	if _, err := f.tokens(t, OrganizationTarget("acme")).ProveGranteeWrite(t.Context(), adaOnWidgets); !errors.Is(err,
		ErrNoWriteAccess) {
		t.Errorf("an archived repository: %v, want ErrNoWriteAccess", err)
	}
}
