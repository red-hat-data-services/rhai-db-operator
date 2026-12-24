#!/bin/bash
# Build-validation stages for the Konflux-built operator image and module chart.
#
# The stages mirror .github/workflows/pr-build-validation.yml, which calls this
# script per stage; run `scripts/validate-build.sh all` locally for the same
# checks. Each stage fails closed: a skipped or errored tool is a failure, not
# a pass.
#
# Stage contract (see docs/build-validation.md):
#   preflight  prove the Go build survives with no network (GOPROXY=off)
#   image      build the exact image the .tekton PR PipelineRun builds
#   smoke      assert the image's entrypoint, subcommands, and non-root user
#   chart      assert the rendered chart honors the Konflux and consumer contracts
#   all        preflight, image, smoke, chart in order

set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$REPO_ROOT"

CONTAINER_TOOL="${CONTAINER_TOOL:-}"
if [ -z "$CONTAINER_TOOL" ]; then
  for tool in podman docker; do
    if command -v "$tool" >/dev/null 2>&1; then CONTAINER_TOOL="$tool"; break; fi
  done
fi
[ -n "$CONTAINER_TOOL" ] || { echo "❌ no container tool found; set CONTAINER_TOOL" >&2; exit 1; }

# Simulator-owned tag for the locally built image. Never pushed; mirrors the
# PipelineRun build without touching any registry.
SIM_IMAGE_TAG="${SIM_IMAGE_TAG:-odh-db-operator:sim-pr}"
# The chart's default operator image must equal the push PipelineRun's
# output-image; resolved by the chart stage.
SIM_KUBECONFORM_VERSION="${SIM_KUBECONFORM_VERSION:-v0.8.0}"
SIM_KUBECONFORM_SHA256="${SIM_KUBECONFORM_SHA256:-9bc2bffbf71f261128533edaf912153948b7ff238f9a531ae6d34466ec287883}"
# Release namespace for every render.
SIM_RELEASE_NS="${SIM_RELEASE_NS:-opendatahub}"
SIM_RENDER_DIR=""

warn() {
  if [ "${GITHUB_ACTIONS:-}" = "true" ]; then
    echo "::warning::$*"
  else
    echo "⚠️  WARNING: $*" >&2
  fi
}

# Resolve the Konflux PR build target from .tekton. Only PipelineRuns triggered
# on pull_request events count; early-gate comment pipelines are excluded.
# Prints shell-assignable KEY=VALUE lines: file, dockerfile, path_context,
# output_image, plus the push pipeline's output_image for the chart contract.
resolve_konflux_targets() (
  python3 - <<'PY'
import glob, sys, yaml

pull, push = [], []
for path in sorted(glob.glob(".tekton/*.yaml")):
    with open(path) as fh:
        for doc in yaml.safe_load_all(fh):
            if not doc or doc.get("kind") != "PipelineRun":
                continue
            annotations = (doc.get("metadata") or {}).get("annotations") or {}
            cel = annotations.get("pipelinesascode.tekton.dev/on-cel-expression") or ""
            params = {p["name"]: p["value"] for p in (doc.get("spec") or {}).get("params", [])}
            if "event == \"pull_request\"" in cel or "event == 'pull_request'" in cel:
                pull.append((path, params))
            elif "event == \"push\"" in cel or "event == 'push'" in cel:
                push.append((path, params))

def die(msg):
    print(f"❌ {msg}", file=sys.stderr)
    sys.exit(1)

if len(pull) != 1:
    die(f"expected exactly one pull_request PipelineRun in .tekton, found {len(pull)}: "
        + ", ".join(p[0] for p in pull))
if len(push) != 1:
    die(f"expected exactly one push PipelineRun in .tekton, found {len(push)}: "
        + ", ".join(p[0] for p in push))

pr_file, pr_params = pull[0]
push_file, push_params = push[0]
print(f"file={pr_file}")
print(f"dockerfile={pr_params.get('dockerfile', 'Dockerfile')}")
print(f"path_context={pr_params.get('path-context', '.')}")
print(f"output_image={pr_params.get('output-image', '')}")
print(f"push_file={push_file}")
print(f"push_output_image={push_params.get('output-image', '')}")
PY
)

load_targets() {
  local line key value
  while IFS= read -r line; do
    key="${line%%=*}"
    value="${line#*=}"
    case "$key" in
      file)              SIM_TARGET_file="$value" ;;
      dockerfile)        SIM_TARGET_dockerfile="$value" ;;
      path_context)      SIM_TARGET_path_context="$value" ;;
      output_image)      SIM_TARGET_output_image="$value" ;;
      push_file)         SIM_TARGET_push_file="$value" ;;
      push_output_image) SIM_TARGET_push_output_image="$value" ;;
      *) echo "❌ unexpected target key from resolve_konflux_targets: '${key}'" >&2; exit 1 ;;
    esac
  done < <(resolve_konflux_targets)
}

# ---------------------------------------------------------------------------
# preflight: hermetic Go build proof
# ---------------------------------------------------------------------------
# Two phases against an isolated module cache: download with network, then
# build with GOPROXY=off. A dependency Hermeto/Cachi2 would not prefetch fails
# the offline phase immediately instead of in Konflux. GONOPROXY=none closes
# the direct-VCS escape hatch GOPROXY=off leaves open.
hermetic_go_preflight() (
  local workdir modcache
  workdir="$(mktemp -d)"
  # Go marks module-cache files read-only; chmod before rm or cleanup fails.
  trap 'chmod -R u+w "$workdir" 2>/dev/null || true; rm -rf "$workdir"' EXIT
  modcache="$workdir/gomodcache"

  echo "=== Hermetic Go preflight ==="
  # GOTOOLCHAIN is explicit in both phases: a toolchain the runner lacks is
  # fetched into GOMODCACHE in phase 1, and the offline phase must find that
  # same copy instead of fetching again.
  GOTOOLCHAIN=auto GOMODCACHE="$modcache" GOFLAGS=-mod=readonly go mod download
  GOMODCACHE="$modcache" go mod verify

  # Offline proof: same target and flags the Containerfile builds.
  GOTOOLCHAIN=auto GOMODCACHE="$modcache" GOPROXY=off GONOPROXY=none \
    GOFLAGS=-mod=readonly CGO_ENABLED=0 GOOS=linux \
    go build -buildvcs=false -o "$workdir/manager" ./cmd/main.go
  [ -x "$workdir/manager" ]
  echo "✅ hermetic Go preflight: offline build succeeded"
)

# ---------------------------------------------------------------------------
# image: build the Konflux target
# ---------------------------------------------------------------------------
build_image() {
  load_targets
  local dockerfile="${SIM_TARGET_dockerfile}" path_context="${SIM_TARGET_path_context}"

  echo "=== Building Konflux image (target: ${SIM_TARGET_file}) ==="
  echo "dockerfile=${dockerfile} path-context=${path_context} tag=${SIM_IMAGE_TAG}"

  # The shared multi-arch pipeline defaults build-platforms to linux/x86_64
  # when the PipelineRun does not set it. Downstream onboarding requires
  # x86_64 + arm64 (RHAI-130655); warn rather than fail, the fix is a
  # PipelineRun change.
  local run
  for run in "$SIM_TARGET_file" "$SIM_TARGET_push_file"; do
    if ! grep -q 'build-platforms' "$run"; then
      warn "$run does not set build-platforms; the shared pipeline builds linux/x86_64 only (downstream requires x86_64 + arm64)"
    fi
  done

  "$CONTAINER_TOOL" build -f "$dockerfile" -t "$SIM_IMAGE_TAG" "$path_context"
  echo "✅ image built: ${SIM_IMAGE_TAG}"
}

# ---------------------------------------------------------------------------
# smoke: container-level entrypoint contract
# ---------------------------------------------------------------------------
container_smoke() {
  local img="${1:-$SIM_IMAGE_TAG}"
  echo "=== Container smoke: ${img} ==="

  "$CONTAINER_TOOL" image inspect "$img" >/dev/null ||
    { echo "❌ image ${img} not loaded; run the image stage first" >&2; exit 1; }

  # Non-root contract baked into the Containerfile (USER 65532:65532). A
  # dropped or changed USER ships an image the chart's restricted
  # securityContext cannot run.
  local user
  user="$("$CONTAINER_TOOL" image inspect --format '{{.Config.User}}' "$img")"
  if [ "$user" != "65532:65532" ]; then
    echo "❌ image runs as '${user}'; expected the non-root 65532:65532 the Containerfile sets" >&2
    exit 1
  fi
  echo "✅ runs as non-root ${user}"

  # Root CLI contract. Capture output and status separately: a --help that
  # exits non-zero with valid output must not pass a pipefail pipeline, and a
  # missing output must not pass an empty grep.
  local help_root help_status
  help_root="$("$CONTAINER_TOOL" run --rm --entrypoint /manager "$img" --help 2>&1)" &&
    help_status=0 || help_status=$?
  if [ "$help_status" -ne 0 ] || [ -z "$help_root" ]; then
    echo "❌ '/manager --help' exited ${help_status} with no usable output:" >&2
    printf '%s\n' "$help_root" >&2
    exit 1
  fi
  local sub
  for sub in operator chartgen; do
    if ! grep -q "$sub" <<<"$help_root"; then
      echo "❌ '/manager --help' does not list the '${sub}' subcommand:" >&2
      printf '%s\n' "$help_root" >&2
      exit 1
    fi
  done
  echo "✅ root CLI lists operator and chartgen subcommands"

  # Operator subcommand must parse flags without a cluster. The root --help
  # output also has a Flags: section, so the entrypoint override is what makes
  # this assert the operator subcommand specifically rather than the root.
  local help_op help_op_status
  help_op="$("$CONTAINER_TOOL" run --rm --entrypoint /manager "$img" operator --help 2>&1)" &&
    help_op_status=0 || help_op_status=$?
  if [ "$help_op_status" -ne 0 ] || ! grep -q 'Flags:' <<<"$help_op"; then
    echo "❌ 'operator --help' exited ${help_op_status} without a flag section:" >&2
    printf '%s\n' "$help_op" >&2
    exit 1
  fi
  echo "✅ operator subcommand parses flags"

  # Default-ENTRYPOINT fail-fast run: the only invocation that executes the
  # Containerfile's ENTRYPOINT itself, so a broken one fails here — the --help
  # checks above override it and cannot. Without a cluster the manager exits 1
  # before its logger exists (ctrl.GetConfigOrDie), so output may legitimately
  # be empty; the contract is a bounded exit of exactly 1 with no panic. The
  # runtime's own failures (125 daemon error, 126 cannot execute, 127 not
  # found) and signal kills (>128) are failures, not the graceful exit.
  local smoke_ctr="odh-db-operator-smoke-$$"
  local run_out run_status
  run_out="$(timeout 60 "$CONTAINER_TOOL" run --rm --name "$smoke_ctr" "$img" 2>&1)" &&
    run_status=0 || run_status=$?
  if [ "$run_status" -eq 124 ]; then
    echo "❌ default ENTRYPOINT still running after 60s without a cluster; expected a fast, bounded exit" >&2
    "$CONTAINER_TOOL" rm -f "$smoke_ctr" >/dev/null 2>&1 || true
    exit 1
  fi
  if [ "$run_status" -eq 125 ] || [ "$run_status" -eq 126 ] || [ "$run_status" -eq 127 ]; then
    echo "❌ container runtime could not start the default ENTRYPOINT (exit ${run_status}):" >&2
    printf '%s\n' "$run_out" >&2
    exit 1
  fi
  if [ "$run_status" -ne 1 ]; then
    echo "❌ default ENTRYPOINT exited ${run_status}; expected the manager's graceful exit 1 without a cluster:" >&2
    printf '%s\n' "$run_out" >&2
    exit 1
  fi
  if grep -qi 'panic:' <<<"$run_out"; then
    echo "❌ the manager panicked without a cluster:" >&2
    printf '%s\n' "$run_out" >&2
    exit 1
  fi
  echo "✅ default ENTRYPOINT fails fast without a cluster (exit 1), no panic"
  echo "✅ container smoke passed"
}

# ---------------------------------------------------------------------------
# chart: rendered-chart contracts
# ---------------------------------------------------------------------------
ensure_render_dir() {
  if [ -z "$SIM_RENDER_DIR" ]; then
    SIM_RENDER_DIR="$(mktemp -d)"
    trap 'rm -rf "$SIM_RENDER_DIR"' EXIT
  fi
}

chart_contract() {
  load_targets
  ensure_render_dir
  echo "=== Chart render contract ==="

  make helm-tool >/dev/null
  local helm=bin/helm

  # Contract 1 — image wiring: the chart's default operator image is what the
  # push PipelineRun publishes. A drifted default makes module installs pull a
  # tag no Konflux build ever produced.
  local chart_ref
  chart_ref="$(python3 -c 'import yaml; print(yaml.safe_load(open("config/chart/values.yaml"))["operator"]["image"]["ref"])')"
  if [ "$chart_ref" != "$SIM_TARGET_push_output_image" ]; then
    echo "❌ chart default operator image '${chart_ref}' != push PipelineRun output '${SIM_TARGET_push_output_image}'" >&2
    exit 1
  fi
  echo "✅ chart default image matches the Konflux push output (${chart_ref})"

  # Contract 2 — default render. helm validates values against
  # values.schema.json, so a schema that rejects legitimate values fails here.
  "$helm" template odh-db-operator-sim config/chart --namespace "$SIM_RELEASE_NS" \
    > "$SIM_RENDER_DIR/rendered-default.yaml"

  # Contract 3 — consumer-injected values. The platform operator renders this
  # chart with openshift.securityContextConstraints=true because the offline
  # render lacks Capabilities (RHAI-135099: a schema that rejected this value
  # blocked every component CRD in the nightly). The schema must accept the
  # value and the SCC template must render.
  "$helm" template odh-db-operator-sim config/chart --namespace "$SIM_RELEASE_NS" \
    --set openshift.securityContextConstraints=true \
    > "$SIM_RENDER_DIR/rendered-openshift.yaml"
  if ! grep -q 'kind: SecurityContextConstraints' "$SIM_RENDER_DIR/rendered-openshift.yaml"; then
    echo "❌ SecurityContextConstraints did not render with openshift.securityContextConstraints=true" >&2
    exit 1
  fi
  echo "✅ chart renders with consumer-injected openshift values (SCC present)"

  # Contract 4 — the rendered Deployment wires the chart image ref.
  local rendered_image
  rendered_image="$(python3 - "$SIM_RENDER_DIR/rendered-default.yaml" <<'PY'
import sys, yaml
for doc in yaml.safe_load_all(open(sys.argv[1])):
    if doc and doc.get("kind") == "Deployment":
        print(doc["spec"]["template"]["spec"]["containers"][0]["image"])
        break
else:
    print("no Deployment document in the rendered chart", file=sys.stderr)
    sys.exit(1)
PY
)"
  if [ "$rendered_image" != "$chart_ref" ]; then
    echo "❌ rendered Deployment image '${rendered_image}' != chart value '${chart_ref}'" >&2
    exit 1
  fi
  echo "✅ rendered Deployment carries the chart image ref"

  # Contract 5 — kubeconform typo guard: a misspelled built-in kind is a
  # silent schema skip under -ignore-missing-schemas, so fail when any
  # skipped resource is a built-in kind. CRD-backed kinds legitimately skip.
  # RBAC identity and duplicate-env coverage lives in the kube-linter lane
  # (chart-default and chart-openshift profiles); this lane does not
  # duplicate it.
  kubeconform_guard "$SIM_RENDER_DIR"/rendered-default.yaml "$SIM_RENDER_DIR"/rendered-openshift.yaml
  echo "✅ chart render contract passed"
}

install_kubeconform() {
  # Install into the render dir, whose EXIT cleanup removes it. A private
  # mktemp dir would be deleted when this function returns, before the
  # caller runs the binary.
  #
  # Every step returns explicitly: this function runs inside a command
  # substitution, where bash does not apply errexit. Without these, a failed
  # checksum would fall through to extraction and still echo a path, and the
  # caller would execute an unverified binary.
  local dest="${SIM_RENDER_DIR}/bin"
  mkdir -p "$dest" || return 1
  local url="https://github.com/yannh/kubeconform/releases/download/${SIM_KUBECONFORM_VERSION}/kubeconform-linux-amd64.tar.gz"
  curl -fsSL -o "$dest/kubeconform.tar.gz" "$url" || return 1
  printf '%s  %s\n' "$SIM_KUBECONFORM_SHA256" "$dest/kubeconform.tar.gz" \
    | sha256sum --check --strict >/dev/null || return 1
  tar -xzf "$dest/kubeconform.tar.gz" -C "$dest" || return 1
  rm -f "$dest/kubeconform.tar.gz"
  [ -x "$dest/kubeconform" ] || return 1
  echo "$dest/kubeconform"
}

kubeconform_guard() {
  local kubeconform
  kubeconform="$(install_kubeconform)" || {
    echo "❌ kubeconform install failed (download, checksum, or extraction)" >&2
    exit 1
  }
  local f status bad
  for f in "$@"; do
    set +e
    "$kubeconform" -strict -ignore-missing-schemas -verbose \
      -kubernetes-version 1.31.0 -output json "$f" \
      > "$SIM_RENDER_DIR/kubeconform.json" 2> "$SIM_RENDER_DIR/kubeconform.err"
    status=$?
    set -e
    # Any non-zero exit is a failure: invalid or errored resources, malformed
    # input, or a crashed binary. Keying off the JSON alone would pass a
    # partial report that omits both status strings.
    if [ "$status" -ne 0 ]; then
      cat "$SIM_RENDER_DIR/kubeconform.err" "$SIM_RENDER_DIR/kubeconform.json" >&2
      echo "❌ kubeconform failed on $f (exit $status)" >&2
      exit 1
    fi
    if [ ! -s "$SIM_RENDER_DIR/kubeconform.json" ]; then
      cat "$SIM_RENDER_DIR/kubeconform.err" >&2
      echo "❌ kubeconform produced no report for $f" >&2
      exit 1
    fi
    # -verbose is required: without it statusSkipped records are omitted and a
    # typo disappears from the report.
    #
    # The allowlist is inverted on purpose — any skipped resource fails unless
    # its group is a known CRD-backed one. Matching built-in groups instead
    # passes a typo'd group ('app/v1' is neither a built-in name nor '*.k8s.io',
    # so it would be dropped from the report). The CRD pair is allowed exactly;
    # never allowlist the whole apiextensions group (that hides v1beta1).
    bad="$(jq -r '
      ["cert-manager.io", "monitoring.coreos.com", "security.openshift.io"] as $crd_groups
      | .resources[]
      | select(.status == "statusSkipped")
      | . as $r
      | (if ($r.version | contains("/")) then ($r.version | split("/")[0]) else "" end) as $g
      | select(($g == "apiextensions.k8s.io" and $r.kind == "CustomResourceDefinition") | not)
      | select(($crd_groups | index($g)) == null)
      | "  \($r.kind) (\($r.version))"' "$SIM_RENDER_DIR/kubeconform.json")"
    if [ -n "$bad" ]; then
      echo "❌ kind(s) skipped by kubeconform — an apiVersion/kind typo, or a new" >&2
      echo "   CRD-backed group that belongs in the allowlist in this function:" >&2
      printf '%s\n' "$bad" >&2
      exit 1
    fi
  done
}

# ---------------------------------------------------------------------------
# stage dispatch
# ---------------------------------------------------------------------------
usage() {
  sed -n '2,16p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'
  exit 1
}

[ $# -ge 1 ] || usage
case "$1" in
  preflight) hermetic_go_preflight ;;
  image)     build_image ;;
  smoke)     shift; container_smoke "$@" ;;
  chart)     chart_contract ;;
  all)
    hermetic_go_preflight
    build_image
    container_smoke
    chart_contract
    echo ""
    echo "✅ build validation passed (preflight, image, smoke, chart)"
    ;;
  *) usage ;;
esac
