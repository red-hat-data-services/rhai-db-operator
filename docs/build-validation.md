---
description: PR build-validation lane for the Konflux-built operator image and module chart; contracts, commands, skip rules, and coverage limits
audience: [human, ai]
load: When changing the Containerfile, .tekton PipelineRuns, the module chart, or the build-validation lane
---

# Build validation

The [PR Build Validation workflow](../.github/workflows/pr-build-validation.yml)
validates at pull-request time what the Konflux [PipelineRuns](../.tekton) build and
what the platform operator consumes, so build, packaging, and wiring failures fail
the PR instead of surfacing in nightly or GA installs. It complements the
existing lanes rather than duplicating them: [CI](../.github/workflows/ci.yaml)
proves generated files are in sync, [E2E](../.github/workflows/e2e.yaml)
deploys the same image into Kind through the chart, and
[kube-linter](../.github/workflows/kube-linter.yml) checks rendered-manifest
hygiene (RBAC identity, duplicate env vars) over its chart profiles. This lane
is the fast, fail-closed subset plus the render-level contracts none of those
cover.

The single engine is [`scripts/validate-build.sh`](../scripts/validate-build.sh);
the workflow calls it per stage. Run it locally:

```sh
bash scripts/validate-build.sh all        # preflight, image, smoke, chart
bash scripts/validate-build.sh preflight  # hermetic Go proof only
```

Requirements: Go (version from the [Containerfile](../Containerfile) builder
image), a container runtime (podman preferred, docker works), Python 3 with
PyYAML, and network access for the first kubeconform download.

## Stages and the failures they catch

| Stage | Asserts | Failure class it exists for |
| --- | --- | --- |
| Hermetic Go preflight | `go mod download` into an isolated cache, `go mod verify`, then the Containerfile's exact build with `GOPROXY=off` | A dependency downstream hermetic builds cannot prefetch; fails in minutes instead of in Konflux |
| Build Konflux image | The `.tekton` pull-request PipelineRun's dockerfile and context build cleanly; warns when a PipelineRun omits `build-platforms` (the shared pipeline then builds `linux/x86_64` only, while downstream onboarding requires `x86_64 + arm64`) | Broken Containerfile or build-context regression (`.dockerignore` is a build input) |
| Container smoke | Image runs as the Containerfile's non-root user; `/manager --help` lists the `operator` and `chartgen` subcommands; `operator --help` parses flags; the default ENTRYPOINT exits 1 within a bound without a cluster, without panicking | Broken entrypoint, missing binary, or a config-parse panic |
| Chart render contract | Chart default `operator.image.ref` equals the push PipelineRun's `output-image`; the chart renders with the consumer-injected `openshift.securityContextConstraints=true` (and the SCC template appears); the rendered Deployment carries the chart image ref; kubeconform fails on any skipped built-in kind | A chart that rejects values the platform operator injects (RHAI-135099 blocked every component CRD in the nightly), image-wiring drift, schema-typo shipping |

The checks are deliberately cheap and need no cluster. Each has a recorded
fault-injection proof that it fails on the failure it claims to catch; see the
lane's onboarding pull request for the evidence table.

## Skip rules

The `check-skip` job evaluates one decision for all jobs: skip when the PR
title contains `[skip konflux-sim]`, the `skip-konflux-sim` label is applied,
or every changed file is documentation or lint configuration (`docs/**`,
`*.md`, `.gitignore`, `.golangci.yml`, `semgrep.yaml`). Skipped runs still
report a green `Build Validation Summary` with an explicit skip record, so the
required check never blocks a merge. `.tekton/**` changes are **not** skippable:
a PipelineRun change changes what Konflux builds. Editing the PR title or
labels re-evaluates the gate; only new commits cancel an in-flight run.

The `Build Validation Summary` job is the only required status check of this
lane (see [mergify.yml](../.github/mergify.yml)). It fails unless the skip
gate succeeded and every validation job produced the result the gate's decision
requires — including jobs skipped because a dependency failed, which GitHub
otherwise counts as passing.

## What this lane does not cover

- Cluster-level behavior — reconciliation, provider lifecycles, networking —
  is the [E2E workflow](../.github/workflows/e2e.yaml)'s job; it deploys this
  same image via the chart into Kind on every PR.
- `DataScienceCluster` reconcile conditions and the chart the platform
  operator embeds at install time live in the
  [opendatahub-operator](https://github.com/opendatahub-io/opendatahub-operator)
  repository; its `databaseservice` e2e suite owns that coverage. The
  historical outages below were all consumer-side build defects this repo
  cannot observe.
- Konflux-side policy (Conforma, clair, SAST, FIPS check-payload), multi-arch
  builds, and the downstream `red-hat-data-services/rhai-db-operator` build.
- Fork PRs: the Konflux application checks fail on forks by admission denial,
  unrelated to the change; this lane runs normally there.

## Historical failures and where they are caught

| Ticket | Symptom | Class | Caught by |
| --- | --- | --- | --- |
| RHAI-135099 | Operator image embedded a stale chart whose schema rejected the injected `openshift` value; every component CRD blocked in nightly #3804 | Consumer-side packaging; the schema/value contract is in-repo | Chart render contract (consumer-injected values render) |
| RHOAIENG-100255 | Release image missing `/opt/charts/databaseservice`; DSC never Ready | Consumer-side build config | Not catchable here; opendatahub-operator owns it |
| RHAI-133358 | `prefetched-charts` lacked the databaseservice chart on GA; DSC never Ready | Consumer-side chart sync | Not catchable here; opendatahub-operator owns it |
| RHOAIENG-99665 | `databaseservice` fields missing from shipped CRD schemas | CRD packaging | [API contract](../.github/workflows/api-contract.yml) (referenced, not duplicated) |
| RHOAIENG-100514 / -100515 (class) | Binding names a ServiceAccount the manifests never create | Render-scope RBAC | [kube-linter](../.github/workflows/kube-linter.yml) `sa-subject-exists` (referenced, not duplicated) |
| RHOAIENG-57579 (class) | Duplicated env var silently overrides effective config | Render hygiene | [kube-linter](../.github/workflows/kube-linter.yml) `duplicate-env-var` (referenced, not duplicated) |
| RHAI-130655 / RHOAIENG-100533 | Downstream Konflux onboarding requires x86_64 + arm64 and hermetic builds | Build readiness | `build-platforms` warning; hermetic preflight |
