# o11yctl for the in-cluster CronJobs (budget enforcer, storage usage):
# a static binary on distroless, running as non-root. Built from this
# directory; the tag is ci/scripts/o11yctl-image.sh's hash of the source.
FROM golang:1.27.4-trixie@sha256:0265811751813d84b20ece57dc7af6c2f9832595c5e8dc3d138f05aca9f9bf28 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd cmd
COPY internal internal
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /o11yctl ./cmd/o11yctl

FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY --from=build /o11yctl /o11yctl
# The image's nonroot user, explicit (65532 = nonroot in distroless).
USER 65532:65532
ENTRYPOINT ["/o11yctl"]
