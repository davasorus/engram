# Engram build targets.
# Usage: make <target>

.PHONY: build test coverage smoke integration lint fmt vet assets drift

VERSION := $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o engram ./cmd/engram

test:
	go test -race -cover ./...

coverage:
	go tool -modfile=tools/go.mod gotest.tools/gotestsum \
		--format testdox \
		-- -race -timeout=8m -covermode=atomic \
			-tags=integration -coverprofile=cover.out ./...
	go tool -modfile=tools/go.mod github.com/vladopajic/go-test-coverage/v2 \
		--config .testcoverage.yml

smoke:
	hurl --test --variable base=$${ENGRAM_URL:-http://localhost:8088} \
		--variable token=$${ENGRAM_AUTH_TOKEN:-} tests/smoke.hurl

integration:
	go test -tags=integration -race ./internal/store/...

lint:
	go tool -modfile=tools/go.mod golangci-lint run ./...
	go tool -modfile=tools/go.mod golangci-lint run --build-tags integration ./...

fmt:
	gofmt -w .
	goimports -w -local github.com/davasorus/engram .

vet:
	go vet ./...

assets:
	npm ci && npm run assets

drift:
	npm ci && npm run assets
	@if [ -n "$$(git status --porcelain -- internal/web/static)" ]; then \
		git status --short -- internal/web/static; \
		git diff -- internal/web/static; \
		echo "vendored assets are stale" >&2; \
		exit 1; \
	fi