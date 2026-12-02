package internal

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/compliance-framework/agent/effector/proto"
	"github.com/compliance-framework/api/pkg/effector/params"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"
)

func TestParamsSchema(t *testing.T) {
	require.NoError(t, params.ValidateSchema(paramsSchema), "the agent refuses a plugin whose schema fails this")

	s, err := params.Parse(paramsSchema)
	require.NoError(t, err)
	assert.Equal(t, "GitHub settings", s.Title)
	assert.Nil(t, s.Lookup("on"), "no per-transition parameters: every transition enforces")

	for _, path := range []string{
		"mode",
		"remediations.direct_collaborators.enabled",
		"remediations.direct_collaborators.keep",
		"remediations.direct_collaborators.invitations",
		"remediations.web_commit_signoff.enabled",
		"remediations.web_commit_signoff.value",
	} {
		f := s.Lookup(path)
		require.NotNil(t, f, path)
		assert.NotEmpty(t, f.Title, path)
		assert.NotEmpty(t, f.Description, path)
		assert.True(t, f.HasDefault, path)
	}
	assert.Equal(t, []string{"dry-run", "apply"}, s.Lookup("mode").Enum)
	assert.Equal(t, "dry-run", s.Lookup("mode").Default)
	assert.Equal(t, []string{"required", "not-required"}, s.Lookup("remediations.web_commit_signoff.value").Enum)
	require.NotNil(t, s.Lookup("remediations.direct_collaborators.keep").MaxLength)
	assert.Equal(t, 1000, *s.Lookup("remediations.direct_collaborators.keep").MaxLength)

	for path, want := range map[string][]string{
		"":                                  {"mode", "remediations"},
		"remediations":                      {"direct_collaborators", "web_commit_signoff"},
		"remediations.direct_collaborators": {"enabled", "keep", "invitations"},
		"remediations.web_commit_signoff":   {"enabled", "value"},
	} {
		obj := s
		if path != "" {
			obj = s.Lookup(path)
		}
		require.NotNil(t, obj, path)
		assert.Equal(t, want, obj.Order, path)
		assert.ElementsMatch(t, want, keys(obj.Properties), "%s: x-ccf-order lists every field", path)
	}

	var dependent []string
	var collect func(prefix string, o *params.Schema)
	collect = func(prefix string, o *params.Schema) {
		for name, child := range o.Properties {
			if child.DependsOn != "" {
				assert.Equal(t, "enabled", child.DependsOn, prefix+name)
				dependent = append(dependent, prefix+name)
			}
			collect(prefix+name+".", child)
		}
	}
	collect("", s)
	assert.ElementsMatch(t, []string{
		"remediations.direct_collaborators.keep",
		"remediations.direct_collaborators.invitations",
		"remediations.web_commit_signoff.value",
	}, dependent)
}

// The schema's defaults (what the agent merges first) are the plugin's Go defaults.
func TestParamsSchemaDefaultsMatchGo(t *testing.T) {
	got, err := params.Defaults(paramsSchema)
	require.NoError(t, err)
	assert.Equal(t, jsonMap(t, DefaultParams()), got)
}

// Values the agent would accept: the defaults, and a full set.
func TestParamsValidateAgainstSchema(t *testing.T) {
	assert.Empty(t, params.Validate(paramsSchema, jsonMap(t, DefaultParams())))
	assert.Empty(t, params.Validate(paramsSchema, map[string]any{
		"mode": "apply",
		"remediations": map[string]any{
			"direct_collaborators": map[string]any{"enabled": true, "keep": "a, b", "invitations": false},
			"web_commit_signoff":   map[string]any{"enabled": true, "value": "not-required"},
		},
	}))
	assert.NotEmpty(t, params.Validate(paramsSchema, map[string]any{"mode": "yolo"}))
	assert.NotEmpty(t, params.Validate(paramsSchema, map[string]any{"remediations": map[string]any{
		"direct_collaborators": map[string]any{"keep": strings.Repeat("a", 1001)},
	}}))
	assert.NotEmpty(t, params.Validate(paramsSchema, map[string]any{"teams": true}), "unknown fields are rejected")
}

func TestParseKeep(t *testing.T) {
	for in, want := range map[string][]string{
		"":                             nil,
		"   ":                          nil,
		"alice":                        {"alice"},
		"alice,bob":                    {"alice", "bob"},
		" alice ,  Bob\tcarol\n":       {"alice", "Bob", "carol"},
		"alice bob, ,carol,":           {"alice", "bob", "carol"},
		"@alice, ALICE, Alice":         {"alice"},
		"renovate[bot], break-glass-1": {"renovate[bot]", "break-glass-1"},
	} {
		k, err := ParseKeep(in)
		require.NoError(t, err, in)
		assert.Equal(t, want, k.Logins(), in)
	}

	k, err := ParseKeep("Alice, BOB")
	require.NoError(t, err)
	assert.True(t, k.Has("alice"))
	assert.True(t, k.Has("ALICE"))
	assert.True(t, k.Has("bob"))
	assert.False(t, k.Has("carol"))

	for _, bad := range []string{"-alice", "al/ice", "alice!", "a b c d e f g h i j k l m n o p q r s t u v w x y z ../x", strings.Repeat("a", 40)} {
		_, err := ParseKeep(bad)
		assert.Error(t, err, bad)
	}
	_, err = ParseKeep(strings.Repeat("a,", 501))
	assert.ErrorContains(t, err, "at most 1000 characters")
}

func TestParseParams(t *testing.T) {
	p, keep, err := ParseParams(&proto.EffectRequest{})
	require.NoError(t, err)
	assert.Equal(t, DefaultParams(), p, "an agent that sends no params gets the defaults")
	assert.Empty(t, keep.Logins())
	assert.False(t, p.anyEnabled())

	p, keep, err = ParseParams(paramsRequest(t, map[string]any{
		"mode": "apply",
		"remediations": map[string]any{
			"direct_collaborators": map[string]any{"enabled": true, "keep": "Dependabot, breakglass"},
		},
	}))
	require.NoError(t, err)
	assert.Equal(t, ModeApply, p.Mode)
	assert.True(t, p.Remediations.DirectCollaborators.Invitations, "unset fields keep their defaults")
	assert.Equal(t, SignoffRequired, p.Remediations.WebCommitSignoff.Value)
	assert.True(t, keep.Has("dependabot"))

	_, _, err = ParseParams(paramsRequest(t, map[string]any{
		"mode":         "yolo",
		"remediations": map[string]any{"web_commit_signoff": map[string]any{"value": "maybe"}, "direct_collaborators": map[string]any{"keep": "ok, not ok!"}},
	}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), `mode: must be "dry-run" or "apply"`)
	assert.Contains(t, err.Error(), "remediations.web_commit_signoff.value")
	assert.Contains(t, err.Error(), `remediations.direct_collaborators.keep: "ok!" isn't a GitHub login`)
}

func paramsRequest(t *testing.T, m map[string]any) *proto.EffectRequest {
	t.Helper()
	s, err := structpb.NewStruct(m)
	require.NoError(t, err)
	return &proto.EffectRequest{Params: s}
}

func keys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// jsonMap is v as the agent sees it: marshalled to JSON and decoded into a map.
func jsonMap(t *testing.T, v any) map[string]any {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(b, &m))
	return m
}
