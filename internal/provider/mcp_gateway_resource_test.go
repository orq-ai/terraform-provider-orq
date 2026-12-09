package provider

import (
	"context"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/orq-ai/terraform-provider-orq/internal/client"
)

func TestMcpGatewayValidateConfig(t *testing.T) {
	ctx := context.Background()
	r := &mcpGatewayResource{}
	var sch resource.SchemaResponse
	r.Schema(ctx, resource.SchemaRequest{}, &sch)

	validate := func(m mcpGatewayResourceModel) bool {
		plan := planFor(t, r, m)
		var resp resource.ValidateConfigResponse
		r.ValidateConfig(ctx, resource.ValidateConfigRequest{
			Config: tfsdk.Config{Schema: sch.Schema, Raw: plan.Raw},
		}, &resp)
		return resp.Diagnostics.HasError()
	}

	link := func(id, alias string, mode string, toolIDs types.List) mcpServerLinkModel {
		return mcpServerLinkModel{
			McpServerID: types.StringValue(id),
			Alias:       types.StringValue(alias),
			Enabled:     types.BoolValue(true),
			ToolExposure: &mcpToolExposureModel{
				Mode:            types.StringValue(mode),
				ReadOnly:        types.BoolValue(false),
				ToolIDs:         toolIDs,
				ExcludedToolIDs: types.ListNull(types.StringType),
			},
		}
	}

	base := mcpGatewayResourceModel{
		Key:         types.StringValue("support"),
		DisplayName: types.StringValue("Support"),
		Mode:        types.StringValue(client.McpGatewayModeDirect),
		ToolNaming:  types.StringValue(client.McpToolNamingPrefixOnCollision),
		ServerLinks: []mcpServerLinkModel{
			link("srv_1", "docs", client.McpExposureModeAll, types.ListNull(types.StringType)),
		},
	}
	if validate(base) {
		t.Error("valid gateway config should pass")
	}

	// Duplicate server id rejected.
	dupServer := base
	dupServer.ServerLinks = []mcpServerLinkModel{
		link("srv_1", "a", client.McpExposureModeAll, types.ListNull(types.StringType)),
		link("srv_1", "b", client.McpExposureModeAll, types.ListNull(types.StringType)),
	}
	if !validate(dupServer) {
		t.Error("duplicate mcp_server_id should fail")
	}

	// Duplicate alias rejected.
	dupAlias := base
	dupAlias.ServerLinks = []mcpServerLinkModel{
		link("srv_1", "docs", client.McpExposureModeAll, types.ListNull(types.StringType)),
		link("srv_2", "docs", client.McpExposureModeAll, types.ListNull(types.StringType)),
	}
	if !validate(dupAlias) {
		t.Error("duplicate alias should fail")
	}

	// tool_ids with mode=ALL rejected.
	badExposure := base
	badExposure.ServerLinks = []mcpServerLinkModel{
		link("srv_1", "docs", client.McpExposureModeAll, stringList("tool_1")),
	}
	if !validate(badExposure) {
		t.Error("tool_ids with mode=ALL should fail")
	}
}

// A gateway that never had a website_url must not send one on update: the
// server rejects an explicit empty string as an invalid URI.
func TestMcpGatewayWebsiteURLPatch(t *testing.T) {
	want := func(v string) *string { return &v }
	cases := []struct {
		name           string
		planned, prior types.String
		want           *string
	}{
		{"never set", types.StringNull(), types.StringNull(), nil},
		{"never set, prior empty", types.StringNull(), types.StringValue(""), nil},
		{"set", types.StringValue("https://example.com"), types.StringNull(), want("https://example.com")},
		{"changed", types.StringValue("https://b.example.com"), types.StringValue("https://a.example.com"), want("https://b.example.com")},
		{"removed", types.StringNull(), types.StringValue("https://a.example.com"), want("")},
		{"unknown is not a removal", types.StringUnknown(), types.StringValue("https://a.example.com"), nil},
	}
	for _, tc := range cases {
		got := mcpGatewayWebsiteURLPatch(tc.planned, tc.prior)
		switch {
		case tc.want == nil && got != nil:
			t.Errorf("%s: got %q, want the field omitted", tc.name, *got)
		case tc.want != nil && got == nil:
			t.Errorf("%s: field omitted, want %q", tc.name, *tc.want)
		case tc.want != nil && *got != *tc.want:
			t.Errorf("%s: got %q, want %q", tc.name, *got, *tc.want)
		}
	}
}

// Removing website_url can be rejected for a reason that has nothing to do with
// it. The advice to keep a website must then stay out of the error.
func TestMcpGatewayUpdateErrorDetailHintsOnlyForWebsiteURL(t *testing.T) {
	empty, set := "", "https://example.com"
	rejectedRemoval := &client.Error{Code: client.CodeInvalid, Message: "validation error: website_url: value is empty, which is not a valid URI"}
	sharing := &client.Error{Code: client.CodeInvalid, Message: "gateway sharing must stay within the sharing of every linked server"}
	const hint = "Keep a website_url"

	for _, tc := range []struct {
		name       string
		err        error
		websiteURL *string
		wantHint   bool
	}{
		{"orq rejects the removal", rejectedRemoval, &empty, true},
		{"removal rejected for another reason", sharing, &empty, false},
		{"website_url rejected while setting it", rejectedRemoval, &set, false},
		{"website_url not part of the update", rejectedRemoval, nil, false},
		{"another kind of failure", &client.Error{Code: client.CodeUnavailable, Message: "website_url"}, &empty, false},
	} {
		detail := mcpGatewayUpdateErrorDetail(tc.err, tc.websiteURL)
		if strings.Contains(detail, hint) != tc.wantHint {
			t.Errorf("%s: hint present = %v, want %v\n%s", tc.name, !tc.wantHint, tc.wantHint, detail)
		}
		if !strings.Contains(detail, tc.err.Error()) {
			t.Errorf("%s: the detail must carry orq's own message, got %q", tc.name, detail)
		}
	}
}
