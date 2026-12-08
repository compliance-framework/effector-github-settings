package internal

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/compliance-framework/agent/effector"
	"github.com/compliance-framework/agent/effector/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

const (
	repo1      = "acme/repo-1"
	target1    = "github-repo:github.com/acme/repo-1"
	fixedNow   = "2026-12-01T10:00:00Z"
	settingsV1 = "https://github.com/acme/repo-1/settings/access"
)

func newPlugin(t *testing.T, f *fakeGitHub) *Plugin {
	t.Helper()
	return newPluginWithToken(t, f, testToken)
}

func newPluginWithToken(t *testing.T, f *fakeGitHub, token string) *Plugin {
	t.Helper()
	p := New()
	now, _ := time.Parse(time.RFC3339, fixedNow)
	p.now = func() time.Time { return now }
	cfg, err := structpb.NewStruct(map[string]any{"token": token, "api_url": f.url()})
	require.NoError(t, err)
	_, err = p.Configure(context.Background(), &proto.ConfigureRequest{Config: cfg}, nil)
	require.NoError(t, err)
	return p
}

func effect(target, transition string) *Effect {
	scheme, value, _ := strings.Cut(target, ":")
	return &Effect{
		ID: "eff_7f3c", Generation: 1, Transition: transition, State: StateActive,
		Rule:   Rule{ID: "rul_19a2", Name: "No direct collaborators", Kind: "state"},
		Action: Action{RuleActionID: "act_55d1", EffectorAction: "fix-github-repo", Effect: effectType},
		Target: Target{Identity: target, Scheme: scheme, Value: value},
		Trigger: Trigger{Source: "evidence", Subjects: []Subject{
			{ID: "sub_1", Title: "repository_team_access: acme/repo-1", URL: "https://ccf.acme/evidence/sub_1"},
		}},
	}
}

func request(t *testing.T, eff *Effect, params map[string]any) *proto.EffectRequest {
	t.Helper()
	doc, err := json.Marshal(eff)
	require.NoError(t, err)
	req := &proto.EffectRequest{Action: eff.Action.EffectorAction, EffectDocument: doc, OnClear: onClear}
	if params != nil {
		s, err := structpb.NewStruct(params)
		require.NoError(t, err)
		req.Params = s
	}
	return req
}

// enforceAll enables both remediations, in mode, with keep and signoff value.
func enforceAll(mode, keep, signoff string) map[string]any {
	return map[string]any{
		"mode": mode,
		"remediations": map[string]any{
			"direct_collaborators": map[string]any{"enabled": true, "keep": keep, "invitations": true},
			"web_commit_signoff":   map[string]any{"enabled": true, "value": signoff},
		},
	}
}

func lastPlan(t *testing.T, res *proto.Result) map[string]any {
	t.Helper()
	require.NotNil(t, res.GetRefs())
	m, ok := res.GetRefs().AsMap()["last_plan"].(map[string]any)
	require.True(t, ok, "refs.last_plan")
	return m
}

func TestDescribe(t *testing.T) {
	m, err := New().Describe(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "github-settings", m.GetName())
	require.Len(t, m.GetCapabilities(), 1)
	c := m.GetCapabilities()[0]
	assert.Equal(t, "remediate-apply", c.GetEffect())
	assert.Equal(t, "none", c.GetDefaultOnClear())
	assert.Equal(t, []string{"state"}, c.GetRuleKinds())
	require.Len(t, c.GetTargetSchemes(), 1)
	s := c.GetTargetSchemes()[0]
	assert.Equal(t, "github-repo", s.GetName())
	assert.Equal(t, `^github\.com/[A-Za-z0-9-]+/[A-Za-z0-9._-]+$`, s.GetValuePattern())
	assert.Equal(t, paramsSchema, c.GetParamsSchema())
	for _, js := range [][]byte{m.GetPluginConfigSchema(), c.GetActionConfigSchema()} {
		assert.True(t, json.Valid(js))
	}
}

// Configure returns InvalidArgument for a bad plugin config (ParsePluginConfig's errors are
// tested in config_test.go), so the agent refuses the plugin at startup.
func TestConfigure(t *testing.T) {
	for name, cfg := range map[string]map[string]any{
		"missing token": {},
		"plain http":    {"token": "x", "api_url": "http://ghe.acme/api/v3"},
	} {
		s, err := structpb.NewStruct(cfg)
		require.NoError(t, err)
		_, err = New().Configure(context.Background(), &proto.ConfigureRequest{Config: s}, nil)
		require.Error(t, err, name)
		assert.Equal(t, codes.InvalidArgument, status.Code(err), name)
	}
}

func TestValidateAction(t *testing.T) {
	p := New()
	v, err := p.ValidateAction(context.Background(), &proto.ValidateActionRequest{Action: "fix-github-repo", Effect: "remediate-apply"})
	require.NoError(t, err)
	assert.Empty(t, v.GetErrors())

	cfg, err := structpb.NewStruct(map[string]any{"keep": "alice"})
	require.NoError(t, err)
	v, err = p.ValidateAction(context.Background(), &proto.ValidateActionRequest{Action: "fix-github-repo", Effect: "notify", Config: cfg})
	require.NoError(t, err)
	require.Len(t, v.GetErrors(), 2)
	assert.Contains(t, v.GetErrors()[0], `effect: "notify" is not supported`)
	assert.Contains(t, v.GetErrors()[1], "keep: the github-settings plugin takes no action config")
	assert.Contains(t, v.GetErrors()[1], "params.defaults")
}

func TestDryRunListsWithoutWriting(t *testing.T) {
	f := newFakeGitHub(t)
	planRepo(f)
	p := newPlugin(t, f)

	res, err := p.Apply(testCtx(t), request(t, effect(target1, TransitionActivated), enforceAll(ModeDryRun, "", SignoffRequired)))
	require.NoError(t, err)
	assert.Equal(t, effector.StatusApplied, res.GetStatus(), res.GetMessage())
	assert.Equal(t, "dry-run: would remove 4 direct collaborators (Alice, bob, carol, dependabot-ops), cancel 3 invitations (dave, Dependabot-Ops, eve@example.com), set web commit signoff to required", res.GetMessage())
	assert.Empty(t, f.writes(), "dry-run never sends PATCH or DELETE")
	assert.Equal(t, []string{"GET /repos/acme/repo-1", "GET /repos/acme/repo-1/collaborators", "GET /repos/acme/repo-1/invitations"}, f.recorded())

	plan := lastPlan(t, res)
	assert.Equal(t, "dry-run", plan["mode"])
	assert.Equal(t, repo1, plan["repository"])
	assert.Equal(t, []any{"Alice", "bob", "carol", "dependabot-ops"}, plan["remove_collaborators"])
	assert.Equal(t, []any{"acme"}, plan["kept"], "the owner is never removed")
	assert.Equal(t, "required", plan["web_commit_signoff"])
	assert.Equal(t, fixedNow, res.GetRefs().AsMap()["last_applied"])

	require.Len(t, res.GetLinks(), 1, "only https links: the settings page")
	assert.Equal(t, &proto.Link{Rel: "settings", Href: settingsV1, Title: "acme/repo-1 access settings"}, res.GetLinks()[0])

	before := f.repo(repo1)
	assert.Len(t, before.collaborators, 5)
	assert.Len(t, before.invitations, 3)
	assert.False(t, before.signoff)
}

func TestApplyRemovesAllButKeep(t *testing.T) {
	f := newFakeGitHub(t)
	planRepo(f)
	p := newPlugin(t, f)

	res, err := p.Apply(testCtx(t), request(t, effect(target1, TransitionActivated), enforceAll(ModeApply, " ALICE,  dependabot-OPS ", SignoffRequired)))
	require.NoError(t, err)
	assert.Equal(t, effector.StatusApplied, res.GetStatus(), res.GetMessage())
	assert.Equal(t, "applied: removed 2 direct collaborators (bob, carol), cancelled 2 invitations (dave, eve@example.com), set web commit signoff to required", res.GetMessage())
	assert.Equal(t, []string{
		"DELETE /repos/acme/repo-1/collaborators/bob",
		"DELETE /repos/acme/repo-1/collaborators/carol",
		"DELETE /repos/acme/repo-1/invitations/7",
		"DELETE /repos/acme/repo-1/invitations/3",
		"PATCH /repos/acme/repo-1",
	}, f.writes())

	after := f.repo(repo1)
	assert.ElementsMatch(t, []string{"Alice", "acme", "dependabot-ops"}, after.collaborators, "keep is case-insensitive")
	assert.Equal(t, []fakeInvitation{{id: 9, login: "Dependabot-Ops"}}, after.invitations, "an invitation for a kept login stays")
	assert.True(t, after.signoff)
	assert.Equal(t, fixedNow, res.GetRefs().AsMap()["last_applied"])
	assert.Equal(t, "apply", lastPlan(t, res)["mode"])

	// A repeat finds it compliant and changes nothing.
	n := len(f.writes())
	res, err = p.Apply(testCtx(t), request(t, effect(target1, TransitionRepeated), enforceAll(ModeApply, "alice dependabot-ops", SignoffRequired)))
	require.NoError(t, err)
	assert.Equal(t, effector.StatusApplied, res.GetStatus())
	assert.Equal(t, "compliant: nothing to change", res.GetMessage())
	assert.Len(t, f.writes(), n)
}

func TestApplySignoffBothWays(t *testing.T) {
	f := newFakeGitHub(t)
	f.addRepo(repo1, &fakeRepo{signoff: true})
	p := newPlugin(t, f)
	onlySignoff := func(mode, value string) map[string]any {
		return map[string]any{"mode": mode, "remediations": map[string]any{"web_commit_signoff": map[string]any{"enabled": true, "value": value}}}
	}

	res, err := p.Apply(testCtx(t), request(t, effect(target1, TransitionActivated), onlySignoff(ModeApply, SignoffNotRequired)))
	require.NoError(t, err)
	assert.Equal(t, "applied: set web commit signoff to not-required", res.GetMessage())
	assert.False(t, f.repo(repo1).signoff)
	assert.Equal(t, []string{"GET /repos/acme/repo-1", "PATCH /repos/acme/repo-1"}, f.recorded(), "collaborators aren't read when not enforced")

	res, err = p.Apply(testCtx(t), request(t, effect(target1, TransitionUpdated), onlySignoff(ModeApply, SignoffRequired)))
	require.NoError(t, err)
	assert.Equal(t, "applied: set web commit signoff to required", res.GetMessage())
	assert.True(t, f.repo(repo1).signoff)

	res, err = p.Apply(testCtx(t), request(t, effect(target1, TransitionRedelivered), onlySignoff(ModeDryRun, SignoffRequired)))
	require.NoError(t, err)
	assert.Equal(t, "compliant: nothing to change", res.GetMessage())
}

func TestAlreadyCompliant(t *testing.T) {
	f := newFakeGitHub(t)
	f.addRepo(repo1, &fakeRepo{collaborators: []string{"acme", "breakglass"}, signoff: true})
	p := newPlugin(t, f)
	for _, mode := range []string{ModeDryRun, ModeApply} {
		res, err := p.Apply(testCtx(t), request(t, effect(target1, TransitionActivated), enforceAll(mode, "BreakGlass", SignoffRequired)))
		require.NoError(t, err)
		assert.Equal(t, effector.StatusApplied, res.GetStatus())
		assert.Equal(t, "compliant: nothing to change", res.GetMessage(), mode)
	}
	assert.Empty(t, f.writes())
}

func TestGitHubErrorKeepsPartialChanges(t *testing.T) {
	f := newFakeGitHub(t)
	planRepo(f)
	f.failOn("DELETE /repos/acme/repo-1/collaborators/carol", 403, "Must have admin rights to Repository.")
	p := newPlugin(t, f)

	res, err := p.Apply(testCtx(t), request(t, effect(target1, TransitionActivated), enforceAll(ModeApply, "dependabot-ops", SignoffRequired)))
	require.NoError(t, err)
	assert.Equal(t, effector.StatusFailed, res.GetStatus())
	assert.Equal(t, "DELETE /repos/acme/repo-1/collaborators/carol: 403 Must have admin rights to Repository.; changed before the error: removed 2 direct collaborators (Alice, bob)", res.GetMessage())
	assert.ElementsMatch(t, []string{"carol", "acme", "dependabot-ops"}, f.repo(repo1).collaborators)
	assert.False(t, f.repo(repo1).signoff, "stops at the first error")
	refs := res.GetRefs().AsMap()
	assert.Contains(t, refs, "last_plan")
	assert.NotContains(t, refs, "last_applied", "a failure keeps the last successful time")
	assert.Equal(t, settingsV1, res.GetLinks()[0].GetHref())
}

func TestGitHubNotFound(t *testing.T) {
	f := newFakeGitHub(t)
	p := newPlugin(t, f)
	res, err := p.Apply(testCtx(t), request(t, effect("github-repo:github.com/acme/missing", TransitionActivated), enforceAll(ModeDryRun, "", SignoffRequired)))
	require.NoError(t, err)
	assert.Equal(t, effector.StatusFailed, res.GetStatus())
	assert.Equal(t, "GET /repos/acme/missing: 404 Not Found", res.GetMessage())
	assert.Equal(t, "https://github.com/acme/missing/settings/access", res.GetLinks()[0].GetHref())
}

func TestBadTokenIsNotLeaked(t *testing.T) {
	f := newFakeGitHub(t)
	planRepo(f)
	p := newPluginWithToken(t, f, "ghp_wrong-secret-value")
	res, err := p.Apply(testCtx(t), request(t, effect(target1, TransitionActivated), enforceAll(ModeDryRun, "", SignoffRequired)))
	require.NoError(t, err)
	assert.Equal(t, effector.StatusFailed, res.GetStatus())
	assert.Equal(t, "GET /repos/acme/repo-1: 401 Bad credentials", res.GetMessage())
	b, _ := json.Marshal(res.GetRefs().AsMap())
	assert.NotContains(t, res.String()+string(b), "wrong-secret")
}

func TestInvalidParamsFail(t *testing.T) {
	f := newFakeGitHub(t)
	planRepo(f)
	p := newPlugin(t, f)
	res, err := p.Apply(testCtx(t), request(t, effect(target1, TransitionActivated), enforceAll(ModeApply, "alice, bob/../x", SignoffRequired)))
	require.NoError(t, err)
	assert.Equal(t, effector.StatusFailed, res.GetStatus())
	assert.Equal(t, `invalid params: remediations.direct_collaborators.keep: "bob/../x" isn't a GitHub login`, res.GetMessage())
	assert.Empty(t, f.recorded())
}

func TestActionConfigAtApplyFails(t *testing.T) {
	f := newFakeGitHub(t)
	planRepo(f)
	p := newPlugin(t, f)
	req := request(t, effect(target1, TransitionActivated), enforceAll(ModeApply, "", SignoffRequired))
	req.ActionConfig, _ = structpb.NewStruct(map[string]any{"mode": "apply"})
	res, err := p.Apply(testCtx(t), req)
	require.NoError(t, err)
	assert.Equal(t, effector.StatusFailed, res.GetStatus())
	assert.Contains(t, res.GetMessage(), "invalid action config: mode: the github-settings plugin takes no action config")
	assert.Empty(t, f.recorded())
}

func TestNoRemediationsEnabled(t *testing.T) {
	f := newFakeGitHub(t)
	planRepo(f)
	p := newPlugin(t, f)
	for _, params := range []map[string]any{nil, {"mode": "apply"}} {
		res, err := p.Apply(testCtx(t), request(t, effect(target1, TransitionActivated), params))
		require.NoError(t, err)
		assert.Equal(t, effector.StatusApplied, res.GetStatus())
		assert.Equal(t, "no remediations enabled", res.GetMessage())
	}
	assert.Empty(t, f.recorded())
}

func TestClearDoesNothing(t *testing.T) {
	f := newFakeGitHub(t)
	planRepo(f)
	p := newPlugin(t, f)
	params := enforceAll(ModeApply, "", SignoffRequired)
	for _, tr := range []string{TransitionCleared, TransitionDisabled, TransitionRemoved} {
		eff := effect(target1, tr)
		eff.State = StateInactive
		res, err := p.Clear(testCtx(t), request(t, eff, params))
		require.NoError(t, err)
		assert.Equal(t, effector.StatusApplied, res.GetStatus())
		assert.Equal(t, "nothing to undo", res.GetMessage())
		assert.Equal(t, settingsV1, res.GetLinks()[0].GetHref())

		res, err = p.Apply(testCtx(t), request(t, eff, params))
		require.NoError(t, err)
		assert.Equal(t, "nothing to undo", res.GetMessage(), "Apply with a clearing transition")
	}
	assert.Empty(t, f.recorded())
}

func TestUnsupportedRequests(t *testing.T) {
	f := newFakeGitHub(t)
	planRepo(f)
	p := newPlugin(t, f)
	params := enforceAll(ModeApply, "", SignoffRequired)

	for name, tc := range map[string]struct {
		eff  *Effect
		want string
	}{
		"event rule":   {effect(target1, TransitionOccurred), "event rules aren't supported"},
		"unknown":      {effect(target1, "teleported"), `unknown transition "teleported"`},
		"wrong scheme": {effect("slack-channel:#alerts", TransitionActivated), `unsupported target scheme "slack-channel"`},
		"bad value":    {effect("github-repo:gitlab.com/acme/x", TransitionActivated), "doesn't match"},
		"dot repo":     {effect("github-repo:github.com/acme/..", TransitionActivated), "isn't a repository name"},
	} {
		res, err := p.Apply(testCtx(t), request(t, tc.eff, params))
		require.NoError(t, err, name)
		assert.Equal(t, effector.StatusFailed, res.GetStatus(), name)
		assert.Contains(t, res.GetMessage(), tc.want, name)
	}
	res, err := p.Apply(testCtx(t), &proto.EffectRequest{EffectDocument: []byte("{")})
	require.NoError(t, err)
	assert.Equal(t, effector.StatusFailed, res.GetStatus())

	res, err = New().Apply(testCtx(t), request(t, effect(target1, TransitionActivated), params))
	require.NoError(t, err)
	assert.Equal(t, "plugin is not configured", res.GetMessage())
	assert.Empty(t, f.recorded())
}

func TestReconcile(t *testing.T) {
	f := newFakeGitHub(t)
	planRepo(f)
	p := newPlugin(t, f)
	params := enforceAll(ModeApply, "dependabot-ops", SignoffRequired)

	first, err := p.Apply(testCtx(t), request(t, effect(target1, TransitionActivated), params))
	require.NoError(t, err)
	require.Equal(t, effector.StatusApplied, first.GetStatus(), first.GetMessage())

	active := effect(target1, TransitionActivated)
	active.Applied = &Applied{Generation: 1, Status: "applied", Refs: first.GetRefs().AsMap()}
	inactive := effect(target1, TransitionCleared)
	inactive.ID, inactive.State = "eff_old", StateInactive
	reconcile := func() *proto.ReconcileResponse {
		resp, err := p.Reconcile(testCtx(t), &proto.ReconcileRequest{Effects: []*proto.EffectRequest{
			request(t, active, params), request(t, inactive, params),
		}})
		require.NoError(t, err)
		return resp
	}

	// Nothing drifted: no outcome (the compliant plan differs from the first one, which listed
	// changes, so report it once, then stay quiet).
	resp := reconcile()
	require.Len(t, resp.GetOutcomes(), 1)
	assert.Equal(t, "compliant: nothing to change", resp.GetOutcomes()[0].GetResult().GetMessage())
	active.Applied.Refs = resp.GetOutcomes()[0].GetResult().GetRefs().AsMap()
	assert.Empty(t, reconcile().GetOutcomes())

	// Someone re-adds a collaborator: reconcile removes it again.
	f.mu.Lock()
	f.repos[repo1].collaborators = append(f.repos[repo1].collaborators, "mallory")
	f.mu.Unlock()
	resp = reconcile()
	require.Len(t, resp.GetOutcomes(), 1)
	assert.Equal(t, "eff_7f3c", resp.GetOutcomes()[0].GetEffectId())
	assert.Equal(t, "applied: removed 1 direct collaborator (mallory)", resp.GetOutcomes()[0].GetResult().GetMessage())
	assert.NotContains(t, f.repo(repo1).collaborators, "mallory")
}
