package internal

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/compliance-framework/agent/effector"
	"github.com/compliance-framework/agent/effector/proto"
)

// Modes (rule parameter `mode`).
const (
	ModeDryRun = "dry-run"
	ModeApply  = "apply"
)

// Web commit signoff values (rule parameter `remediations.web_commit_signoff.value`).
const (
	SignoffRequired    = "required"
	SignoffNotRequired = "not-required"
)

const maxKeepLength = 1000

// Params are the remediate-apply capability's rule parameters (params_schema), as the agent
// sends them in EffectRequest.params: schema defaults < operator defaults < rule params, with
// the operator's locks applied. Keys the request doesn't set keep the defaults.
type Params struct {
	Mode         string       `json:"mode"`
	Remediations Remediations `json:"remediations"`
}

// Remediations are the settings the plugin can enforce, each off by default.
type Remediations struct {
	DirectCollaborators DirectCollaborators `json:"direct_collaborators"`
	WebCommitSignoff    WebCommitSignoff    `json:"web_commit_signoff"`
}

// DirectCollaborators enforces zero direct collaborators, except Keep.
type DirectCollaborators struct {
	Enabled     bool   `json:"enabled"`
	Keep        string `json:"keep"`
	Invitations bool   `json:"invitations"`
}

// WebCommitSignoff enforces the repository's web commit signoff setting.
type WebCommitSignoff struct {
	Enabled bool   `json:"enabled"`
	Value   string `json:"value"`
}

// DefaultParams returns the schema's defaults: dry-run, nothing enabled.
func DefaultParams() *Params {
	return &Params{
		Mode: ModeDryRun,
		Remediations: Remediations{
			DirectCollaborators: DirectCollaborators{Enabled: false, Keep: "", Invitations: true},
			WebCommitSignoff:    WebCommitSignoff{Enabled: false, Value: SignoffRequired},
		},
	}
}

// ParseParams decodes the request's effective parameters over the defaults and checks them
// (the agent validated them against the schema; this guards against an agent that didn't, and
// checks what the schema can't: the logins in keep). It also returns the parsed keep list.
func ParseParams(req *proto.EffectRequest) (*Params, *KeepList, error) {
	p := DefaultParams()
	if err := effector.DecodeParams(req, p); err != nil {
		return nil, nil, fmt.Errorf("invalid params: %w", err)
	}
	var errs []string
	if p.Mode != ModeDryRun && p.Mode != ModeApply {
		errs = append(errs, fmt.Sprintf("mode: must be %q or %q", ModeDryRun, ModeApply))
	}
	if v := p.Remediations.WebCommitSignoff.Value; v != SignoffRequired && v != SignoffNotRequired {
		errs = append(errs, fmt.Sprintf("remediations.web_commit_signoff.value: must be %q or %q", SignoffRequired, SignoffNotRequired))
	}
	keep, err := ParseKeep(p.Remediations.DirectCollaborators.Keep)
	if err != nil {
		errs = append(errs, "remediations.direct_collaborators.keep: "+err.Error())
	}
	if len(errs) > 0 {
		return nil, nil, fmt.Errorf("invalid params: %s", strings.Join(errs, "; "))
	}
	return p, keep, nil
}

// anyEnabled reports whether at least one remediation is enabled.
func (p *Params) anyEnabled() bool {
	return p.Remediations.DirectCollaborators.Enabled || p.Remediations.WebCommitSignoff.Enabled
}

// loginRE is a GitHub login: alphanumerics and single hyphens, at most 39 characters (checked
// loosely: hyphens anywhere but first), optionally an app's "[bot]" suffix.
var loginRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}(\[bot\])?$`)

// KeepList is the set of logins never removed, compared case-insensitively.
type KeepList struct {
	logins []string        // as written, in order, deduplicated
	set    map[string]bool // lower-cased
}

// ParseKeep parses a comma- and/or whitespace-separated list of logins; a leading "@" is
// dropped. Logins are matched case-insensitively.
func ParseKeep(s string) (*KeepList, error) {
	if len(s) > maxKeepLength {
		return nil, fmt.Errorf("at most %d characters", maxKeepLength)
	}
	k := &KeepList{set: map[string]bool{}}
	var bad []string
	for _, f := range strings.FieldsFunc(s, func(r rune) bool {
		return r == ',' || r == ';' || r == ' ' || r == '\t' || r == '\n' || r == '\r'
	}) {
		login := strings.TrimPrefix(f, "@")
		if !loginRE.MatchString(login) {
			bad = append(bad, fmt.Sprintf("%q", f))
			continue
		}
		key := strings.ToLower(login)
		if k.set[key] {
			continue
		}
		k.set[key] = true
		k.logins = append(k.logins, login)
	}
	if len(bad) > 0 {
		return nil, fmt.Errorf("%s isn't a GitHub login", strings.Join(bad, ", "))
	}
	return k, nil
}

// Has reports whether login is kept (case-insensitively).
func (k *KeepList) Has(login string) bool {
	return k != nil && k.set[strings.ToLower(login)]
}

// Logins returns the kept logins as written.
func (k *KeepList) Logins() []string {
	if k == nil {
		return nil
	}
	return k.logins
}

// paramsSchema is the remediate-apply capability's params_schema, inside the subset the
// API's pkg/effector/params accepts. There's no `on` object: every transition that applies
// does the same thing, enforce.
var paramsSchema = mustMarshal(object("GitHub settings",
	"What the repository should look like while the effect is active",
	[]string{"mode", "remediations"}, map[string]any{
		"mode": enumField("Mode",
			"dry-run reports what would change without changing it; apply changes it",
			ModeDryRun, ModeDryRun, ModeApply),
		"remediations": object("Remediations", "The settings to enforce; each is off until enabled",
			[]string{"direct_collaborators", "web_commit_signoff"}, map[string]any{
				"direct_collaborators": object("Direct collaborators",
					"Remove every user with direct access to the repository (team access is untouched)",
					[]string{"enabled", "keep", "invitations"}, map[string]any{
						"enabled": boolField("Enforce direct collaborators",
							"Remove every direct collaborator not listed in Keep", false),
						"keep": dependsOn(stringField("Keep",
							"Comma-separated GitHub logins never removed (bots, break-glass accounts); case-insensitive",
							"", maxKeepLength), "enabled"),
						"invitations": dependsOn(boolField("Cancel invitations",
							"Also cancel pending direct invitations, except for logins in Keep", true), "enabled"),
					}),
				"web_commit_signoff": object("Web commit signoff",
					"Whether commits made on github.com must be signed off",
					[]string{"enabled", "value"}, map[string]any{
						"enabled": boolField("Enforce web commit signoff",
							"Set the repository's web commit signoff setting", false),
						"value": dependsOn(enumField("Value",
							"What the setting should be: either direction can be enforced",
							SignoffRequired, SignoffRequired, SignoffNotRequired), "enabled"),
					}),
			}),
	}))

func object(title, description string, order []string, props map[string]any) map[string]any {
	m := map[string]any{"type": "object", "additionalProperties": false, "properties": props, "x-ccf-order": order}
	if title != "" {
		m["title"] = title
	}
	if description != "" {
		m["description"] = description
	}
	return m
}

func enumField(title, description, def string, values ...string) map[string]any {
	return map[string]any{"type": "string", "title": title, "description": description, "enum": values, "default": def}
}

func stringField(title, description, def string, maxLength int) map[string]any {
	return map[string]any{"type": "string", "title": title, "description": description, "default": def, "maxLength": maxLength}
}

func boolField(title, description string, def bool) map[string]any {
	return map[string]any{"type": "boolean", "title": title, "description": description, "default": def}
}

// dependsOn shows field only while its sibling boolean toggle is on (x-ccf-depends-on).
func dependsOn(field map[string]any, toggle string) map[string]any {
	field["x-ccf-depends-on"] = toggle
	return field
}

func mustMarshal(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}
