package client

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	platformv1 "github.com/orq-ai/terraform-provider-orq/internal/gen/orq/platform/v1"
	"github.com/orq-ai/terraform-provider-orq/internal/gen/orq/platform/v1/platformv1connect"
)

func TestMcpAuthFromProtoPopulatesStaticHeaderNames(t *testing.T) {
	auth := mcpAuthFromProto(&platformv1.McpAuthConfig{
		Type: platformv1.McpAuthType_MCP_AUTH_TYPE_STATIC_HEADERS,
		StaticHeaders: []*platformv1.McpHeaderSecret{
			{Key: "Authorization", MaskedValue: "Bea...xyz"},
			{Key: "X-Tenant", MaskedValue: "abc...123"},
		},
	})
	if auth.Type != McpAuthTypeStaticHeaders {
		t.Fatalf("type = %q, want STATIC_HEADERS", auth.Type)
	}
	if !slices.Equal(auth.StaticHeaderNames, []string{"Authorization", "X-Tenant"}) {
		t.Errorf("StaticHeaderNames = %v, want [Authorization X-Tenant]", auth.StaticHeaderNames)
	}
}

func TestMcpServerFromProtoMapsToolsAndSyncState(t *testing.T) {
	s := mcpServerFromProto(&platformv1.McpServer{
		Id: "mcp_1",
		Tools: []*platformv1.McpTool{
			{Id: "tool_1", Name: "search", Status: "ACTIVE", Annotations: &platformv1.McpToolAnnotations{ReadOnly: true}},
			{Id: "tool_2", Name: "write", Status: "MISSING"},
		},
		SyncState: &platformv1.McpSyncState{
			Status:       platformv1.McpSyncState_SYNC_STATUS_FAILED,
			LastSyncedAt: "2026-01-02T00:00:00Z",
			Errors:       []string{"connection refused"},
		},
		TemplateVariables: []string{"tenant"},
	})
	want := []McpTool{
		{ID: "tool_1", Name: "search", Status: McpToolStatusActive, ReadOnly: true},
		{ID: "tool_2", Name: "write", Status: McpToolStatusMissing},
	}
	if !slices.Equal(s.Tools, want) {
		t.Errorf("Tools = %+v, want %+v", s.Tools, want)
	}
	if s.Sync.Status != McpSyncStatusFailed || s.Sync.LastSyncedAt != "2026-01-02T00:00:00Z" || !slices.Equal(s.Sync.Errors, []string{"connection refused"}) {
		t.Errorf("Sync = %+v", s.Sync)
	}
	if !slices.Equal(s.TemplateVariables, []string{"tenant"}) {
		t.Errorf("TemplateVariables = %v", s.TemplateVariables)
	}

	// A server that was never synced has no sync state at all.
	never := mcpServerFromProto(&platformv1.McpServer{Id: "mcp_2"})
	if never.Sync.Status != "" || never.Sync.LastSyncedAt != "" || len(never.Sync.Errors) != 0 || len(never.Tools) != 0 {
		t.Errorf("a server never synced must have no sync state and no tools, got %+v %+v", never.Sync, never.Tools)
	}
}

type fakeMcpSyncHandler struct {
	platformv1connect.UnimplementedMcpGatewayServiceHandler
	answer *platformv1.SyncMcpServerResponse
}

func (f *fakeMcpSyncHandler) SyncMcpServer(context.Context, *platformv1.SyncMcpServerRequest) (*platformv1.SyncMcpServerResponse, error) {
	return f.answer, nil
}

func newMcpSyncServer(t *testing.T, answer *platformv1.SyncMcpServerResponse) *Client {
	t.Helper()
	servicePath, handler := platformv1connect.NewMcpGatewayServiceHandler(&fakeMcpSyncHandler{answer: answer})
	mux := http.NewServeMux()
	mux.Handle("/v3/rpc/platform"+servicePath, http.StripPrefix("/v3/rpc/platform", handler))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c, err := New(Config{URL: srv.URL, Token: sentinelToken})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c
}

// The caller already holds the server it asked to sync. An answer that carries
// no server, or another one, must not replace it: the resource would record an
// empty id and lose track of the server.
func TestMcpServersSyncRejectsAnAnswerWithoutTheServer(t *testing.T) {
	ctx := context.Background()
	for name, answer := range map[string]*platformv1.SyncMcpServerResponse{
		"empty answer":   {},
		"another server": {McpServer: &platformv1.McpServer{Id: "mcp_other"}},
	} {
		t.Run(name, func(t *testing.T) {
			s, err := newMcpSyncServer(t, answer).McpServers().Sync(ctx, "mcp_1")
			if err == nil || s != nil {
				t.Fatalf("want an error and no server, got %+v, %v", s, err)
			}
		})
	}

	s, err := newMcpSyncServer(t, &platformv1.SyncMcpServerResponse{McpServer: &platformv1.McpServer{
		Id:        "mcp_1",
		SyncState: &platformv1.McpSyncState{Status: platformv1.McpSyncState_SYNC_STATUS_SYNCED},
	}}).McpServers().Sync(ctx, "mcp_1")
	if err != nil || s.ID != "mcp_1" || s.Sync.Status != McpSyncStatusSynced {
		t.Fatalf("a proper answer must be returned: %+v, %v", s, err)
	}
}

// A sync reason ends up in a Terraform diagnostic, so it gets the same cleaning
// as an error message: no control characters, and a bounded length.
func TestMcpSyncErrorsAreSanitized(t *testing.T) {
	long := strings.Repeat("x", 5000)
	s := mcpServerFromProto(&platformv1.McpServer{SyncState: &platformv1.McpSyncState{
		Status: platformv1.McpSyncState_SYNC_STATUS_FAILED,
		Errors: []string{"refused\x1b[31m\r\nby upstream", long},
	}})
	if len(s.Sync.Errors) != 2 {
		t.Fatalf("Errors = %q, want both reasons", s.Sync.Errors)
	}
	if s.Sync.Errors[0] != "refused[31m by upstream" {
		t.Errorf("control characters must be dropped, got %q", s.Sync.Errors[0])
	}
	if n := len([]rune(s.Sync.Errors[1])); n > 520 {
		t.Errorf("a reason must be bounded, got %d runes", n)
	}
}
