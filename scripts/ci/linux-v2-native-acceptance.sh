#!/usr/bin/env bash
set -Eeuo pipefail
umask 077

fail() {
  printf 'Linux v2 native acceptance setup failed: %s\n' "$1" >&2
  exit 1
}

: "${GITHUB_WORKSPACE:?GitHub workspace is required}"
: "${RUNNER_TEMP:?Runner temp directory is required}"
: "${GITHUB_EVENT_NAME:?GitHub event name is required}"
: "${GITHUB_REF:?GitHub source ref is required}"
: "${GITHUB_SHA:?GitHub source commit is required}"
: "${DATABASE_URL:?Control database URL is required}"
: "${SYMMETRY_ENROLLMENT_TOKEN:?Control machine enrollment token is required}"
: "${SYMMETRY_OPERATOR_TOKEN:?an isolated Control operator token is required}"
: "${GH_TOKEN:?a secret-backed GitHub OAuth token is required by Control}"
: "${SYMMETRY_OPENAI_API_KEY:?B-only native OpenAI credentials are required}"
: "${SYMMETRY_OPENAI_BASE_URL:?the OpenAI-compatible provider base URL must be configured}"
: "${SYMMETRY_PI_MODEL:?the pinned Pi model must be configured}"
: "${SYMMETRY_OPENCODE_MODEL:?the pinned OpenCode model must be configured}"
: "${GITHUB_REPOSITORY:?the source repository identity is required}"
: "${GITHUB_REPOSITORY_OWNER:?the source repository owner is required}"

repo=$GITHUB_WORKSPACE
[[ -d "$repo" && -f "$repo/scripts/ci/linux-v2-source-subject.py" ]] || fail 'GITHUB_WORKSPACE must point to the checked-out repository'
source_subject_json=$(python3 "$repo/scripts/ci/linux-v2-source-subject.py" "$repo" "$GITHUB_SHA")
source_commit=$(jq --raw-output .commit <<<"$source_subject_json")
source_tree_digest=$(jq --raw-output .tree_digest <<<"$source_subject_json")

fixture_case_set=${SYMMETRY_LINUX_V2_NATIVE_CASE_SET:-}
case "$fixture_case_set" in
  shared|codex_containment|claude_containment|stage_replay_create_started|stage_replay_leaf_bound|stage_replay_launcher_bound|ack_loss_launcher_bound|stale_leaf|migration|alternate_mount_refusal|stale_journal_run_key|stale_journal_run_key_legacy|stale_journal_fence|stale_journal_subject|synthetic_goal_cleanup) ;;
  *) fail 'set SYMMETRY_LINUX_V2_NATIVE_CASE_SET to one exact shared or unresolved witness case set' ;;
esac
fixture_identity_suffix=${fixture_case_set//_/-}
native_containment_kind=''
case "$fixture_case_set" in
  codex_containment) native_containment_kind=codex ;;
  claude_containment) native_containment_kind=claude_code ;;
esac
# Pi loads the agent-directory APPEND_SYSTEM.md as system-prompt instructions; an admitted goal
# alone is only its title, so the authenticated legs would otherwise receive no task text.
authenticated_pi_task_text=''
if [[ "$fixture_case_set" == shared ]]; then
  authenticated_pi_task_text='Use the real symmetry_resource_sync tool for the configured GitHub repository, then create and commit one small file. Do not publish.

This leg is fixed-scope: do not explore the repository or run its test suites or gates, and return the required final TaskResult JSON object as your only final answer.'
fi

# shellcheck source=scripts/ci/linux-v2-native-lifecycle.sh
source "$repo/scripts/ci/linux-v2-native-lifecycle.sh"
# shellcheck source=scripts/ci/linux-v2-native-rootfs.sh
source "$repo/scripts/ci/linux-v2-native-rootfs.sh"
# shellcheck source=scripts/ci/linux-v2-native-control-install.sh
source "$repo/scripts/ci/linux-v2-native-control-install.sh"
# shellcheck source=scripts/ci/linux-v2-native-witnesses.sh
source "$repo/scripts/ci/linux-v2-native-witnesses.sh"

init_acceptance_host_environment

# Defined before its earliest caller: the shared set's unprovisioned gate failure prints through it.
print_witness_output_lines() {
  local event_file=$1
  shift
  python3 - "$event_file" "$evidence_secret_values_file" "$@" >&2 <<'PY' || true
import json, pathlib, sys

events, secrets_path, *names = sys.argv[1:]
try:
    secrets = [value for value in pathlib.Path(secrets_path).read_bytes().split(b"\0") if value]
except OSError:
    secrets = []
lines = []
try:
    with open(events, encoding="utf-8", errors="strict") as stream:
        for line in stream:
            try:
                event = json.loads(line)
            except json.JSONDecodeError:
                continue
            if event.get("Action") != "output":
                continue
            name = event.get("Test")
            if not isinstance(name, str) or not any(name == target or name.startswith(target + "/") for target in names):
                continue
            text = event.get("Output") or ""
            raw = text.encode("utf-8", errors="replace")
            if len(raw) > 400 or any(secret in raw for secret in secrets):
                continue
            lines.append(text.rstrip())
except OSError:
    raise SystemExit(0)
for text in lines[-10:]:
    print("witness output: " + text)
PY
}

# One redaction stage for both line filters: `drop` skips over-bound and secret-bearing lines and
# keeps the newest; `truncate` rewrites secrets and clips, so a stalled witness's only cause survives.
redact_evidence_lines() {
  local mode=$1 bound=$2 keep=$3
  python3 -c '
import pathlib, sys

mode, bound, keep, secrets_path = sys.argv[1:5]
bound = int(bound)
keep = int(keep)
try:
    secrets = [value for value in pathlib.Path(secrets_path).read_bytes().split(b"\0") if value]
except OSError:
    secrets = []
lines = []
for line in sys.stdin.buffer:
    if mode == "drop":
        if len(line.rstrip(b"\r\n")) > bound or any(secret in line for secret in secrets):
            continue
        lines.append(line)
    else:
        for secret in secrets:
            line = line.replace(secret, b"<redacted>")
        sys.stdout.buffer.write(line[:bound].rstrip(b"\r\n") + b"\n")
if mode == "drop":
    for line in lines[-keep:]:
        sys.stdout.buffer.write(line)
' "$mode" "$bound" "$keep" "$evidence_secret_values_file"
}

print_pi_provider_bridge_progress() {
  local path=$1
  # Keep the first 10 and last 20 matching lines, without duplicates. Bound
  # the lines before buffering them and do not depend on the bridge's fields.
  sudo grep -E '^Pi native turns: started=[0-9]+ completed=[0-9]+$|^Pi provider bridge: ' "$path" 2>/dev/null |
    redact_evidence_lines truncate 400 0 |
    awk -v first=10 -v last=20 '
      NR <= first { print; next }
      { tail[NR % last] = $0 }
      END {
        start = NR > first + last ? NR - last + 1 : first + 1
        for (i = start; i <= NR; i++) print tail[i % last]
      }
    ' >&2 || true
}

export_native_evidence() {
  local original_status=$1
  local witness_home=${A_HOME:-/home/symmetry-a}
  local witness_root="$rootfs$witness_home/ci-fixture/witness-output"
  local receipt_root="$fixture_root"
  local run_status=failed
  if (( original_status == 0 )); then
    python3 "$repo/scripts/ci/linux-v2-source-subject.py" "$repo" "$GITHUB_SHA" >/dev/null || return 1
    run_status=passed
  fi
  local native_kind='' native_binary='' native_binary_sha='' native_archive_sha='' native_version_line=''
  local native_witness_document=''
  case "$fixture_case_set" in
    codex_containment)
      native_kind=codex
      native_binary=/usr/local/bin/codex
      native_witness_document="$witness_root/codex_containment/TestProductionLinuxV2CodexNativeContainment.json"
      native_binary_sha="sha256:${codex_executable_sha:-}"
      native_archive_sha="sha256:${codex_archive_sha:-}"
      native_version_line="${codex_version_line:-}"
      ;;
    claude_containment)
      native_kind=claude_code
      native_binary=/usr/local/bin/claude
      native_witness_document="$witness_root/claude_containment/TestProductionLinuxV2ClaudeNativeContainment.json"
      native_binary_sha="sha256:${claude_executable_sha:-}"
      native_archive_sha="sha256:${claude_archive_sha:-}"
      native_version_line="${claude_version_line:-}"
      ;;
    *)
      native_kind=pi
      native_binary=/usr/local/lib/symmetry-pi/pi
      native_binary_sha="sha256:${pi_executable_sha:-}"
      native_archive_sha="sha256:${pi_archive_sha:-}"
      native_version_line="${pi_version_line:-}"
      ;;
  esac
  local -a native_manifest_args=()
  if [[ -n "$native_kind" ]]; then
    native_manifest_args=(
      --native-kind "$native_kind"
      --native-binary "$native_binary"
      --native-binary-sha256 "$native_binary_sha"
      --native-archive-sha256 "$native_archive_sha"
      --native-version-line "$native_version_line"
      --source-tree-digest "$source_tree_digest"
    )
  fi
  local export_status=0
  local -a credential_gated_args=()
  if [[ -f "$fixture_root/credential-gated-legs.json" ]]; then
    credential_gated_args=(--credential-gated-declaration "$fixture_root/credential-gated-legs.json")
  fi
  sudo python3 "$repo/scripts/ci/export-linux-v2-redacted-evidence.py" \
    manual "$evidence_directory" "$GITHUB_SHA" "$run_status" \
    --witness-root "$witness_root" --receipt-root "$receipt_root" \
    --case-set "$fixture_case_set" \
    --secret-values-file "$evidence_secret_values_file" \
    --runner-uid "$(id -u)" --runner-gid "$(id -g)" \
    "${credential_gated_args[@]}" \
    "${native_manifest_args[@]}" || export_status=$?
  if (( export_status != 0 )) && [[ -n "$native_witness_document" ]]; then
    # The exporter reports only the first violated field; the witness document names the stop.
    print_witness_document "$native_witness_document"
  fi
  return "$export_status"
}

trap cleanup EXIT INT TERM

detect_placeholder_provider_credential() {
  if [[ "$SYMMETRY_OPENAI_API_KEY" == 'sk-scratch-dummy' ]]; then
    placeholder_provider_credential=1
  fi
}

if [[ -z "$native_containment_kind" ]]; then
  if [[ "$fixture_case_set" == stale_leaf ]]; then
    # This fixture needs a prompt model refusal before STOP, not a live model result.
    SYMMETRY_OPENAI_API_KEY=sk-scratch-dummy
  fi
  detect_placeholder_provider_credential
  printf '%s' "$SYMMETRY_OPENAI_API_KEY" > "$native_api_key_file"
  chmod 0600 "$native_api_key_file"
fi
printf '%s' "$GH_TOKEN" > "$control_github_token_file"
chmod 0600 "$control_github_token_file"
unset SYMMETRY_OPENAI_API_KEY GH_TOKEN GITHUB_TOKEN

stage_host_auth_binaries_and_rootfs
init_guest_layout_constants

sudo install -d -o root -g root -m 0755 "$rootfs$OWNER_TEST_ROOT" "$rootfs$PRODUCTION_ROOT"
sudo install -d -o root -g "$A_GID" -m 0751 "$rootfs$SYNTHETIC_GOAL_CLEANUP_ROOT"
if [[ "$fixture_case_set" == synthetic_goal_cleanup ]]; then
  # The B clone bootstrap opens every seed ancestor O_RDONLY
  # (clonebootstrap/filesystem_linux_amd64.go openReadOnlyAPathDirectory), so B needs read here.
  sudo setfacl -m "u:$B_UID:r-x,m::r-x" "$rootfs$SYNTHETIC_GOAL_CLEANUP_ROOT"
fi
sudo install -d -o "$A_UID" -g "$A_GID" -m 0700 \
  "$rootfs$SYNTHETIC_GOAL_CLEANUP_SOURCE" "$rootfs$SYNTHETIC_GOAL_CLEANUP_SEEDS"
sudo install -d -o "$B_UID" -g "$B_GID" -m 0700 "$rootfs$SYNTHETIC_GOAL_CLEANUP_CLONES"
sudo setfacl -m "u:$B_UID:r-x,m::r-x,d:u:$B_UID:r-x,d:m::r-x" \
  "$rootfs$SYNTHETIC_GOAL_CLEANUP_SEEDS"
# Inherited ACLs, not umask 077, govern the B bootstrap's Mkdirat(0770); mask out group write
# so the binding/run/generation modes pass the exact root-cleanup checks.
sudo setfacl -m "u:$A_UID:r-x,m::r-x,d:u:$A_UID:r-x,d:m::r-x" \
  "$rootfs$SYNTHETIC_GOAL_CLEANUP_CLONES"
sudo install -d -o root -g "$A_GID" -m 2730 "$rootfs$OWNER_PID_REUSE_ROOT"

provision_guest_users_and_store_layout
if [[ -n "$authenticated_pi_task_text" ]]; then
  b_native_credential_files+=("$B_HOME/.pi/agent/APPEND_SYSTEM.md")
fi
provision_guest_acls_markers_and_boot
wait_for_guest_and_clone_source

control_fixture="$fixture_root/control-fixture.json"
(
  cd "$repo/control"
  env -u GH_TOKEN -u GITHUB_TOKEN -u SYMMETRY_OPENAI_API_KEY \
    MIX_ENV=prod mix run --no-start ../scripts/ci/provision-linux-v2-control-claims.exs prepare \
      "$control_fixture" "$GITHUB_REPOSITORY" "$GITHUB_REPOSITORY_OWNER" \
      "$source_commit" "$source_tree_digest"
)

pi_repository_id=$(jq --exit-status --raw-output .pi_repository_resource_id "$control_fixture")
opencode_repository_id=$(jq --exit-status --raw-output .opencode_repository_resource_id "$control_fixture")
pi_durability_repository_id=$(jq --exit-status --raw-output .pi_durability_repository_resource_id "$control_fixture")

python3 - "$fixture_root" "$A_HOME" "$A_SOURCE" \
  "$B_CLONE_ROOT" "$SEED_ROOT" "$DAEMON_SERVICE_STATE_DIR" "$PI_SHARE" "$SYMMETRY_PI_MODEL" \
  "$SYMMETRY_OPENCODE_MODEL" "$SYMMETRY_OPENAI_BASE_URL" "$native_api_key_file" "$pi_repository_id" \
  "$opencode_repository_id" "$pi_durability_repository_id" "$fixture_identity_suffix" \
  "$SYNTHETIC_GOAL_CLEANUP_SOURCE" "$SYNTHETIC_GOAL_CLEANUP_SEEDS" \
  "$SYNTHETIC_GOAL_CLEANUP_CLONES" "$authenticated_pi_task_text" \
  "$source_commit" "$source_tree_digest" <<'PY'
import hashlib
import json
import pathlib
import sys

(
    fixture_root, a_home, repository,
    clone_root, seed_root, owner_state_dir, pi_share, pi_model, opencode_model, openai_base_url, api_key_file,
    pi_repository_id, opencode_repository_id, pi_durability_repository_id, fixture_identity_suffix,
    synthetic_source, synthetic_seeds, synthetic_clones, authenticated_pi_task_text,
    source_commit, source_tree_digest,
) = sys.argv[1:]
fixture = pathlib.Path(fixture_root)
# The production decoder accepts one text block; only the shared set runs authenticated Pi legs.
authenticated_pi_thinking_level = "off" if fixture_identity_suffix == "shared" else "minimal"

# Byte-identical to Go's protocol.Subject.Hash(): the same sorted-key canonical JSON, so the
# staged value equals the hash the product gate recomputes from this exact request subject.
def canonical_subject_hash(commit, resource_id, tree_digest):
    canonical = json.dumps(
        {"commit": commit, "resource_id": resource_id, "tree_digest": tree_digest},
        sort_keys=True,
        separators=(",", ":"),
        ensure_ascii=False,
    ).encode("utf-8")
    return "sha256:" + hashlib.sha256(canonical).hexdigest()

def config(kind, profile, model, resource_id, provider_access=None):
    provider_access = kind == "pi" if provider_access is None else provider_access
    agent = {
        "command": {"pi": "/usr/local/lib/symmetry-pi/pi", "opencode": "/usr/local/bin/opencode",
                    "codex": "/usr/local/bin/codex", "claude_code": "/usr/local/bin/claude"}[kind],
        "args": ["--provider", "openai", "--model", model] if kind == "pi" else [],
        "input_mode": "json", "provider_access": provider_access, "interactive": True,
        "supervisory_control": False, "event_format": "jsonl",
        "env_allowlist": ["SYMMETRY_LINUX_V2_NATIVE_HOOK_MARKER_ROOT"],
    }
    if kind != "claude_code":
        agent["native_model"] = model
        agent["native_model_provider"] = "openai"
    value = {
        "control_plane_url": "http://127.0.0.1:4000", "allow_insecure_http": True,
        "state_dir": owner_state_dir, "linux_owner_cgroup_mount": "/sys/fs/cgroup",
        "linux_owner_delegated_path": "system.slice/symmetry-owner.service/manager",
        "linux_owner_socket": "/run/symmetry-owner/owner.sock",
        "machine_name": f"symmetry-linux-v2-{kind}-{fixture_identity_suffix}",
        "cleanup_timeout_ms": 120000, "agent_profiles": {profile: agent},
        "workspaces": {"native": {
            "policy": "git_clone_v2", "path": "", "repository": repository,
            "root": clone_root, "seed_root": seed_root, "ref": "", "cleanup": "never",
        }},
        "runtime": {
            "runtime_key": f"symmetry-linux-v2-{kind}-{fixture_identity_suffix}",
            "name": f"Linux v2 {kind} native acceptance {fixture_identity_suffix}",
            "capacity": 1, "agent_profile": profile, "workspace": "native",
            "repository_resource_id": resource_id, "harness_kind": kind,
            "harness_version": {"pi": "1.5.2", "opencode": "2.4.1", "codex": "0.168.0", "claude_code": "2.1.323"}[kind],
            "adapter_version": "symmetry-daemon:ci-linux-v2", "adapter_protocol_version": 1,
        },
    }
    if kind == "pi":
        value["pi_provider_extension_dir"] = pi_share
    return value

configs = {
    "pi-provider-action.json": config("pi", "pi-native", pi_model, pi_repository_id),
    "pi-helper-crash.json": config("pi", "pi-native", pi_model, pi_repository_id),
    "pi-daemon-crash.json": config("pi", "pi-native", pi_model, pi_repository_id),
    "pi-durability.json": config("pi", "pi-durability", pi_model, pi_durability_repository_id, provider_access=False),
    "opencode-health.json": config("opencode", "opencode-native", opencode_model, opencode_repository_id),
    "opencode-wsl2.json": config("opencode", "opencode-native", opencode_model, opencode_repository_id),
    "codex-containment.json": config("codex", "codex-native", "gpt-5.1-codex", opencode_repository_id),
    "claude-containment.json": config("claude_code", "claude-native", None, opencode_repository_id),
}
for name, value in configs.items():
    (fixture / name).write_text(json.dumps(value, separators=(",", ":")), encoding="utf-8")
if fixture_identity_suffix == "synthetic-goal-cleanup":
    cleanup_config = config("pi", "pi-durability", pi_model, pi_durability_repository_id, provider_access=False)
    cleanup_config["workspaces"]["native"].update({"repository": synthetic_source, "root": synthetic_clones, "seed_root": synthetic_seeds})
    (fixture / "synthetic-goal-cleanup.json").write_text(json.dumps(cleanup_config, separators=(",", ":")), encoding="utf-8")

private_home = fixture / "b-home"
containment_kind = {"codex-containment": "codex", "claude-containment": "claude_code"}.get(fixture_identity_suffix)
if containment_kind is not None:
    kind_directory = private_home / (".codex" if containment_kind == "codex" else ".claude")
    kind_directory.mkdir(parents=True, mode=0o700)
    if containment_kind == "codex":
        (kind_directory / "auth.json").write_text(
            json.dumps({"OPENAI_API_KEY": "containment-placeholder-no-credential"}), encoding="utf-8"
        )
        staged_files = [".codex/auth.json"]
    else:
        (kind_directory / ".credentials.json").write_text(
            json.dumps({"claudeAiOauth": {
                "accessToken": "containment-placeholder-no-credential",
                "refreshToken": "containment-placeholder-no-credential",
                "expiresAt": 4102444800000, "scopes": ["user:inference"],
            }}),
            encoding="utf-8",
        )
        staged_files = [".claude/.credentials.json"]
    recorded_files = sorted(path.relative_to(private_home).as_posix() for path in private_home.rglob("*") if path.is_file())
    if recorded_files != staged_files:
        raise SystemExit(f"containment fixture must stage exactly {staged_files}: {recorded_files}")
else:
    api_key = pathlib.Path(api_key_file).read_text(encoding="utf-8")
    (private_home / ".pi/agent").mkdir(parents=True, mode=0o700)
    (private_home / ".config/opencode").mkdir(parents=True, mode=0o700)
    (private_home / ".local/share/opencode").mkdir(parents=True, mode=0o700)
    (private_home / ".pi/agent/settings.json").write_text(
        json.dumps({"defaultProvider": "openai", "defaultModel": pi_model, "defaultThinkingLevel": authenticated_pi_thinking_level}),
        encoding="utf-8",
    )
    (private_home / ".pi/agent/auth.json").write_text(
        json.dumps({"openai": {"type": "api_key", "key": api_key}}), encoding="utf-8"
    )
    (private_home / ".pi/agent/models.json").write_text(
        json.dumps({"providers": {"openai": {
            "baseUrl": openai_base_url,
            "models": [{"id": pi_model, "api": "openai-completions", "reasoning": True, "thinkingLevelMap": {"minimal": "low"}}],
        }}}),
        encoding="utf-8",
    )
    if authenticated_pi_task_text:
        # The clause names its subject resource: the shared run also reaches provider-free Pi legs
        # whose subject resource differs, and those must not read this hash as their own.
        (private_home / ".pi/agent/APPEND_SYSTEM.md").write_text(
            authenticated_pi_task_text
            + "\n\nFor the task whose subject resource_id is "
            + pi_repository_id
            + ", the canonical subject_hash of its subject is "
            + canonical_subject_hash(source_commit, pi_repository_id, source_tree_digest)
            + ". Set it as the subject_hash field of your final TaskResult JSON object.\n",
            encoding="utf-8",
        )
    (private_home / ".config/opencode/opencode.json").write_text(
        json.dumps({
            "$schema": "https://opencode.ai/config.json",
            "model": f"openai/{opencode_model}", "small_model": f"openai/{opencode_model}", "autoupdate": False,
            "provider": {"openai": {"options": {"baseURL": openai_base_url}, "models": {opencode_model: {"name": opencode_model}}}},
        }),
        encoding="utf-8",
    )
    pi_routing = json.loads((private_home / ".pi/agent/models.json").read_text(encoding="utf-8"))
    opencode_routing = json.loads((private_home / ".config/opencode/opencode.json").read_text(encoding="utf-8"))
    pi_openai = pi_routing.get("providers", {}).get("openai", {})
    if pi_openai.get("baseUrl") != openai_base_url:
        raise SystemExit(f"pi models.json must route providers.openai.baseUrl to {openai_base_url!r}: {pi_openai.get('baseUrl')!r}")
    if not any(entry.get("id") == pi_model and entry.get("api") == "openai-completions" for entry in pi_openai.get("models", [])):
        raise SystemExit(f"pi models.json must carry a {pi_model!r} entry with api openai-completions: {pi_openai.get('models')!r}")
    opencode_openai = opencode_routing.get("provider", {}).get("openai", {})
    if opencode_openai.get("options", {}).get("baseURL") != openai_base_url:
        raise SystemExit(f"opencode.json must route provider.openai.options.baseURL to {openai_base_url!r}: {opencode_openai.get('options', {}).get('baseURL')!r}")
    if not opencode_routing.get("small_model"):
        raise SystemExit(f"opencode.json must set small_model: {opencode_routing.get('small_model')!r}")
    (private_home / ".local/share/opencode/auth.json").write_text(
        json.dumps({"openai": {"type": "api_key", "key": api_key}}), encoding="utf-8"
    )
PY

stage_derived_configs_and_b_home

for config in pi-provider-action.json pi-helper-crash.json pi-daemon-crash.json opencode-health.json opencode-wsl2.json codex-containment.json claude-containment.json; do
  sudo install -o root -g "$A_GID" -m 0640 "$fixture_root/$config" "$rootfs$OWNER_CONFIG_ROOT/$config"
  [[ "$(sudo stat -c '%u:%g:%a:%h' "$rootfs$OWNER_CONFIG_ROOT/$config")" == "0:$A_GID:640:1" ]] ||
    fail "owner-witness config must be singly-linked root:A mode 0640: $config"
done
if [[ "$fixture_case_set" == synthetic_goal_cleanup ]]; then
  sudo install -o root -g "$A_GID" -m 0640 \
    "$fixture_root/synthetic-goal-cleanup.json" \
    "$rootfs$SYNTHETIC_GOAL_CLEANUP_ROOT/config.json"
  [[ "$(sudo stat -c '%u:%g:%a:%h' "$rootfs$SYNTHETIC_GOAL_CLEANUP_ROOT/config.json")" == "0:$A_GID:640:1" ]] ||
    fail 'synthetic cleanup config must be singly-linked root:A mode 0640'
  machine_run_as "$A_USER" "$A_USER" /usr/bin/test -r "$SYNTHETIC_GOAL_CLEANUP_ROOT/config.json"
  if machine_run_as "$B_USER" "$B_USER" /usr/bin/test -r "$SYNTHETIC_GOAL_CLEANUP_ROOT/config.json"; then
    fail 'native B unexpectedly read the root-controlled synthetic cleanup config'
  fi
  machine_run_as "$B_USER" "$B_USER" /usr/bin/bash -c 'test -r "$1"' bash "$SYNTHETIC_GOAL_CLEANUP_ROOT" ||
    fail 'native B cannot read the synthetic cleanup case root the clone seed path sits under'
  machine_run_as "$B_USER" "$B_USER" /usr/bin/bash -c 'test -r "$1"' bash "$SYNTHETIC_GOAL_CLEANUP_SEEDS" ||
    fail 'native B cannot read the synthetic cleanup seed root'
  machine_run_as "$A_USER" "$A_USER" /usr/bin/bash -c '! test -w "$1"' bash "$SYNTHETIC_GOAL_CLEANUP_ROOT" ||
    fail 'native A unexpectedly gained write access to the root-controlled synthetic cleanup case root'
  [[ "$(sudo stat -c '%u:%g:%a' "$rootfs$SYNTHETIC_GOAL_CLEANUP_ROOT")" == "0:$A_GID:751" ]] ||
    fail 'synthetic cleanup case root must stay root:A mode 0751'
  expected_synthetic_cleanup_acl=$'user::rwx\nuser:'"$B_UID"$':r-x\ngroup::r-x\nmask::r-x\nother::--x'
  [[ "$(sudo getfacl -cpn -- "$rootfs$SYNTHETIC_GOAL_CLEANUP_ROOT")" == "$expected_synthetic_cleanup_acl" ]] ||
    fail 'synthetic cleanup case root must have exactly the fixture B-read ACL'
  [[ "$(sudo stat -c '%u:%g:%a' "$rootfs$SYNTHETIC_GOAL_CLEANUP_CLONES")" == "$B_UID:$B_GID:750" ]] ||
    fail 'synthetic cleanup clone root must stay B-owned mode 0750'
  expected_synthetic_cleanup_clone_acl=$'user::rwx\nuser:'"$A_UID"$':r-x\ngroup::---\nmask::r-x\nother::---\ndefault:user::rwx\ndefault:user:'"$A_UID"$':r-x\ndefault:group::---\ndefault:mask::r-x\ndefault:other::---'
  [[ "$(sudo getfacl -cpn -- "$rootfs$SYNTHETIC_GOAL_CLEANUP_CLONES")" == "$expected_synthetic_cleanup_clone_acl" ]] ||
    fail 'synthetic cleanup clone root must keep a non-writable default ACL mask so B-created binding/run/generation directories stay non-writable'
fi
for hold_after in "${OWNER_STAGE_REPLAY_HOLDS[@]}"; do
  stage_config="$fixture_root/stage-replay/$hold_after/config.json"
  stage_guest_config="$OWNER_STAGE_REPLAY_ROOT/$hold_after/config.json"
  sudo install -o root -g "$A_GID" -m 0640 "$stage_config" "$rootfs$stage_guest_config"
  [[ "$(sudo stat -c '%u:%g:%a:%h' "$rootfs$stage_guest_config")" == "0:$A_GID:640:1" ]] ||
    fail "stage replay config must be singly-linked root:A mode 0640: $hold_after"
done

install_remaining_configs_control_and_owner

# inside A's mode-0700 HOME; B cannot inspect A's checkout or test environment.
run_go_test() {
  local event_file=$1
  local go_package=$2
  local test_pattern=$3
  local test_mode=$4
  local request_environment=$5
  local request_path=$6
  local output_directory=$7
  shift 7
  [[ "${1:-}" == -- ]] || fail 'each exact Go witness invocation requires -- before its named test events'
  shift
  local -a expected_tests=("$@")
  (( ${#expected_tests[@]} > 0 )) || fail 'each exact Go witness invocation requires named test events'
  case "$test_mode" in
    pi-baseline|opencode-baseline|scratch|owner-fd-scratch|cleanup-root|cleanup-mounts-root|production|production-credential-gated|stage-replay|negative|synthetic-cleanup|peer-negative|legacy-v1|marker-reader) ;;
    *) fail "unknown Linux v2 acceptance Go test mode: $test_mode" ;;
  esac
  if [[ "$test_mode" == production || "$test_mode" == production-credential-gated ]]; then
    [[ -n "$request_environment" && -n "$request_path" && -n "$output_directory" ]] ||
      fail 'each production owner witness requires its exact request and private output directory'
    [[ "$test_mode" != production-credential-gated || "${#expected_tests[@]}" == 1 ]] ||
      fail 'a credential-gated production witness requires exactly one named test'
  elif [[ "$test_mode" == stage-replay || "$test_mode" == negative ]]; then
    [[ -z "$request_environment" && -z "$request_path" && -n "$output_directory" ]] ||
      fail 'bundle-based witnesses require their root and private output directory, not a single request'
  elif [[ "$test_mode" == synthetic-cleanup ]]; then
    [[ -z "$request_environment" && -z "$request_path" && -n "$output_directory" ]] ||
      fail 'synthetic cleanup requires its dedicated root and private output directory, not a Control request'
  elif [[ "$test_mode" == peer-negative ]]; then
    [[ -z "$request_environment" && -z "$request_path" && -z "$output_directory" ]] ||
      fail 'in-package peer-negative tests must not receive owner requests, output paths, or Control claims'
  else
    [[ -z "$request_environment" && -z "$request_path" && -z "$output_directory" ]] ||
      fail 'non-production witness modes must not receive owner requests or output directories'
  fi
  machine_run_count=$((machine_run_count + 1))
  local unit="${machine}-go-test-${machine_run_count}"
  local status=0
  local test_home=$A_HOME
  local test_gocache=$A_HOME/.cache/go-build
  local test_gotmp=$A_HOME/.cache/tmp
  local -a identity_args=(--uid="$A_USER" --gid="$A_USER")
  if [[ "$test_mode" == cleanup-root || "$test_mode" == cleanup-mounts-root ]]; then
    test_home=/root
    test_gocache=/root/.cache/go-build
    test_gotmp=/root/.cache/tmp
    identity_args=()
  fi
  local -a command=(
    sudo systemd-run --machine="$machine" --quiet --wait --pipe --collect
    --unit="$unit" "${identity_args[@]}"
    --property="WorkingDirectory=$A_HOME/ci-source/daemon"
    --setenv="HOME=$test_home"
    --setenv="PATH=$A_HOME/.ci-go/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
    --setenv="GOROOT=$A_HOME/.ci-go"
    --setenv="GOMODCACHE=$A_HOME/.ci-gomod"
    --setenv="GOCACHE=$test_gocache"
    --setenv="GOTMPDIR=$test_gotmp"
    --setenv=CGO_ENABLED=0
    --setenv=GOFLAGS=-mod=readonly
    --setenv="SYMMETRY_LINUX_OWNER_READBACK_CHANNEL=$READBACK_CHANNEL"
  )
  # The bundle-based witnesses stand in for the installed daemon, whose units set UMask=0077;
  # without it the clone seed's new A-owned refs are B-accessible and its own revalidation refuses.
  case "$test_mode" in
    stage-replay|negative|production|production-credential-gated) command+=(--property=UMask=0077) ;;
  esac
  if [[ "$test_mode" == production || "$test_mode" == production-credential-gated ]]; then
    machine_run_as "$A_USER" "$A_USER" /usr/bin/mkdir -m 0700 -p "$output_directory"
    command+=(
      --setenv="SYMMETRY_PRODUCTION_LINUX_V2_NATIVE_HOOK_MARKER_ROOT=$NATIVE_HOOK_MARKER_ROOT"
      --setenv=SYMMETRY_PRODUCTION_LINUX_V2_NATIVE_WITNESS=1
      --setenv="SYMMETRY_PRODUCTION_LINUX_V2_NATIVE_PI_CONFIG=$OWNER_CONFIG_ROOT/pi-provider-action.json"
      --setenv="SYMMETRY_PRODUCTION_LINUX_V2_NATIVE_PI_CRASH_CONFIG=$OWNER_CONFIG_ROOT/pi-helper-crash.json"
      --setenv="SYMMETRY_PRODUCTION_LINUX_V2_NATIVE_PI_DAEMON_CRASH_CONFIG=$OWNER_CONFIG_ROOT/pi-daemon-crash.json"
      --setenv="SYMMETRY_PRODUCTION_LINUX_V2_NATIVE_OPENCODE_CONFIG=$OWNER_CONFIG_ROOT/opencode-health.json"
      --setenv="SYMMETRY_PRODUCTION_LINUX_V2_NATIVE_WSL2_CONFIG=$OWNER_CONFIG_ROOT/opencode-wsl2.json"
      --setenv="SYMMETRY_PRODUCTION_LINUX_V2_NATIVE_CODEX_CONFIG=$OWNER_CONFIG_ROOT/codex-containment.json"
      --setenv="SYMMETRY_PRODUCTION_LINUX_V2_NATIVE_CLAUDE_CONFIG=$OWNER_CONFIG_ROOT/claude-containment.json"
      --setenv="SYMMETRY_PRODUCTION_LINUX_V2_NATIVE_CONTROL_RECEIPT_ROOT=$OWNER_CONTROL_RECEIPT_ROOT"
      --setenv="SYMMETRY_PRODUCTION_LINUX_V2_NATIVE_CONTROL_RECEIPT_CONTEXT_ROOT=$OWNER_CONTROL_RECEIPT_CONTEXT_ROOT"
      "--setenv=$request_environment=$request_path"
      "--setenv=SYMMETRY_PRODUCTION_LINUX_V2_NATIVE_WITNESS_OUTPUT_DIR=$output_directory"
    )
    if [[ -n "${codex_executable_sha:-}" ]]; then
      command+=(--setenv="SYMMETRY_PRODUCTION_LINUX_V2_NATIVE_CODEX_BINARY_SHA256=sha256:$codex_executable_sha")
    fi
    if [[ -n "${claude_executable_sha:-}" ]]; then
      command+=(--setenv="SYMMETRY_PRODUCTION_LINUX_V2_NATIVE_CLAUDE_BINARY_SHA256=sha256:$claude_executable_sha")
    fi
  else
    append_non_production_go_test_args "$test_mode" "$output_directory"
  fi
  command+=(-- "$A_HOME/.ci-go/bin/go" test -count=1 -timeout 900s -json "$go_package" -run "$test_pattern")
  "${command[@]}" >"$event_file" 2>&1 || status=$?
  if [[ "$fixture_case_set" == stale_leaf && "$test_mode" == negative ]]; then
    # Read as A inside the guest, before diagnostics or success cleanup remove the exact request.
    if ! (machine_run_as "$A_USER" "$A_USER" /usr/bin/timeout 5s /usr/bin/python3 \
      "$A_HOME/ci-source/scripts/ci/linux_v2_stale_leaf_timeline.py" \
      "$OWNER_NEGATIVE_ROOT/stale_leaf/request.json" "$OWNER_BARRIER_ROOT/negative-root/stale_leaf/request" \
      "$DAEMON_SERVICE_STATE_DIR/runs") >"$fixture_root/stale-leaf-timeline.json" 2>/dev/null; then
      rm -f -- "$fixture_root/stale-leaf-timeline.json" || true
      printf 'Optional stale-leaf timeline could not be collected.\n' >&2
    fi
  fi
  local -a event_gate=(python3 "$repo/scripts/ci/assert-go-test-json.py" "$event_file")
  local gate_message='Required native Go witness did not produce exact run/pass/skip=0 events'
  if [[ "$test_mode" == production-credential-gated ]]; then
    event_gate+=(--package github.com/wxxb789/symmetry/daemon/e2e --credential-gated "${expected_tests[0]}")
    gate_message='Required credential-gated native Go witness did not produce its exact placeholder-credential event shape'
  fi
  if ! "${event_gate[@]}" "${expected_tests[@]}"; then
    printf '%s (go test exit=%s).\n' "$gate_message" "$status" >&2
    # The JSON gate reports counts only; the non-JSON lines name the invocation failure.
    grep --invert-match --extended-regexp '^\{' "$event_file" | head -n 5 | print_filtered_output_lines || true
    print_witness_output_lines "$event_file" "${expected_tests[@]}"
    print_witness_failure_context "$output_directory" "$event_file" "${expected_tests[@]}"
    return 1
  fi
  if (( status != 0 )) && [[ "$test_mode" != production-credential-gated ]]; then
    printf 'Required native Go witness exited with status %s.\n' "$status" >&2
    print_witness_output_lines "$event_file" "${expected_tests[@]}"
    print_witness_failure_context "$output_directory" "$event_file" "${expected_tests[@]}"
    return "$status"
  fi
}

prepare_owner_request() {
  local fixture_case=$1
  local request_case=$2
  local config_source=$3
  local barrier_directory=$4
  local guest_request=$5
  local hold_after=${6:-}
  local keep_source=${7:-}
  local receipt_context_output=${8:-}
  local replay_required=${9:-false}
  local fresh_guest_request=${10:-}
  local run_metadata="$fixture_root/run-$fixture_case.json"
  local request_source="$fixture_root/request-$fixture_case.json"

  [[ -f "$config_source" ]] || fail "missing per-case production config: $config_source"
  (
    cd "$repo/control"
    env -u GH_TOKEN -u GITHUB_TOKEN -u SYMMETRY_OPENAI_API_KEY MIX_ENV=prod \
      mix run --no-start ../scripts/ci/provision-linux-v2-control-claims.exs schedule \
        "$control_fixture" "$fixture_case" "$run_metadata"
  )
  local -a writer=(
    python3 "$repo/scripts/ci/write-linux-v2-owner-request.py"
    "$request_case" "$run_metadata" "$config_source" "$barrier_directory"
    "$control_url" "$machine_token_file" "$request_source"
  )
  if [[ -n "$hold_after" ]]; then
    writer+=("$hold_after")
  fi
  "${writer[@]}"
  if [[ -n "$fresh_guest_request" ]]; then
    local fresh_request_source="$fixture_root/request-$fixture_case-fresh.json"
    cp -- "$request_source" "$fresh_request_source"
    chmod 0600 "$fresh_request_source"
    stage_owner_request_file "$fresh_request_source" "$fresh_guest_request" "$fixture_case-fresh"
  fi
  if [[ "$replay_required" == true ]]; then
    python3 "$repo/scripts/ci/linux_v2_acceptance_helpers.py" set-replay-required "$request_source"
  elif [[ "$replay_required" != false ]]; then
    fail "invalid replay-required owner request selector: $replay_required"
  fi
  python3 "$repo/scripts/ci/linux_v2_acceptance_helpers.py" append-request-secrets \
    "$request_source" "$evidence_secret_values_file"
  chmod 0600 "$evidence_secret_values_file"
  if [[ -n "$keep_source" ]]; then
    cp -- "$request_source" "$keep_source"
    chmod 0600 "$keep_source"
  fi
  if [[ -n "$receipt_context_output" ]]; then
    local context_run_id
    context_run_id=$(python3 "$repo/scripts/ci/linux_v2_acceptance_helpers.py" write-receipt-context \
      "$run_metadata" "$receipt_context_output")
    local guest_context="$OWNER_CONTROL_RECEIPT_CONTEXT_ROOT/$fixture_case/$context_run_id.json"
    sudo install -o root -g "$A_GID" -m 0440 "$receipt_context_output" "$rootfs$guest_context"
    [[ "$(sudo stat -c '%u:%g:%a:%h' "$rootfs$guest_context")" == "0:$A_GID:440:1" ]] ||
      fail "Control receipt binding must be singly-linked root:A mode 0440: $fixture_case"
    machine_run_as "$A_USER" "$A_USER" /usr/bin/test -r "$guest_context"
    if machine_run_as "$B_USER" "$B_USER" /usr/bin/test -r "$guest_context"; then
      fail "native B unexpectedly read the root-owned Control receipt binding: $fixture_case"
    fi
  fi
  stage_owner_request_file "$request_source" "$guest_request" "$fixture_case"
  rm -f -- "$run_metadata"
}

owner_witness_case_identity() {
  case "$1" in
    pi_provider_action)
      printf '%s\t%s\t%s\t%s\n' pi-provider-action.json \
        SYMMETRY_PRODUCTION_LINUX_V2_NATIVE_PI_REQUEST TestProductionLinuxV2PiNativeProviderAction 1
      ;;
    opencode_native_health)
      printf '%s\t%s\t%s\t%s\n' opencode-health.json \
        SYMMETRY_PRODUCTION_LINUX_V2_NATIVE_OPENCODE_REQUEST TestProductionLinuxV2OpenCodeNativeHealth 0
      ;;
    helper_sigkill_detached_child)
      printf '%s\t%s\t%s\t%s\n' pi-helper-crash.json \
        SYMMETRY_PRODUCTION_LINUX_V2_NATIVE_PI_CRASH_REQUEST TestProductionLinuxV2HelperSIGKILLAnchorReapsDetachedChild 1
      ;;
    daemon_sigkill_helper_survives_detached_child)
      printf '%s\t%s\t%s\t%s\n' pi-daemon-crash.json \
        SYMMETRY_PRODUCTION_LINUX_V2_NATIVE_PI_DAEMON_CRASH_REQUEST TestProductionLinuxV2DaemonSIGKILLHelperSurvivesDetachedChild 1
      ;;
    codex_containment)
      printf '%s\t%s\t%s\t%s\n' codex-containment.json \
        SYMMETRY_PRODUCTION_LINUX_V2_NATIVE_CODEX_REQUEST TestProductionLinuxV2CodexNativeContainment 0
      ;;
    claude_containment)
      printf '%s\t%s\t%s\t%s\n' claude-containment.json \
        SYMMETRY_PRODUCTION_LINUX_V2_NATIVE_CLAUDE_REQUEST TestProductionLinuxV2ClaudeNativeContainment 0
      ;;
    *)
      fail "unknown production Linux v2 owner witness case: $1"
      ;;
  esac
}

owner_witness_case_test_name() {
  owner_witness_case_identity "$1" | cut -f3
}

record_credential_gated_leg() {
  local case_name=$1
  local test_name=$2
  credential_gated_cases+=("$case_name")
  credential_gated_tests+=("$test_name")
  printf 'credential-gated: %s (%s) is NOT proven: the ratified placeholder provider credential cannot produce an authentic Pi provider turn, so this leg is not counted as passed.\n' \
    "$case_name" "credential_gated_${case_name}" >&2
}

write_credential_gated_declaration() {
  local declaration="$fixture_root/credential-gated-legs.json"
  python3 - "$declaration" "$source_tree_digest" "${credential_gated_cases[@]}" -- "${credential_gated_tests[@]}" <<'PY'
import json
import pathlib
import sys

declaration = pathlib.Path(sys.argv[1])
separator = sys.argv.index("--")
cases = sys.argv[3:separator]
tests = sys.argv[separator + 1:]
legs = [
    {
        "case": case,
        "test": test,
        "outcome": "credential_gated_" + case,
        "test_result": "failed" if case == "pi_provider_action" else "not_run",
    }
    for case, test in sorted(zip(cases, tests))
]
declaration.write_text(
    json.dumps(
        {
            "version": 1,
            "mode": "placeholder_provider_credential",
            "credential_environment_variable": "SYMMETRY_OPENAI_API_KEY",
            "harness": "pi",
            "source_tree_digest": sys.argv[2],
            "legs": legs,
        },
        separators=(",", ":"),
        sort_keys=True,
    )
    + "\n",
    encoding="utf-8",
)
declaration.chmod(0o600)
PY
}

run_credential_gated_pi_provider_leg() {
  local event_file=$1
  local case_name=pi_provider_action
  local config_file
  local request_environment
  local test_name
  local identity
  identity=$(owner_witness_case_identity "$case_name")
  IFS=$'\t' read -r config_file request_environment test_name _ <<<"$identity"
  local guest_request="$OWNER_REQUEST_ROOT/$case_name.json"
  local output_directory="$A_HOME/ci-fixture/witness-output/$case_name"
  prepare_owner_request "$case_name" "$case_name" "$fixture_root/$config_file" \
    "$OWNER_BARRIER_ROOT/$case_name" "$guest_request"
  if ! run_go_test "$event_file" ./e2e "^${test_name}$" production-credential-gated \
    "$request_environment" "$guest_request" "$output_directory" -- "$test_name"; then
    fail "the credential-gated $case_name leg did not produce the expected placeholder-credential stop"
  fi
  machine_run /usr/bin/rm -f -- "$guest_request"
  record_credential_gated_leg "$case_name" "$test_name"
}

pi_legacy_refusal_events="$fixture_root/pi-legacy-provider-refusal.json"
opencode_legacy_refusal_events="$fixture_root/opencode-legacy-health-refusal.json"
owner_events="$fixture_root/linux-v2-peer-scratch.json"
v2_pi_events="$fixture_root/linux-v2-native-pi-e2e.json"
v2_opencode_events="$fixture_root/linux-v2-native-opencode-e2e.json"
v2_crash_events="$fixture_root/linux-v2-native-detached-crash.json"
v2_daemon_crash_events="$fixture_root/linux-v2-native-daemon-crash.json"
v2_stage_replay_events="$fixture_root/linux-v2-native-stage-replay.json"
v2_ack_loss_events="$fixture_root/linux-v2-native-ack-loss-replay.json"
v2_helper_stop_loss_events="$fixture_root/linux-v2-native-helper-stop-response-loss.json"
v2_helper_ack_loss_events="$fixture_root/linux-v2-native-helper-ack-response-loss.json"
v2_helper_launcher_loss_events="$fixture_root/linux-v2-native-helper-launcher-response-loss.json"
v2_helper_exit_before_register_events="$fixture_root/linux-v2-native-helper-exit-before-register.json"
v2_negative_events="$fixture_root/linux-v2-native-stale-owner-requests.json"
v2_migration_events="$fixture_root/linux-v2-native-migration-denial.json"
v2_receipt_persist_events="$fixture_root/linux-v2-native-receipt-persist-failure.json"
v2_stale_leaf_events="$fixture_root/linux-v2-native-stale-leaf.json"
v2_alternate_mount_events="$fixture_root/linux-v2-native-alternate-mount.json"
v2_pid_reuse_events="$fixture_root/linux-v2-native-literal-pid-reuse.json"
v2_b_cleanup_denial_events="$fixture_root/linux-owner-b-cleanup-denial.json"
v2_cgroup_mount_cleanup_events="$fixture_root/linux-owner-cross-mount-cleanup.json"
v2_unexpected_cgroup_procs_fd_events="$fixture_root/linux-owner-unexpected-cgroup-procs-fd.json"
v2_v1_replay_events="$fixture_root/linux-v2-native-v1-replay.json"
v2_marker_reader_events="$fixture_root/linux-v2-native-marker-reader.json"
v2_synthetic_goal_cleanup_events="$fixture_root/linux-v2-synthetic-goal-cleanup.json"
v2_peer_negative_pi_events="$fixture_root/linux-v2-peer-negative-pi.json"
v2_peer_negative_opencode_events="$fixture_root/linux-v2-peer-negative-opencode.json"
v2_codex_containment_events="$fixture_root/linux-v2-codex-containment.json"
v2_codex_stage_replay_events="$fixture_root/linux-v2-codex-stage-replay.json"
v2_claude_containment_events="$fixture_root/linux-v2-claude-containment.json"
v2_claude_stage_replay_events="$fixture_root/linux-v2-claude-stage-replay.json"
start_readback_reader
case "$fixture_case_set" in
  shared)
    # Legacy Linux owners must fail before effects; installed-v2 positives run separately below.
    run_go_test "$pi_legacy_refusal_events" ./internal/harness/pi '^TestLinuxLegacyPiProviderBridgeRefusesBeforeProviderAction$' \
      pi-baseline '' '' '' -- TestLinuxLegacyPiProviderBridgeRefusesBeforeProviderAction
    run_go_test "$opencode_legacy_refusal_events" ./internal/harness/opencode '^TestLinuxLegacyOpenCodeRefusesBeforeReadinessRequest$' \
      opencode-baseline '' '' '' -- TestLinuxLegacyOpenCodeRefusesBeforeReadinessRequest
    run_go_test "$v2_b_cleanup_denial_events" ./cmd/symmetry-linux-launcher \
      '^TestInstalledLinuxOwnerCleanupRejectsBCallerScratch$' cleanup-root \
      '' '' '' -- TestInstalledLinuxOwnerCleanupRejectsBCallerScratch
    run_go_test "$v2_cgroup_mount_cleanup_events" ./internal/launchercore \
      '^TestCloneCleanupRejectsCrossMountEntry$' cleanup-mounts-root \
      '' '' '' -- TestCloneCleanupRejectsCrossMountEntry
    run_unexpected_cgroup_procs_fd_witness "$v2_unexpected_cgroup_procs_fd_events"
    run_go_test "$owner_events" ./native/linux-gate/protocol \
      '^TestInstalledLinuxOwner(BoundaryScratch|CloneCheckoutScratch|CloneCleanupScratch|CloneCleanupParentDeathScratch)$' \
      scratch '' '' '' -- \
      TestInstalledLinuxOwnerBoundaryScratch \
      TestInstalledLinuxOwnerCloneCheckoutScratch \
      TestInstalledLinuxOwnerCloneCleanupScratch \
      TestInstalledLinuxOwnerCloneCleanupParentDeathScratch
    run_go_test "$v2_marker_reader_events" ./e2e '^TestProductionLinuxV2HookMarkerReaderRejectsHostileEntries$' \
      marker-reader '' '' '' -- \
      TestProductionLinuxV2HookMarkerReaderRejectsHostileEntries \
      TestProductionLinuxV2HookMarkerReaderRejectsHostileEntries/release-marker-inherits-directory-gid \
      TestProductionLinuxV2HookMarkerReaderRejectsHostileEntries/symlink \
      TestProductionLinuxV2HookMarkerReaderRejectsHostileEntries/fifo \
      TestProductionLinuxV2HookMarkerReaderRejectsHostileEntries/oversized

    if (( placeholder_provider_credential )); then
      run_credential_gated_pi_provider_leg "$v2_pi_events"
    else
      run_native_owner_witness pi_provider_action "$v2_pi_events"
    fi
    run_go_test "$v2_peer_negative_pi_events" ./internal/harness/pi \
      '^TestProviderBridgeQualifiedNonDumpablePeerFailsClosedBeforeProviderAction$' peer-negative \
      '' '' '' -- TestProviderBridgeQualifiedNonDumpablePeerFailsClosedBeforeProviderAction
    if (( placeholder_provider_credential )); then
      record_credential_gated_leg helper_sigkill_detached_child \
        "$(owner_witness_case_test_name helper_sigkill_detached_child)"
      record_credential_gated_leg daemon_sigkill_helper_survives_detached_child \
        "$(owner_witness_case_test_name daemon_sigkill_helper_survives_detached_child)"
      # The retained Pi RunJournal can fence later witnesses before the arm reaches its tail.
      write_credential_gated_declaration
    else
      run_native_owner_witness helper_sigkill_detached_child "$v2_crash_events"
      run_native_owner_witness daemon_sigkill_helper_survives_detached_child "$v2_daemon_crash_events"
    fi
    run_stage_replay_cases "$v2_stage_replay_events" \
      reservation_durable helper_bound gate_bound handoff_prepared handoff_committed lease_armed \
      checkout_ready native_release stop_receipt_durable leaf_removed journal_cleared
    run_ack_loss_replay_cases "$v2_ack_loss_events" \
      helper_bound gate_bound handoff_prepared handoff_committed lease_armed checkout_ready \
      stop_receipt_durable native_release journal_cleared
    run_helper_exit_after_release_before_native_register_witness "$v2_helper_exit_before_register_events"
    run_helper_response_loss_witnesses "$v2_helper_stop_loss_events" \
      "$v2_helper_ack_loss_events" "$v2_helper_launcher_loss_events"
    run_receipt_persist_failure_witness "$v2_receipt_persist_events"
    run_literal_pid_reuse_witness "$v2_pid_reuse_events"
    run_legacy_v1_replay_witness "$v2_v1_replay_events"
    run_native_owner_witness opencode_native_health "$v2_opencode_events"
    run_go_test "$v2_peer_negative_opencode_events" ./internal/harness/opencode \
      '^(TestOpenCodeQualifiedStartNamespacePeerDenials|TestOpenCodeQualifiedNonDumpablePeerDeniedBeforeHTTP)$' \
      peer-negative '' '' '' -- \
      TestOpenCodeQualifiedStartNamespacePeerDenials \
      TestOpenCodeQualifiedStartNamespacePeerDenials/changed_start_identity \
      TestOpenCodeQualifiedStartNamespacePeerDenials/wrong_user_namespace \
      TestOpenCodeQualifiedNonDumpablePeerDeniedBeforeHTTP
    ;;
  stage_replay_create_started)
    run_stage_replay_case "$v2_stage_replay_events" create_started
    ;;
  stage_replay_leaf_bound)
    run_stage_replay_case "$v2_stage_replay_events" leaf_bound
    ;;
  stage_replay_launcher_bound)
    run_stage_replay_case "$v2_stage_replay_events" launcher_bound
    ;;
  ack_loss_launcher_bound)
    run_ack_loss_replay_case "$v2_ack_loss_events" launcher_bound
    ;;
  codex_containment)
    run_native_owner_witness codex_containment "$v2_codex_containment_events"
    run_kind_stage_replay_case "$v2_codex_stage_replay_events" codex
    ;;
  claude_containment)
    run_native_owner_witness claude_containment "$v2_claude_containment_events"
    run_kind_stage_replay_case "$v2_claude_stage_replay_events" claude
    ;;
  stale_leaf)
    run_stale_leaf_identity_witness "$v2_stale_leaf_events"
    ;;
  migration)
    run_migration_denial_witness "$v2_migration_events"
    ;;
  alternate_mount_refusal)
    run_alternate_mount_refusal_witness "$v2_alternate_mount_events"
    ;;
  stale_journal_run_key|stale_journal_run_key_legacy|stale_journal_fence|stale_journal_subject)
    run_stale_owner_request_denial "$v2_negative_events" "$fixture_case_set"
    ;;
  synthetic_goal_cleanup)
    run_go_test "$v2_synthetic_goal_cleanup_events" ./e2e \
      '^TestProductionLinuxV2CloneCleanupAuthenticatedScratch$' synthetic-cleanup \
      '' '' "$A_HOME/ci-fixture/witness-output/synthetic-goal-cleanup" -- \
      TestProductionLinuxV2CloneCleanupAuthenticatedScratch
    ;;
esac
stop_readback_reader
machine_run_as "$A_USER" "$A_USER" /usr/bin/rmdir "$OWNER_TEST_LEAF"

if (( ${#credential_gated_cases[@]} > 0 )); then
  printf 'Linux amd64 A/B case set %s completed with %s credential-gated authentic-provider legs (%s). The authentic provider turn is NOT proven for them, so this case set is not passed; the exported evidence names every outcome.\n' \
    "$fixture_case_set" "${#credential_gated_cases[@]}" "${credential_gated_cases[*]}" >&2
  exit 1
fi

printf 'Linux amd64 A/B case set %s completed; verifying guest/Control teardown and exporting allowlisted evidence. This witness does not establish Goal acceptance or promote native capabilities.\n' \
  "$fixture_case_set"
