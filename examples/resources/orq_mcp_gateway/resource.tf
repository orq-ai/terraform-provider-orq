# The gateway below links an upstream server and is shared with two projects,
# so a small server and the projects are included to keep the example
# self-contained. See orq_mcp_server for the server's own options.
resource "orq_project" "support" {
  name = "Support"
}

resource "orq_project" "sales" {
  name = "Sales"
}

resource "orq_mcp_server" "docs" {
  key          = "docs"
  display_name = "Docs MCP"

  upstream = {
    type = "HTTP"
    url  = "https://mcp.example.com/mcp"
  }

  auth = {
    type = "NONE"
  }

  default_tool_exposure = {
    mode = "ALL"
  }

  sharing = {
    all_projects = true
  }
}

# A gateway that exposes the read-only tools of one upstream server to two
# projects. A server can only be linked after its tools were synced, which
# orq_mcp_server does when it creates the server, so both apply together.
resource "orq_mcp_gateway" "support" {
  key          = "support"
  display_name = "Support tools"
  description  = "Tools available to the support agents"
  mode         = "DIRECT"              # CODE | DIRECT
  tool_naming  = "PREFIX_ON_COLLISION" # PREFIX_WITH_SERVER_KEY | PREFIX_ON_COLLISION

  server_links = [
    {
      mcp_server_id = orq_mcp_server.docs.id
      alias         = "docs"
      enabled       = true

      tool_exposure = {
        mode      = "ALL" # ALL | SELECTED | NONE
        read_only = true
      }
    },
  ]

  # Must stay within the sharing of every linked server.
  sharing = {
    project_ids = [orq_project.support.id, orq_project.sales.id]
  }

  guardrails {
    id           = "orq_secret_detection"
    execute_on   = "both" # input | output | both
    is_guardrail = true
  }
}

output "support_gateway_url" {
  value = orq_mcp_gateway.support.public_url
}

# Expose selected tools only. `tools` on the server maps each tool name to the
# id orq assigned it, so a selection is written by name:
#
# resource "orq_mcp_gateway" "search_only" {
#   key          = "search-only"
#   display_name = "Search only"
#
#   server_links = [
#     {
#       mcp_server_id = orq_mcp_server.docs.id
#       alias         = "docs"
#       tool_exposure = {
#         mode     = "SELECTED"
#         tool_ids = [orq_mcp_server.docs.tools["search"].id]
#
#         # Or every tool the upstream marks read-only:
#         # tool_ids = [for name, tool in orq_mcp_server.docs.tools : tool.id if tool.read_only]
#       }
#     },
#   ]
#
#   sharing = {
#     all_projects = true
#   }
# }

# Nested values can come from variables or module inputs: `sharing` and
# `server_links` accept whole values, and `dynamic` generates one `guardrails`
# block per element.
variable "gateway_sharing" {
  type = object({
    all_projects = bool
  })
  default = {
    all_projects = true
  }
}

variable "gateway_guardrails" {
  type    = list(string)
  default = ["orq_secret_detection", "orq_pii_detection"]
}

resource "orq_mcp_gateway" "internal" {
  key          = "internal"
  display_name = "Internal tools"
  sharing      = var.gateway_sharing

  dynamic "guardrails" {
    for_each = var.gateway_guardrails
    content {
      id           = guardrails.value
      execute_on   = "both"
      is_guardrail = true
    }
  }
}
