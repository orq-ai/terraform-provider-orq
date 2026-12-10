package provider

import (
	"context"
	"fmt"
	"net/url"
	"reflect"
	"regexp"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/orq-ai/terraform-provider-orq/internal/client"
)

var (
	_ resource.Resource                   = &mcpServerResource{}
	_ resource.ResourceWithConfigure      = &mcpServerResource{}
	_ resource.ResourceWithValidateConfig = &mcpServerResource{}
	_ resource.ResourceWithModifyPlan     = &mcpServerResource{}
	_ resource.ResourceWithImportState    = &mcpServerResource{}
)

var mcpKeyValidators = []validator.String{
	stringvalidator.LengthBetween(1, 64),
	stringvalidator.RegexMatches(regexp.MustCompile(`^[a-z0-9_-]+$`), "must contain only lowercase letters, digits, hyphens and underscores"),
}

func NewMcpServerResource() resource.Resource { return &mcpServerResource{} }

type mcpServerResource struct {
	servers client.McpServersAPI
}

type mcpServerResourceModel struct {
	ID                  types.String          `tfsdk:"id"`
	Key                 types.String          `tfsdk:"key"`
	DisplayName         types.String          `tfsdk:"display_name"`
	Description         types.String          `tfsdk:"description"`
	Upstream            *mcpUpstreamModel     `tfsdk:"upstream"`
	Auth                *mcpAuthModel         `tfsdk:"auth"`
	DefaultToolExposure *mcpToolExposureModel `tfsdk:"default_tool_exposure"`
	OpenAPI             *mcpOpenAPIModel      `tfsdk:"openapi"`
	Sharing             *mcpSharingModel      `tfsdk:"sharing"`
	SyncTriggers        types.Map             `tfsdk:"sync_triggers"`
	Tools               types.Map             `tfsdk:"tools"`
	LastSyncedAt        types.String          `tfsdk:"last_synced_at"`
	CreatedAt           types.String          `tfsdk:"created_at"`
	UpdatedAt           types.String          `tfsdk:"updated_at"`
}

var mcpToolObjectType = types.ObjectType{AttrTypes: map[string]attr.Type{
	"id":        types.StringType,
	"status":    types.StringType,
	"read_only": types.BoolType,
}}

type mcpUpstreamModel struct {
	Type types.String `tfsdk:"type"`
	URL  types.String `tfsdk:"url"`
}

type mcpAuthModel struct {
	Type          types.String   `tfsdk:"type"`
	StaticHeaders types.Map      `tfsdk:"static_headers"`
	OAuth         *mcpOAuthModel `tfsdk:"oauth"`
}

type mcpOAuthModel struct {
	ClientID     types.String `tfsdk:"client_id"`
	ClientSecret types.String `tfsdk:"client_secret"`
	TokenURL     types.String `tfsdk:"token_url"`
	Scopes       types.List   `tfsdk:"scopes"`
	Issuer       types.String `tfsdk:"issuer"`
	Resource     types.String `tfsdk:"resource"`
}

type mcpOpenAPIModel struct {
	DocumentURL types.String `tfsdk:"document_url"`
	Document    types.String `tfsdk:"document"`
	Operations  types.List   `tfsdk:"operations"`
}

func (r *mcpServerResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_mcp_server"
}

func (r *mcpServerResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "An upstream MCP server registered in the workspace.\n\n" +
			"The provider syncs the server's tools when it creates the server and again whenever `upstream`, " +
			"`auth`, `openapi` or `sync_triggers` changes, so a gateway can link the server in the same apply. " +
			"The apply fails when the sync fails, because orq keeps the tools of a server whose last sync failed " +
			"out of every gateway, and the next apply syncs again. The synced tools are in `tools`.\n\n" +
			"The provider cannot sync an `HTTP` or `SSE` server whose `auth.type` is `PER_USER_OAUTH` or " +
			"`ENTERPRISE_MANAGED`, or one that uses `{{variable}}` placeholders: the sync needs a user's " +
			"connection or values the provider does not have. It warns and leaves the tools as they are; sync " +
			"such a server in orq. An `OPENAPI` server is not affected, because orq compiles its tools from the " +
			"document.\n\n" +
			"Changing `upstream` or `auth` makes orq dial the upstream and rejects the update when it is unreachable.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "MCP server ID assigned by orq.",
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"key": schema.StringAttribute{
				Required: true,
				MarkdownDescription: "Lowercase slug (letters, digits, hyphens, underscores; max 64), unique per " +
					"workspace. Prefixes this server's tool names in gateways. Immutable: changing it forces replacement.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
				Validators:    mcpKeyValidators,
			},
			"display_name": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "Human-readable name.",
				Validators:          []validator.String{stringvalidator.LengthAtLeast(1)},
			},
			"description": schema.StringAttribute{
				Optional:            true,
				MarkdownDescription: "Free-form note about what this server is for.",
			},
			"upstream": schema.SingleNestedAttribute{
				Required:            true,
				MarkdownDescription: "How orq dials the upstream server.",
				Attributes: map[string]schema.Attribute{
					"type": schema.StringAttribute{
						Required: true,
						MarkdownDescription: "Transport: `HTTP`, `SSE` or `OPENAPI` (tools are the operations of an " +
							"OpenAPI document and `url` is the API base URL). Switching to or from `OPENAPI` forces replacement.",
						Validators: []validator.String{stringvalidator.OneOf(
							client.McpConnectionTypeHTTP, client.McpConnectionTypeSSE, client.McpConnectionTypeOpenAPI,
						)},
						PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplaceIf(
							crossesOpenAPIConnectionType,
							"Switching to or from OPENAPI forces replacement.",
							"Switching to or from `OPENAPI` forces replacement.",
						)},
					},
					"url": schema.StringAttribute{
						Required:            true,
						MarkdownDescription: "Upstream endpoint (http or https).",
					},
				},
			},
			"auth": schema.SingleNestedAttribute{
				Required:            true,
				MarkdownDescription: "Credentials orq sends upstream. Use `type = \"NONE\"` for public servers.",
				Attributes: map[string]schema.Attribute{
					"type": schema.StringAttribute{
						Required: true,
						MarkdownDescription: "`NONE`, `STATIC_HEADERS`, `OAUTH_CLIENT_CREDENTIALS`, `PER_USER_OAUTH` or " +
							"`ENTERPRISE_MANAGED` (requires Cross App Access on the workspace's SSO configuration).",
						Validators: []validator.String{stringvalidator.OneOf(
							client.McpAuthTypeNone, client.McpAuthTypeStaticHeaders, client.McpAuthTypeOAuthClientCredentials,
							client.McpAuthTypePerUserOAuth, client.McpAuthTypeEnterpriseManaged,
						)},
					},
					"static_headers": schema.MapAttribute{
						Optional:    true,
						Sensitive:   true,
						ElementType: types.StringType,
						MarkdownDescription: "Headers sent upstream on every request, by header name; required when " +
							"`type` is `STATIC_HEADERS`. Write-only: orq never returns the values, so the provider " +
							"keeps the configured ones in state and cannot detect out-of-band changes.",
					},
					"oauth": schema.SingleNestedAttribute{
						Optional:            true,
						MarkdownDescription: "OAuth client presented to the upstream authorization server, for the OAuth auth types.",
						Attributes: map[string]schema.Attribute{
							"client_id": schema.StringAttribute{
								Optional:            true,
								MarkdownDescription: "OAuth client identifier.",
							},
							"client_secret": schema.StringAttribute{
								Optional:  true,
								Sensitive: true,
								MarkdownDescription: "OAuth client secret. Write-only: orq never returns it, so the " +
									"provider keeps the configured value in state.",
							},
							"token_url": schema.StringAttribute{
								Optional:            true,
								MarkdownDescription: "Token endpoint; only for `OAUTH_CLIENT_CREDENTIALS`.",
							},
							"scopes": schema.ListAttribute{
								Optional:            true,
								ElementType:         types.StringType,
								MarkdownDescription: "Scopes requested when minting upstream access tokens.",
							},
							"issuer": schema.StringAttribute{
								Optional:            true,
								MarkdownDescription: "Exact authorization-server issuer; pins discovery for `PER_USER_OAUTH` and `ENTERPRISE_MANAGED`.",
							},
							"resource": schema.StringAttribute{
								Optional:            true,
								MarkdownDescription: "Protected resource identifier. Omitted uses the upstream URL.",
							},
						},
					},
				},
			},
			"default_tool_exposure": schema.SingleNestedAttribute{
				Required:            true,
				MarkdownDescription: "Fallback exposure used by any gateway link that does not set its own.",
				Attributes:          mcpToolExposureAttributes(),
			},
			"openapi": schema.SingleNestedAttribute{
				Optional: true,
				MarkdownDescription: "Source of the tools of an `OPENAPI` server; set `document` or `document_url`. " +
					"Changing it recompiles the tools.",
				Attributes: map[string]schema.Attribute{
					"document_url": schema.StringAttribute{
						Optional:            true,
						MarkdownDescription: "URL the OpenAPI document is fetched from.",
					},
					"document": schema.StringAttribute{
						Optional: true,
						MarkdownDescription: "OpenAPI 3.x document as JSON or YAML. Write-only: orq compiles it and " +
							"never returns it, so the provider keeps the configured value in state.",
					},
					"operations": schema.ListAttribute{
						Optional:            true,
						ElementType:         types.StringType,
						MarkdownDescription: "Tool names of the operations to expose. Omitted exposes every operation.",
					},
				},
			},
			"sharing": mcpSharingAttribute("server"),
			"sync_triggers": schema.MapAttribute{
				Optional:    true,
				ElementType: types.StringType,
				MarkdownDescription: "Arbitrary values that make the provider sync the server's tools again when " +
					"any of them changes, for example the version of the upstream deployment. The values " +
					"themselves are not sent to orq.",
			},
			"tools": schema.MapAttribute{
				Computed:    true,
				ElementType: mcpToolObjectType,
				MarkdownDescription: "The server's tools as of the last sync, by tool name. Each has the `id` a " +
					"gateway link's `tool_ids` takes (`orq_mcp_server.docs.tools[\"search\"].id`), a `status` of " +
					"`ACTIVE` or `MISSING` (no longer found upstream) and `read_only`, the upstream's own claim " +
					"that the tool does not modify state. orq keeps a tool's id across syncs; a tool renamed " +
					"upstream gets a new one.",
			},
			"last_synced_at": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Time of the last sync attempt (RFC 3339). Null for a server never synced.",
			},
			"created_at": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Creation time (RFC 3339).",
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"updated_at": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Last update time (RFC 3339).",
			},
		},
	}
}

func crossesOpenAPIConnectionType(_ context.Context, req planmodifier.StringRequest, resp *stringplanmodifier.RequiresReplaceIfFuncResponse) {
	wasOpenAPI := req.StateValue.ValueString() == client.McpConnectionTypeOpenAPI
	willBeOpenAPI := req.PlanValue.ValueString() == client.McpConnectionTypeOpenAPI
	resp.RequiresReplace = wasOpenAPI != willBeOpenAPI
}

func validateMcpServerConfig(m mcpServerResourceModel) diag.Diagnostics {
	var diags diag.Diagnostics
	var upstreamType string
	if m.Upstream != nil {
		if !m.Upstream.Type.IsNull() && !m.Upstream.Type.IsUnknown() {
			upstreamType = m.Upstream.Type.ValueString()
		}
		if !m.Upstream.URL.IsNull() && !m.Upstream.URL.IsUnknown() {
			u, err := url.Parse(m.Upstream.URL.ValueString())
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				diags.AddAttributeError(path.Root("upstream").AtName("url"), "Invalid upstream URL",
					"upstream.url must be an absolute http or https URL.")
			}
		}
	}

	switch upstreamType {
	case client.McpConnectionTypeOpenAPI:
		if m.OpenAPI == nil {
			diags.AddAttributeError(path.Root("openapi"), "Missing openapi block",
				"openapi is required when upstream.type is \"OPENAPI\".")
		}
	case client.McpConnectionTypeHTTP, client.McpConnectionTypeSSE:
		if m.OpenAPI != nil {
			diags.AddAttributeError(path.Root("openapi"), "Unexpected openapi block",
				"openapi is only valid when upstream.type is \"OPENAPI\".")
		}
	}

	if m.OpenAPI != nil {
		docKnown := !m.OpenAPI.Document.IsUnknown()
		urlKnown := !m.OpenAPI.DocumentURL.IsUnknown()
		if docKnown && urlKnown {
			hasDoc := !m.OpenAPI.Document.IsNull() && m.OpenAPI.Document.ValueString() != ""
			hasURL := !m.OpenAPI.DocumentURL.IsNull() && m.OpenAPI.DocumentURL.ValueString() != ""
			if hasDoc == hasURL {
				diags.AddAttributeError(path.Root("openapi"), "Invalid openapi source",
					"Set exactly one of openapi.document or openapi.document_url.")
			}
		}
	}

	if m.Auth != nil && !m.Auth.Type.IsNull() && !m.Auth.Type.IsUnknown() {
		authType := m.Auth.Type.ValueString()
		hasHeaders := !m.Auth.StaticHeaders.IsNull() && !m.Auth.StaticHeaders.IsUnknown() && len(m.Auth.StaticHeaders.Elements()) > 0
		if upstreamType == client.McpConnectionTypeOpenAPI &&
			(authType == client.McpAuthTypePerUserOAuth || authType == client.McpAuthTypeEnterpriseManaged) {
			diags.AddAttributeError(path.Root("auth").AtName("type"), "Unsupported auth type for OPENAPI",
				fmt.Sprintf("auth.type %q is not supported when upstream.type is \"OPENAPI\".", authType))
		}
		switch authType {
		case client.McpAuthTypeNone:
			if hasHeaders {
				diags.AddAttributeError(path.Root("auth").AtName("static_headers"), "Unexpected static_headers",
					"static_headers must be omitted when auth.type is \"NONE\".")
			}
			if m.Auth.OAuth != nil {
				diags.AddAttributeError(path.Root("auth").AtName("oauth"), "Unexpected oauth block",
					"oauth must be omitted when auth.type is \"NONE\".")
			}
		case client.McpAuthTypeStaticHeaders:
			if !m.Auth.StaticHeaders.IsUnknown() && !hasHeaders {
				diags.AddAttributeError(path.Root("auth").AtName("static_headers"), "Missing static_headers",
					"static_headers must contain at least one header when auth.type is \"STATIC_HEADERS\".")
			}
			if m.Auth.OAuth != nil {
				diags.AddAttributeError(path.Root("auth").AtName("oauth"), "Unexpected oauth block",
					"oauth must be omitted when auth.type is \"STATIC_HEADERS\".")
			}
		case client.McpAuthTypeOAuthClientCredentials, client.McpAuthTypePerUserOAuth, client.McpAuthTypeEnterpriseManaged:
			if hasHeaders {
				diags.AddAttributeError(path.Root("auth").AtName("static_headers"), "Unexpected static_headers",
					fmt.Sprintf("static_headers must be omitted when auth.type is %q.", authType))
			}
		}
	}

	diags.Append(validateMcpToolExposure(m.DefaultToolExposure, path.Root("default_tool_exposure"))...)
	return diags
}

func (r *mcpServerResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var cfg mcpServerResourceModel
	ok, diags := decodeKnown(ctx, req.Config.Get, req.Config.Raw, &cfg)
	resp.Diagnostics.Append(diags...)
	if !ok {
		return
	}
	resp.Diagnostics.Append(validateMcpServerConfig(cfg)...)
}

func (r *mcpServerResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	c, ok := req.ProviderData.(*client.Client)
	if !ok {
		resp.Diagnostics.AddError("Unexpected provider data type",
			fmt.Sprintf("Expected *client.Client, got %T. This is a provider bug.", req.ProviderData))
		return
	}
	r.servers = c.McpServers()
}

func (u *mcpUpstreamModel) toClient() client.McpConnection {
	return client.McpConnection{Type: u.Type.ValueString(), URL: u.URL.ValueString()}
}

func (a *mcpAuthModel) toClient(ctx context.Context) (client.McpAuth, diag.Diagnostics) {
	headers, diags := stringMap(ctx, a.StaticHeaders)
	out := client.McpAuth{Type: a.Type.ValueString(), StaticHeaders: headers}
	if a.OAuth == nil {
		return out, diags
	}
	scopes, scopeDiags := stringSlice(ctx, a.OAuth.Scopes)
	diags.Append(scopeDiags...)
	out.OAuth = &client.McpOAuth{
		ClientID:     a.OAuth.ClientID.ValueString(),
		ClientSecret: a.OAuth.ClientSecret.ValueString(),
		TokenURL:     a.OAuth.TokenURL.ValueString(),
		Scopes:       scopes,
		Issuer:       a.OAuth.Issuer.ValueString(),
		Resource:     a.OAuth.Resource.ValueString(),
	}
	return out, diags
}

func (o *mcpOpenAPIModel) toClient(ctx context.Context) (*client.McpOpenAPI, diag.Diagnostics) {
	if o == nil {
		return nil, nil
	}
	operations, diags := stringSlice(ctx, o.Operations)
	return &client.McpOpenAPI{
		Document:    o.Document.ValueString(),
		DocumentURL: o.DocumentURL.ValueString(),
		Operations:  operations,
	}, diags
}

type mcpServerWrite struct {
	connection client.McpConnection
	auth       client.McpAuth
	exposure   client.McpToolExposure
	openAPI    *client.McpOpenAPI
	sharing    *client.McpSharing
}

func (m *mcpServerResourceModel) toWrite(ctx context.Context) (mcpServerWrite, diag.Diagnostics) {
	var diags diag.Diagnostics
	var partial diag.Diagnostics
	write := mcpServerWrite{connection: m.Upstream.toClient()}
	write.auth, partial = m.Auth.toClient(ctx)
	diags.Append(partial...)
	write.exposure, partial = m.DefaultToolExposure.toClient(ctx)
	diags.Append(partial...)
	write.openAPI, partial = m.OpenAPI.toClient(ctx)
	diags.Append(partial...)
	write.sharing, partial = m.Sharing.toClient(ctx)
	diags.Append(partial...)
	return write, diags
}

func reconcileStaticHeaders(prior types.Map, serverNames []string) types.Map {
	if len(serverNames) == 0 {
		if prior.IsNull() || prior.IsUnknown() {
			return types.MapNull(types.StringType)
		}
		return types.MapValueMust(types.StringType, nil)
	}
	held := make(map[string]string, len(serverNames))
	matched := make(map[string]bool, len(serverNames))
	for _, name := range serverNames {
		held[strings.ToLower(name)] = name
	}
	headers := make(map[string]attr.Value, len(serverNames))
	if !prior.IsNull() && !prior.IsUnknown() {
		for name, value := range prior.Elements() {
			lower := strings.ToLower(name)
			if _, ok := held[lower]; ok {
				headers[name] = value
				matched[lower] = true
			}
		}
	}
	for lower, serverName := range held {
		if !matched[lower] {
			headers[serverName] = types.StringValue("")
		}
	}
	return types.MapValueMust(types.StringType, headers)
}

func mcpAuthModelFromClient(prior *mcpAuthModel, auth client.McpAuth) *mcpAuthModel {
	if prior == nil {
		prior = &mcpAuthModel{StaticHeaders: types.MapNull(types.StringType)}
	}
	staticHeaders := types.MapNull(types.StringType)
	if auth.Type == client.McpAuthTypeStaticHeaders {
		staticHeaders = reconcileStaticHeaders(prior.StaticHeaders, auth.StaticHeaderNames)
	}
	out := &mcpAuthModel{Type: types.StringValue(auth.Type), StaticHeaders: staticHeaders}
	if auth.OAuth == nil {
		return out
	}
	priorOAuth := prior.OAuth
	if priorOAuth == nil {
		priorOAuth = &mcpOAuthModel{Scopes: types.ListNull(types.StringType)}
	}
	out.OAuth = &mcpOAuthModel{
		ClientID:     preserveEmptyString(priorOAuth.ClientID, auth.OAuth.ClientID),
		ClientSecret: priorOAuth.ClientSecret,
		TokenURL:     preserveEmptyString(priorOAuth.TokenURL, auth.OAuth.TokenURL),
		Scopes:       preserveEmptyList(priorOAuth.Scopes, auth.OAuth.Scopes),
		Issuer:       preserveEmptyString(priorOAuth.Issuer, auth.OAuth.Issuer),
		Resource:     preserveEmptyString(priorOAuth.Resource, auth.OAuth.Resource),
	}
	return out
}

func mcpOpenAPIModelFromClient(prior *mcpOpenAPIModel, openAPI *client.McpOpenAPI) *mcpOpenAPIModel {
	if openAPI == nil {
		return nil
	}
	if prior == nil {
		prior = &mcpOpenAPIModel{Operations: types.ListNull(types.StringType)}
	}
	return &mcpOpenAPIModel{
		DocumentURL: preserveEmptyString(prior.DocumentURL, openAPI.DocumentURL),
		Document:    prior.Document,
		Operations:  preserveEmptyList(prior.Operations, openAPI.Operations),
	}
}

func (r *mcpServerResource) apply(s *client.McpServer, m *mcpServerResourceModel) {
	m.ID = types.StringValue(s.ID)
	m.Key = types.StringValue(s.Key)
	m.DisplayName = types.StringValue(s.DisplayName)
	m.Description = preserveEmptyString(m.Description, s.Description)
	m.Upstream = &mcpUpstreamModel{
		Type: types.StringValue(s.Connection.Type),
		URL:  types.StringValue(s.Connection.URL),
	}
	m.Auth = mcpAuthModelFromClient(m.Auth, s.Auth)
	m.DefaultToolExposure = mcpToolExposureModelFromClient(m.DefaultToolExposure, s.DefaultToolExposure)
	m.OpenAPI = mcpOpenAPIModelFromClient(m.OpenAPI, s.OpenAPI)
	m.Sharing = mcpSharingModelFromClient(m.Sharing, s.Sharing)
	m.CreatedAt = types.StringValue(s.CreatedAt)
	m.UpdatedAt = types.StringValue(s.UpdatedAt)
}

func mcpToolsFromClient(tools []client.McpTool) types.Map {
	byName := make(map[string]attr.Value, len(tools))
	active := make(map[string]bool, len(tools))
	for _, t := range tools {
		// A name is unique in a catalog. Should orq ever return one twice, the
		// tool still found upstream is the one a gateway can expose.
		if _, seen := byName[t.Name]; seen && (active[t.Name] || t.Status != client.McpToolStatusActive) {
			continue
		}
		active[t.Name] = t.Status == client.McpToolStatusActive
		byName[t.Name] = types.ObjectValueMust(mcpToolObjectType.AttrTypes, map[string]attr.Value{
			"id":        types.StringValue(t.ID),
			"status":    types.StringValue(t.Status),
			"read_only": types.BoolValue(t.ReadOnly),
		})
	}
	return types.MapValueMust(mcpToolObjectType, byName)
}

// applySync records the server's tool catalog. A value the plan already fixed
// is kept: it is the prior state, carried over because this apply does not sync,
// and a sync run elsewhere since the refresh must not contradict the plan.
func (r *mcpServerResource) applySync(s *client.McpServer, m *mcpServerResourceModel) {
	if m.Tools.IsUnknown() || m.Tools.IsNull() {
		m.Tools = mcpToolsFromClient(s.Tools)
	}
	if m.LastSyncedAt.IsUnknown() || m.LastSyncedAt.IsNull() {
		m.LastSyncedAt = types.StringNull()
		if s.Sync.LastSyncedAt != "" {
			m.LastSyncedAt = types.StringValue(s.Sync.LastSyncedAt)
		}
	}
}

// mcpServerSyncSkipReason reports why the provider cannot sync this server, or
// "" when it can.
func mcpServerSyncSkipReason(s *client.McpServer) string {
	switch s.Auth.Type {
	case client.McpAuthTypePerUserOAuth, client.McpAuthTypeEnterpriseManaged:
		return fmt.Sprintf("auth.type %q needs a user's own connection to the upstream.", s.Auth.Type)
	}
	if len(s.TemplateVariables) > 0 {
		return fmt.Sprintf("the server uses template variables (%s) and a sync needs a value for each.",
			strings.Join(s.TemplateVariables, ", "))
	}
	return ""
}

// syncTools syncs the server's tools and returns the server as it is after the
// attempt. Its diagnostics are appended after the state is written, so a server
// orq already created or updated is never lost to a failed sync.
func (r *mcpServerResource) syncTools(ctx context.Context, s *client.McpServer, retryHint string) (*client.McpServer, diag.Diagnostics) {
	var diags diag.Diagnostics
	if reason := mcpServerSyncSkipReason(s); reason != "" {
		diags.AddWarning("MCP server tools not synced",
			fmt.Sprintf("The provider cannot sync the tools of MCP server %q: %s Sync it in orq before linking it to a gateway.", s.Key, reason))
		return s, diags
	}
	synced, err := r.servers.Sync(ctx, s.ID)
	if err != nil {
		diags.AddError("Unable to sync MCP server tools", fmt.Sprintf(
			"MCP server %q was saved, but syncing its tools failed: %s\n\n%s", s.Key, errDetail(err), retryHint))
		return s, diags
	}
	switch {
	case synced.Sync.Status != client.McpSyncStatusSynced:
		reasons := strings.Join(synced.Sync.Errors, "; ")
		switch {
		case reasons != "":
		case synced.Sync.Status == "":
			reasons = "orq did not report the outcome of the sync"
		default:
			reasons = fmt.Sprintf("orq reported sync status %q without a reason", synced.Sync.Status)
		}
		diags.AddError("Unable to sync MCP server tools", fmt.Sprintf(
			"MCP server %q was saved, but orq could not sync its tools: %s\n\n"+
				"orq keeps the tools of a server whose last sync failed out of every gateway. %s",
			s.Key, reasons, retryHint))
	case len(synced.Sync.Errors) > 0:
		diags.AddWarning("MCP server tools synced with problems", fmt.Sprintf(
			"orq synced the tools of MCP server %q and reported: %s", s.Key, strings.Join(synced.Sync.Errors, "; ")))
	}
	return synced, diags
}

const (
	mcpSyncRetryAfterCreate = "Fix the upstream or its credentials and apply again: Terraform replaces the " +
		"server and syncs the new one."
	mcpSyncRetryAfterUpdate = "Fix the upstream or its credentials and apply again: the next apply syncs the " +
		"server again."

	// mcpSyncPendingKey marks, in the resource's private state, a sync that the
	// provider attempted on an existing server and that failed. The next plan
	// syncs again even when the configuration no longer differs from the state.
	mcpSyncPendingKey = "sync_pending"
)

// privateState is the part of a resource's private state the provider uses.
type privateState interface {
	GetKey(ctx context.Context, key string) ([]byte, diag.Diagnostics)
	SetKey(ctx context.Context, key string, value []byte) diag.Diagnostics
}

func mcpSyncPending(ctx context.Context, private privateState) (bool, diag.Diagnostics) {
	value, diags := private.GetKey(ctx, mcpSyncPendingKey)
	return string(value) == "true", diags
}

func setMcpSyncPending(ctx context.Context, private privateState, pending bool) diag.Diagnostics {
	if pending {
		return private.SetKey(ctx, mcpSyncPendingKey, []byte("true"))
	}
	return private.SetKey(ctx, mcpSyncPendingKey, nil)
}

// mcpServerResyncPlanned reports whether applying the plan syncs the tools
// again: any change to what decides the tool catalog, or to sync_triggers.
func mcpServerResyncPlanned(ctx context.Context, plan tfsdk.Plan, state tfsdk.State) (bool, diag.Diagnostics) {
	var diags diag.Diagnostics
	for _, name := range []string{"upstream", "auth", "openapi"} {
		var planned, prior types.Object
		diags.Append(plan.GetAttribute(ctx, path.Root(name), &planned)...)
		diags.Append(state.GetAttribute(ctx, path.Root(name), &prior)...)
		if !planned.Equal(prior) {
			return true, diags
		}
	}
	var planned, prior types.Map
	diags.Append(plan.GetAttribute(ctx, path.Root("sync_triggers"), &planned)...)
	diags.Append(state.GetAttribute(ctx, path.Root("sync_triggers"), &prior)...)
	return !planned.Equal(prior), diags
}

// ModifyPlan keeps the synced tools known across an update that does not sync
// again, so that renaming a server does not show every gateway link that reads
// its tool ids as changing. A sync that failed last time is planned again.
func (r *mcpServerResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	pending, diags := mcpSyncPending(ctx, req.Private)
	resp.Diagnostics.Append(diags...)
	r.modifyPlan(ctx, req, resp, pending)
}

func (r *mcpServerResource) modifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, syncPending bool) {
	if req.Plan.Raw.IsNull() || req.State.Raw.IsNull() {
		return
	}
	changed, diags := mcpServerResyncPlanned(ctx, req.Plan, req.State)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	if changed || syncPending {
		// A retry has no other difference to plan, so what the sync changes is
		// marked here.
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("tools"), types.MapUnknown(mcpToolObjectType))...)
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("last_synced_at"), types.StringUnknown())...)
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("updated_at"), types.StringUnknown())...)
		return
	}
	var tools types.Map
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root("tools"), &tools)...)
	if !tools.IsNull() {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("tools"), tools)...)
	}
	var lastSyncedAt types.String
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root("last_synced_at"), &lastSyncedAt)...)
	if !lastSyncedAt.IsNull() {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("last_synced_at"), lastSyncedAt)...)
	}
}

func (r *mcpServerResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan mcpServerResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(revalidatePlan(ctx, req.Plan)...)
	resp.Diagnostics.Append(validateMcpServerConfig(plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	write, diags := plan.toWrite(ctx)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	s, err := r.servers.Create(ctx, client.McpServerCreateInput{
		Key:                 plan.Key.ValueString(),
		DisplayName:         plan.DisplayName.ValueString(),
		Description:         strPtr(plan.Description),
		Connection:          write.connection,
		Auth:                write.auth,
		DefaultToolExposure: write.exposure,
		OpenAPI:             write.openAPI,
		Sharing:             write.sharing,
	})
	if err != nil {
		resp.Diagnostics.AddError("Unable to create MCP server", errDetail(err))
		return
	}

	// orq compiles the tools of an OPENAPI server as it creates it.
	var syncDiags diag.Diagnostics
	if s.Connection.Type != client.McpConnectionTypeOpenAPI {
		s, syncDiags = r.syncTools(ctx, s, mcpSyncRetryAfterCreate)
	}

	r.apply(s, &plan)
	r.applySync(s, &plan)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	resp.Diagnostics.Append(syncDiags...)
}

func (r *mcpServerResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state mcpServerResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	s, err := r.servers.Get(ctx, state.ID.ValueString())
	if err != nil {
		if isNotFound(err) {
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.AddError("Unable to read MCP server", errDetail(err))
		return
	}

	r.apply(s, &state)
	state.Tools, state.LastSyncedAt = types.MapUnknown(mcpToolObjectType), types.StringUnknown()
	r.applySync(s, &state)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *mcpServerResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	pending, diags := mcpSyncPending(ctx, req.Private)
	resp.Diagnostics.Append(diags...)
	if stillPending := r.update(ctx, req, resp, pending); stillPending != pending {
		resp.Diagnostics.Append(setMcpSyncPending(ctx, resp.Private, stillPending)...)
	}
}

// update applies the plan and reports whether a sync is still owed afterwards.
func (r *mcpServerResource) update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse, syncPending bool) bool {
	var plan, state mcpServerResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	resp.Diagnostics.Append(revalidatePlan(ctx, req.Plan)...)
	resp.Diagnostics.Append(validateMcpServerConfig(plan)...)
	if resp.Diagnostics.HasError() {
		return syncPending
	}
	write, diags := plan.toWrite(ctx)
	resp.Diagnostics.Append(diags...)
	current, diags := state.toWrite(ctx)
	resp.Diagnostics.Append(diags...)
	changed, diags := mcpServerResyncPlanned(ctx, req.Plan, req.State)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return syncPending
	}
	resync := changed || syncPending
	// orq compiles the tools of an OPENAPI server from its document whenever
	// openapi is sent, which is how such a server is synced again.
	isOpenAPI := write.connection.Type == client.McpConnectionTypeOpenAPI

	in := client.McpServerUpdateInput{
		ID:                  plan.ID.ValueString(),
		DisplayName:         plan.DisplayName.ValueString(),
		Description:         plan.Description.ValueString(),
		DefaultToolExposure: write.exposure,
		Sharing:             write.sharing,
	}
	if write.connection != current.connection {
		in.Connection = &write.connection
	}
	if !reflect.DeepEqual(write.auth, current.auth) {
		in.Auth = &write.auth
	}
	if !reflect.DeepEqual(write.openAPI, current.openAPI) || (resync && isOpenAPI) {
		in.OpenAPI = write.openAPI
	}
	s, err := r.servers.Update(ctx, in)
	if err != nil {
		resp.Diagnostics.AddError("Unable to update MCP server", errDetail(err))
		return syncPending
	}

	var syncDiags diag.Diagnostics
	if resync && !isOpenAPI {
		s, syncDiags = r.syncTools(ctx, s, mcpSyncRetryAfterUpdate)
	}

	r.apply(s, &plan)
	r.applySync(s, &plan)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	resp.Diagnostics.Append(syncDiags...)
	return syncDiags.HasError()
}

func (r *mcpServerResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state mcpServerResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if err := r.servers.Delete(ctx, state.ID.ValueString()); err != nil {
		if isNotFound(err) {
			return
		}
		resp.Diagnostics.AddError("Unable to delete MCP server", errDetail(err))
	}
}

func (r *mcpServerResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resource.ImportStatePassthroughID(ctx, path.Root("id"), req, resp)
}
