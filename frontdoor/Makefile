MODULE        := git.quadra.lan/quadra/k8s
BIN_DIR       ?= bin
CONTROLLER_GEN_VERSION ?= v0.16.5
CRD_OUTPUT    ?= config/crd/bases
RBAC_OUTPUT   ?= config/rbac

GO ?= go

.PHONY: all
all: build

.PHONY: build
build:
	mkdir -p $(BIN_DIR)
	$(GO) build -o $(BIN_DIR)/ingress-wg-controller ./cmd/ingress-wg-controller
	$(GO) build -o $(BIN_DIR)/ingress-wg-frontdoor ./cmd/ingress-wg-frontdoor

.PHONY: test
test:
	$(GO) test ./...

.PHONY: fmt
fmt:
	$(GO) fmt ./...

.PHONY: vet
vet:
	$(GO) vet ./...

.PHONY: tidy
tidy:
	$(GO) mod tidy

## generate runs deepcopy generation for the API types.
.PHONY: generate
generate:
	$(GO) run sigs.k8s.io/controller-tools/cmd/controller-gen@$(CONTROLLER_GEN_VERSION) \
		object paths=./api/...

## manifests generates CRD manifests and RBAC roles from markers.
.PHONY: manifests
manifests:
	$(GO) run sigs.k8s.io/controller-tools/cmd/controller-gen@$(CONTROLLER_GEN_VERSION) \
		crd:crdVersions=v1 rbac:roleName=ingress-wg-controller \
		paths=./api/... paths=./internal/... \
		output:crd:artifacts:config=$(CRD_OUTPUT) output:rbac:artifacts:config=$(RBAC_OUTPUT)

## install-crd applies the generated CRD to the cluster pointed at by KUBECONFIG.
.PHONY: install-crd
install-crd:
	kubectl apply -f $(CRD_OUTPUT)

## sample deploys the example Frontdoor.
.PHONY: sample
sample:
	kubectl apply -f config/samples/quadra_iq_v1alpha1_frontdoor.yaml

## run-controller runs the controller locally against the current kubeconfig.
## Requires DO_API_KEY in the environment (credentials live in ../gitops/.env).
.PHONY: run-controller
run-controller:
	@test -n "$$DO_API_KEY" || { echo "DO_API_KEY not set — try: set -a && source ../gitops/.env && set +a" >&2; exit 1; }
	$(GO) run ./cmd/ingress-wg-controller --dns-zones quadra.cafe

## run-frontdoor starts a local frontdoor edge with demo branding.
.PHONY: run-frontdoor
run-frontdoor:
	$(GO) run ./cmd/ingress-wg-frontdoor \
		-domain acme.quadra.iq \
		-brand-name Acme \
		-caption "Welcome to the Acme control plane" \
		-color "#0f766e" \
		-redirect-url https://quadra.lan \
		-mesh-cidrs 10.0.0.0/8

## run-frontdoor-watch runs the edge locally in cluster watch mode
## (serves whatever Frontdoor CRs exist; heartbeats every 5s).
.PHONY: run-frontdoor-watch
run-frontdoor-watch:
	$(GO) run ./cmd/ingress-wg-frontdoor --watch \
		-mesh-cidrs 127.0.0.1/32 -heartbeat-interval 5s

.PHONY: clean
clean:
	rm -rf $(BIN_DIR)
