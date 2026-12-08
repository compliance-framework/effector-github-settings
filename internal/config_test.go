package internal

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParsePluginConfig(t *testing.T) {
	cfg, err := ParsePluginConfig(map[string]any{"token": "secret", "api_url": "https://ghe.acme/api/v3"})
	require.NoError(t, err)
	assert.Equal(t, "secret", cfg.Token)
	assert.Equal(t, "https://ghe.acme/api/v3/", cfg.APIURL, "the base URL always ends with /")

	for _, local := range []string{"http://127.0.0.1:8080", "http://localhost:9000/api", "http://[::1]:1234"} {
		cfg, err = ParsePluginConfig(map[string]any{"token": "secret", "api_url": local})
		require.NoError(t, err, "http is allowed on loopback, for tests: %s", local)
		assert.Equal(t, local+"/", cfg.APIURL)
	}

	cfg, err = ParsePluginConfig(map[string]any{"token": "secret"})
	require.NoError(t, err)
	assert.Equal(t, "https://api.github.com/", cfg.APIURL)

	for name, tc := range map[string]struct {
		cfg  map[string]any
		want string
	}{
		"missing token":    {map[string]any{}, "token: is required"},
		"empty token":      {map[string]any{"token": " "}, "token: must be a non-empty string"},
		"non-string token": {map[string]any{"token": 42.0}, "token: must be a non-empty string"},
		"unknown key":      {map[string]any{"token": "x", "org": "acme"}, "org: unknown key"},
		"bad scheme":       {map[string]any{"token": "x", "api_url": "ftp://ghe"}, "api_url: must be an http(s) URL"},
		"query":            {map[string]any{"token": "x", "api_url": "https://ghe/api?x=1"}, "api_url: must be an http(s) URL"},
		"empty api_url":    {map[string]any{"token": "x", "api_url": ""}, "api_url: must be a non-empty string"},
		"credentials":      {map[string]any{"token": "x", "api_url": "https://u:p@ghe/api"}, "api_url: must be an http(s) URL"},
		"plain http":       {map[string]any{"token": "x", "api_url": "http://ghe.acme/api/v3"}, "api_url: must be https"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ParsePluginConfig(tc.cfg)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}

	_, err = ParsePluginConfig(map[string]any{"token": "secret with space"})
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "secret", "the token is never echoed")
}

func TestActionConfigErrors(t *testing.T) {
	assert.Empty(t, ActionConfigErrors(nil))
	assert.Empty(t, ActionConfigErrors(map[string]any{}))

	errs := ActionConfigErrors(map[string]any{"mode": "apply", "keep": "alice"})
	require.Len(t, errs, 2)
	assert.Contains(t, errs[0], "keep: the github-settings plugin takes no action config", "sorted by key")
	assert.Contains(t, errs[1], "mode: ")
	assert.Contains(t, errs[1], "params.defaults")
}

func TestConfigSchemas(t *testing.T) {
	for name, raw := range map[string]string{"plugin": pluginConfigSchema, "action": actionConfigSchema} {
		var m map[string]any
		require.NoError(t, json.Unmarshal([]byte(raw), &m), name)
		assert.Equal(t, "object", m["type"], name)
		assert.Equal(t, false, m["additionalProperties"], name)
	}
	var plugin struct {
		Required   []string       `json:"required"`
		Properties map[string]any `json:"properties"`
	}
	require.NoError(t, json.Unmarshal([]byte(pluginConfigSchema), &plugin))
	assert.Equal(t, []string{"token"}, plugin.Required)
	assert.ElementsMatch(t, []string{"token", "api_url"}, keys(plugin.Properties))
}
