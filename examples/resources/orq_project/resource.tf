resource "orq_team" "engineering" {
  display_name = "Engineering"
}

resource "orq_team" "platform" {
  display_name = "Platform"
}

# `teams` takes team ids, which orq assigns, so reference the team resources.
resource "orq_project" "example" {
  name        = "Production"
  description = "Primary production workloads"
  teams       = [orq_team.engineering.id, orq_team.platform.id]
}
