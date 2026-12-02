package internal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	perPage         = 100
	maxPages        = 100 // 10,000 items: more than any repository's direct collaborators
	maxErrorBody    = 64 << 10
	maxErrorMessage = 300
	requestTimeout  = 30 * time.Second
	githubAPIVer    = "2022-11-28"
	githubMediaType = "application/vnd.github+json"
)

// githubClient is a small GitHub REST client: the few calls the plugin makes, over net/http.
// The token goes only to the configured API host and is never logged or put in an error.
type githubClient struct {
	base  *url.URL // ends with "/"
	token string
	http  *http.Client
}

func newGitHubClient(cfg *PluginConfig) (*githubClient, error) {
	base, err := url.Parse(cfg.APIURL)
	if err != nil {
		return nil, fmt.Errorf("api_url: %w", err)
	}
	// Redirects are never followed: GitHub redirects a renamed or transferred repository's
	// calls (301 GET, 307 PATCH/DELETE) to its new location, which the action's targets
	// don't allow. send fails on them instead.
	noRedirect := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &githubClient{base: base, token: cfg.Token, http: &http.Client{Timeout: requestTimeout, CheckRedirect: noRedirect}}, nil
}

// apiError is a failed GitHub call: the call and GitHub's message.
type apiError struct {
	Method, Path string
	Status       int
	Message      string
}

func (e *apiError) Error() string {
	if e.Status == 0 { // no response: a transport error, or a check before or after the call
		return fmt.Sprintf("%s %s: %s", e.Method, e.Path, e.Message)
	}
	return fmt.Sprintf("%s %s: %d %s", e.Method, e.Path, e.Status, e.Message)
}

// repository is the part of GET /repos/{owner}/{repo} the plugin reads.
type repository struct {
	FullName                 string `json:"full_name"`
	HTMLURL                  string `json:"html_url"`
	WebCommitSignoffRequired bool   `json:"web_commit_signoff_required"`
	Owner                    struct {
		Login string `json:"login"`
	} `json:"owner"`
}

type user struct {
	Login string `json:"login"`
}

// invitation is a pending repository invitation.
type invitation struct {
	ID      int64  `json:"id"`
	Invitee *user  `json:"invitee"`
	Email   string `json:"email,omitempty"`
}

// login is the invitee's login, or "" (an invitation by email).
func (i invitation) login() string {
	if i.Invitee == nil {
		return ""
	}
	return i.Invitee.Login
}

func repoPath(r Repo, rest ...string) string {
	parts := append([]string{"repos", r.Owner, r.Name}, rest...)
	return "/" + strings.Join(parts, "/")
}

func (c *githubClient) getRepository(ctx context.Context, r Repo) (*repository, error) {
	var out repository
	if err := c.do(ctx, http.MethodGet, repoPath(r), nil, nil, &out); err != nil {
		return nil, err
	}
	if err := sameRepository(http.MethodGet, r, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *githubClient) setWebCommitSignoff(ctx context.Context, r Repo, required bool) (*repository, error) {
	var out repository
	body := map[string]bool{"web_commit_signoff_required": required}
	if err := c.do(ctx, http.MethodPatch, repoPath(r), nil, body, &out); err != nil {
		return nil, err
	}
	if err := sameRepository(http.MethodPatch, r, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// sameRepository fails when GitHub answered for another repository than the target r (its
// full_name differs, ignoring case), so nothing is planned for a repository the action's
// targets don't name.
func sameRepository(method string, r Repo, got *repository) error {
	if strings.EqualFold(got.FullName, r.Owner+"/"+r.Name) {
		return nil
	}
	return &apiError{Method: method, Path: repoPath(r), Message: fmt.Sprintf("GitHub answered for repository %q (renamed or transferred?): update the target", got.FullName)}
}

func (c *githubClient) listDirectCollaborators(ctx context.Context, r Repo) ([]user, error) {
	return listAll[user](ctx, c, repoPath(r, "collaborators"), url.Values{"affiliation": {"direct"}})
}

func (c *githubClient) removeCollaborator(ctx context.Context, r Repo, login string) error {
	return c.do(ctx, http.MethodDelete, repoPath(r, "collaborators", login), nil, nil, nil)
}

func (c *githubClient) listInvitations(ctx context.Context, r Repo) ([]invitation, error) {
	return listAll[invitation](ctx, c, repoPath(r, "invitations"), nil)
}

func (c *githubClient) deleteInvitation(ctx context.Context, r Repo, id int64) error {
	return c.do(ctx, http.MethodDelete, repoPath(r, "invitations", fmt.Sprint(id)), nil, nil, nil)
}

// listAll pages through a list endpoint (per_page=100), following the Link header's next
// URL as long as it stays on the API host.
func listAll[T any](ctx context.Context, c *githubClient, path string, query url.Values) ([]T, error) {
	q := url.Values{}
	for k, v := range query {
		q[k] = v
	}
	q.Set("per_page", fmt.Sprint(perPage))
	next := c.resolve(path, q)
	var out []T
	for page := 0; next != nil; page++ {
		if page == maxPages {
			return nil, &apiError{Method: http.MethodGet, Path: path, Message: fmt.Sprintf("more than %d pages", maxPages)}
		}
		var items []T
		header, err := c.send(ctx, http.MethodGet, next, path, nil, &items)
		if err != nil {
			return nil, err
		}
		out = append(out, items...)
		next = nil
		if link := nextLink(header.Get("Link")); link != "" {
			u, err := sameHostURL(c.base, link)
			if err != nil {
				return nil, &apiError{Method: http.MethodGet, Path: path, Message: err.Error()}
			}
			next = u
		}
	}
	return out, nil
}

// sameHostURL parses a Link next URL and checks it stays on the API's scheme and host, so the
// token is never sent elsewhere.
func sameHostURL(base *url.URL, link string) (*url.URL, error) {
	u, err := base.Parse(link)
	if err != nil {
		return nil, fmt.Errorf("bad Link next URL: %w", err)
	}
	if u.Scheme != base.Scheme || u.Host != base.Host {
		return nil, fmt.Errorf("refusing to follow a Link next URL off the API host (%s)", u.Host)
	}
	return u, nil
}

// nextLink returns the rel="next" URL of a Link header, or "".
func nextLink(header string) string {
	for _, part := range strings.Split(header, ",") {
		segs := strings.Split(part, ";")
		if len(segs) < 2 {
			continue
		}
		target := strings.TrimSpace(segs[0])
		if !strings.HasPrefix(target, "<") || !strings.HasSuffix(target, ">") {
			continue
		}
		for _, attr := range segs[1:] {
			k, v, ok := strings.Cut(strings.TrimSpace(attr), "=")
			if !ok || strings.TrimSpace(k) != "rel" {
				continue
			}
			for _, rel := range strings.Fields(strings.Trim(strings.TrimSpace(v), `"`)) {
				if rel == "next" {
					return target[1 : len(target)-1]
				}
			}
		}
	}
	return ""
}

// resolve builds the URL of an API path (starting with "/") under the base URL. Path
// segments are owners, repository names, logins and IDs, which need no escaping.
func (c *githubClient) resolve(path string, query url.Values) *url.URL {
	u := *c.base
	u.Path = strings.TrimSuffix(c.base.Path, "/") + path
	u.RawPath = ""
	u.RawQuery = query.Encode()
	return &u
}

func (c *githubClient) do(ctx context.Context, method, path string, query url.Values, body, out any) error {
	_, err := c.send(ctx, method, c.resolve(path, query), path, body, out)
	return err
}

// send makes one call and returns the response headers; it closes the body itself. path is the
// API path shown in errors.
func (c *githubClient) send(ctx context.Context, method string, u *url.URL, path string, body, out any) (http.Header, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), rd)
	if err != nil {
		return nil, &apiError{Method: method, Path: path, Message: err.Error()}
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", githubMediaType)
	req.Header.Set("X-GitHub-Api-Version", githubAPIVer)
	req.Header.Set("User-Agent", "ccf-effector-github-settings/"+Version)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, &apiError{Method: method, Path: path, Message: transportMessage(err)}
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 && resp.StatusCode <= 399 {
		msg := fmt.Sprintf("repository moved to %s (renamed or transferred): redirects aren't followed, update the target", resp.Header.Get("Location"))
		return nil, &apiError{Method: method, Path: path, Status: resp.StatusCode, Message: truncateMessage(msg)}
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, &apiError{Method: method, Path: path, Status: resp.StatusCode, Message: githubMessage(resp)}
	}
	if out != nil && resp.StatusCode != http.StatusNoContent {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			return nil, &apiError{Method: method, Path: path, Status: resp.StatusCode, Message: "decode response: " + err.Error()}
		}
	}
	return resp.Header, nil
}

// transportMessage describes a transport error without the URL (which holds nothing
// secret, but is noise next to the call).
func transportMessage(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timed out"
	}
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}
	return err.Error()
}

// githubMessage is GitHub's error message ({"message": ...}), else the status text, with a
// rate limit's reset time when GitHub sends one.
func githubMessage(resp *http.Response) string {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	var body struct {
		Message string `json:"message"`
	}
	msg := ""
	if json.Unmarshal(raw, &body) == nil {
		msg = strings.TrimSpace(body.Message)
	}
	if msg == "" {
		msg = http.StatusText(resp.StatusCode)
	}
	if resp.Header.Get("X-RateLimit-Remaining") == "0" {
		if reset := resp.Header.Get("X-RateLimit-Reset"); reset != "" {
			var sec int64
			if _, err := fmt.Sscan(reset, &sec); err == nil {
				msg += " (rate limit resets at " + time.Unix(sec, 0).UTC().Format(time.RFC3339) + ")"
			}
		}
	}
	return truncateMessage(msg)
}

// truncateMessage collapses whitespace and cuts msg to maxErrorMessage bytes.
func truncateMessage(msg string) string {
	msg = strings.Join(strings.Fields(msg), " ")
	if len(msg) > maxErrorMessage {
		msg = msg[:maxErrorMessage] + "…"
	}
	return msg
}
