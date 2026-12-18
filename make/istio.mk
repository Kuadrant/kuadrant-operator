
##@ Istio

## Targets to help install and configure istio

ISTIO_INSTALL_DIR = config/dependencies/istio
ISTIO_NAMESPACE = istio-system
## installs project sail vs istioctl install
ISTIO_INSTALL_SAIL ?= true
ifeq (false,$(ISTIO_INSTALL_SAIL))
INSTALL_COMMAND=istioctl-install
else
INSTALL_COMMAND=sail-install
endif

# Registry for Istio images: Docker Hub through Google's mirror, like the kind
# node image. Sail's default, gcr.io/istio-release, rejects anonymous pulls with
# 403 Forbidden. Sail reads it from $(ISTIO_INSTALL_DIR)/sail/istio.yaml.
ISTIO_HUB ?= mirror.gcr.io/istio

# istioctl tool
ISTIOCTL ?= $(LOCALBIN)/istioctl
ISTIOCTL_VERSION ?= 1.29.1
ISTIOCTL_V_BINARY := $(LOCALBIN)/istioctl-$(ISTIOCTL_VERSION)

.PHONY: istioctl
istioctl: $(ISTIOCTL_V_BINARY) ## Download istioctl locally if necessary.
$(ISTIOCTL_V_BINARY): $(LOCALBIN)
	$(call go-install-tool,$(ISTIOCTL),istio.io/istio/istioctl/cmd/istioctl,$(ISTIOCTL_VERSION))

.PHONY: istioctl-install
# Images are pinned to ISTIOCTL_VERSION and pulled through mirror.gcr.io: an
# istioctl built from source defaults to gcr.io/istio-testing/pilot:latest, a
# moving development build. `istioctl install` waits for istiod itself.
istioctl-install: istioctl ## Install istio.
	$(ISTIOCTL) install -f $(ISTIO_INSTALL_DIR)/istio-operator.yaml \
		--set hub=$(ISTIO_HUB) --set tag=$(ISTIOCTL_VERSION) -y
	$(MAKE) istio-wait-gatewayclass

.PHONY: istioctl-uninstall
istioctl-uninstall: istioctl ## Uninstall istio.
	$(ISTIOCTL) uninstall -y --purge

SAIL_VERSION = 1.29.1
.PHONY: sail-install
sail-install: helm
	$(HELM) install sail-operator \
		--create-namespace \
		--namespace $(ISTIO_NAMESPACE) \
		--wait \
		--timeout=300s \
		https://github.com/istio-ecosystem/sail-operator/releases/download/$(SAIL_VERSION)/sail-operator-$(SAIL_VERSION).tgz
	kubectl apply -f $(ISTIO_INSTALL_DIR)/sail/istio.yaml
	$(MAKE) istio-wait-ready

# Waits until the Sail Istio CR is Ready (istiod pods ready), then for the
# GatewayClass.
.PHONY: istio-wait-ready
istio-wait-ready:
	kubectl wait --timeout=300s istio/default --for=condition=Ready
	$(MAKE) istio-wait-gatewayclass

# Waits until istiod has created the "istio" GatewayClass and accepted it, so
# that Gateways and tests can use it straight away. Its existence is polled
# because `kubectl wait --for=create` needs kubectl v1.31+, newer than the one
# used in CI.
.PHONY: istio-wait-gatewayclass
istio-wait-gatewayclass:
	@for i in $$(seq 1 60); do \
		kubectl get gatewayclass istio >/dev/null 2>&1 && exit 0; \
		sleep 2; \
	done; \
	echo "timed out waiting for the istio GatewayClass"; exit 1
	kubectl wait --timeout=120s gatewayclass/istio --for=condition=Accepted

.PHONY: sail-uninstall
sail-uninstall: helm
	kubectl delete -f $(ISTIO_INSTALL_DIR)/sail/istio.yaml
	$(HELM) uninstall sail-operator

.PHONY: istio-install
istio-install:
	$(MAKE) $(INSTALL_COMMAND)

.PHONY: deploy-istio-gateway
deploy-istio-gateway: kustomize ## Deploy Gateway API gateway with gatewayclass set to Istio
	$(KUSTOMIZE) build config/dependencies/istio/gateway | kubectl apply -f -

.PHONY: deploy-istio-egress-gateway
deploy-istio-egress-gateway: kustomize ## Deploy Istio egress gateway with ServiceEntry, DestinationRule and HTTPRoute for external service
	$(KUSTOMIZE) build config/dependencies/istio/egress-gateway | kubectl apply -f -
	kubectl wait --timeout=5m -n gateway-system gateway/kuadrant-egressgateway --for=condition=Programmed
	@echo
	@echo "Egress gateway is ready."
	@echo "Deploy a test client: kubectl apply -f examples/egress-gateway/test-client.yaml"
	@echo
