# Both binaries are pure Go, so everything is cross-compiled on the runner's
# own architecture. No QEMU.
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build
ARG TARGETOS
ARG TARGETARCH
ENV CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH

# Built from a tagged source: the published geocheck images only carry
# floating tags. Raise it together with internal/report when the JSON changes.
ARG GEOCHECK_VERSION=v0.3.0
RUN mkdir -p /out && \
    go install -trimpath \
      -ldflags "-s -w -X github.com/remnawave/geocheck/internal/version.Version=${GEOCHECK_VERSION}" \
      "github.com/remnawave/geocheck/cmd/geocheck@${GEOCHECK_VERSION}" && \
    find /go/bin -type f -name geocheck -exec mv {} /out/geocheck \;

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
ARG VERSION=dev
RUN go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/geocheck-exporter ./cmd/geocheck-exporter

FROM alpine:3.24
RUN apk add --no-cache ca-certificates tzdata
COPY --from=build /out/geocheck /out/geocheck-exporter /usr/local/bin/
ENTRYPOINT ["geocheck-exporter"]
