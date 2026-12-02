.DEFAULT_GOAL := help
GO ?= go
BIN := bin/tabularium
VERSION ?= dev
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: help
help: ## Show this help
	@grep -E '^[a-z-]+:.*##' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "  %-12s %s\n", $$1, $$2}'

.PHONY: build
build: ## Build the static binary into bin/
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o $(BIN) ./cmd/tabularium

.PHONY: test
test: ## Run the tests with the race detector
	$(GO) test -race -shuffle=on ./...

.PHONY: lint
lint: ## Run golangci-lint
	golangci-lint run

.PHONY: tidy-check
tidy-check: ## Fail if go.mod / go.sum are not tidy
	$(GO) mod verify
	$(GO) mod tidy -diff

.PHONY: workflows
workflows: ## Lint the GitHub Actions workflows
	$(GO) run github.com/rhysd/actionlint/cmd/actionlint@v1.7.12

.PHONY: vuln
vuln: ## Check dependencies for known vulnerabilities
	$(GO) run golang.org/x/vuln/cmd/govulncheck@latest ./...

.PHONY: schema
schema: ## Regenerate schema/config.schema.json from the config structs
	$(GO) run ./cmd/tabularium -print-schema > schema/config.schema.json

.PHONY: check-examples
check-examples: ## Validate the example configs offline
	@for f in examples/*.yaml; do $(GO) run ./cmd/tabularium -check-config $$f || exit 1; done

.PHONY: helm
helm: ## Lint and render the Helm chart
	helm lint deploy/helm/tabularium
	helm template tabularium deploy/helm/tabularium > /dev/null

.PHONY: check
check: tidy-check test lint workflows schema check-examples helm ## Everything CI runs
	@git diff --exit-code schema/ || (echo "schema is out of date and was regenerated"; exit 1)

.PHONY: demo
demo: ## Run with a static-only example config at http://localhost:8080 (no external access)
	$(GO) run ./cmd/tabularium -config examples/demo.yaml

.PHONY: release-snapshot
release-snapshot: ## Build a local, unsigned release with GoReleaser
	goreleaser release --snapshot --clean --skip=sign,sbom
