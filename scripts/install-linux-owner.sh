#!/bin/sh
set -eu
set -f
umask 077
PATH=/usr/sbin:/usr/bin:/sbin:/bin
LC_ALL=C
export PATH
export LC_ALL
unset CDPATH ENV BASH_ENV

resolve_script_dir() {
  target=$1
  while [ -L "$target" ]; do
    link_dir=$(CDPATH='' cd -P -- "$(dirname -- "$target")" && pwd) || return 1
    link_target=$(/usr/bin/readlink "$target") || return 1
    case "$link_target" in
      /*) target=$link_target ;;
      *) target=$link_dir/$link_target ;;
    esac
  done
  CDPATH='' cd -P -- "$(dirname -- "$target")" && pwd
}

SCRIPT_DIR=$(resolve_script_dir "$0") || {
  printf 'install-linux-owner: cannot resolve installer directory\n' >&2
  exit 1
}

cd /

usage() {
  cat >&2 <<'EOF'
Usage (root): install-linux-owner.sh A_USER B_USER SETUID_WRAPPER STATIC_LAUNCHER_CORE STATIC_GATE STATIC_CLONE_BOOTSTRAP STATIC_DAEMON OWNER_UNIT_TEMPLATE DAEMON_UNIT_TEMPLATE

All nine artifacts must be direct files in the private root-owned staging directory
/root/symmetry-linux-owner-stage (mode 0700), on the root filesystem. Build only
from a reviewed root-owned, non-writable source checkout using a trusted pipeline.
The installed v2 owner config pins the canonical absolute StateDir read from the
existing /etc/symmetry/daemon.json; v1 owner configs remain readable for existing
launch/recovery but cannot authorize root clone cleanup without this field.
Never stage artifacts from /tmp, a workspace, or an A/B-writable tree. Example
native amd64 commands from that trusted checkout:
  install -d -o root -g root -m 0700 /root/symmetry-linux-owner-stage
  cd daemon
  CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o /root/symmetry-linux-owner-stage/symmetry-daemon ./cmd/symmetry-daemon
  CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o /root/symmetry-linux-owner-stage/symmetry-linux-launcher-core ./cmd/symmetry-linux-launcher
  CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o /root/symmetry-linux-owner-stage/symmetry-linux-clone-bootstrap ./cmd/symmetry-linux-clone-bootstrap
  cc -O2 -static -fno-pie -no-pie -Wl,-z,relro,-z,now -Wl,-z,noexecstack -o /root/symmetry-linux-owner-stage/symmetry-linux-gate native/linux-gate/c-gate/gate.c
  cc -O2 -static -fno-pie -no-pie -Wl,-z,relro,-z,now -Wl,-z,noexecstack -o /root/symmetry-linux-owner-stage/symmetry-linux-launcher cmd/symmetry-linux-launcher/c-wrapper/wrapper.c
  install -m 0644 ../scripts/systemd/symmetry-owner.service.in /root/symmetry-linux-owner-stage/symmetry-owner.service.in
  install -m 0644 ../scripts/systemd/symmetry-daemon.service.in /root/symmetry-linux-owner-stage/symmetry-daemon.service.in

The installer refuses upgrades and markerless partial installs. It refuses an
active or enabled owner/daemon unit, and runs the supplied new daemon's read-only
-verify-legacy-owner-drained check as A once. A durable root-owned intent marker
allows an interrupted same-version first install to resume only when every staged
input and account identity still matches. It never stops, disables, enables, or
starts a service. After install, the operator must explicitly enable/start
symmetry-owner.service first and then symmetry-daemon.service; the daemon's real
-verify-linux-owner-install ExecStartPre is the second live-host gate.

The setuid wrapper is installed root:A_GID mode 04750; A_GID must be a dedicated
service group and B must not be a member. The daemon/helper remain unprivileged.

On hosts where kernel.apparmor_restrict_unprivileged_userns is 1 the installer also installs,
loads and verifies the per-program AppArmor userns exception for the exact installed gate path
/usr/libexec/symmetry/symmetry-linux-gate: /etc/apparmor.d/symmetry-linux-owner-userns, root:root
0644, the only rule userns, flags=(unconfined) — the global restriction is never written. It
fails closed: a profile that cannot be loaded and verified is not published, a host that
carries the profile while the restriction is absent or 0 is refused, and a re-run whose staged
text differs from the published file stops naming -remove-userns-profile as the remedy. The
policy inputs must be root-owned and non-writable: the profile file, its include closure
(abi/4.0, tunables/global) and the closure's directories; a closure ACL that cannot be read or
grants an effective write to any identity but root is refused before anything loads. Verification
compares the compilation of the exact staged bytes with compression disabled against the
kernel's recorded policy hash, whole or from byte 9 (apparmor_parser < 5 writes the whole output
uncompressed and is accepted there); the kernel hashes the decompressed policy, so a compressed
compile never matches.

Bounded AppArmor modes outside a full install:
  install-linux-owner.sh -print-userns-profile    print the exact profile text to stdout
  install-linux-owner.sh -remove-userns-profile   unload and remove the installed profile
Removal leaves such a host refused by the daemon's -verify-linux-owner-install while the
restriction is active; that refusal is the intended fail-closed state.
EOF
  exit 2
}

fail() {
  printf 'install-linux-owner: %s\n' "$1" >&2
  exit 1
}

report() {
  printf 'install-linux-owner: %s\n' "$1" >&2
}

# Single source of the AppArmor userns exception text: the installer, the acceptance fixture and
# the installed preflight all derive from these two facts.
USERSNS_PROFILE_NAME=symmetry-linux-owner-userns
USERSNS_ATTACH=/usr/libexec/symmetry/symmetry-linux-gate

print_userns_profile() {
  printf 'abi <abi/4.0>,\n'
  printf 'include <tunables/global>\n'
  printf 'profile %s %s flags=(unconfined) {\n' "$USERSNS_PROFILE_NAME" "$USERSNS_ATTACH"
  printf '  userns,\n'
  printf '}\n'
}

# Handle -print-userns-profile before sourcing any sibling module so it executes
# without external script reads whether invoked as root or unprivileged.
if [ "${1:-}" = -print-userns-profile ]; then
  [ "$#" -eq 1 ] || usage
  print_userns_profile
  exit 0
fi

check_trusted_module_ancestors() {
  ancestor=$1
  while :; do
    [ -d "$ancestor" ] && [ ! -L "$ancestor" ] || fail "installer module ancestor $ancestor is not a real directory"
    anc_meta=$(/usr/bin/stat -c '%u %g %a' "$ancestor") || fail "cannot inspect installer module ancestor $ancestor"
    # shellcheck disable=SC2086
    set -- $anc_meta
    [ "$#" -eq 3 ] && [ "$1" -eq 0 ] && [ "$2" -eq 0 ] || fail "installer module ancestor $ancestor must be root:root"
    anc_perm=$(printf '%d' "0$3") || fail "cannot parse permissions for $ancestor"
    [ $((anc_perm & 18)) -eq 0 ] || fail "installer module ancestor $ancestor is group/world writable"
    [ "$ancestor" = / ] && break
    next_ancestor=${ancestor%/*}
    [ -n "$next_ancestor" ] || next_ancestor=/
    ancestor=$next_ancestor
  done
}

load_installer_module() {
  raw_module_path=$1
  [ -f "$raw_module_path" ] && [ ! -L "$raw_module_path" ] || fail "missing installer module $raw_module_path"
  module_path=$(/usr/bin/readlink -f -- "$raw_module_path") || fail "cannot resolve canonical path for $raw_module_path"
  case "$module_path" in /*) ;; *) fail "installer module $module_path did not resolve to an absolute path" ;; esac
  [ "$module_path" = "$raw_module_path" ] || fail "installer module path $raw_module_path traverses a symlink"
  [ -f "$module_path" ] && [ ! -L "$module_path" ] || fail "installer module $module_path must be a regular non-symlink file"
  module_dir=${module_path%/*}
  [ -n "$module_dir" ] || module_dir=/
  check_trusted_module_ancestors "$module_dir"
  mod_meta=$(/usr/bin/stat -c '%u %g %a %h' "$module_path") || fail "cannot inspect installer module $module_path"
  # shellcheck disable=SC2086
  set -- $mod_meta
  [ "$#" -eq 4 ] && [ "$1" -eq 0 ] && [ "$2" -eq 0 ] && [ "$4" -eq 1 ] || fail "installer module $module_path must be root:root and singly linked"
  mod_perm=$(printf '%d' "0$3") || fail "cannot parse permissions for $module_path"
  [ $((mod_perm & 18)) -eq 0 ] || fail "installer module $module_path is group/world writable"
  LOADED_MODULE_PATH=$module_path
}

if [ "${1:-}" = -remove-userns-profile ]; then
  [ "$#" -eq 1 ] || usage
  [ "$(/usr/bin/id -u)" -eq 0 ] || fail 'must run as root to remove the AppArmor userns profile'
else
  [ "$(/usr/bin/id -u)" -eq 0 ] || fail 'must run as root'
fi

load_installer_module "$SCRIPT_DIR/install-linux-owner-artifacts.sh"
# shellcheck source=scripts/install-linux-owner-artifacts.sh
. "$LOADED_MODULE_PATH"

load_installer_module "$SCRIPT_DIR/install-linux-owner-apparmor.sh"
# shellcheck source=scripts/install-linux-owner-apparmor.sh
. "$LOADED_MODULE_PATH"

if [ "${1:-}" = -remove-userns-profile ]; then
  remove_userns_profile
  exit 0
fi

HOST_ARCH=$(/usr/bin/uname -m)
[ "$HOST_ARCH" = x86_64 ] || fail "unsupported host architecture $HOST_ARCH (supported: Linux amd64 only)"
ELF_MACHINE='Advanced Micro Devices X86-64'
[ "$#" -eq 9 ] || usage

A_USER=$1
B_USER=$2
WRAPPER=$3
CORE=$4
GATE=$5
BOOTSTRAP=$6
DAEMON=$7
OWNER_TEMPLATE=$8
DAEMON_TEMPLATE=$9
ROOT_STAGE=/root/symmetry-linux-owner-stage
DEST=/usr/libexec/symmetry
ETC=/etc/symmetry
SYSTEMD_DIR=/etc/systemd/system
INSTALL_MARKER=$ETC/linux-owner-install.intent
INSTALL_INTENT_EXISTS=0
LEGACY_DRAIN_THIS_RUN=0
CREATED_DRAIN_DIR=0
TMP_DRAIN_DIR=
TMP_DRAIN_DAEMON=
STATE_DIR=
TMP_WRAPPER=
TMP_CORE=
TMP_GATE=
TMP_BOOTSTRAP=
TMP_DAEMON=
TMP_CONFIG=
TMP_OWNER_UNIT=
TMP_DAEMON_UNIT=
TMP_INTENT=
TMP_PROFILE=
TMP_PROFILE_COMPILE=
PARSER=
USERSNS_LOADED_BY_RUN=0

check_old_unit_state
case "$A_USER" in [A-Za-z0-9_]*) ;; *) fail 'A_USER must start with a simple account-name character';; esac
case "$A_USER" in *[!A-Za-z0-9_.-]*) fail 'A_USER must be a simple local account name';; esac
case "$B_USER" in [A-Za-z0-9_]*) ;; *) fail 'B_USER must start with a simple account-name character';; esac
case "$B_USER" in *[!A-Za-z0-9_.-]*) fail 'B_USER must be a simple local account name';; esac
[ "$A_USER" != "$B_USER" ] || fail 'A and B accounts must differ'

passwd_fields() { /usr/bin/getent passwd "$1" || fail "account $1 does not exist"; }
A_ENTRY=$(passwd_fields "$A_USER")
B_ENTRY=$(passwd_fields "$B_USER")
[ "$(printf '%s\n' "$A_ENTRY" | /usr/bin/cut -d: -f1)" = "$A_USER" ] || fail 'A account lookup was ambiguous'
[ "$(printf '%s\n' "$B_ENTRY" | /usr/bin/cut -d: -f1)" = "$B_USER" ] || fail 'B account lookup was ambiguous'
A_UID=$(printf '%s\n' "$A_ENTRY" | /usr/bin/cut -d: -f3)
A_GID=$(printf '%s\n' "$A_ENTRY" | /usr/bin/cut -d: -f4)
B_UID=$(printf '%s\n' "$B_ENTRY" | /usr/bin/cut -d: -f3)
B_GID=$(printf '%s\n' "$B_ENTRY" | /usr/bin/cut -d: -f4)
for value in "$A_UID" "$A_GID" "$B_UID" "$B_GID"; do
  case "$value" in ''|*[!0-9]*) fail 'account lookup returned a non-numeric UID/GID';; esac
done
[ "$A_UID" -gt 0 ] && [ "$B_UID" -gt 0 ] || fail 'A and B must be non-root accounts'
[ "$A_GID" -gt 0 ] && [ "$B_GID" -gt 0 ] || fail 'A and B primary groups must be non-root'
[ "$A_UID" != "$B_UID" ] || fail 'A and B UIDs must differ'
[ "$A_GID" != "$B_GID" ] || fail 'A and B primary GIDs must differ'
A_GROUP_ENTRY=$(/usr/bin/getent group "$A_GID") || fail 'A primary group does not exist'
A_GROUP_NAME=$(printf '%s\n' "$A_GROUP_ENTRY" | /usr/bin/cut -d: -f1)
[ "$(printf '%s\n' "$A_GROUP_ENTRY" | /usr/bin/cut -d: -f3)" = "$A_GID" ] || fail 'A primary group lookup was ambiguous'
case "$A_GROUP_NAME" in [A-Za-z0-9_]*) ;; *) fail 'A primary group name must start with a simple account-name character';; esac
case "$A_GROUP_NAME" in *[!A-Za-z0-9_.-]*) fail 'A primary group name is not a simple local name';; esac
PASSWD_ENTRIES=$(/usr/bin/getent passwd) || fail 'cannot enumerate passwd entries to verify dedicated A group'
other_primary_member=0
# shellcheck disable=SC2034
while IFS=: read -r account _ uid gid rest; do
  if [ "$gid" = "$A_GID" ] && [ "$account" != "$A_USER" ]; then other_primary_member=1; fi
done <<EOF
$PASSWD_ENTRIES
EOF
[ "$other_primary_member" -eq 0 ] || fail 'A primary group must not be another account primary group; use a dedicated service group'
A_GROUP_MEMBERS=$(printf '%s\n' "$A_GROUP_ENTRY" | /usr/bin/cut -d: -f4)
for group_member in $(printf '%s' "$A_GROUP_MEMBERS" | /usr/bin/tr ',' ' '); do
  [ "$group_member" = "$A_USER" ] || fail "A service group has another supplementary member: $group_member"
done
B_GROUPS=$(/usr/bin/id -G "$B_USER") || fail 'cannot enumerate B supplementary groups'
for group_id in $B_GROUPS; do
  [ "$group_id" != "$A_GID" ] || fail 'B must not be a member of the dedicated A service group'
done

check_private_stage
LOCK_FILE=$ROOT_STAGE/.linux-owner-installer.lock
if [ -e "$LOCK_FILE" ] || [ -L "$LOCK_FILE" ]; then
  [ -f "$LOCK_FILE" ] && [ ! -L "$LOCK_FILE" ] || fail 'installer lock path is not a regular root file'
  lock_metadata=$(/usr/bin/stat -c '%u %g %a %h' "$LOCK_FILE") || fail 'cannot inspect installer lock file'
  # shellcheck disable=SC2086
  set -- $lock_metadata
  [ "$#" -eq 4 ] && [ "$1" -eq 0 ] && [ "$2" -eq 0 ] && [ "$3" = 600 ] && [ "$4" -eq 1 ] || fail 'installer lock file must be root:root mode 0600 and singly linked'
else
  /usr/bin/install -o root -g root -m 0600 /dev/null "$LOCK_FILE"
fi
exec 9>>"$LOCK_FILE"
/usr/bin/flock -n 9 || fail 'another Linux owner installer is active'

for path in /usr /etc /usr/libexec /etc/systemd /etc/systemd/system /etc/symmetry; do
  [ ! -L "$path" ] || fail "$path must not be a symlink"
done
check_root_directory /etc
check_root_directory /usr
if [ ! -e /usr/libexec ]; then
  /usr/bin/install -d -o root -g root -m 0755 /usr/libexec
fi
check_root_directory /usr/libexec
check_root_directory "$SYSTEMD_DIR"
[ -d "$ETC" ] && [ ! -L "$ETC" ] || fail 'the existing root-owned /etc/symmetry config directory is required'
check_root_directory "$ETC"
[ -f /etc/symmetry/daemon.json ] && [ ! -L /etc/symmetry/daemon.json ] || fail 'the existing daemon config must be a regular non-symlink file'
config_metadata=$(/usr/bin/stat -c '%u %g %a %h' /etc/symmetry/daemon.json) || fail 'cannot inspect the daemon config'
# shellcheck disable=SC2086
set -- $config_metadata
[ "$#" -eq 4 ] && { [ "$1" -eq 0 ] || [ "$1" -eq "$A_UID" ]; } &&
	{ [ "$2" -eq 0 ] || [ "$2" -eq "$A_GID" ]; } && [ "$4" -eq 1 ] || fail 'daemon config must be singly-linked and owned by root or A'
config_permissions=$(printf '%d' "0$3") || fail 'cannot parse daemon config permissions'
[ $((config_permissions & 18)) -eq 0 ] || fail 'daemon config is group/world writable'
DAEMON_CONFIG_METADATA=$config_metadata
DAEMON_CONFIG_HASH=$(sha256_file /etc/symmetry/daemon.json)
if [ -e "$INSTALL_MARKER" ] || [ -L "$INSTALL_MARKER" ]; then
  INSTALL_INTENT_EXISTS=1
fi
if [ -L /run/symmetry-owner ]; then
  fail 'the v2 owner runtime directory must not be a symlink'
fi
if [ -e /run/symmetry-owner/owner.sock ] || [ -L /run/symmetry-owner/owner.sock ]; then
  fail 'a live or stale v2 owner socket prevents installer resume'
fi
check_unsupported_systemd_overrides_absent

[ "${WRAPPER##*/}" = symmetry-linux-launcher ] || fail 'staged setuid wrapper must be named symmetry-linux-launcher'
[ "${CORE##*/}" = symmetry-linux-launcher-core ] || fail 'staged launcher core must be named symmetry-linux-launcher-core'
[ "${GATE##*/}" = symmetry-linux-gate ] || fail 'staged A gate must be named symmetry-linux-gate'
[ "${BOOTSTRAP##*/}" = symmetry-linux-clone-bootstrap ] || fail 'staged B clone bootstrap must use its fixed installed name'
[ "${DAEMON##*/}" = symmetry-daemon ] || fail 'staged daemon must be named symmetry-daemon'
[ "${OWNER_TEMPLATE##*/}" = symmetry-owner.service.in ] || fail 'staged owner template must be symmetry-owner.service.in'
[ "${DAEMON_TEMPLATE##*/}" = symmetry-daemon.service.in ] || fail 'staged daemon template must be symmetry-daemon.service.in'

WRAPPER_HASH=$(check_static_elf "$WRAPPER" 'setuid wrapper')
CORE_HASH=$(check_static_elf "$CORE" 'launcher core')
GATE_HASH=$(check_static_elf "$GATE" 'A gate')
BOOTSTRAP_HASH=$(check_static_elf "$BOOTSTRAP" 'B clone bootstrap')
DAEMON_HASH=$(check_static_elf "$DAEMON" 'daemon')
check_source_template "$OWNER_TEMPLATE" 'symmetry-owner.service.in' 'owner unit template' >/dev/null
check_source_template "$DAEMON_TEMPLATE" 'symmetry-daemon.service.in' 'daemon unit template' >/dev/null
validate_unit_template "$OWNER_TEMPLATE" owner
validate_unit_template "$DAEMON_TEMPLATE" daemon

cleanup() {
  if [ "${USERSNS_LOADED_BY_RUN:-0}" = 1 ] && [ -n "${PARSER:-}" ]; then
    rollback_userns_profile
  fi
  for temp_path in "$TMP_WRAPPER" "$TMP_CORE" "$TMP_GATE" "$TMP_BOOTSTRAP" "$TMP_DAEMON" \
    "$TMP_CONFIG" "$TMP_OWNER_UNIT" "$TMP_DAEMON_UNIT" "$TMP_INTENT" "$TMP_PROFILE" "$TMP_PROFILE_COMPILE"; do
    [ -z "$temp_path" ] || /usr/bin/rm -f "$temp_path"
  done
  if [ "${CREATED_DRAIN_DIR:-0}" -eq 1 ]; then
    /usr/bin/rm -f "$TMP_DRAIN_DAEMON"
    /usr/bin/rmdir "$TMP_DRAIN_DIR" 2>/dev/null || true
  fi
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM

read_configured_state_dir
TMP_CONFIG=$(/usr/bin/mktemp "$ETC/.linux-owner-config.XXXXXX") || fail 'create temporary fixed owner config'
TMP_OWNER_UNIT=$(/usr/bin/mktemp "$SYSTEMD_DIR/.symmetry-owner-unit.XXXXXX") || fail 'create temporary owner unit'
TMP_DAEMON_UNIT=$(/usr/bin/mktemp "$SYSTEMD_DIR/.symmetry-daemon-unit.XXXXXX") || fail 'create temporary daemon unit'
TMP_INTENT=$(/usr/bin/mktemp "$ETC/.linux-owner-intent.XXXXXX") || fail 'create temporary install-intent manifest'

{
  printf 'version=2\n'
  printf 'a_uid=%s\n' "$A_UID"
  printf 'a_gid=%s\n' "$A_GID"
  printf 'b_uid=%s\n' "$B_UID"
  printf 'b_gid=%s\n' "$B_GID"
  printf 'state_dir=%s\n' "$STATE_DIR"
} > "$TMP_CONFIG"
/usr/bin/chown root:root "$TMP_CONFIG"
/usr/bin/chmod 0644 "$TMP_CONFIG"
render_unit_template "$OWNER_TEMPLATE" "$TMP_OWNER_UNIT" 'symmetry-owner.service.in' 'owner unit template'
OWNER_TEMPLATE_HASH=$RENDERED_TEMPLATE_HASH
render_unit_template "$DAEMON_TEMPLATE" "$TMP_DAEMON_UNIT" 'symmetry-daemon.service.in' 'daemon unit template'
DAEMON_TEMPLATE_HASH=$RENDERED_TEMPLATE_HASH
CONFIG_HASH=$(sha256_file "$TMP_CONFIG")
OWNER_UNIT_HASH=$(sha256_file "$TMP_OWNER_UNIT")
DAEMON_UNIT_HASH=$(sha256_file "$TMP_DAEMON_UNIT")
CURRENT_CONFIG_METADATA=$(/usr/bin/stat -c '%u %g %a %h' /etc/symmetry/daemon.json) || fail 'cannot re-inspect daemon config before install intent'
CURRENT_CONFIG_HASH=$(sha256_file /etc/symmetry/daemon.json)
[ "$CURRENT_CONFIG_METADATA" = "$DAEMON_CONFIG_METADATA" ] && [ "$CURRENT_CONFIG_HASH" = "$DAEMON_CONFIG_HASH" ] || fail 'daemon config changed while preparing the owner install'
[ "$(sha256_file "$OWNER_TEMPLATE")" = "$OWNER_TEMPLATE_HASH" ] &&
	[ "$(sha256_file "$DAEMON_TEMPLATE")" = "$DAEMON_TEMPLATE_HASH" ] || fail 'unit template changed while preparing the owner install'

{
  printf 'format=linux-owner-install-intent-v2\n'
  printf 'install_root=%s\n' "$DEST"
  printf 'config_root=%s\n' "$ETC"
  printf 'systemd_root=%s\n' "$SYSTEMD_DIR"
  printf 'a_user=%s\n' "$A_USER"
  printf 'a_group=%s\n' "$A_GROUP_NAME"
  printf 'a_uid=%s\n' "$A_UID"
  printf 'a_gid=%s\n' "$A_GID"
  printf 'b_user=%s\n' "$B_USER"
  printf 'b_uid=%s\n' "$B_UID"
  printf 'b_gid=%s\n' "$B_GID"
  printf 'state_dir=%s\n' "$STATE_DIR"
  printf 'daemon_config_metadata=%s\n' "$DAEMON_CONFIG_METADATA"
  printf 'daemon_config_sha256=%s\n' "$DAEMON_CONFIG_HASH"
  printf 'wrapper_sha256=%s\n' "$WRAPPER_HASH"
  printf 'launcher_core_sha256=%s\n' "$CORE_HASH"
  printf 'gate_sha256=%s\n' "$GATE_HASH"
  printf 'clone_bootstrap_sha256=%s\n' "$BOOTSTRAP_HASH"
  printf 'daemon_sha256=%s\n' "$DAEMON_HASH"
  printf 'owner_template_sha256=%s\n' "$OWNER_TEMPLATE_HASH"
  printf 'daemon_template_sha256=%s\n' "$DAEMON_TEMPLATE_HASH"
  printf 'owner_config_sha256=%s\n' "$CONFIG_HASH"
  printf 'owner_unit_sha256=%s\n' "$OWNER_UNIT_HASH"
  printf 'daemon_unit_sha256=%s\n' "$DAEMON_UNIT_HASH"
} > "$TMP_INTENT"
/usr/bin/chown root:root "$TMP_INTENT"
/usr/bin/chmod 0600 "$TMP_INTENT"
MANIFEST_HASH=$(sha256_file "$TMP_INTENT")
[ -x /usr/bin/sync ] || fail 'coreutils sync is required to durably publish the install-intent marker'

if [ "$INSTALL_INTENT_EXISTS" -eq 0 ]; then
  require_absent_install_path "$DEST" 'owner asset directory'
  require_absent_install_path "$ETC/linux-owner.conf" 'fixed A/B owner config'
  require_absent_install_path "$SYSTEMD_DIR/symmetry-owner.service" 'owner unit'
  require_absent_install_path "$SYSTEMD_DIR/symmetry-daemon.service" 'daemon unit'
fi

# The host-level AppArmor precondition is settled before the install-intent marker becomes
# durable: a host that cannot be proven never reaches the point of no return.
install_userns_profile

if [ "$INSTALL_INTENT_EXISTS" -eq 1 ]; then
  verify_published_file "$INSTALL_MARKER" "$MANIFEST_HASH" 0 600 'root-owned install-intent marker'
  /usr/bin/cmp -s "$INSTALL_MARKER" "$TMP_INTENT" || fail 'install-intent marker differs from the staged version, daemon config, or A/B identities'
else
  run_legacy_drain
  CURRENT_CONFIG_METADATA=$(/usr/bin/stat -c '%u %g %a %h' /etc/symmetry/daemon.json) || fail 'cannot re-inspect daemon config after legacy drain'
  CURRENT_CONFIG_HASH=$(sha256_file /etc/symmetry/daemon.json)
  [ "$CURRENT_CONFIG_METADATA" = "$DAEMON_CONFIG_METADATA" ] && [ "$CURRENT_CONFIG_HASH" = "$DAEMON_CONFIG_HASH" ] || fail 'daemon config changed during the one-time legacy drain'
  /usr/bin/sync -f "$TMP_INTENT" || fail 'fsync the root-owned install-intent manifest before publication'
  publish_noreplace "$TMP_INTENT" "$INSTALL_MARKER" 'root-owned install-intent marker'
  /usr/bin/sync -f "$ETC" || fail 'fsync the install-intent marker directory before asset publication'
  verify_published_file "$INSTALL_MARKER" "$MANIFEST_HASH" 0 600 'root-owned install-intent marker'
  LEGACY_DRAIN_THIS_RUN=1
fi

if [ -e "$DEST" ] || [ -L "$DEST" ]; then
  check_installed_directory "$DEST"
fi
verify_existing_or_absent "$DEST/symmetry-linux-launcher-core" "$CORE_HASH" 0 755 'launcher core'
verify_existing_or_absent "$DEST/symmetry-linux-gate" "$GATE_HASH" 0 755 'A gate'
verify_existing_or_absent "$DEST/symmetry-linux-clone-bootstrap" "$BOOTSTRAP_HASH" 0 755 'B clone bootstrap'
verify_existing_or_absent "$DEST/symmetry-daemon" "$DAEMON_HASH" 0 755 'daemon image'
verify_existing_or_absent "$DEST/symmetry-linux-launcher" "$WRAPPER_HASH" "$A_GID" 4750 'setuid launcher'
verify_existing_or_absent "$ETC/linux-owner.conf" "$CONFIG_HASH" 0 644 'fixed A/B config'
verify_existing_or_absent "$SYSTEMD_DIR/symmetry-owner.service" "$OWNER_UNIT_HASH" 0 644 'owner unit'
verify_existing_or_absent "$SYSTEMD_DIR/symmetry-daemon.service" "$DAEMON_UNIT_HASH" 0 644 'daemon unit'

if [ ! -e "$DEST" ] && [ ! -L "$DEST" ]; then
  /usr/bin/install -d -o root -g root -m 0755 "$DEST" || fail 'create fixed owner asset directory after durable install intent'
fi
check_installed_directory "$DEST"
TMP_WRAPPER=$(/usr/bin/mktemp "$DEST/.linux-owner-wrapper.XXXXXX") || fail 'create temporary setuid launcher'
TMP_CORE=$(/usr/bin/mktemp "$DEST/.linux-owner-core.XXXXXX") || fail 'create temporary launcher core'
TMP_GATE=$(/usr/bin/mktemp "$DEST/.linux-owner-gate.XXXXXX") || fail 'create temporary A gate'
TMP_BOOTSTRAP=$(/usr/bin/mktemp "$DEST/.linux-owner-bootstrap.XXXXXX") || fail 'create temporary B clone bootstrap'
TMP_DAEMON=$(/usr/bin/mktemp "$DEST/.linux-owner-daemon.XXXXXX") || fail 'create temporary daemon image'

stage_artifact_if_missing "$CORE" "$TMP_CORE" "$DEST/symmetry-linux-launcher-core" "$CORE_HASH" 'launcher core' 0 755
stage_artifact_if_missing "$GATE" "$TMP_GATE" "$DEST/symmetry-linux-gate" "$GATE_HASH" 'A gate' 0 755
stage_artifact_if_missing "$BOOTSTRAP" "$TMP_BOOTSTRAP" "$DEST/symmetry-linux-clone-bootstrap" "$BOOTSTRAP_HASH" 'B clone bootstrap' 0 755
stage_artifact_if_missing "$DAEMON" "$TMP_DAEMON" "$DEST/symmetry-daemon" "$DAEMON_HASH" 'daemon' 0 755
stage_wrapper_if_missing "$WRAPPER" "$TMP_WRAPPER" "$DEST/symmetry-linux-launcher" "$WRAPPER_HASH" "$A_GID"

publish_or_verify "$TMP_CORE" "$DEST/symmetry-linux-launcher-core" "$CORE_HASH" 0 755 'launcher core'
publish_or_verify "$TMP_GATE" "$DEST/symmetry-linux-gate" "$GATE_HASH" 0 755 'A gate'
publish_or_verify "$TMP_BOOTSTRAP" "$DEST/symmetry-linux-clone-bootstrap" "$BOOTSTRAP_HASH" 0 755 'B clone bootstrap'
publish_or_verify "$TMP_DAEMON" "$DEST/symmetry-daemon" "$DAEMON_HASH" 0 755 'daemon image'
publish_or_verify "$TMP_CONFIG" "$ETC/linux-owner.conf" "$CONFIG_HASH" 0 644 'fixed A/B config'
publish_or_verify "$TMP_WRAPPER" "$DEST/symmetry-linux-launcher" "$WRAPPER_HASH" "$A_GID" 4750 'setuid launcher'
publish_or_verify "$TMP_OWNER_UNIT" "$SYSTEMD_DIR/symmetry-owner.service" "$OWNER_UNIT_HASH" 0 644 'owner unit'
publish_or_verify "$TMP_DAEMON_UNIT" "$SYSTEMD_DIR/symmetry-daemon.service" "$DAEMON_UNIT_HASH" 0 644 'daemon unit'
verify_published_file "$DEST/symmetry-linux-launcher-core" "$CORE_HASH" 0 755 'launcher core'
verify_published_file "$DEST/symmetry-linux-gate" "$GATE_HASH" 0 755 'A gate'
verify_published_file "$DEST/symmetry-linux-clone-bootstrap" "$BOOTSTRAP_HASH" 0 755 'B clone bootstrap'
verify_published_file "$DEST/symmetry-daemon" "$DAEMON_HASH" 0 755 'daemon'
verify_published_file "$DEST/symmetry-linux-launcher" "$WRAPPER_HASH" "$A_GID" 4750 'setuid launcher'
verify_published_file "$ETC/linux-owner.conf" "$CONFIG_HASH" 0 644 'fixed A/B config'
verify_published_file "$SYSTEMD_DIR/symmetry-owner.service" "$OWNER_UNIT_HASH" 0 644 'owner unit'
verify_published_file "$SYSTEMD_DIR/symmetry-daemon.service" "$DAEMON_UNIT_HASH" 0 644 'daemon unit'

# Unit files are inert until an operator explicitly enables/starts them. A
# manager reload makes the published templates visible without activation.
/usr/bin/systemctl --system daemon-reload || fail 'systemd daemon-reload failed after publishing fixed units'
release_drain_daemon
trap - EXIT HUP INT TERM
printf 'Verified fixed Linux owner assets for A=%s(%s:%s) B=%s(%s:%s).\n' \
  "$A_USER" "$A_UID" "$A_GID" "$B_USER" "$B_UID" "$B_GID"
if [ "$LEGACY_DRAIN_THIS_RUN" -eq 1 ]; then
  printf 'The one-time legacy drain proof passed and its install-intent marker is durable.\n'
else
  printf 'The matching install-intent marker was verified; no second legacy drain was run.\n'
fi
printf 'No unit was enabled, started, stopped, or disabled. After operator review, enable both units, start symmetry-owner.service, then start symmetry-daemon.service.\n'
