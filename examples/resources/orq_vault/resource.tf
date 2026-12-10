# A workspace vault. Without `shared_factory_ids` it is shared with every
# factory.
resource "orq_vault" "staging" {
  display_name = "Staging credentials"
  description  = "Third-party keys for the staging stack."
}

# Shared with selected factories only. Factory ids are assigned by orq and are
# not managed by this provider, so copy them from the orq UI:
#
# resource "orq_vault" "selected" {
#   display_name       = "Selected factories"
#   shared_factory_ids = ["fac_01K8EXAMPLEFACTORY0000000"]
# }

# A vault owned by a single factory — set `factory_id` instead:
#
# resource "orq_vault" "factory" {
#   display_name = "Factory credentials"
#   factory_id   = "fac_01K8EXAMPLEFACTORY0000000"
# }
