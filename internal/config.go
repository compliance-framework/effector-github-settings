package internal

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"sort"
	"strings"
)

const defaultAPIURL = "https://api.github.com/"

// PluginConfig is plugins.<p>.config (operator-only).
type PluginConfig struct {
	Token  string
	APIURL string // always ends with "/"
}

// ParsePluginConfig validates the plugin config and fills in defaults. Errors never quote the
// token.
func ParsePluginConfig(raw map[string]any) (*PluginConfig, error) {
	cfg := &PluginConfig{APIURL: defaultAPIURL}
	var errs []string
	for _, k := range sortedKeys(raw) {
		v := raw[k]
		switch k {
		case "token":
			s, ok := v.(string)
			if !ok || strings.TrimSpace(s) == "" {
				errs = append(errs, "token: must be a non-empty string")
				continue
			}
			if strings.ContainsAny(s, " \t\r\n") {
				errs = append(errs, "token: must not contain whitespace")
				continue
			}
			cfg.Token = s
		case "api_url":
			s, ok := v.(string)
			if !ok || s == "" {
				errs = append(errs, "api_url: must be a non-empty string")
				continue
			}
			u, err := url.Parse(s)
			if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
				errs = append(errs, "api_url: must be an http(s) URL without credentials, query or fragment")
				continue
			}
			if u.Scheme == "http" && !isLoopback(u.Hostname()) {
				errs = append(errs, "api_url: must be https (http only for localhost, which tests use): the token is sent with every call")
				continue
			}
			if !strings.HasSuffix(s, "/") {
				s += "/"
			}
			cfg.APIURL = s
		default:
			errs = append(errs, fmt.Sprintf("%s: unknown key", k))
		}
	}
	if _, ok := raw["token"]; !ok {
		errs = append(errs, "token: is required")
	}
	if len(errs) > 0 {
		return nil, errors.New(strings.Join(errs, "; "))
	}
	return cfg, nil
}

// ActionConfigErrors checks an action config: the plugin takes none, so every key is an
// error. What to enforce is a rule parameter; credentials are plugin config.
func ActionConfigErrors(raw map[string]any) []string {
	var errs []string
	for _, k := range sortedKeys(raw) {
		errs = append(errs, fmt.Sprintf("%s: the github-settings plugin takes no action config; set what to enforce in the action's params.defaults (and params.locked), and the token in the plugin config", k))
	}
	return errs
}

// isLoopback reports whether host is localhost or a loopback IP address.
func isLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

const pluginConfigSchema = `{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "additionalProperties": false,
  "required": ["token"],
  "properties": {
    "token": {"type": "string", "description": "GitHub token with admin on the repositories, usually ${env:GITHUB_TOKEN}. Read once at start: a GitHub App installation token expires after an hour, so it needs external rotation and an agent restart"},
    "api_url": {"type": "string", "format": "uri", "default": "https://api.github.com", "description": "GitHub REST API base URL, for GitHub Enterprise Server (https://<host>/api/v3); http only for localhost (tests)"}
  }
}`

const actionConfigSchema = `{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "additionalProperties": false,
  "properties": {}
}`
