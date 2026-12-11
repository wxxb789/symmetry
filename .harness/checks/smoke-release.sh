#!/usr/bin/env bash
# Builds the production control and daemon images, boots the full stack against
# PostgreSQL 18, and asserts the compiled release's production surface.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root"

project="${SYMMETRY_SMOKE_PROJECT:-symmetry-smoke}"
port="${SYMMETRY_SMOKE_PORT:-14000}"
base="http://127.0.0.1:${port}"
skip_build="${SYMMETRY_SMOKE_SKIP_BUILD:-0}"
daemon_image="${SYMMETRY_DAEMON_IMAGE:-${project}-daemon:smoke}"
if [ -n "${SYMMETRY_SMOKE_LOG_DIR:-}" ]; then
  log_dir="$SYMMETRY_SMOKE_LOG_DIR"
  retain_logs=1
else
  log_dir="$(mktemp -d "${TMPDIR:-/tmp}/symmetry-smoke.XXXXXX")"
  retain_logs=0
fi

mkdir -p "$log_dir"
compose=(docker compose -p "$project" -f compose.yaml)
prod_compose=(docker compose -p "${project}-production" -f compose.production.yaml --env-file .env.production.example)

# The production image runs a compiled release, so runtime.exs requires real
# Entra IDs even though this smoke never performs an interactive sign-in.
export ENTRA_TENANT_ID="${ENTRA_TENANT_ID:-11111111-1111-1111-1111-111111111111}"
export ENTRA_CLIENT_ID="${ENTRA_CLIENT_ID:-22222222-2222-2222-2222-222222222222}"
export SYMMETRY_DEV_HTTP_PORT="$port"

cleanup() {
  local status=$?
  "${compose[@]}" down --volumes --remove-orphans --rmi local >/dev/null 2>&1 || true
  if [ "$skip_build" = "0" ]; then
    docker image rm --force "$daemon_image" >/dev/null 2>&1 || true
  fi
  if [ "$status" -eq 0 ]; then
    [ "$retain_logs" = "1" ] || rm -rf "$log_dir"
  elif [ "$retain_logs" = "0" ]; then
    echo "smoke: logs kept at ${log_dir}" >&2
  fi
}
trap cleanup EXIT

fail() {
  echo "smoke: $*" >&2
  exit 1
}

report() {
  echo "smoke: PASS $*"
}

show_log() {
  tail -n 80 "$1" >&2 || true
}

assert_json_field() {
  node -e '
const [file, field, want] = process.argv.slice(1);
const body = JSON.parse(require("node:fs").readFileSync(file, "utf8"));
if (body[field] !== want) {
  console.error("unexpected " + field, body);
  process.exit(1);
}
' "$1" "$2" "$3" || fail "$4"
}

assert_asset() {
  local path="$1" want="$2" probe status content_type
  probe="$(curl -s --max-time 30 -o /dev/null -w '%{http_code} %{content_type}' "${base}${path}")" ||
    fail "${path} did not answer"
  status="${probe%% *}"
  content_type="${probe#* }"
  [ "$status" = "200" ] || fail "${path} answered ${status}, want 200"
  case "$content_type" in
    *"$want"*) ;;
    *) fail "${path} answered ${status} as ${content_type}, want a ${want} content type" ;;
  esac
  report "${path} serves ${want} from the release image"
}

if [ "$skip_build" = "1" ]; then
  control_image="${SYMMETRY_CONTROL_IMAGE:?SYMMETRY_CONTROL_IMAGE is required when SYMMETRY_SMOKE_SKIP_BUILD=1}"
  echo "== use prebuilt images ${control_image} and ${daemon_image}"
  docker image inspect "$control_image" >/dev/null 2>&1 || fail "prebuilt control image ${control_image} does not exist"
  docker image inspect "$daemon_image" >/dev/null 2>&1 || fail "prebuilt daemon image ${daemon_image} does not exist"
  for service_image in "${project}-control" "${project}-control-migrate"; do
    docker tag "$control_image" "$service_image"
  done
  report "prebuilt control and daemon images are booted without a rebuild"
else
  echo "== build control image (production release)"
  "${compose[@]}" build >"${log_dir}/control-build.log" 2>&1 || {
    show_log "${log_dir}/control-build.log"
    fail "control image build failed"
  }
  report "docker/control.Dockerfile builds"

  echo "== build daemon image"
  docker build -f docker/daemon.Dockerfile -t "$daemon_image" . >"${log_dir}/daemon-build.log" 2>&1 || {
    show_log "${log_dir}/daemon-build.log"
    fail "daemon image build failed"
  }
  report "docker/daemon.Dockerfile builds"
fi

echo "== validate compose.production.yaml against .env.production.example"
"${prod_compose[@]}" config --quiet \
  >"${log_dir}/production-config.log" 2>&1 || {
  show_log "${log_dir}/production-config.log"
  fail "compose.production.yaml does not resolve with .env.production.example"
}
report "compose.production.yaml resolves with .env.production.example"

echo "== start PostgreSQL 18 and the control release"
"${compose[@]}" down --volumes --remove-orphans >"${log_dir}/compose-reset.log" 2>&1 || true
"${compose[@]}" up --no-build --detach >"${log_dir}/compose-up.log" 2>&1 || {
  show_log "${log_dir}/compose-up.log"
  fail "compose stack failed to start"
}

deadline=$((SECONDS + 240))
until curl -fsS --max-time 5 "${base}/healthz" >"${log_dir}/healthz.json" 2>/dev/null; do
  if [ "$SECONDS" -ge "$deadline" ]; then
    "${compose[@]}" logs control >"${log_dir}/control.log" 2>&1 || true
    show_log "${log_dir}/control.log"
    fail "control release did not answer /healthz within ${deadline}s"
  fi
  sleep 2
done

migrate_id="$("${compose[@]}" ps -aq control-migrate)"
[ -n "$migrate_id" ] || fail "control-migrate container was not created"
migrate_exit="$(docker inspect --format '{{.State.ExitCode}}' "$migrate_id")"
[ "$migrate_exit" = "0" ] || fail "SymmetryControl.Release.migrate() exited ${migrate_exit}"
report "fresh PostgreSQL 18 migration exited 0"

assert_json_field "${log_dir}/healthz.json" status ok 'healthz payload is not {"status":"ok"}'
report "/healthz answers ok"

curl -fsS --max-time 30 "${base}/portal" >"${log_dir}/portal.html" || fail "/portal did not answer 200"
grep -q '<div id="root"></div>' "${log_dir}/portal.html" || fail "/portal is not the built Solid shell"
asset="$(grep -m 1 -o '/portal/assets/[^"]*\.js' "${log_dir}/portal.html" || true)"
[ -n "$asset" ] || fail "/portal does not reference a built Solid asset"
style="$(grep -m 1 -o '/portal/assets/[^"]*\.css' "${log_dir}/portal.html" || true)"
[ -n "$style" ] || fail "/portal does not reference a built Solid stylesheet"
assert_asset "$asset" javascript
assert_asset "$style" text/css
report "/portal serves the built Solid 2.0 shell and assets"

api_status="$(curl -s --max-time 30 -o "${log_dir}/api-v1.json" -w '%{http_code}' \
  -X POST -H 'content-type: application/json' --data 'not-json' "${base}/api/v1/runs")"
[ "$api_status" = "410" ] || fail "/api/v1/* answered ${api_status}, want 410"
assert_json_field "${log_dir}/api-v1.json" error protocol_retired "/api/v1/* is not protocol_retired"
report "/api/v1/* answers 410 protocol_retired before parsing"

"${compose[@]}" run -T --rm --no-deps \
  --volume "${root}/.harness/checks:/smoke:ro" \
  control eval 'Code.eval_file("/smoke/assert-prod-auth-surface.exs")' \
  >"${log_dir}/auth-surface.log" 2>&1 || {
  show_log "${log_dir}/auth-surface.log"
  fail "production auth-surface assertions failed"
}
grep -q 'prod auth surface:' "${log_dir}/auth-surface.log" || {
  show_log "${log_dir}/auth-surface.log"
  fail "production auth-surface assertions produced no receipt"
}
report ".harness/checks/prod-auth-surface.exs passes in the release"

daemon_status="$(docker run --rm "$daemon_image" status)"
grep -q 'not enrolled' <<<"$daemon_status" || fail "symmetryd status did not report an unenrolled daemon: ${daemon_status}"
report "symmetryd status runs cleanly from the daemon image"

if [ "$retain_logs" = "1" ]; then
  echo "smoke: full-stack release smoke passed (transcript: ${log_dir})"
else
  echo "smoke: full-stack release smoke passed"
fi
