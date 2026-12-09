#define _GNU_SOURCE
#include <time.h>

#include "literal_pid_reuse_kernel.h"

static void poll_request(int dirfd) {
  struct timespec delay = {.tv_sec = 0, .tv_nsec = 100000000};
  for (;;) {
    struct stat st;
    if (fstatat(dirfd, "request.json", &st, AT_SYMLINK_NOFOLLOW) == 0) return;
    if (errno != ENOENT) fail("request-watch", errno);
    nanosleep(&delay, NULL);
  }
}

static void refuse_result(int dirfd, const struct request *r, gid_t owner_gid,
                          int error,
                          const char *stage, const char *refusal,
                          const char *boot, uint64_t nsdev, uint64_t nsino,
                          const char *service_cgroup) {
  char service[2 * MAX_PATH], json[4096];
  json_escape(service_cgroup ? service_cgroup : "", service, sizeof(service));
  int n = snprintf(json, sizeof(json),
      "{\"version\":1,\"op\":\"create\",\"case\":\"literal_pid_reuse\","
      "\"run_key\":{\"run_id\":\"%s\",\"generation\":%llu},"
      "\"status\":\"refused\",\"stage\":\"%s\",\"errno\":\"%s\","
      "\"refusal\":\"%s\",\"dead_target_pid\":%d,"
      "\"old_identity_sha256\":\"%s\",\"replacement_pid\":0,"
      "\"replacement_identity_sha256\":\"\","
      "\"boot_id\":\"%s\",\"pid_namespace_device\":%llu,"
      "\"pid_namespace_inode\":%llu,\"pidfd_verified\":false,"
      "\"pidfd_alive\":false,\"outside_original_leaf\":false,"
      "\"separate_service_cgroup\":false,\"service_cgroup_path\":\"%s\"}\n",
      r->run_id, (unsigned long long)r->generation, stage, errno_name(error),
      refusal, (int)r->dead_target_pid, r->old_identity_sha256,
      boot ? boot : "", (unsigned long long)nsdev, (unsigned long long)nsino, service);
  if (n < 0 || (size_t)n >= sizeof(json)) fail("refusal-json", EOVERFLOW);
  write_exclusive_at(dirfd, "response.json", json, (size_t)n, 0, owner_gid, 0440);
}

static int make_create_response(int dirfd, const struct request *r,
                                uint64_t host_pidns_inode,
                                const char *owner_manager,
                                gid_t owner_gid, struct live_child *child) {
  char boot[37] = "", replacement_hash[65] = "", cgroup[MAX_PATH] = "";
  uint64_t nsdev = 0, nsino = 0;
  if (geteuid() != 0) {
    refuse_result(dirfd, r, owner_gid, EPERM, "helper_identity", "watcher must run as root", boot, 0, 0, cgroup);
    return -1;
  }
  if (read_unified_cgroup(getpid(), cgroup, sizeof(cgroup)) != 0) {
    int error = errno ? errno : EINVAL;
    refuse_result(dirfd, r, owner_gid, error, "watcher_cgroup", "cannot read watcher unified cgroup", boot, 0, 0, "");
    return -1;
  }
  read_boot_id(boot);
  nsino = pid_namespace_inode(0, &nsdev);
  if (strcmp(boot, r->boot_id) != 0 || nsdev != r->pid_namespace_device ||
      nsino != r->pid_namespace_inode || nsino == host_pidns_inode) {
    refuse_result(dirfd, r, owner_gid, EXDEV, "pid_namespace_identity", "boot or PID namespace differs from the old target", boot, nsdev, nsino, cgroup);
    return -1;
  }
  if (starts_component(cgroup, owner_manager)) {
    refuse_result(dirfd, r, owner_gid, EXDEV, "service_cgroup", "watcher is inside the delegated owner subtree", boot, nsdev, nsino, cgroup);
    return -1;
  }
  uint64_t caps = 0;
  int seccomp = -1;
  get_capabilities(&caps, &seccomp);
  (void)seccomp;
  if ((caps & ((1ULL << CAP_CHECKPOINT_RESTORE) | (1ULL << CAP_SYS_ADMIN))) == 0) {
    refuse_result(dirfd, r, owner_gid, EPERM, "clone3_capability", "clone3 set_tid capability is unavailable", boot, nsdev, nsino, cgroup);
    return -1;
  }
  char parent[MAX_PATH];
  int n = snprintf(parent, sizeof(parent), "/sys/fs/cgroup%s", owner_manager);
  if (n < 0 || (size_t)n >= sizeof(parent)) fail("leaf-parent-path", EOVERFLOW);
  if (strcmp(r->leaf_parent_path, owner_manager) != 0) {
    refuse_result(dirfd, r, owner_gid, ESTALE, "leaf_parent_identity", "request names a different cgroup parent", boot, nsdev, nsino, cgroup);
    return -1;
  }
  struct statx parent_stat;
  if (statx_path(parent, &parent_stat) != 0) {
    int error = errno;
    refuse_result(dirfd, r, owner_gid, error, "leaf_parent_stat", "cannot stat the recorded cgroup parent", boot, nsdev, nsino, cgroup);
    return -1;
  }
  if (statx_dev(&parent_stat) != r->leaf_parent_device ||
      parent_stat.stx_ino != r->leaf_parent_inode ||
      parent_stat.stx_mnt_id != r->leaf_mount_id) {
    refuse_result(dirfd, r, owner_gid, ESTALE, "leaf_parent_identity", "cgroup parent mount/device/inode changed", boot, nsdev, nsino, cgroup);
    return -1;
  }
  int parentfd = open(parent, O_RDONLY | O_DIRECTORY | O_CLOEXEC | O_NOFOLLOW);
  if (parentfd < 0) {
    int error = errno;
    refuse_result(dirfd, r, owner_gid, error, "leaf_parent_open", "cannot pin the cgroup parent", boot, nsdev, nsino, cgroup);
    return -1;
  }
  struct stat old_leaf;
  if (fstatat(parentfd, r->leaf_name, &old_leaf, AT_SYMLINK_NOFOLLOW) == 0) {
    close(parentfd);
    refuse_result(dirfd, r, owner_gid, EEXIST, "old_leaf_not_removed", "the old pinned cgroup leaf still exists", boot, nsdev, nsino, cgroup);
    return -1;
  }
  if (errno != ENOENT) {
    int error = errno;
    close(parentfd);
    refuse_result(dirfd, r, owner_gid, error, "old_leaf_lookup", "cannot verify absence of the old pinned cgroup leaf", boot, nsdev, nsino, cgroup);
    return -1;
  }
  char old_proc[64];
  snprintf(old_proc, sizeof(old_proc), "/proc/%d", (int)r->dead_target_pid);
  struct stat old_process;
  if (lstat(old_proc, &old_process) == 0) {
    close(parentfd);
    refuse_result(dirfd, r, owner_gid, EEXIST, "old_pid_not_absent", "the old numeric PID is still present", boot, nsdev, nsino, cgroup);
    return -1;
  }
  if (errno != ENOENT) {
    int error = errno;
    close(parentfd);
    refuse_result(dirfd, r, owner_gid, error, "old_pid_lookup", "cannot verify absence of the old numeric PID", boot, nsdev, nsino, cgroup);
    return -1;
  }
  int dead_pidfd = get_pidfd(r->dead_target_pid);
  if (dead_pidfd >= 0) {
    close(dead_pidfd);
    close(parentfd);
    refuse_result(dirfd, r, owner_gid, EEXIST, "old_pidfd_absent", "pidfd_open still resolves the old numeric PID", boot, nsdev, nsino, cgroup);
    return -1;
  }
  if (errno != ESRCH) {
    int error = errno;
    close(parentfd);
    refuse_result(dirfd, r, owner_gid, error, "old_pidfd_absent", "pidfd_open did not prove the old PID absent", boot, nsdev, nsino, cgroup);
    return -1;
  }
  int helper_pidfd = get_pidfd(getpid());
  if (helper_pidfd < 0 || pidfd_alive(helper_pidfd) != 1) {
    int error = helper_pidfd < 0 ? errno : EPROTO;
    if (helper_pidfd >= 0) close(helper_pidfd);
    close(parentfd);
    refuse_result(dirfd, r, owner_gid, error, "watcher_pidfd", "cannot verify the watcher process with a pidfd", boot, nsdev, nsino, cgroup);
    return -1;
  }
  int replacement_pidfd = -1;
  pid_t replacement = clone_at_pid(r->dead_target_pid, &replacement_pidfd);
  if (replacement < 0) {
    int error = errno;
    close(helper_pidfd);
    close(parentfd);
    refuse_result(dirfd, r, owner_gid, error, "clone3_set_tid", "kernel refused one exact clone3 set_tid attempt", boot, nsdev, nsino, cgroup);
    return -1;
  }
  int outside_leaf = 0;
  char replacement_cgroup[MAX_PATH] = "";
  char replacement_boot[37] = "";
  uint64_t replacement_nsdev = 0, replacement_nsino = 0;
  int alive = pidfd_alive(replacement_pidfd);
  if (alive == 1 && read_unified_cgroup(replacement, replacement_cgroup,
                                        sizeof(replacement_cgroup)) == 0 &&
      !starts_component(replacement_cgroup, parent + strlen("/sys/fs/cgroup")) &&
      identity_hash_for_pid(replacement, replacement_hash, replacement_boot,
                            &replacement_nsdev, &replacement_nsino) == 0 &&
      replacement_nsino == r->pid_namespace_inode &&
      replacement_nsdev == r->pid_namespace_device &&
      strcmp(replacement_boot, r->boot_id) == 0) {
    outside_leaf = 1;
  }
  close(parentfd);
  if (alive != 1 || !outside_leaf || pidfd_alive(helper_pidfd) != 1) {
    wait_for_exit_and_reap(replacement, replacement_pidfd, "refused-child-cleanup");
    close(replacement_pidfd);
    close(helper_pidfd);
    refuse_result(dirfd, r, owner_gid, EPROTO, "replacement_identity", "replacement failed exact pidfd/namespace/cgroup verification", boot, nsdev, nsino, cgroup);
    return -1;
  }
  char escaped_cgroup[2 * MAX_PATH], json[4096];
  json_escape(replacement_cgroup, escaped_cgroup, sizeof(escaped_cgroup));
  n = snprintf(json, sizeof(json),
      "{\"version\":1,\"op\":\"create\",\"case\":\"literal_pid_reuse\","
      "\"run_key\":{\"run_id\":\"%s\",\"generation\":%llu},"
      "\"status\":\"created\",\"stage\":\"clone3_set_tid\",\"errno\":\"0\","
      "\"refusal\":\"\",\"dead_target_pid\":%d,"
      "\"old_identity_sha256\":\"%s\","
      "\"replacement_pid\":%d,\"replacement_identity_sha256\":\"%s\","
      "\"boot_id\":\"%s\",\"pid_namespace_device\":%llu,"
      "\"pid_namespace_inode\":%llu,\"pidfd_verified\":true,"
      "\"pidfd_alive\":true,\"outside_original_leaf\":true,"
      "\"separate_service_cgroup\":true,\"service_cgroup_path\":\"%s\"}\n",
      r->run_id, (unsigned long long)r->generation, (int)r->dead_target_pid,
      r->old_identity_sha256,
      (int)replacement, replacement_hash, replacement_boot,
      (unsigned long long)replacement_nsdev, (unsigned long long)replacement_nsino,
      escaped_cgroup);
  if (n < 0 || (size_t)n >= sizeof(json)) {
    wait_for_exit_and_reap(replacement, replacement_pidfd, "response-overflow-cleanup");
    close(replacement_pidfd); close(helper_pidfd);
    fail("response-json", EOVERFLOW);
  }
  write_exclusive_at(dirfd, "response.json", json, (size_t)n, 0, owner_gid, 0440);
  child->pid = replacement;
  child->pidfd = replacement_pidfd;
  memcpy(child->identity_sha256, replacement_hash, sizeof(child->identity_sha256));
  close(helper_pidfd);
  return 0;
}

static int entry_exists(int dirfd, const char *name, const char *stage) {
  struct stat st;
  if (fstatat(dirfd, name, &st, AT_SYMLINK_NOFOLLOW) == 0) return 1;
  if (errno == ENOENT) return 0;
  fail(stage, errno);
  return 0;
}

static void fsync_exchange_directory(int dirfd, const char *stage) {
  if (fsync(dirfd) != 0) fail(stage, errno);
}

static void ensure_ready_file(int dirfd, gid_t owner_gid) {
  struct stat st;
  if (fstatat(dirfd, "ready", &st, AT_SYMLINK_NOFOLLOW) != 0) {
    if (errno != ENOENT) fail("ready-stat", errno);
    write_exclusive_at(dirfd, "ready", "ready\n", 6, 0, owner_gid, 0440);
    return;
  }
  if (!S_ISREG(st.st_mode) || st.st_uid != 0 || st.st_gid != owner_gid ||
      (st.st_mode & 07777) != 0440 || st.st_nlink != 1 || st.st_size != 6)
    fail("ready-policy", EACCES);
  int fd = openat(dirfd, "ready", O_RDONLY | O_CLOEXEC | O_NOFOLLOW);
  if (fd < 0) fail("ready-open", errno);
  char contents[7];
  ssize_t n = read(fd, contents, sizeof(contents));
  int saved = errno;
  close(fd);
  if (n != 6 || memcmp(contents, "ready\n", 6) != 0)
    fail("ready-content", n < 0 ? saved : EINVAL);
}

static void require_operation_files_absent(int dirfd) {
  static const char *const names[] = {
      "request.json", "response.json", "cleanup.json",
      "cleanup_response.json", "cleanup_ack.json"};
  for (size_t i = 0; i < sizeof(names) / sizeof(names[0]); i++) {
    if (entry_exists(dirfd, names[i], "stale-exchange-check"))
      fail("stale-exchange-entry", EEXIST);
  }
}

static int wait_for_exchange_file(int dirfd, const char *name,
                                  const struct timespec *deadline,
                                  const char *stage) {
  struct timespec delay = {.tv_sec = 0, .tv_nsec = 100000000};
  for (;;) {
    if (entry_exists(dirfd, name, stage)) return 1;
    if (deadline) {
      struct timespec now;
      if (clock_gettime(CLOCK_MONOTONIC, &now) != 0) fail("monotonic-clock", errno);
      if (now.tv_sec > deadline->tv_sec ||
          (now.tv_sec == deadline->tv_sec && now.tv_nsec >= deadline->tv_nsec))
        return 0;
    }
    (void)nanosleep(&delay, NULL);
  }
}

static struct timespec deadline_after_seconds(time_t seconds) {
  struct timespec deadline;
  if (clock_gettime(CLOCK_MONOTONIC, &deadline) != 0) fail("monotonic-clock", errno);
  deadline.tv_sec += seconds;
  return deadline;
}

static void validate_exchange_file(int dirfd, const char *name, uid_t owner,
                                   gid_t group, mode_t mode) {
  struct stat st;
  if (fstatat(dirfd, name, &st, AT_SYMLINK_NOFOLLOW) != 0)
    fail("exchange-remove-stat", errno);
  if (!S_ISREG(st.st_mode) || st.st_uid != owner || st.st_gid != group ||
      (st.st_mode & 07777) != mode || st.st_nlink != 1)
    fail("exchange-remove-policy", EACCES);
}

static void remove_operation_files(int dirfd, uid_t owner_uid, gid_t owner_gid) {
  const struct {
    const char *name;
    uid_t owner;
    mode_t mode;
  } files[] = {
      {"request.json", owner_uid, 0600},
      {"response.json", 0, 0440},
      {"cleanup.json", owner_uid, 0600},
      {"cleanup_response.json", 0, 0440},
      {"cleanup_ack.json", owner_uid, 0600},
  };
  for (size_t i = 0; i < sizeof(files) / sizeof(files[0]); i++) {
    validate_exchange_file(dirfd, files[i].name, files[i].owner, owner_gid,
                           files[i].mode);
    if (unlinkat(dirfd, files[i].name, 0) != 0)
      fail("exchange-remove", errno);
  }
  fsync_exchange_directory(dirfd, "exchange-remove-sync");
}

static void write_cleanup_response(int dirfd, const struct request *request,
                                  const struct live_child *child,
                                  int created, gid_t owner_gid) {
  char json[1024];
  int replacement_pid = created ? (int)child->pid : 0;
  int n = snprintf(json, sizeof(json),
      "{\"version\":1,\"op\":\"kill_reap\",\"case\":\"literal_pid_reuse\","
      "\"run_key\":{\"run_id\":\"%s\",\"generation\":%llu},"
      "\"replacement_pid\":%d,\"replacement_identity_sha256\":\"%s\","
      "\"status\":\"%s\",\"pidfd_verified\":%s}\n",
      request->run_id, (unsigned long long)request->generation, replacement_pid,
      created ? child->identity_sha256 : "", created ? "reaped" : "not_created",
      created ? "true" : "false");
  if (n < 0 || (size_t)n >= sizeof(json)) fail("cleanup-response-json", EOVERFLOW);
  write_exclusive_at(dirfd, "cleanup_response.json", json, (size_t)n,
                     0, owner_gid, 0440);
}

static void wait_for_cleanup_acknowledgement(int dirfd,
                                             const struct request *request,
                                             uid_t owner_uid, gid_t owner_gid) {
  (void)wait_for_exchange_file(dirfd, "cleanup_ack.json", NULL,
                               "cleanup-ack-watch");
  fsync_exchange_directory(dirfd, "cleanup-ack-observed-sync");
  char buffer[MAX_JSON + 1];
  size_t length = 0;
  read_json_at(dirfd, "cleanup_ack.json", owner_uid, owner_gid,
               buffer, sizeof(buffer), &length);
  struct cleanup_acknowledgement ack = parse_cleanup_acknowledgement(buffer, length);
  if (strcmp(ack.run_id, request->run_id) != 0 ||
      ack.generation != request->generation)
    fail("cleanup-ack-run-binding", EINVAL);
}

static void process_cleanup(int dirfd, const struct request *request,
                            struct live_child *child, gid_t owner_gid,
                            uid_t owner_uid) {
  struct timespec deadline;
  const struct timespec *deadline_pointer = NULL;
  if (child->pid > 1) {
    deadline = deadline_after_seconds(15 * 60);
    deadline_pointer = &deadline;
  }
  if (!wait_for_exchange_file(dirfd, "cleanup.json", deadline_pointer,
                              "cleanup-watch")) {
    wait_for_exit_and_reap(child->pid, child->pidfd, "pidfd-self-cleanup-timeout");
    close(child->pidfd);
    child->pid = 0;
    child->pidfd = -1;
    fail("pidfd-self-cleanup-timeout", ETIMEDOUT);
  }
  fsync_exchange_directory(dirfd, "cleanup-observed-sync");
  char buffer[MAX_JSON + 1];
  size_t length = 0;
  read_json_at(dirfd, "cleanup.json", owner_uid, owner_gid,
               buffer, sizeof(buffer), &length);
  struct cleanup_request cleanup = parse_cleanup_request(buffer, length);
  if (strcmp(cleanup.run_id, request->run_id) != 0 ||
      cleanup.generation != request->generation)
    fail("cleanup-run-binding", EINVAL);

  int created = child->pid > 1;
  if (created) {
    if (cleanup.replacement_pid != child->pid ||
        strcmp(cleanup.replacement_identity_sha256, child->identity_sha256) != 0) {
      wait_for_exit_and_reap(child->pid, child->pidfd, "cleanup-mismatched-child-reap");
      close(child->pidfd);
      child->pid = 0;
      child->pidfd = -1;
      fail("cleanup-child-binding", EINVAL);
    }
    wait_for_exit_and_reap(child->pid, child->pidfd, "cleanup-kill-reap");
    close(child->pidfd);
    child->pidfd = -1;
  } else if (cleanup.replacement_pid != 0 ||
             cleanup.replacement_identity_sha256[0] != '\0') {
    fail("cleanup-untracked-child", EINVAL);
  }

  write_cleanup_response(dirfd, request, child, created, owner_gid);
  wait_for_cleanup_acknowledgement(dirfd, request, owner_uid, owner_gid);
  remove_operation_files(dirfd, owner_uid, owner_gid);
  ensure_ready_file(dirfd, owner_gid);
  child->pid = 0;
  child->identity_sha256[0] = '\0';
}

static void watch_requests(int dirfd, uint64_t host_pidns_inode,
                           gid_t owner_gid, uid_t owner_uid) {
  char last_run_id[MAX_TEXT] = "";
  uint64_t last_generation = 0;
  ensure_ready_file(dirfd, owner_gid);
  require_operation_files_absent(dirfd);
  for (;;) {
    poll_request(dirfd);
    fsync_exchange_directory(dirfd, "request-observed-sync");
    char buffer[MAX_JSON + 1];
    size_t length = 0;
    read_json_at(dirfd, "request.json", owner_uid, owner_gid,
                 buffer, sizeof(buffer), &length);
    struct request request = parse_create_request(buffer, length);
    if (strcmp(request.run_id, last_run_id) == 0 &&
        request.generation == last_generation)
      fail("duplicate-run-key", EALREADY);
    struct live_child child = {.pid = 0, .pidfd = -1};
    (void)make_create_response(dirfd, &request, host_pidns_inode,
                               "/system.slice/symmetry-owner.service/manager",
                               owner_gid, &child);
    process_cleanup(dirfd, &request, &child, owner_gid, owner_uid);
    memcpy(last_run_id, request.run_id, sizeof(last_run_id));
    last_generation = request.generation;
  }
}

static int parse_u64_arg(const char *value, uint64_t *out) {
  if (!value || !*value) return -1;
  errno = 0;
  char *end = NULL;
  unsigned long long n = strtoull(value, &end, 10);
  if (errno || end == value || *end) return -1;
  *out = (uint64_t)n;
  return 0;
}

int main(int argc, char **argv) {
  umask(077);
  if (argc == 4 && strcmp(argv[1], "--probe") == 0 &&
      strcmp(argv[2], "--host-pidns-inode") == 0) {
    uint64_t host_inode = 0;
    if (parse_u64_arg(argv[3], &host_inode) != 0) fail("probe-arguments", EINVAL);
    probe_literal_reuse(host_inode, "/system.slice/symmetry-owner.service/manager");
    return 0;
  }
  if (argc == 8 && strcmp(argv[1], "--watch") == 0 &&
      strcmp(argv[2], "--directory") == 0 &&
      strcmp(argv[4], "--host-pidns-inode") == 0 &&
      strcmp(argv[6], "--a-gid") == 0) {
    uint64_t host_inode = 0, gid = 0;
    if (parse_u64_arg(argv[5], &host_inode) != 0 ||
        parse_u64_arg(argv[7], &gid) != 0 || gid > UINT32_MAX)
      fail("watch-arguments", EINVAL);
    if (geteuid() != 0 || getegid() != 0) fail("watch-requires-root", EPERM);
    probe_literal_reuse(host_inode, "/system.slice/symmetry-owner.service/manager");
    int dirfd = open_exchange_directory(argv[3], (gid_t)gid);
    watch_requests(dirfd, host_inode, (gid_t)gid, (uid_t)52000);
    return 0;
  }
  fail("arguments", EINVAL);
  return 1;
}
