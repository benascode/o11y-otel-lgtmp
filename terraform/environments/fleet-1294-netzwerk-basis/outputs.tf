# Read by `o11yctl fleet provision`: re-provisioning keeps the current
# instrumentation instead of switching telemetry off again.
output "instrument" {
  value = var.instrument
}
