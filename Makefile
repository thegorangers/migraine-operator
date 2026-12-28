# Image URL to use all building/pushing image targets
IMG ?= ghcr.io/thegorangers/migraine-operator:latest

# ko repository for building and pushing images
KO_DOCKER_REPO ?= ghcr.io/thegorangers/migraine-operator

# Get the currently used golang install path (in GOPATH/bin, unless GOBIN is set)
ifeq (,$(shell go env GOBIN))
GOBIN=$(shell go env GOPATH)/bin
else
GOBIN=$(shell go env GOBIN)
endif

# Setting SHELL to bash allows bash commands to be executed by recipes.
# Options are set to exit when a recipe line exits non-zero or a piped command fails.
SHELL = /usr/bin/env bash -o pipefail
.SHELLFLAGS = -ec

.PHONY: all
all: build

##@ General

# The help target prints out all targets with their descriptions organized
# beneath their categories. The categories are represented by '##@' and the
# target descriptions by '##'. The awk command is responsible for reading the
# entire set of makefiles included in this invocation, looking for lines of the
# file as xyz: ## something, and then pretty-format the target and help. Then,
# if there's a line with ##@ something, that gets pretty-printed as a category.
# More info on the usage of ANSI control characters for terminal formatting:
# https://en.wikipedia.org/wiki/ANSI_escape_code#SGR_parameters
# More info on the awk command:
# http://linuxcommand.org/lc3_adv_awk.php

.PHONY: help
help: ## Display this help.
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-15s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)

##@ Development

.PHONY: manifests
manifests: controller-gen ## Generate WebhookConfiguration, ClusterRole and CustomResourceDefinition objects.
	"$(CONTROLLER_GEN)" rbac:roleName=manager-role crd webhook paths="./..." output:crd:artifacts:config=config/crd/bases

.PHONY: generate
generate: controller-gen ## Generate code containing DeepCopy, DeepCopyInto, and DeepCopyObject method implementations.
	"$(CONTROLLER_GEN)" object:headerFile="hack/boilerplate.go.txt" paths="./..."

.PHONY: fmt
fmt: ## Run go fmt against code.
	go fmt ./...

.PHONY: vet
vet: ## Run go vet against code.
	go vet ./...

.PHONY: test
test: manifests generate fmt vet setup-envtest kustomize ## Run tests.
	KUBEBUILDER_ASSETS="$(shell "$(ENVTEST)" use $(ENVTEST_K8S_VERSION) --bin-dir "$(LOCALBIN)" -p path)" go test $$(go list ./... | grep -v /e2e) -coverprofile cover.out
	./hack/test-kustomize.sh
	./hack/verify-docs.sh
	./hack/test-gitleaks.sh
	./hack/test-trivy.sh

.PHONY: scan-manifests
scan-manifests: kustomize ## Render production overlays and scan manifests + Dockerfile with Trivy (set TRIVY=/path/to/trivy).
	./hack/scan-manifests.sh

.PHONY: test-trivy
test-trivy: kustomize ## Verify rendered-manifest Trivy scan and narrow KSV-0114 exception stay fail-closed (REQUIRE_TRIVY=1 in CI).
	./hack/test-trivy.sh

.PHONY: verify-docs
verify-docs: ## Verify documentation examples, referenced commands, links, and condition reasons.
	./hack/verify-docs.sh

.PHONY: scan-secrets
scan-secrets: gitleaks ## Scan full Git history (--all) and current tree with pinned, checksum-verified Gitleaks (redacted).
	./hack/scan-secrets.sh

.PHONY: test-gitleaks
test-gitleaks: gitleaks ## Run positive and negative Gitleaks detection/redaction fixtures.
	./hack/test-gitleaks.sh

.PHONY: test-release-verification
test-release-verification: ## Run positive and negative candidate-verification fixtures.
	./hack/test-release-verification.sh

.PHONY: release-dry-run
release-dry-run: ## Build and verify a candidate locally without pushing images, tags, or releases.
	RELEASE_DRY_RUN_TAG="$(RELEASE_DRY_RUN_TAG)" ./hack/release-dry-run.sh "$(RELEASE_DRY_RUN_DIR)"

.PHONY: scan-deps
scan-deps: govulncheck ## Scan Go dependencies and source for known vulnerabilities with govulncheck.
	$(GOVULNCHECK) ./...

# TODO(user): To use a different vendor for e2e tests, modify the setup under 'tests/e2e'.
# The default setup assumes Kind is pre-installed and builds/loads the Manager Docker image locally.
# CertManager is installed by default; skip with:
# - CERT_MANAGER_INSTALL_SKIP=true
KIND_CLUSTER ?= migraine-operator-test-e2e
OPERATOR_IMG ?= example.com/migraine-operator:v0.0.1
MIGRAINE_IMG ?= migraine-e2e-cli:5f16242
MIGRAINE_CLI_ROOT ?=
MIGRAINE_CLI_REF ?= 5f16242f35df3bdd24fac4e87f68a05d0fd24933
E2E_FOCUS ?=

.PHONY: setup-test-e2e
setup-test-e2e: ## Set up a Kind cluster for e2e tests if it does not exist
	@command -v $(KIND) >/dev/null 2>&1 || { \
		echo "Kind is not installed. Please install Kind manually."; \
		exit 1; \
	}
	@case "$$($(KIND) get clusters)" in \
		*"$(KIND_CLUSTER)"*) \
			echo "Kind cluster '$(KIND_CLUSTER)' already exists. Skipping creation." ;; \
		*) \
			echo "Creating Kind cluster '$(KIND_CLUSTER)'..."; \
			$(KIND) create cluster --name $(KIND_CLUSTER) && \
			mkdir -p "$${TMPDIR:-/tmp}/migraine-e2e-markers" && \
			touch "$${TMPDIR:-/tmp}/migraine-e2e-markers/$(KIND_CLUSTER)" ;; \
	esac

.PHONY: test-e2e
test-e2e: setup-test-e2e manifests generate fmt vet ## Run the e2e tests. Expected an isolated environment using Kind.
	@cache_dir="$${KUBECACHEDIR:-$$(mktemp -d "$${TMPDIR:-/tmp}/migraine-kubecache.XXXXXX")}"; \
	created_cache=""; \
	if [ -z "$${KUBECACHEDIR:-}" ]; then created_cache="$$cache_dir"; fi; \
	trap 'if [ -n "$$created_cache" ]; then rm -rf "$$created_cache"; fi' EXIT; \
	status=0; \
	KIND=$(KIND) KIND_CLUSTER=$(KIND_CLUSTER) \
		OPERATOR_IMG=$(OPERATOR_IMG) MIGRAINE_IMG=$(MIGRAINE_IMG) MIGRAINE_CLI_ROOT=$(MIGRAINE_CLI_ROOT) \
		MIGRAINE_CLI_REF=$(MIGRAINE_CLI_REF) KUBECACHEDIR="$$cache_dir" \
		go test -tags=e2e ./test/e2e/ -v -ginkgo.v -timeout=50m \
		$(if $(E2E_FOCUS),-ginkgo.focus="$(E2E_FOCUS)" -run='$(E2E_FOCUS)|^TestE2E$$',) || status=$$?; \
	marker="$${TMPDIR:-/tmp}/migraine-e2e-markers/$(KIND_CLUSTER)"; \
	if [ -f "$$marker" ]; then \
		$(MAKE) cleanup-test-e2e && rm -f "$$marker" || { rc=$$?; \
			echo "cleanup-test-e2e failed (exit $$rc)" >&2; [ $$status -ne 0 ] || status=$$rc; }; \
	else \
		echo "Leaving Kind cluster '$(KIND_CLUSTER)' untouched: not created by this harness run"; \
	fi; \
	exit $$status

.PHONY: cleanup-test-e2e
cleanup-test-e2e: ## Tear down the Kind cluster used for e2e tests
	@$(KIND) delete cluster --name $(KIND_CLUSTER)

.PHONY: lint
lint: golangci-lint ## Run golangci-lint linter
	"$(GOLANGCI_LINT)" run

.PHONY: lint-fix
lint-fix: golangci-lint ## Run golangci-lint linter and perform fixes
	"$(GOLANGCI_LINT)" run --fix

.PHONY: lint-config
lint-config: golangci-lint ## Verify golangci-lint linter configuration
	"$(GOLANGCI_LINT)" config verify

##@ Build

.PHONY: build
build: manifests generate fmt vet ## Build manager binary.
	go build -o bin/manager ./cmd/

.PHONY: run
run: manifests generate fmt vet ## Run a controller from your host.
	go run ./cmd/

.PHONY: docker-build
docker-build: ## Build docker image with the manager.
	docker build -t ${IMG} .

.PHONY: ko-build
ko-build: ## Build and push multi-arch image with ko.
	KO_DOCKER_REPO=$(KO_DOCKER_REPO) ko build ./cmd/ \
		--bare \
		--platform=linux/amd64,linux/arm64 \
		--tags="$$(echo $(IMG) | sed 's/.*://')" \
		--sbom=spdx

.PHONY: build-installer
build-installer: manifests generate kustomize ## Generate a consolidated YAML with CRDs and deployment.
	mkdir -p dist
	cd config/manager && "$(KUSTOMIZE)" edit set image controller=${IMG}
	"$(KUSTOMIZE)" build config/default > dist/install.yaml

##@ Deployment

ifndef ignore-not-found
  ignore-not-found = false
endif

.PHONY: install
install: manifests kustomize ## Install CRDs into the K8s cluster specified in ~/.kube/config.
	@out="$$( "$(KUSTOMIZE)" build config/crd 2>/dev/null || true )"; \
	if [ -n "$$out" ]; then echo "$$out" | "$(KUBECTL)" apply -f -; else echo "No CRDs to install; skipping."; fi

.PHONY: uninstall
uninstall: manifests kustomize ## Uninstall CRDs from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	@out="$$( "$(KUSTOMIZE)" build config/crd 2>/dev/null || true )"; \
	if [ -n "$$out" ]; then echo "$$out" | "$(KUBECTL)" delete --ignore-not-found=$(ignore-not-found) -f -; else echo "No CRDs to delete; skipping."; fi

.PHONY: deploy
deploy: manifests kustomize ## Deploy controller to the K8s cluster specified in ~/.kube/config.
	cd config/manager && "$(KUSTOMIZE)" edit set image controller=${IMG}
	"$(KUSTOMIZE)" build config/default | "$(KUBECTL)" apply -f -

.PHONY: undeploy
undeploy: kustomize ## Undeploy controller from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	"$(KUSTOMIZE)" build config/default | "$(KUBECTL)" delete --ignore-not-found=$(ignore-not-found) -f -

# Namespaces to watch for the namespaced installation mode.
WATCH_NAMESPACES ?=

.PHONY: deploy-namespaced
deploy-namespaced: manifests kustomize ## Deploy controller scoped to comma-separated WATCH_NAMESPACES (least-privilege namespaced RBAC).
	@test -n "$(WATCH_NAMESPACES)" || { \
		echo "WATCH_NAMESPACES is required (e.g. make deploy-namespaced WATCH_NAMESPACES=app,team-a); use 'make deploy' for cluster-wide." >&2; \
		exit 1; \
	}
	cd config/manager && "$(KUSTOMIZE)" edit set image controller=${IMG}
	@tmp=$$(mktemp -d); trap 'rm -rf "$$tmp"' EXIT; \
	repo_rel=$$(realpath --relative-to="$$tmp" "$(CURDIR)"); \
	mkdir -p "$$tmp/operator"; \
	{ \
		echo "apiVersion: kustomize.config.k8s.io/v1beta1"; \
		echo "kind: Kustomization"; \
		echo "namespace: migraine-operator-system"; \
		echo "namePrefix: migraine-operator-"; \
		echo "resources:"; \
		for r in crd rbac manager webhook; do echo "  - ../$$repo_rel/config/$$r"; done; \
		echo "  - ../$$repo_rel/config/default/metrics_service.yaml"; \
		echo "components:"; \
		echo "  - ../$$repo_rel/config/components/namespaced"; \
		echo "patches:"; \
		for p in manager_metrics_patch.yaml manager_webhook_patch.yaml; do \
			echo "  - path: ../$$repo_rel/config/default/$$p"; \
			echo "    target:"; \
			echo "      kind: Deployment"; \
			echo "      name: controller-manager"; \
		done; \
		echo "  - patch: |-"; \
		echo "      apiVersion: apps/v1"; \
		echo "      kind: Deployment"; \
		echo "      metadata:"; \
		echo "        name: controller-manager"; \
		echo "      spec:"; \
		echo "        template:"; \
		echo "          spec:"; \
		echo "            containers:"; \
		echo "              - name: manager"; \
		echo "                env:"; \
		echo "                  - name: WATCH_NAMESPACES"; \
		echo "                    value: \"$(WATCH_NAMESPACES)\""; \
		echo "    target:"; \
		echo "      kind: Deployment"; \
		echo "      name: controller-manager"; \
	} > "$$tmp/operator/kustomization.yaml"; \
	"$(KUSTOMIZE)" build --load-restrictor=LoadRestrictionsNone "$$tmp/operator" | "$(KUBECTL)" apply -f -; \
	for ns in $$(echo "$(WATCH_NAMESPACES)" | tr ', ' ' '); do \
		test -n "$$ns" || continue; \
		mkdir -p "$$tmp/ns-$$ns"; \
		{ \
			echo "apiVersion: kustomize.config.k8s.io/v1beta1"; \
			echo "kind: Kustomization"; \
			echo "namespace: $$ns"; \
			echo "namePrefix: migraine-operator-"; \
			echo "resources:"; \
			echo "  - ../$$repo_rel/config/components/namespaced/role.yaml"; \
			echo "  - ../$$repo_rel/config/components/namespaced/role_binding.yaml"; \
			echo "patches:"; \
			echo "  - target:"; \
			echo "      kind: RoleBinding"; \
			echo "      name: manager-working-rolebinding"; \
			echo "    patch: |-"; \
			echo "      - op: replace"; \
			echo "        path: /subjects/0/namespace"; \
			echo "        value: migraine-operator-system"; \
			echo "      - op: replace"; \
			echo "        path: /subjects/0/name"; \
			echo "        value: migraine-operator-controller-manager"; \
		} > "$$tmp/ns-$$ns/kustomization.yaml"; \
		"$(KUSTOMIZE)" build --load-restrictor=LoadRestrictionsNone "$$tmp/ns-$$ns" | "$(KUBECTL)" apply -f -; \
	done

##@ Dependencies

## Location to install dependencies to
LOCALBIN ?= $(shell pwd)/bin
$(LOCALBIN):
	mkdir -p "$(LOCALBIN)"

## Tool Binaries
KUBECTL ?= kubectl
KIND ?= kind
KUSTOMIZE ?= $(LOCALBIN)/kustomize
CONTROLLER_GEN ?= $(LOCALBIN)/controller-gen
ENVTEST ?= $(LOCALBIN)/setup-envtest
GOLANGCI_LINT = $(LOCALBIN)/golangci-lint

## Tool Versions
KUSTOMIZE_VERSION ?= v5.8.3
CONTROLLER_TOOLS_VERSION ?= v0.23.0

#ENVTEST_VERSION is the version of controller-runtime release branch to fetch the envtest setup script (i.e. release-0.20)
ENVTEST_VERSION ?= $(shell v='$(call gomodver,sigs.k8s.io/controller-runtime)'; \
  [ -n "$$v" ] || { echo "Set ENVTEST_VERSION manually (controller-runtime replace has no tag)" >&2; exit 1; }; \
  printf '%s\n' "$$v" | sed -E 's/^v?([0-9]+)\.([0-9]+).*/release-\1.\2/')

#ENVTEST_K8S_VERSION is the version of Kubernetes to use for setting up ENVTEST binaries (i.e. 1.31)
ENVTEST_K8S_VERSION ?= $(shell v='$(call gomodver,k8s.io/api)'; \
  [ -n "$$v" ] || { echo "Set ENVTEST_K8S_VERSION manually (k8s.io/api replace has no tag)" >&2; exit 1; }; \
  printf '%s\n' "$$v" | sed -E 's/^v?[0-9]+\.([0-9]+).*/1.\1/')

GOLANGCI_LINT_VERSION ?= v2.16.0
GOVULNCHECK_VERSION ?= v1.11.0
GOVULNCHECK ?= $(LOCALBIN)/govulncheck
GITLEAKS_VERSION ?= v8.30.1
GITLEAKS ?= $(LOCALBIN)/gitleaks

.PHONY: gitleaks
gitleaks: ## Install pinned, checksum-verified Gitleaks CLI locally if necessary.
	@GITLEAKS_VERSION="$(GITLEAKS_VERSION:v%=%)" ./hack/install-gitleaks.sh "$(LOCALBIN)" >/dev/null

RELEASE_DRY_RUN_TAG ?= v2.0.0-rc.1
RELEASE_DRY_RUN_DIR ?=

.PHONY: govulncheck
govulncheck: $(GOVULNCHECK) ## Download govulncheck locally if necessary.
$(GOVULNCHECK): $(LOCALBIN)
	$(call go-install-tool,$(GOVULNCHECK),golang.org/x/vuln/cmd/govulncheck,$(GOVULNCHECK_VERSION))
.PHONY: kustomize
kustomize: $(KUSTOMIZE) ## Download kustomize locally if necessary.
$(KUSTOMIZE): $(LOCALBIN)
	$(call go-install-tool,$(KUSTOMIZE),sigs.k8s.io/kustomize/kustomize/v5,$(KUSTOMIZE_VERSION))

.PHONY: controller-gen
controller-gen: $(CONTROLLER_GEN) ## Download controller-gen locally if necessary.
$(CONTROLLER_GEN): $(LOCALBIN)
	$(call go-install-tool,$(CONTROLLER_GEN),sigs.k8s.io/controller-tools/cmd/controller-gen,$(CONTROLLER_TOOLS_VERSION))

.PHONY: setup-envtest
setup-envtest: envtest ## Download the binaries required for ENVTEST in the local bin directory.
	@echo "Setting up envtest binaries for Kubernetes version $(ENVTEST_K8S_VERSION)..."
	@"$(ENVTEST)" use $(ENVTEST_K8S_VERSION) --bin-dir "$(LOCALBIN)" -p path || { \
		echo "Error: Failed to set up envtest binaries for version $(ENVTEST_K8S_VERSION)."; \
		exit 1; \
	}

.PHONY: envtest
envtest: $(ENVTEST) ## Download setup-envtest locally if necessary.
$(ENVTEST): $(LOCALBIN)
	$(call go-install-tool,$(ENVTEST),sigs.k8s.io/controller-runtime/tools/setup-envtest,$(ENVTEST_VERSION))

.PHONY: golangci-lint
golangci-lint: $(GOLANGCI_LINT) ## Download golangci-lint locally if necessary.
$(GOLANGCI_LINT): $(LOCALBIN)
	$(call go-install-tool,$(GOLANGCI_LINT),github.com/golangci/golangci-lint/v2/cmd/golangci-lint,$(GOLANGCI_LINT_VERSION))
	@test -f .custom-gcl.yml && { \
		echo "Building custom golangci-lint with plugins..." && \
		$(GOLANGCI_LINT) custom --destination $(LOCALBIN) --name golangci-lint-custom && \
		mv -f $(LOCALBIN)/golangci-lint-custom $(GOLANGCI_LINT); \
	} || true

# go-install-tool will 'go install' any package with custom target and name of binary, if it doesn't exist
# $1 - target path with name of binary
# $2 - package url which can be installed
# $3 - specific version of package
define go-install-tool
@[ -f "$(1)-$(3)" ] && [ "$$(readlink -- "$(1)" 2>/dev/null)" = "$(1)-$(3)" ] || { \
set -e; \
package=$(2)@$(3) ;\
echo "Downloading $${package}" ;\
rm -f "$(1)" ;\
GOBIN="$(LOCALBIN)" go install $${package} ;\
mv "$(LOCALBIN)/$$(basename "$(1)")" "$(1)-$(3)" ;\
} ;\
ln -sf "$$(realpath "$(1)-$(3)")" "$(1)"
endef

define gomodver
$(shell go list -m -f '{{if .Replace}}{{.Replace.Version}}{{else}}{{.Version}}{{end}}' $(1) 2>/dev/null)
endef

.PHONY: build-migrainectl
build-migrainectl: ## Build migrainectl CLI binary.
	go build -o bin/migrainectl ./cmd/migrainectl
