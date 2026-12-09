package provider

// Tests that drive the provider over its protocol against an in-process orq.
// Unlike a direct call to a resource method, this runs the framework's own plan
// handling and carries the resource's private state between the calls, the way
// Terraform does.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/orq-ai/terraform-provider-orq/internal/client"
	platformv1 "github.com/orq-ai/terraform-provider-orq/internal/gen/orq/platform/v1"
	"github.com/orq-ai/terraform-provider-orq/internal/gen/orq/platform/v1/platformv1connect"
)

// fakeOrq is an in-process orq serving the MCP gateway service.
type fakeOrq struct {
	platformv1connect.UnimplementedMcpGatewayServiceHandler

	mu               sync.Mutex
	clock            int
	server           *platformv1.McpServer
	upstreamTools    []*platformv1.McpTool
	syncFailure      string // when set, a sync answers FAILED with this reason
	gateway          *platformv1.McpGateway
	gatewayUpdateErr error
	gatewayUpdates   []*platformv1.UpdateMcpGatewayRequest
	calls            []string
}

func (o *fakeOrq) now() string {
	o.clock++
	return fmt.Sprintf("2026-01-01T00:00:%02dZ", o.clock)
}

func (o *fakeOrq) CreateMcpServer(_ context.Context, req *platformv1.CreateMcpServerRequest) (*platformv1.CreateMcpServerResponse, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.calls = append(o.calls, "create")
	now := o.now()
	o.server = &platformv1.McpServer{
		Id: "mcp_server_1", Key: req.GetKey(), DisplayName: req.GetDisplayName(),
		Connection: req.GetConnection(), Auth: req.GetAuth(), DefaultToolExposure: req.GetDefaultToolExposure(),
		Sharing: req.GetSharing(), Created: now, Updated: now,
	}
	return &platformv1.CreateMcpServerResponse{McpServer: o.server}, nil
}

func (o *fakeOrq) GetMcpServer(context.Context, *platformv1.GetMcpServerRequest) (*platformv1.GetMcpServerResponse, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return &platformv1.GetMcpServerResponse{McpServer: o.server}, nil
}

func (o *fakeOrq) UpdateMcpServer(_ context.Context, req *platformv1.UpdateMcpServerRequest) (*platformv1.UpdateMcpServerResponse, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.calls = append(o.calls, "update")
	if req.DisplayName != nil {
		o.server.DisplayName = req.GetDisplayName()
	}
	if req.GetConnection() != nil {
		o.server.Connection = req.GetConnection()
	}
	o.server.Updated = o.now()
	return &platformv1.UpdateMcpServerResponse{McpServer: o.server}, nil
}

func (o *fakeOrq) SyncMcpServer(context.Context, *platformv1.SyncMcpServerRequest) (*platformv1.SyncMcpServerResponse, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.calls = append(o.calls, "sync")
	now := o.now()
	o.server.Updated = now
	if o.syncFailure != "" {
		o.server.SyncState = &platformv1.McpSyncState{
			Status: platformv1.McpSyncState_SYNC_STATUS_FAILED, LastSyncedAt: now, Errors: []string{o.syncFailure},
		}
	} else {
		o.server.Tools = o.upstreamTools
		o.server.SyncState = &platformv1.McpSyncState{Status: platformv1.McpSyncState_SYNC_STATUS_SYNCED, LastSyncedAt: now}
	}
	return &platformv1.SyncMcpServerResponse{McpServer: o.server}, nil
}

func (o *fakeOrq) CreateMcpGateway(_ context.Context, req *platformv1.CreateMcpGatewayRequest) (*platformv1.CreateMcpGatewayResponse, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	now := o.now()
	o.gateway = &platformv1.McpGateway{
		Id: "mcp_gateway_1", Key: req.GetKey(), DisplayName: req.GetDisplayName(), Mode: req.GetMode(),
		ToolNaming: req.GetToolNaming(), WebsiteUrl: req.GetWebsiteUrl(), Sharing: req.GetSharing(),
		Created: now, Updated: now,
	}
	return &platformv1.CreateMcpGatewayResponse{McpGateway: o.gateway}, nil
}

func (o *fakeOrq) GetMcpGateway(context.Context, *platformv1.GetMcpGatewayRequest) (*platformv1.GetMcpGatewayResponse, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return &platformv1.GetMcpGatewayResponse{McpGateway: o.gateway}, nil
}

func (o *fakeOrq) UpdateMcpGateway(_ context.Context, req *platformv1.UpdateMcpGatewayRequest) (*platformv1.UpdateMcpGatewayResponse, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.gatewayUpdates = append(o.gatewayUpdates, req)
	if o.gatewayUpdateErr != nil {
		return nil, o.gatewayUpdateErr
	}
	if req.DisplayName != nil {
		o.gateway.DisplayName = req.GetDisplayName()
	}
	if req.WebsiteUrl != nil {
		o.gateway.WebsiteUrl = req.GetWebsiteUrl()
	}
	o.gateway.Updated = o.now()
	return &platformv1.UpdateMcpGatewayResponse{McpGateway: o.gateway}, nil
}

// terraformDriver speaks the provider protocol for one resource type: plan,
// apply and refresh, with the private state carried between the calls.
type terraformDriver struct {
	t        *testing.T
	server   tfprotov6.ProviderServer
	typeName string
	schema   schema.Schema
	typ      tftypes.Type
}

func newTerraformDriver(t *testing.T, orq *fakeOrq, typeName string, r resource.Resource) *terraformDriver {
	t.Helper()
	ctx := context.Background()
	servicePath, handler := platformv1connect.NewMcpGatewayServiceHandler(orq)
	mux := http.NewServeMux()
	mux.Handle("/v3/rpc/platform"+servicePath, http.StripPrefix("/v3/rpc/platform", handler))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	p := New("test")()
	var ps provider.SchemaResponse
	p.Schema(ctx, provider.SchemaRequest{}, &ps)
	providerType := ps.Schema.Type().TerraformType(ctx).(tftypes.Object)
	settings := map[string]tftypes.Value{}
	for name, typ := range providerType.AttributeTypes {
		settings[name] = tftypes.NewValue(typ, nil)
	}
	settings["url"] = tftypes.NewValue(tftypes.String, srv.URL)
	settings["api_key"] = tftypes.NewValue(tftypes.String, "sk-orq-test-0123456789abcdef")
	config, err := tfprotov6.NewDynamicValue(providerType, tftypes.NewValue(providerType, settings))
	if err != nil {
		t.Fatalf("encoding the provider configuration: %v", err)
	}
	server := providerserver.NewProtocol6(p)()
	configured, err := server.ConfigureProvider(ctx, &tfprotov6.ConfigureProviderRequest{Config: &config})
	if err != nil || protocolErrors(configured.Diagnostics) != "" {
		t.Fatalf("configuring the provider: %v %s", err, protocolErrors(configured.Diagnostics))
	}

	var rs resource.SchemaResponse
	r.Schema(ctx, resource.SchemaRequest{}, &rs)
	return &terraformDriver{t: t, server: server, typeName: typeName, schema: rs.Schema, typ: rs.Schema.Type().TerraformType(ctx)}
}

func protocolErrors(diags []*tfprotov6.Diagnostic) string {
	var out []string
	for _, d := range diags {
		if d.Severity == tfprotov6.DiagnosticSeverityError {
			out = append(out, d.Summary+": "+d.Detail)
		}
	}
	return strings.Join(out, "\n")
}

func (tf *terraformDriver) encode(v tftypes.Value) *tfprotov6.DynamicValue {
	tf.t.Helper()
	dv, err := tfprotov6.NewDynamicValue(tf.typ, v)
	if err != nil {
		tf.t.Fatalf("encoding a value: %v", err)
	}
	return &dv
}

func (tf *terraformDriver) decode(dv *tfprotov6.DynamicValue) tftypes.Value {
	tf.t.Helper()
	v, err := dv.Unmarshal(tf.typ)
	if err != nil {
		tf.t.Fatalf("decoding a value: %v", err)
	}
	return v
}

func (tf *terraformDriver) null() tftypes.Value { return tftypes.NewValue(tf.typ, nil) }

// value builds a configuration or state from a resource model.
func (tf *terraformDriver) value(model any) tftypes.Value {
	tf.t.Helper()
	state := tfsdk.State{Schema: tf.schema, Raw: tf.null()}
	if diags := state.Set(context.Background(), model); diags.HasError() {
		tf.t.Fatalf("building a value: %v", diags)
	}
	return state.Raw
}

// proposed is what Terraform sends as the proposed new state: the configuration,
// with what orq computes carried over from the prior state.
func (tf *terraformDriver) proposed(prior, config tftypes.Value) tftypes.Value {
	tf.t.Helper()
	if prior.IsNull() {
		return config
	}
	var before, wanted map[string]tftypes.Value
	if err := prior.As(&before); err != nil {
		tf.t.Fatal(err)
	}
	if err := config.As(&wanted); err != nil {
		tf.t.Fatal(err)
	}
	out := make(map[string]tftypes.Value, len(wanted))
	for name, v := range wanted {
		out[name] = v
		if a, ok := tf.schema.Attributes[name]; ok && v.IsNull() && a.IsComputed() {
			out[name] = before[name]
		}
	}
	return tftypes.NewValue(tf.typ, out)
}

func (tf *terraformDriver) plan(prior, config tftypes.Value, private []byte) (tftypes.Value, []byte) {
	tf.t.Helper()
	resp, err := tf.server.PlanResourceChange(context.Background(), &tfprotov6.PlanResourceChangeRequest{
		TypeName: tf.typeName, PriorState: tf.encode(prior), ProposedNewState: tf.encode(tf.proposed(prior, config)),
		Config: tf.encode(config), PriorPrivate: private,
	})
	if err != nil || protocolErrors(resp.Diagnostics) != "" {
		tf.t.Fatalf("plan: %v %s", err, protocolErrors(resp.Diagnostics))
	}
	return tf.decode(resp.PlannedState), resp.PlannedPrivate
}

// apply plans and applies, and returns the new state, the private state and the
// errors of the apply.
func (tf *terraformDriver) apply(prior, config tftypes.Value, private []byte) (tftypes.Value, []byte, string) {
	tf.t.Helper()
	planned, plannedPrivate := tf.plan(prior, config, private)
	resp, err := tf.server.ApplyResourceChange(context.Background(), &tfprotov6.ApplyResourceChangeRequest{
		TypeName: tf.typeName, PriorState: tf.encode(prior), PlannedState: tf.encode(planned),
		Config: tf.encode(config), PlannedPrivate: plannedPrivate,
	})
	if err != nil {
		tf.t.Fatalf("apply: %v", err)
	}
	return tf.decode(resp.NewState), resp.Private, protocolErrors(resp.Diagnostics)
}

func (tf *terraformDriver) refresh(state tftypes.Value, private []byte) (tftypes.Value, []byte) {
	tf.t.Helper()
	resp, err := tf.server.ReadResource(context.Background(), &tfprotov6.ReadResourceRequest{
		TypeName: tf.typeName, CurrentState: tf.encode(state), Private: private,
	})
	if err != nil || protocolErrors(resp.Diagnostics) != "" {
		tf.t.Fatalf("refresh: %v %s", err, protocolErrors(resp.Diagnostics))
	}
	return tf.decode(resp.NewState), resp.Private
}

func attributeOf(t *testing.T, v tftypes.Value, name string) tftypes.Value {
	t.Helper()
	var attrs map[string]tftypes.Value
	if err := v.As(&attrs); err != nil {
		t.Fatal(err)
	}
	return attrs[name]
}

func mcpServerConfigOf(url string) mcpServerResourceModel {
	return mcpServerResourceModel{
		ID:          types.StringNull(),
		Key:         types.StringValue("docs"),
		DisplayName: types.StringValue("Docs"),
		Description: types.StringNull(),
		Upstream:    &mcpUpstreamModel{Type: types.StringValue(client.McpConnectionTypeHTTP), URL: types.StringValue(url)},
		Auth:        &mcpAuthModel{Type: types.StringValue(client.McpAuthTypeNone), StaticHeaders: types.MapNull(types.StringType)},
		DefaultToolExposure: &mcpToolExposureModel{
			Mode: types.StringValue(client.McpExposureModeAll), ReadOnly: types.BoolValue(false),
			ToolIDs: types.ListNull(types.StringType), ExcludedToolIDs: types.ListNull(types.StringType),
		},
		SyncTriggers: types.MapNull(types.StringType),
		Tools:        types.MapNull(mcpToolObjectType),
		LastSyncedAt: types.StringNull(),
		CreatedAt:    types.StringNull(),
		UpdatedAt:    types.StringNull(),
	}
}

// A sync can fail after orq accepted the change that set it off. The
// configuration then matches the state, so only the marker the failed apply left
// in private state makes the next plan sync again.
func TestMcpServerFailedSyncAfterAnUpstreamChangeIsPlannedAgain(t *testing.T) {
	orq := &fakeOrq{upstreamTools: []*platformv1.McpTool{{Id: "tool_1", Name: "search", Status: "ACTIVE"}}}
	tf := newTerraformDriver(t, orq, "orq_mcp_server", NewMcpServerResource())

	original := tf.value(mcpServerConfigOf("https://mcp.example.com/mcp"))
	state, private, errs := tf.apply(tf.null(), original, nil)
	if errs != "" {
		t.Fatalf("create: %s", errs)
	}

	// The upstream URL changes. orq accepts the update, but the sync then fails.
	orq.syncFailure = "Could not connect: connection refused."
	moved := tf.value(mcpServerConfigOf("https://mcp.example.com/v2"))
	state, private, errs = tf.apply(state, moved, private)
	if !strings.Contains(errs, "connection refused") {
		t.Fatalf("the failed sync must fail the apply with orq's reason, got %q", errs)
	}

	// The next run: a refresh, then a plan of the unchanged configuration.
	state, private = tf.refresh(state, private)
	planned, _ := tf.plan(state, moved, private)
	if planned.Equal(state) {
		t.Fatal("after a failed sync the next plan reports no changes: the tools stay out of every " +
			"gateway and nothing syncs them again")
	}
	if attributeOf(t, planned, "tools").IsKnown() {
		t.Errorf("the plan must show the tools as known after apply, got %v", attributeOf(t, planned, "tools"))
	}

	// The upstream recovers.
	orq.syncFailure, orq.calls = "", nil
	state, private, errs = tf.apply(state, moved, private)
	if errs != "" {
		t.Fatalf("retry: %s", errs)
	}
	if got := strings.Join(orq.calls, ","); !strings.HasSuffix(got, "sync") {
		t.Errorf("the retry must sync, calls were %q", got)
	}
	var tools map[string]tftypes.Value
	if err := attributeOf(t, state, "tools").As(&tools); err != nil || len(tools) != 1 {
		t.Errorf("the synced tools must be in state, got %v (%v)", attributeOf(t, state, "tools"), err)
	}

	// And then nothing is left to do.
	state, private = tf.refresh(state, private)
	if planned, _ = tf.plan(state, moved, private); !planned.Equal(state) {
		t.Error("once the sync worked, an unchanged configuration must plan no change")
	}
}

func mcpGatewayConfigOf(displayName string, website types.String) mcpGatewayResourceModel {
	return mcpGatewayResourceModel{
		ID: types.StringNull(), Key: types.StringValue("support"), DisplayName: types.StringValue(displayName),
		Description: types.StringNull(), Mode: types.StringValue("DIRECT"), ToolNaming: types.StringValue("PREFIX_ON_COLLISION"),
		WebsiteURL: website,
		Sharing:    &mcpSharingModel{AllProjects: types.BoolValue(true), ProjectIDs: types.ListNull(types.StringType)},
		PublicURL:  types.StringNull(), CreatedAt: types.StringNull(), UpdatedAt: types.StringNull(),
	}
}

// orq rejects an explicit empty website_url as an invalid URI. Sending one on
// every update failed each update of a gateway that never had a website, so the
// field must be left out there, and sent empty only to remove one that was set.
func TestMcpGatewayUpdateSendsWebsiteURLOnlyWhenItChanges(t *testing.T) {
	lastUpdate := func(orq *fakeOrq) *platformv1.UpdateMcpGatewayRequest {
		if len(orq.gatewayUpdates) == 0 {
			t.Fatal("no update reached orq")
		}
		return orq.gatewayUpdates[len(orq.gatewayUpdates)-1]
	}

	t.Run("never set", func(t *testing.T) {
		orq := &fakeOrq{}
		tf := newTerraformDriver(t, orq, "orq_mcp_gateway", NewMcpGatewayResource())
		state, private, errs := tf.apply(tf.null(), tf.value(mcpGatewayConfigOf("Support", types.StringNull())), nil)
		if errs != "" {
			t.Fatalf("create: %s", errs)
		}
		if _, _, errs = tf.apply(state, tf.value(mcpGatewayConfigOf("Support tools", types.StringNull())), private); errs != "" {
			t.Fatalf("rename: %s", errs)
		}
		if got := lastUpdate(orq); got.WebsiteUrl != nil {
			t.Errorf("website_url must be left out of the update, got %q", got.GetWebsiteUrl())
		}
	})

	t.Run("removed", func(t *testing.T) {
		orq := &fakeOrq{}
		tf := newTerraformDriver(t, orq, "orq_mcp_gateway", NewMcpGatewayResource())
		state, private, errs := tf.apply(tf.null(), tf.value(mcpGatewayConfigOf("Support", types.StringValue("https://example.com/docs"))), nil)
		if errs != "" {
			t.Fatalf("create: %s", errs)
		}
		if _, _, errs = tf.apply(state, tf.value(mcpGatewayConfigOf("Support", types.StringNull())), private); errs != "" {
			t.Fatalf("removal: %s", errs)
		}
		if got := lastUpdate(orq); got.WebsiteUrl == nil || got.GetWebsiteUrl() != "" {
			t.Errorf("removing the website must send an empty website_url, got %v", got.WebsiteUrl)
		}
	})
}

// Removing website_url can be rejected for a reason that has nothing to do with
// it, and the advice to keep a website must then stay out of the error.
func TestMcpGatewayWebsiteURLHintOnlyWhenOrqNamesTheField(t *testing.T) {
	const hint = "Keep a website_url"
	for _, tc := range []struct {
		name, orqError string
		wantHint       bool
	}{
		{"orq rejects the removal itself", "validation error: website_url: value is empty, which is not a valid URI", true},
		{"orq rejects the update for its sharing", "gateway sharing must stay within the sharing of every linked server", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orq := &fakeOrq{}
			tf := newTerraformDriver(t, orq, "orq_mcp_gateway", NewMcpGatewayResource())
			state, private, errs := tf.apply(tf.null(), tf.value(mcpGatewayConfigOf("Support", types.StringValue("https://example.com/docs"))), nil)
			if errs != "" {
				t.Fatalf("create: %s", errs)
			}
			orq.gatewayUpdateErr = connect.NewError(connect.CodeInvalidArgument, errors.New(tc.orqError))
			_, _, errs = tf.apply(state, tf.value(mcpGatewayConfigOf("Support", types.StringNull())), private)
			if !strings.Contains(errs, tc.orqError) {
				t.Fatalf("the error must carry orq's message, got %q", errs)
			}
			if strings.Contains(errs, hint) != tc.wantHint {
				t.Errorf("advice to keep a website_url present = %v, want %v\n%s", !tc.wantHint, tc.wantHint, errs)
			}
		})
	}
}
