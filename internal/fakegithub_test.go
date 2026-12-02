package internal

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
)

const testToken = "ghs_test-token-not-real"

// fakeGitHub is a GitHub REST API on httptest: repositories with direct collaborators,
// pending invitations and the web commit signoff setting. It records every call and can fail
// chosen calls.
type fakeGitHub struct {
	t      *testing.T
	server *httptest.Server

	mu       sync.Mutex
	repos    map[string]*fakeRepo // "owner/name"
	calls    []string             // "METHOD /path?query"
	fail     map[string]fakeError // "METHOD /path" -> error response
	pageSize int                  // items per page served (GitHub's is per_page, up to 100)
	// keepSignoff makes PATCH ignore web_commit_signoff_required (an org policy enforcing it).
	keepSignoff bool
	// nextHost, when set, is the host put in Link next URLs (to test off-host links).
	nextHost string
	// moved redirects a renamed or transferred repository ("owner/name") to its new full name,
	// as GitHub does: 301 for GET, 307 for other methods.
	moved map[string]string
}

type fakeError struct {
	status  int
	message string
}

type fakeRepo struct {
	owner         string
	fullName      string // full_name answered, when not the name it is served under
	signoff       bool
	collaborators []string
	invitations   []fakeInvitation
}

type fakeInvitation struct {
	id    int64
	login string // "" for an email invitation
	email string
}

func newFakeGitHub(t *testing.T) *fakeGitHub {
	t.Helper()
	f := &fakeGitHub{t: t, repos: map[string]*fakeRepo{}, fail: map[string]fakeError{}, pageSize: 100, moved: map[string]string{}}
	f.server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeGitHub) url() string { return f.server.URL }

func (f *fakeGitHub) addRepo(fullName string, r *fakeRepo) *fakeRepo {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.owner == "" {
		r.owner, _, _ = strings.Cut(fullName, "/")
	}
	f.repos[fullName] = r
	return r
}

func (f *fakeGitHub) failOn(call string, status int, message string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail[call] = fakeError{status, message}
}

func (f *fakeGitHub) repo(fullName string) fakeRepo {
	f.mu.Lock()
	defer f.mu.Unlock()
	r := *f.repos[fullName]
	r.collaborators = append([]string(nil), r.collaborators...)
	r.invitations = append([]fakeInvitation(nil), r.invitations...)
	return r
}

// recorded returns the calls made, without query strings.
func (f *fakeGitHub) recorded() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.calls))
	for i, c := range f.calls {
		out[i], _, _ = strings.Cut(c, "?")
	}
	return out
}

// writes returns the PATCH and DELETE calls made.
func (f *fakeGitHub) writes() []string {
	var out []string
	for _, c := range f.recorded() {
		if !strings.HasPrefix(c, http.MethodGet+" ") {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeGitHub) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	call := r.Method + " " + r.URL.Path
	f.calls = append(f.calls, call+"?"+r.URL.RawQuery)
	w.Header().Set("Content-Type", "application/json")
	if r.Header.Get("Authorization") != "Bearer "+testToken {
		f.write(w, http.StatusUnauthorized, map[string]any{"message": "Bad credentials"})
		return
	}
	if r.Header.Get("Accept") != "application/vnd.github+json" || r.Header.Get("X-GitHub-Api-Version") != "2022-11-28" {
		f.write(w, http.StatusBadRequest, map[string]any{"message": "missing GitHub headers"})
		return
	}
	if e, ok := f.fail[call]; ok {
		f.write(w, e.status, map[string]any{"message": e.message, "documentation_url": "https://docs.github.com/rest"})
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if len(parts) < 3 || parts[0] != "repos" {
		f.write(w, http.StatusNotFound, map[string]any{"message": "Not Found"})
		return
	}
	if to, ok := f.moved[parts[1]+"/"+parts[2]]; ok {
		status := http.StatusTemporaryRedirect
		if r.Method == http.MethodGet {
			status = http.StatusMovedPermanently
		}
		w.Header().Set("Location", "http://"+r.Host+"/"+strings.Join(append([]string{"repos", to}, parts[3:]...), "/"))
		f.write(w, status, map[string]any{"message": "Moved Permanently"})
		return
	}
	repo, ok := f.repos[parts[1]+"/"+parts[2]]
	if !ok {
		f.write(w, http.StatusNotFound, map[string]any{"message": "Not Found"})
		return
	}
	full := parts[1] + "/" + parts[2]
	rest := parts[3:]
	switch {
	case len(rest) == 0 && r.Method == http.MethodGet:
		f.write(w, http.StatusOK, f.repoJSON(full, repo))
	case len(rest) == 0 && r.Method == http.MethodPatch:
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			f.write(w, http.StatusBadRequest, map[string]any{"message": "Problems parsing JSON"})
			return
		}
		if v, ok := body["web_commit_signoff_required"].(bool); ok && !f.keepSignoff {
			repo.signoff = v
		}
		f.write(w, http.StatusOK, f.repoJSON(full, repo))
	case len(rest) == 1 && rest[0] == "collaborators" && r.Method == http.MethodGet:
		if r.URL.Query().Get("affiliation") != "direct" {
			f.write(w, http.StatusBadRequest, map[string]any{"message": "expected affiliation=direct"})
			return
		}
		items := make([]any, 0, len(repo.collaborators))
		for _, c := range repo.collaborators {
			items = append(items, map[string]any{"login": c, "type": "User"})
		}
		f.page(w, r, items)
	case len(rest) == 2 && rest[0] == "collaborators" && r.Method == http.MethodDelete:
		for i, c := range repo.collaborators {
			if c == rest[1] {
				repo.collaborators = append(repo.collaborators[:i], repo.collaborators[i+1:]...)
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		w.WriteHeader(http.StatusNoContent) // GitHub answers 204 for a non-collaborator too
	case len(rest) == 1 && rest[0] == "invitations" && r.Method == http.MethodGet:
		items := make([]any, 0, len(repo.invitations))
		for _, inv := range repo.invitations {
			m := map[string]any{"id": inv.id, "permissions": "write"}
			if inv.login != "" {
				m["invitee"] = map[string]any{"login": inv.login}
			} else {
				m["invitee"] = nil
				m["email"] = inv.email
			}
			items = append(items, m)
		}
		f.page(w, r, items)
	case len(rest) == 2 && rest[0] == "invitations" && r.Method == http.MethodDelete:
		id, _ := strconv.ParseInt(rest[1], 10, 64)
		for i, inv := range repo.invitations {
			if inv.id == id {
				repo.invitations = append(repo.invitations[:i], repo.invitations[i+1:]...)
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		f.write(w, http.StatusNotFound, map[string]any{"message": "Not Found"})
	default:
		f.write(w, http.StatusNotFound, map[string]any{"message": "Not Found"})
	}
}

func (f *fakeGitHub) repoJSON(full string, r *fakeRepo) map[string]any {
	if r.fullName != "" {
		full = r.fullName
	}
	return map[string]any{
		"full_name":                   full,
		"html_url":                    "https://github.com/" + full,
		"web_commit_signoff_required": r.signoff,
		"owner":                       map[string]any{"login": r.owner},
	}
}

// page serves items with GitHub's pagination: page and per_page, and a Link header.
func (f *fakeGitHub) page(w http.ResponseWriter, r *http.Request, items []any) {
	q := r.URL.Query()
	size, _ := strconv.Atoi(q.Get("per_page"))
	if size <= 0 || size > f.pageSize {
		size = f.pageSize
	}
	page, _ := strconv.Atoi(q.Get("page"))
	if page < 1 {
		page = 1
	}
	start := min((page-1)*size, len(items))
	end := min(start+size, len(items))
	if end < len(items) {
		q.Set("page", strconv.Itoa(page+1))
		host := r.Host
		if f.nextHost != "" {
			host = f.nextHost
		}
		next := fmt.Sprintf("http://%s%s?%s", host, r.URL.Path, q.Encode())
		w.Header().Set("Link", fmt.Sprintf(`<%s>; rel="next", <http://%s%s?page=99>; rel="last"`, next, host, r.URL.Path))
	}
	f.write(w, http.StatusOK, items[start:end])
}

func (f *fakeGitHub) write(w http.ResponseWriter, status int, body any) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
