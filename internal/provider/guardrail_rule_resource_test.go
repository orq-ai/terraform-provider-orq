package provider

import (
	"context"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework-jsontypes/jsontypes"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/orq-ai/terraform-provider-orq/internal/client"
)

// fakeGuardrailRules records the create it receives and stores the rule
// workspace-wide, as orq does.
type fakeGuardrailRules struct {
	created *client.GuardrailRuleCreateInput
}

func (f *fakeGuardrailRules) List(context.Context, client.ListParams) (*client.GuardrailRulePage, error) {
	return &client.GuardrailRulePage{}, nil
}

func (f *fakeGuardrailRules) Get(context.Context, string) (*client.GuardrailRule, error) {
	return nil, &client.Error{Code: client.CodeNotFound}
}

func (f *fakeGuardrailRules) Create(_ context.Context, in client.GuardrailRuleCreateInput) (*client.GuardrailRule, error) {
	f.created = &in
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
	return rule, nil
}

func (f *fakeGuardrailRules) Update(context.Context, client.GuardrailRuleUpdateInput) (*client.GuardrailRule, error) {
	return nil, &client.Error{Code: client.CodeInternal}
}

func (f *fakeGuardrailRules) Delete(context.Context, string) error { return nil }

func guardrailRuleSchema(t *testing.T) schema.Schema {
	t.Helper()
	var sch resource.SchemaResponse
	NewGuardrailRuleResource().Schema(context.Background(), resource.SchemaRequest{}, &sch)
	if sch.Diagnostics.HasError() {
		t.Fatalf("schema errors: %v", sch.Diagnostics)
	}
	return sch.Schema
}

// guardrailRuleRaw builds a config or plan value for one PII rule.
func guardrailRuleRaw(t *testing.T, s schema.Schema, projectID, computed types.String) tftypes.Value {
	t.Helper()
	ctx := context.Background()
	state := tfsdk.State{Schema: s, Raw: tftypes.NewValue(s.Type().TerraformType(ctx), nil)}
	if diags := state.Set(ctx, &guardrailRuleResourceModel{
		ID:          computed,
		DisplayName: types.StringValue("pii"),
		Description: types.StringValue(""),
		Enabled:     types.BoolValue(true),
		ProjectID:   projectID,
		Guardrails: []guardrailRefModel{{
			ID:          types.StringValue("orq_pii_detection"),
			ExecuteOn:   types.StringValue("both"),
			SampleRate:  types.Float64Value(1),
			IsGuardrail: types.BoolValue(true),
			Options:     jsontypes.NewNormalizedNull(),
		}},
		CreatedAt: computed,
		UpdatedAt: computed,
	}); diags.HasError() {
		t.Fatalf("building value: %v", diags)
	}
	return state.Raw
}

// orq creates every guardrail rule workspace-wide and ignores project_id. An
// enabled rule would then run on every project's traffic, so a configured
// project must fail before any write. An unknown value counts as configured:
// resolving it at apply would mean creating the rule first.
func TestGuardrailRuleConfigRejectsProjectID(t *testing.T) {
	s := guardrailRuleSchema(t)
	validate := func(projectID types.String) resource.ValidateConfigResponse {
		var resp resource.ValidateConfigResponse
		(&guardrailRuleResource{}).ValidateConfig(context.Background(), resource.ValidateConfigRequest{
			Config: tfsdk.Config{Schema: s, Raw: guardrailRuleRaw(t, s, projectID, types.StringNull())},
		}, &resp)
		return resp
	}
	for name, v := range map[string]types.String{
		"known":   types.StringValue("proj_1"),
		"unknown": types.StringUnknown(),
	} {
		if resp := validate(v); !resp.Diagnostics.HasError() {
			t.Errorf("%s project_id was accepted", name)
		}
	}
	if resp := validate(types.StringNull()); resp.Diagnostics.HasError() {
		t.Errorf("a rule without project_id must validate: %v", resp.Diagnostics)
	}
}

// project_id is computed, so a create plans it as unknown. It must not reach
// the API, and state must take what the server reports.
func TestGuardrailRuleCreateNeverSendsProjectID(t *testing.T) {
	s := guardrailRuleSchema(t)
	ctx := context.Background()
	api := &fakeGuardrailRules{}
	plan := tfsdk.Plan{Schema: s, Raw: guardrailRuleRaw(t, s, types.StringUnknown(), types.StringUnknown())}
	resp := resource.CreateResponse{State: tfsdk.State{Schema: s, Raw: tftypes.NewValue(s.Type().TerraformType(ctx), nil)}}

	(&guardrailRuleResource{rules: api}).Create(ctx, resource.CreateRequest{Plan: plan}, &resp)

	if resp.Diagnostics.HasError() {
		t.Fatalf("Create: %v", resp.Diagnostics)
	}
	if api.created == nil || api.created.ProjectID != nil {
		t.Fatalf("create input carried a project_id: %+v", api.created)
	}
	var got guardrailRuleResourceModel
	if diags := resp.State.Get(ctx, &got); diags.HasError() {
		t.Fatalf("reading state: %v", diags)
	}
	if !got.ProjectID.IsNull() {
		t.Errorf("project_id = %v, want null for a workspace-wide rule", got.ProjectID)
	}
}

// State reports the scope the server holds, never the one that was asked for.
func TestGuardrailRuleApplyReportsServerProjectID(t *testing.T) {
	r := &guardrailRuleResource{}

	wide := guardrailRuleResourceModel{ProjectID: types.StringValue("proj_1")}
	r.apply(&client.GuardrailRule{ID: "grl_1"}, &wide)
	if !wide.ProjectID.IsNull() {
		t.Errorf("project_id = %v, want null when the server reports none", wide.ProjectID)
	}

	scoped := guardrailRuleResourceModel{ProjectID: types.StringNull()}
	r.apply(&client.GuardrailRule{ID: "grl_1", ProjectID: "proj_1"}, &scoped)
	if scoped.ProjectID.ValueString() != "proj_1" {
		t.Errorf("project_id = %q, want the server's proj_1", scoped.ProjectID.ValueString())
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
