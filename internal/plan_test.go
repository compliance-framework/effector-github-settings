package internal

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// planRepo has the owner and four other direct collaborators, two invitations, and signoff off.
func planRepo(f *fakeGitHub) {
	f.addRepo("acme/repo-1", &fakeRepo{
		collaborators: []string{"carol", "Alice", "acme", "bob", "dependabot-ops"},
		invitations:   []fakeInvitation{{id: 9, login: "Dependabot-Ops"}, {id: 7, login: "dave"}, {id: 3, email: "eve@example.com"}},
	})
}

func enforcing(mode, keep string, invitations bool, signoff string) *Params {
	p := DefaultParams()
	p.Mode = mode
	p.Remediations.DirectCollaborators = DirectCollaborators{Enabled: true, Keep: keep, Invitations: invitations}
	if signoff != "" {
		p.Remediations.WebCommitSignoff = WebCommitSignoff{Enabled: true, Value: signoff}
	}
	return p
}

func mustKeep(t *testing.T, s string) *KeepList {
	t.Helper()
	k, err := ParseKeep(s)
	require.NoError(t, err)
	return k
}

func readPlan(t *testing.T, f *fakeGitHub, p *Params, keep string) *Plan {
	t.Helper()
	st, err := read(testCtx(t), newTestClient(t, f.url(), testToken), testRepo, p)
	require.NoError(t, err)
	return ComputePlan(testRepo, p, mustKeep(t, keep), st)
}

func TestReadOnlyWhatIsEnforced(t *testing.T) {
	f := newFakeGitHub(t)
	planRepo(f)
	c := newTestClient(t, f.url(), testToken)

	onlySignoff := DefaultParams()
	onlySignoff.Remediations.WebCommitSignoff.Enabled = true
	_, err := read(testCtx(t), c, testRepo, onlySignoff)
	require.NoError(t, err)
	assert.Equal(t, []string{"GET /repos/acme/repo-1"}, f.recorded(), "collaborators aren't read when not enforced")

	st, err := read(testCtx(t), c, testRepo, enforcing(ModeApply, "", false, ""))
	require.NoError(t, err)
	assert.Len(t, st.Collaborators, 5)
	assert.Nil(t, st.Invitations)
	assert.NotContains(t, f.recorded(), "GET /repos/acme/repo-1/invitations")

	f.failOn("GET /repos/acme/repo-1/invitations", 429, "API rate limit exceeded")
	_, err = read(testCtx(t), c, testRepo, enforcing(ModeApply, "", true, ""))
	assert.EqualError(t, err, "GET /repos/acme/repo-1/invitations: 429 API rate limit exceeded")
}

func TestComputePlan(t *testing.T) {
	f := newFakeGitHub(t)
	planRepo(f)

	plan := readPlan(t, f, enforcing(ModeDryRun, "", true, SignoffRequired), "")
	assert.Equal(t, &Plan{
		Mode:                ModeDryRun,
		Repository:          "acme/repo-1",
		RemoveCollaborators: []string{"Alice", "bob", "carol", "dependabot-ops"},
		CancelInvitations:   []PlannedInvitation{{ID: 7, Login: "dave"}, {ID: 9, Login: "Dependabot-Ops"}, {ID: 3, Login: "eve@example.com"}},
		WebCommitSignoff:    SignoffRequired,
		Kept:                []string{"acme"},
	}, plan, "the owner is never removed; names sort case-insensitively")
	assert.False(t, plan.Empty())

	plan = readPlan(t, f, enforcing(ModeApply, "", true, ""), " ALICE, @dependabot-OPS ")
	assert.Equal(t, []string{"bob", "carol"}, plan.RemoveCollaborators)
	assert.Equal(t, []string{"acme", "Alice", "dependabot-ops"}, plan.Kept)
	assert.Equal(t, []PlannedInvitation{{ID: 7, Login: "dave"}, {ID: 3, Login: "eve@example.com"}}, plan.CancelInvitations,
		"an invitation for a kept login stays; an email invitation can't be kept")
	assert.Empty(t, plan.WebCommitSignoff, "signoff not enforced")
}

func TestComputePlanSignoffBothWays(t *testing.T) {
	for _, tc := range []struct {
		current bool
		want    string
		change  string
	}{
		{false, SignoffRequired, SignoffRequired},
		{true, SignoffNotRequired, SignoffNotRequired},
		{true, SignoffRequired, ""},
		{false, SignoffNotRequired, ""},
	} {
		p := DefaultParams()
		p.Remediations.WebCommitSignoff = WebCommitSignoff{Enabled: true, Value: tc.want}
		st := &State{Repo: &repository{FullName: "acme/repo-1", WebCommitSignoffRequired: tc.current}}
		plan := ComputePlan(testRepo, p, mustKeep(t, ""), st)
		assert.Equal(t, tc.change, plan.WebCommitSignoff, "current %v, want %s", tc.current, tc.want)
		assert.Equal(t, tc.change == "", plan.Empty())
	}
}

func TestExecute(t *testing.T) {
	f := newFakeGitHub(t)
	planRepo(f)
	c := newTestClient(t, f.url(), testToken)
	plan := readPlan(t, f, enforcing(ModeApply, "dependabot-ops", true, SignoffRequired), "dependabot-ops")

	done, err := execute(testCtx(t), c, testRepo, plan)
	require.NoError(t, err)
	assert.Equal(t, &Done{
		RemovedCollaborators: []string{"Alice", "bob", "carol"},
		CancelledInvitations: []string{"dave", "eve@example.com"},
		WebCommitSignoff:     SignoffRequired,
	}, done)
	assert.Equal(t, []string{
		"DELETE /repos/acme/repo-1/collaborators/Alice",
		"DELETE /repos/acme/repo-1/collaborators/bob",
		"DELETE /repos/acme/repo-1/collaborators/carol",
		"DELETE /repos/acme/repo-1/invitations/7",
		"DELETE /repos/acme/repo-1/invitations/3",
		"PATCH /repos/acme/repo-1",
	}, f.writes(), "collaborators, then invitations, then signoff")
	after := f.repo("acme/repo-1")
	assert.ElementsMatch(t, []string{"acme", "dependabot-ops"}, after.collaborators)
	assert.Equal(t, []fakeInvitation{{id: 9, login: "Dependabot-Ops"}}, after.invitations)
	assert.True(t, after.signoff)

	assert.True(t, readPlan(t, f, enforcing(ModeApply, "", true, SignoffRequired), "dependabot-ops").Empty(), "compliant afterwards")
}

func TestExecuteStopsAtFirstError(t *testing.T) {
	f := newFakeGitHub(t)
	planRepo(f)
	f.failOn("DELETE /repos/acme/repo-1/collaborators/carol", 403, "Must have admin rights to Repository.")
	plan := readPlan(t, f, enforcing(ModeApply, "", true, SignoffRequired), "dependabot-ops")

	done, err := execute(testCtx(t), newTestClient(t, f.url(), testToken), testRepo, plan)
	require.Error(t, err)
	assert.Equal(t, []string{"Alice", "bob"}, done.RemovedCollaborators, "what was done before the error is returned")
	assert.Equal(t, "DELETE /repos/acme/repo-1/collaborators/carol: 403 Must have admin rights to Repository.; changed before the error: removed 2 direct collaborators (Alice, bob)",
		failedMessage(err, done))
	assert.Len(t, f.repo("acme/repo-1").invitations, 3, "nothing after the error runs")
	assert.False(t, f.repo("acme/repo-1").signoff)
}

func TestExecuteSignoffKeptByGitHub(t *testing.T) {
	f := newFakeGitHub(t)
	f.addRepo("acme/repo-1", &fakeRepo{signoff: true})
	f.keepSignoff = true
	plan := &Plan{Mode: ModeApply, Repository: "acme/repo-1", WebCommitSignoff: SignoffNotRequired}

	done, err := execute(testCtx(t), newTestClient(t, f.url(), testToken), testRepo, plan)
	require.Error(t, err)
	assert.Equal(t, "PATCH /repos/acme/repo-1: GitHub kept web commit signoff required (an organization policy may enforce it)", err.Error())
	assert.Empty(t, done.WebCommitSignoff)
}

func TestExecuteRefusesBadLogin(t *testing.T) {
	f := newFakeGitHub(t)
	f.addRepo("acme/repo-1", &fakeRepo{})
	plan := &Plan{Mode: ModeApply, Repository: "acme/repo-1", RemoveCollaborators: []string{"../../orgs/acme"}}

	_, err := execute(testCtx(t), newTestClient(t, f.url(), testToken), testRepo, plan)
	assert.EqualError(t, err, `refusing to remove "../../orgs/acme": not a GitHub login`)
	assert.Empty(t, f.recorded())
}

func TestMessages(t *testing.T) {
	assert.Equal(t, msgCompliant, dryRunMessage(&Plan{}))
	assert.Equal(t, "dry-run: would remove 3 direct collaborators (alice, bob, carol), cancel 1 invitation (dave), set web commit signoff to required",
		dryRunMessage(&Plan{
			RemoveCollaborators: []string{"alice", "bob", "carol"},
			CancelInvitations:   []PlannedInvitation{{ID: 7, Login: "dave"}},
			WebCommitSignoff:    SignoffRequired,
		}))
	assert.Equal(t, "dry-run: would remove 1 direct collaborator (alice)", dryRunMessage(&Plan{RemoveCollaborators: []string{"alice"}}))

	assert.Equal(t, msgCompliant, appliedMessage(&Done{}))
	assert.Equal(t, "applied: removed 2 direct collaborators (alice, bob), cancelled 2 invitations (dave, eve@example.com), set web commit signoff to not-required",
		appliedMessage(&Done{
			RemovedCollaborators: []string{"alice", "bob"},
			CancelledInvitations: []string{"dave", "eve@example.com"},
			WebCommitSignoff:     SignoffNotRequired,
		}))
	assert.Equal(t, "boom", failedMessage(errors.New("boom"), &Done{}))
	assert.Equal(t, "boom", failedMessage(errors.New("boom"), nil))

	var many []string
	for i := range 25 {
		many = append(many, fmt.Sprintf("user-%02d", i))
	}
	assert.Equal(t, "applied: removed 25 direct collaborators (user-00, user-01, user-02, user-03, user-04, user-05, user-06, user-07, user-08, user-09 and 15 more)",
		appliedMessage(&Done{RemovedCollaborators: many}), "at most maxListed names per change")
}
