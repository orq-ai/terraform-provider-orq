package provider

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/orq-ai/terraform-provider-orq/internal/client"
)

// fakeMcpServers holds one server the way orq does: a write stores the
// configuration, and only a sync (or, for an OPENAPI server, a write that sends
// the document) changes the tool catalog.
type fakeMcpServers struct {
	server *client.McpServer

	upstreamTools     []client.McpTool // what a sync discovers
	syncFailure       []string         // reasons: the sync answers FAILED with them
	syncErr           error            // the sync call itself fails
	templateVariables []string

	calls   []string
	updates []client.McpServerUpdateInput
}

// snapshot is the server as orq returns it: header values and an inline OpenAPI
// document are write-only, so only the header names and the rest come back.
func (f *fakeMcpServers) snapshot() *client.McpServer {
	out := *f.server
	out.Tools = slices.Clone(f.server.Tools)
	out.Auth.StaticHeaderNames = slices.Sorted(maps.Keys(f.server.Auth.StaticHeaders))
	out.Auth.StaticHeaders = nil
	if f.server.OpenAPI != nil {
		returned := *f.server.OpenAPI
		returned.Document = ""
		out.OpenAPI = &returned
	}
	return &out
}

func (f *fakeMcpServers) Get(context.Context, string) (*client.McpServer, error) {
	f.calls = append(f.calls, "get")
	return f.snapshot(), nil
}

func (f *fakeMcpServers) Create(_ context.Context, in client.McpServerCreateInput) (*client.McpServer, error) {
	f.calls = append(f.calls, "create")
	f.server = &client.McpServer{
		ID:                  "mcp_1",
		Key:                 in.Key,
		DisplayName:         in.DisplayName,
		Connection:          in.Connection,
		Auth:                in.Auth,
		DefaultToolExposure: in.DefaultToolExposure,
		OpenAPI:             in.OpenAPI,
		TemplateVariables:   f.templateVariables,
		Sync:                client.McpSyncState{Status: client.McpSyncStatusPending},
		CreatedAt:           "2026-01-01T00:00:00Z",
		UpdatedAt:           "2026-01-01T00:00:00Z",
	}
	if in.Connection.Type == client.McpConnectionTypeOpenAPI {
		f.compile()
	}
	return f.snapshot(), nil
}

func (f *fakeMcpServers) Update(_ context.Context, in client.McpServerUpdateInput) (*client.McpServer, error) {
	f.calls = append(f.calls, "update")
	f.updates = append(f.updates, in)
	f.server.DisplayName = in.DisplayName
	if in.Connection != nil {
		f.server.Connection = *in.Connection
	}
	if in.Auth != nil {
		f.server.Auth = *in.Auth
	}
	if in.OpenAPI != nil {
		f.server.OpenAPI = in.OpenAPI
		f.compile()
	}
	return f.snapshot(), nil
}

func (f *fakeMcpServers) compile() {
	f.server.Tools = slices.Clone(f.upstreamTools)
	f.server.Sync = client.McpSyncState{Status: client.McpSyncStatusSynced, LastSyncedAt: "2026-01-02T00:00:00Z"}
}

func (f *fakeMcpServers) Sync(context.Context, string) (*client.McpServer, error) {
	f.calls = append(f.calls, "sync")
	if f.syncErr != nil {
		return nil, f.syncErr
	}
	if f.syncFailure != nil {
		f.server.Sync = client.McpSyncState{
			Status: client.McpSyncStatusFailed, LastSyncedAt: "2026-01-03T00:00:00Z", Errors: f.syncFailure,
		}
		return f.snapshot(), nil
	}
	f.compile()
	return f.snapshot(), nil
}

func (f *fakeMcpServers) Delete(context.Context, string) error { return nil }

func mcpServerSchema(t *testing.T) schema.Schema {
	t.Helper()
	var resp resource.SchemaResponse
	(&mcpServerResource{}).Schema(context.Background(), resource.SchemaRequest{}, &resp)
	return resp.Schema
}

func mcpServerRaw(t *testing.T, s schema.Schema, m mcpServerResourceModel) tftypes.Value {
	t.Helper()
	ctx := context.Background()
	state := tfsdk.State{Schema: s, Raw: tftypes.NewValue(s.Type().TerraformType(ctx), nil)}
	if diags := state.Set(ctx, m); diags.HasError() {
		t.Fatalf("building value: %v", diags)
	}
	return state.Raw
}

// mcpServerConfigured is a server as its configuration describes it: nothing
// orq computes is set.
func mcpServerConfigured(connectionType, authType string) mcpServerResourceModel {
	m := mcpServerResourceModel{
		ID:          types.StringUnknown(),
		Key:         types.StringValue("docs"),
		DisplayName: types.StringValue("Docs"),
		Description: types.StringNull(),
		Upstream: &mcpUpstreamModel{
			Type: types.StringValue(connectionType),
			URL:  types.StringValue("https://mcp.example.com/mcp"),
		},
		Auth: &mcpAuthModel{
			Type:          types.StringValue(authType),
			StaticHeaders: types.MapNull(types.StringType),
		},
		DefaultToolExposure: &mcpToolExposureModel{
			Mode:            types.StringValue(client.McpExposureModeAll),
			ReadOnly:        types.BoolValue(false),
			ToolIDs:         types.ListNull(types.StringType),
			ExcludedToolIDs: types.ListNull(types.StringType),
		},
		SyncTriggers: types.MapNull(types.StringType),
		Tools:        types.MapUnknown(mcpToolObjectType),
		LastSyncedAt: types.StringUnknown(),
		CreatedAt:    types.StringUnknown(),
		UpdatedAt:    types.StringUnknown(),
	}
	if connectionType == client.McpConnectionTypeOpenAPI {
		m.OpenAPI = &mcpOpenAPIModel{
			DocumentURL: types.StringNull(),
			Document:    types.StringValue(inlineOpenAPIDocument),
			Operations:  types.ListNull(types.StringType),
		}
	}
	return m
}

func toolIDs(t *testing.T, tools types.Map) map[string]string {
	t.Helper()
	if tools.IsNull() || tools.IsUnknown() {
		t.Fatalf("tools must be known, got %v", tools)
	}
	out := map[string]string{}
	for name, v := range tools.Elements() {
		out[name] = v.(types.Object).Attributes()["id"].(types.String).ValueString()
	}
	return out
}

func mcpServerCreate(t *testing.T, api *fakeMcpServers, m mcpServerResourceModel) (mcpServerResourceModel, diag.Diagnostics) {
	t.Helper()
	ctx := context.Background()
	s := mcpServerSchema(t)
	resp := resource.CreateResponse{State: tfsdk.State{Schema: s, Raw: tftypes.NewValue(s.Type().TerraformType(ctx), nil)}}
	(&mcpServerResource{servers: api}).Create(ctx, resource.CreateRequest{
		Plan: tfsdk.Plan{Schema: s, Raw: mcpServerRaw(t, s, m)},
	}, &resp)
	var created mcpServerResourceModel
	if resp.State.Raw.IsNull() {
		return created, resp.Diagnostics
	}
	if diags := resp.State.Get(ctx, &created); diags.HasError() {
		t.Fatalf("reading state: %v", diags)
	}
	return created, resp.Diagnostics
}

// mcpServerUpdate plans and applies a change the way Terraform does: the
// framework marks what orq computes as unknown when the configuration differs
// from the state, ModifyPlan settles the plan, and Update receives the result.
// syncPending is the marker a failed sync leaves in private state; the returned
// bool is that marker after the apply.
func mcpServerUpdate(t *testing.T, api *fakeMcpServers, prior, planned mcpServerResourceModel, syncPending bool) (tfsdk.Plan, mcpServerResourceModel, bool, diag.Diagnostics) {
	t.Helper()
	ctx := context.Background()
	s := mcpServerSchema(t)
	r := &mcpServerResource{servers: api}
	state := tfsdk.State{Schema: s, Raw: mcpServerRaw(t, s, prior)}

	planned.ID, planned.CreatedAt = prior.ID, prior.CreatedAt
	planned.Tools, planned.LastSyncedAt, planned.UpdatedAt = prior.Tools, prior.LastSyncedAt, prior.UpdatedAt
	if !mcpServerRaw(t, s, planned).Equal(state.Raw) {
		planned.Tools, planned.LastSyncedAt, planned.UpdatedAt = types.MapUnknown(mcpToolObjectType), types.StringUnknown(), types.StringUnknown()
	}
	plan := tfsdk.Plan{Schema: s, Raw: mcpServerRaw(t, s, planned)}
	modify := resource.ModifyPlanResponse{Plan: plan}
	r.modifyPlan(ctx, resource.ModifyPlanRequest{Plan: plan, State: state}, &modify, syncPending)
	if modify.Diagnostics.HasError() {
		t.Fatalf("ModifyPlan: %v", modify.Diagnostics)
	}

	resp := resource.UpdateResponse{State: state}
	stillPending := r.update(ctx, resource.UpdateRequest{Plan: modify.Plan, State: state}, &resp, syncPending)
	var updated mcpServerResourceModel
	if diags := resp.State.Get(ctx, &updated); diags.HasError() {
		t.Fatalf("reading state: %v", diags)
	}
	return modify.Plan, updated, stillPending, resp.Diagnostics
}

func plannedTools(t *testing.T, plan tfsdk.Plan) types.Map {
	t.Helper()
	var m mcpServerResourceModel
	if diags := plan.Get(context.Background(), &m); diags.HasError() {
		t.Fatalf("reading plan: %v", diags)
	}
	return m.Tools
}

const inlineOpenAPIDocument = `{"openapi":"3.0.3","info":{"title":"docs","version":"1"},"paths":{}}`

var docsTools = []client.McpTool{
	{ID: "tool_search", Name: "search", Status: client.McpToolStatusActive, ReadOnly: true},
	{ID: "tool_write", Name: "write", Status: client.McpToolStatusActive},
}

// A gateway can only link a server whose tools were synced, so creating one has
// to leave it synced for the link to work in the same apply.
func TestMcpServerCreateSyncsTools(t *testing.T) {
	api := &fakeMcpServers{upstreamTools: docsTools}
	created, diags := mcpServerCreate(t, api, mcpServerConfigured(client.McpConnectionTypeHTTP, client.McpAuthTypeNone))
	if diags.HasError() || diags.WarningsCount() != 0 {
		t.Fatalf("Create: %v", diags)
	}
	if !slices.Equal(api.calls, []string{"create", "sync"}) {
		t.Errorf("calls = %v, want create then sync", api.calls)
	}
	ids := toolIDs(t, created.Tools)
	if ids["search"] != "tool_search" || ids["write"] != "tool_write" || len(ids) != 2 {
		t.Errorf("tools = %v, want the two synced tools by name", ids)
	}
	if created.LastSyncedAt.ValueString() != "2026-01-02T00:00:00Z" {
		t.Errorf("last_synced_at = %v, want the time of the sync", created.LastSyncedAt)
	}
	readOnly := created.Tools.Elements()["search"].(types.Object).Attributes()["read_only"].(types.Bool)
	if !readOnly.ValueBool() {
		t.Error("read_only must carry the upstream's annotation")
	}
}

// orq compiles the tools of an OPENAPI server as it creates it. A sync there
// needs a document URL and would fetch it a second time.
func TestMcpServerCreateOpenAPIDoesNotSync(t *testing.T) {
	api := &fakeMcpServers{upstreamTools: docsTools}
	created, diags := mcpServerCreate(t, api, mcpServerConfigured(client.McpConnectionTypeOpenAPI, client.McpAuthTypeNone))
	if diags.HasError() {
		t.Fatalf("Create: %v", diags)
	}
	if !slices.Equal(api.calls, []string{"create"}) {
		t.Errorf("calls = %v, want only create", api.calls)
	}
	if len(toolIDs(t, created.Tools)) != 2 {
		t.Errorf("tools = %v, want the tools orq compiled", created.Tools)
	}
}

// These servers cannot be synced with the provider's key. Calling the sync would
// fail every apply for a server that is configured correctly.
func TestMcpServerCreateSkipsASyncItCannotRun(t *testing.T) {
	for _, tc := range []struct {
		name      string
		authType  string
		variables []string
		want      string
	}{
		{"per-user OAuth", client.McpAuthTypePerUserOAuth, nil, "PER_USER_OAUTH"},
		{"enterprise managed", client.McpAuthTypeEnterpriseManaged, nil, "ENTERPRISE_MANAGED"},
		{"template variables", client.McpAuthTypeNone, []string{"tenant"}, "tenant"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := &fakeMcpServers{upstreamTools: docsTools, templateVariables: tc.variables}
			created, diags := mcpServerCreate(t, api, mcpServerConfigured(client.McpConnectionTypeHTTP, tc.authType))
			if diags.HasError() {
				t.Fatalf("Create must succeed: %v", diags)
			}
			if slices.Contains(api.calls, "sync") {
				t.Errorf("calls = %v, the sync must not be attempted", api.calls)
			}
			if diags.WarningsCount() != 1 || !strings.Contains(diags.Warnings()[0].Detail(), tc.want) {
				t.Errorf("want one warning naming %q, got %v", tc.want, diags)
			}
			if len(toolIDs(t, created.Tools)) != 0 || !created.LastSyncedAt.IsNull() {
				t.Errorf("an unsynced server has no tools and no sync time: %v, %v", created.Tools, created.LastSyncedAt)
			}
		})
	}
}

// A failed sync fails the apply, but the server exists by then: it has to be in
// state, or Terraform would create a second one on the next apply.
func TestMcpServerCreateFailedSyncKeepsTheServerInState(t *testing.T) {
	for _, tc := range []struct {
		name string
		api  *fakeMcpServers
		want string
	}{
		{"upstream failure", &fakeMcpServers{syncFailure: []string{"connection refused"}}, "connection refused"},
		{"sync call fails", &fakeMcpServers{syncErr: errors.New("boom")}, "boom"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			created, diags := mcpServerCreate(t, tc.api, mcpServerConfigured(client.McpConnectionTypeHTTP, client.McpAuthTypeNone))
			if !diags.HasError() || !strings.Contains(diags.Errors()[0].Detail(), tc.want) {
				t.Fatalf("want an error carrying %q, got %v", tc.want, diags)
			}
			if created.ID.ValueString() != "mcp_1" {
				t.Errorf("the created server must be recorded, got id %v", created.ID)
			}
			if created.Tools.IsUnknown() || created.LastSyncedAt.IsUnknown() {
				t.Error("state must not hold unknown values")
			}
		})
	}
}

func syncedMcpServer(t *testing.T, api *fakeMcpServers, connectionType string) mcpServerResourceModel {
	t.Helper()
	created, diags := mcpServerCreate(t, api, mcpServerConfigured(connectionType, client.McpAuthTypeNone))
	if diags.HasError() {
		t.Fatalf("Create: %v", diags)
	}
	api.calls = nil
	return created
}

// Renaming a server does not touch its tools. Its tool ids must stay known in
// the plan, or every gateway link reading them would show as changing; and the
// apply must not sync, or the result could contradict that plan.
func TestMcpServerUpdateWithoutResyncKeepsTools(t *testing.T) {
	api := &fakeMcpServers{upstreamTools: docsTools}
	prior := syncedMcpServer(t, api, client.McpConnectionTypeHTTP)

	// The upstream gained a tool, and someone synced it outside Terraform after
	// the refresh this plan is based on.
	api.server.Tools = append(api.server.Tools, client.McpTool{ID: "tool_new", Name: "new", Status: client.McpToolStatusActive})
	api.server.Sync.LastSyncedAt = "2026-02-01T00:00:00Z"

	planned := prior
	planned.DisplayName = types.StringValue("Documentation")
	plan, updated, _, diags := mcpServerUpdate(t, api, prior, planned, false)
	if diags.HasError() {
		t.Fatalf("Update: %v", diags)
	}
	if !plannedTools(t, plan).Equal(prior.Tools) {
		t.Errorf("planned tools = %v, want the prior state %v", plannedTools(t, plan), prior.Tools)
	}
	if !slices.Equal(api.calls, []string{"update"}) {
		t.Errorf("calls = %v, want only update", api.calls)
	}
	if !updated.Tools.Equal(prior.Tools) || !updated.LastSyncedAt.Equal(prior.LastSyncedAt) {
		t.Errorf("the apply must match its plan: tools %v, last_synced_at %v", updated.Tools, updated.LastSyncedAt)
	}
	if updated.DisplayName.ValueString() != "Documentation" {
		t.Errorf("display_name = %v", updated.DisplayName)
	}
}

func TestMcpServerUpdateResyncsOnChange(t *testing.T) {
	triggers := func(v string) types.Map {
		return types.MapValueMust(types.StringType, map[string]attr.Value{"version": types.StringValue(v)})
	}
	for _, tc := range []struct {
		name   string
		change func(*mcpServerResourceModel)
	}{
		{"sync_triggers", func(m *mcpServerResourceModel) { m.SyncTriggers = triggers("2") }},
		{"upstream", func(m *mcpServerResourceModel) {
			m.Upstream = &mcpUpstreamModel{Type: m.Upstream.Type, URL: types.StringValue("https://mcp.example.com/v2")}
		}},
		{"auth", func(m *mcpServerResourceModel) {
			m.Auth = &mcpAuthModel{
				Type: types.StringValue(client.McpAuthTypeStaticHeaders),
				StaticHeaders: types.MapValueMust(types.StringType, map[string]attr.Value{
					"Authorization": types.StringValue("Bearer x"),
				}),
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := &fakeMcpServers{upstreamTools: docsTools}
			prior := syncedMcpServer(t, api, client.McpConnectionTypeHTTP)
			api.upstreamTools = append(slices.Clone(docsTools), client.McpTool{ID: "tool_new", Name: "new", Status: client.McpToolStatusActive})

			planned := prior
			tc.change(&planned)
			plan, updated, stillPending, diags := mcpServerUpdate(t, api, prior, planned, false)
			if diags.HasError() || stillPending {
				t.Fatalf("Update: pending=%v diags=%v", stillPending, diags)
			}
			if !updated.Auth.StaticHeaders.Equal(planned.Auth.StaticHeaders) || !updated.SyncTriggers.Equal(planned.SyncTriggers) {
				t.Errorf("the apply must match its plan: static_headers %v, sync_triggers %v", updated.Auth.StaticHeaders, updated.SyncTriggers)
			}
			if !plannedTools(t, plan).IsUnknown() {
				t.Errorf("planned tools = %v, want unknown: the apply syncs", plannedTools(t, plan))
			}
			if !slices.Equal(api.calls, []string{"update", "sync"}) {
				t.Errorf("calls = %v, want update then sync", api.calls)
			}
			if toolIDs(t, updated.Tools)["new"] != "tool_new" {
				t.Errorf("tools = %v, want the newly synced tool", updated.Tools)
			}
		})
	}
}

// An OPENAPI server has no sync of its own for an inline document: orq compiles
// the tools again whenever the document is sent.
func TestMcpServerUpdateResyncsOpenAPIByResendingTheDocument(t *testing.T) {
	api := &fakeMcpServers{upstreamTools: docsTools}
	prior := syncedMcpServer(t, api, client.McpConnectionTypeOpenAPI)
	api.upstreamTools = docsTools[:1]

	planned := prior
	planned.SyncTriggers = types.MapValueMust(types.StringType, map[string]attr.Value{"spec": types.StringValue("v2")})
	_, updated, _, diags := mcpServerUpdate(t, api, prior, planned, false)
	if diags.HasError() {
		t.Fatalf("Update: %v", diags)
	}
	if !slices.Equal(api.calls, []string{"update"}) {
		t.Errorf("calls = %v, want only update", api.calls)
	}
	if len(api.updates) != 1 || api.updates[0].OpenAPI == nil || api.updates[0].OpenAPI.Document != inlineOpenAPIDocument {
		t.Fatalf("the update must send the document so orq compiles the tools again: %+v", api.updates)
	}
	if ids := toolIDs(t, updated.Tools); len(ids) != 1 || ids["search"] != "tool_search" {
		t.Errorf("tools = %v, want the recompiled catalog", ids)
	}
	if updated.OpenAPI.Document.ValueString() != inlineOpenAPIDocument {
		t.Errorf("the write-only document must stay in state, got %v", updated.OpenAPI.Document)
	}
}

// A sync that failed leaves a server whose tools orq keeps out of every gateway.
// The next plan must sync again even though the configuration now matches the
// state, whichever change set off the sync that failed.
func TestMcpServerFailedSyncIsRetriedByTheNextApply(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*mcpServerResourceModel)
	}{
		{"sync_triggers", func(m *mcpServerResourceModel) {
			m.SyncTriggers = types.MapValueMust(types.StringType, map[string]attr.Value{"version": types.StringValue("2")})
		}},
		{"upstream only", func(m *mcpServerResourceModel) {
			m.Upstream = &mcpUpstreamModel{Type: m.Upstream.Type, URL: types.StringValue("https://mcp.example.com/v2")}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := &fakeMcpServers{upstreamTools: docsTools}
			prior := syncedMcpServer(t, api, client.McpConnectionTypeHTTP)
			api.syncFailure = []string{"Could not connect: connection refused."}

			planned := prior
			tc.change(&planned)
			_, failed, pending, diags := mcpServerUpdate(t, api, prior, planned, false)
			if !diags.HasError() || !strings.Contains(diags.Errors()[0].Detail(), "connection refused") {
				t.Fatalf("want an error carrying orq's reason, got %v", diags)
			}
			if !pending {
				t.Fatal("a failed sync must be marked as pending")
			}
			if !failed.SyncTriggers.Equal(planned.SyncTriggers) || !failed.Upstream.URL.Equal(planned.Upstream.URL) {
				t.Errorf("state must hold what orq saved: %v, %v", failed.SyncTriggers, failed.Upstream.URL)
			}

			// The upstream recovers. Nothing in the configuration changes.
			api.syncFailure, api.calls = nil, nil
			api.upstreamTools = append(slices.Clone(docsTools), client.McpTool{ID: "tool_new", Name: "new", Status: client.McpToolStatusActive})
			plan, retried, pending, diags := mcpServerUpdate(t, api, failed, failed, true)
			if diags.HasError() {
				t.Fatalf("retry: %v", diags)
			}
			if !plannedTools(t, plan).IsUnknown() {
				t.Errorf("planned tools = %v, want unknown: the apply syncs", plannedTools(t, plan))
			}
			if !slices.Equal(api.calls, []string{"update", "sync"}) {
				t.Errorf("calls = %v, want update then sync", api.calls)
			}
			if pending {
				t.Error("a sync that worked must clear the marker")
			}
			if toolIDs(t, retried.Tools)["new"] != "tool_new" {
				t.Errorf("tools = %v, want the synced catalog", retried.Tools)
			}

			// And with the marker cleared, an unchanged configuration plans nothing.
			plan, _, _, _ = mcpServerUpdate(t, api, retried, retried, false)
			if !plan.Raw.Equal(mcpServerRaw(t, mcpServerSchema(t), retried)) {
				t.Error("an unchanged configuration with no sync owed must plan no change")
			}
		})
	}
}

type fakePrivateState map[string][]byte

func (f fakePrivateState) GetKey(_ context.Context, key string) ([]byte, diag.Diagnostics) {
	return f[key], nil
}

func (f fakePrivateState) SetKey(_ context.Context, key string, value []byte) diag.Diagnostics {
	if len(value) == 0 {
		delete(f, key)
		return nil
	}
	f[key] = value
	return nil
}

func TestMcpSyncPendingMarker(t *testing.T) {
	ctx := context.Background()
	private := fakePrivateState{}
	if pending, _ := mcpSyncPending(ctx, private); pending {
		t.Error("no marker means no sync is owed")
	}
	setMcpSyncPending(ctx, private, true)
	if pending, _ := mcpSyncPending(ctx, private); !pending {
		t.Error("a set marker must read back")
	}
	if !json.Valid(private[mcpSyncPendingKey]) {
		t.Errorf("private state values must be JSON, got %q", private[mcpSyncPendingKey])
	}
	setMcpSyncPending(ctx, private, false)
	if _, held := private[mcpSyncPendingKey]; held {
		t.Error("clearing must remove the key")
	}
}

// The resource methods are handed private state by the framework. Without any,
// as for a state written by an earlier version, no sync is owed.
func TestMcpServerPlansNoRetryWithoutPrivateState(t *testing.T) {
	ctx := context.Background()
	api := &fakeMcpServers{upstreamTools: docsTools}
	prior := syncedMcpServer(t, api, client.McpConnectionTypeHTTP)
	s := mcpServerSchema(t)
	raw := mcpServerRaw(t, s, prior)
	resp := resource.ModifyPlanResponse{Plan: tfsdk.Plan{Schema: s, Raw: raw}}
	(&mcpServerResource{servers: api}).ModifyPlan(ctx, resource.ModifyPlanRequest{
		Plan: tfsdk.Plan{Schema: s, Raw: raw}, State: tfsdk.State{Schema: s, Raw: raw},
	}, &resp)
	if resp.Diagnostics.HasError() || !resp.Plan.Raw.Equal(raw) {
		t.Errorf("want an unchanged plan, got diags=%v", resp.Diagnostics)
	}
}

// A refresh picks up a sync run outside Terraform.
func TestMcpServerReadRefreshesTools(t *testing.T) {
	ctx := context.Background()
	api := &fakeMcpServers{upstreamTools: docsTools}
	prior := syncedMcpServer(t, api, client.McpConnectionTypeHTTP)
	api.server.Tools = docsTools[:1]
	api.server.Sync.LastSyncedAt = "2026-03-01T00:00:00Z"

	s := mcpServerSchema(t)
	state := tfsdk.State{Schema: s, Raw: mcpServerRaw(t, s, prior)}
	resp := resource.ReadResponse{State: state}
	(&mcpServerResource{servers: api}).Read(ctx, resource.ReadRequest{State: state}, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("Read: %v", resp.Diagnostics)
	}
	var refreshed mcpServerResourceModel
	if diags := resp.State.Get(ctx, &refreshed); diags.HasError() {
		t.Fatalf("reading state: %v", diags)
	}
	if len(toolIDs(t, refreshed.Tools)) != 1 || refreshed.LastSyncedAt.ValueString() != "2026-03-01T00:00:00Z" {
		t.Errorf("refresh must follow orq: tools %v, last_synced_at %v", refreshed.Tools, refreshed.LastSyncedAt)
	}
}

func TestMcpToolsFromClientPrefersTheActiveTool(t *testing.T) {
	for _, order := range [][]client.McpTool{
		{{ID: "old", Name: "search", Status: client.McpToolStatusMissing}, {ID: "new", Name: "search", Status: client.McpToolStatusActive}},
		{{ID: "new", Name: "search", Status: client.McpToolStatusActive}, {ID: "old", Name: "search", Status: client.McpToolStatusMissing}},
	} {
		if ids := toolIDs(t, mcpToolsFromClient(order)); len(ids) != 1 || ids["search"] != "new" {
			t.Errorf("tools = %v, want the active tool", ids)
		}
	}
	if !mcpToolsFromClient(nil).Equal(types.MapValueMust(mcpToolObjectType, map[string]attr.Value{})) {
		t.Error("no tools must be an empty map, not null")
	}
}
