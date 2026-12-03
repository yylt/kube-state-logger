SHELL := /bin/bash
.SHELLFLAGS := -eu -o pipefail -c
.DEFAULT_GOAL := help

GO ?= go
DOCKER ?= docker
KIND ?= kind
KUBECTL ?= kubectl
REGISTRY ?= ghcr.io/yylt
TAG ?= dev
IMAGE ?= $(REGISTRY)/kube-state-logger:$(TAG)
GOARCH ?= $(shell $(GO) env GOARCH)
PLATFORMS ?= linux/amd64,linux/arm64
IMAGE_BUILD_ARGS = --build-arg "GO_IMAGE=$(GO_IMAGE)" --build-arg "RUNTIME_IMAGE=$(RUNTIME_IMAGE)" --build-arg "GOPROXY=$(GOPROXY)"
GO_IMAGE ?= golang:1.26.0-bookworm
RUNTIME_IMAGE ?= busybox:1.36
GOPROXY ?= https://goproxy.cn,direct
KIND_CLUSTER_NAME ?= ksl-e2e
KIND_NODE_IMAGE ?= kindest/node:v1.36.4@sha256:099e049362a1526b2db71494e1947aae99bd16290d7c895f2b7ea312e3cbfaed
ARTIFACTS ?= $(CURDIR)/artifacts
KEEP_E2E_CLUSTER ?= false

.PHONY: help build fmt fmt-check test race vet verify-mod config-check ci image image-push e2e benchmark scripts-check docker-build docker-build-amd64 docker-build-arm64 docker-push docker-buildx
help: ## List available targets
	@awk 'BEGIN {FS = ":.*## "} /^[a-zA-Z0-9_-]+:.*## / {printf "%-18s %s\n", $$1, $$2}' $(MAKEFILE_LIST)

build: ## Build static binary into bin/
	CGO_ENABLED=0 $(GO) build -mod=readonly -trimpath -ldflags='-s -w' -o bin/kube-state-logger ./cmd/kube-state-logger

fmt: ## Format Go source
	dirs="$$($(GO) list -f '{{.Dir}}' ./...)"; gofmt -w $$dirs

fmt-check: ## Reject unformatted Go source without changing it
	@dirs="$$($(GO) list -f '{{.Dir}}' ./...)"; files="$$(gofmt -l $$dirs)"; if [[ -n "$$files" ]]; then printf '%s\n' "$$files"; exit 1; fi

test: ## Run unit and HTTP protocol fixture tests with coverage
	mkdir -p "$(ARTIFACTS)"
	$(GO) test -mod=readonly -count=1 -coverprofile="$(ARTIFACTS)/coverage.out" ./...

race: ## Run race detector (requires C compiler)
	CGO_ENABLED=1 $(GO) test -mod=readonly -race -count=1 ./...

vet: ## Run Go static analysis
	$(GO) vet -mod=readonly ./...

verify-mod: ## Check dependency integrity and tidy state without modifying files
	$(GO) mod verify
	$(GO) mod tidy -diff

config-check: build ## Validate shipped YAML and CEL without API access
	./bin/kube-state-logger -config configs/default.yaml -check-config

scripts-check: ## Check E2E shell syntax and JSON assertion self-tests
	bash -n hack/e2e.sh
	python3 test/e2e/check.py --self-test

ci: fmt-check verify-mod vet test race config-check scripts-check ## Run the same checks locally and in GitHub CI

image: docker-build ## Build single-arch image locally (alias for docker-build)

docker-build: ## Build single-arch image locally; never push
	$(DOCKER) build --platform linux/$(GOARCH) $(IMAGE_BUILD_ARGS) -t "$(IMAGE)" .

docker-build-amd64: ## Build linux/amd64 image locally
	$(MAKE) docker-build GOARCH=amd64

docker-build-arm64: ## Build linux/arm64 image locally
	$(MAKE) docker-build GOARCH=arm64

image-push: ## Push an already built image (explicit opt-in)
	$(DOCKER) push "$(IMAGE)"

docker-push: docker-build ## Build and push single-arch image
	$(DOCKER) push "$(IMAGE)"

docker-buildx: ## Build and push multi-arch image (default amd64 + arm64)
	$(DOCKER) buildx build --platform $(PLATFORMS) $(IMAGE_BUILD_ARGS) -t "$(IMAGE)" --push .

e2e: image ## Create isolated kind cluster, test deployment/logs/failover, then delete it
	DOCKER="$(DOCKER)" KIND="$(KIND)" KUBECTL="$(KUBECTL)" IMAGE="$(IMAGE)" KIND_CLUSTER_NAME="$(KIND_CLUSTER_NAME)" KIND_NODE_IMAGE="$(KIND_NODE_IMAGE)" ARTIFACTS="$(ARTIFACTS)/e2e" KEEP_E2E_CLUSTER="$(KEEP_E2E_CLUSTER)" bash hack/e2e.sh

benchmark: ## Run short synthetic replay (not API capacity certification)
	$(GO) test ./internal/collector -run '^$$' -bench BenchmarkReplay -benchmem
