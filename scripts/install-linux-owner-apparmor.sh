#!/bin/sh
# Sourced by scripts/install-linux-owner.sh: per-program AppArmor userns exception
# verification, installation, rollback, and removal. Uses USERSNS_PROFILE_NAME,
# USERSNS_ATTACH, and print_userns_profile defined in scripts/install-linux-owner.sh.

USERSNS_PROFILE_FILE=/etc/apparmor.d/symmetry-linux-owner-userns
USERSNS_SYSCTL=/proc/sys/kernel/apparmor_restrict_unprivileged_userns
USERSNS_PROFILES_ROOT=/sys/kernel/security/apparmor/policy/profiles
USERSNS_ABI_FILE=/etc/apparmor.d/abi/4.0
USERSNS_TUNABLES_FILE=/etc/apparmor.d/tunables/global

# The daemon preflight bounds the same parser at 10s and a 4 MiB compile capture; a longer wait
# or a bigger capture must fail closed here too.
USERSNS_PARSER_DEADLINE=10
USERSNS_PARSER_OUTPUT_MAX=4194304

# Read-only: prints absent, 0 or 1; any other content fails closed.
read_userns_restriction() {
  if [ -e "$USERSNS_SYSCTL" ] || [ -L "$USERSNS_SYSCTL" ]; then
    [ -f "$USERSNS_SYSCTL" ] && [ ! -L "$USERSNS_SYSCTL" ] || fail 'the AppArmor unprivileged user-namespace sysctl is not a regular file'
    value=$(/usr/bin/tr -d '[:space:]' < "$USERSNS_SYSCTL") || fail 'cannot read the AppArmor unprivileged user-namespace sysctl'
    case "$value" in
      0|1) ;;
      *) fail 'the AppArmor unprivileged user-namespace sysctl is neither 0 nor 1' ;;
    esac
    printf '%s\n' "$value"
    return 0
  fi
  printf 'absent\n'
}

# Mirrors the preflight's no-untrusted-ACL-write rule: the mode bits show only the ACL mask, so
# a named grant needs its own read, and root is the only trusted ACL identity.
verify_userns_acl_write_free() {
  acl_path=$1
  acl_kind=$2
  acl_text=$(/usr/bin/getfacl "--$acl_kind" --numeric --omit-header "$acl_path" 2>/dev/null) ||
    fail "cannot read the POSIX $acl_kind ACL of $acl_path"
  acl_mask=rwx
  for acl_entry in $acl_text; do
    case "$acl_entry" in
      [#]*) ;;
      default:*) acl_entry=${acl_entry#default:} ;;
    esac
    case "$acl_entry" in
      mask::*) acl_mask=${acl_entry#mask::} ;;
    esac
  done
  case "$acl_mask" in
    [r-][w-][x-]) ;;
    *) fail "cannot parse the POSIX $acl_kind ACL mask of $acl_path" ;;
  esac
  acl_mask_write=0
  case "$acl_mask" in
    ?w?) acl_mask_write=1 ;;
  esac
  for acl_entry in $acl_text; do
    case "$acl_entry" in
      [#]*) continue ;;
    esac
    acl_entry=${acl_entry#default:}
    acl_tag=${acl_entry%%:*}
    acl_tail=${acl_entry#*:}
    acl_qualifier=${acl_tail%%:*}
    acl_permissions=${acl_tail##*:}
    case "$acl_tag" in
      mask) continue ;;
      user|group|other) ;;
      *) fail "cannot parse the POSIX $acl_kind ACL of $acl_path" ;;
    esac
    case "$acl_permissions" in
      [r-][w-][x-]) ;;
      *) fail "cannot parse the POSIX $acl_kind ACL of $acl_path" ;;
    esac
    acl_effective_write=0
    case "$acl_permissions" in
      ?w?)
        case "$acl_tag:$acl_qualifier" in
          user:|other:) acl_effective_write=1 ;;
          *) if [ "$acl_mask_write" -eq 1 ]; then acl_effective_write=1; fi ;;
        esac
        ;;
    esac
    [ "$acl_effective_write" -eq 1 ] || continue
    case "$acl_tag:$acl_qualifier" in
      user:) continue ;;
      user:0) continue ;;
      user:*) fail "the POSIX $acl_kind ACL of $acl_path grants an effective write to user $acl_qualifier" ;;
      group:) fail "the POSIX $acl_kind ACL of $acl_path grants an effective write to its owning group" ;;
      group:*) fail "the POSIX $acl_kind ACL of $acl_path grants an effective write to group $acl_qualifier" ;;
      other:) fail "the POSIX $acl_kind ACL of $acl_path grants an effective write to other" ;;
    esac
  done
}

# The compiled policy embeds the include closure, so a writable closure widens the loaded
# policy while the profile file stays byte-identical.
verify_userns_include_closure() {
  for include_file in "$USERSNS_ABI_FILE" "$USERSNS_TUNABLES_FILE"; do
    include_directory=${include_file%/*}
    [ -d "$include_directory" ] && [ ! -L "$include_directory" ] ||
      fail "the AppArmor include directory $include_directory is required while the AppArmor unprivileged user-namespace restriction is active"
    check_root_directory "$include_directory"
    [ -f "$include_file" ] && [ ! -L "$include_file" ] ||
      fail "the AppArmor include file $include_file is required while the AppArmor unprivileged user-namespace restriction is active"
    include_metadata=$(/usr/bin/stat -c '%u %g %a %h' "$include_file") || fail "cannot inspect $include_file"
    # shellcheck disable=SC2086
    set -- $include_metadata
    [ "$#" -eq 4 ] && [ "$1" -eq 0 ] && [ "$2" -eq 0 ] && [ "$4" -eq 1 ] || fail "$include_file must be root:root and singly linked"
    include_permissions=$(printf '%d' "0$3") || fail "cannot parse $include_file permissions"
    [ $((include_permissions & 18)) -eq 0 ] || fail "$include_file is group/world writable"
    verify_userns_acl_write_free "$include_file" access
    verify_userns_acl_write_free "$include_directory" access
    verify_userns_acl_write_free "$include_directory" default
  done
}

check_root_executable() {
  file=$1
  label=$2
  [ -f "$file" ] && [ -x "$file" ] && [ ! -L "$file" ] || fail "$label must be a regular executable non-symlink file"
  metadata=$(/usr/bin/stat -c '%u %g %a %h' "$file") || fail "cannot inspect $label"
  # shellcheck disable=SC2086
  set -- $metadata
  [ "$#" -eq 4 ] && [ "$1" -eq 0 ] && [ "$2" -eq 0 ] && [ "$4" -eq 1 ] || fail "$label must be root:root and singly linked"
  permissions=$(printf '%d' "0$3") || fail "cannot parse $label permissions"
  [ $((permissions & 18)) -eq 0 ] || fail "$label is group/world writable"
}

resolve_apparmor_parser() {
  parser=$(command -v apparmor_parser 2>/dev/null) || parser=
  if [ -z "$parser" ]; then
    [ "${1:-}" = optional ] || fail 'apparmor_parser is required while the AppArmor unprivileged user-namespace restriction is active'
    return 0
  fi
  case "$parser" in /*) ;; *) fail 'apparmor_parser did not resolve to an absolute path' ;; esac
  check_root_directory "${parser%/*}"
  check_root_executable "$parser" 'apparmor_parser'
  printf '%s\n' "$parser"
}

# Prints the loaded profile directory for the exact profile name, or nothing when it is not
# loaded; enumeration failures and duplicates still fail closed.
scan_loaded_userns_profile_directory() {
  profiles_root=$USERSNS_PROFILES_ROOT
  [ -d "$profiles_root" ] || return 0
  candidates=$(/usr/bin/find "$profiles_root" -mindepth 1 -maxdepth 1 -type d -print) || fail 'cannot enumerate the loaded AppArmor profiles'
  found=
  for candidate in $candidates; do
    name=$(/usr/bin/head -n 1 "$candidate/name" 2>/dev/null || true)
    if [ "$name" = "$USERSNS_PROFILE_NAME" ]; then
      [ -z "$found" ] || fail 'the AppArmor policy interface carries duplicate userns profiles'
      found=$candidate
    fi
  done
  [ -z "$found" ] || printf '%s\n' "$found"
}

# Bounds every parser invocation to the 10s the daemon preflight allows, with a kill grace for a
# parser that ignores TERM.
run_userns_parser_deadline() {
  /usr/bin/timeout --kill-after=5s "$USERSNS_PARSER_DEADLINE" "$@"
}

# The compile capture is the only parser output read back: the file-size limit turns a flooding
# parser into the existing parser-failure refusal instead of an unbounded write.
run_userns_parser_compile() {
  capture_path=$1
  shift
  capture_status=0
  (ulimit -f $((USERSNS_PARSER_OUTPUT_MAX / 512 + 1)) && run_userns_parser_deadline "$@") \
    > "$capture_path" 2>/dev/null || capture_status=$?
  [ "$capture_status" -eq 0 ] || return 1
  capture_size=$(/usr/bin/wc -c < "$capture_path") || return 1
  [ "$capture_size" -gt 0 ] && [ "$capture_size" -le "$USERSNS_PARSER_OUTPUT_MAX" ]
}

# The same readback the installed preflight performs, against the exact staged bytes this run
# loaded: the kernel hashes the decompressed policy and the `attach` file carries no path evidence.
verify_userns_profile_load() {
  staged=$1
  directory=$(scan_loaded_userns_profile_directory) || { report 'cannot enumerate the loaded AppArmor profiles'; return 1; }
  [ -n "$directory" ] || { report 'the installed AppArmor userns profile is not loaded'; return 1; }
  mode=$(/usr/bin/head -n 1 "$directory/mode" 2>/dev/null || true)
  [ "$mode" = unconfined ] || { report 'the loaded AppArmor userns profile is not an unconfined userns exception'; return 1; }
  kernel_hash=$(/usr/bin/head -n 1 "$directory/raw_sha256" 2>/dev/null || true)
  case "$kernel_hash" in
    ''|*[!0-9a-f]*) report 'the loaded AppArmor userns profile reports no readable policy hash'; return 1 ;;
  esac
  [ "${#kernel_hash}" -eq 64 ] || { report 'the loaded AppArmor userns profile reports a malformed policy hash'; return 1; }
  TMP_PROFILE_COMPILE=$(/usr/bin/mktemp "$ROOT_STAGE/.linux-owner-userns-compile.XXXXXX") || { report 'create temporary compiled userns profile'; return 1; }
  if ! run_userns_parser_compile "$TMP_PROFILE_COMPILE" "$PARSER" -c0 -Q -S -K -T --skip-bad-cache "$staged"; then
    if ! run_userns_parser_compile "$TMP_PROFILE_COMPILE" "$PARSER" -Q -S -K -T --skip-bad-cache "$staged"; then
      /usr/bin/rm -f "$TMP_PROFILE_COMPILE"
      TMP_PROFILE_COMPILE=
      report 'apparmor_parser could not compile the installed userns profile'
      return 1
    fi
  fi
  compiled_size=$(/usr/bin/wc -c < "$TMP_PROFILE_COMPILE")
  compiled_whole=$(sha256_file "$TMP_PROFILE_COMPILE")
  compiled_payload=
  [ "$compiled_size" -le 8 ] || compiled_payload=$(/usr/bin/tail -c +9 "$TMP_PROFILE_COMPILE" | sha256_stream)
  /usr/bin/rm -f "$TMP_PROFILE_COMPILE"
  TMP_PROFILE_COMPILE=
  if [ "$kernel_hash" = "$compiled_whole" ]; then return 0; fi
  if [ -n "$compiled_payload" ] && [ "$kernel_hash" = "$compiled_payload" ]; then return 0; fi
  report 'the loaded AppArmor userns profile differs from the staged userns profile text'
  return 1
}

# apparmor_parser -R takes a definition file, not a bare profile name: the arguments are stat()ed
# and a name that is not a file is skipped, so the file that declares the profile is passed here.
unload_userns_profile() {
  [ -n "${PARSER:-}" ] || return 0
  fixed_hash=$(print_userns_profile | sha256_stream) || return 1
  for candidate in "${TMP_PROFILE:-}" "$USERSNS_PROFILE_FILE"; do
    if [ -n "$candidate" ] && [ -f "$candidate" ] && [ ! -L "$candidate" ] &&
      [ "$(sha256_file "$candidate")" = "$fixed_hash" ]; then
      run_userns_parser_deadline "$PARSER" -R "$candidate" >/dev/null 2>&1 && return 0
    fi
  done
  fallback=$(/usr/bin/mktemp /etc/apparmor.d/.linux-owner-userns-unload.XXXXXX 2>/dev/null) || return 1
  print_userns_profile > "$fallback"
  unload_status=0
  run_userns_parser_deadline "$PARSER" -R "$fallback" >/dev/null 2>&1 || unload_status=$?
  /usr/bin/rm -f "$fallback"
  return "$unload_status"
}

# Unload what this run loaded and discard its staged text; a matching published file is reloaded
# so a failed re-run leaves the host as it found it (publication happens only after verification).
rollback_userns_profile() {
  unload_userns_profile || true
  if [ -n "${TMP_PROFILE:-}" ]; then
    /usr/bin/rm -f "$TMP_PROFILE" 2>/dev/null || true
  fi
  if [ -n "${TMP_PROFILE_COMPILE:-}" ]; then
    /usr/bin/rm -f "$TMP_PROFILE_COMPILE" 2>/dev/null || true
  fi
  USERSNS_LOADED_BY_RUN=0
  if [ "${USERSNS_RESTORE_PUBLISHED:-0}" = 1 ]; then
    run_userns_parser_deadline "$PARSER" --replace "$USERSNS_PROFILE_FILE" >/dev/null 2>&1 || report 'the previously published AppArmor userns profile could not be reloaded'
    return 0
  fi
  loaded=$(scan_loaded_userns_profile_directory) || { report 'cannot enumerate the loaded AppArmor profiles after the rollback'; return 0; }
  [ -z "$loaded" ] || report 'the rolled-back AppArmor userns profile is still loaded'
}

# Installs, loads and verifies the per-program exception exactly when the host restricts
# unprivileged user namespaces; never writes the sysctl and refuses a contradictory host.
install_userns_profile() {
  restriction=$(read_userns_restriction)
  if [ "$restriction" != 1 ]; then
    [ ! -e "$USERSNS_PROFILE_FILE" ] && [ ! -L "$USERSNS_PROFILE_FILE" ] || fail 'the AppArmor userns profile is installed while the unprivileged user-namespace restriction is absent; remove it with -remove-userns-profile'
    loaded=$(scan_loaded_userns_profile_directory) || fail 'cannot enumerate the loaded AppArmor profiles while the unprivileged user-namespace restriction is absent'
    [ -z "$loaded" ] || fail 'the AppArmor userns profile is loaded while the unprivileged user-namespace restriction is absent; remove it with -remove-userns-profile'
    printf 'apparmor_userns=not_needed\n'
    return 0
  fi
  # The closure ACL arm below reads through getfacl; the acl package provides it.
  [ -x /usr/bin/getfacl ] || fail 'getfacl is required while the AppArmor unprivileged user-namespace restriction is active; install the acl package'
  check_root_directory /etc
  [ -d /etc/apparmor.d ] && [ ! -L /etc/apparmor.d ] || fail 'the AppArmor policy directory /etc/apparmor.d is required while the AppArmor unprivileged user-namespace restriction is active'
  check_root_directory /etc/apparmor.d
  verify_userns_include_closure
  PARSER=$(resolve_apparmor_parser)
  TMP_PROFILE=$(/usr/bin/mktemp /etc/apparmor.d/.linux-owner-userns.XXXXXX) || fail 'create temporary AppArmor userns profile'
  print_userns_profile > "$TMP_PROFILE"
  /usr/bin/chown root:root "$TMP_PROFILE"
  /usr/bin/chmod 0644 "$TMP_PROFILE"
  # The fixed text is the reference, not the staged file: a writer that could reach the staged
  # path would otherwise make the publication verify against its own bytes.
  PROFILE_HASH=$(print_userns_profile | sha256_stream) || fail 'hash the fixed AppArmor userns profile text'
  [ "$(sha256_file "$TMP_PROFILE")" = "$PROFILE_HASH" ] || fail 'the staged AppArmor userns profile differs from the fixed text'
  USERSNS_RESTORE_PUBLISHED=0
  if [ -e "$USERSNS_PROFILE_FILE" ] || [ -L "$USERSNS_PROFILE_FILE" ]; then
    # The shared verify_published_file message names no remedy, so this re-run names its own.
    published_metadata=$(/usr/bin/stat -c '%u %g %a %h' "$USERSNS_PROFILE_FILE" 2>/dev/null || true)
    if [ ! -f "$USERSNS_PROFILE_FILE" ] || [ -L "$USERSNS_PROFILE_FILE" ] ||
      [ "$published_metadata" != '0 0 644 1' ] ||
      [ "$(sha256_file "$USERSNS_PROFILE_FILE")" != "$PROFILE_HASH" ]; then
      fail 'the published AppArmor userns profile differs from the fixed text; re-run with -remove-userns-profile to unload and remove it, then install again'
    fi
    verify_published_file "$USERSNS_PROFILE_FILE" "$PROFILE_HASH" 0 644 'AppArmor userns profile'
    USERSNS_RESTORE_PUBLISHED=1
  fi
  if ! run_userns_parser_deadline "$PARSER" --replace "$TMP_PROFILE"; then
    rollback_userns_profile
    fail 'apparmor_parser could not load the installed userns profile'
  fi
  USERSNS_LOADED_BY_RUN=1
  if ! verify_userns_profile_load "$TMP_PROFILE"; then
    rollback_userns_profile
    fail 'the loaded AppArmor userns profile could not be verified against the staged userns profile text'
  fi
  if [ "$(sha256_file "$TMP_PROFILE")" != "$PROFILE_HASH" ]; then
    rollback_userns_profile
    fail 'the staged AppArmor userns profile changed while it was loaded'
  fi
  # The exit trap keeps the full rollback (unload plus a verified published reload) armed until
  # the publication succeeded: the shared publish path can fail without naming a remedy.
  publish_or_verify "$TMP_PROFILE" "$USERSNS_PROFILE_FILE" "$PROFILE_HASH" 0 644 'AppArmor userns profile'
  TMP_PROFILE=
  USERSNS_LOADED_BY_RUN=0
  printf 'apparmor_userns=per_program\n'
}

# Removal mode: unload and remove the installed profile, proving it is gone.
remove_userns_profile() {
  check_root_directory /etc
  PARSER=$(resolve_apparmor_parser optional)
  unload_proved=0
  if [ -n "$PARSER" ]; then
    if unload_userns_profile; then unload_proved=1; fi
  fi
  if [ -e "$USERSNS_PROFILES_ROOT" ] || [ -L "$USERSNS_PROFILES_ROOT" ]; then
    [ -d "$USERSNS_PROFILES_ROOT" ] && [ ! -L "$USERSNS_PROFILES_ROOT" ] ||
      fail 'the AppArmor policy interface is not a readable directory; the removed state cannot be proven'
    loaded=$(scan_loaded_userns_profile_directory) || fail 'cannot enumerate the loaded AppArmor profiles while removing the AppArmor userns profile'
    [ -z "$loaded" ] || fail 'the installed AppArmor userns profile is still loaded'
  elif [ "$unload_proved" -ne 1 ]; then
    fail 'the AppArmor policy interface is invisible and the fixed declaration could not be unloaded; the removed state cannot be proven'
  fi
  if [ -e "$USERSNS_PROFILE_FILE" ] || [ -L "$USERSNS_PROFILE_FILE" ]; then
    [ -f "$USERSNS_PROFILE_FILE" ] && [ ! -L "$USERSNS_PROFILE_FILE" ] || fail 'the installed AppArmor userns profile is not a regular non-symlink file'
    metadata=$(/usr/bin/stat -c '%u %g %a %h' "$USERSNS_PROFILE_FILE") || fail 'cannot inspect the installed AppArmor userns profile'
    # shellcheck disable=SC2086
    set -- $metadata
    [ "$#" -eq 4 ] && [ "$1" -eq 0 ] && [ "$2" -eq 0 ] && [ "$3" = 644 ] && [ "$4" -eq 1 ] || fail 'the installed AppArmor userns profile is not root:root mode 0644 and singly linked'
    /usr/bin/rm -f "$USERSNS_PROFILE_FILE" || fail 'remove the installed AppArmor userns profile'
  fi
  printf 'The installed AppArmor userns profile is removed; a host that keeps the unprivileged user-namespace restriction active is now refused by the daemon -verify-linux-owner-install.\n'
}
