# Enabling a model in the workspace catalog and sharing it with specific projects.
#
# `model_id` is the human-readable model reference `provider/model_id` -- the
# `ref_id` field of an entry in `GET /v2/models`. A model document id (UUID, the
# `id` field) is also accepted for compatibility (see the commented variant).

resource "orq_project" "example" {
  name = "Production"
}

resource "orq_workspace_model" "gpt4o" {
  # Human-readable ref (provider/model_id) -- the recommended form.
  model_id = "openai/gpt-5.4"

  # A model DOCUMENT id (UUID) from the `id` field of GET /v2/models is also
  # accepted, and takes precedence when it exactly matches a document. Prefer the
  # ref above; fall back to the UUID only when a ref is ambiguous (the same
  # model_id exists under more than one provider):
  #   model_id = "0b3f2c9e-7a1d-4e5b-9c2a-1f2e3d4c5b6a"

  # Exactly one of `all_projects` or `project_ids` must be set.
  sharing = {
    project_ids       = [orq_project.example.id]
    allow_version_pin = true
    allow_fork        = false
    # auto_grant_new_projects must NOT be combined with an explicit project_ids
    # list (it is only valid with all_projects = true).
  }
}

# Share with every project in the workspace, and auto-grant future ones:
#
# resource "orq_workspace_model" "shared_everywhere" {
#   model_id = "anthropic/claude-sonnet-4-6"
#   sharing = {
#     all_projects            = true
#     auto_grant_new_projects = true
#     allow_version_pin       = true
#     allow_fork              = true
#   }
# }

# `sharing` accepts a whole object, so it can come from a variable or a module
# input:
#
# variable "model_sharing" {
#   type = object({
#     all_projects            = bool
#     auto_grant_new_projects = bool
#   })
# }
#
# resource "orq_workspace_model" "from_variable" {
#   model_id = "anthropic/claude-sonnet-4-6"
#   sharing  = var.model_sharing
# }

# Enable a workspace-CUSTOM model (one managed by orq_model). Its reference is
# `workspaceKey@openailike/slug`, where orq derives the slug when the model is
# created, so take it from the orq_model resource's `ref_id` instead of building
# it by hand. That also orders the apply so the custom model exists first.
#
# resource "orq_workspace_model" "custom" {
#   model_id = orq_model.self_hosted.ref_id
#   sharing = {
#     all_projects            = true
#     auto_grant_new_projects = true
#     allow_version_pin       = true
#     allow_fork              = true
#   }
# }
