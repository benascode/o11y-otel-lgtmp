variable "resource_group_name" {
  type = string
}

variable "location" {
  type    = string
  default = "switzerlandnorth"
}

variable "aks_cluster_name" {
  type        = string
  description = "Name of the already-existing AKS cluster (created by terraform/environments/demo)"
  default     = "aks-otel-demo"
}

variable "instrument" {
  type        = bool
  default     = false
  description = "false = provision with an inert OTLP endpoint (Demo Runbook step 2, fleet-4015-filestorage job); true = point at the real gateway (Demo Runbook step 4, instrumentation-4015-filestorage job)."
}

variable "o11yctl_image" {
  type        = string
  description = "o11yctl image (name:tag@sha256:digest) that runs the workload - the same image as the observability stack's CronJobs, built from go/ by the deploy pipelines."
  validation {
    condition     = can(regex("^[a-z0-9.-]+(:[0-9]+)?/[a-z0-9./_-]+:[A-Za-z0-9._-]+@sha256:[0-9a-f]{64}$", var.o11yctl_image))
    error_message = "o11yctl_image must be pinned by tag and digest (name:tag@sha256:...)."
  }
}
