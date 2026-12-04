# State lives in an Azure Storage Account (Entra ID auth, no shared keys) -
# created once by `o11yctl bootstrap azure`. The account/container/key
# are passed at init time (`o11yctl tf init`), so the same code works for
# every environment. Inside GitLab CI, o11yctl swaps this block for
# GitLab's HTTP state backend (git-ignored backend_override.tf).
terraform {
  backend "azurerm" {}
}
