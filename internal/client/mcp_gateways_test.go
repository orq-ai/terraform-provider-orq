package client

import "testing"

// The server validates a present website_url as a URI and rejects an explicit
// empty string, so the update request must omit the field unless the caller
// asks to change it.
func TestMcpGatewayUpdateRequestWebsiteURL(t *testing.T) {
	base := McpGatewayUpdateInput{ID: "gw_1", DisplayName: "gw", Mode: "DIRECT", ToolNaming: "PREFIX_ON_COLLISION"}

	req, err := mcpGatewayUpdateRequest(base)
	if err != nil {
		t.Fatalf("building request: %v", err)
	}
	if req.WebsiteUrl != nil {
		t.Errorf("website_url must be omitted when the input carries none, got %q", req.GetWebsiteUrl())
	}

	url := "https://example.com/docs"
	base.WebsiteURL = &url
	if req, err = mcpGatewayUpdateRequest(base); err != nil {
		t.Fatalf("building request: %v", err)
	}
	if req.WebsiteUrl == nil || req.GetWebsiteUrl() != url {
		t.Errorf("website_url = %v, want %q", req.WebsiteUrl, url)
	}

	empty := ""
	base.WebsiteURL = &empty
	if req, err = mcpGatewayUpdateRequest(base); err != nil {
		t.Fatalf("building request: %v", err)
	}
	if req.WebsiteUrl == nil || req.GetWebsiteUrl() != "" {
		t.Errorf("an explicit clear must send a present empty website_url, got %v", req.WebsiteUrl)
	}
}
