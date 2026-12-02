package internal

import (
	"context"
	"testing"
	"time"

	"github.com/compliance-framework/agent/effector"
	"github.com/compliance-framework/agent/effector/proto"
	"github.com/hashicorp/go-plugin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

// nopHelper is the agent side of EffectorHelper; the plugin doesn't call it.
type nopHelper struct{}

func (nopHelper) ListEffects(context.Context, *proto.ListEffectsRequest) (*proto.ListEffectsResponse, error) {
	return &proto.ListEffectsResponse{}, nil
}

func (nopHelper) ReportStatus(context.Context, *proto.ReportStatusRequest) (*proto.ReportStatusResponse, error) {
	return &proto.ReportStatusResponse{}, nil
}

func (nopHelper) Observe(context.Context, *proto.ObserveRequest) (*proto.ObserveResponse, error) {
	return nil, status.Error(codes.Unimplemented, "not used")
}

func (nopHelper) GetContext(context.Context, *proto.GetContextRequest) (*proto.GetContextResponse, error) {
	return nil, status.Error(codes.Unimplemented, "not used")
}

// TestGRPCRoundTrip drives the plugin through the agent's go-plugin client, as the agent does.
func TestGRPCRoundTrip(t *testing.T) {
	c, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	f := newFakeGitHub(t)
	planRepo(f)

	client, _ := plugin.TestPluginGRPCConn(t, false, map[string]plugin.Plugin{
		effector.PluginName: &effector.EffectorGRPCPlugin{Impl: New()},
	})
	t.Cleanup(func() { _ = client.Close() })
	raw, err := client.Dispense(effector.PluginName)
	require.NoError(t, err)
	agent := raw.(*effector.GRPCClient)

	m, err := agent.Describe(c)
	require.NoError(t, err)
	assert.Equal(t, "github-settings", m.GetName())
	assert.Equal(t, paramsSchema, m.GetCapabilities()[0].GetParamsSchema())

	cfg, err := structpb.NewStruct(map[string]any{"token": testToken, "api_url": f.url()})
	require.NoError(t, err)
	_, err = agent.Configure(c, &proto.ConfigureRequest{Config: cfg}, nopHelper{})
	require.NoError(t, err)

	v, err := agent.ValidateAction(c, &proto.ValidateActionRequest{Action: "fix-github-repo", Effect: "remediate-apply"})
	require.NoError(t, err)
	assert.Empty(t, v.GetErrors())

	res, err := agent.Apply(c, request(t, effect(target1, TransitionActivated), enforceAll(ModeApply, "alice", SignoffRequired)))
	require.NoError(t, err)
	assert.Equal(t, effector.StatusApplied, res.GetStatus(), res.GetMessage())
	assert.Equal(t, "applied: removed 3 direct collaborators (bob, carol, dependabot-ops), cancelled 3 invitations (dave, Dependabot-Ops, eve@example.com), set web commit signoff to required", res.GetMessage())
	assert.Equal(t, settingsV1, res.GetLinks()[0].GetHref())
	assert.Contains(t, res.GetRefs().AsMap(), "last_plan")

	res, err = agent.Clear(c, request(t, effect(target1, TransitionCleared), nil))
	require.NoError(t, err)
	assert.Equal(t, "nothing to undo", res.GetMessage())
}
