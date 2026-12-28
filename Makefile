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

# Everything CI's lint and security jobs run. Needs Docker and Node besides Go.
.PHONY: check lint-shell lint-api lint-links lint-workflows vuln
check: lint vet test lint-shell lint-api lint-links lint-workflows vuln

lint-shell:
	git ls-files '*.sh' | xargs docker run --rm -v "$(CURDIR)":/w:ro -w /w koalaman/shellcheck@sha256:c9a9cafadb136460fb5a362f6d111427486be1762adb3493d80a56a53c1cc00f -S warning

lint-api:
	npx --yes @redocly/cli@2.99.0 lint docs/openapi.yaml

lint-links:
	docker run --rm -v "$(CURDIR)":/w:ro -w /w lycheeverse/lychee:0.24.2@sha256:e2d19e57cf6ab037026f20b8e449a1f30d9d7f81eef4194763aab2eab20bd28d \
		--offline --no-progress --include-fragments README.md CONTRIBUTING.md SECURITY.md MAINTAINERS.md docs

lint-workflows:
	go run github.com/rhysd/actionlint/cmd/actionlint@v1.7.12
	docker run --rm -v "$(CURDIR)":/w:ro -w /w ghcr.io/zizmorcore/zizmor:1.33.1 --offline --min-severity medium .github

vuln:
	go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./...
