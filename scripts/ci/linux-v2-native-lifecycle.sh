# shellcheck shell=bash
# Guest lifecycle, teardown, redaction/diagnostic reporting, and Go test mode wiring
# for scripts/ci/linux-v2-native-acceptance.sh. Sourced; never executed directly.

guest_stopped_proven() {
  [[ -n "$systemd_unit" ]] || return 1
  [[ -n "$guest_control_group" && -n "$guest_cgroup_identity" ]] || return 1
  local active_state main_pid cgroup_dir current_identity
  active_state=$(sudo systemctl show --property=ActiveState --value "$systemd_unit" 2>/dev/null) || return 1
  main_pid=$(sudo systemctl show --property=MainPID --value "$systemd_unit" 2>/dev/null) || return 1
  [[ "$active_state" == inactive || "$active_state" == failed ]] || return 1
  [[ "$main_pid" == 0 ]] || return 1
  cgroup_dir="/sys/fs/cgroup$guest_control_group"
  if sudo test -d "$cgroup_dir"; then
    current_identity=$(sudo stat --dereference --format='%d:%i' "$cgroup_dir" 2>/dev/null) || return 1
    [[ "$current_identity" == "$guest_cgroup_identity" ]] || return 1
    sudo grep --fixed-strings --line-regexp --quiet 'populated 0' "$cgroup_dir/cgroup.events" || return 1
  fi
  return 0
}

pin_guest_cgroup_while_active() {
  local active_state main_pid control_group cgroup_dir identity
  for _ in {1..300}; do
    active_state=$(sudo systemctl show --property=ActiveState --value "$systemd_unit" 2>/dev/null) || return 1
    main_pid=$(sudo systemctl show --property=MainPID --value "$systemd_unit" 2>/dev/null) || return 1
    control_group=$(sudo systemctl show --property=ControlGroup --value "$systemd_unit" 2>/dev/null) || return 1
    if [[ "$active_state" == active && "$main_pid" =~ ^[1-9][0-9]*$ &&
          "$control_group" == /* && "$control_group" != / ]]; then
      cgroup_dir="/sys/fs/cgroup$control_group"
      if sudo test -d "$cgroup_dir"; then
        identity=$(sudo stat --dereference --format='%d:%i' "$cgroup_dir" 2>/dev/null) || return 1
        [[ "$identity" =~ ^[0-9]+:[0-9]+$ ]] || return 1
        guest_control_group=$control_group
        guest_cgroup_identity=$identity
        return 0
      fi
    fi
    sleep 0.1
  done
  return 1
}

wait_for_guest_stop() {
  local seconds=$1
  for ((second = 0; second < seconds; second++)); do
    guest_stopped_proven && return 0
    sleep 1
  done
  guest_stopped_proven
}

stage_guest_binary() {
  local source=$1 guest=$2 expected_sha=$3 label=$4 release=$5
  sudo install -o root -g root -m 0755 "$source" "$rootfs$guest"
  [[ "$(sudo sha256sum "$rootfs$guest" | cut -d' ' -f1)" == "$expected_sha" ]] ||
    fail "staged $label digest differs from the pinned $release release"
}

# Defined before the EXIT trap's exporter: an early fixture failure must still export cleanly.
print_witness_document() {
  local document=$1
  sudo test -s "$document" || return 0
  sudo jq -c '{case, harness, native_version, owner_witness_outcome, failure_category, recovery_state,
    installed_owner_verified, native_binary, native_open_reached: .containment.native_open_reached}' \
    "$document" >&2 || true
}

# Guest daemon output is echoed only through the same secret-values filter and 400-byte bound
# as the witness event lines; each caller names the block the lines belong to.
print_filtered_output_lines() {
  redact_evidence_lines drop 400 40 "$evidence_secret_values_file" >&2 || true
}

# A stalled witness prints nothing, and its one error line can exceed the shared
# length bound, so truncate and redact instead of dropping the only named cause.
print_witness_stderr_tail() {
  local path=$1
  sudo test -s "$path" || return 0
  printf 'owner-witness command stderr (bounded last 20 lines):\n' >&2
  sudo tail --lines=20 -- "$path" |
    redact_evidence_lines truncate 400 0 "$evidence_secret_values_file" >&2 || true
}

cleanup() {
  status=$?
  trap - EXIT INT TERM
  set +e
  cleanup_failed=0
  guest_stopped=1
  control_stopped=1
  if (( guest_unit_attempted )); then
    if [[ -n "$machine" ]]; then
      timeout 30s sudo systemd-run --machine="$machine" --quiet --wait --pipe --collect \
        --unit="${machine}-poweroff" /usr/bin/systemctl poweroff >/dev/null 2>&1
    fi
    if ! wait_for_guest_stop 30; then
      sudo systemctl --no-block stop "$systemd_unit" >/dev/null 2>&1
      if ! wait_for_guest_stop 90; then
        sudo systemctl kill --signal=SIGKILL --kill-whom=all "$systemd_unit" >/dev/null 2>&1
        if ! wait_for_guest_stop 30; then
          guest_stopped=0
          cleanup_failed=1
          printf 'Guest stop could not be proven; retaining private rootfs and recovery material at %s\n' "$fixture_root" >&2
        fi
      fi
    fi
    if (( guest_stopped )); then
      if ! guest_stopped_proven; then
        guest_stopped=0
        cleanup_failed=1
        printf 'Guest unit/cgroup is not physically empty; retaining private rootfs at %s\n' "$fixture_root" >&2
      else
        sudo systemctl reset-failed "$systemd_unit" >/dev/null 2>&1 || true
      fi
    fi
  fi
  if (( control_started )); then
    control_stopped=0
    timeout 30s env -u GH_TOKEN -u GITHUB_TOKEN -u SYMMETRY_OPENAI_API_KEY \
      "GH_CONFIG_DIR=$control_gh_config_dir" "$control_bin" stop >/dev/null 2>&1
    control_stop_status=$?
    for _ in {1..30}; do
      if ! curl --fail --silent --show-error --max-time 1 http://127.0.0.1:4000/healthz >/dev/null 2>&1; then
        control_stopped=1
        break
      fi
      sleep 1
    done
    if (( ! control_stopped )); then
      cleanup_failed=1
      printf 'Control release did not stop within the bounded cleanup window; retaining private fixture at %s\n' "$fixture_root" >&2
    elif (( control_stop_status != 0 )); then
      cleanup_failed=1
      printf 'Control stop command failed (status=%s); retaining private fixture at %s\n' \
        "$control_stop_status" "$fixture_root" >&2
    fi
  fi

  if (( guest_stopped )); then
    if ! export_native_evidence "$status"; then
      cleanup_failed=1
      sudo rm -f -- "$evidence_directory/manifest.json" >/dev/null 2>&1
      printf 'Allowlisted evidence could not be safely exported; retaining private fixture at %s\n' "$fixture_root" >&2
    fi
  fi
  # Stopping the guest does not retire any App journal or retained checkout.
  # Keep the private source material; only allowlisted summaries leave the runner.
  if [[ -d "$fixture_root" ]]; then
    printf 'Retaining protected fixture recovery directory: %s\n' "$fixture_root" >&2
  fi
  if (( cleanup_failed )) && (( status == 0 )); then
    status=1
  fi
  if (( cleanup_failed )); then
    sudo rm -f -- "$evidence_directory/manifest.json" >/dev/null 2>&1
  fi
  if (( status == 0 && cleanup_failed == 0 )); then
    printf 'Linux amd64 installed A/B case set %s passed after verified guest/Control stop and allowlisted evidence export; private journals/checkouts remain retained, and guest teardown is not a containment StopReceipt.\n' \
      "$fixture_case_set"
  fi
  exit "$status"
}

print_witness_journal_progress() {
  local include_identity=${1:-false}
  printf 'owner witness RunJournal progress (secret-free projection):\n' >&2
  sudo bash -c '
for file in "$1"/runs/journal-*.json; do
  [ -f "$file" ] || continue
  printf "%s " "${file##*/}"
  jq -c --argjson include_identity "$2" "{local_state, has_claim_grant: (.lease_token != null), has_clone_intent: (.linux_clone_intent != null), has_seed_receipt: (.linux_clone_seed_receipt != null), recovery_required: (.workspace_recovery_required // false),
    provider_action_intents: ((.provider_action_intents // []) | {count: length, recent: (.[-10:] | map({outcome, failure_code}))})} +
    (if \$include_identity then {claim_id, run_id, generation, runtime_id, claimed_runtime_epoch} else {} end)" "$file" 2>/dev/null ||
    printf "%s\n" "{unreadable}"
done' bash "$rootfs$DAEMON_SERVICE_STATE_DIR" "$include_identity" | head -n 20 |
    redact_evidence_lines truncate 4096 0 >&2 || true
}

# A failed witness is named from its document, journals, markers and configs, and from the
# bounded private stderr log the e2e keeps beside its witnesses.
print_witness_failure_context() {
  local output_directory=$1 event_file=$2
  shift 2
  local name document
  local probe_log="$fixture_root/witness-config-probe.log"
  local go_output='fromjson? | objects | select(.Action == "output") | .Output | strings'
  printf 'Go witness source-location output (case set %s, redacted last 20 matches):\n' "$fixture_case_set" >&2
  jq -Rrj "$go_output" "$event_file" |
    grep -E '^[[:space:]]*[^[:space:]]+\.go:[0-9]+:' | tail -n 20 |
    redact_evidence_lines truncate 400 0 >&2 || true
  printf 'Go witness failure summaries (case set %s, redacted last 20 matches):\n' "$fixture_case_set" >&2
  jq -Rrj "$go_output" "$event_file" |
    grep -E '^[[:space:]]*--- FAIL:|^FAIL([[:space:]]|$)' | tail -n 20 |
    redact_evidence_lines truncate 400 0 >&2 || true
  if [[ -n "$output_directory" ]]; then
    for name in "$@"; do
      document="$rootfs$output_directory/${name//\//_}.json"
      print_witness_document "$document"
    done
    print_witness_stderr_tail "$rootfs$output_directory/owner-witness.stderr"
  fi
  # A witness that stalls before its requested boundary leaves its progress only in the
  # journal, the stage markers and the owner service journal; print all three, redacted.
  print_witness_journal_progress
  printf 'owner witness stage markers (type mode size name):\n' >&2
  sudo find "$rootfs$OWNER_BARRIER_ROOT" -mindepth 1 -maxdepth 3 -printf '%y %m %s %P\n' 2>/dev/null |
    sort | head -n 60 >&2 || true
  printf 'A-owned Git source metadata created by the witness (type mode owner path):\n' >&2
  machine_run_as "$A_USER" "$A_USER" /usr/bin/find "$A_SOURCE/.git/refs" "$A_SOURCE/.git/logs" \
    -mindepth 1 -maxdepth 4 -printf '%y %m %u:%g %P\n' 2>/dev/null | sort | head -n 40 >&2 || true
  printf 'owner service journal (bounded, filtered):\n' >&2
  machine_run /usr/bin/journalctl --no-pager --output=cat -n 40 -u symmetry-owner.service 2>&1 |
    print_filtered_output_lines || true
  # The staged native tools run as A, so a permission fault names itself only from the guest view.
  printf 'guest view of the staged native tools (as A):\n' >&2
  machine_run_as "$A_USER" "$A_USER" /usr/bin/ls -ld \
    /usr/local /usr/local/lib /usr/local/lib/symmetry-pi /usr/local/bin 2>&1 || true
  machine_run_as "$A_USER" "$A_USER" /usr/bin/stat -c '%F %U:%G %a %h %n' \
    /usr/local/lib/symmetry-pi/pi /usr/local/bin/opencode 2>&1 || true
  # Names and sizes only: journals and staged requests can hold claim credentials.
  printf 'daemon StateDir inventory (names and sizes):\n' >&2
  sudo find "$rootfs$DAEMON_SERVICE_STATE_DIR" -mindepth 1 -maxdepth 3 -printf '%y %P %s\n' 2>/dev/null |
    sort | head -n 40 >&2 || true
  printf 'owner witness fixture inventory (names and sizes):\n' >&2
  sudo find "$rootfs$OWNER_TEST_ROOT" -mindepth 1 -maxdepth 4 -type f -printf '%P %s\n' 2>/dev/null |
    sort | head -n 80 >&2 || true
  # Witness configs are staged root:A mode 0640; the 0440 request files are excluded.
  local -a witness_configs=()
  mapfile -t witness_configs < <(
    sudo find "$rootfs$OWNER_TEST_ROOT" -maxdepth 3 -type f -name '*.json' -perm -0640 2>/dev/null |
      sort | head -n 20
  )
  local guest_config
  for guest_config in "${witness_configs[@]}"; do
    [[ -n "$guest_config" ]] || continue
    guest_config=${guest_config#"$rootfs"}
    printf 'witness config owner preflight %s:\n' "$guest_config" >&2
    machine_run_as "$A_USER" "$A_USER" /usr/libexec/symmetry/symmetry-daemon \
      -verify-linux-owner-install -config "$guest_config" >"$probe_log" 2>&1 || true
    print_filtered_output_lines <"$probe_log"
    # The witness gate runs before any mutation and before the request is read, so a missing
    # request path names the config refusal without touching the barrier or StateDir.
    printf 'witness config native gate %s:\n' "$guest_config" >&2
    machine_run_as "$A_USER" "$A_USER" /usr/bin/env SYMMETRY_PRODUCTION_LINUX_V2_NATIVE_WITNESS=1 \
      /usr/libexec/symmetry/symmetry-daemon -linux-v2-native-owner-witness \
      -config "$guest_config" -request "$OWNER_TEST_ROOT/missing-witness-gate-probe.json" >"$probe_log" 2>&1 || true
    print_filtered_output_lines <"$probe_log"
  done
}

# Append non-production Go test environment flags to the caller's `command` array.
append_non_production_go_test_args() {
  local test_mode=$1 output_directory=$2
  case "$test_mode" in
    pi-baseline)
      command+=(
        --setenv=SYMMETRY_PI_PROVIDER_ACTION_SMOKE=1
        --setenv=SYMMETRY_PI_NATIVE_SMOKE_EXECUTABLE=/usr/local/lib/symmetry-pi/pi
      )
      ;;
    opencode-baseline)
      command+=(
        --setenv=SYMMETRY_OPENCODE_NATIVE_SYNTHETIC_TOOL=1
        --setenv=SYMMETRY_OPENCODE_NATIVE_SYNTHETIC_TOOL_EXECUTABLE=/usr/local/bin/opencode
      )
      ;;
    scratch)
      command+=(
        --setenv=SYMMETRY_LINUX_OWNER_TEST_SCRATCH=1
        --setenv="SYMMETRY_LINUX_OWNER_TEST_LEAF=$OWNER_TEST_LEAF"
        --setenv=SYMMETRY_LINUX_CLONE_TEST_SCRATCH=1
        --setenv="SYMMETRY_LINUX_CLONE_TEST_ROOT=$CLONE_TEST_ROOT"
        --setenv="SYMMETRY_LINUX_CLONE_TEST_SEED_ROOT=$CLONE_TEST_SEED_ROOT"
        --setenv="SYMMETRY_LINUX_CLONE_TEST_SOURCE_ROOT=$CLONE_TEST_SOURCE_ROOT"
        --setenv="SYMMETRY_LINUX_CLONE_TEST_B_HOME=$CLONE_TEST_B_HOME"
        --setenv="SYMMETRY_LINUX_CLONE_TEST_ACK_ROOT=$CLONE_TEST_ACK_ROOT"
        --setenv="SYMMETRY_LINUX_CLONE_TEST_MARKER=$CLONE_TEST_MARKER"
        --setenv="SYMMETRY_LINUX_OWNER_CLEANUP_ROOT=$CLONE_TEST_ROOT"
        --setenv="SYMMETRY_LINUX_OWNER_CLEANUP_SIBLING=$CLONE_TEST_CLEANUP_SIBLING"
        --setenv="SYMMETRY_LINUX_OWNER_CLEANUP_PARENT_DEATH_TARGET=$CLONE_TEST_CLEANUP_PARENT_DEATH_TARGET"
      )
      ;;
    owner-fd-scratch)
      command+=(
        --setenv=SYMMETRY_LINUX_OWNER_TEST_SCRATCH=1
        --setenv="SYMMETRY_LINUX_OWNER_TEST_LEAF=$OWNER_TEST_LEAF"
      )
      ;;
    cleanup-root)
      command+=(--setenv=SYMMETRY_LINUX_OWNER_TEST_SCRATCH=1)
      ;;
    cleanup-mounts-root)
      command+=(--setenv=SYMMETRY_LINUX_OWNER_TEST_MOUNTS=1)
      ;;
    stage-replay)
      machine_run_as "$A_USER" "$A_USER" /usr/bin/mkdir -m 0700 -p "$output_directory"
      command+=(
        --setenv="SYMMETRY_PRODUCTION_LINUX_V2_NATIVE_HOOK_MARKER_ROOT=$NATIVE_HOOK_MARKER_ROOT"
        --setenv=SYMMETRY_PRODUCTION_LINUX_V2_NATIVE_WITNESS=1
        --setenv="SYMMETRY_PRODUCTION_LINUX_V2_NATIVE_STAGE_REPLAY_ROOT=$OWNER_STAGE_REPLAY_ROOT"
        --setenv="SYMMETRY_PRODUCTION_LINUX_V2_NATIVE_ACK_LOSS_ROOT=$OWNER_ACK_LOSS_ROOT"
        --setenv="SYMMETRY_PRODUCTION_LINUX_V2_NATIVE_WITNESS_OUTPUT_DIR=$output_directory"
      )
      ;;
    negative)
      machine_run_as "$A_USER" "$A_USER" /usr/bin/mkdir -m 0700 -p "$output_directory"
      command+=(
        --setenv="SYMMETRY_PRODUCTION_LINUX_V2_NATIVE_HOOK_MARKER_ROOT=$NATIVE_HOOK_MARKER_ROOT"
        --setenv=SYMMETRY_PRODUCTION_LINUX_V2_NATIVE_WITNESS=1
        --setenv="SYMMETRY_PRODUCTION_LINUX_V2_NATIVE_NEGATIVE_ROOT=$OWNER_NEGATIVE_ROOT"
        --setenv="SYMMETRY_PRODUCTION_LINUX_V2_NATIVE_UNRESOLVED_JOURNAL_GUARD_FRESH_REQUEST=$OWNER_NEGATIVE_ROOT/stale_journal_run_key/fresh_request.json"
        --setenv="SYMMETRY_PRODUCTION_LINUX_V2_NATIVE_WITNESS_OUTPUT_DIR=$output_directory"
      )
      ;;
    synthetic-cleanup)
      machine_run_as "$A_USER" "$A_USER" /usr/bin/mkdir -m 0700 -p "$output_directory"
      command+=(
        --setenv="SYMMETRY_PRODUCTION_LINUX_V2_SYNTHETIC_GOAL_CLEANUP_ROOT=$SYNTHETIC_GOAL_CLEANUP_ROOT"
        --setenv="SYMMETRY_PRODUCTION_LINUX_V2_NATIVE_WITNESS_OUTPUT_DIR=$output_directory"
      )
      ;;
    peer-negative)
      command+=(--setenv=SYMMETRY_LINUX_V2_ADAPTER_PEER_HOST_GATE=1)
      ;;
    legacy-v1)
      command+=(
        --setenv=SYMMETRY_E2E=1
        --setenv=SYMMETRY_E2E_URL=http://127.0.0.1:4000
        --setenv=SYMMETRY_ENROLLMENT_TOKEN=development-enrollment-token
        --setenv=SYMMETRY_OPERATOR_TOKEN=development-operator-token
        --setenv=SYMMETRY_PRODUCTION_LINUX_V2_LEGACY_V1_REPLAY_WITNESS=1
      )
      ;;
    marker-reader)
      command+=(
        --setenv=SYMMETRY_PRODUCTION_LINUX_V2_NATIVE_WITNESS=1
        --setenv="SYMMETRY_PRODUCTION_LINUX_V2_NATIVE_HOOK_MARKER_ROOT=$NATIVE_HOOK_MARKER_ROOT"
      )
      ;;
  esac
}
