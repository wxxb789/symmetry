#!/bin/sh
# Sourced by scripts/install-linux-owner.sh: artifact staging, ELF and unit-template
# validation, atomic no-clobber publication, systemd state guards, and legacy drain probes.

check_root_directory() {
  directory=$1
  metadata=$(/usr/bin/stat -c '%u %g %a' "$directory") || fail "cannot inspect $directory"
  # shellcheck disable=SC2086
  set -- $metadata
  [ "$#" -eq 3 ] && [ "$1" -eq 0 ] && [ "$2" -eq 0 ] || fail "$directory must be root-owned"
  permissions=$(printf '%d' "0$3") || fail "cannot parse permissions for $directory"
  [ $((permissions & 18)) -eq 0 ] || fail "$directory is group/world writable"
}

sha256_file() {
  line=$(/usr/bin/sha256sum "$1") || fail "cannot hash $1"
  printf '%s\n' "${line%% *}"
}

sha256_stream() {
  line=$(/usr/bin/sha256sum) || fail 'cannot hash the standard input'
  printf '%s\n' "${line%% *}"
}

check_private_stage() {
  [ ! -L /root ] || fail '/root must not be a symlink'
  check_root_directory /
  check_root_directory /root
  [ -d "$ROOT_STAGE" ] && [ ! -L "$ROOT_STAGE" ] || fail "private root staging directory $ROOT_STAGE must pre-exist"
  metadata=$(/usr/bin/stat -c '%u %g %a' "$ROOT_STAGE") || fail 'cannot inspect private artifact staging directory'
  # shellcheck disable=SC2086
  set -- $metadata
  [ "$#" -eq 3 ] && [ "$1" -eq 0 ] && [ "$2" -eq 0 ] && [ "$3" = 700 ] || fail 'artifact staging directory must be root:root mode 0700'
  mountpoint=$(/usr/bin/findmnt -n -o TARGET --target "$ROOT_STAGE") || fail 'cannot verify artifact staging mount'
  [ "$mountpoint" = / ] || fail 'artifact staging must be on the root filesystem, not a mount or bind-mount redirection'
}

check_expected_stage_name() {
  artifact=$1
  expected=$2
  label=$3
  case "$artifact" in "$ROOT_STAGE"/*) ;; *) fail "$label must be directly staged under $ROOT_STAGE";; esac
  case "${artifact#"$ROOT_STAGE"/}" in */*|'') fail "$label must be a direct staging-directory file";; esac
  [ "${artifact##*/}" = "$expected" ] || fail "$label must use the fixed staged name $expected"
}

check_source_artifact() {
  artifact=$1
  label=$2
  case "$artifact" in "$ROOT_STAGE"/*) ;; *) fail "$label must be directly staged under $ROOT_STAGE";; esac
  case "${artifact#"$ROOT_STAGE"/}" in */*|'') fail "$label must be a direct staging-directory file";; esac
  [ -f "$artifact" ] && [ -x "$artifact" ] && [ ! -L "$artifact" ] || fail "$label must be a regular executable file, not a symlink"
  metadata=$(/usr/bin/stat -c '%u %g %a %h' "$artifact") || fail "cannot inspect staged $label"
  # shellcheck disable=SC2086
  set -- $metadata
  [ "$#" -eq 4 ] && [ "$1" -eq 0 ] && [ "$2" -eq 0 ] && [ "$4" -eq 1 ] || fail "$label must be root-owned, singly-linked, and private from A/B"
  permissions=$(printf '%d' "0$3") || fail "cannot parse staged $label permissions"
  [ $((permissions & 18)) -eq 0 ] || fail "$label source is group/world writable"
  [ $((permissions & 3072)) -eq 0 ] || fail "$label staging file must not carry set-ID bits"
  mountpoint=$(/usr/bin/findmnt -n -o TARGET --target "$artifact") || fail "cannot verify staged $label mount"
  [ "$mountpoint" = / ] || fail "$label source crosses a mount/bind-mount boundary"
  printf '%s\n' "$metadata"
}

check_static_elf() {
  artifact=$1
  label=$2
  identity_before=$(check_source_artifact "$artifact" "$label") || fail "$label source is not trusted"
  sha_before=$(sha256_file "$artifact")
  header=$(/usr/bin/readelf -h "$artifact") || fail "$label is not a readable ELF executable"
  case "$header" in *'Class:'*'ELF64'*) ;; *) fail "$label is not ELF64";; esac
  case "$header" in *'Machine:'*"$ELF_MACHINE"*) ;; *) fail "$label does not match native Linux amd64";; esac
  case "$header" in *'Type:'*'EXEC ('*|*'Type:'*'DYN ('*) ;; *) fail "$label is not an ELF executable image";; esac
  program_headers=$(/usr/bin/readelf -l "$artifact") || fail "$label program headers could not be inspected"
  case "$program_headers" in *INTERP*) fail "$label is dynamically linked; all staged launch images must be static";; esac
  identity_after=$(check_source_artifact "$artifact" "$label") || fail "$label staging identity changed during inspection"
  sha_after=$(sha256_file "$artifact")
  [ "$identity_before" = "$identity_after" ] && [ "$sha_before" = "$sha_after" ] || fail "$label changed during inspection"
  printf '%s\n' "$sha_before"
}

check_source_template() {
  template=$1
  expected=$2
  label=$3
  check_expected_stage_name "$template" "$expected" "$label"
  [ -f "$template" ] && [ ! -L "$template" ] || fail "$label must be a regular non-symlink file"
  metadata=$(/usr/bin/stat -c '%u %g %a %h' "$template") || fail "cannot inspect staged $label"
  # shellcheck disable=SC2086
  set -- $metadata
  [ "$#" -eq 4 ] && [ "$1" -eq 0 ] && [ "$2" -eq 0 ] && [ "$3" = 644 ] && [ "$4" -eq 1 ] || fail "$label must be root:root mode 0644 and singly linked"
  mountpoint=$(/usr/bin/findmnt -n -o TARGET --target "$template") || fail "cannot verify staged $label mount"
  [ "$mountpoint" = / ] || fail "$label source crosses a mount/bind-mount boundary"
  printf '%s\n' "$metadata"
}

fixed_line_count() {
  file=$1
  line=$2
  count=$(/usr/bin/grep -Fxc -- "$line" "$file" || true)
  printf '%s\n' "${count:-0}"
}

validate_unit_template() {
  template=$1
  kind=$2
  send_count=$(/usr/bin/grep -Ec '^[[:space:]]*SendSIGKILL[[:space:]]*=' "$template" || true)
  [ "${send_count:-0}" -eq 1 ] || fail "$kind template must contain exactly one SendSIGKILL directive"
  [ "$(fixed_line_count "$template" 'SendSIGKILL=yes')" -eq 1 ] || fail "$kind template must pin the exact SendSIGKILL=yes directive"
  if /usr/bin/grep -Fq 'SendSIGKILL=no' "$template"; then
    fail "$kind template may never contain SendSIGKILL=no"
  fi
  [ "$(fixed_line_count "$template" 'KillMode=control-group')" -eq 1 ] || fail "$kind template must pin KillMode=control-group"
  [ "$(fixed_line_count "$template" 'User=@A_USER@')" -eq 1 ] || fail "$kind template must contain exactly the @A_USER@ placeholder"
  [ "$(fixed_line_count "$template" 'Group=@A_GROUP@')" -eq 1 ] || fail "$kind template must contain exactly the @A_GROUP@ placeholder"
  [ "$(fixed_line_count "$template" 'NoNewPrivileges=no')" -eq 1 ] || fail "$kind template must not enable NoNewPrivileges"
  if [ "$kind" = owner ]; then
    [ "$(fixed_line_count "$template" 'Type=notify')" -eq 1 ] || fail 'owner template must wait for real anchor readiness'
    [ "$(fixed_line_count "$template" 'NotifyAccess=main')" -eq 1 ] || fail 'owner template notify access must be main-only'
    [ "$(fixed_line_count "$template" 'Delegate=yes')" -eq 1 ] || fail 'owner template must delegate its manager cgroup'
    [ "$(fixed_line_count "$template" 'DelegateSubgroup=manager')" -eq 1 ] || fail 'owner template must use the fixed manager subgroup'
    [ "$(fixed_line_count "$template" 'TimeoutStopSec=12min')" -eq 1 ] || fail 'owner template stop timeout must cover bounded recovery'
    [ "$(fixed_line_count "$template" 'ExecStart=/usr/libexec/symmetry/symmetry-daemon -linux-owner-anchor -cgroup-mount /sys/fs/cgroup -delegated-path system.slice/symmetry-owner.service/manager -socket /run/symmetry-owner/owner.sock')" -eq 1 ] || fail 'owner template launch command differs from the fixed anchor contract'
    [ "$(fixed_line_count "$template" 'ExecStop=/usr/libexec/symmetry/symmetry-daemon -recover-containment-only -config /etc/symmetry/daemon.json')" -eq 1 ] || fail 'owner template recovery ExecStop differs from the fixed recovery-only CLI'
  else
    [ "$(fixed_line_count "$template" 'Type=simple')" -eq 1 ] || fail 'daemon template must use truthful simple-process readiness'
    [ "$(fixed_line_count "$template" 'After=local-fs.target symmetry-owner.service')" -eq 1 ] || fail 'daemon template must order after the owner anchor'
    [ "$(fixed_line_count "$template" 'BindsTo=symmetry-owner.service')" -eq 1 ] || fail 'daemon template must bind to the owner service'
    [ "$(fixed_line_count "$template" 'TimeoutStopSec=2min')" -eq 1 ] || fail 'daemon template stop timeout must be bounded'
    [ "$(fixed_line_count "$template" 'ExecStartPre=/usr/libexec/symmetry/symmetry-daemon -verify-linux-owner-install -config /etc/symmetry/daemon.json')" -eq 1 ] || fail 'daemon template must run the fixed read-only owner installation preflight'
    [ "$(fixed_line_count "$template" 'ExecStart=/usr/libexec/symmetry/symmetry-daemon -config /etc/symmetry/daemon.json')" -eq 1 ] || fail 'daemon template ExecStart differs from the installed daemon/config paths'
  fi
}

render_unit_template() {
  source=$1
  destination=$2
  expected=$3
  label=$4
  before=$(check_source_template "$source" "$expected" "$label") || fail "$label source is not trusted"
  source_hash=$(sha256_file "$source")
  /usr/bin/sed -e "s/@A_USER@/$A_USER/g" -e "s/@A_GROUP@/$A_GROUP_NAME/g" "$source" > "$destination" || fail "render $label"
  /usr/bin/chown root:root "$destination"
  /usr/bin/chmod 0644 "$destination"
  after=$(check_source_template "$source" "$expected" "$label") || fail "$label source changed during rendering"
  [ "$before" = "$after" ] && [ "$(sha256_file "$source")" = "$source_hash" ] || fail "$label source changed during rendering"
  if /usr/bin/grep -Fq '@' "$destination"; then
    fail "$label has an unresolved or unsupported template placeholder"
  fi
  if /usr/bin/grep -Fq 'SendSIGKILL=no' "$destination"; then
    fail "$label rendered a forbidden SendSIGKILL=no directive"
  fi
  validate_rendered_unit "$destination" "$label"
  RENDERED_TEMPLATE_HASH=$source_hash
}

validate_rendered_unit() {
  file=$1
  label=$2
  [ "$(fixed_line_count "$file" "User=$A_USER")" -eq 1 ] || fail "$label rendered User differs from passwd-resolved A"
  [ "$(fixed_line_count "$file" "Group=$A_GROUP_NAME")" -eq 1 ] || fail "$label rendered Group differs from A's primary group"
  [ "$(fixed_line_count "$file" 'SendSIGKILL=yes')" -eq 1 ] || fail "$label did not retain SendSIGKILL=yes"
  [ "$(fixed_line_count "$file" 'KillMode=control-group')" -eq 1 ] || fail "$label did not retain KillMode=control-group"
  if /usr/bin/grep -Fq 'SendSIGKILL=no' "$file"; then
    fail "$label rendered the forbidden SendSIGKILL=no directive"
  fi
}

verify_artifact_copy() {
  source=$1
  destination=$2
  expected_hash=$3
  label=$4
  expected_gid=$5
  expected_mode=$6
  check_source_artifact "$source" "$label" >/dev/null || fail "$label source changed before copy verification"
  source_hash=$(sha256_file "$source")
  destination_hash=$(sha256_file "$destination")
  [ "$source_hash" = "$expected_hash" ] && [ "$destination_hash" = "$expected_hash" ] || fail "$label copied bytes differ from inspected staged ELF"
  metadata=$(/usr/bin/stat -c '%u %g %a %h' "$destination") || fail "cannot inspect copied $label"
  # shellcheck disable=SC2086
  set -- $metadata
  [ "$#" -eq 4 ] && [ "$1" -eq 0 ] && [ "$2" = "$expected_gid" ] && [ "$3" = "$expected_mode" ] && [ "$4" -eq 1 ] || fail "copied $label has unexpected owner, group, mode, or link count"
}

stage_artifact_if_missing() {
  source=$1
  temporary=$2
  destination=$3
  hash=$4
  label=$5
  expected_gid=$6
  expected_mode=$7
  if [ -e "$destination" ] || [ -L "$destination" ]; then
    verify_published_file "$destination" "$hash" "$expected_gid" "$expected_mode" "$label"
    return
  fi
  [ -f "$temporary" ] && [ ! -L "$temporary" ] || fail "missing root-created staging file for $label"
  /usr/bin/install -o root -g "$expected_gid" -m "$expected_mode" "$source" "$temporary"
  verify_artifact_copy "$source" "$temporary" "$hash" "$label" "$expected_gid" "$expected_mode"
}

stage_wrapper_if_missing() {
  source=$1
  temporary=$2
  destination=$3
  hash=$4
  expected_gid=$5
  if [ -e "$destination" ] || [ -L "$destination" ]; then
    verify_published_file "$destination" "$hash" "$expected_gid" 4750 'setuid launcher'
    return
  fi
  [ -f "$temporary" ] && [ ! -L "$temporary" ] || fail 'missing root-created staging file for setuid launcher'
  /usr/bin/install -o root -g "$expected_gid" -m 0750 "$source" "$temporary"
  verify_artifact_copy "$source" "$temporary" "$hash" 'setuid launcher' "$expected_gid" 750
  /usr/bin/chmod 4750 "$temporary"
  metadata=$(/usr/bin/stat -c '%u %g %a %h' "$temporary") || fail 'cannot inspect setuid launcher staging copy'
  # shellcheck disable=SC2086
  set -- $metadata
  [ "$#" -eq 4 ] && [ "$1" -eq 0 ] && [ "$2" = "$expected_gid" ] && [ "$3" = 4750 ] && [ "$4" -eq 1 ] || fail 'setuid launcher staging copy has unexpected ownership, mode, or link count'
}

verify_published_file() {
  path=$1
  hash=$2
  expected_gid=$3
  expected_mode=$4
  label=$5
  [ -f "$path" ] && [ ! -L "$path" ] || fail "published $label is not a regular non-symlink file"
  # Every install parent was checked root-owned and non-writable by A/B. Reject
  # a symlink before opening, then pin one root-open FD for metadata and hashing.
  exec 8< "$path" || fail "root-open published $label"
  metadata=$(/usr/bin/stat -L -c '%u %g %a %h' "/proc/$$/fd/8") || fail "cannot inspect pinned published $label"
  # shellcheck disable=SC2086
  set -- $metadata
  [ "$#" -eq 4 ] && [ "$1" -eq 0 ] && [ "$2" = "$expected_gid" ] && [ "$3" = "$expected_mode" ] && [ "$4" -eq 1 ] || fail "published $label has unexpected owner, group, mode, or link count"
  hash_line=$(/usr/bin/sha256sum <&8) || fail "hash pinned published $label"
  exec 8<&-
  [ "${hash_line%% *}" = "$hash" ] || fail "published $label digest differs from the inspected stage"
}

verify_existing_or_absent() {
  path=$1
  hash=$2
  expected_gid=$3
  expected_mode=$4
  label=$5
  if [ -e "$path" ] || [ -L "$path" ]; then
    verify_published_file "$path" "$hash" "$expected_gid" "$expected_mode" "$label"
  fi
}

require_absent_install_path() {
  path=$1
  label=$2
  [ ! -e "$path" ] && [ ! -L "$path" ] || fail "$label exists without a matching durable install-intent marker"
}

check_installed_directory() {
  directory=$1
  [ -d "$directory" ] && [ ! -L "$directory" ] || fail "installed directory $directory is not a real directory"
  metadata=$(/usr/bin/stat -c '%u %g %a' "$directory") || fail "cannot inspect installed directory $directory"
  # shellcheck disable=SC2086
  set -- $metadata
  [ "$#" -eq 3 ] && [ "$1" -eq 0 ] && [ "$2" -eq 0 ] && [ "$3" = 755 ] || fail "installed directory $directory must be root:root mode 0755"
}

# Temporary files live beside their final path. On supported Linux hosts, GNU
# mv's no-clobber rename publishes atomically without replacing an existing
# path; this avoids the link-then-unlink crash window during resume.
publish_noreplace() {
  source=$1
  destination=$2
  label=$3
  [ ! -e "$destination" ] && [ ! -L "$destination" ] || fail "refusing to replace existing $label"
  /usr/bin/mv --no-clobber --no-target-directory "$source" "$destination" || fail "atomically publish $label without replacement"
  [ ! -e "$source" ] && [ ! -L "$source" ] || fail "refusing a concurrent existing destination while publishing $label"
}

publish_or_verify() {
  source=$1
  destination=$2
  hash=$3
  expected_gid=$4
  expected_mode=$5
  label=$6
  if [ -e "$destination" ] || [ -L "$destination" ]; then
    verify_published_file "$destination" "$hash" "$expected_gid" "$expected_mode" "$label"
    if [ -n "$source" ] && { [ -e "$source" ] || [ -L "$source" ]; }; then
      /usr/bin/rm -f "$source" || fail "remove redundant staged $label"
    fi
    return
  fi
  [ -n "$source" ] && [ -f "$source" ] && [ ! -L "$source" ] || fail "missing staged file for $label"
  publish_noreplace "$source" "$destination" "$label"
  verify_published_file "$destination" "$hash" "$expected_gid" "$expected_mode" "$label"
}

check_old_unit_state() {
  [ -d /run/systemd/system ] || fail 'a running systemd system manager is required for the owner cutover'
  [ -x /usr/bin/systemctl ] || fail 'systemctl is required for the owner cutover'
  for unit in symmetry-owner.service symmetry-daemon.service; do
    active_state=$(/usr/bin/systemctl --system show --property=ActiveState --value "$unit" 2>/dev/null) || fail "cannot query old unit $unit"
    case "$active_state" in inactive|failed) ;; *) fail "old unit $unit must be inactive before installer checks (state=$active_state)";; esac
    enabled_status=0
    if enabled_state=$(/usr/bin/systemctl --system is-enabled "$unit" 2>/dev/null); then
      enabled_status=0
    else
      enabled_status=$?
    fi
    case "$enabled_state" in
      disabled) ;;
      not-found) [ "$enabled_status" -ne 0 ] || fail "systemd returned inconsistent enabled state for $unit" ;;
      *) fail "old unit $unit must be disabled before installer checks (state=$enabled_state)" ;;
    esac
  done
}

check_unsupported_systemd_overrides_absent() {
  for unit_dir in /usr/lib/systemd/system /lib/systemd/system /run/systemd/system; do
    for unit in symmetry-owner.service symmetry-daemon.service; do
      path=$unit_dir/$unit
      [ ! -e "$path" ] && [ ! -L "$path" ] || fail "existing systemd unit $path is an unsupported upgrade"
    done
  done
  for unit_dir in /etc/systemd/system /usr/lib/systemd/system /lib/systemd/system /run/systemd/system; do
    for unit in symmetry-owner.service symmetry-daemon.service; do
      dropins=$unit_dir/$unit.d
      [ ! -e "$dropins" ] && [ ! -L "$dropins" ] || fail "existing systemd drop-ins $dropins are an unsupported upgrade"
    done
  done
  for unit in symmetry-owner.service symmetry-daemon.service; do
    for unit_dir in /etc/systemd/system /usr/lib/systemd/system /run/systemd/system; do
      if [ -d "$unit_dir" ]; then
        links=$(/usr/bin/find "$unit_dir" -type l -name "$unit" -print) || fail "cannot inspect existing systemd enablement links for $unit"
        [ -z "$links" ] || fail "existing systemd enablement link for $unit is an unsupported upgrade: $links"
      fi
    done
  done
}

prepare_drain_daemon() {
  [ -x /usr/bin/setpriv ] || fail 'setpriv is required to run trusted daemon config probes as A'
  if [ -n "$TMP_DRAIN_DAEMON" ]; then return; fi
  TMP_DRAIN_DIR=$(/usr/bin/mktemp -d /usr/libexec/.symmetry-linux-owner-drain.XXXXXX) || fail 'create unique temporary daemon-probe directory'
  TMP_DRAIN_DAEMON=$TMP_DRAIN_DIR/symmetry-daemon
  CREATED_DRAIN_DIR=1
  /usr/bin/chown root:root "$TMP_DRAIN_DIR"
  /usr/bin/chmod 0711 "$TMP_DRAIN_DIR"
  check_root_directory "$TMP_DRAIN_DIR"
  /usr/bin/install -o root -g root -m 0755 "$DAEMON" "$TMP_DRAIN_DAEMON"
  verify_artifact_copy "$DAEMON" "$TMP_DRAIN_DAEMON" "$DAEMON_HASH" 'daemon probe image' 0 755
}

release_drain_daemon() {
  if [ -z "$TMP_DRAIN_DIR" ]; then return; fi
  /usr/bin/rm -f "$TMP_DRAIN_DAEMON"
  /usr/bin/rmdir "$TMP_DRAIN_DIR" || fail 'remove temporary daemon-probe directory'
  CREATED_DRAIN_DIR=0
  TMP_DRAIN_DAEMON=
  TMP_DRAIN_DIR=
}

read_configured_state_dir() {
  prepare_drain_daemon
  STATE_DIR=$(/usr/bin/env -i PATH=/usr/sbin:/usr/bin:/sbin:/bin LANG=C HOME=/nonexistent \
    /usr/bin/setpriv --reuid="$A_UID" --regid="$A_GID" --clear-groups \
      --inh-caps=-all --ambient-caps=-all --bounding-set=-all --no-new-privs -- \
      "$TMP_DRAIN_DAEMON" -print-state-dir -config /etc/symmetry/daemon.json) || \
      fail 'the staged daemon could not read its configured StateDir as A'
  case "$STATE_DIR" in /*) ;; *) fail 'the staged daemon returned a non-absolute StateDir' ;; esac
  [ -n "$STATE_DIR" ] && [ "$STATE_DIR" != / ] && [ "${#STATE_DIR}" -le 4095 ] || fail 'the staged daemon returned an invalid StateDir'
  case "$STATE_DIR" in
    *//*|*/./*|*/../*|*/.|*/..|*/) fail 'the staged daemon returned a noncanonical StateDir' ;;
  esac
}

run_legacy_drain() {
  [ -f /etc/symmetry/daemon.json ] && [ ! -L /etc/symmetry/daemon.json ] || fail 'the existing /etc/symmetry/daemon.json is required for the one-time legacy drain'
  prepare_drain_daemon
  /usr/bin/env -i PATH=/usr/sbin:/usr/bin:/sbin:/bin LANG=C HOME=/nonexistent \
    /usr/bin/setpriv --reuid="$A_UID" --regid="$A_GID" --clear-groups \
      --inh-caps=-all --ambient-caps=-all --bounding-set=-all --no-new-privs -- \
      "$TMP_DRAIN_DAEMON" -verify-legacy-owner-drained -config /etc/symmetry/daemon.json || \
      fail 'the new pinned daemon refused the one-time read-only legacy drain proof'
  release_drain_daemon
}
