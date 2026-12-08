package internal

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const effectDoc = `{
  "id": "eff_7f3c", "generation": 3, "transition": "repeated", "state": "active",
  "rule": {"id": "rul_19a2", "name": "No direct collaborators", "kind": "state"},
  "action": {"rule-action-id": "act_55d1", "effector-action": "fix-github-repo", "effect": "remediate-apply"},
  "target": {"identity": "github-repo:github.com/acme/repo-1", "scheme": "github-repo", "value": "github.com/acme/repo-1"},
  "trigger": {"source": "evidence", "subjects": [{"id": "sub_1", "title": "repository_team_access"}]},
  "applied": {"generation": 2, "status": "applied", "refs": {"last_applied": "2026-12-01T10:00:00Z"}}
}`

func TestParseEffect(t *testing.T) {
	eff, err := ParseEffect([]byte(effectDoc))
	require.NoError(t, err)
	assert.Equal(t, "eff_7f3c", eff.ID)
	assert.Equal(t, uint64(3), eff.Generation)
	assert.Equal(t, TransitionRepeated, eff.Transition)
	assert.Equal(t, StateActive, eff.State)
	assert.Equal(t, "fix-github-repo", eff.Action.EffectorAction)
	assert.Equal(t, "github.com/acme/repo-1", eff.Target.Value)
	require.Len(t, eff.Trigger.Subjects, 1)
	require.NotNil(t, eff.Applied)
	assert.Equal(t, "2026-12-01T10:00:00Z", eff.Applied.Refs["last_applied"])

	for name, raw := range map[string]string{
		"empty":   ``,
		"invalid": `{`,
		"no id":   `{"transition": "activated"}`,
	} {
		_, err := ParseEffect([]byte(raw))
		assert.Error(t, err, name)
	}
}

// The agent passes the effect object itself. A whole webhook body is not unwrapped: it
// decodes as an effect with no id, and is refused.
func TestParseEffectRefusesWebhookBody(t *testing.T) {
	_, err := ParseEffect([]byte(`{"type": "effect.repeated", "agent-id": "agt_1", "effect": ` + effectDoc + `}`))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no id")
}

func TestParseTarget(t *testing.T) {
	for name, tc := range map[string]struct {
		target Target
		want   Repo
	}{
		"split":         {Target{Scheme: SchemeRepo, Value: "github.com/acme/repo-1"}, Repo{"acme", "repo-1"}},
		"identity only": {Target{Identity: "github-repo:github.com/Acme-2/my.repo_x"}, Repo{"Acme-2", "my.repo_x"}},
	} {
		got, err := ParseTarget(tc.target)
		require.NoError(t, err, name)
		assert.Equal(t, tc.want, got, name)
	}
	assert.Equal(t, "acme/repo-1", Repo{"acme", "repo-1"}.FullName())

	for identity, want := range map[string]string{
		"slack-channel:#alerts":          `unsupported target scheme "slack-channel"`,
		"github-repo:gitlab.com/acme/x":  "doesn't match",
		"github-repo:github.com/acme":    "doesn't match",
		"github-repo:github.com/a/b/c":   "doesn't match",
		"github-repo:github.com/acme/..": "isn't a repository name",
		"github-repo:github.com/acme/.":  "isn't a repository name",
		"no-scheme":                      "unsupported target scheme",
	} {
		_, err := ParseTarget(Target{Identity: identity})
		require.Error(t, err, identity)
		assert.Contains(t, err.Error(), want, identity)
	}
}
