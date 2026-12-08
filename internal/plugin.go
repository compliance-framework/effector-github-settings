// Package internal implements the github-settings effector plugin: while an effect is active,
// it makes its target repository's settings match what the rule's parameters ask for.
package internal

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/compliance-framework/agent/effector"
	"github.com/compliance-framework/agent/effector/proto"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

const (
	pluginName = "github-settings"
	effectType = "remediate-apply"
	onClear    = "none"
)

const (
	msgNoneEnabled = "no remediations enabled"
	msgNothingUndo = "nothing to undo"
	msgEventRule   = "event rules aren't supported: github-settings enforces state"
)

// Plugin is the github-settings effector.
type Plugin struct {
	mu     sync.RWMutex
	client *githubClient

	now func() time.Time
}

var _ effector.Effector = (*Plugin)(nil)

// New returns an unconfigured plugin.
func New() *Plugin {
	return &Plugin{now: time.Now}
}

// Describe returns the manifest: one remediate-apply capability on github-repo targets.
func (p *Plugin) Describe(context.Context) (*proto.Manifest, error) {
	return &proto.Manifest{
		Name:               pluginName,
		Version:            Version,
		PluginConfigSchema: []byte(pluginConfigSchema),
		Capabilities: []*proto.Capability{{
			Effect:         effectType,
			DefaultOnClear: onClear,
			RuleKinds:      []string{"state"},
			TargetSchemes: []*proto.TargetScheme{{
				Name:         SchemeRepo,
				ValuePattern: repoValuePattern,
				Description:  repoSchemeSummary,
				Example:      repoExample,
			}},
			ActionConfigSchema: []byte(actionConfigSchema),
			ParamsSchema:       paramsSchema,
		}},
	}, nil
}

// Configure validates the plugin config. It doesn't call GitHub: a token's access is per
// repository, so it shows on each effect's result.
func (p *Plugin) Configure(_ context.Context, req *proto.ConfigureRequest, _ effector.Helper) (*proto.ConfigureResponse, error) {
	cfg, err := ParsePluginConfig(req.GetConfig().AsMap())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	client, err := newGitHubClient(cfg)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.client = client
	return &proto.ConfigureResponse{}, nil
}

// ValidateAction checks the effect and that the action sets no config (the plugin takes none).
func (p *Plugin) ValidateAction(_ context.Context, req *proto.ValidateActionRequest) (*proto.ValidateActionResponse, error) {
	var errs []string
	if e := req.GetEffect(); e != "" && e != effectType {
		errs = append(errs, fmt.Sprintf("effect: %q is not supported (only %q)", e, effectType))
	}
	errs = append(errs, ActionConfigErrors(req.GetConfig().AsMap())...)
	return &proto.ValidateActionResponse{Errors: errs}, nil
}

// Apply enforces the rule's parameters on the effect's repository (dry-run only reports).
func (p *Plugin) Apply(ctx context.Context, req *proto.EffectRequest) (*proto.Result, error) {
	return p.handle(ctx, req, false).result, nil
}

// Clear does nothing: a fix isn't undone when the evidence passes.
func (p *Plugin) Clear(ctx context.Context, req *proto.EffectRequest) (*proto.Result, error) {
	return p.handle(ctx, req, true).result, nil
}

// Reconcile enforces again on every active or finished effect, so drift (a collaborator
// re-added) is fixed between deliveries. It returns outcomes only for effects it changed, that
// failed, or whose plan differs from the one last reported (a dry-run that finds new drift).
func (p *Plugin) Reconcile(ctx context.Context, req *proto.ReconcileRequest) (*proto.ReconcileResponse, error) {
	resp := &proto.ReconcileResponse{}
	for _, er := range req.GetEffects() {
		if ctx.Err() != nil {
			break
		}
		eff, err := ParseEffect(er.GetEffectDocument())
		if err != nil || (eff.State != StateActive && eff.State != StateFinished) {
			continue
		}
		o := p.enforce(ctx, er, eff)
		if o.changed || o.result.GetStatus() == effector.StatusFailed || (o.plan != nil && planChanged(eff, o.plan)) {
			resp.Outcomes = append(resp.Outcomes, &proto.ReconcileOutcome{EffectId: eff.ID, Result: o.result})
		}
	}
	return resp, nil
}

// outcome is one call's result, plus what Reconcile needs to decide whether to report it.
type outcome struct {
	result  *proto.Result
	plan    *Plan
	changed bool
}

func (p *Plugin) handle(ctx context.Context, req *proto.EffectRequest, clear bool) outcome {
	eff, err := ParseEffect(req.GetEffectDocument())
	if err != nil {
		return outcome{result: failed(err.Error(), nil)}
	}
	switch t := eff.Transition; {
	case clear, t == TransitionCleared, t == TransitionDisabled, t == TransitionRemoved:
		res := &proto.Result{Status: effector.StatusApplied, Message: msgNothingUndo}
		if repo, err := ParseTarget(eff.Target); err == nil {
			res.Links = links(eff, repo, nil)
		}
		return outcome{result: res}
	case t == TransitionActivated, t == TransitionUpdated, t == TransitionRepeated,
		t == TransitionFinished, t == TransitionRedelivered, t == "":
		return p.enforce(ctx, req, eff)
	case t == TransitionOccurred:
		return outcome{result: failed(msgEventRule, nil)}
	default:
		return outcome{result: failed(fmt.Sprintf("unknown transition %q", t), nil)}
	}
}

// enforce reads the repository, plans the changes the enabled remediations need, and makes
// them in apply mode.
func (p *Plugin) enforce(ctx context.Context, req *proto.EffectRequest, eff *Effect) outcome {
	p.mu.RLock()
	client := p.client
	p.mu.RUnlock()
	repo, err := ParseTarget(eff.Target)
	if err != nil {
		return outcome{result: failed(err.Error(), nil)}
	}
	lk := links(eff, repo, nil)
	if client == nil {
		return outcome{result: failed("plugin is not configured", lk)}
	}
	if errs := ActionConfigErrors(req.GetActionConfig().AsMap()); len(errs) > 0 {
		return outcome{result: failed("invalid action config: "+strings.Join(errs, "; "), lk)}
	}
	params, keep, err := ParseParams(req)
	if err != nil {
		return outcome{result: failed(err.Error(), lk)}
	}
	if !params.anyEnabled() {
		return outcome{result: &proto.Result{Status: effector.StatusApplied, Message: msgNoneEnabled, Links: lk}}
	}

	st, err := read(ctx, client, repo, params)
	if err != nil {
		return outcome{result: failed(err.Error(), lk)}
	}
	lk = links(eff, repo, st.Repo)
	plan := ComputePlan(repo, params, keep, st)
	if params.Mode == ModeDryRun {
		return outcome{result: p.applied(dryRunMessage(plan), lk, plan), plan: plan}
	}
	done, err := execute(ctx, client, repo, plan)
	changed := !done.empty()
	if err != nil {
		res := failed(failedMessage(err, done), lk)
		res.Refs = refs(plan, "")
		return outcome{result: res, plan: plan, changed: changed}
	}
	return outcome{result: p.applied(appliedMessage(done), lk, plan), plan: plan, changed: changed}
}

func (p *Plugin) applied(msg string, lk []*proto.Link, plan *Plan) *proto.Result {
	return &proto.Result{
		Status:  effector.StatusApplied,
		Message: msg,
		Links:   lk,
		Refs:    refs(plan, p.now().UTC().Format(time.RFC3339)),
	}
}

func failed(msg string, lk []*proto.Link) *proto.Result {
	return &proto.Result{Status: effector.StatusFailed, Message: msg, Links: lk}
}

// refs are {"last_plan": {...}, "last_applied": "<RFC 3339>"}. A failed call sends only
// last_plan, so the API (which merges refs key by key) keeps the last successful time.
func refs(plan *Plan, appliedAt string) *structpb.Struct {
	m := map[string]any{"last_plan": toJSONMap(plan)}
	if appliedAt != "" {
		m["last_applied"] = appliedAt
	}
	s, err := structpb.NewStruct(m)
	if err != nil {
		return nil
	}
	return s
}

// planChanged reports whether plan differs from the last_plan the API sent back.
func planChanged(eff *Effect, plan *Plan) bool {
	if eff.Applied == nil {
		return true
	}
	return !reflect.DeepEqual(eff.Applied.Refs["last_plan"], toJSONMap(plan))
}

func toJSONMap(v any) map[string]any {
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return nil
	}
	return m
}

// links is the repository's access settings page. Subjects aren't linked: the effect view in
// CCF lists them already, and the API only accepts https links, which a CCF served over http
// (local setups) wouldn't give.
func links(_ *Effect, r Repo, repo *repository) []*proto.Link {
	base := "https://github.com/" + r.FullName()
	if repo != nil && strings.HasPrefix(repo.HTMLURL, "https://") {
		base = strings.TrimSuffix(repo.HTMLURL, "/")
	}
	return []*proto.Link{{Rel: "settings", Href: base + "/settings/access", Title: r.FullName() + " access settings"}}
}
