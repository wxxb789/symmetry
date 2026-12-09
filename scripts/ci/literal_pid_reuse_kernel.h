#ifndef SYMMETRY_LITERAL_PID_REUSE_KERNEL_H
#define SYMMETRY_LITERAL_PID_REUSE_KERNEL_H

#include <linux/capability.h>
#include <linux/fs.h>
#include <linux/sched.h>
#include <poll.h>
#include <signal.h>
#include <sys/prctl.h>
#include <sys/random.h>
#include <sys/syscall.h>
#include <sys/sysmacros.h>
#include <sys/wait.h>

#include "literal_pid_reuse_protocol.h"

static int parse_cgroup_text(const char *text, char *out, size_t capacity) {
  const char *line = text;
  while (*line) {
    const char *end = strchr(line, '\n');
    size_t length = end ? (size_t)(end - line) : strlen(line);
    if (length >= 3 && line[0] == '0' && line[1] == ':' && line[2] == ':') {
      size_t path_length = length - 3;
      if (path_length == 0 || path_length >= capacity || line[3] != '/') return -1;
      memcpy(out, line + 3, path_length);
      out[path_length] = '\0';
      return 0;
    }
    if (!end) break;
    line = end + 1;
  }
  return -1;
}

static int read_unified_cgroup(pid_t pid, char *out, size_t capacity) {
  char path[64], buffer[4096];
  snprintf(path, sizeof(path), "/proc/%d/cgroup", pid);
  int fd = open(path, O_RDONLY | O_CLOEXEC | O_NOFOLLOW);
  if (fd < 0) return -1;
  ssize_t n = read(fd, buffer, sizeof(buffer) - 1);
  int saved = errno;
  close(fd);
  if (n <= 0) { errno = n < 0 ? saved : EIO; return -1; }
  buffer[n] = '\0';
  if (parse_cgroup_text(buffer, out, capacity) != 0) { errno = EINVAL; return -1; }
  return 0;
}

static void read_boot_id(char out[37]) {
  int fd = open("/proc/sys/kernel/random/boot_id", O_RDONLY | O_CLOEXEC);
  if (fd < 0) fail("boot-id-open", errno);
  ssize_t n = read(fd, out, 36);
  close(fd);
  if (n != 36) fail("boot-id-read", n < 0 ? errno : EINVAL);
  out[36] = '\0';
  if (out[8] != '-' || out[13] != '-' || out[18] != '-' || out[23] != '-')
    fail("boot-id-format", EINVAL);
  for (int i = 0; i < 36; i++)
    if (i != 8 && i != 13 && i != 18 && i != 23 &&
        !((out[i] >= '0' && out[i] <= '9') || (out[i] >= 'a' && out[i] <= 'f')))
      fail("boot-id-format", EINVAL);
}

static uint64_t read_starttime(pid_t pid) {
  char path[64], buffer[4096];
  snprintf(path, sizeof(path), "/proc/%d/stat", pid);
  int fd = open(path, O_RDONLY | O_CLOEXEC | O_NOFOLLOW);
  if (fd < 0) fail("process-stat-open", errno);
  ssize_t n = read(fd, buffer, sizeof(buffer) - 1);
  int saved = errno;
  close(fd);
  if (n <= 0) fail("process-stat-read", n < 0 ? saved : EIO);
  buffer[n] = '\0';
  char *end_comm = strrchr(buffer, ')');
  if (!end_comm) fail("process-stat-comm", EINVAL);
  char *cursor = end_comm + 1;
  for (int field = 3; field <= 22; field++) {
    while (*cursor == ' ') cursor++;
    if (!*cursor) fail("process-stat-field", EINVAL);
    char *end = cursor;
    while (*end && *end != ' ' && *end != '\n') end++;
    if (field == 22) {
      char saved_char = *end;
      *end = '\0';
      char *number_end = NULL;
      errno = 0;
      unsigned long long value = strtoull(cursor, &number_end, 10);
      int invalid = errno != 0 || number_end == cursor || number_end != end || value == 0;
      *end = saved_char;
      if (invalid) fail("process-starttime", EINVAL);
      return (uint64_t)value;
    }
    cursor = end;
  }
  fail("process-starttime", EINVAL);
  return 0;
}

static uint64_t pid_namespace_inode(pid_t pid, uint64_t *device) {
  char path[64];
  snprintf(path, sizeof(path), "/proc/%s/ns/pid", pid > 0 ? "" : "self");
  if (pid > 0) snprintf(path, sizeof(path), "/proc/%d/ns/pid", pid);
  struct stat st;
  if (stat(path, &st) != 0) fail("pid-namespace-stat", errno);
  if (device) *device = (uint64_t)st.st_dev;
  return (uint64_t)st.st_ino;
}

static void get_capabilities(uint64_t *effective, int *seccomp) {
  struct __user_cap_header_struct header = {_LINUX_CAPABILITY_VERSION_3, 0};
  struct __user_cap_data_struct data[2] = {{0}};
  if (syscall(SYS_capget, &header, data) != 0) fail("capget", errno);
  *effective = ((uint64_t)data[1].effective << 32) | data[0].effective;
  int mode = prctl(PR_GET_SECCOMP, 0, 0, 0, 0);
  if (mode < 0) fail("seccomp-query", errno);
  *seccomp = mode;
}

static int get_pidfd(pid_t pid) {
#ifdef SYS_pidfd_open
  return (int)syscall(SYS_pidfd_open, pid, 0);
#else
  (void)pid;
  errno = ENOSYS;
  return -1;
#endif
}

static int pidfd_send_signal(int pidfd, int signal_number) {
#ifdef SYS_pidfd_send_signal
  return (int)syscall(SYS_pidfd_send_signal, pidfd, signal_number, NULL, 0);
#else
  (void)pidfd;
  (void)signal_number;
  errno = ENOSYS;
  return -1;
#endif
}

static pid_t clone_at_pid(pid_t wanted_pid, int *pidfd_out) {
#ifdef SYS_clone3
  uint64_t set_tid = (uint64_t)wanted_pid;
  int pidfd = -1;
  struct clone_args args = {0};
  args.flags = CLONE_PIDFD;
  args.pidfd = (uint64_t)(uintptr_t)&pidfd;
  args.exit_signal = SIGCHLD;
  args.set_tid = (uint64_t)(uintptr_t)&set_tid;
  args.set_tid_size = 1;
  long result = syscall(SYS_clone3, &args, sizeof(args));
  if (result == 0) {
    pid_t parent = getppid();
    if (parent <= 1 || prctl(PR_SET_PDEATHSIG, SIGKILL, 0, 0, 0) != 0 ||
        getppid() != parent)
      _exit(111);
    for (;;) pause();
  }
  if (result < 0) return -1;
  if (result != wanted_pid || pidfd < 0) {
    if (pidfd >= 0) close(pidfd);
    errno = EPROTO;
    return -1;
  }
  *pidfd_out = pidfd;
  return (pid_t)result;
#else
  (void)wanted_pid;
  (void)pidfd_out;
  errno = ENOSYS;
  return -1;
#endif
}

static int pidfd_alive(int pidfd) {
  struct pollfd pfd = {.fd = pidfd, .events = POLLIN};
  int result;
  do { result = poll(&pfd, 1, 0); } while (result < 0 && errno == EINTR);
  if (result < 0) return -1;
  return result == 0;
}

static void wait_for_exit_and_reap(pid_t pid, int pidfd, const char *stage) {
  if (pidfd_send_signal(pidfd, SIGKILL) != 0 && errno != ESRCH) fail(stage, errno);
  int status = 0;
  pid_t waited;
  do { waited = waitpid(pid, &status, 0); } while (waited < 0 && errno == EINTR);
  if (waited != pid) fail(stage, waited < 0 ? errno : ECHILD);
  if (!WIFSIGNALED(status) && !WIFEXITED(status)) fail(stage, ECHILD);
  if (pidfd_alive(pidfd) != 0) fail(stage, EBUSY);
}

static int statx_path(const char *path, struct statx *stx) {
#ifdef SYS_statx
  memset(stx, 0, sizeof(*stx));
  return (int)syscall(SYS_statx, AT_FDCWD, path, AT_SYMLINK_NOFOLLOW,
                      STATX_TYPE | STATX_INO | STATX_MNT_ID, stx);
#else
  (void)path; (void)stx; errno = ENOSYS; return -1;
#endif
}

static uint64_t statx_dev(const struct statx *stx) {
  return (uint64_t)makedev(stx->stx_dev_major, stx->stx_dev_minor);
}

static int starts_component(const char *path, const char *prefix) {
  size_t length = strlen(prefix);
  return strncmp(path, prefix, length) == 0 &&
         (path[length] == '\0' || path[length] == '/');
}

static int identity_hash_for_pid(pid_t pid, char out[65], char boot_id[37],
                                 uint64_t *nsdev, uint64_t *nsino) {
  read_boot_id(boot_id);
  *nsino = pid_namespace_inode(pid, nsdev);
  uint64_t start = read_starttime(pid);
  char identity[256];
  int n = snprintf(identity, sizeof(identity), "linux:v2:%s:%llu:%d:%llu", boot_id,
                   (unsigned long long)*nsino, (int)pid,
                   (unsigned long long)start);
  if (n <= 0 || (size_t)n >= sizeof(identity)) { errno = EOVERFLOW; return -1; }
  sha256_hex(identity, out);
  return 0;
}

static void probe_literal_reuse(uint64_t host_pidns_inode, const char *owner_manager) {
  if (geteuid() != 0) fail("probe-requires-root", EPERM);
  uint64_t nsdev = 0;
  uint64_t nsino = pid_namespace_inode(0, &nsdev);
  if (nsino == host_pidns_inode) fail("pid-namespace-not-isolated", EXDEV);
  uint64_t caps = 0;
  int seccomp = -1;
  get_capabilities(&caps, &seccomp);
  int has_checkpoint = (caps & (1ULL << CAP_CHECKPOINT_RESTORE)) != 0;
  int has_sys_admin = (caps & (1ULL << CAP_SYS_ADMIN)) != 0;
  pid_t sacrificial = fork();
  if (sacrificial < 0) fail("probe-fork", errno);
  if (sacrificial == 0) _exit(0);
  int status = 0;
  pid_t waited;
  do { waited = waitpid(sacrificial, &status, 0); } while (waited < 0 && errno == EINTR);
  if (waited != sacrificial || !WIFEXITED(status)) fail("probe-reap-original", waited < 0 ? errno : ECHILD);
  char path[64];
  snprintf(path, sizeof(path), "/proc/%d", sacrificial);
  struct stat gone;
  if (lstat(path, &gone) == 0 || errno != ENOENT) fail("probe-pid-not-absent", EEXIST);
  int pidfd = -1;
  pid_t replacement = clone_at_pid(sacrificial, &pidfd);
  if (replacement < 0) fail("probe-clone3-set-tid", errno);
  if (replacement != sacrificial || pidfd_alive(pidfd) != 1) fail("probe-pidfd-alive", EPROTO);
  (void)read_starttime(replacement);
  char cgroup[MAX_PATH];
  if (read_unified_cgroup(getpid(), cgroup, sizeof(cgroup)) != 0)
    fail("probe-cgroup", errno ? errno : EINVAL);
  if (starts_component(cgroup, owner_manager))
    fail("probe-inside-owner-manager", EXDEV);
  wait_for_exit_and_reap(replacement, pidfd, "probe-cleanup");
  close(pidfd);
  printf("probe=passed host_pid_namespace_inode=%llu guest_pid_namespace_device=%llu guest_pid_namespace_inode=%llu cap_sys_admin=%d cap_checkpoint_restore=%d seccomp=%d reused_pid=%d\n",
         (unsigned long long)host_pidns_inode, (unsigned long long)nsdev,
         (unsigned long long)nsino, has_sys_admin, has_checkpoint, seccomp,
         (int)sacrificial);
}

static int write_all(int fd, const char *data, size_t length) {
  size_t offset = 0;
  while (offset < length) {
    ssize_t n = write(fd, data + offset, length - offset);
    if (n < 0 && errno == EINTR) continue;
    if (n <= 0) return -1;
    offset += (size_t)n;
  }
  return 0;
}

static void random_bytes(void *buffer, size_t length) {
  unsigned char *cursor = buffer;
  while (length > 0) {
    ssize_t n = getrandom(cursor, length, 0);
    if (n < 0 && errno == EINTR) continue;
    if (n <= 0) fail("temporary-name-random", n == 0 ? EIO : errno);
    cursor += (size_t)n;
    length -= (size_t)n;
  }
}

static void write_exclusive_at(int dirfd, const char *name, const char *contents,
                               size_t length, uid_t owner, gid_t group,
                               mode_t mode) {
  unsigned char random[16];
  char temporary[48];
  random_bytes(random, sizeof(random));
  static const char hex[] = "0123456789abcdef";
  static const char prefix[] = ".pid-reuse-";
  memcpy(temporary, prefix, sizeof(prefix) - 1);
  size_t temp_length = sizeof(prefix) - 1;
  for (size_t i = 0; i < sizeof(random); i++) {
    temporary[temp_length++] = hex[random[i] >> 4];
    temporary[temp_length++] = hex[random[i] & 15];
  }
  memcpy(temporary + temp_length, ".tmp", 5);
  int fd = openat(dirfd, temporary,
                  O_WRONLY | O_CREAT | O_EXCL | O_CLOEXEC | O_NOFOLLOW, 0600);
  if (fd < 0) fail("result-create-exclusive-temporary", errno);
  if (fchown(fd, owner, group) != 0 || write_all(fd, contents, length) != 0 ||
      fsync(fd) != 0 || fchmod(fd, mode) != 0 || fsync(fd) != 0) {
    int saved = errno ? errno : EIO;
    (void)unlinkat(dirfd, temporary, 0);
    close(fd);
    fail("result-write", saved);
  }
  struct stat expected;
  if (fstat(fd, &expected) != 0) {
    int saved = errno;
    (void)unlinkat(dirfd, temporary, 0);
    close(fd);
    fail("result-temporary-policy", saved);
  }
  if (!S_ISREG(expected.st_mode) || expected.st_uid != owner ||
      expected.st_gid != group || (expected.st_mode & 07777) != mode ||
      expected.st_nlink != 1 || expected.st_size != (off_t)length) {
    (void)unlinkat(dirfd, temporary, 0);
    close(fd);
    fail("result-temporary-policy", EACCES);
  }
#ifdef SYS_renameat2
  if (syscall(SYS_renameat2, dirfd, temporary, dirfd, name, RENAME_NOREPLACE) != 0) {
    int saved = errno;
    (void)unlinkat(dirfd, temporary, 0);
    close(fd);
    fail("result-publish-no-replace", saved);
  }
#else
  (void)unlinkat(dirfd, temporary, 0);
  close(fd);
  fail("result-publish-no-replace", ENOSYS);
#endif
  struct stat published;
  if (fstatat(dirfd, name, &published, AT_SYMLINK_NOFOLLOW) != 0) {
    int saved = errno;
    close(fd);
    fail("result-published-policy", saved);
  }
  if (!S_ISREG(published.st_mode) || published.st_uid != owner ||
      published.st_gid != group || (published.st_mode & 07777) != mode ||
      published.st_nlink != 1 || published.st_size != (off_t)length ||
      published.st_dev != expected.st_dev || published.st_ino != expected.st_ino) {
    close(fd);
    fail("result-published-policy", EACCES);
  }
  if (close(fd) != 0) fail("result-close", errno);
  if (fsync(dirfd) != 0) fail("result-directory-sync", errno);
}

static int open_exchange_directory(const char *path, gid_t a_gid) {
  int fd = open(path, O_RDONLY | O_DIRECTORY | O_CLOEXEC | O_NOFOLLOW);
  if (fd < 0) fail("exchange-directory-open", errno);
  struct stat st;
  if (fstat(fd, &st) != 0) fail("exchange-directory-stat", errno);
  if (!S_ISDIR(st.st_mode) || st.st_uid != 0 || st.st_gid != a_gid ||
      (st.st_mode & 07777) != 02730 || st.st_nlink < 2)
    fail("exchange-directory-policy", EACCES);
  return fd;
}

#endif
