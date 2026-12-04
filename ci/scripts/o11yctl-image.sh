#!/usr/bin/env bash
# Prints the tag of the o11yctl image (go/Dockerfile) for the current
# source: "src-" + a hash over go.mod, go.sum, the Dockerfile and the
# non-test Go files. The same source always gets the same tag, so the
# deploy pipelines build and push only when go/ changed, and the
# CronJobs run exactly the code of the deployed commit.
set -euo pipefail
cd "$(dirname "$0")/../../go"
hash="$(
  find . -type f \( -name '*.go' -o -name go.mod -o -name go.sum -o -name Dockerfile \) \
    -not -name '*_test.go' -not -path '*/testdata/*' -print0 |
    LC_ALL=C sort -z | xargs -0 sha256sum | sha256sum
)"
echo "src-${hash:0:16}"
