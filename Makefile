VERSION ?= dev
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
LDFLAGS := -s -w -X github.com/MeghVyas3132/Zyphron-OSS/internal/version.Version=$(VERSION) \
           -X github.com/MeghVyas3132/Zyphron-OSS/internal/version.Commit=$(COMMIT)

.PHONY: build test test-integration test-rehearsal lint vet

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o bin/zyphron ./cmd/zyphron

test:
	go test -race ./...

test-integration:
	go test -race -tags integration -timeout 15m ./...

test-rehearsal:
	go test -count=1 -tags rehearsal -timeout 20m ./test/rehearsal/...

vet:
	go vet ./...

lint:
	golangci-lint run ./...
