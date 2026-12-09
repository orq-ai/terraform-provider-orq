package provider

import (
	"context"
	"reflect"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// everyAttribute builds a value of the resource's object type in which every
// attribute and block holds what fill returns for its type.
func everyAttribute(ctx context.Context, s schema.Schema, fill func(tftypes.Type) tftypes.Value) tftypes.Value {
	objType := s.Type().TerraformType(ctx).(tftypes.Object)
	attrs := make(map[string]tftypes.Value, len(objType.AttributeTypes))
	for name, typ := range objType.AttributeTypes {
		attrs[name] = fill(typ)
	}
	return tftypes.NewValue(objType, attrs)
}

func unknownOf(t tftypes.Type) tftypes.Value { return tftypes.NewValue(t, tftypes.UnknownValue) }
func nullOf(t tftypes.Type) tftypes.Value    { return tftypes.NewValue(t, nil) }

// refusedWhenSet lists attributes a resource rejects as soon as they are
// configured, unknown or not. They stay null in the all-unknown configuration.
var refusedWhenSet = map[string]string{
	"guardrailRuleResource": "project_id",
	"routingRuleResource":   "project_id",
}

func unknownConfig(ctx context.Context, s schema.Schema, resourceName string) tftypes.Value {
	v := everyAttribute(ctx, s, unknownOf)
	refused, ok := refusedWhenSet[resourceName]
	if !ok {
		return v
	}
	attrs := map[string]tftypes.Value{}
	if err := v.As(&attrs); err != nil {
		panic(err)
	}
	attrs[refused] = nullOf(attrs[refused].Type())
	return tftypes.NewValue(v.Type(), attrs)
}

// A nested attribute or block fed from a variable, a module input or another
// resource is unknown while Terraform validates and plans. The models hold
// those as Go slices and structs, which cannot represent an unknown, so
// decoding them used to fail with "Value Conversion Error" and the resource
// could not be used in a module at all. Every registered resource must accept a
// configuration in which nothing is known yet, at validate and at plan.
func TestEveryResourceAcceptsAnUnknownConfig(t *testing.T) {
	ctx := context.Background()
	resources := New("test")().Resources(ctx)
	if len(resources) == 0 {
		t.Fatal("no resources registered")
	}
	for _, f := range resources {
		r := f()
		name := reflect.TypeOf(r).Elem().Name()
		var sch resource.SchemaResponse
		r.Schema(ctx, resource.SchemaRequest{}, &sch)
		if sch.Diagnostics.HasError() {
			t.Fatalf("%s: schema errors: %v", name, sch.Diagnostics)
		}
		unknown := unknownConfig(ctx, sch.Schema, name)

		if v, ok := r.(resource.ResourceWithValidateConfig); ok {
			t.Run(name+".ValidateConfig", func(t *testing.T) {
				var resp resource.ValidateConfigResponse
				v.ValidateConfig(ctx, resource.ValidateConfigRequest{
					Config: tfsdk.Config{Schema: sch.Schema, Raw: unknown},
				}, &resp)
				if resp.Diagnostics.HasError() {
					t.Errorf("an unknown configuration must validate: %v", resp.Diagnostics)
				}
			})
		}
		if m, ok := r.(resource.ResourceWithModifyPlan); ok {
			t.Run(name+".ModifyPlan", func(t *testing.T) {
				resp := resource.ModifyPlanResponse{Plan: tfsdk.Plan{Schema: sch.Schema, Raw: unknown}}
				m.ModifyPlan(ctx, resource.ModifyPlanRequest{
					Config: tfsdk.Config{Schema: sch.Schema, Raw: unknown},
					Plan:   tfsdk.Plan{Schema: sch.Schema, Raw: unknown},
					State:  tfsdk.State{Schema: sch.Schema, Raw: everyAttribute(ctx, sch.Schema, nullOf)},
				}, &resp)
				if resp.Diagnostics.HasError() {
					t.Errorf("an unknown plan must be accepted: %v", resp.Diagnostics)
				}
			})
		}
	}
}

// A decode that fails while everything is known is a real error and must not be
// hidden by the allowance for unknown values.
func TestDecodeKnownKeepsRealErrors(t *testing.T) {
	ctx := context.Background()
	var sch resource.SchemaResponse
	NewBudgetResource().Schema(ctx, resource.SchemaRequest{}, &sch)
	known := everyAttribute(ctx, sch.Schema, nullOf)
	cfg := tfsdk.Config{Schema: sch.Schema, Raw: known}

	var wrongShape struct {
		Missing string `tfsdk:"not_an_attribute"`
	}
	ok, diags := decodeKnown(ctx, cfg.Get, cfg.Raw, &wrongShape)
	if ok || !diags.HasError() {
		t.Errorf("a failed decode of a known configuration must report its error: ok=%v diags=%v", ok, diags)
	}

	var model budgetResourceModel
	if ok, diags = decodeKnown(ctx, cfg.Get, cfg.Raw, &model); !ok || diags.HasError() {
		t.Errorf("a known configuration must decode: ok=%v diags=%v", ok, diags)
	}

	unknown := tfsdk.Config{Schema: sch.Schema, Raw: everyAttribute(ctx, sch.Schema, unknownOf)}
	if ok, diags = decodeKnown(ctx, unknown.Get, unknown.Raw, &model); ok || diags.HasError() {
		t.Errorf("an unknown nested value must defer the check without an error: ok=%v diags=%v", ok, diags)
	}
}
