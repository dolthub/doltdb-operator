##@ Development

CLUSTER ?= dolt
KIND_CONFIG ?= hack/manifests/kind/kind.yaml
KIND_CONFIG_CI ?= hack/manifests/kind/kind-ci.yaml

ENV ?= \
	DOLTDB_ENGINE_VERSION=$(DOLTDB_ENGINE_VERSION)

.PHONY: cluster
cluster:
	$(KIND) create cluster --name $(CLUSTER) --config $(KIND_CONFIG)

.PHONY: cluster-ci
cluster-ci:
	if kind get clusters | grep -q "${CLUSTER}"; then \
		echo "Cluster ${CLUSTER} already exists."; \
	else \
		echo "Cluster ${CLUSTER} does not exist. Creating it now..."; \
		$(KIND) create cluster --name $(CLUSTER) --config $(KIND_CONFIG_CI); \
	fi

.PHONY: cluster-delete
cluster-delete:
	$(KIND) delete cluster --name $(CLUSTER)

.PHONY: cluster-ctx
cluster-ctx: ## Sets cluster context.
	$(KUBECTL) config use-context kind-$(CLUSTER)

.PHONY: test-int
test-int: ## Run tests.
	$(ENV) go test ./internal/controller/... -v -ginkgo.v --coverprofile=cover.out --timeout 30m

.PHONY: test
test: ## Run tests.
	CGO_ENABLED=1 go test $$(go list ./...| grep -v /internal/controller) -race -coverprofile cover.out

.PHONY: manifests
manifests: controller-gen ## Generate WebhookConfiguration, ClusterRole and CustomResourceDefinition objects.
	@# Clean the generated directories.
	rm -rf charts/doltdb-operator/generated/*
	rm -rf charts/doltdb-operator-crds/generated/crd/*

	$(CONTROLLER_GEN) rbac:roleName=manager-role crd webhook paths="./..." \
		output:crd:artifacts:config=config/crd/bases \
		output:rbac:artifacts:config=config/rbac \
		output:webhook:artifacts:config=config/webhook

	$(CONTROLLER_GEN) rbac:roleName=manager-role crd webhook paths="./..." \
		output:crd:artifacts:config=charts/doltdb-operator/generated/crd \
		output:rbac:artifacts:config=charts/doltdb-operator/generated/rbac \
		output:webhook:artifacts:config=charts/doltdb-operator/generated/webhook

	@# Copy CRDs to the standalone CRD chart.
	cp charts/doltdb-operator/generated/crd/* charts/doltdb-operator-crds/generated/crd/

.PHONY: generate
generate: controller-gen ## Generate code containing DeepCopy, DeepCopyInto, and DeepCopyObject method implementations.
	$(CONTROLLER_GEN) object:headerFile="hack/boilerplate.go.txt" paths="./..."

.PHONY: fmt
fmt: ## Run go fmt against code.
	go fmt ./...

.PHONY: vet
vet: ## Run go vet against code.
	go vet ./...

.PHONY: lint
lint: golines golangci-lint ## Run golangci-lint linter
	@# Kubebuilder markers are directives; golines comment shortening can split them.
	$(GOLINES) --max-len=140 --tab-len=2 --dry-run --chain-split-dots pkg/ internal/ cmd/ api/
	$(GOLANGCI_LINT) run -v --color always
	

.PHONY: lint-fix
lint-fix: golines golangci-lint add-copyright ## Run golangci-lint linter and perform fixes
	@# Kubebuilder markers are directives; golines comment shortening can split them.
	$(GOLINES) --max-len=140 --tab-len=2 --chain-split-dots --write-output pkg/ internal/ cmd/ api/
	$(GOLANGCI_LINT) run --fix -v


.PHONY: add-copyright
add-copyright:
	find . -name "*.go" -type f ! -path "./vendor/*" | while read file; do \
      if ! grep -q "// Copyright (c) 2025 Electronic Arts Inc. All rights reserved." "$$file"; then \
       (echo "// Copyright (c) 2025 Electronic Arts Inc. All rights reserved."; cat "$$file") > "$$file.tmp" && mv "$$file.tmp" "$$file"; \
      fi \
    done

LOCAL_DEV_CLUSTER := doltdb-local
LOCAL_DEV_KUBECONFIG := .local/kubeconfig
LOCAL_DEV_OPERATOR_IMAGE ?=


ISTIOCTL ?= istioctl
ISTIO_ENABLED ?= false
export ISTIOCTL ISTIO_ENABLED LOCAL_DEV_OPERATOR_IMAGE LOCAL_DEV_DOLTDB_ENGINE_VERSION


# Always targets the local-dev cluster through its isolated kubeconfig, never the current kubectl context.
.PHONY: install-istio
install-istio: export KUBECONFIG := $(LOCAL_DEV_KUBECONFIG)
install-istio: kubectl ## Install Istio in the local-dev cluster and enable sidecar injection for local workloads.
	@test -f "$(LOCAL_DEV_KUBECONFIG)" || { echo "$(LOCAL_DEV_KUBECONFIG) not found; run make local-dev-up first" >&2; exit 1; }
	$(ISTIOCTL) install --set profile=minimal -y
	$(KUBECTL) create namespace doltdb-operator-system --dry-run=client -o yaml | $(KUBECTL) apply -f -
	$(KUBECTL) label namespace doltdb-operator-system istio-injection=enabled --overwrite
	$(KUBECTL) label namespace default istio-injection=enabled --overwrite


.PHONY: local-dev-up
local-dev-up: kubectl ## Start the dedicated local-dev kind cluster and Tilt environment.
	@mkdir -p .local

	@# grep without -q reads all of kind's output, so kind cannot be killed by SIGPIPE and fail the pipefail check.
	$(KIND) get clusters | grep -Fx "$(LOCAL_DEV_CLUSTER)" >/dev/null || $(KIND) create cluster --name "$(LOCAL_DEV_CLUSTER)" --config hack/manifests/kind/kind-local-dev.yaml --kubeconfig "$(LOCAL_DEV_KUBECONFIG)"

	$(KIND) export kubeconfig --name "$(LOCAL_DEV_CLUSTER)" --kubeconfig "$(LOCAL_DEV_KUBECONFIG)"
	KUBECONFIG="$(LOCAL_DEV_KUBECONFIG)" $(KUBECTL) label node "$(LOCAL_DEV_CLUSTER)-worker" node-role.kubernetes.io/worker=worker --overwrite
	KUBECONFIG="$(LOCAL_DEV_KUBECONFIG)" $(TILT) up -f Tiltfile.dev

.PHONY: local-dev-down
local-dev-down: ## Delete the dedicated local-dev cluster; stop Tilt with Ctrl+C first.
	$(KIND) delete cluster --name "$(LOCAL_DEV_CLUSTER)" --kubeconfig "$(LOCAL_DEV_KUBECONFIG)"
	rm -f "$(LOCAL_DEV_KUBECONFIG)"
	rmdir .local 2>/dev/null || true

.PHONY: tilttest
tilttest:
	make cluster-ci CLUSTER=dolttest cluster-ctx CLUSTER=dolttest
	tilt up

.PHONY: tiltci
tiltci: cluster-ctx
	tilt ci

.PHONY: integration-tests-ci
integration-tests-ci: kind install-tilt-ci install-kustomize-ci cluster-ci cluster-ctx
	tilt ci	
