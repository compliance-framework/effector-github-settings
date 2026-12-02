package internal

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var testRepo = Repo{Owner: "acme", Name: "repo-1"}

func newTestClient(t *testing.T, apiURL, token string) *githubClient {
	t.Helper()
	cfg, err := ParsePluginConfig(map[string]any{"token": token, "api_url": apiURL})
	require.NoError(t, err)
	c, err := newGitHubClient(cfg)
	require.NoError(t, err)
	return c
}

func testCtx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return c
}

func TestClientReadsAndWrites(t *testing.T) {
	f := newFakeGitHub(t)
	f.addRepo("acme/repo-1", &fakeRepo{
		collaborators: []string{"acme", "alice", "bob"},
		invitations:   []fakeInvitation{{id: 7, login: "dave"}, {id: 9, email: "eve@example.com"}},
	})
	c := newTestClient(t, f.url(), testToken)
	ctx := testCtx(t)

	repo, err := c.getRepository(ctx, testRepo)
	require.NoError(t, err, "the fake answers 400 without GitHub's Accept and API version headers")
	assert.Equal(t, "acme/repo-1", repo.FullName)
	assert.Equal(t, "acme", repo.Owner.Login)
	assert.Equal(t, "https://github.com/acme/repo-1", repo.HTMLURL)
	assert.False(t, repo.WebCommitSignoffRequired)

	users, err := c.listDirectCollaborators(ctx, testRepo)
	require.NoError(t, err)
	assert.Equal(t, []user{{"acme"}, {"alice"}, {"bob"}}, users)

	invs, err := c.listInvitations(ctx, testRepo)
	require.NoError(t, err)
	require.Len(t, invs, 2)
	assert.Equal(t, "dave", invs[0].login())
	assert.Equal(t, "", invs[1].login(), "an email invitation has no invitee")
	assert.Equal(t, "eve@example.com", invs[1].Email)

	require.NoError(t, c.removeCollaborator(ctx, testRepo, "bob"))
	require.NoError(t, c.deleteInvitation(ctx, testRepo, 7))
	repo, err = c.setWebCommitSignoff(ctx, testRepo, true)
	require.NoError(t, err)
	assert.True(t, repo.WebCommitSignoffRequired)

	assert.Equal(t, []string{
		"DELETE /repos/acme/repo-1/collaborators/bob",
		"DELETE /repos/acme/repo-1/invitations/7",
		"PATCH /repos/acme/repo-1",
	}, f.writes())
	after := f.repo("acme/repo-1")
	assert.Equal(t, []string{"acme", "alice"}, after.collaborators)
	assert.Equal(t, []fakeInvitation{{id: 9, email: "eve@example.com"}}, after.invitations)
	assert.True(t, after.signoff)
}

func TestClientPaginates(t *testing.T) {
	f := newFakeGitHub(t)
	var many []string
	for i := range 250 {
		many = append(many, fmt.Sprintf("user-%03d", i))
	}
	f.addRepo("acme/repo-1", &fakeRepo{collaborators: many})
	c := newTestClient(t, f.url(), testToken)

	users, err := c.listDirectCollaborators(testCtx(t), testRepo)
	require.NoError(t, err)
	require.Len(t, users, 250)
	assert.Equal(t, "user-249", users[249].Login)

	f.mu.Lock()
	calls := append([]string(nil), f.calls...)
	f.mu.Unlock()
	require.Len(t, calls, 3, "100 per page")
	for _, call := range calls {
		assert.Contains(t, call, "per_page=100")
		assert.Contains(t, call, "affiliation=direct")
	}
}

func TestClientPageCap(t *testing.T) {
	f := newFakeGitHub(t)
	var many []string
	for i := range maxPages + 1 {
		many = append(many, fmt.Sprintf("user-%d", i))
	}
	f.addRepo("acme/repo-1", &fakeRepo{collaborators: many})
	f.pageSize = 1
	c := newTestClient(t, f.url(), testToken)

	_, err := c.listDirectCollaborators(testCtx(t), testRepo)
	require.Error(t, err)
	assert.Equal(t, fmt.Sprintf("GET /repos/acme/repo-1/collaborators: more than %d pages", maxPages), err.Error())
	assert.Len(t, f.recorded(), maxPages)
}

func TestClientRefusesOffHostLinks(t *testing.T) {
	f := newFakeGitHub(t)
	f.addRepo("acme/repo-1", &fakeRepo{collaborators: []string{"a", "b", "c"}})
	f.pageSize = 2
	f.nextHost = "evil.example"
	c := newTestClient(t, f.url(), testToken)

	_, err := c.listDirectCollaborators(testCtx(t), testRepo)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "refusing to follow a Link next URL off the API host (evil.example)")
	assert.Len(t, f.recorded(), 1, "the token never goes to the other host")
}

// A renamed or transferred repository: GitHub redirects its calls (301 GET, 307 PATCH and
// DELETE) to the new location, outside the action's targets. Nothing follows them.
func TestClientRefusesRedirects(t *testing.T) {
	f := newFakeGitHub(t)
	f.addRepo("other-org/repo-1", &fakeRepo{collaborators: []string{"carol"}})
	f.moved["acme/repo-1"] = "other-org/repo-1"
	c := newTestClient(t, f.url(), testToken)
	ctx := testCtx(t)

	_, err := c.getRepository(ctx, testRepo)
	assert.EqualError(t, err, "GET /repos/acme/repo-1: 301 repository moved to "+f.url()+"/repos/other-org/repo-1 (renamed or transferred): redirects aren't followed, update the target")
	err = c.removeCollaborator(ctx, testRepo, "carol")
	assert.ErrorContains(t, err, "DELETE /repos/acme/repo-1/collaborators/carol: 307 repository moved to")
	_, err = c.setWebCommitSignoff(ctx, testRepo, true)
	assert.ErrorContains(t, err, "PATCH /repos/acme/repo-1: 307 repository moved to")

	assert.Equal(t, []string{"GET /repos/acme/repo-1", "DELETE /repos/acme/repo-1/collaborators/carol", "PATCH /repos/acme/repo-1"}, f.recorded(), "nothing reaches the new location")
	assert.Equal(t, []string{"carol"}, f.repo("other-org/repo-1").collaborators)
	assert.False(t, f.repo("other-org/repo-1").signoff)
}

// A repository GitHub answers for under another full_name (case aside) is not the target.
func TestClientChecksRepositoryName(t *testing.T) {
	f := newFakeGitHub(t)
	f.addRepo("acme/repo-1", &fakeRepo{fullName: "other-org/repo-1"})
	f.addRepo("acme/repo-2", &fakeRepo{fullName: "ACME/Repo-2"})
	c := newTestClient(t, f.url(), testToken)

	_, err := c.getRepository(testCtx(t), testRepo)
	assert.EqualError(t, err, `GET /repos/acme/repo-1: GitHub answered for repository "other-org/repo-1" (renamed or transferred?): update the target`)
	_, err = c.setWebCommitSignoff(testCtx(t), testRepo, true)
	assert.ErrorContains(t, err, `PATCH /repos/acme/repo-1: GitHub answered for repository "other-org/repo-1"`)
	_, err = c.getRepository(testCtx(t), Repo{Owner: "acme", Name: "repo-2"})
	assert.NoError(t, err, "full_name is compared ignoring case")
}

func TestClientErrors(t *testing.T) {
	f := newFakeGitHub(t)
	f.addRepo("acme/repo-1", &fakeRepo{collaborators: []string{"carol"}})
	f.failOn("DELETE /repos/acme/repo-1/collaborators/carol", http.StatusForbidden, "Must have admin rights to Repository.")
	ctx := testCtx(t)

	err := newTestClient(t, f.url(), testToken).removeCollaborator(ctx, testRepo, "carol")
	assert.EqualError(t, err, "DELETE /repos/acme/repo-1/collaborators/carol: 403 Must have admin rights to Repository.")

	_, err = newTestClient(t, f.url(), testToken).getRepository(ctx, Repo{Owner: "acme", Name: "missing"})
	assert.EqualError(t, err, "GET /repos/acme/missing: 404 Not Found")

	_, err = newTestClient(t, f.url(), "ghp_wrong-secret-value").getRepository(ctx, testRepo)
	assert.EqualError(t, err, "GET /repos/acme/repo-1: 401 Bad credentials")
	assert.NotContains(t, err.Error(), "wrong-secret")
}

func TestClientErrorMessages(t *testing.T) {
	var handler http.HandlerFunc
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { handler(w, r) }))
	t.Cleanup(srv.Close)
	c := newTestClient(t, srv.URL+"/api/v3", testToken)
	ctx := testCtx(t)

	handler = func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v3/repos/acme/repo-1", r.URL.Path, "the base URL's path is kept (GitHub Enterprise Server)")
		assert.Equal(t, "ccf-effector-github-settings/"+Version, r.Header.Get("User-Agent"))
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", "1795000000")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message": "API rate limit exceeded"}`))
	}
	_, err := c.getRepository(ctx, testRepo)
	assert.EqualError(t, err, "GET /repos/acme/repo-1: 403 API rate limit exceeded (rate limit resets at 2026-11-18T11:06:40Z)")

	handler = func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte("<html>bad gateway</html>"))
	}
	_, err = c.getRepository(ctx, testRepo)
	assert.EqualError(t, err, "GET /repos/acme/repo-1: 502 Bad Gateway", "a body that isn't GitHub's JSON gives the status text")

	handler = func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = fmt.Fprintf(w, `{"message": "%s"}`, strings.Repeat("x ", 400))
	}
	_, err = c.getRepository(ctx, testRepo)
	require.Error(t, err)
	assert.True(t, strings.HasSuffix(err.Error(), "…"), "long messages are cut")
	assert.Less(t, len(err.Error()), maxErrorMessage+100)

	handler = func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("{")) }
	_, err = c.getRepository(ctx, testRepo)
	assert.ErrorContains(t, err, "GET /repos/acme/repo-1: 200 decode response:")

	srv.Close()
	_, err = c.getRepository(ctx, testRepo)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), srv.URL, "transport errors leave out the URL")

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = c.getRepository(canceled, testRepo)
	assert.EqualError(t, err, "GET /repos/acme/repo-1: canceled")
}

func TestNextLink(t *testing.T) {
	assert.Equal(t, "https://api.github.com/x?page=2", nextLink(`<https://api.github.com/x?page=2>; rel="next", <https://api.github.com/x?page=5>; rel="last"`))
	assert.Equal(t, "https://api.github.com/x?page=3", nextLink(`<https://api.github.com/x?page=1>; rel="prev", <https://api.github.com/x?page=3>; rel="next"`))
	assert.Empty(t, nextLink(`<https://api.github.com/x?page=1>; rel="prev"`))
	assert.Empty(t, nextLink(`https://api.github.com/x?page=2; rel="next"`), "the URL must be in angle brackets")
	assert.Empty(t, nextLink(""))
}
