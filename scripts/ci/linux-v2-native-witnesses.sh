# shellcheck shell=bash
# Witness runners, root readback reader, literal PID-reuse watcher, and negative/replay
# execution helpers for scripts/ci/linux-v2-native-acceptance.sh. Sourced; never executed directly.

run_unexpected_cgroup_procs_fd_witness() {
  local event_file=$1
  local test_name=TestInstalledLinuxOwnerRejectsUnexpectedCgroupProcsFD
  machine_run /usr/bin/test -d "$OWNER_TEST_LEAF"
  machine_run /usr/bin/test ! -s "$OWNER_TEST_LEAF/cgroup.procs"
  machine_run /usr/bin/grep --fixed-strings --line-regexp --quiet \
    'populated 0' "$OWNER_TEST_LEAF/cgroup.events"

  run_go_test "$event_file" ./native/linux-gate/protocol "^${test_name}$" \
    owner-fd-scratch '' '' '' -- "$test_name"

  machine_run /usr/bin/test ! -s "$OWNER_TEST_LEAF/cgroup.procs"
  machine_run /usr/bin/grep --fixed-strings --line-regexp --quiet \
    'populated 0' "$OWNER_TEST_LEAF/cgroup.events"
}

publish_control_provider_receipt() {
  local source=$1
  local case_name=$2
  local run_id=$3
  local target_directory="$OWNER_CONTROL_RECEIPT_ROOT/$case_name"
  local target="$target_directory/$run_id.json"
  sudo test ! -e "$rootfs$target" || fail "Control receipt target already exists for $case_name"
  sudo python3 "$repo/scripts/ci/publish-linux-v2-control-receipt.py" \
    "$source" "$rootfs$target_directory" "$run_id.json" "$A_UID" "$A_GID"
  [[ "$(sudo stat -c '%u:%g:%a:%h' "$rootfs$target")" == "0:$A_GID:440:1" ]] ||
    fail "published Control receipt must be root:A mode 0440 singly-linked: $case_name"
}

start_literal_pid_reuse_watcher() {
  # Probe clone3(set_tid) in the guest PID namespace; never write ns_last_pid,
  # remount procfs, retry the target PID, or substitute numeric-PID observation.
  local watcher_log="$fixture_root/literal-pid-reuse-watcher.log"
  local watcher_status=0
  machine_run /usr/bin/systemd-run --no-block --quiet --collect \
    --unit="$PID_REUSE_WATCHER_UNIT" --service-type=exec \
    --property=Restart=no --property=KillMode=control-group --property=TimeoutStopSec=30s \
    -- "$OWNER_PID_REUSE_HELPER" --watch --directory "$OWNER_PID_REUSE_ROOT" \
    --host-pidns-inode "$host_pid_namespace_inode" --a-gid "$A_GID"

  machine_run /bin/bash -c '
    set -Eeuo pipefail
    unit=$1
    directory=$2
    helper=$3
    gid=$4
    owner_manager=/system.slice/symmetry-owner.service/manager
    for _ in {1..300}; do
      state=$(/usr/bin/systemctl show --property=ActiveState --value "$unit" 2>/dev/null || true)
      if [[ "$state" == failed ]]; then
        /usr/bin/journalctl --no-pager --output=cat --grep="literal-pid-reuse-helper:|^probe=passed" -n 20 -u "$unit" >&2 || true
        exit 1
      fi
      main_pid=$(/usr/bin/systemctl show --property=MainPID --value "$unit" 2>/dev/null || true)
      ready="$directory/ready"
      if [[ "$state" == active && "$main_pid" =~ ^[1-9][0-9]*$ && ! -L "$ready" && -f "$ready" ]]; then
        [[ "$(/usr/bin/stat -c %u:%g:%a:%h "$ready")" == "0:$gid:440:1" ]]
        /usr/bin/cmp --silent "$ready" <(printf "ready\n")
        helper_identity=$(/usr/bin/stat -Lc %d:%i:%u:%g:%a "$helper")
        main_identity=$(/usr/bin/stat -Lc %d:%i:%u:%g:%a "/proc/$main_pid/exe")
        [[ "$main_identity" == "$helper_identity" ]]
        control_group=$(/usr/bin/systemctl show --property=ControlGroup --value "$unit")
        [[ "$control_group" != "$owner_manager" && "$control_group" != "$owner_manager/"* ]]
        printf "literal PID-reuse watcher ready: unit=%s MainPID=%s cgroup=%s\n" "$unit" "$main_pid" "$control_group"
        exit 0
      fi
      /usr/bin/sleep 0.1
    done
    /usr/bin/journalctl --no-pager --output=cat --grep="literal-pid-reuse-helper:|^probe=passed" -n 20 -u "$unit" >&2 || true
    printf "literal PID-reuse watcher did not become ready within 30 seconds\n" >&2
    exit 1
  ' bash "$PID_REUSE_WATCHER_UNIT" "$OWNER_PID_REUSE_ROOT" \
    "$OWNER_PID_REUSE_HELPER" "$A_GID" >"$watcher_log" 2>&1 || watcher_status=$?
  print_filtered_output_lines <"$watcher_log"
  (( watcher_status == 0 )) || fail 'the literal PID-reuse watcher did not become ready'
}

# The root readback reader serves A's converted assertions without granting A
# any capability: only B-credentialed members of the operator leaf are read.
start_readback_reader() {
  [[ "$owner_leaf_parent" == "$READBACK_LEAF_ROOT" ]] ||
    fail 'the readback leaf root must equal the installed owner manager cgroup'
  local reader_log="$fixture_root/readback-reader.log"
  local capability_log="$fixture_root/readback-reader-a-capabilities.log"
  local reader_status=0
  machine_run /usr/bin/mkdir -m 0770 "$READBACK_CHANNEL"
  machine_run /usr/bin/chown root:"$A_GID" "$READBACK_CHANNEL"
  machine_run /usr/bin/bash -c \
    'test "$(/usr/bin/stat -c %u:%g:%a "$1")" = "0:$2:770"' \
    bash "$READBACK_CHANNEL" "$A_GID" ||
    fail 'the readback channel must be a root:A mode-0770 directory'
  machine_run_as "$A_USER" "$A_GID" /usr/bin/bash -c 'test -w "$1"' bash "$READBACK_CHANNEL" ||
    fail 'A cannot write the readback channel it must request through'
  # A diagnostic row for the census: A's effective capability set decides which
  # ptrace-gated reads a guest happens to allow; the converted legs never use it.
  machine_run_as "$A_USER" "$A_GID" /usr/bin/grep --extended-regexp \
    '^(NoNewPrivs|CapEff|CapPrm|CapBnd|CapAmb):' /proc/self/status \
    >"$capability_log" 2>&1 || fail 'the A capability readback row did not run'
  print_filtered_output_lines <"$capability_log"

  machine_run /usr/bin/systemd-run --no-block --quiet \
    --unit="$READBACK_READER_UNIT" --service-type=exec \
    --property=Restart=no --property=KillMode=control-group --property=TimeoutStopSec=30s \
    -- "$READBACK_READER" serve \
    --channel "$READBACK_CHANNEL" --leaf-root "$READBACK_LEAF_ROOT" \
    --a-uid "$A_UID" --a-gid "$A_GID" --b-uid "$B_UID" --b-gid "$B_GID"

  machine_run /bin/bash -c '
    set -Eeuo pipefail
    unit=$1
    channel=$2
    helper=$3
    gid=$4
    for _ in {1..300}; do
      state=$(/usr/bin/systemctl show --property=ActiveState --value "$unit" 2>/dev/null || true)
      if [[ "$state" == failed ]]; then
        /usr/bin/journalctl --no-pager --output=cat --grep="readback-reader:" -n 20 -u "$unit" >&2 || true
        exit 1
      fi
      main_pid=$(/usr/bin/systemctl show --property=MainPID --value "$unit" 2>/dev/null || true)
      ready="$channel/ready"
      if [[ "$state" == active && "$main_pid" =~ ^[1-9][0-9]*$ && ! -L "$ready" && -f "$ready" ]]; then
        [[ "$(/usr/bin/stat -c %u:%g:%a:%h "$ready")" == "0:$gid:440:1" ]]
        /usr/bin/cmp --silent "$ready" <(printf "ready\n")
        helper_identity=$(/usr/bin/stat -Lc %d:%i:%u:%g:%a "$helper")
        main_identity=$(/usr/bin/stat -Lc %d:%i:%u:%g:%a "/proc/$main_pid/exe")
        [[ "$main_identity" == "$helper_identity" ]]
        printf "root readback reader ready: unit=%s MainPID=%s\n" "$unit" "$main_pid"
        exit 0
      fi
      /usr/bin/sleep 0.1
    done
    /usr/bin/journalctl --no-pager --output=cat --grep="readback-reader:" -n 20 -u "$unit" >&2 || true
    printf "root readback reader did not become ready within 30 seconds\n" >&2
    exit 1
  ' bash "$READBACK_READER_UNIT" "$READBACK_CHANNEL" "$READBACK_READER" "$A_GID" \
    >"$reader_log" 2>&1 || reader_status=$?
  print_filtered_output_lines <"$reader_log"
  (( reader_status == 0 )) || fail 'the root readback reader did not become ready'
}

stop_readback_reader() {
  local reader_log="$fixture_root/readback-reader-stop.log"
  local reader_status=0
  # systemctl stop is the only terminator: SIGTERM is the reader's clean stop,
  # so no root write (and no A-planted name) ever enters the channel.
  machine_run /usr/bin/systemctl stop "$READBACK_READER_UNIT"
  machine_run /bin/bash -c '
    set -Eeuo pipefail
    unit=$1
    channel=$2
    for _ in {1..300}; do
      state=$(/usr/bin/systemctl show --property=ActiveState --value "$unit" 2>/dev/null || true)
      [[ "$state" == inactive || "$state" == failed ]] && break
      /usr/bin/sleep 0.1
    done
    state=$(/usr/bin/systemctl show --property=ActiveState --value "$unit")
    result=$(/usr/bin/systemctl show --property=Result --value "$unit")
    status=$(/usr/bin/systemctl show --property=ExecMainStatus --value "$unit")
    [[ "$state" == inactive && "$result" == success && "$status" == 0 ]]
    [[ ! -e "$channel/ready" ]]
    /usr/bin/journalctl --no-pager --output=cat --grep="readback-reader:" -n 40 -u "$unit" || true
  ' bash "$READBACK_READER_UNIT" "$READBACK_CHANNEL" >"$reader_log" 2>&1 || reader_status=$?
  print_filtered_output_lines <"$reader_log"
  (( reader_status == 0 )) || fail 'the root readback reader did not stop cleanly'
}

stage_owner_request_file() {
  local request_source=$1
  local guest_request=$2
  local label=$3
  sudo install -o root -g "$A_GID" -m 0440 "$request_source" "$rootfs$guest_request"
  if ! sudo test -f "$rootfs$guest_request" || ! sudo test ! -L "$rootfs$guest_request" ||
     [[ "$(sudo stat -c '%u:%g:%a:%h' "$rootfs$guest_request")" != "0:$A_GID:440:1" ]]; then
    fail "owner-witness request must be a singly-linked root:A 0440 file: $label"
  fi
  rm -f -- "$request_source"
  machine_run_as "$A_USER" "$A_USER" /usr/bin/test -r "$guest_request"
  if machine_run_as "$B_USER" "$B_USER" /usr/bin/test -r "$guest_request"; then
    fail "native B unexpectedly read the root-owned Claim request for $label"
  fi
}

run_native_owner_witness() {
  local case_name=$1
  local event_file=$2
  local config_file
  local request_environment
  local test_name
  local provider_receipt_required
  local identity
  identity=$(owner_witness_case_identity "$case_name")
  IFS=$'\t' read -r config_file request_environment test_name provider_receipt_required <<<"$identity"

  local config_source="$fixture_root/$config_file"
  local guest_request="$OWNER_REQUEST_ROOT/$case_name.json"
  local barrier_directory="$OWNER_BARRIER_ROOT/$case_name"
  local output_directory="$A_HOME/ci-fixture/witness-output/$case_name"
  local status=0

  if (( provider_receipt_required )); then
    local receipt_context_file="$fixture_root/control-provider-receipt-context-$case_name.json"
    local receipt_host_file="$fixture_root/control-provider-action-$case_name.json"
    local receipt_cancel_file="$fixture_root/control-provider-action-$case_name.cancel"
    local receipt_query_log="$fixture_root/control-provider-action-readback-$case_name.log"
    local go_test_pid receipt_query_pid receipt_run_id
    local go_status=0 receipt_status=0
    prepare_owner_request \
      "$case_name" "$case_name" "$config_source" "$barrier_directory" "$guest_request" \
      '' '' "$receipt_context_file"
    receipt_run_id=$(python3 "$repo/scripts/ci/linux_v2_acceptance_helpers.py" read-run-id "$receipt_context_file")
    machine_run_as "$A_USER" "$A_USER" /usr/bin/mkdir -m 0700 -p \
      "$OWNER_CONTROL_RECEIPT_ROOT/$case_name"
    machine_run /usr/bin/test ! -e "$OWNER_CONTROL_RECEIPT_ROOT/$case_name/$receipt_run_id.json"
    rm -f -- "$receipt_host_file" "$receipt_cancel_file"

    (
      if run_go_test "$event_file" ./e2e "^${test_name}$" production \
        "$request_environment" "$guest_request" "$output_directory" -- "$test_name"; then
        exit 0
      else
        test_status=$?
        : > "$receipt_cancel_file"
        exit "$test_status"
      fi
    ) &
    go_test_pid=$!
    (
      cd "$repo/control" || exit 1
      exec env -u GH_TOKEN -u GITHUB_TOKEN -u SYMMETRY_OPENAI_API_KEY \
        MIX_ENV=prod mix run --no-start ../scripts/ci/provision-linux-v2-control-claims.exs \
          read-provider-action "$receipt_context_file" "$receipt_host_file" "$receipt_cancel_file"
    ) >"$receipt_query_log" 2>&1 &
    receipt_query_pid=$!

    if wait "$receipt_query_pid"; then
      receipt_status=0
      publish_control_provider_receipt "$receipt_host_file" "$case_name" "$receipt_run_id"
    else
      receipt_status=$?
      printf 'Control did not persist a succeeded provider_action_intents receipt for the exact Pi Claim/Run/resource/operation (case=%s).\n' \
        "$case_name" >&2
      if [[ "$case_name" == pi_provider_action ]]; then
        grep -m 1 '^Control provider receipt query: ' "$receipt_query_log" |
          redact_evidence_lines truncate 400 0 >&2 || true
        print_witness_journal_progress true
      fi
      printf 'Control provider receipt reader output (redacted last 20 lines):\n' >&2
      grep -v '^Control provider receipt query: ' "$receipt_query_log" | tail -n 20 |
        redact_evidence_lines truncate 400 0 >&2 || true
    fi
    if wait "$go_test_pid"; then
      go_status=0
    else
      go_status=$?
    fi
    if [[ "$case_name" == pi_provider_action ]]; then
      print_pi_provider_bridge_progress "$rootfs$output_directory/owner-witness.stderr"
      if (( receipt_status != 0 || go_status != 0 )); then
        printf 'Control provider-actions / ProviderAccess log (redacted last 20 matching lines):\n' >&2
        grep -E 'provider-actions|ProviderAccess' "$control_log" | tail -n 20 |
          redact_evidence_lines truncate 400 0 >&2 || true
      fi
    fi
    if (( receipt_status != 0 )); then
      machine_run /usr/bin/rm -f -- "$guest_request" \
        "$OWNER_CONTROL_RECEIPT_CONTEXT_ROOT/$case_name/$receipt_run_id.json" \
        "$OWNER_CONTROL_RECEIPT_ROOT/$case_name/$receipt_run_id.json"
      return 1
    fi
    status=$go_status
  else
    prepare_owner_request "$case_name" "$case_name" "$config_source" "$barrier_directory" "$guest_request"
    if run_go_test "$event_file" ./e2e "^${test_name}$" production \
      "$request_environment" "$guest_request" "$output_directory" -- "$test_name"; then
      status=0
    else
      status=$?
    fi
  fi
  machine_run /usr/bin/rm -f -- "$guest_request"
  if (( provider_receipt_required )); then
    machine_run /usr/bin/rm -f -- \
      "$OWNER_CONTROL_RECEIPT_CONTEXT_ROOT/$case_name/$receipt_run_id.json" \
      "$OWNER_CONTROL_RECEIPT_ROOT/$case_name/$receipt_run_id.json"
  fi
  if (( status != 0 )); then
    return "$status"
  fi
}

run_stage_replay_leg() {
  local event_file=$1
  local hold_after=$2
  local stage_name=$3
  local fixture_case=$4
  local request_case=$5
  local config_source=$6
  local test_name=TestProductionLinuxV2StageCrashReplayMatrix
  local output_directory="$A_HOME/ci-fixture/witness-output/stage-replay"
  local status=0
  local stage_directory="$OWNER_STAGE_REPLAY_ROOT/$stage_name"
  local -a expected_tests=("$test_name" "$test_name/$stage_name")
  local -a prepare_args=(
    "$fixture_case" "$request_case" "$config_source"
    "$OWNER_BARRIER_ROOT/stage-replay/$stage_name"
    "$stage_directory/request.json"
  )
  if [[ "$request_case" == stage_replay ]]; then
    prepare_args+=("$hold_after")
  fi
  prepare_owner_request "${prepare_args[@]}"

  if run_go_test "$event_file" ./e2e "^${test_name}/${stage_name}$" stage-replay \
    '' '' "$output_directory" -- "${expected_tests[@]}"; then
    status=0
  else
    status=$?
  fi
  machine_run /usr/bin/rm -f -- "$stage_directory/request.json"
  if (( status != 0 )); then
    return "$status"
  fi
}

run_stage_replay_case() {
  local event_file=$1
  local hold_after=$2
  run_stage_replay_leg "$event_file" "$hold_after" "$hold_after" \
    "stage_replay_$hold_after" stage_replay "$fixture_root/stage-replay/$hold_after/config.json"
}

run_kind_stage_replay_case() {
  local event_file=$1
  local kind=$2
  run_stage_replay_leg "$event_file" native_release "native_release_$kind" \
    "stage_replay_native_release_$kind" "stage_replay_native_release_$kind" \
    "$fixture_root/stage-replay-native-release-$kind/native_release/config.json"
}

run_stage_replay_cases() {
  local event_file=$1
  shift
  local stage
  for stage in "$@"; do
    run_stage_replay_case "$event_file" "$stage"
  done
}

run_ack_loss_replay_case() {
  local event_file=$1
  local stage=$2
  local test_name=TestProductionLinuxV2AckLossReplayMatrix
  local output_directory="$A_HOME/ci-fixture/witness-output/ack-loss-replay"
  local status=0
  local fixture_case="stage_replay_ack_loss_$stage"
  local stage_directory="$OWNER_ACK_LOSS_ROOT/$stage"
  local first_request_source="$fixture_root/ack-loss-first-$stage.json"
  local replay_request_source="$fixture_root/ack-loss-replay-$stage.json"
  local -a expected_tests=("$test_name" "$test_name/$stage")
  prepare_owner_request \
    "$fixture_case" stage_replay \
    "$fixture_root/ack-loss/$stage/config.json" \
    "$OWNER_BARRIER_ROOT/stage-replay/$stage" \
    "$stage_directory/request.json" "drop_ack_after=$stage" "$first_request_source"
  python3 "$repo/scripts/ci/linux_v2_acceptance_helpers.py" strip-drop-ack-after \
    "$first_request_source" "$replay_request_source" "$stage"
  stage_owner_request_file \
    "$replay_request_source" "$stage_directory/replay_request.json" "$fixture_case-replay"
  rm -f -- "$first_request_source"

  if run_go_test "$event_file" ./e2e "^${test_name}/${stage}$" stage-replay \
    '' '' "$output_directory" -- "${expected_tests[@]}"; then
    status=0
  else
    status=$?
  fi
  machine_run /usr/bin/rm -f -- "$stage_directory/request.json" "$stage_directory/replay_request.json"
  if (( status != 0 )); then
    return "$status"
  fi
}

run_ack_loss_replay_cases() {
  local event_file=$1
  shift
  local stage
  for stage in "$@"; do
    run_ack_loss_replay_case "$event_file" "$stage"
  done
}

mutate_negative_owner_request() {
  local source_request=$1
  local destination=$2
  local mutation=$3
  local barrier_directory=$4
  python3 "$repo/scripts/ci/linux_v2_acceptance_helpers.py" mutate-negative-request \
    "$source_request" "$destination" "$mutation" "$barrier_directory"
}

run_stale_owner_request_denial() {
  local event_file=$1
  local case_name=$2
  local test_name=TestProductionLinuxV2StaleOwnerRequestDenials
  local request_case=$case_name
  [[ "$case_name" == stale_journal_run_key_legacy ]] && request_case=stale_journal_run_key
  local bundle="$OWNER_NEGATIVE_ROOT/$request_case"
  local config_source="$fixture_root/negative-root/$request_case/config.json"
  local host_setup_request="$fixture_root/negative-root/$request_case/setup_request.json"
  local host_stale_request="$fixture_root/negative-root/$request_case/request.json"

  if [[ "$case_name" == stale_journal_run_key ]]; then
    local unresolved_test_name=TestProductionLinuxV2UnresolvedJournalBlocksFreshRun
    local output_directory="$A_HOME/ci-fixture/witness-output/unresolved-journal-guard"
    prepare_owner_request \
      stage_replay_stale_journal_run_key_setup stage_replay "$config_source" \
      "$OWNER_BARRIER_ROOT/negative-root/$case_name/setup" \
      "$bundle/setup_request.json" handoff_committed
    prepare_owner_request \
      stage_replay_stale_journal_run_key_request stage_replay "$config_source" \
      "$OWNER_BARRIER_ROOT/negative-root/$case_name/stale" \
      "$bundle/request.json" handoff_committed '' '' true "$bundle/fresh_request.json"
    run_go_test "$event_file" ./e2e "^${unresolved_test_name}$" negative \
      '' '' "$output_directory" -- "$unresolved_test_name"
    machine_run /usr/bin/rm -rf -- "$bundle"
    return
  fi
  if [[ "$case_name" == stale_journal_run_key_legacy ]]; then
    local output_directory="$A_HOME/ci-fixture/witness-output/stale-owner-request-denials"
    local -a expected_tests=("$test_name" "$test_name/stale_journal_run_key")
    prepare_owner_request \
      stage_replay_stale_journal_run_key_legacy_setup stage_replay "$config_source" \
      "$OWNER_BARRIER_ROOT/negative-root/$request_case/setup-legacy" \
      "$bundle/setup_request.json" handoff_committed
    prepare_owner_request \
      stage_replay_stale_journal_run_key_legacy_request stage_replay "$config_source" \
      "$OWNER_BARRIER_ROOT/negative-root/$request_case/stale-legacy" \
      "$bundle/request.json" handoff_committed '' '' true
    run_go_test "$event_file" ./e2e "^${test_name}/stale_journal_run_key$" negative \
      '' '' "$output_directory" -- "${expected_tests[@]}"
    machine_run /usr/bin/rm -rf -- "$bundle"
    return
  fi

  local mutation
  case "$case_name" in
    stale_journal_fence) mutation=fence ;;
    stale_journal_subject) mutation=subject ;;
    *) fail "unsupported stale-request case set: $case_name" ;;
  esac
  local output_directory="$A_HOME/ci-fixture/witness-output/stale-owner-request-denials"
  local -a expected_tests=("$test_name" "$test_name/$case_name")
  local fixture_case="stage_replay_${case_name}_setup"
  prepare_owner_request \
    "$fixture_case" stage_replay "$config_source" \
    "$OWNER_BARRIER_ROOT/negative-root/$case_name/setup" \
    "$bundle/setup_request.json" handoff_committed "$host_setup_request"
  mutate_negative_owner_request "$host_setup_request" "$host_stale_request" "$mutation" \
    "$OWNER_BARRIER_ROOT/negative-root/$case_name/stale"
  stage_owner_request_file "$host_stale_request" "$bundle/request.json" "$case_name"
  rm -f -- "$host_setup_request"

  run_go_test "$event_file" ./e2e "^${test_name}/${case_name}$" negative \
    '' '' "$output_directory" -- "${expected_tests[@]}"
  machine_run /usr/bin/rm -rf -- "$bundle"
}

run_migration_denial_witness() {
  local event_file=$1
  local test_name=TestProductionLinuxV2MigrationDenialRetainsJournal
  local case_name=migration
  local bundle="$OWNER_NEGATIVE_ROOT/$case_name"
  local output_directory="$A_HOME/ci-fixture/witness-output/migration-denial"
  prepare_owner_request \
    stage_replay_migration stage_replay \
    "$fixture_root/negative-root/$case_name/config.json" \
    "$OWNER_BARRIER_ROOT/negative-root/$case_name/request" \
    "$bundle/request.json" native_release

  if run_go_test "$event_file" ./e2e "^${test_name}$" negative \
    '' '' "$output_directory" -- "$test_name"; then
    machine_run /usr/bin/rm -rf -- "$OWNER_NEGATIVE_ROOT"
  else
    local status=$?
    machine_run /usr/bin/rm -rf -- "$OWNER_NEGATIVE_ROOT"
    return "$status"
  fi
}

run_receipt_persist_failure_witness() {
  local event_file=$1
  local test_name=TestProductionLinuxV2StopReceiptPersistenceFailureRetainsJournal
  local case_name=receipt_persist_failure
  local bundle="$OWNER_NEGATIVE_ROOT/$case_name"
  local output_directory="$A_HOME/ci-fixture/witness-output/receipt-persist-failure"
  prepare_owner_request \
    stage_replay_receipt_persist_failure stage_replay \
    "$fixture_root/negative-root/$case_name/config.json" \
    "$OWNER_BARRIER_ROOT/negative-root/$case_name/request" \
    "$bundle/request.json" native_release

  run_go_test "$event_file" ./e2e "^${test_name}$" negative \
    '' '' "$output_directory" -- "$test_name"
  machine_run /usr/bin/rm -rf -- "$bundle"
}

run_stale_leaf_identity_witness() {
  local event_file=$1
  local test_name=TestProductionLinuxV2StaleLeafIdentityRetainsJournal
  local case_name=stale_leaf
  local bundle="$OWNER_NEGATIVE_ROOT/$case_name"
  local output_directory="$A_HOME/ci-fixture/witness-output/stale-leaf"
  prepare_owner_request \
    stage_replay_stale_leaf stage_replay \
    "$fixture_root/negative-root/$case_name/config.json" \
    "$OWNER_BARRIER_ROOT/negative-root/$case_name/request" \
    "$bundle/request.json" stop_receipt_durable

  run_go_test "$event_file" ./e2e "^${test_name}$" negative \
    '' '' "$output_directory" -- "$test_name"
  machine_run /usr/bin/rm -rf -- "$bundle"
}

write_helper_response_loss_selector() {
  local guest_request=$1
  local drop_response=$2
  local selector_source="$fixture_root/helper-response-loss-selector-$drop_response.json"
  local selector_path=/etc/symmetry/linux-owner-witness.json
  local selector_temporary="$rootfs$selector_path.tmp"
  machine_run /usr/bin/test ! -e "$selector_path"

  sudo python3 "$repo/scripts/ci/linux_v2_acceptance_helpers.py" write-response-loss-selector \
    "$rootfs$guest_request" "$selector_source" "$drop_response"
  sudo rm -f -- "$selector_temporary"
  sudo install -o root -g "$A_GID" -m 0440 "$selector_source" "$selector_temporary"
  [[ "$(sudo stat -c '%u:%g:%a:%h' "$selector_temporary")" == "0:$A_GID:440:1" ]] ||
    fail "helper response-loss selector staging file has unsafe ownership: $drop_response"
  sudo mv -T -- "$selector_temporary" "$rootfs$selector_path"
  sudo sync -f "$rootfs/etc/symmetry"
  [[ "$(sudo stat -c '%u:%g:%a:%h' "$rootfs$selector_path")" == "0:$A_GID:440:1" ]] ||
    fail "helper response-loss selector must be root:A 0440 singly-linked: $drop_response"
}

write_helper_exit_before_register_selector() {
  local guest_request=$1
  local selector_source="$fixture_root/helper-exit-before-register-selector.json"
  local selector_path=/etc/symmetry/linux-owner-witness.json
  local selector_temporary="$rootfs$selector_path.tmp"
  machine_run /usr/bin/test ! -e "$selector_path"

  sudo python3 "$repo/scripts/ci/linux_v2_acceptance_helpers.py" write-helper-exit-selector \
    "$rootfs$guest_request" "$selector_source" "$OWNER_HELPER_EXIT_ROOT"
  sudo rm -f -- "$selector_temporary"
  sudo install -o root -g "$A_GID" -m 0440 "$selector_source" "$selector_temporary"
  [[ "$(sudo stat -c '%u:%g:%a:%h' "$selector_temporary")" == "0:$A_GID:440:1" ]] ||
    fail 'helper-exit selector staging file has unsafe ownership'
  sudo mv -T -- "$selector_temporary" "$rootfs$selector_path"
  sudo sync -f "$rootfs/etc/symmetry"
  [[ "$(sudo stat -c '%u:%g:%a:%h' "$rootfs$selector_path")" == "0:$A_GID:440:1" ]] ||
    fail 'helper-exit selector must be root:A 0440 singly-linked'
  rm -f -- "$selector_source"
}

helper_exit_control_count=0
machine_run_helper_exit_control() {
  helper_exit_control_count=$((helper_exit_control_count + 1))
  local unit="${machine}-helper-exit-control-${helper_exit_control_count}"
  sudo systemd-run --machine="$machine" --quiet --wait --pipe --collect \
    --unit="$unit" -- "$@"
}

run_helper_exit_after_release_before_native_register_witness() {
  local event_file=$1
  local test_name=TestProductionLinuxV2HelperExitAfterReleaseBeforeNativeRegister
  local case_name=$OWNER_HELPER_EXIT_CASE
  local fixture_case=$OWNER_HELPER_EXIT_WORK_ITEM
  local bundle="$OWNER_NEGATIVE_ROOT/$case_name"
  local config_source="$fixture_root/negative-root/$case_name/config.json"
  local guest_request="$bundle/request.json"
  local output_directory="$A_HOME/ci-fixture/witness-output/helper-exit-after-release-before-register"
  local checkpoint="$OWNER_HELPER_EXIT_ROOT/live-b-observed.json"
  local host_checkpoint="$rootfs$checkpoint"
  local selector=/etc/symmetry/linux-owner-witness.json
  local go_test_pid go_status=0 selector_unlinked=0 checkout_released=0 checkpoint_seen=0

  prepare_owner_request "$fixture_case" stage_replay "$config_source" \
    "$OWNER_HELPER_EXIT_ROOT" "$guest_request" checkout_ready
  write_helper_exit_before_register_selector "$guest_request"

  (
    run_go_test "$event_file" ./e2e "^${test_name}$" negative \
      '' '' "$output_directory" -- "$test_name"
  ) &
  go_test_pid=$!

  # Wait for the ordinary A-owned checkout_ready release before starting the
  # short helper-action window; the checkpoint itself is polled at 100 ms.
  for _ in {1..900}; do
    if sudo test -f "$rootfs$OWNER_HELPER_EXIT_ROOT/release" &&
       sudo test ! -L "$rootfs$OWNER_HELPER_EXIT_ROOT/release"; then
      checkout_released=1
      break
    fi
    if ! kill -0 "$go_test_pid" 2>/dev/null ||
       [[ "$(ps -p "$go_test_pid" -o stat= 2>/dev/null)" == *Z* ]]; then
      break
    fi
    sleep 1
  done
  if (( checkout_released )); then
    for _ in {1..140}; do
      if sudo test -f "$host_checkpoint" && sudo test ! -L "$host_checkpoint"; then
        checkpoint_seen=1
        break
      fi
      if ! kill -0 "$go_test_pid" 2>/dev/null ||
         [[ "$(ps -p "$go_test_pid" -o stat= 2>/dev/null)" == *Z* ]]; then
        break
      fi
      sleep 0.1
    done
  fi

  if (( checkpoint_seen )); then
    if [[ "$(sudo stat -c '%u:%g:%a:%h' "$host_checkpoint")" == "$A_UID:$A_GID:600:1" ]] &&
       [[ "$(sudo stat -c '%s' "$host_checkpoint")" =~ ^[1-9][0-9]{0,11}$ ]] &&
       (( $(sudo stat -c '%s' "$host_checkpoint") <= 4096 )); then
      if machine_run_helper_exit_control /usr/bin/python3 \
        "$A_HOME/ci-source/scripts/ci/verify-linux-v2-helper-exit-checkpoint.py" \
        "$checkpoint" "$selector" "$A_UID" "$A_GID" "$B_UID" "$B_GID"; then
        selector_unlinked=1
      fi
    fi
  fi

  if wait "$go_test_pid"; then
    go_status=0
  else
    go_status=$?
  fi

  if (( ! selector_unlinked )); then
    printf 'Helper-exit witness did not prove and release the exact live-B selector; Go test status=%s\n' "$go_status" >&2
    # Failure cleanup only: do not accept this run as stop-receipt evidence.
    if machine_run_helper_exit_control /usr/bin/rm -f -- "$selector"; then
      machine_run_helper_exit_control /usr/bin/sync -f /etc/symmetry || true
    fi
    return 1
  fi
  if (( go_status != 0 )); then
    machine_run_helper_exit_control /usr/bin/test ! -e "$selector"
    return "$go_status"
  fi
  machine_run_helper_exit_control /usr/bin/test ! -e "$selector"
  machine_run_helper_exit_control /usr/bin/rm -f -- \
    "$checkpoint" "$OWNER_HELPER_EXIT_ROOT/release" "$guest_request"
  machine_run_helper_exit_control /usr/bin/rm -rf -- "$bundle"
}

run_helper_response_loss_subtest() {
  local event_file=$1
  local case_name=$2
  local fixture_case=$3
  local hold_after=$4
  local drop_response=$5
  local subtest=$6
  local test_name=TestProductionLinuxV2HelperResponseLossReplayMatrix
  local bundle="$OWNER_NEGATIVE_ROOT/$case_name"
  local guest_request="$bundle/request.json"
  local output_directory="$A_HOME/ci-fixture/witness-output/helper-response-loss-$subtest"
  local status=0

  prepare_owner_request \
    "$fixture_case" stage_replay \
    "$fixture_root/negative-root/$case_name/config.json" \
    "$OWNER_BARRIER_ROOT/stage-replay/$hold_after" \
    "$guest_request" "$hold_after"
  write_helper_response_loss_selector "$guest_request" "$drop_response"

  if run_go_test "$event_file" ./e2e "^${test_name}/${subtest}$" negative \
    '' '' "$output_directory" -- "$test_name" "$test_name/$subtest"; then
    status=0
  else
    status=$?
  fi
  machine_run /usr/bin/rm -f -- "$guest_request" /etc/symmetry/linux-owner-witness.json
  if (( status != 0 )); then
    return "$status"
  fi
}

run_helper_response_loss_witnesses() {
  local stop_events=$1
  local ack_stop_events=$2
  local launcher_ready_events=$3
  run_helper_response_loss_subtest \
    "$stop_events" helper_stop_response_loss stage_replay_helper_stop_response_loss \
    native_release stop stop
  run_helper_response_loss_subtest \
    "$ack_stop_events" helper_ack_response_loss \
    stage_replay_helper_ack_stop_receipt_response_loss \
    stop_receipt_durable ack-stop-receipt ack_stop_receipt
  run_helper_response_loss_subtest \
    "$launcher_ready_events" helper_launcher_response_loss \
    stage_replay_helper_launcher_response_loss \
    launcher_bound launcher-ready launcher_ready
}

run_alternate_mount_refusal_witness() {
  local event_file=$1
  local test_name=TestProductionLinuxV2AlternateCgroupMountRefusal
  local case_name=alternate_mount
  local bundle="$OWNER_NEGATIVE_ROOT/$case_name"
  local output_directory="$A_HOME/ci-fixture/witness-output/alternate-mount"
  local status=0
  # This refusal retains a claim-only RunJournal no product path retires; its own case set (own
  # guest and Store) is the only isolation, so no other set can observe the row.
  prepare_owner_request \
    stage_replay_alternate_mount stage_replay \
    "$fixture_root/negative-root/$case_name/config.json" \
    "$OWNER_BARRIER_ROOT/negative-root/$case_name/request" \
    "$bundle/request.json" reservation_durable

  if run_go_test "$event_file" ./e2e "^${test_name}$" negative \
    '' '' "$output_directory" -- "$test_name"; then
    status=0
  else
    status=$?
  fi
  machine_run /usr/bin/umount "$OWNER_ALTERNATE_CGROUP_MOUNT"
  machine_run /usr/bin/rm -rf -- "$bundle"
  if (( status != 0 )); then
    return "$status"
  fi
}

run_literal_pid_reuse_witness() {
  local event_file=$1
  local test_name=TestProductionLinuxV2LiteralPIDReuseAfterStopReceipt
  local case_name=literal_pid_reuse
  local bundle="$OWNER_NEGATIVE_ROOT/$case_name"
  local output_directory="$A_HOME/ci-fixture/witness-output/literal-pid-reuse"
  local status=0

  prepare_owner_request \
    stage_replay_literal_pid_reuse stage_replay \
    "$fixture_root/negative-root/$case_name/config.json" \
    "$OWNER_BARRIER_ROOT/stage-replay/leaf_removed" \
    "$bundle/request.json" leaf_removed
  start_literal_pid_reuse_watcher

  if run_go_test "$event_file" ./e2e "^${test_name}$" negative \
    '' '' "$output_directory" -- "$test_name"; then
    status=0
  else
    status=$?
  fi

  if (( status == 0 )); then
    machine_run /usr/bin/systemctl is-active --quiet "$PID_REUSE_WATCHER_UNIT"
    machine_run /usr/bin/test ! -L "$OWNER_PID_REUSE_ROOT/ready"
    machine_run /usr/bin/test -f "$OWNER_PID_REUSE_ROOT/ready"
    machine_run /usr/bin/bash -c \
      'test "$(/usr/bin/stat -c %u:%g:%a:%h "$1")" = "0:$2:440:1"' \
      bash "$OWNER_PID_REUSE_ROOT/ready" "$A_GID"
    machine_run /usr/bin/bash -c \
      'printf "ready\n" | /usr/bin/cmp --silent "$1" -' \
      bash "$OWNER_PID_REUSE_ROOT/ready"
  fi
  machine_run /usr/bin/systemctl stop "$PID_REUSE_WATCHER_UNIT"
  machine_run /usr/bin/rm -f -- "$OWNER_PID_REUSE_ROOT/ready"
  machine_run /usr/bin/rm -rf -- "$bundle"
  if (( status != 0 )); then
    return "$status"
  fi
}

run_legacy_v1_replay_witness() {
  local event_file=$1
  local test_name=TestProductionLinuxV2LegacyV1ReplayNoV2Receipt
  run_go_test "$event_file" ./e2e "^${test_name}$" legacy-v1 \
    '' '' '' -- "$test_name"
}
