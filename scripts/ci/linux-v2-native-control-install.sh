# shellcheck shell=bash
# Derived witness config generation, B-home credential installation, Control startup,
# unprovisioned host refusal, owner installation, and daemon service smoke for
# scripts/ci/linux-v2-native-acceptance.sh. Sourced; never executed directly.

stage_derived_configs_and_b_home() {
  python3 "$repo/scripts/ci/linux_v2_acceptance_helpers.py" write-stage-configs \
    "$fixture_root/pi-durability.json" "$fixture_root/stage-replay" "$DAEMON_SERVICE_STATE_DIR" \
    "${OWNER_STAGE_REPLAY_HOLDS[@]}"
  python3 "$repo/scripts/ci/linux_v2_acceptance_helpers.py" write-containment-stage-configs \
    "$fixture_root/codex-containment.json" "$fixture_root/claude-containment.json" \
    "$fixture_root" "$DAEMON_SERVICE_STATE_DIR"
  python3 "$repo/scripts/ci/linux_v2_acceptance_helpers.py" write-stage-configs \
    "$fixture_root/pi-durability.json" "$fixture_root/ack-loss" "$DAEMON_SERVICE_STATE_DIR" \
    "${OWNER_ACK_LOSS_STAGES[@]}"
  python3 "$repo/scripts/ci/linux_v2_acceptance_helpers.py" write-negative-configs \
    "$fixture_root/pi-durability.json" "$fixture_root/negative-root" "$DAEMON_SERVICE_STATE_DIR" \
    "$OWNER_ALTERNATE_CGROUP_MOUNT" "${OWNER_NEGATIVE_CASES[@]}"
  python3 "$repo/scripts/ci/linux_v2_acceptance_helpers.py" write-unprovisioned-config \
    "$fixture_root/opencode-health.json" "$fixture_root" "$STATE_ROOT"

  local daemon_service_template="$fixture_root/pi-durability.json"
  case "$fixture_case_set" in
  codex_containment) daemon_service_template="$fixture_root/codex-containment.json" ;;
  claude_containment) daemon_service_template="$fixture_root/claude-containment.json" ;;
  esac
  python3 "$repo/scripts/ci/linux_v2_acceptance_helpers.py" write-daemon-service-config \
    "$daemon_service_template" "$fixture_root/daemon-service.json" \
    "$DAEMON_SERVICE_STATE_DIR" "$DAEMON_SERVICE_WORKSPACE_ROOT" "$fixture_identity_suffix"

  local private_file private_directory foreign_path
  for private_file in "${b_native_credential_files[@]}"; do
    sudo install -o "$B_UID" -g "$B_GID" -m 0600 "$fixture_root/b-home${private_file#"$B_HOME"}" "$rootfs$private_file"
  done
  for private_file in "${b_native_credential_files[@]}"; do
    machine_run_as "$B_USER" "$B_USER" /usr/bin/test -r "$private_file"
    machine_run_as "$B_USER" "$B_USER" /usr/bin/test -w "$private_file"
    if machine_run_as "$A_USER" "$A_USER" /usr/bin/test -r "$private_file"; then
      fail "A unexpectedly read B-private native configuration: $private_file"
    fi
    if machine_run_as "$A_USER" "$A_USER" /usr/bin/test -w "$private_file"; then
      fail "A unexpectedly modified B-private native configuration: $private_file"
    fi
  done
  for private_directory in "$B_HOME" "$B_HOME/hooks" "${b_native_credential_directories[@]}"; do
    [[ "$(sudo stat -c '%u:%g' "$rootfs$private_directory")" == "$B_UID:$B_GID" ]] ||
      fail "B private HOME directory has unsafe ownership: $private_directory"
  done
  for private_file in "${b_native_credential_files[@]}"; do
    if ! sudo test -f "$rootfs$private_file" || ! sudo test ! -L "$rootfs$private_file" ||
       [[ "$(sudo stat -c '%u:%g:%a:%h' "$rootfs$private_file")" != "$B_UID:$B_GID:600:1" ]] ||
       ! sudo test -s "$rootfs$private_file"; then
      fail "B private native configuration must be a nonempty singly-linked B-owned 0600 file: $private_file"
    fi
  done
  if [[ -n "$native_containment_kind" ]]; then
    local -a foreign_native_paths=("$B_HOME/.pi" "$B_HOME/.config" "$B_HOME/.local")
    if [[ "$native_containment_kind" == codex ]]; then
      foreign_native_paths+=("$B_HOME/.claude")
    else
      foreign_native_paths+=("$B_HOME/.codex")
    fi
    for foreign_path in "${foreign_native_paths[@]}"; do
      if sudo test -e "$rootfs$foreign_path"; then
        fail "containment guest B HOME must not carry a non-kind native credential path: $foreign_path"
      fi
    done
    [[ "$(sudo find "$rootfs${b_native_credential_directories[0]}" -mindepth 1 -printf '%P\n')" == "${b_native_credential_files[0]##*/}" ]] ||
      fail "containment guest B HOME credential directory must hold exactly its placeholder file: ${b_native_credential_directories[0]}"
  fi
  rm -f -- "$native_api_key_file"
  rm -rf -- "$fixture_root/b-home"
}

install_remaining_configs_control_and_owner() {
  local kind stage_config stage_guest_config ack_loss_stage ack_loss_config ack_loss_guest_config
  local negative_case negative_config negative_guest_config bundle_name bundle_config bundle_guest_config
  for kind in codex claude; do
    stage_config="$fixture_root/stage-replay-native-release-$kind/native_release/config.json"
    stage_guest_config="$OWNER_STAGE_REPLAY_ROOT/native_release_$kind/config.json"
    sudo install -o root -g "$A_GID" -m 0640 "$stage_config" "$rootfs$stage_guest_config"
    [[ "$(sudo stat -c '%u:%g:%a:%h' "$rootfs$stage_guest_config")" == "0:$A_GID:640:1" ]] ||
      fail "stage replay config must be singly-linked root:A mode 0640: native_release_$kind"
  done
  for ack_loss_stage in "${OWNER_ACK_LOSS_STAGES[@]}"; do
    ack_loss_config="$fixture_root/ack-loss/$ack_loss_stage/config.json"
    ack_loss_guest_config="$OWNER_ACK_LOSS_ROOT/$ack_loss_stage/config.json"
    sudo install -o root -g "$A_GID" -m 0640 "$ack_loss_config" "$rootfs$ack_loss_guest_config"
    [[ "$(sudo stat -c '%u:%g:%a:%h' "$rootfs$ack_loss_guest_config")" == "0:$A_GID:640:1" ]] ||
      fail "ACK-loss config must be singly-linked root:A mode 0640: $ack_loss_stage"
  done
  for negative_case in "${OWNER_NEGATIVE_CASES[@]}"; do
    negative_config="$fixture_root/negative-root/$negative_case/config.json"
    negative_guest_config="$OWNER_NEGATIVE_ROOT/$negative_case/config.json"
    sudo install -o root -g "$A_GID" -m 0640 "$negative_config" "$rootfs$negative_guest_config"
    [[ "$(sudo stat -c '%u:%g:%a:%h' "$rootfs$negative_guest_config")" == "0:$A_GID:640:1" ]] ||
      fail "negative witness config must be singly-linked root:A mode 0640: $negative_case"
    if [[ "$negative_case" == stale_journal_run_key ]]; then
      sudo install -o root -g "$A_GID" -m 0640 \
        "$fixture_root/negative-root/$negative_case/unresolved-journal-guard.json" \
        "$rootfs$OWNER_NEGATIVE_ROOT/$negative_case/unresolved-journal-guard.json"
      [[ "$(sudo stat -c '%u:%g:%a:%h' "$rootfs$OWNER_NEGATIVE_ROOT/$negative_case/unresolved-journal-guard.json")" == "0:$A_GID:640:1" ]] ||
        fail 'unresolved-journal-guard config must be singly-linked root:A mode 0640'
    fi
  done
  for bundle_name in unprovisioned; do
    bundle_config="$fixture_root/$bundle_name/config.json"
    bundle_guest_config="$OWNER_TEST_ROOT/$bundle_name/config.json"
    sudo install -o root -g "$A_GID" -m 0640 "$bundle_config" "$rootfs$bundle_guest_config"
    [[ "$(sudo stat -c '%u:%g:%a' "$rootfs$OWNER_TEST_ROOT/$bundle_name")" == "0:$A_GID:750" ]] ||
      fail "$bundle_name bundle directory must be root:A mode 0750"
    [[ "$(sudo stat -c '%u:%g:%a:%h' "$rootfs$bundle_guest_config")" == "0:$A_GID:640:1" ]] ||
      fail "$bundle_name config must be singly-linked root:A mode 0640"
  done
  sudo install -o root -g root -m 0555 "$build_stage/symmetry-daemon" \
    "$rootfs$OWNER_UNPROVISIONED_ROOT/symmetry-daemon"
  [[ "$(sudo stat -c '%u:%g:%a:%h' "$rootfs$OWNER_UNPROVISIONED_ROOT/symmetry-daemon")" == '0:0:555:1' ]] ||
    fail 'unprovisioned production daemon must be a singly-linked root-owned mode-0555 executable'
  sudo chroot "$rootfs" /usr/bin/test -x "$OWNER_UNPROVISIONED_ROOT/symmetry-daemon"
  [[ "$(sudo stat -c '%u:%g:%a' "$rootfs$OWNER_NEGATIVE_ROOT")" == "0:$A_GID:750" ]] ||
    fail 'negative witness bundle root must be root:A mode 0750'
  sudo chown -R "$A_UID:$A_GID" "$rootfs$SEED_ROOT"
  sudo chown "$A_UID:$B_GID" "$rootfs$PI_SHARE"
  sudo chmod 2750 "$rootfs$PI_SHARE"
  sudo setfacl -m "u:$B_UID:r-x,m::r-x" "$rootfs$SEED_ROOT"
  sudo setfacl -m "u:$A_UID:r-x,m::r-x" "$rootfs$B_CLONE_ROOT"
  sudo chmod 0750 "$rootfs$A_SOURCE"

  # Claim fixture setup/test runs before owner installation.
  printf 'Starting isolated production Control for real claim fixtures.\n'
  env -u GH_TOKEN -u GITHUB_TOKEN -u SYMMETRY_OPENAI_API_KEY \
    "GH_CONFIG_DIR=$control_gh_config_dir" "$control_bin" start >"$control_log" 2>&1 &
  control_pid=$!
  control_started=1
  printf '%s\n' "$control_pid" > "$fixture_root/control.pid"
  for _ in {1..60}; do
    if curl --fail --silent --show-error http://127.0.0.1:4000/healthz >/dev/null 2>&1; then
      break
    fi
    sleep 1
  done
  curl --fail --silent --show-error http://127.0.0.1:4000/healthz >/dev/null
  control_url=http://127.0.0.1:4000
  machine_token_file="$fixture_root/control-machine-token"
  machine_registration_file="$fixture_root/control-machine-registration.json"
  local daemon_service_identity_file="$fixture_root/daemon-service-identity.json"
  # Give the installed daemon a separate enrolled Machine so it cannot replace the generic claim-fixture Session.
  python3 "$repo/scripts/ci/register-linux-v2-claim-machine.py" \
    "$control_fixture" "$control_url" \
    "linux-v2-claim-fixture-${GITHUB_RUN_ID:-local}-${GITHUB_RUN_ATTEMPT:-1}-$fixture_identity_suffix" \
    "$machine_token_file" "$machine_registration_file" \
    "symmetry-linux-v2-installed-daemon-service-$fixture_identity_suffix" "$daemon_service_identity_file"
  python3 "$repo/scripts/ci/linux_v2_acceptance_helpers.py" append-registration-secrets \
    "$machine_token_file" "$machine_registration_file" \
    "$daemon_service_identity_file" "$evidence_secret_values_file"
  sudo install -o "$A_UID" -g "$A_GID" -m 0600 "$daemon_service_identity_file" \
    "$rootfs$DAEMON_SERVICE_STATE_DIR/identity.json"
  [[ "$(sudo stat -c '%u:%g:%a:%h' "$rootfs$DAEMON_SERVICE_STATE_DIR/identity.json")" == "$A_UID:$A_GID:600:1" ]] ||
    fail 'installed daemon service machine identity must be a singly-linked A-owned 0600 file'
  rm -f -- "$daemon_service_identity_file"

  if [[ "$fixture_case_set" == shared ]]; then
    local unprovisioned_run_metadata="$fixture_root/run-stage_replay_unprovisioned_refusal.json"
    local unprovisioned_request_source="$fixture_root/request-stage_replay_unprovisioned_refusal.json"
    (
      cd "$repo/control" || exit 1
      env -u GH_TOKEN -u GITHUB_TOKEN -u SYMMETRY_OPENAI_API_KEY MIX_ENV=prod \
        mix run --no-start ../scripts/ci/provision-linux-v2-control-claims.exs schedule \
          "$control_fixture" stage_replay_unprovisioned_refusal "$unprovisioned_run_metadata"
    )
    python3 "$repo/scripts/ci/write-linux-v2-owner-request.py" \
      stage_replay_unprovisioned_refusal "$unprovisioned_run_metadata" "$fixture_root/unprovisioned/config.json" \
      "$OWNER_BARRIER_ROOT/unprovisioned/request" "$control_url" "$machine_token_file" \
      "$unprovisioned_request_source"
    sudo install -o root -g "$A_GID" -m 0440 "$unprovisioned_request_source" \
      "$rootfs$OWNER_UNPROVISIONED_ROOT/request.json"
    if ! sudo test -f "$rootfs$OWNER_UNPROVISIONED_ROOT/request.json" ||
       ! sudo test ! -L "$rootfs$OWNER_UNPROVISIONED_ROOT/request.json" ||
       [[ "$(sudo stat -c '%u:%g:%a:%h' "$rootfs$OWNER_UNPROVISIONED_ROOT/request.json")" != "0:$A_GID:440:1" ]]; then
      fail 'unprovisioned witness request must be a singly-linked root:A 0440 file'
    fi
    rm -f -- "$unprovisioned_request_source" "$unprovisioned_run_metadata"
    machine_run_as "$A_USER" "$A_USER" /usr/bin/test -r "$OWNER_UNPROVISIONED_ROOT/request.json"
    if machine_run_as "$B_USER" "$B_USER" /usr/bin/test -r "$OWNER_UNPROVISIONED_ROOT/request.json"; then
      fail 'native B unexpectedly read the unprovisioned owner-witness request'
    fi

    local unprovisioned_output_directory="$A_HOME/ci-fixture/witness-output/unprovisioned"
    machine_run_as "$A_USER" "$A_USER" /usr/bin/mkdir -m 0700 -p "$unprovisioned_output_directory"
    machine_run_count=$((machine_run_count + 1))
    local unprovisioned_unit="${machine}-go-test-${machine_run_count}"
    local unprovisioned_events="$fixture_root/linux-v2-unprovisioned-refusal.json"
    local unprovisioned_status=0
    sudo systemd-run --machine="$machine" --quiet --wait --pipe --collect \
      --unit="$unprovisioned_unit" --uid="$A_USER" --gid="$A_USER" \
      --property="WorkingDirectory=$A_HOME/ci-source/daemon" \
      --setenv="HOME=$A_HOME" \
      --setenv="PATH=$A_HOME/.ci-go/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin" \
      --setenv="GOROOT=$A_HOME/.ci-go" \
      --setenv="GOMODCACHE=$A_HOME/.ci-gomod" \
      --setenv="GOCACHE=$A_HOME/.cache/go-build" \
      --setenv="GOTMPDIR=$A_HOME/.cache/tmp" \
      --setenv=CGO_ENABLED=0 --setenv=GOFLAGS=-mod=readonly \
      --setenv=SYMMETRY_PRODUCTION_LINUX_V2_NATIVE_UNPROVISIONED_WITNESS=1 \
      --setenv="SYMMETRY_PRODUCTION_LINUX_V2_NATIVE_UNPROVISIONED_ROOT=$OWNER_UNPROVISIONED_ROOT" \
      --setenv="SYMMETRY_PRODUCTION_LINUX_V2_NATIVE_UNPROVISIONED_DAEMON=$OWNER_UNPROVISIONED_ROOT/symmetry-daemon" \
      --setenv="SYMMETRY_PRODUCTION_LINUX_V2_NATIVE_HOOK_MARKER_ROOT=$NATIVE_HOOK_MARKER_ROOT" \
      --setenv="SYMMETRY_PRODUCTION_LINUX_V2_NATIVE_WITNESS_OUTPUT_DIR=$unprovisioned_output_directory" \
      -- "$A_HOME/.ci-go/bin/go" test -count=1 -timeout 900s -json ./e2e \
         -run '^TestProductionLinuxV2UnprovisionedHostRefusal$' \
      >"$unprovisioned_events" 2>&1 || unprovisioned_status=$?
    if ! python3 "$repo/scripts/ci/assert-go-test-json.py" \
      "$unprovisioned_events" TestProductionLinuxV2UnprovisionedHostRefusal; then
      printf 'Unprovisioned production witness did not produce exact run/pass/skip=0 events (go test exit=%s).\n' \
        "$unprovisioned_status" >&2
      # The JSON gate reports counts only; the non-JSON lines name the invocation failure.
      grep --invert-match --extended-regexp '^\{' "$unprovisioned_events" | head -n 5 | print_filtered_output_lines || true
      print_witness_output_lines "$unprovisioned_events" TestProductionLinuxV2UnprovisionedHostRefusal
      exit 1
    fi
    if (( unprovisioned_status != 0 )); then
      fail "unprovisioned production witness exited with status $unprovisioned_status"
    fi
    machine_run /usr/bin/rm -f -- "$OWNER_UNPROVISIONED_ROOT/request.json"
  fi

  # The staged image needs a valid read-only drain config before it can be installed.
  python3 "$repo/scripts/ci/linux_v2_acceptance_helpers.py" write-installer-daemon-config \
    "$fixture_root/installer-daemon.json" "$A_HOME" "$A_SOURCE" "$DAEMON_SERVICE_STATE_DIR"
  sudo install -o root -g root -m 0644 "$fixture_root/installer-daemon.json" "$rootfs/etc/symmetry/daemon.json"
  sudo install -o root -g root -m 0644 "$repo/scripts/systemd/symmetry-owner.service.in" \
    "$rootfs/root/symmetry-linux-owner-stage/symmetry-owner.service.in"
  sudo install -o root -g root -m 0644 "$repo/scripts/systemd/symmetry-daemon.service.in" \
    "$rootfs/root/symmetry-linux-owner-stage/symmetry-daemon.service.in"

  # The installer loads its policy through the guest's kernel security filesystem: never remount an
  # already present mount (EBUSY aborts the fixture); the glob keeps the module name from the policy census.
  local userns_restriction
  userns_restriction=$(machine_run /bin/sh -c 'cat /proc/sys/kernel/*_restrict_unprivileged_userns') ||
    fail 'cannot read the AppArmor unprivileged user-namespace restriction for this acceptance'
  userns_restriction=$(printf '%s' "$userns_restriction" | /usr/bin/tr -d '[:space:]')
  [[ "$userns_restriction" == 1 ]] ||
    fail "the AppArmor unprivileged user-namespace restriction must be 1 for this acceptance (read $userns_restriction)"
  if [ "$(machine_run /usr/bin/findmnt --noheadings --output TARGET --target /sys/kernel/security)" != "/sys/kernel/security" ]; then
    machine_run /usr/bin/mount -t securityfs securityfs /sys/kernel/security ||
      fail 'mount the guest kernel security filesystem for the installed userns exception'
  fi

  printf 'Installing production owner artifacts inside the disposable systemd guest.\n'
  local installer_log="$fixture_root/install-linux-owner.log"
  local installer_status=0
  machine_run /root/install-linux-owner.sh \
    "$A_USER" "$B_USER" \
    /root/symmetry-linux-owner-stage/symmetry-linux-launcher \
    /root/symmetry-linux-owner-stage/symmetry-linux-launcher-core \
    /root/symmetry-linux-owner-stage/symmetry-linux-gate \
    /root/symmetry-linux-owner-stage/symmetry-linux-clone-bootstrap \
    /root/symmetry-linux-owner-stage/symmetry-daemon \
    /root/symmetry-linux-owner-stage/symmetry-owner.service.in \
    /root/symmetry-linux-owner-stage/symmetry-daemon.service.in >"$installer_log" 2>&1 || installer_status=$?
  print_filtered_output_lines <"$installer_log"
  (( installer_status == 0 )) ||
    fail "install-linux-owner.sh did not install the staged owner artifacts (status=$installer_status)"
  grep --quiet --extended-regexp 'userns=per_program$' "$installer_log" || {
    printf 'The in-guest installer did not report the loaded userns exception (expected userns=per_program).\n' >&2
    print_filtered_output_lines <"$installer_log"
    exit 1
  }
  machine_run /usr/bin/systemctl enable symmetry-owner.service
  machine_run /usr/bin/systemctl start symmetry-owner.service
  machine_run /usr/bin/systemctl is-active --quiet symmetry-owner.service
  machine_run /usr/bin/test -S /run/symmetry-owner/owner.sock
  sudo install -o root -g root -m 0644 "$fixture_root/daemon-service.json" \
    "$rootfs/etc/symmetry/daemon.json"
  [[ "$(sudo stat -c '%u:%g:%a' "$rootfs/etc/symmetry/daemon.json")" == '0:0:644' ]] ||
    fail 'installed daemon service config must be root-owned mode 0644'
  local daemon_verify_log="$fixture_root/daemon-verify-linux-owner-install.log"
  local daemon_verify_status=0
  machine_run_as "$A_USER" "$A_USER" /usr/libexec/symmetry/symmetry-daemon \
    -verify-linux-owner-install -config /etc/symmetry/daemon.json >"$daemon_verify_log" 2>&1 ||
    daemon_verify_status=$?
  print_filtered_output_lines <"$daemon_verify_log"
  (( daemon_verify_status == 0 )) ||
    fail 'installed daemon -verify-linux-owner-install refused the staged daemon config'
  grep --quiet --extended-regexp 'userns=per_program$' "$daemon_verify_log" || {
    printf 'The installed daemon preflight did not report the loaded userns exception (expected userns=per_program).\n' >&2
    print_filtered_output_lines <"$daemon_verify_log"
    exit 1
  }
  # The preflight package's AppArmor rows run as root against the guest's real policy tree, so the
  # root identity arms execute in CI; each named row must run and pass exactly once, never skip.
  local userns_preflight_events="$fixture_root/userns-preflight-events.json"
  local userns_preflight_status=0
  machine_run_count=$((machine_run_count + 1))
  sudo systemd-run --machine="$machine" --quiet --wait --pipe --collect \
    --unit="${machine}-userns-preflight-${machine_run_count}" \
    --property="WorkingDirectory=$A_SOURCE/daemon" \
    --setenv="HOME=/root" \
    --setenv="PATH=$A_HOME/.ci-go/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin" \
    --setenv="GOROOT=$A_HOME/.ci-go" \
    --setenv="GOMODCACHE=$A_HOME/.ci-gomod" \
    --setenv="GOCACHE=/root/.cache/go-build" \
    --setenv="GOTMPDIR=/root/.cache/tmp" \
    --setenv=CGO_ENABLED=0 \
    --setenv=GOFLAGS=-mod=readonly \
    -- "$A_HOME/.ci-go/bin/go" test -count=1 -timeout 600s -json ./internal/linuxpreflight \
    -run '^TestLinuxAppArmor' >"$userns_preflight_events" 2>&1 || userns_preflight_status=$?
  if ! python3 "$repo/scripts/ci/assert-go-test-json.py" "$userns_preflight_events" \
    TestLinuxAppArmorUsernsDecisionRows \
    TestLinuxAppArmorProfileTextMatchesTheInstaller \
    TestLinuxAppArmorLoadedProfileScan \
    TestLinuxAppArmorHostStateRows \
    TestLinuxAppArmorCompileRows \
    TestLinuxAppArmorAttachmentSensitivePolicyHash \
    TestLinuxAppArmorDecisionResetsPerVerify; then
    printf 'The root-identity AppArmor preflight rows did not run and pass exactly once inside the guest (go test exit=%s).\n' \
      "$userns_preflight_status" >&2
    grep --invert-match --extended-regexp '^\{' "$userns_preflight_events" | head -n 5 | print_filtered_output_lines || true
    exit 1
  fi
  (( userns_preflight_status == 0 )) ||
    fail "the in-guest AppArmor preflight rows exited with status $userns_preflight_status"

  local daemon_service_start_status=0
  if machine_run /usr/bin/systemctl start symmetry-daemon.service; then
    daemon_service_start_status=0
  else
    daemon_service_start_status=$?
  fi
  if (( daemon_service_start_status != 0 )); then
    local daemon_failure_log="$fixture_root/daemon-service-failure.log"
    machine_run /usr/bin/systemctl show --no-pager \
      --property=Result,ExecMainStatus,ExecMainCode,ActiveState,SubState,ControlGroup,NRestarts,After,BindsTo,ExecStartPre,ExecStart \
      symmetry-daemon.service >"$daemon_failure_log" 2>&1 || true
    print_filtered_output_lines <"$daemon_failure_log"
    # systemd materializes the inverse of a unit's ordering edge on the other unit, so the
    # owner's effective edges name the source of any owner/daemon relation the preflight rejects.
    machine_run /usr/bin/systemctl show --no-pager \
      --property=Before,After,BindsTo,Requires,Requisite,Wants,PartOf,Conflicts \
      symmetry-owner.service >"$daemon_failure_log" 2>&1 || true
    print_filtered_output_lines <"$daemon_failure_log"
    machine_run /usr/bin/journalctl --no-pager --output=cat -n 80 \
      --grep='-verify-linux-owner-install:|load config:|run daemon:|probe runtime harness:|build runtime registration:|register daemon session:|registration did not return|enroll machine:|load machine identity:|Failed at step|Main process exited|Failed to start|Start request repeated' \
      -u symmetry-daemon.service >"$daemon_failure_log" 2>&1 || true
    print_filtered_output_lines <"$daemon_failure_log"
    fail "installed daemon.service could not pass ExecStartPre/start (status=$daemon_service_start_status)"
  fi
  sleep 6
  machine_run /usr/bin/systemctl is-active --quiet symmetry-daemon.service
  local daemon_service_state daemon_service_main_pid daemon_service_restarts
  daemon_service_state=$(machine_run /usr/bin/systemctl show --property=ActiveState --value symmetry-daemon.service)
  daemon_service_main_pid=$(machine_run /usr/bin/systemctl show --property=MainPID --value symmetry-daemon.service)
  daemon_service_restarts=$(machine_run /usr/bin/systemctl show --property=NRestarts --value symmetry-daemon.service)
  [[ "$daemon_service_state" == active && "$daemon_service_main_pid" =~ ^[1-9][0-9]*$ && "$daemon_service_restarts" == 0 ]] ||
    fail 'installed daemon.service did not remain active with a real MainPID and successful Control enrollment'
  machine_run_as "$A_USER" "$A_USER" /usr/bin/test -s "$DAEMON_SERVICE_STATE_DIR/identity.json"
  printf 'Stopping installed daemon.service before direct witnesses to release its exclusive StateDir Store lock; owner.service remains active.\n'
  if [[ -n "$(machine_run /usr/bin/find "$DAEMON_SERVICE_STATE_DIR/runs" -mindepth 1 -maxdepth 1 -print -quit)" ]]; then
    fail 'installed daemon.service smoke unexpectedly created a RunJournal before its direct-witness shutdown'
  fi
  machine_run /usr/bin/systemctl stop symmetry-daemon.service
  local daemon_service_stop_state daemon_service_stop_pid daemon_service_stop_result
  daemon_service_stop_state=$(machine_run /usr/bin/systemctl show --property=ActiveState --value symmetry-daemon.service)
  daemon_service_stop_pid=$(machine_run /usr/bin/systemctl show --property=MainPID --value symmetry-daemon.service)
  daemon_service_stop_result=$(machine_run /usr/bin/systemctl show --property=Result --value symmetry-daemon.service)
  [[ "$daemon_service_stop_state" == inactive && "$daemon_service_stop_pid" == 0 && "$daemon_service_stop_result" == success ]] ||
    fail "installed daemon.service did not stop cleanly: state=$daemon_service_stop_state pid=$daemon_service_stop_pid result=$daemon_service_stop_result"
  machine_run /usr/bin/systemctl is-active --quiet symmetry-owner.service
  machine_run /usr/bin/flock --nonblock "$DAEMON_SERVICE_STATE_DIR/.symmetry-daemon.lock" /usr/bin/true
  owner_leaf_parent=/sys/fs/cgroup/system.slice/symmetry-owner.service/manager
  OWNER_TEST_LEAF="$owner_leaf_parent/symmetry-owner-test-${GITHUB_RUN_ID:-local}-${GITHUB_RUN_ATTEMPT:-1}-$fixture_identity_suffix"
  machine_run_as "$A_USER" "$A_USER" /usr/bin/mkdir "$OWNER_TEST_LEAF"
  machine_run /usr/bin/mount --bind /sys/fs/cgroup "$OWNER_ALTERNATE_CGROUP_MOUNT"
  machine_run /usr/bin/test -f "$OWNER_ALTERNATE_CGROUP_MOUNT/cgroup.controllers"
  machine_run /bin/bash -c \
    'test "$(/usr/bin/findmnt --noheadings --output ID --target /sys/fs/cgroup)" != "$(/usr/bin/findmnt --noheadings --output ID --target "$1")"' \
    bash "$OWNER_ALTERNATE_CGROUP_MOUNT"
}
