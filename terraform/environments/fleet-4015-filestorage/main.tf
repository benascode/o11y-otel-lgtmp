# Fleet 4015 (Filestorage): real Azure Storage Account + a synthetic workload against it
# (`o11yctl workload filestorage`, go/internal/workload), deliberately
# pointed at an inert OTLP endpoint until var.instrument flips - see
# variables.tf.

data "azurerm_kubernetes_cluster" "main" {
  name                = var.aks_cluster_name
  resource_group_name = var.resource_group_name
}

# Deterministic, state-tracked name: `terraform destroy` deletes the one
# resource in its own state, same as everywhere else in this repo.
resource "random_string" "storage_suffix" {
  length  = 8
  lower   = true
  upper   = false
  numeric = true
  special = false
}

# Existing finding, not yet assessed - see ci/security/trivyignore.yml's header.
#trivy:ignore:AZU-0012
resource "azurerm_storage_account" "filestorage" {
  name                     = "stotelddemo${random_string.storage_suffix.result}"
  resource_group_name      = var.resource_group_name
  location                 = var.location
  account_tier             = "Standard"
  account_replication_type = "LRS"
  account_kind             = "StorageV2"
  access_tier              = "Hot"
}

resource "azurerm_storage_container" "demo_files" {
  name = "demo-files"
  # storage_account_name (removed in azurerm provider v5.0) ->
  # storage_account_id, per that version's own upgrade guide.
  storage_account_id    = azurerm_storage_account.filestorage.id
  container_access_type = "private"
}

resource "kubernetes_namespace_v1" "filestorage_demo" {
  metadata {
    name = "filestorage-demo"
  }

  # Deleting a namespace waits for every object inside (StatefulSets,
  # PVCs); the provider's default 5 minutes was too short for
  # observability and failed a destroy run.
  timeouts {
    delete = "15m"
  }
}

resource "kubernetes_secret_v1" "filestorage_credentials" {
  metadata {
    name      = "filestorage-credentials"
    namespace = kubernetes_namespace_v1.filestorage_demo.metadata[0].name
  }

  data = {
    STORAGE_ACCOUNT_NAME = azurerm_storage_account.filestorage.name
    STORAGE_ACCOUNT_KEY  = azurerm_storage_account.filestorage.primary_access_key
  }
}

resource "kubernetes_deployment_v1" "filestorage_workload" {
  metadata {
    name      = "filestorage-workload"
    namespace = kubernetes_namespace_v1.filestorage_demo.metadata[0].name
  }

  spec {
    replicas = 1

    selector {
      match_labels = {
        app = "filestorage-workload"
      }
    }

    template {
      metadata {
        labels = {
          app = "filestorage-workload"
        }
      }

      spec {
        container {
          name = "workload"
          # The o11yctl image of the CronJobs (distroless, non-root):
          # the workload is one of its commands - no runtime installs.
          image = var.o11yctl_image
          args  = ["workload", "filestorage"]

          security_context {
            run_as_non_root            = true
            read_only_root_filesystem  = true
            allow_privilege_escalation = false
            capabilities {
              drop = ["ALL"]
            }
          }

          # var.instrument flips this from an inert loopback address to
          # the real gateway - a plain env var change on the Deployment
          # pod template already triggers a rollout on its own, no
          # `kubectl rollout restart`/checksum-annotation trick needed
          # here (unlike fleet-1294-netzwerk-basis's ConfigMap swap).
          env {
            name  = "OTEL_EXPORTER_OTLP_ENDPOINT"
            value = var.instrument ? "http://otel-gateway-collector.observability.svc.cluster.local:4318" : "http://127.0.0.1:4318"
          }
          env {
            name  = "TENANT_ID"
            value = "4015-prod"
          }
          env {
            name  = "STORAGE_CONTAINER"
            value = azurerm_storage_container.demo_files.name
          }

          env_from {
            secret_ref {
              name = kubernetes_secret_v1.filestorage_credentials.metadata[0].name
            }
          }

          resources {
            requests = {
              cpu    = "10m"
              memory = "32Mi"
            }
            limits = {
              memory = "64Mi"
            }
          }
        }
      }
    }
  }
}

# moved blocks for the kubernetes provider v3 rename -
# unversioned resource types deprecated in favour of _v1 (see
# the provider's own v3.0.0 CHANGELOG) - required so Terraform
# treats this as a rename of the same live object, not a
# destroy+recreate.
moved {
  from = kubernetes_namespace.filestorage_demo
  to   = kubernetes_namespace_v1.filestorage_demo
}

moved {
  from = kubernetes_secret.filestorage_credentials
  to   = kubernetes_secret_v1.filestorage_credentials
}

moved {
  from = kubernetes_deployment.filestorage_workload
  to   = kubernetes_deployment_v1.filestorage_workload
}
