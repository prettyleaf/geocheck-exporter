VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)

.PHONY: build test e2e lint

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o bin/geocheck-exporter ./cmd/geocheck-exporter

test:
	go test -race ./...

lint:
	test -z "$$(gofmt -l .)"
	go vet ./...

# Needs a ClickHouse; drops and refills the geocheck_e2e database in it:
#   docker run --rm -d -p 9000:9000 -e CLICKHOUSE_SKIP_USER_SETUP=1 clickhouse/clickhouse-server:24.12-alpine
e2e:
	CLICKHOUSE_TEST_ADDR=$${CLICKHOUSE_TEST_ADDR:-127.0.0.1:9000} go test -count=1 -v ./internal/e2e/
