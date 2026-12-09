# A budget references a project (its scope target) and one or more notifiers
# (its alert destinations), so a small project and notifier are included here to
# keep the example self-contained.
resource "orq_project" "example" {
  name = "Production"
}

resource "orq_notifier" "budget_alerts" {
  display_name = "FinOps budget alerts"
  type         = "EMAIL"
  emails       = ["finops@example.com"]
}

resource "orq_budget" "project_monthly" {
  # Provide EXACTLY ONE of `scope` (structured, immutable) or `match_cel`.
  # The scope is immutable — changing it forces replacement.
  scope = {
    kind   = "PROJECT" # WORKSPACE | PROJECT | IDENTITY | API_KEY | PROVIDER | MODEL
    target = orq_project.example.id
  }

  # A dynamic, CEL-matched budget instead of a structured scope:
  # match_cel = "request.model == 'openai/gpt-4o'"

  # At least one of amount / token_limit (here) or rate_limit_per_minute (below)
  # must be set.
  limits = {
    period      = "MONTHLY" # DAILY | WEEKLY | MONTHLY | YEARLY | ONE_TIME
    amount      = 500        # USD spend ceiling
    token_limit = 10000000   # token ceiling
  }

  rate_limit_per_minute = 600
  is_active             = true
  expires_at            = "2027-01-01T00:00:00Z"

  # Alerts are nested blocks; each fires once per period when consumption crosses
  # the threshold.
  alerts {
    threshold_percent = 80
    notifier_ids      = [orq_notifier.budget_alerts.id]
    dimension         = "COST" # COST (default) | TOKENS
  }

  alerts {
    threshold_percent = 95
    notifier_ids      = [orq_notifier.budget_alerts.id]
    # dimension defaults to COST. `TOKENS` is a valid enum value but current
    # servers reject it ("the TOKENS dimension is not supported yet"), so this
    # applyable example keeps both alerts on COST.
    dimension = "COST"
  }
}

# Nested values can come from variables or module inputs: `limits` and `scope`
# accept a whole object, and `dynamic` generates one `alerts` block per element.
variable "staging_limits" {
  type = object({
    period = string
    amount = number
  })
  default = {
    period = "MONTHLY"
    amount = 100
  }
}

variable "alert_thresholds" {
  type    = list(number)
  default = [50, 80, 95]
}

resource "orq_project" "staging" {
  name = "Staging"
}

resource "orq_budget" "staging_monthly" {
  scope = {
    kind   = "PROJECT"
    target = orq_project.staging.id
  }
  limits = var.staging_limits

  dynamic "alerts" {
    for_each = var.alert_thresholds
    content {
      threshold_percent = alerts.value
      notifier_ids      = [orq_notifier.budget_alerts.id]
    }
  }
}
