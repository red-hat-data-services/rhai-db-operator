# Manifest lint profile registry for kube-linter.
#
# Include from the root Makefile (GNU Make):
#
#     include hack/lint-manifests.mk
#
# One explicit target per deployment context calls the generic engine
# (hack/lint-manifests.sh), which lints exactly one profile per
# invocation and never changes when profiles change. Targets are
# enumerated — not a pattern rule — so a mistyped profile name fails
# with "No rule to make target" instead of linting nothing.
#
# Per-profile failure level: findings fail by default. To make one
# profile advisory (findings warn; operational errors still fail), set a
# target-specific variable next to its target — the same override governs
# local and CI runs — with the rationale and re-arm path (delete the
# override line; tracking issue) in a comment. The export is required:
# without it the override only reaches the recipe when the variable
# already came from make's environment, so a plain local run would
# silently stay strict:
#
#     # Vendored manifests; fixes are upstream (tracked in ISSUE-1).
#     # Re-arm: delete the override line.
#     # lint-manifests/vendored-rhai: export KUBE_LINTER_FAIL_ON_FINDINGS = false
#
# Renderer pins (the engine records provenance from these invocations):
# - Kustomize reuses the repository's KUSTOMIZE_VERSION; the module path is
#   .../v5, so the pin must stay a v5.x version (Go rejects /v5 with v4.x).
# - Helm charts render with pinned Helm 4 (helm.sh/helm/v4/cmd/helm@v4.3.2),
#   not the repository's v3.19.0 chartgen/lint pin: rendering and linting
#   use separate lanes. Both were verified to produce content-identical
#   chart renders for this repository (2026-12-16 assessment).
# - The operand profiles render assets/manifests/internal through the
#   repository's own renderer (pkg/postgres/instance.Resources) via
#   test/manifest-lint/render, with representative values documented there.

# Profile names are lowercase alphanumeric segments with hyphens or
# underscores, optionally slash-separated (overlays/prod): CI validates
# this shape before using a profile name, so a name outside it fails
# the workflow instead of linting.
LINT_PROFILES := kustomize-default kustomize-openshift chart-default chart-openshift operand-tls operand-notls

.PHONY: lint-manifests print-lint-profiles $(addprefix lint-manifests/,$(LINT_PROFILES))

# config/default is the complete vanilla install bundle: the make deploy
# target renders it, and cmd/chartgen feeds it into config/chart.
lint-manifests/kustomize-default:
	bash ./hack/lint-manifests.sh kustomize-default config/default/kustomization.yaml \
	  sigs.k8s.io/kustomize/kustomize/v5@$(KUSTOMIZE_VERSION) build --enable-helm config/default

# config/openshift ships the OpenShift-only install-time SCC bundle that
# cmd/chartgen merges into the chart; linted standalone so its objects are
# assessed even where a chart profile gates them behind capabilities.
lint-manifests/kustomize-openshift:
	bash ./hack/lint-manifests.sh kustomize-openshift config/openshift/kustomization.yaml \
	  sigs.k8s.io/kustomize/kustomize/v5@$(KUSTOMIZE_VERSION) build --enable-helm config/openshift

# chart-default reproduces the documented standalone install (README
# "Installing this chart"): helm install opendatahub-db-operator config/chart
# --create-namespace --namespace odh-db-operator-system. Deployment-only
# flags (--create-namespace) are not render-relevant; --include-crds keeps
# chart CRDs in the lint corpus (Helm 4 defaults it off).
lint-manifests/chart-default:
	bash ./hack/lint-manifests.sh chart-default config/chart/Chart.yaml \
	  helm.sh/helm/v4/cmd/helm@v4.3.2 template opendatahub-db-operator config/chart \
	  --namespace odh-db-operator-system --include-crds

# chart-openshift adds security.openshift.io/v1 to the template
# capabilities, matching an install on OpenShift (the ODH operator deploys
# this chart on OpenShift clusters). That renders the SCC bundle, the
# ServiceMonitor, and the serviceCA-annotated ConfigMap that the vanilla
# profile gates off.
lint-manifests/chart-openshift:
	bash ./hack/lint-manifests.sh chart-openshift config/chart/Chart.yaml \
	  helm.sh/helm/v4/cmd/helm@v4.3.2 template opendatahub-db-operator config/chart \
	  --namespace odh-db-operator-system --include-crds \
	  --api-versions security.openshift.io/v1

# operand-tls renders the Internal PostgreSQL backend templates with TLS
# enabled (cert-manager-managed issuer, client-auth config present) — the
# shape a default provider takes on a cluster with cert-manager.
lint-manifests/operand-tls:
	bash ./hack/lint-manifests.sh operand-tls assets/manifests/internal/statefulset.yaml.tmpl \
	  ./test/manifest-lint/render tls

# operand-notls renders the same templates with TLS not configured — the
# sslmode-disable path (ARCHITECTURE.md "Lifecycle and security boundaries").
lint-manifests/operand-notls:
	bash ./hack/lint-manifests.sh operand-notls assets/manifests/internal/statefulset.yaml.tmpl \
	  ./test/manifest-lint/render notls

lint-manifests: ## Lint every manifest profile (all run; fails afterwards)
	@failed=0; for profile in $(LINT_PROFILES); do \
	  $(MAKE) --no-print-directory lint-manifests/$$profile || failed=1; done; exit $$failed

# CI discovers its matrix from this target: the workflow converts the
# output to a JSON matrix object. The contract — one plain profile per
# line, nothing else — is load-bearing.
print-lint-profiles: ## Print the lint profile list, one per line
	@printf '%s\n' $(LINT_PROFILES)
