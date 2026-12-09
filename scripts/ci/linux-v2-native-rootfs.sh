# shellcheck shell=bash
# Host prerequisites, binary builds, disposable systemd-nspawn rootfs setup,
# and guest execution helpers for scripts/ci/linux-v2-native-acceptance.sh.
# Sourced; never executed directly.

init_acceptance_host_environment() {
  evidence_directory="${SYMMETRY_LINUX_V2_NATIVE_EVIDENCE_DIR:-$RUNNER_TEMP/linux-v2-native-evidence-${GITHUB_RUN_ID:-local}-${GITHUB_RUN_ATTEMPT:-1}-$fixture_case_set}"
  [[ "$evidence_directory" == /* && "$(realpath -m "$evidence_directory")" == "$evidence_directory" ]] ||
    fail 'sanitized evidence directory must be canonical and absolute'
  mkdir -m 0700 -p "$evidence_directory"
  [[ ! -L "$evidence_directory" && "$(stat -c '%u:%g:%a' "$evidence_directory")" == "$(id -u):$(id -g):700" ]] ||
    fail 'sanitized evidence directory must be private to the runner'
  shopt -s nullglob
  existing_evidence=("$evidence_directory"/*)
  shopt -u nullglob
  (( ${#existing_evidence[@]} == 0 )) || fail 'sanitized evidence directory must be empty before the fixture runs'

  [[ "$GITHUB_EVENT_NAME" == workflow_dispatch ]] || fail 'credentialed Linux acceptance requires explicit workflow_dispatch'
  [[ "$GITHUB_SHA" =~ ^([0-9a-f]{40}|[0-9a-f]{64})$ ]] || fail 'workflow_dispatch did not select a full Git commit SHA'
  printf 'Credentialed manual acceptance selected %s at %s.\n' "$GITHUB_REF" "$GITHUB_SHA"
  [[ "$GH_TOKEN" == gho_* ]] || fail 'Control requires a gho_-class GitHub OAuth token; the hosted GITHUB_TOKEN is not an accepted provider credential'
  [[ "$SYMMETRY_PI_MODEL" =~ ^[A-Za-z0-9._-]+$ ]] || fail 'the Pi model name is not a supported token'
  [[ "$SYMMETRY_OPENCODE_MODEL" =~ ^[A-Za-z0-9._-]+$ ]] || fail 'the OpenCode model name is not a supported token'
  [[ "$SYMMETRY_OPENAI_BASE_URL" =~ ^https://[A-Za-z0-9.-]+(:[0-9]{1,5})?(/[A-Za-z0-9._/-]*)?$ ]] || fail 'the OpenAI-compatible base URL is not a supported HTTPS URL'
  [[ "$(uname -m)" == x86_64 ]] || fail 'the production Linux owner runtime is amd64 only'
  [[ "$(ps -p 1 -o comm= | tr -d '[:space:]')" == systemd ]] || fail 'the hosted Linux runner must use systemd as PID 1'
  [[ -d /run/systemd/system && -f /sys/fs/cgroup/cgroup.controllers ]] || fail 'the hosted runner must provide systemd and unified cgroup v2'
  command -v systemd-run >/dev/null || fail 'systemd-run is required for isolated transient units'
  command -v systemd-nspawn >/dev/null || fail 'systemd-nspawn is required for an isolated throwaway systemd manager'
  command -v setfacl >/dev/null || fail 'ACL tools are required to provision the exact A/B filesystem boundary'
  command -v gh >/dev/null || fail 'Control GitHub provider actions require the gh CLI on the host Control process'
  # Reading another process's namespace link needs ptrace-read access, so PID 1's
  # inode is unreadable to the unprivileged runner user without sudo.
  host_pid_namespace_inode=$(sudo stat -Lc '%i' /proc/1/ns/pid)
  [[ "$host_pid_namespace_inode" =~ ^[1-9][0-9]*$ ]] || fail 'cannot identify the host PID namespace inode'

  [[ -f "$repo/daemon/go.mod" && -f "$repo/scripts/install-linux-owner.sh" ]] || fail 'run this fixture from the checked-out repository'
  control_bin="$repo/control/_build/prod/rel/symmetry_control/bin/symmetry_control"
  [[ -x "$control_bin" ]] || fail 'the production Control release must be built before this fixture'
  env -u GH_TOKEN -u GITHUB_TOKEN -u SYMMETRY_OPENAI_API_KEY \
    "$control_bin" eval 'SymmetryControl.Release.migrate()' >/dev/null

  fixture_root=$(mktemp -d "$RUNNER_TEMP/symmetry-linux-v2-acceptance-$fixture_case_set.XXXXXX")
  chmod 0700 "$fixture_root"
  native_api_key_file="$fixture_root/native-api-key"
  control_github_token_file="$fixture_root/control-github-token"
  control_gh_config_dir="$fixture_root/control-gh-config"
  rootfs="$fixture_root/rootfs"
  build_stage="$fixture_root/build"
  control_log="$fixture_root/control.log"
  control_pid=
  control_started=0
  machine=
  systemd_unit=
  guest_unit_attempted=0
  guest_control_group=
  guest_cgroup_identity=
  machine_run_count=0
  placeholder_provider_credential=0
  credential_gated_cases=()
  credential_gated_tests=()
  evidence_secret_values_file="$fixture_root/evidence-secret-values"
  printf '%s\0' "$GH_TOKEN" "$SYMMETRY_OPENAI_API_KEY" \
    "$SYMMETRY_OPERATOR_TOKEN" "$SYMMETRY_ENROLLMENT_TOKEN" "${GITHUB_TOKEN:-}" \
    'development-operator-token' 'development-enrollment-token' > "$evidence_secret_values_file"
  chmod 0600 "$evidence_secret_values_file"
}

stage_host_auth_binaries_and_rootfs() {
  mkdir -m 0700 "$control_gh_config_dir"
  GH_CONFIG_DIR="$control_gh_config_dir" gh auth login --hostname github.com --git-protocol https --with-token \
    < "$control_github_token_file" >/dev/null 2>&1
  GH_CONFIG_DIR="$control_gh_config_dir" gh config set git_protocol https --host github.com >/dev/null 2>&1
  rm -f -- "$control_github_token_file"
  chmod 0600 "$control_gh_config_dir/hosts.yml"
  [[ "$(stat -c '%u:%g:%a' "$control_gh_config_dir")" == "$(id -u):$(id -g):700" ]] ||
    fail 'private Control GH_CONFIG_DIR must be runner-owned mode 0700'
  [[ "$(stat -c '%u:%g:%a' "$control_gh_config_dir/hosts.yml")" == "$(id -u):$(id -g):600" ]] ||
    fail 'private Control GitHub auth file must be runner-owned mode 0600'
  mkdir -m 0700 "$build_stage"

  printf 'Building static production Linux amd64 owner binaries.\n'
  (
    cd "$repo/daemon" || exit 1
    env -u GH_TOKEN -u GITHUB_TOKEN go mod download
    env -u GH_TOKEN -u GITHUB_TOKEN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o "$build_stage/symmetry-daemon" ./cmd/symmetry-daemon
    env -u GH_TOKEN -u GITHUB_TOKEN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o "$build_stage/symmetry-linux-launcher-core" ./cmd/symmetry-linux-launcher
    env -u GH_TOKEN -u GITHUB_TOKEN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o "$build_stage/symmetry-linux-clone-bootstrap" ./cmd/symmetry-linux-clone-bootstrap
    env -u GH_TOKEN -u GITHUB_TOKEN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o "$build_stage/symmetry-ci-linux-v2-readback-reader" ./internal/linuxreadback/cmd/linux-v2-readback-reader
    env -u GH_TOKEN -u GITHUB_TOKEN cc -O2 -static -fno-pie -no-pie -Wl,-z,relro,-z,now -Wl,-z,noexecstack \
      -o "$build_stage/symmetry-linux-gate" native/linux-gate/c-gate/gate.c
    env -u GH_TOKEN -u GITHUB_TOKEN cc -O2 -static -fno-pie -no-pie -Wl,-z,relro,-z,now -Wl,-z,noexecstack \
      -o "$build_stage/symmetry-linux-launcher" cmd/symmetry-linux-launcher/c-wrapper/wrapper.c
    env -u GH_TOKEN -u GITHUB_TOKEN cc -O2 -static -fno-pie -no-pie -Wl,-z,relro,-z,now -Wl,-z,noexecstack \
      -o "$build_stage/symmetry-ci-literal-pid-reuse-helper" ../scripts/ci/literal-pid-reuse-helper.c
    install -m 0644 ../scripts/systemd/symmetry-owner.service.in "$build_stage/symmetry-owner.service.in"
    install -m 0644 ../scripts/systemd/symmetry-daemon.service.in "$build_stage/symmetry-daemon.service.in"
  )

  # shellcheck source=scripts/ci/linux-v2-native-tools.sh
  source "$repo/scripts/ci/linux-v2-native-tools.sh"
  linux_v2_fetch_native_tools "$fixture_root"

  local native_rootfs_base=${SYMMETRY_LINUX_V2_NATIVE_ROOTFS_BASE:-}
  if [[ -n "$native_rootfs_base" ]]; then
    [[ "$native_rootfs_base" == /* && -d "$native_rootfs_base" && ! -L "$native_rootfs_base" ]] ||
      fail 'the shared disposable guest rootfs base must be an absolute directory'
    printf 'Cloning the shared disposable guest rootfs base for this case set: %s\n' "$native_rootfs_base"
    sudo cp -a -- "$native_rootfs_base" "$rootfs"
  else
    bash "$repo/scripts/ci/linux-v2-native-rootfs-base.sh" "$rootfs"
  fi
  sudo chroot "$rootfs" /usr/bin/test -x /usr/bin/readelf
  sudo install -d -o root -g root -m 0755 "$rootfs/root" "$rootfs/etc/symmetry" "$rootfs/usr/local/bin" \
    "$rootfs/usr/libexec" "$rootfs/usr/libexec/symmetry-test" "$rootfs/home" "$rootfs/var/lib" "$rootfs/workspace" \
    "$rootfs/opt"
  sudo install -d -o root -g root -m 0755 "$rootfs/usr/local/lib" "$rootfs/usr/local/lib/symmetry-pi"
  # pi reports its version from the package.json beside the executable, so the release tree ships whole.
  sudo cp -a -- "$pi_unpack/pi/." "$rootfs/usr/local/lib/symmetry-pi/"
  sudo chown -R root:root "$rootfs/usr/local/lib/symmetry-pi"
  sudo chmod 0755 "$rootfs/usr/local" "$rootfs/usr/local/lib"
  sudo find "$rootfs/usr/local/lib/symmetry-pi" -type d -exec chmod 0755 {} +
  sudo find "$rootfs/usr/local/lib/symmetry-pi" -type f ! -perm -u+x -exec chmod 0644 {} +
  sudo find "$rootfs/usr/local/lib/symmetry-pi" -type f -perm -u+x -exec chmod 0755 {} +
  sudo chmod 0755 "$rootfs/usr/local/lib/symmetry-pi/pi"
  [[ "$(sudo stat -c '%u:%g:%a' "$rootfs/usr/local/lib/symmetry-pi")" == '0:0:755' ]] ||
    fail 'staged pi share directory must be root-owned mode-0755 so A can traverse it'
  [[ "$(sudo stat -c '%u:%g:%a:%h' "$rootfs/usr/local/lib/symmetry-pi/pi")" == '0:0:755:1' ]] ||
    fail 'staged pi executable must be a singly-linked root-owned mode-0755 file'
  [[ "$(sudo sha256sum "$rootfs/usr/local/lib/symmetry-pi/pi" | cut -d' ' -f1)" == "$pi_executable_sha" ]] ||
    fail 'staged pi executable digest differs from the pinned 1.5.2 release archive'
  [[ "$(linux_v2_pi_tree_digest "$rootfs/usr/local/lib/symmetry-pi" sudo)" == "${pi_tree_sha:-}" ]] ||
    fail 'staged pi release tree differs from the pinned 1.5.2 archive'
  stage_guest_binary "$opencode_unpack/opencode" /usr/local/bin/opencode ec93043f18f8a6b4d8e71ec9260e292ba6f91b66b142782135d40f0b58b0c152 'opencode executable' opencode
  if [[ "$fixture_case_set" == codex_containment ]]; then
    linux_v2_fetch_codex "$fixture_root"
    stage_guest_binary "$codex_executable" /usr/local/bin/codex "$codex_executable_sha" 'codex executable' codex
    stage_guest_binary "$code_mode_host_executable" /usr/local/bin/codex-code-mode-host "$code_mode_host_executable_sha" 'codex code-mode host' codex
    stage_guest_binary "$bwrap_executable" /usr/local/bin/bwrap "$bwrap_executable_sha" bwrap codex
  elif [[ "$fixture_case_set" == claude_containment ]]; then
    linux_v2_fetch_claude "$fixture_root"
    stage_guest_binary "$claude_executable" /usr/local/bin/claude "$claude_executable_sha" 'claude executable' claude
  fi
  sudo install -o root -g root -m 0755 "$repo/scripts/install-linux-owner.sh" "$rootfs/root/install-linux-owner.sh"
  sudo install -o root -g root -m 0644 "$repo/scripts/install-linux-owner-artifacts.sh" "$rootfs/root/install-linux-owner-artifacts.sh"
  sudo install -o root -g root -m 0644 "$repo/scripts/install-linux-owner-apparmor.sh" "$rootfs/root/install-linux-owner-apparmor.sh"
  sudo install -d -o root -g root -m 0700 "$rootfs/root/symmetry-linux-owner-stage"
  sudo install -d -o root -g root -m 0700 \
    "$rootfs/root/.cache" "$rootfs/root/.cache/go-build" "$rootfs/root/.cache/tmp"
  local artifact
  for artifact in \
    symmetry-linux-launcher symmetry-linux-launcher-core symmetry-linux-gate \
    symmetry-linux-clone-bootstrap symmetry-daemon symmetry-owner.service.in symmetry-daemon.service.in; do
    sudo install -o root -g root -m 0755 "$build_stage/$artifact" "$rootfs/root/symmetry-linux-owner-stage/$artifact"
  done
  sudo chmod 0644 "$rootfs/root/symmetry-linux-owner-stage/symmetry-owner.service.in" \
    "$rootfs/root/symmetry-linux-owner-stage/symmetry-daemon.service.in"
  sudo sh -c ": > '$rootfs/etc/machine-id'"
  printf 'symmetry-linux-v2-ci\n' | sudo tee "$rootfs/etc/hostname" >/dev/null
}

init_guest_layout_constants() {
  A_USER=symmetry-a
  B_USER=symmetry-b
  A_UID=52000
  A_GID=52000
  B_UID=52001
  B_GID=52001
  A_HOME="/home/$A_USER"
  OWNER_TEST_ROOT=/opt/symmetry-owner-test
  # The installed witness refuses a fixed-B native HOME outside its isolated owner witness root.
  B_HOME="$OWNER_TEST_ROOT/fixed-b-home"
  SYNTHETIC_GOAL_CLEANUP_ROOT=$OWNER_TEST_ROOT/synthetic-goal-cleanup
  SYNTHETIC_GOAL_CLEANUP_SOURCE=$SYNTHETIC_GOAL_CLEANUP_ROOT/source
  SYNTHETIC_GOAL_CLEANUP_SEEDS=$SYNTHETIC_GOAL_CLEANUP_ROOT/seeds
  SYNTHETIC_GOAL_CLEANUP_CLONES=$SYNTHETIC_GOAL_CLEANUP_ROOT/clones
  PRODUCTION_ROOT=$OWNER_TEST_ROOT/production
  A_SOURCE=$PRODUCTION_ROOT/source
  B_CLONE_ROOT=$PRODUCTION_ROOT/clones
  SEED_ROOT=$PRODUCTION_ROOT/seeds
  STATE_ROOT=$PRODUCTION_ROOT/state
  DAEMON_SERVICE_STATE_DIR=/var/lib/symmetry-v2
  UNPROVISIONED_STATE_DIR=$STATE_ROOT/unprovisioned
  DAEMON_SERVICE_WORKSPACE_ROOT=$PRODUCTION_ROOT/daemon-service-clones
  PI_SHARE=$PRODUCTION_ROOT/pi-provider-share
  CLONE_TEST_ROOT=$OWNER_TEST_ROOT/clone-root
  CLONE_TEST_CLEANUP_SIBLING=$CLONE_TEST_ROOT/cleanup-sibling
  CLONE_TEST_CLEANUP_TARGET=$CLONE_TEST_ROOT/binding-cleanup-binding/run-cleanup-scratch/generation-1
  CLONE_TEST_CLEANUP_PARENT_DEATH_TARGET=$CLONE_TEST_ROOT/binding-cleanup-binding/run-cleanup-parent-death/generation-1
  CLONE_TEST_SEED_ROOT=$OWNER_TEST_ROOT/seed-root
  CLONE_TEST_SOURCE_ROOT=$OWNER_TEST_ROOT/source-root
  CLONE_TEST_B_HOME=$OWNER_TEST_ROOT/b-home
  CLONE_TEST_ACK_ROOT=$OWNER_TEST_ROOT/ack-root
  CLONE_TEST_MARKER_ROOT=$OWNER_TEST_ROOT/clone-marker-root
  CLONE_TEST_MARKER=$CLONE_TEST_MARKER_ROOT/hooks
  NATIVE_HOOK_MARKER_ROOT=$OWNER_TEST_ROOT/native-hook-markers
  OWNER_CONFIG_ROOT=$OWNER_TEST_ROOT/config
  OWNER_REQUEST_ROOT=$OWNER_TEST_ROOT/requests
  OWNER_CONTROL_RECEIPT_CONTEXT_ROOT=$OWNER_REQUEST_ROOT/control-provider-receipt-contexts
  OWNER_BARRIER_ROOT=$OWNER_TEST_ROOT/barriers
  OWNER_STAGE_REPLAY_ROOT=$OWNER_TEST_ROOT/stage-replay
  OWNER_ACK_LOSS_ROOT=$OWNER_TEST_ROOT/ack-loss
  OWNER_NEGATIVE_ROOT=$OWNER_TEST_ROOT/negative-root
  OWNER_UNPROVISIONED_ROOT=$OWNER_TEST_ROOT/unprovisioned
  OWNER_ALTERNATE_CGROUP_MOUNT=$OWNER_TEST_ROOT/alternate_mount_cgroup
  OWNER_HELPER_EXIT_CASE=helper_exit_after_release_before_register
  OWNER_HELPER_EXIT_WORK_ITEM=stage_replay_helper_exit_after_release_before_native_register
  OWNER_HELPER_EXIT_ROOT=$OWNER_BARRIER_ROOT/helper-exit-after-release-before-register
  OWNER_HELPER_EXIT_MARKER=$NATIVE_HOOK_MARKER_ROOT/helper-exit-after-release-before-register
  OWNER_PID_REUSE_ROOT=$OWNER_TEST_ROOT/pid-reuse
  OWNER_PID_REUSE_HELPER=/usr/libexec/symmetry-test/literal-pid-reuse-helper
  OWNER_CONTROL_RECEIPT_ROOT=$A_HOME/ci-fixture/control-receipts
  PID_REUSE_WATCHER_UNIT=symmetry-ci-pid-reuse-watcher.service
  READBACK_READER=/usr/libexec/symmetry-test/linux-v2-readback-reader
  READBACK_CHANNEL=/run/symmetry-readback
  READBACK_READER_UNIT=symmetry-ci-readback-reader.service
  READBACK_LEAF_ROOT=/sys/fs/cgroup/system.slice/symmetry-owner.service/manager
  OWNER_STAGE_REPLAY_HOLDS=(
    reservation_durable create_started leaf_bound helper_bound launcher_bound gate_bound
    handoff_prepared handoff_committed lease_armed checkout_ready native_release
    stop_receipt_durable leaf_removed journal_cleared
  )
  OWNER_ACK_LOSS_STAGES=(
    helper_bound launcher_bound gate_bound handoff_prepared handoff_committed lease_armed
    checkout_ready stop_receipt_durable native_release journal_cleared
  )
  # Stop(ctx) has no caller-selected PID or target: production derives the exact
  # subject from the authenticated prepared gate, RunKey, pidfd, and leaf. A
  # wrong-live-target Stop case is therefore structurally inapplicable; adding a
  # test-only target selector would widen the production authority surface.
  OWNER_NEGATIVE_CASES=(
    stale_journal_run_key stale_journal_fence stale_journal_subject receipt_persist_failure
    stale_leaf alternate_mount migration literal_pid_reuse
    helper_stop_response_loss helper_ack_response_loss helper_launcher_response_loss
    helper_exit_after_release_before_register
  )
  OWNER_HOSTILE_MARKER_DIRS=(hostile-marker-symlink hostile-marker-fifo hostile-marker-oversized)
  OWNER_STATE_DIRS=(
    "$DAEMON_SERVICE_STATE_DIR"
    "$UNPROVISIONED_STATE_DIR"
  )
  OWNER_TEST_LEAF=

  python3 "$repo/scripts/ci/linux_v2_acceptance_helpers.py" verify-state-dir "$DAEMON_SERVICE_STATE_DIR"
}

provision_guest_users_and_store_layout() {
  sudo install -o root -g root -m 0555 "$build_stage/symmetry-ci-literal-pid-reuse-helper" \
    "$rootfs$OWNER_PID_REUSE_HELPER"
  sudo install -o root -g root -m 0555 "$build_stage/symmetry-ci-linux-v2-readback-reader" \
    "$rootfs$READBACK_READER"
  local trusted_helper_path
  for trusted_helper_path in /usr /usr/libexec /usr/libexec/symmetry-test; do
    [[ "$(sudo stat -c '%u:%g:%a' "$rootfs$trusted_helper_path")" == '0:0:755' ]] ||
      fail "literal PID-reuse helper parent must be root-owned non-writable mode 0755: $trusted_helper_path"
  done
  [[ "$(sudo stat -c '%u:%g:%a:%h' "$rootfs$OWNER_PID_REUSE_HELPER")" == '0:0:555:1' ]] ||
    fail 'literal PID-reuse helper must be a singly-linked root-owned mode-0555 executable outside A-writable data'
  [[ "$(sudo stat -c '%u:%g:%a:%h' "$rootfs$READBACK_READER")" == '0:0:555:1' ]] ||
    fail 'root readback reader must be a singly-linked root-owned mode-0555 executable outside A-writable data'
  [[ "$(sudo stat -c '%u:%g:%a' "$rootfs$OWNER_PID_REUSE_ROOT")" == "0:$A_GID:2730" ]] ||
    fail 'literal PID-reuse exchange directory must be root:A mode 02730'
  sudo chroot "$rootfs" /usr/sbin/useradd --uid "$A_UID" --user-group --create-home --home-dir "$A_HOME" --shell /bin/bash "$A_USER"
  sudo chroot "$rootfs" /usr/sbin/useradd --uid "$B_UID" --user-group --create-home --home-dir "$B_HOME" --shell /bin/bash "$B_USER"
  [[ "$(sudo chroot "$rootfs" /usr/bin/id -u "$A_USER")" == "$A_UID" ]] || fail 'the native owner account did not receive its fixed A UID'
  [[ "$(sudo chroot "$rootfs" /usr/bin/id -g "$A_USER")" == "$A_GID" ]] || fail 'the native owner account did not receive its dedicated A primary group'
  [[ "$(sudo chroot "$rootfs" /usr/bin/id -G "$A_USER")" == "$A_GID" ]] || fail 'A must have no supplementary groups beyond its dedicated primary group'
  [[ "$(sudo chroot "$rootfs" /usr/bin/id -u "$B_USER")" == "$B_UID" ]] || fail 'the native execution account did not receive its fixed B UID'
  [[ "$(sudo chroot "$rootfs" /usr/bin/id -g "$B_USER")" == "$B_GID" ]] || fail 'the native execution account did not receive its dedicated B primary group'
  [[ "$(sudo chroot "$rootfs" /usr/bin/id -G "$B_USER")" == "$B_GID" ]] || fail 'B must have no supplementary groups beyond its dedicated primary group'
  sudo chmod 0700 "$rootfs$A_HOME" "$rootfs$B_HOME"
  # install -d applies -o/-g/-m to each named directory only; the implicit .cache parent is left
  # root-owned on this runner, so name .cache itself and fence all three A XDG cache directories.
  sudo install -d -o "$A_UID" -g "$A_GID" -m 0700 \
    "$rootfs$A_HOME/ci-fixture" "$rootfs$A_HOME/.cache" \
    "$rootfs$A_HOME/.cache/go-build" "$rootfs$A_HOME/.cache/tmp" \
    "$rootfs$A_HOME/ci-source" "$rootfs$A_HOME/.ci-go" \
    "$rootfs$A_HOME/.ci-gomod" "$rootfs$A_SOURCE" "$rootfs$STATE_ROOT" \
    "$rootfs$DAEMON_SERVICE_STATE_DIR" \
    "$rootfs$SEED_ROOT"
  local state_dir
  for state_dir in "${OWNER_STATE_DIRS[@]}"; do
    # The production drain verifier is read-only; provision its complete Store layout before invoking the installer.
    sudo install -d -o "$A_UID" -g "$A_GID" -m 0700 "$rootfs$state_dir"
    sudo install -d -o "$A_UID" -g "$A_GID" -m 0700 "$rootfs$state_dir/runs"
    sudo install -o "$A_UID" -g "$A_GID" -m 0600 /dev/null "$rootfs$state_dir/.symmetry-daemon.lock"
    [[ "$(sudo stat -c '%u:%g:%a' "$rootfs$state_dir")" == "$A_UID:$A_GID:700" ]] ||
      fail "private Store StateDir must be A-owned mode 0700: $state_dir"
    [[ "$(sudo stat -c '%u:%g:%a' "$rootfs$state_dir/runs")" == "$A_UID:$A_GID:700" ]] ||
      fail "private Store runs directory must be A-owned mode 0700: $state_dir"
    if ! sudo test -f "$rootfs$state_dir/.symmetry-daemon.lock" ||
       ! sudo test ! -L "$rootfs$state_dir/.symmetry-daemon.lock" ||
       [[ "$(sudo stat -c '%u:%g:%a:%h' "$rootfs$state_dir/.symmetry-daemon.lock")" != "$A_UID:$A_GID:600:1" ]]; then
      fail "private Store lock must be a singly-linked A-owned mode-0600 file: $state_dir"
    fi
  done
  sudo install -d -o "$B_UID" -g "$B_GID" -m 0700 "$rootfs$B_CLONE_ROOT"
  sudo install -d -o "$B_UID" -g "$B_GID" -m 0700 "$rootfs$DAEMON_SERVICE_WORKSPACE_ROOT"
  sudo install -d -o "$A_UID" -g "$B_GID" -m 2750 "$rootfs$PI_SHARE"
  [[ "$(sudo stat -c '%u:%g:%a' "$rootfs/home")" == '0:0:755' ]] || fail 'the shared /home parent must remain root-owned and traversable'
  [[ "$(sudo stat -c '%u:%g:%a' "$rootfs$A_HOME")" == "$A_UID:$A_GID:700" ]] || fail 'A passwd HOME must remain A-owned mode 0700'
  local a_cache_directory
  for a_cache_directory in "$rootfs$A_HOME/.cache" "$rootfs$A_HOME/.cache/go-build" "$rootfs$A_HOME/.cache/tmp"; do
    [[ "$(sudo stat -c '%u:%g:%a' "$a_cache_directory")" == "$A_UID:$A_GID:700" ]] ||
      fail "A XDG cache directory must be A-owned mode 0700: $a_cache_directory"
  done
  [[ "$(sudo stat -c '%u:%g:%a' "$rootfs$B_HOME")" == "$B_UID:$B_GID:700" ]] || fail 'B passwd HOME must remain B-owned mode 0700'
  local b_passwd_home
  b_passwd_home=$(sudo awk -F: -v user="$B_USER" '$1 == user {print $6}' "$rootfs/etc/passwd")
  [[ "$b_passwd_home" == "$B_HOME" ]] || fail 'B passwd HOME must be the isolated owner witness root home'
  b_native_credential_directories=(
    "$B_HOME/.pi" "$B_HOME/.pi/agent" "$B_HOME/.config" "$B_HOME/.config/opencode" \
    "$B_HOME/.pi/agent/sessions" \
    "$B_HOME/.local" "$B_HOME/.local/share" "$B_HOME/.local/share/opencode"
  )
  b_native_credential_files=(
    "$B_HOME/.pi/agent/settings.json" "$B_HOME/.pi/agent/auth.json" \
    "$B_HOME/.pi/agent/models.json" \
    "$B_HOME/.config/opencode/opencode.json" "$B_HOME/.local/share/opencode/auth.json"
  )
  if [[ "$native_containment_kind" == codex ]]; then
    b_native_credential_directories=("$B_HOME/.codex")
    b_native_credential_files=("$B_HOME/.codex/auth.json")
  elif [[ "$native_containment_kind" == claude_code ]]; then
    b_native_credential_directories=("$B_HOME/.claude")
    b_native_credential_files=("$B_HOME/.claude/.credentials.json")
  fi
}

provision_guest_acls_markers_and_boot() {
  # The installed owner's native preflight requires the fixed-B XDG cache before any release.
  sudo install -d -o "$B_UID" -g "$B_GID" -m 0700 "$rootfs$B_HOME/hooks" \
    "$rootfs$B_HOME/.cache" \
    "${b_native_credential_directories[@]/#/$rootfs}"
  local private_directory
  for private_directory in "$B_HOME" "$B_HOME/hooks" "$B_HOME/.cache" "${b_native_credential_directories[@]}"; do
    [[ "$(sudo stat -c '%u:%g:%a' "$rootfs$private_directory")" == "$B_UID:$B_GID:700" ]] ||
      fail "B private HOME directory must be B-owned mode 0700 before A search ACLs: $private_directory"
  done
  # A may resolve known B credential paths for installation preflight, but cannot list or modify B's private directories.
  sudo setfacl -m "u:$A_UID:--x" "$rootfs$B_HOME" "${b_native_credential_directories[@]/#/$rootfs}"
  sudo setfacl -m "u:$A_UID:r-x,m::r-x,d:u:$A_UID:r-x,d:u:$B_UID:rwx,d:m::rwx" "$rootfs$B_CLONE_ROOT"
  sudo setfacl -m "u:$A_UID:r-x,m::r-x,d:u:$A_UID:r-x,d:u:$B_UID:rwx,d:m::rwx" \
    "$rootfs$DAEMON_SERVICE_WORKSPACE_ROOT"
  sudo setfacl -m "u:$B_UID:r-x,m::r-x,d:u:$B_UID:r-x,d:m::r-x" "$rootfs$SEED_ROOT"
  sudo install -d -o "$B_UID" -g "$B_GID" -m 0700 "$rootfs$CLONE_TEST_ROOT" "$rootfs$CLONE_TEST_B_HOME"
  sudo install -d -o "$B_UID" -g "$B_GID" -m 0700 \
    "$rootfs$CLONE_TEST_CLEANUP_SIBLING" \
    "$rootfs$CLONE_TEST_ROOT/binding-cleanup-binding" \
    "$rootfs$CLONE_TEST_ROOT/binding-cleanup-binding/run-cleanup-scratch" \
    "$rootfs$CLONE_TEST_CLEANUP_TARGET" \
    "$rootfs$CLONE_TEST_ROOT/binding-cleanup-binding/run-cleanup-parent-death" \
    "$rootfs$CLONE_TEST_CLEANUP_PARENT_DEATH_TARGET" \
    "$rootfs$CLONE_TEST_CLEANUP_TARGET/.git" \
    "$rootfs$CLONE_TEST_CLEANUP_TARGET/.git/objects" \
    "$rootfs$CLONE_TEST_CLEANUP_TARGET/.git/objects/pack" \
    "$rootfs$CLONE_TEST_CLEANUP_TARGET/nested" \
    "$rootfs$CLONE_TEST_CLEANUP_TARGET/nested/deep"
  sudo python3 "$repo/scripts/ci/linux_v2_acceptance_helpers.py" populate-cleanup-fixture \
    "$rootfs$CLONE_TEST_CLEANUP_SIBLING/keep" \
    "$rootfs$CLONE_TEST_CLEANUP_TARGET/.git/config" \
    "$rootfs$CLONE_TEST_CLEANUP_TARGET/.git/objects/pack/pack-test" \
    "$rootfs$CLONE_TEST_CLEANUP_TARGET/nested/deep/file" \
    "$rootfs$CLONE_TEST_CLEANUP_TARGET/outside-link" \
    "$rootfs$CLONE_TEST_CLEANUP_PARENT_DEATH_TARGET" \
    "$CLONE_TEST_CLEANUP_SIBLING/keep" "$B_UID" "$B_GID"
  local cleanup_directory
  for cleanup_directory in \
    "$CLONE_TEST_CLEANUP_SIBLING" \
    "$CLONE_TEST_ROOT/binding-cleanup-binding" \
    "$CLONE_TEST_ROOT/binding-cleanup-binding/run-cleanup-scratch" \
    "$CLONE_TEST_CLEANUP_TARGET" \
    "$CLONE_TEST_CLEANUP_TARGET/.git" \
    "$CLONE_TEST_CLEANUP_TARGET/.git/objects" \
    "$CLONE_TEST_CLEANUP_TARGET/.git/objects/pack" \
    "$CLONE_TEST_CLEANUP_TARGET/nested" \
    "$CLONE_TEST_CLEANUP_TARGET/nested/deep" \
    "$CLONE_TEST_ROOT/binding-cleanup-binding/run-cleanup-parent-death" \
    "$CLONE_TEST_CLEANUP_PARENT_DEATH_TARGET"; do
    [[ "$(sudo stat -c '%u:%g:%a' "$rootfs$cleanup_directory")" == "$B_UID:$B_GID:700" ]] ||
      fail "cleanup fixture directories must remain B-owned mode 0700: $cleanup_directory"
    sudo setfacl -m "u:$A_UID:r-x,m::r-x" "$rootfs$cleanup_directory"
  done
  [[ "$(sudo stat -c '%u:%g:%a:%h' "$rootfs$CLONE_TEST_CLEANUP_TARGET/.git/config")" == "$B_UID:$B_GID:644:1" ]] ||
    fail 'cleanup fixture .git/config must be a singly-linked B-owned read-only-to-A file'
  [[ "$(sudo stat -c '%u:%g:%a:%h' "$rootfs$CLONE_TEST_CLEANUP_SIBLING/keep")" == "$B_UID:$B_GID:644:1" ]] ||
    fail 'cleanup sibling marker must be a singly-linked B-owned readable file'
  sudo install -d -o "$A_UID" -g "$A_GID" -m 0700 \
    "$rootfs$CLONE_TEST_SEED_ROOT" "$rootfs$CLONE_TEST_SOURCE_ROOT" "$rootfs$CLONE_TEST_ACK_ROOT"
  sudo install -d -o "$A_UID" -g "$B_GID" -m 2770 \
    "$rootfs$CLONE_TEST_MARKER_ROOT" "$rootfs$NATIVE_HOOK_MARKER_ROOT" \
    "$rootfs$NATIVE_HOOK_MARKER_ROOT/pi" "$rootfs$NATIVE_HOOK_MARKER_ROOT/opencode" \
    "$rootfs$NATIVE_HOOK_MARKER_ROOT/release-marker" \
    "$rootfs$NATIVE_HOOK_MARKER_ROOT/pi-crash" "$rootfs$NATIVE_HOOK_MARKER_ROOT/pi-daemon-crash" \
    "$rootfs$NATIVE_HOOK_MARKER_ROOT/literal-pid-reuse" \
    "$rootfs$OWNER_HELPER_EXIT_MARKER" \
    "$rootfs$NATIVE_HOOK_MARKER_ROOT/helper-stop-response-loss" \
    "$rootfs$NATIVE_HOOK_MARKER_ROOT/helper-ack-response-loss" \
    "$rootfs$NATIVE_HOOK_MARKER_ROOT/helper-launcher-response-loss" \
    "$rootfs$NATIVE_HOOK_MARKER_ROOT/codex-containment" \
    "$rootfs$NATIVE_HOOK_MARKER_ROOT/claude-containment" \
    "$rootfs$NATIVE_HOOK_MARKER_ROOT/stage-replay-native-release-codex" \
    "$rootfs$NATIVE_HOOK_MARKER_ROOT/stage-replay-native-release-claude"
  local hold_after ack_loss_stage marker_case negative_case receipt_case barrier_case kind negative_bundle
  for hold_after in "${OWNER_STAGE_REPLAY_HOLDS[@]}"; do
    sudo install -d -o "$A_UID" -g "$B_GID" -m 2770 \
      "$rootfs$NATIVE_HOOK_MARKER_ROOT/stage-replay-$hold_after"
  done
  for ack_loss_stage in "${OWNER_ACK_LOSS_STAGES[@]}"; do
    sudo install -d -o "$A_UID" -g "$B_GID" -m 2770 \
      "$rootfs$NATIVE_HOOK_MARKER_ROOT/ack-loss-$ack_loss_stage"
  done
  for marker_case in "${OWNER_HOSTILE_MARKER_DIRS[@]}"; do
    sudo install -d -o "$A_UID" -g "$B_GID" -m 2770 \
      "$rootfs$NATIVE_HOOK_MARKER_ROOT/$marker_case"
  done
  for negative_case in stale_journal_run_key stale_journal_fence stale_journal_subject; do
    sudo install -d -o "$A_UID" -g "$B_GID" -m 2770 \
      "$rootfs$NATIVE_HOOK_MARKER_ROOT/negative-$negative_case-setup" \
      "$rootfs$NATIVE_HOOK_MARKER_ROOT/negative-$negative_case-stale"
  done
  sudo install -d -o "$A_UID" -g "$B_GID" -m 2770 \
    "$rootfs$NATIVE_HOOK_MARKER_ROOT/receipt-persist-failure"
  sudo install -d -o "$A_UID" -g "$B_GID" -m 2770 \
    "$rootfs$NATIVE_HOOK_MARKER_ROOT/stale-leaf" "$rootfs$NATIVE_HOOK_MARKER_ROOT/alternate-mount"
  sudo install -d -o "$A_UID" -g "$B_GID" -m 2770 "$rootfs$NATIVE_HOOK_MARKER_ROOT/migration"
  sudo install -d -o "$A_UID" -g "$B_GID" -m 2770 "$rootfs$NATIVE_HOOK_MARKER_ROOT/unprovisioned"
  sudo install -d -o root -g "$A_GID" -m 0750 "$rootfs$OWNER_CONFIG_ROOT" "$rootfs$OWNER_REQUEST_ROOT" \
    "$rootfs$OWNER_CONTROL_RECEIPT_CONTEXT_ROOT"
  sudo install -d -o "$A_UID" -g "$A_GID" -m 0700 "$rootfs$OWNER_CONTROL_RECEIPT_ROOT"
  for receipt_case in pi_provider_action helper_sigkill_detached_child daemon_sigkill_helper_survives_detached_child; do
    sudo install -d -o root -g "$A_GID" -m 0750 \
      "$rootfs$OWNER_CONTROL_RECEIPT_CONTEXT_ROOT/$receipt_case"
  done
  sudo install -d -o "$A_UID" -g "$A_GID" -m 0700 "$rootfs$OWNER_BARRIER_ROOT"
  for barrier_case in pi_provider_action opencode_native_health helper_sigkill_detached_child daemon_sigkill_helper_survives_detached_child wsl2_denial; do
    sudo install -d -o "$A_UID" -g "$A_GID" -m 0700 "$rootfs$OWNER_BARRIER_ROOT/$barrier_case"
  done
  for barrier_case in codex_containment claude_containment; do
    sudo install -d -o "$A_UID" -g "$A_GID" -m 0700 "$rootfs$OWNER_BARRIER_ROOT/$barrier_case"
  done
  sudo install -d -o "$A_UID" -g "$A_GID" -m 0700 "$rootfs$OWNER_BARRIER_ROOT/stage-replay"
  sudo install -d -o root -g "$A_GID" -m 0750 "$rootfs$OWNER_STAGE_REPLAY_ROOT"
  sudo install -d -o root -g "$A_GID" -m 0750 "$rootfs$OWNER_ACK_LOSS_ROOT"
  sudo install -d -o root -g "$A_GID" -m 0750 "$rootfs$OWNER_NEGATIVE_ROOT"
  sudo install -d -o root -g "$A_GID" -m 0750 "$rootfs$OWNER_UNPROVISIONED_ROOT"
  sudo install -d -o root -g "$A_GID" -m 0750 "$rootfs$OWNER_ALTERNATE_CGROUP_MOUNT"
  sudo install -d -o "$A_UID" -g "$A_GID" -m 0700 "$rootfs$OWNER_BARRIER_ROOT/negative-root"
  sudo install -d -o "$A_UID" -g "$A_GID" -m 0700 \
    "$rootfs$OWNER_BARRIER_ROOT/negative-root/stale_journal_run_key/setup-legacy" \
    "$rootfs$OWNER_BARRIER_ROOT/negative-root/stale_journal_run_key/stale-legacy"
  sudo install -d -o "$A_UID" -g "$A_GID" -m 0700 \
    "$rootfs$OWNER_BARRIER_ROOT/unprovisioned" \
    "$rootfs$OWNER_BARRIER_ROOT/unprovisioned/request"
  for hold_after in "${OWNER_STAGE_REPLAY_HOLDS[@]}"; do
    sudo install -d -o "$A_UID" -g "$A_GID" -m 0700 "$rootfs$OWNER_BARRIER_ROOT/stage-replay/$hold_after"
    sudo install -d -o root -g "$A_GID" -m 0750 "$rootfs$OWNER_STAGE_REPLAY_ROOT/$hold_after"
    [[ "$(sudo stat -c '%u:%g:%a' "$rootfs$OWNER_BARRIER_ROOT/stage-replay/$hold_after")" == "$A_UID:$A_GID:700" ]] ||
      fail "stage replay barrier must be A-owned mode 0700: $hold_after"
    [[ "$(sudo stat -c '%u:%g:%a' "$rootfs$OWNER_STAGE_REPLAY_ROOT/$hold_after")" == "0:$A_GID:750" ]] ||
      fail "stage replay bundle directory must be root:A mode 0750: $hold_after"
  done
  for kind in codex claude; do
    sudo install -d -o "$A_UID" -g "$A_GID" -m 0700 "$rootfs$OWNER_BARRIER_ROOT/stage-replay/native_release_$kind"
    sudo install -d -o root -g "$A_GID" -m 0750 "$rootfs$OWNER_STAGE_REPLAY_ROOT/native_release_$kind"
    [[ "$(sudo stat -c '%u:%g:%a' "$rootfs$OWNER_BARRIER_ROOT/stage-replay/native_release_$kind")" == "$A_UID:$A_GID:700" ]] ||
      fail "stage replay barrier must be A-owned mode 0700: native_release_$kind"
    [[ "$(sudo stat -c '%u:%g:%a' "$rootfs$OWNER_STAGE_REPLAY_ROOT/native_release_$kind")" == "0:$A_GID:750" ]] ||
      fail "stage replay bundle directory must be root:A mode 0750: native_release_$kind"
  done
  for ack_loss_stage in "${OWNER_ACK_LOSS_STAGES[@]}"; do
    sudo install -d -o root -g "$A_GID" -m 0750 \
      "$rootfs$OWNER_ACK_LOSS_ROOT/$ack_loss_stage"
    sudo install -d -o "$A_UID" -g "$A_GID" -m 0700 \
      "$rootfs$OWNER_BARRIER_ROOT/stage-replay/$ack_loss_stage"
    [[ "$(sudo stat -c '%u:%g:%a' "$rootfs$OWNER_ACK_LOSS_ROOT/$ack_loss_stage")" == "0:$A_GID:750" ]] ||
      fail "ack-loss bundle directory must be root:A mode 0750: $ack_loss_stage"
  done
  for negative_case in "${OWNER_NEGATIVE_CASES[@]}"; do
    negative_bundle="$OWNER_NEGATIVE_ROOT/$negative_case"
    sudo install -d -o root -g "$A_GID" -m 0750 "$rootfs$negative_bundle"
    if [[ "$negative_case" == "$OWNER_HELPER_EXIT_CASE" ]]; then
      sudo install -d -o "$A_UID" -g "$A_GID" -m 0700 "$rootfs$OWNER_HELPER_EXIT_ROOT"
    else
      sudo install -d -o "$A_UID" -g "$A_GID" -m 0700 "$rootfs$OWNER_BARRIER_ROOT/negative-root/$negative_case"
    fi
    [[ "$(sudo stat -c '%u:%g:%a' "$rootfs$negative_bundle")" == "0:$A_GID:750" ]] ||
      fail "negative witness bundle must be root:A mode 0750: $negative_case"
    if [[ "$negative_case" == "$OWNER_HELPER_EXIT_CASE" ]]; then
      :
    elif [[ "$negative_case" == migration || "$negative_case" == receipt_persist_failure ||
          "$negative_case" == stale_leaf || "$negative_case" == alternate_mount ]]; then
      sudo install -d -o "$A_UID" -g "$A_GID" -m 0700 "$rootfs$OWNER_BARRIER_ROOT/negative-root/$negative_case/request"
    else
      sudo install -d -o "$A_UID" -g "$A_GID" -m 0700 \
        "$rootfs$OWNER_BARRIER_ROOT/negative-root/$negative_case/setup" \
        "$rootfs$OWNER_BARRIER_ROOT/negative-root/$negative_case/stale"
    fi
  done
  [[ "$(sudo stat -c '%u:%g:%a' "$rootfs$OWNER_NEGATIVE_ROOT")" == "0:$A_GID:750" ]] ||
    fail 'negative witness bundle root must be root:A mode 0750'
  [[ "$(sudo stat -c '%u:%g:%a' "$rootfs$OWNER_STAGE_REPLAY_ROOT")" == "0:$A_GID:750" ]] ||
    fail 'stage replay bundle root must be root:A mode 0750'
  sudo install -d -o "$B_UID" -g "$B_GID" -m 0700 \
    "$rootfs$CLONE_TEST_B_HOME/hooks"
  sudo setfacl -m "u:$A_UID:r-x,m::r-x,d:u:$A_UID:r-x,d:u:$B_UID:rwx,d:m::rwx" "$rootfs$CLONE_TEST_ROOT"
  sudo setfacl -m "u:$B_UID:r-x,m::r-x,d:u:$B_UID:r-x,d:m::r-x" \
    "$rootfs$CLONE_TEST_SEED_ROOT" "$rootfs$CLONE_TEST_ACK_ROOT"
  sudo setfacl -m "u:$A_UID:--x" "$rootfs$CLONE_TEST_B_HOME"
  sudo setfacl -m "u:$A_UID:r-x,m::rwx" "$rootfs$CLONE_TEST_MARKER_ROOT" \
    "$rootfs$NATIVE_HOOK_MARKER_ROOT" "$rootfs$NATIVE_HOOK_MARKER_ROOT/pi" \
    "$rootfs$NATIVE_HOOK_MARKER_ROOT/release-marker" \
    "$rootfs$NATIVE_HOOK_MARKER_ROOT/opencode" "$rootfs$NATIVE_HOOK_MARKER_ROOT/pi-crash" \
    "$rootfs$NATIVE_HOOK_MARKER_ROOT/pi-daemon-crash" \
    "$rootfs$NATIVE_HOOK_MARKER_ROOT/literal-pid-reuse" \
    "$rootfs$OWNER_HELPER_EXIT_MARKER" \
    "$rootfs$NATIVE_HOOK_MARKER_ROOT/helper-stop-response-loss" \
    "$rootfs$NATIVE_HOOK_MARKER_ROOT/helper-ack-response-loss" \
    "$rootfs$NATIVE_HOOK_MARKER_ROOT/helper-launcher-response-loss" \
    "$rootfs$NATIVE_HOOK_MARKER_ROOT/codex-containment" \
    "$rootfs$NATIVE_HOOK_MARKER_ROOT/claude-containment" \
    "$rootfs$NATIVE_HOOK_MARKER_ROOT/stage-replay-native-release-codex" \
    "$rootfs$NATIVE_HOOK_MARKER_ROOT/stage-replay-native-release-claude"
  for hold_after in "${OWNER_STAGE_REPLAY_HOLDS[@]}"; do
    sudo setfacl -m "u:$A_UID:r-x,m::rwx" \
      "$rootfs$NATIVE_HOOK_MARKER_ROOT/stage-replay-$hold_after"
  done
  for ack_loss_stage in "${OWNER_ACK_LOSS_STAGES[@]}"; do
    sudo setfacl -m "u:$A_UID:r-x,m::rwx" \
      "$rootfs$NATIVE_HOOK_MARKER_ROOT/ack-loss-$ack_loss_stage"
  done
  for marker_case in "${OWNER_HOSTILE_MARKER_DIRS[@]}"; do
    sudo setfacl -m "u:$A_UID:r-x,m::rwx" \
      "$rootfs$NATIVE_HOOK_MARKER_ROOT/$marker_case"
  done
  for negative_case in stale_journal_run_key stale_journal_fence stale_journal_subject; do
    sudo setfacl -m "u:$A_UID:r-x,m::rwx" \
      "$rootfs$NATIVE_HOOK_MARKER_ROOT/negative-$negative_case-setup" \
      "$rootfs$NATIVE_HOOK_MARKER_ROOT/negative-$negative_case-stale"
  done
  sudo setfacl -m "u:$A_UID:r-x,m::rwx" "$rootfs$NATIVE_HOOK_MARKER_ROOT/migration"
  sudo setfacl -m "u:$A_UID:r-x,m::rwx" "$rootfs$NATIVE_HOOK_MARKER_ROOT/receipt-persist-failure"
  sudo setfacl -m "u:$A_UID:r-x,m::rwx" \
    "$rootfs$NATIVE_HOOK_MARKER_ROOT/stale-leaf" "$rootfs$NATIVE_HOOK_MARKER_ROOT/alternate-mount"

  cat > "$fixture_root/native.gitconfig" <<EOF
[core]
 hooksPath = $B_HOME/hooks
[user]
 name = Symmetry B clone fixture
 email = b-clone@example.invalid
EOF
  cat > "$fixture_root/clone.gitconfig" <<EOF
[core]
 hooksPath = $CLONE_TEST_B_HOME/hooks
[user]
 name = Symmetry B clone fixture
 email = b-clone@example.invalid
EOF
  cat > "$fixture_root/a.gitconfig" <<EOF
[safe]
 directory = $A_HOME/ci-source
EOF
  cat > "$fixture_root/native-hook" <<'SH'
#!/bin/sh
set -eu
hook_name=${0##*/}
marker_root=${SYMMETRY_LINUX_V2_NATIVE_HOOK_MARKER_ROOT:?}
umask 022
printf '%s\n' "$hook_name" > "$marker_root/$hook_name"
if [ "$hook_name" = post-commit ]; then
  child_pid=$(/usr/bin/python3 -c 'import os; fd = os.open("/dev/null", os.O_RDWR); pid = os.fork(); (os.setsid(), os.dup2(fd, 0), os.dup2(fd, 1), os.dup2(fd, 2), os.execv("/usr/bin/sleep", ["sleep", "120"])) if pid == 0 else print(pid)')
  printf '%s\n' "$child_pid" > "$marker_root/post-commit-child.pid"
  attempts=0
  while [ ! -e "$marker_root/post-commit-child.release" ]; do
    attempts=$((attempts + 1))
    [ "$attempts" -lt 20 ] || exit 1
    /usr/bin/sleep 1
  done
fi
SH
  cat > "$fixture_root/clone-hook" <<'SH'
#!/bin/sh
set -eu
hook_name=${0##*/}
marker=${SYMMETRY_LINUX_CLONE_TEST_MARKER:?}
umask 022
printf '%s\n' "$hook_name" >> "$marker"
SH
  chmod 0755 "$fixture_root/native-hook" "$fixture_root/clone-hook"
  sudo install -o "$A_UID" -g "$A_GID" -m 0600 "$fixture_root/a.gitconfig" "$rootfs$A_HOME/.gitconfig"
  sudo install -o "$B_UID" -g "$B_GID" -m 0600 "$fixture_root/native.gitconfig" "$rootfs$B_HOME/.gitconfig"
  sudo install -o "$B_UID" -g "$B_GID" -m 0600 "$fixture_root/clone.gitconfig" "$rootfs$CLONE_TEST_B_HOME/.gitconfig"
  local hook
  for hook in post-checkout post-commit; do
    sudo install -o "$B_UID" -g "$B_GID" -m 0755 "$fixture_root/native-hook" "$rootfs$B_HOME/hooks/$hook"
    sudo install -o "$B_UID" -g "$B_GID" -m 0755 "$fixture_root/clone-hook" "$rootfs$CLONE_TEST_B_HOME/hooks/$hook"
  done

  machine="symmetry-ci-v2-${GITHUB_RUN_ID:-local}-${GITHUB_RUN_ATTEMPT:-1}-$fixture_identity_suffix"
  systemd_unit="$machine.service"
  GOROOT=$(go env GOROOT)
  GOMODCACHE=$(go env GOMODCACHE)
  [[ -d "$GOROOT" && -d "$GOMODCACHE" ]] || fail 'Go toolchain and module cache are required inside the A-only source mount'

  # The detached transient service has no interactive stdin; keep console output without forwarding EOF as a guest shutdown.
  guest_unit_attempted=1
  # The guest root must load the policy interface the installed preflight verifies; the default
  # capability and bounding sets omit CAP_MAC_ADMIN, the load's only missing capability.
  sudo systemd-run --system --quiet --unit="$machine" \
    --property=Delegate=yes --property=KillMode=mixed --property=TimeoutStopSec=90s \
    /usr/bin/systemd-nspawn --quiet --settings=no --private-users=off --machine="$machine" \
    --directory="$rootfs" --boot --keep-unit --register=yes --console=read-only --capability=CAP_MAC_ADMIN \
    --bind-ro="$repo:$A_HOME/ci-source" \
    --bind-ro="$GOROOT:$A_HOME/.ci-go" \
    --bind-ro="$GOMODCACHE:$A_HOME/.ci-gomod"
  pin_guest_cgroup_while_active || fail 'could not pin the live disposable guest unit cgroup identity'
}

machine_run() {
  machine_run_count=$((machine_run_count + 1))
  # A command substitution runs this in a subshell: its increment dies there, so the counter alone
  # would repeat a name; the subshell's own BASHPID keeps every call form's unit unique.
  local unit="${machine}-step-${machine_run_count}-${BASHPID}"
  sudo systemd-run --machine="$machine" --quiet --wait --pipe --collect \
    --unit="$unit" -- "$@"
}

machine_run_as() {
  local user=$1
  local group=$2
  shift 2
  local passwd_log="$fixture_root/machine-run-as-passwd.log"
  machine_run /usr/bin/getent passwd "$user" >"$passwd_log" 2>&1 ||
    fail "read the guest passwd home directory for $user"
  local home
  home=$(cut -d: -f6 <"$passwd_log")
  [[ -n "$home" && "$home" == /* ]] || fail "the guest passwd entry for $user must name an absolute home"
  machine_run_count=$((machine_run_count + 1))
  # A pipeline runs this in a subshell and loses the increment there, so the suffix keeps the name unique.
  local unit="${machine}-step-${machine_run_count}-${BASHPID}"
  sudo systemd-run --machine="$machine" --quiet --wait --pipe --collect \
    --unit="$unit" --uid="$user" --gid="$group" \
    --setenv="HOME=$home" --setenv='PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin' \
    -- "$@"
}

wait_for_guest_and_clone_source() {
  local machine_ready=0 private_directory
  for _ in {1..90}; do
    if sudo systemd-run --machine="$machine" --quiet --wait --pipe --collect \
      --unit="${machine}-ready" /usr/bin/test -d /run/systemd/system >/dev/null 2>&1; then
      machine_ready=1
      break
    fi
    sleep 1
  done
  (( machine_ready == 1 )) || fail 'the disposable systemd guest did not boot under its delegated transient host unit'
  machine_run /usr/bin/test -f /sys/fs/cgroup/cgroup.controllers
  machine_run /usr/bin/id -u "$A_USER"
  machine_run /usr/bin/id -u "$B_USER"
  machine_run /usr/bin/id -G "$A_USER"
  machine_run /usr/bin/id -G "$B_USER"
  for private_directory in "$B_HOME" "${b_native_credential_directories[@]}"; do
    # /usr/bin/test is the uutils coreutils build on this image and evaluates mode bits only,
    # ignoring POSIX ACLs; the bash builtin test queries the kernel through faccessat2.
    machine_run_as "$A_USER" "$A_USER" /usr/bin/bash -c 'test -x "$1"' bash "$private_directory"
    if machine_run_as "$A_USER" "$A_USER" /usr/bin/bash -c 'test -r "$1"' bash "$private_directory"; then
      fail "A unexpectedly listed B-private native configuration directory: $private_directory"
    fi
    if machine_run_as "$A_USER" "$A_USER" /usr/bin/bash -c 'test -w "$1"' bash "$private_directory"; then
      fail "A unexpectedly modified B-private native configuration directory: $private_directory"
    fi
  done

  printf 'Preparing the A-owned source repository and B-only native credentials.\n'
  # The staged native tools are executed by A, so their traversability is proven from A's side.
  machine_run_as "$A_USER" "$A_USER" /usr/bin/bash -c 'test -x "$1"' bash /usr/local/lib/symmetry-pi/pi ||
    fail 'staged pi executable must be executable by A inside the guest'
  machine_run_as "$A_USER" "$A_USER" /usr/bin/bash -c 'test -r "$1"' bash /usr/local/lib/symmetry-pi/package.json ||
    fail 'staged pi package.json must be readable by A inside the guest'
  machine_run_as "$A_USER" "$A_USER" /usr/bin/bash -c 'test -x "$1"' bash /usr/local/bin/opencode ||
    fail 'staged opencode executable must be executable by A inside the guest'
  # The read-only runner-owned source mount cannot be chowned for A, and git's ownership guard also
  # inspects its .git, so allow any directory for this one read-only clone.
  machine_run_as "$A_USER" "$A_USER" /usr/bin/git -c 'safe.directory=*' \
    clone --no-hardlinks --no-checkout "$A_HOME/ci-source" "$A_SOURCE"
  machine_run_as "$A_USER" "$A_USER" /usr/bin/git -C "$A_SOURCE" checkout --quiet -B main "$GITHUB_SHA"
  machine_run_as "$A_USER" "$A_USER" /usr/bin/chmod -R go-rwx "$A_SOURCE"
  if [[ "$fixture_case_set" == synthetic_goal_cleanup ]]; then
    machine_run_as "$A_USER" "$A_USER" /usr/bin/git clone --no-hardlinks --no-checkout \
      "$A_SOURCE" "$SYNTHETIC_GOAL_CLEANUP_SOURCE"
    machine_run_as "$A_USER" "$A_USER" /usr/bin/git -C "$SYNTHETIC_GOAL_CLEANUP_SOURCE" \
      checkout --quiet -B main "$GITHUB_SHA"
    machine_run_as "$A_USER" "$A_USER" /usr/bin/chmod -R go-rwx "$SYNTHETIC_GOAL_CLEANUP_SOURCE"
    machine_run_as "$A_USER" "$A_USER" /usr/bin/chmod 0750 "$SYNTHETIC_GOAL_CLEANUP_SOURCE"
  fi

  printf '%s\n' "$source_subject_json" > "$fixture_root/source-subject.json"
  [[ "$source_commit" == "$GITHUB_SHA" ]] || fail 'A-owned source checkout differs from the exact CI subject revision'
}
