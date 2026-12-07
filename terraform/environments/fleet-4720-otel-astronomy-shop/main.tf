# Fleet 4720 (OTel Astronomy Shop): the official
# OpenTelemetry Astronomy Shop Demo chart, plus public ingress
# (astronomy-shop.<dns-zone>).

data "azurerm_kubernetes_cluster" "main" {
  name                = var.aks_cluster_name
  resource_group_name = var.resource_group_name
}

data "azurerm_dns_zone" "main" {
  name                = var.dns_zone_name
  resource_group_name = var.resource_group_name
}

resource "kubernetes_namespace_v1" "astronomy_shop" {
  metadata {
    name = "astronomy-shop"
  }

  # Deleting a namespace waits for every object inside (StatefulSets,
  # PVCs); the provider's default 5 minutes was too short for
  # observability and failed a destroy run.
  timeouts {
    delete = "15m"
  }
}

# platform/helm/otel-demo-values.yml / observability/instrumentation/applications/
# otel-astronomy-shop/values-instrument.yml stay separate files (not
# inlined) - the canonical reference, same reason as every other
# *-demo source file this milestone keeps as file(). The chart version
# is pinned here (0.41.0, current at implementation time) - the old
# script's `helm upgrade --install` had no --version at all.
# The OpenTelemetry Demo chart does not support in-place upgrades
# ("delete the existing release and then install the new version",
# charts/opentelemetry-demo/UPGRADING.md) - a version change replaces
# the release. The namespace (and its certificate/DNS) stays.
locals {
  astronomy_shop_chart_version = "0.42.8"
}

resource "terraform_data" "astronomy_shop_chart_version" {
  input = local.astronomy_shop_chart_version
}

resource "helm_release" "astronomy_shop" {
  name       = "astronomy-shop"
  repository = "https://open-telemetry.github.io/opentelemetry-helm-charts"
  chart      = "opentelemetry-demo"
  version    = local.astronomy_shop_chart_version
  namespace  = kubernetes_namespace_v1.astronomy_shop.metadata[0].name

  # var.instrument layers values-instrument.yml's envOverrides on top
  # of the base otel-demo-values.yml - replaces the old two-step
  # `helm upgrade --install` then `helm upgrade --reuse-values -f
  # values-instrument.yml`; Helm merges a values list in order, same
  # effect as --reuse-values + an extra -f.
  values = var.instrument ? [
    file("${path.module}/../../../platform/helm/otel-demo-values.yml"),
    file("${path.module}/../../../observability/instrumentation/applications/4720-otel-astronomy-shop/values-instrument.yml"),
    ] : [
    file("${path.module}/../../../platform/helm/otel-demo-values.yml"),
  ]

  lifecycle {
    replace_triggered_by = [terraform_data.astronomy_shop_chart_version]
  }
}

# ---------------------------------------------------------------------------
# Public ingress (astronomy-shop.<dns-zone>) - same pattern as
# fleet-4139-postgresql's kundenverwaltung.<dns-zone>.
# ---------------------------------------------------------------------------

data "kubernetes_service_v1" "envoy_public" {
  metadata {
    name      = "envoy-public"
    namespace = "envoy-gateway-system"
  }
}

resource "azurerm_dns_a_record" "astronomy_shop" {
  name                = "astronomy-shop"
  zone_name           = data.azurerm_dns_zone.main.name
  resource_group_name = var.resource_group_name
  ttl                 = 300
  records             = [data.kubernetes_service_v1.envoy_public.status[0].load_balancer[0].ingress[0].ip]
}

resource "kubernetes_manifest" "astronomy_shop_httproute" {
  manifest = yamldecode(replace(file("${path.module}/../../../platform/gateway/astronomy-shop-httproute.yml"), "dns-zone.invalid", var.dns_zone_name))
  # The namespace is a literal in the YAML - without this, a fresh apply
  # can submit the route before the namespace exists.
  depends_on = [kubernetes_namespace_v1.astronomy_shop]
}

# moved blocks for the kubernetes provider v3 rename -
# unversioned resource types deprecated in favour of _v1 (see
# the provider's own v3.0.0 CHANGELOG) - required so Terraform
# treats this as a rename of the same live object, not a
# destroy+recreate.
moved {
  from = kubernetes_namespace.astronomy_shop
  to   = kubernetes_namespace_v1.astronomy_shop
}
