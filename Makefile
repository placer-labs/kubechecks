# Makefile for kubechecks
# Replaces Earthly build system with Docker Buildx + native Go tooling

.PHONY: help build build-debug build-multiarch push-multiarch test lint vulncheck fmt validate ci clean setup-buildx

# Default target
.DEFAULT_GOAL := help

# ============================================================================
# Version Management - Read from .tool-versions
# ============================================================================

# Parse .tool-versions file for tool versions
GOLANG_VERSION := $(shell grep '^golang ' .tool-versions | awk '{print $$2}')
GOLANGCI_LINT_VERSION := $(shell grep '^golangci-lint ' .tool-versions | awk '{print $$2}')
HELM_VERSION := $(shell grep '^helm ' .tool-versions | awk '{print $$2}')
# Alpine is not a tool, so its version lives in the Dockerfile ARG default.
ALPINE_VERSION := $(shell sed -n 's/^ARG ALPINE_VERSION=//p' Dockerfile)

# ============================================================================
# Git Information
# ============================================================================

GIT_COMMIT := $(shell git rev-parse --short HEAD)
GIT_TAG := $(shell git describe --tags --always --dirty 2>/dev/null || echo "dev")
GIT_BRANCH := $(shell git rev-parse --abbrev-ref HEAD)

# ============================================================================
# Build Configuration
# ============================================================================

# Docker image configuration
IMAGE_NAME ?= kubechecks
IMAGE_TAG ?= $(GIT_COMMIT)
IMAGE_REGISTRY ?= ghcr.io/zapier

# Full image reference
IMAGE_REF := $(IMAGE_REGISTRY)/$(IMAGE_NAME):$(IMAGE_TAG)
IMAGE_LATEST := $(IMAGE_REGISTRY)/$(IMAGE_NAME):latest

# Build platforms for multi-arch
PLATFORMS := linux/amd64,linux/arm64

# Docker Buildx builder name
BUILDER_NAME := kubechecks-builder

# Cache configuration for GitHub Actions
CACHE_FROM ?= type=registry,ref=$(IMAGE_REGISTRY)/$(IMAGE_NAME):buildcache
CACHE_TO ?= type=registry,ref=$(IMAGE_REGISTRY)/$(IMAGE_NAME):buildcache,mode=max

# For GitHub Actions, use GHA cache
ifdef GITHUB_ACTIONS
	CACHE_FROM = type=gha
	CACHE_TO = type=gha,mode=max
endif

# ============================================================================
# Help Target
# ============================================================================

help: ## Show this help message
	@echo "kubechecks Makefile - Docker Buildx Build System"
	@echo ""
	@echo "Configuration:"
	@echo "  GOLANG_VERSION:        $(GOLANG_VERSION)"
	@echo "  GOLANGCI_LINT_VERSION: $(GOLANGCI_LINT_VERSION)"
	@echo "  GIT_COMMIT:            $(GIT_COMMIT)"
	@echo "  GIT_TAG:               $(GIT_TAG)"
	@echo "  IMAGE_REF:             $(IMAGE_REF)"
	@echo ""
	@echo "Usage:"
	@echo "  make <target>"
	@echo ""
	@echo "Targets:"
	@awk 'BEGIN {FS = ":.*##"; printf ""} /^[a-zA-Z_-]+:.*?##/ { printf "  \033[36m%-20s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)

# ============================================================================
# Docker Buildx Setup
# ============================================================================

setup-buildx: ## Setup Docker Buildx builder
	@echo "==> Setting up Docker Buildx builder..."
	@docker buildx inspect $(BUILDER_NAME) >/dev/null 2>&1 || \
		docker buildx create --name $(BUILDER_NAME) --driver docker-container --bootstrap --use
	@docker buildx inspect --bootstrap

# ============================================================================
# Build Targets
# ============================================================================

build: setup-buildx ## Build single-platform production image (local architecture)
	@echo "==> Building production image for local platform..."
	docker buildx build \
		--builder $(BUILDER_NAME) \
		--target production \
		--build-arg GOLANG_VERSION=$(GOLANG_VERSION) \
		--build-arg ALPINE_VERSION=$(ALPINE_VERSION) \
		--build-arg GIT_COMMIT=$(GIT_COMMIT) \
		--build-arg GIT_TAG=$(GIT_TAG) \
		--tag $(IMAGE_NAME):$(IMAGE_TAG) \
		--tag $(IMAGE_NAME):latest \
		--load \
		.
	@echo ""
	@echo "==> Build complete!"
	@echo "    Image: $(IMAGE_NAME):$(IMAGE_TAG)"
	@docker images $(IMAGE_NAME):$(IMAGE_TAG) --format "    Size:  {{.Size}}"

build-debug: setup-buildx ## Build debug image with delve for local development
	@echo "==> Building debug image with delve..."
	docker buildx build \
		--builder $(BUILDER_NAME) \
		--target debug \
		--build-arg GOLANG_VERSION=$(GOLANG_VERSION) \
		--build-arg ALPINE_VERSION=$(ALPINE_VERSION) \
		--build-arg GIT_COMMIT=$(GIT_COMMIT) \
		--build-arg GIT_TAG=$(GIT_TAG) \
		--tag $(IMAGE_NAME):debug \
		--tag $(IMAGE_NAME):$(IMAGE_TAG) \
		--load \
		.
	@echo ""
	@echo "==> Debug build complete!"
	@echo "    Image: $(IMAGE_NAME):debug"
	@echo "    Image: $(IMAGE_NAME):$(IMAGE_TAG)"
	@echo "    Debug port: 2345"

build-multiarch: setup-buildx ## Build multi-architecture images (amd64 + arm64)
	@echo "==> Building multi-arch images for $(PLATFORMS)..."
	docker buildx build \
		--builder $(BUILDER_NAME) \
		--platform $(PLATFORMS) \
		--target production \
		--build-arg GOLANG_VERSION=$(GOLANG_VERSION) \
		--build-arg ALPINE_VERSION=$(ALPINE_VERSION) \
		--build-arg GIT_COMMIT=$(GIT_COMMIT) \
		--build-arg GIT_TAG=$(GIT_TAG) \
		--tag $(IMAGE_REF) \
		--cache-from=$(CACHE_FROM) \
		--cache-to=$(CACHE_TO) \
		.
	@echo ""
	@echo "==> Multi-arch build complete (not loaded locally)"
	@echo "    Platforms: $(PLATFORMS)"
	@echo "    Use 'make push-multiarch' to build and push"

push-multiarch: setup-buildx ## Build and push multi-architecture images to registry
	@echo "==> Building and pushing multi-arch images..."
	docker buildx build \
		--builder $(BUILDER_NAME) \
		--platform $(PLATFORMS) \
		--target production \
		--build-arg GOLANG_VERSION=$(GOLANG_VERSION) \
		--build-arg ALPINE_VERSION=$(ALPINE_VERSION) \
		--build-arg GIT_COMMIT=$(GIT_COMMIT) \
		--build-arg GIT_TAG=$(GIT_TAG) \
		--tag $(IMAGE_REF) \
		--tag $(IMAGE_LATEST) \
		--cache-from=$(CACHE_FROM) \
		--cache-to=$(CACHE_TO) \
		--push \
		.
	@echo ""
	@echo "==> Images pushed successfully!"
	@echo "    $(IMAGE_REF)"
	@echo "    $(IMAGE_LATEST)"

# ============================================================================
# Go Targets
# ============================================================================

test: ## Run Go tests
	@echo "==> Running Go tests..."
	go test -v -race -timeout 5m ./...

# ============================================================================
# End-to-end tests (kind)
# ============================================================================

E2E_CLUSTER ?= kubechecks-e2e

.PHONY: e2e e2e-up e2e-test e2e-logs e2e-down

e2e: ## Run the e2e suite on a kind cluster (E2E_KEEP_CLUSTER=1 keeps the cluster)
	@E2E_CLUSTER=$(E2E_CLUSTER) e2e/scripts/run.sh

e2e-up: ## Create/update the e2e kind cluster without running the tests (E2E_SKIP_BUILD=1 reuses images)
	@E2E_CLUSTER=$(E2E_CLUSTER) e2e/scripts/setup.sh

e2e-test: ## Run the e2e tests against a cluster from e2e-up
	go test -tags e2e -count=1 -timeout 20m -v ./e2e/...

e2e-logs: ## Collect e2e logs and the fake GitHub's recorded calls into e2e/.state/artifacts
	@E2E_CLUSTER=$(E2E_CLUSTER) e2e/scripts/collect.sh

e2e-down: ## Delete the e2e kind cluster
	kind delete cluster --name $(E2E_CLUSTER)

test-coverage: ## Run Go tests with coverage
	@echo "==> Running Go tests with coverage..."
	go test -v -race -coverprofile=coverage.out -covermode=atomic ./...
	@echo ""
	@echo "==> Coverage summary:"
	@go tool cover -func=coverage.out | tail -1

lint: ## Run golangci-lint
	@echo "==> Running golangci-lint..."
	@which golangci-lint >/dev/null 2>&1 || \
		(echo "Error: golangci-lint not found. Install with: go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v$(GOLANGCI_LINT_VERSION)" && exit 1)
	@installed=$$(golangci-lint version --short 2>/dev/null); [ "$$installed" = "$(GOLANGCI_LINT_VERSION)" ] || \
		echo "⚠️  golangci-lint $$installed differs from .tool-versions ($(GOLANGCI_LINT_VERSION)); run make dev-setup"
	golangci-lint run --timeout 15m --verbose

vulncheck: ## Fail on vulnerable functions the code calls (see hacks/govulncheck.sh)
	./hacks/govulncheck.sh

fmt: ## Format Go code
	@echo "==> Formatting Go code..."
	go fmt ./...
	@echo "==> Checking for Go file formatting changes..."
	@git diff --exit-code -- '*.go' ':!vendor/' || (echo "Error: Code formatting changed files. Please commit the changes." && exit 1)

validate: ## Validate Go code with go vet
	@echo "==> Running go vet..."
	go vet ./...

tidy: ## Run go mod tidy
	@echo "==> Running go mod tidy..."
	go mod tidy
	@git diff --exit-code go.mod go.sum || \
		(echo "Warning: go.mod or go.sum changed. Please commit the changes." && exit 1)

rebuild-docs: ## Rebuild documentation from code
	@echo "==> Rebuilding documentation..."
	go run hacks/env-to-docs.go
	@echo "==> Documentation regenerated: docs/usage.md"

# ============================================================================
# CI Target
# ============================================================================

ci: fmt lint test ## Run full CI pipeline (fmt, lint, test)
	@echo ""
	@echo "==> ✅ All CI checks passed!"

# ============================================================================
# Helm Targets
# ============================================================================

test-helm: ## Run helm chart tests (requires helm, chart-testing)
	@echo "==> Testing Helm charts..."
	@which ct >/dev/null 2>&1 || \
		(echo "Error: chart-testing (ct) not found. Install from: https://github.com/helm/chart-testing" && exit 1)
	ct lint --config ./.github/ct.yaml ./charts

# ============================================================================
# Utility Targets
# ============================================================================

clean: ## Clean up build artifacts and Docker images
	@echo "==> Cleaning up..."
	rm -f coverage.out
	docker rmi $(IMAGE_NAME):$(IMAGE_TAG) 2>/dev/null || true
	docker rmi $(IMAGE_NAME):latest 2>/dev/null || true
	docker rmi $(IMAGE_NAME):debug 2>/dev/null || true
	@echo "==> Clean complete"

clean-cache: ## Clean Docker buildx cache
	@echo "==> Cleaning Docker buildx cache..."
	docker buildx prune -f
	@echo "==> Cache cleaned"

inspect: build ## Inspect the built image
	@echo "==> Image details:"
	@docker images $(IMAGE_NAME):$(IMAGE_TAG) --format "table {{.Repository}}\t{{.Tag}}\t{{.Size}}"
	@echo ""
	@echo "==> Image layers:"
	@docker history $(IMAGE_NAME):$(IMAGE_TAG) --no-trunc --format "table {{.Size}}\t{{.CreatedBy}}" | head -20

run: build ## Build and run the image locally
	@echo "==> Running $(IMAGE_NAME):$(IMAGE_TAG)..."
	docker run --rm -it $(IMAGE_NAME):$(IMAGE_TAG) help

version: ## Show version information
	@echo "Git Commit: $(GIT_COMMIT)"
	@echo "Git Tag:    $(GIT_TAG)"
	@echo "Git Branch: $(GIT_BRANCH)"
	@echo "Golang:     $(GOLANG_VERSION)"
	@echo "Alpine:     $(ALPINE_VERSION)"

# ============================================================================
# Development Targets
# ============================================================================

dev-setup: ## Setup development environment
	@echo "==> Setting up development environment..."
	@echo "Checking required tools..."
	@which go >/dev/null 2>&1 || (echo "Error: Go not installed" && exit 1)
	@which docker >/dev/null 2>&1 || (echo "Error: Docker not installed" && exit 1)
	@echo "✅ Go version: $$(go version)"
	@echo "✅ Docker version: $$(docker --version)"
	@echo ""
	@echo "Installing Go tools..."
	@installed=$$(golangci-lint version --short 2>/dev/null); \
	if [ "$$installed" = "$(GOLANGCI_LINT_VERSION)" ]; then \
		echo "✅ golangci-lint $$installed already installed"; \
	else \
		if [ -n "$$installed" ]; then echo "golangci-lint $$installed on PATH, .tool-versions wants $(GOLANGCI_LINT_VERSION)"; fi; \
		echo "Installing golangci-lint@v$(GOLANGCI_LINT_VERSION)..."; \
		go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v$(GOLANGCI_LINT_VERSION) && \
		echo "✅ golangci-lint installed" && \
		if [ "$$(golangci-lint version --short 2>/dev/null)" != "$(GOLANGCI_LINT_VERSION)" ]; then \
			echo "⚠️  another golangci-lint comes first on PATH: $$(command -v golangci-lint)"; \
		fi; \
	fi
	@echo ""
	@echo "==> Development environment ready!"

# ============================================================================
# Quick Reference
# ============================================================================

## Common workflows:
##   Local build:      make build
##   Run tests:        make test
##   Run CI checks:    make ci
##   Debug build:      make build-debug
##   Multi-arch:       make build-multiarch
##   Push to registry: make push-multiarch
