# effector-github-settings: a CCF effector plugin. release-please cuts the releases; the shared
# release workflow (.github/workflows/release.yml) builds them with goreleaser and publishes them
# as an OCI artifact.

MODULE  := github.com/compliance-framework/effector-github-settings
BIN     := dist/plugin
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -X $(MODULE)/internal.Version=$(VERSION)

##@ Help
help: ## Display this help
	@awk 'BEGIN {FS = ":.*##"; printf "\033[1mUsage\033[0m\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-15s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)

##@ Development
build: clean ## Build the plugin binary into dist/plugin
	@mkdir -p dist
	go build -ldflags "$(LDFLAGS)" -o $(BIN) .

test: ## Run the tests (a fake GitHub on httptest; never the real API)
	go test -race ./...

lint: ## Run go vet and golangci-lint
	go vet ./...
	golangci-lint run ./...

tidy-check: ## Fail when go mod tidy would change go.mod or go.sum
	go mod tidy -diff

clean: ## Remove build artifacts
	rm -rf dist

.PHONY: help build test lint tidy-check clean
