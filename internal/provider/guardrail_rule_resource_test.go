package provider

import (
	"context"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework-jsontypes/jsontypes"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/orq-ai/terraform-provider-orq/internal/client"
)

// fakeGuardrailRules ignores a create's project_id unless echoProjectID is set,
// the way orq versions with workspace-wide rules only do.
type fakeGuardrailRules struct {
	echoProjectID bool
	deleted       []string
	deleteErr     error
}

func (f *fakeGuardrailRules) List(context.Context, client.ListParams) (*client.GuardrailRulePage, error) {
	return &client.GuardrailRulePage{}, nil
}

func (f *fakeGuardrailRules) Get(context.Context, string) (*client.GuardrailRule, error) {
	return nil, &client.Error{Code: client.CodeNotFound}
}

func (f *fakeGuardrailRules) Create(_ context.Context, in client.GuardrailRuleCreateInput) (*client.GuardrailRule, error) {
	rule := &client.GuardrailRule{
		ID:          "grl_1",
		DisplayName: in.DisplayName,
		Guardrails:  in.Guardrails,
		CreatedAt:   "2026-01-01T00:00:00Z",
		UpdatedAt:   "2026-01-01T00:00:00Z",
	}
	if in.Enabled != nil {
		rule.Enabled = *in.Enabled
	}
	if f.echoProjectID && in.ProjectID != nil {
		rule.ProjectID = *in.ProjectID
	}
	return rule, nil
}

func (f *fakeGuardrailRules) Update(context.Context, client.GuardrailRuleUpdateInput) (*client.GuardrailRule, error) {
	return nil, &client.Error{Code: client.CodeInternal}
}

func (f *fakeGuardrailRules) Delete(_ context.Context, id string) error {
	f.deleted = append(f.deleted, id)
	return f.deleteErr
}

func guardrailRuleCreateResponse(t *testing.T, api client.GuardrailRulesAPI, projectID string) resource.CreateResponse {
	t.Helper()
	ctx := context.Background()
	var sch resource.SchemaResponse
	NewGuardrailRuleResource().Schema(ctx, resource.SchemaRequest{}, &sch)
	if sch.Diagnostics.HasError() {
		t.Fatalf("schema errors: %v", sch.Diagnostics)
	}
	s := sch.Schema
	empty := tftypes.NewValue(s.Type().TerraformType(ctx), nil)

	plan := tfsdk.Plan{Schema: s, Raw: empty}
	if diags := plan.Set(ctx, &guardrailRuleResourceModel{
		ID:          types.StringUnknown(),
		DisplayName: types.StringValue("pii"),
		Description: types.StringValue(""),
		Enabled:     types.BoolValue(true),
		ProjectID:   types.StringValue(projectID),
		Guardrails: []guardrailRefModel{{
			ID:          types.StringValue("orq_pii_detection"),
			ExecuteOn:   types.StringValue("both"),
			SampleRate:  types.Float64Value(1),
			IsGuardrail: types.BoolValue(true),
			Options:     jsontypes.NewNormalizedNull(),
		}},
		CreatedAt: types.StringUnknown(),
		UpdatedAt: types.StringUnknown(),
	}); diags.HasError() {
		t.Fatalf("building plan: %v", diags)
	}

	resp := resource.CreateResponse{State: tfsdk.State{Schema: s, Raw: empty}}
	(&guardrailRuleResource{rules: api}).Create(ctx, resource.CreateRequest{Plan: plan}, &resp)
	return resp
}

// A server that ignores project_id creates the rule workspace-wide. An enabled
// guardrail rule would then run on every project's traffic while state claimed
// it was scoped, so the create must fail and delete the rule again.
func TestGuardrailRuleCreateRejectsIgnoredProjectID(t *testing.T) {
	api := &fakeGuardrailRules{}
	resp := guardrailRuleCreateResponse(t, api, "proj_1")

	if !resp.Diagnostics.HasError() {
		t.Fatal("create succeeded although the server ignored project_id")
	}
	if len(api.deleted) != 1 || api.deleted[0] != "grl_1" {
		t.Errorf("the workspace-wide rule must be deleted again, deleted = %v", api.deleted)
	}
	if !resp.State.Raw.IsNull() {
		t.Errorf("a deleted rule must not be saved to state: %v", resp.State.Raw)
	}
}

// When the rule cannot be deleted again it stays in state, with the project_id
// the server reports, so that the next apply or destroy removes it.
func TestGuardrailRuleCreateKeepsUndeletableUnscopedRuleInState(t *testing.T) {
	api := &fakeGuardrailRules{deleteErr: &client.Error{Code: client.CodeInternal, Message: "boom"}}
	resp := guardrailRuleCreateResponse(t, api, "proj_1")

	if !resp.Diagnostics.HasError() {
		t.Fatal("create succeeded although the server ignored project_id")
	}
	var got guardrailRuleResourceModel
	if diags := resp.State.Get(context.Background(), &got); diags.HasError() {
		t.Fatalf("reading state: %v", diags)
	}
	if got.ID.ValueString() != "grl_1" || !got.ProjectID.IsNull() {
		t.Errorf("state = id %q project_id %v, want id grl_1 and a null project_id", got.ID.ValueString(), got.ProjectID)
	}
}

func TestGuardrailRuleCreateKeepsHonoredProjectID(t *testing.T) {
	api := &fakeGuardrailRules{echoProjectID: true}
	resp := guardrailRuleCreateResponse(t, api, "proj_1")

	if resp.Diagnostics.HasError() {
		t.Fatalf("Create: %v", resp.Diagnostics)
	}
	if len(api.deleted) != 0 {
		t.Errorf("a correctly scoped rule must not be deleted, deleted = %v", api.deleted)
	}
	var got guardrailRuleResourceModel
	if diags := resp.State.Get(context.Background(), &got); diags.HasError() {
		t.Fatalf("reading state: %v", diags)
	}
	if got.ProjectID.ValueString() != "proj_1" {
		t.Errorf("project_id = %q, want proj_1", got.ProjectID.ValueString())
	}
}

func TestGuardrailApplyPreservesPlannedEmptyOptions(t *testing.T) {
	r := &guardrailRuleResource{}
	m := guardrailRuleResourceModel{
		Guardrails: []guardrailRefModel{{
			ID:        types.StringValue("01EVAL"),
			ExecuteOn: types.StringValue("output"),
			Options:   jsontypes.NewNormalizedValue("{}"),
		}},
	}
	r.apply(&client.GuardrailRule{
		Guardrails: []client.GuardrailRef{{ID: "01EVAL", ExecuteOn: "output"}},
	}, &m)
	if got := m.Guardrails[0].Options; got.IsNull() || got.ValueString() != "{}" {
		t.Fatalf("planned empty options not preserved: %v", got)
	}

	// A ref the plan never gave options for stays null.
	m2 := guardrailRuleResourceModel{
		Guardrails: []guardrailRefModel{{
			ID:        types.StringValue("01EVAL"),
			ExecuteOn: types.StringValue("output"),
			Options:   jsontypes.NewNormalizedNull(),
		}},
	}
	r.apply(&client.GuardrailRule{
		Guardrails: []client.GuardrailRef{{ID: "01EVAL", ExecuteOn: "output"}},
	}, &m2)
	if !m2.Guardrails[0].Options.IsNull() {
		t.Fatalf("null options should stay null, got %v", m2.Guardrails[0].Options)
	}

	// Two references to the same guardrail and phase must not share a planned
	// value: only the element that asked for "{}" keeps it.
	dup := guardrailRuleResourceModel{
		Guardrails: []guardrailRefModel{
			{ID: types.StringValue("01EVAL"), ExecuteOn: types.StringValue("input"), Options: jsontypes.NewNormalizedValue("{}")},
			{ID: types.StringValue("01EVAL"), ExecuteOn: types.StringValue("input"), Options: jsontypes.NewNormalizedNull()},
		},
	}
	r.apply(&client.GuardrailRule{
		Guardrails: []client.GuardrailRef{
			{ID: "01EVAL", ExecuteOn: "input"},
			{ID: "01EVAL", ExecuteOn: "input"},
		},
	}, &dup)
	if got := dup.Guardrails[0].Options; got.ValueString() != "{}" {
		t.Errorf("the ref that planned {} must keep it, got %v", got)
	}
	if got := dup.Guardrails[1].Options; !got.IsNull() {
		t.Errorf("a duplicate ref without options must stay null, got %v", got)
	}

	// Non-empty server options always win over the planned value.
	m3 := guardrailRuleResourceModel{
		Guardrails: []guardrailRefModel{{
			ID:        types.StringValue("01EVAL"),
			ExecuteOn: types.StringValue("output"),
			Options:   jsontypes.NewNormalizedValue("{}"),
		}},
	}
	r.apply(&client.GuardrailRule{
		Guardrails: []client.GuardrailRef{{
			ID: "01EVAL", ExecuteOn: "output",
			Options: map[string]any{"threshold": 0.5},
		}},
	}, &m3)
	if m3.Guardrails[0].Options.ValueString() != `{"threshold":0.5}` {
		t.Fatalf("server options should win: %v", m3.Guardrails[0].Options)
	}
}

// Same empty-vs-absent hazard as project.description and evaluator.description.
func TestGuardrailApplyPreservesEmptyDescription(t *testing.T) {
	r := &guardrailRuleResource{}
	stored := &client.GuardrailRule{ID: "g1", DisplayName: "pii"}

	kept := guardrailRuleResourceModel{Description: types.StringValue("")}
	r.apply(stored, &kept)
	if kept.Description.IsNull() {
		t.Error("a configured empty description must survive the refresh")
	}

	omitted := guardrailRuleResourceModel{Description: types.StringNull()}
	r.apply(stored, &omitted)
	if !omitted.Description.IsNull() {
		t.Error("an omitted description must stay null")
	}
}
