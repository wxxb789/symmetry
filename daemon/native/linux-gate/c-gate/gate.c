/*
 * Small static Linux/amd64 A gate. Build this C-only source independently
 * from the Go module. The root-owned launcher executes it before it drops to
 * host UID A; this image then creates its own user namespace as A and parks
 * until one authenticated release. No native code runs before B drop.
 */
#define _GNU_SOURCE
#include <dirent.h>
#include <errno.h>
#include <elf.h>
#include <fcntl.h>
#include <grp.h>
#include <linux/capability.h>
#include <linux/memfd.h>
#include <poll.h>
#include <stdint.h>
#include <sched.h>
#include <signal.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/prctl.h>
#include <sys/socket.h>
#include <sys/stat.h>
#include <sys/syscall.h>
#include <sys/types.h>
#include <time.h>
#include <unistd.h>

#ifndef AT_EMPTY_PATH
#define AT_EMPTY_PATH 0x1000
#endif
#ifndef SYS_execveat
#error "target Linux syscall headers must define SYS_execveat"
#endif
#ifndef SYS_pidfd_send_signal
#error "target Linux syscall headers must define SYS_pidfd_send_signal"
#endif
#ifndef PR_CAP_AMBIENT
#define PR_CAP_AMBIENT 47
#endif
#ifndef PR_CAP_AMBIENT_CLEAR_ALL
#define PR_CAP_AMBIENT_CLEAR_ALL 4
#endif

#include "gate_wire.h"
#include "gate_security.h"

static int wait_for_adoption(pid_t owner_pid, int owner_pidfd, pid_t launcher_pid) {
  uint64_t deadline;
  struct timespec now;
  if (clock_gettime(CLOCK_MONOTONIC, &now) != 0) return -1;
  deadline = (uint64_t)now.tv_sec * 1000u + (uint64_t)now.tv_nsec / 1000000u + USERNS_WAIT_MS;
  for (;;) {
    if (pidfd_signal_zero(owner_pidfd) != 0) return -1;
    pid_t parent = getppid();
    if (parent == owner_pid) {
      if (prctl(PR_SET_PDEATHSIG, SIGKILL) != 0) return -1;
      if (getppid() != owner_pid || check_parent(owner_pid, owner_pidfd) != 0) {
        errno = ESRCH;
        return -1;
      }
      return 0;
    }
    if (parent != launcher_pid) {
      errno = ESRCH;
      return -1;
    }
    if (clock_gettime(CLOCK_MONOTONIC, &now) != 0) return -1;
    uint64_t current = (uint64_t)now.tv_sec * 1000u + (uint64_t)now.tv_nsec / 1000000u;
    if (current >= deadline) {
      errno = ETIMEDOUT;
      return -1;
    }
    struct pollfd owner = {.fd = owner_pidfd, .events = POLLIN | POLLHUP | POLLERR};
    int ready;
    do {
      ready = poll(&owner, 1, 10);
    } while (ready < 0 && errno == EINTR);
    if (ready < 0 || owner.revents != 0) {
      if (ready >= 0) errno = ESRCH;
      return -1;
    }
  }
}

static int wait_for_release(pid_t owner_pid, int owner_pidfd, int release_fd) {
  uint64_t deadline;
  struct timespec now;
  if (clock_gettime(CLOCK_MONOTONIC, &now) != 0) return -1;
  deadline = (uint64_t)now.tv_sec * 1000u + (uint64_t)now.tv_nsec / 1000000u + RELEASE_WAIT_MS;
  for (;;) {
    if (check_parent(owner_pid, owner_pidfd) != 0) return -1;
    if (clock_gettime(CLOCK_MONOTONIC, &now) != 0) return -1;
    uint64_t current = (uint64_t)now.tv_sec * 1000u + (uint64_t)now.tv_nsec / 1000000u;
    if (current >= deadline) {
      errno = ETIMEDOUT;
      return -1;
    }
    int remaining = (int)(deadline - current);
    if (remaining > 100) remaining = 100;
    struct pollfd fds[2] = {
      {.fd = release_fd, .events = POLLIN | POLLHUP | POLLERR},
      {.fd = owner_pidfd, .events = POLLIN | POLLHUP | POLLERR},
    };
    int ready;
    do {
      ready = poll(fds, 2, remaining);
    } while (ready < 0 && errno == EINTR);
    if (ready < 0) return -1;
    if (fds[1].revents != 0) {
      errno = ESRCH;
      return -1;
    }
    if (fds[0].revents & (POLLIN | POLLHUP | POLLERR)) return 0;
  }
}

static int create_sealed_clone_request(const unsigned char *packet, size_t size) {
#ifdef SYS_memfd_create
  int fd = (int)syscall(SYS_memfd_create, "symmetry-clone-request", MFD_CLOEXEC | MFD_ALLOW_SEALING);
#else
  int fd = -1;
  errno = ENOSYS;
#endif
  if (fd < 0) return -1;
  size_t written = 0;
  while (written < size) {
    ssize_t count = write(fd, packet + written, size - written);
    if (count < 0 && errno == EINTR) continue;
    if (count <= 0) {
      int saved_errno = count == 0 ? EIO : errno;
      close(fd);
      errno = saved_errno;
      return -1;
    }
    written += (size_t)count;
  }
  if (fcntl(fd, F_ADD_SEALS, F_SEAL_SEAL | F_SEAL_SHRINK | F_SEAL_GROW | F_SEAL_WRITE) != 0 ||
      lseek(fd, 0, SEEK_SET) < 0) {
    int saved_errno = errno;
    close(fd);
    errno = saved_errno;
    return -1;
  }
  return fd;
}

static int format_fd_argument(char *buffer, size_t capacity, int fd) {
  int length = snprintf(buffer, capacity, "%d", fd);
  if (length < 0 || (size_t)length >= capacity) {
    errno = EOVERFLOW;
    return -1;
  }
  return 0;
}

static int format_uid_argument(char *buffer, size_t capacity, uint32_t uid) {
  int length = snprintf(buffer, capacity, "%u", uid);
  if (length < 0 || (size_t)length >= capacity) {
    errno = EOVERFLOW;
    return -1;
  }
  return 0;
}

static void exec_clone_bootstrap(const struct owner_config *config,
    unsigned char *packet, size_t packet_size, const struct release_command *command,
    pid_t owner_pid) {
  if (!command->clone_mode || command->release_version != RELEASE_CLONE_WIRE_VERSION ||
      command->clone_grant == NULL || command->clone_grant_size == 0 ||
      clone_bootstrap_image_fd < 0 || clone_git_image_fd < 0) {
    send_clone_bootstrap_failure(CLONE_FAILURE_REQUEST_STAGE, EPROTO);
    _exit(1);
  }
  int request_fd = create_sealed_clone_request(packet, packet_size);
  if (request_fd < 0) {
    int error_number = errno;
    send_clone_bootstrap_failure(CLONE_FAILURE_REQUEST_STAGE, error_number);
    _exit(1);
  }

  int inherited[] = {
    clone_bootstrap_image_fd, clone_git_image_fd, request_fd, OWNER_PIDFD,
    EXEC_STATUS_FD, command->owner_pipe_fd, command->stdio_fds[0],
    command->stdio_fds[1], command->stdio_fds[2],
  };
  for (size_t index = 0; index < sizeof(inherited) / sizeof(inherited[0]); ++index) {
    if (unset_cloexec(inherited[index]) != 0) {
      int error_number = errno;
      close(request_fd);
      send_clone_bootstrap_failure(CLONE_FAILURE_EXEC_STAGE, error_number);
      _exit(1);
    }
  }
  if (check_exec_guard(owner_pid, OWNER_PIDFD, command->owner_pipe_fd,
      EXEC_STATUS_FD, command->lease_deadline_ns) != 0) {
    int error_number = errno == 0 ? ECANCELED : errno;
    close(request_fd);
    send_clone_bootstrap_failure(CLONE_FAILURE_EXEC_STAGE, error_number);
    _exit(1);
  }

  unsigned char attempt[CLONE_ATTEMPT_SIZE];
  memset(attempt, 0, sizeof(attempt));
  memcpy(attempt, WIRE_MAGIC, 8);
  store_u16(attempt + 8, CLONE_STATUS_WIRE_VERSION);
  store_u16(attempt + 10, FRAME_BOOTSTRAP_EXEC_ATTEMPT);
  store_u64(attempt + 12, (uint64_t)clone_bootstrap_image_stat.st_dev);
  store_u64(attempt + 20, (uint64_t)clone_bootstrap_image_stat.st_ino);
  if (send_packet(EXEC_STATUS_FD, attempt, sizeof(attempt)) != 0) {
    int error_number = errno;
    close(request_fd);
    send_clone_bootstrap_failure(CLONE_FAILURE_EXEC_STAGE, error_number);
    _exit(1);
  }

  char request_arg[24], git_arg[24], owner_pidfd_arg[24], status_arg[24], owner_pipe_arg[24];
  char stdin_arg[24], stdout_arg[24], stderr_arg[24], uid_arg[24], gid_arg[24];
  if (format_fd_argument(request_arg, sizeof(request_arg), request_fd) != 0 ||
      format_fd_argument(git_arg, sizeof(git_arg), clone_git_image_fd) != 0 ||
      format_fd_argument(owner_pidfd_arg, sizeof(owner_pidfd_arg), OWNER_PIDFD) != 0 ||
      format_fd_argument(status_arg, sizeof(status_arg), EXEC_STATUS_FD) != 0 ||
      format_fd_argument(owner_pipe_arg, sizeof(owner_pipe_arg), command->owner_pipe_fd) != 0 ||
      format_fd_argument(stdin_arg, sizeof(stdin_arg), command->stdio_fds[0]) != 0 ||
      format_fd_argument(stdout_arg, sizeof(stdout_arg), command->stdio_fds[1]) != 0 ||
      format_fd_argument(stderr_arg, sizeof(stderr_arg), command->stdio_fds[2]) != 0 ||
      format_uid_argument(uid_arg, sizeof(uid_arg), config->b_uid) != 0 ||
      format_uid_argument(gid_arg, sizeof(gid_arg), config->b_gid) != 0) {
    int error_number = errno == 0 ? EOVERFLOW : errno;
    close(request_fd);
    send_clone_bootstrap_failure(CLONE_FAILURE_EXEC_STAGE, error_number);
    _exit(1);
  }
  char *const bootstrap_argv[] = {
    (char *)"symmetry-linux-clone-bootstrap", request_arg, git_arg,
    owner_pidfd_arg, status_arg, owner_pipe_arg,
    stdin_arg, stdout_arg, stderr_arg, uid_arg, gid_arg, NULL,
  };
  char *const bootstrap_env[] = {(char *)"PATH=/usr/bin:/bin", (char *)"LANG=C", NULL};
  syscall(SYS_execveat, clone_bootstrap_image_fd, "", bootstrap_argv, bootstrap_env, AT_EMPTY_PATH);
  int error_number = errno;
  close(request_fd);
  send_clone_bootstrap_failure(CLONE_FAILURE_EXEC_STAGE, error_number);
  _exit(1);
}

static void exec_as_b(struct owner_config *config, unsigned char *packet,
    size_t packet_size, const struct release_command *command, pid_t owner_pid) {
  memset(packet + 12, 0, 32);
  if (close(RELEASE_FD) != 0) {
    int error_number = errno;
    send_preclone_failure(command, CLONE_FAILURE_GATE_CLOSE_STAGE, error_number);
    _exit(1);
  }
  if (drop_to_b() != 0) {
    int error_number = errno;
    uint32_t stage = CLONE_FAILURE_GATE_DROP_STAGE;
    if (command->clone_mode) {
      uint32_t classified = classify_drop_failure();
      if (classified != 0) stage = classified;
    }
    send_preclone_failure(command, stage, error_number);
    _exit(1);
  }
  if (prctl(PR_SET_PDEATHSIG, SIGKILL) != 0) {
    int error_number = errno;
    send_preclone_failure(command, CLONE_FAILURE_GATE_PARENT_DEATH_STAGE, error_number);
    _exit(1);
  }
  if (check_exec_guard(owner_pid, OWNER_PIDFD, command->owner_pipe_fd, EXEC_STATUS_FD, command->lease_deadline_ns) != 0) {
    int error_number = errno;
    send_preclone_failure(command, CLONE_FAILURE_GATE_FENCE_STAGE, error_number);
    _exit(1);
  }
  if (command->clone_mode) exec_clone_bootstrap(config, packet, packet_size, command, owner_pid);
  char *cwd = span_string(&command->cwd);
  char *path = span_string(&command->path);
  char **argv = (char **)calloc((size_t)command->argc + 1, sizeof(char *));
  char **envp = (char **)calloc((size_t)command->envc + 1, sizeof(char *));
  if (cwd == NULL || path == NULL || argv == NULL || envp == NULL) {
    send_exec_failure(ENOMEM);
    _exit(1);
  }
  for (uint32_t index = 0; index < command->argc; ++index) {
    argv[index] = span_string(&command->argv[index]);
    if (argv[index] == NULL) {
      send_exec_failure(ENOMEM);
      _exit(1);
    }
  }
  for (uint32_t index = 0; index < command->envc; ++index) {
    envp[index] = span_string(&command->env[index]);
    if (envp[index] == NULL) {
      send_exec_failure(ENOMEM);
      _exit(1);
    }
  }
  if (chdir(cwd) != 0 || prctl(PR_SET_DUMPABLE, 0, 0, 0, 0) != 0 || read_self_status() != 0) {
    int error_number = errno == 0 ? EPERM : errno;
    send_exec_failure(error_number);
    _exit(1);
  }
  struct stat image_stat;
  int image = open_native_image(&command->path, &image_stat);
  if (image < 0) {
    send_exec_failure(errno);
    _exit(1);
  }
  if (install_native_stdio((int *)command->stdio_fds) != 0) {
    int error_number = errno == 0 ? EIO : errno;
    close(image);
    send_exec_failure(error_number);
    _exit(1);
  }
  if (set_cloexec(EXEC_STATUS_FD) != 0 || set_cloexec(OWNER_PIDFD) != 0 ||
      set_cloexec(command->owner_pipe_fd) != 0) {
    int error_number = errno;
    close(image);
    send_exec_failure(error_number);
    _exit(1);
  }
  if (check_exec_guard(owner_pid, OWNER_PIDFD, command->owner_pipe_fd, EXEC_STATUS_FD,
      command->lease_deadline_ns) != 0) {
    int error_number = errno == 0 ? ECANCELED : errno;
    close(image);
    send_exec_failure(error_number);
    _exit(1);
  }
  unsigned char attempt[EXEC_ATTEMPT_SIZE];
  memset(attempt, 0, sizeof(attempt));
  memcpy(attempt, WIRE_MAGIC, 8);
  store_u16(attempt + 8, WIRE_VERSION);
  store_u16(attempt + 10, FRAME_EXEC_ATTEMPT);
  store_u64(attempt + 12, (uint64_t)image_stat.st_dev);
  store_u64(attempt + 20, (uint64_t)image_stat.st_ino);
  if (send_packet(EXEC_STATUS_FD, attempt, sizeof(attempt)) != 0) {
    close(image);
    _exit(1);
  }
  /* Poll/execveat cannot be atomic. If abort wins after this final check, A's
   * retained exact pidfd and run-leaf kill remain the bounded recovery fence. */
  if (check_exec_guard(owner_pid, OWNER_PIDFD, command->owner_pipe_fd, EXEC_STATUS_FD,
      command->lease_deadline_ns) != 0) {
    int error_number = errno == 0 ? ECANCELED : errno;
    close(image);
    send_exec_failure(error_number);
    _exit(1);
  }
  (void)packet_size;
  syscall(SYS_execveat, image, "", argv, envp, AT_EMPTY_PATH);
  int error_number = errno;
  close(image);
  send_exec_failure(error_number);
  _exit(1);
}

static int gate_run(void) {
  if (close(IMAGE_FD) != 0) return -1;
  uid_t root_ruid, root_euid, root_suid;
  gid_t root_rgid, root_egid, root_sgid;
  if (getresuid(&root_ruid, &root_euid, &root_suid) != 0 || root_ruid == 0 || root_euid != 0 || root_suid != 0 ||
      getresgid(&root_rgid, &root_egid, &root_sgid) != 0 || root_rgid == 0 || root_egid != root_rgid || root_sgid != root_rgid ||
      check_zero_groups() != 0) return -1;
  if (check_seqpacket(RELEASE_FD) != 0 || check_seqpacket(SYNC_FD) != 0 || check_seqpacket(EXEC_STATUS_FD) != 0) return -1;
  struct ucred sync_peer, release_peer, status_peer;
  if (get_peer(SYNC_FD, &sync_peer) != 0 || get_peer(RELEASE_FD, &release_peer) != 0 ||
      get_peer(EXEC_STATUS_FD, &status_peer) != 0 || sync_peer.uid != 0 || sync_peer.pid != getppid() ||
      release_peer.pid <= 1 || release_peer.uid == 0 || status_peer.pid != release_peer.pid ||
      status_peer.uid != release_peer.uid || status_peer.gid != release_peer.gid) return -1;
  pid_t launcher_pid = sync_peer.pid;
  pid_t owner_pid = release_peer.pid;
  pid_t owner_pidfd_pid = 0;
  if (pidfd_pid(OWNER_PIDFD, &owner_pidfd_pid) != 0 || owner_pidfd_pid != owner_pid || pidfd_signal_zero(OWNER_PIDFD) != 0) return -1;
  if (reject_unexpected_inherited_fds() != 0) return -1;
  if (set_cloexec(RELEASE_FD) != 0 || set_cloexec(SYNC_FD) != 0 || set_cloexec(OWNER_PIDFD) != 0 ||
      set_cloexec(EXEC_STATUS_FD) != 0 || open_clone_bootstrap_images() != 0) return -1;

  uid_t a_uid = getuid();
  gid_t a_gid = getgid();
  if (a_uid == 0 || a_gid == 0 || prctl(PR_SET_KEEPCAPS, 0, 0, 0, 0) != 0 ||
      setresgid(a_gid, a_gid, a_gid) != 0 || setresuid(a_uid, a_uid, a_uid) != 0 ||
      set_capabilities_zero() != 0 || check_zero_groups() != 0 ||
      release_peer.uid != a_uid || release_peer.gid != a_gid) return -1;
  uid_t check_ru, check_eu, check_su;
  gid_t check_rg, check_eg, check_sg;
  if (getresuid(&check_ru, &check_eu, &check_su) != 0 || check_ru != a_uid || check_eu != a_uid || check_su != a_uid ||
      getresgid(&check_rg, &check_eg, &check_sg) != 0 || check_rg != a_gid || check_eg != a_gid || check_sg != a_gid ||
      // The same-UID A helper must stat this gate's nsfs user namespace before
      // and after it writes the fixed map. dumpable=0 would make that stat
      // unavailable to A. drop_to_b/reset below closes the window before B exec.
      unshare(CLONE_NEWUSER) != 0 || prctl(PR_SET_DUMPABLE, 1, 0, 0, 0) != 0 || check_zero_groups() != 0) return -1;

  unsigned char ready[GATE_READY_SIZE];
  memset(ready, 0, sizeof(ready));
  memcpy(ready, WIRE_MAGIC, 8);
  store_u16(ready + 8, WIRE_VERSION);
  store_u16(ready + 10, FRAME_GATE_READY);
  if (send_packet(SYNC_FD, ready, sizeof(ready)) != 0) return -1;

  unsigned char map_frame[GATE_MAP_SIZE + 1];
  size_t map_size = 0;
  if (receive_packet(SYNC_FD, map_frame, sizeof(map_frame), &map_size, USERNS_WAIT_MS) != 0 ||
      map_size != GATE_MAP_SIZE || !fixed_header(map_frame, map_size, FRAME_GATE_MAP)) return -1;
  struct owner_config config = {
    .a_uid = load_u32(map_frame + 12),
    .a_gid = load_u32(map_frame + 16),
    .b_uid = load_u32(map_frame + 20),
    .b_gid = load_u32(map_frame + 24),
  };
  unsigned char release_token[32];
  memcpy(release_token, map_frame + 28, sizeof(release_token));
  memset(map_frame, 0, sizeof(map_frame));
  if (config.a_uid != a_uid || config.a_gid != a_gid || config.b_uid == 0 || config.b_gid == 0 ||
      config.b_uid == config.a_uid || config.b_gid == config.a_gid ||
      release_peer.uid != config.a_uid || release_peer.gid != config.a_gid) return -1;

  unsigned char parked[GATE_PARKED_SIZE];
  memset(parked, 0, sizeof(parked));
  memcpy(parked, WIRE_MAGIC, 8);
  store_u16(parked + 8, WIRE_VERSION);
  store_u16(parked + 10, FRAME_GATE_PARKED);
  if (send_packet(SYNC_FD, parked, sizeof(parked)) != 0) return -1;
  if (close(SYNC_FD) != 0) return -1;
  if (wait_for_adoption(owner_pid, OWNER_PIDFD, launcher_pid) != 0 || wait_for_release(owner_pid, OWNER_PIDFD, RELEASE_FD) != 0) {
    memset(release_token, 0, sizeof(release_token));
    return -1;
  }
  if (check_parent(owner_pid, OWNER_PIDFD) != 0) {
    memset(release_token, 0, sizeof(release_token));
    return -1;
  }

  struct release_command command;
  memset(&command, 0, sizeof(command));
  unsigned char *packet = NULL;
  size_t packet_size = 0;
  if (read_release(owner_pid, OWNER_PIDFD, &config, release_token, &packet, &packet_size, &command) != 0) {
    memset(release_token, 0, sizeof(release_token));
    return -1;
  }
  memset(release_token, 0, sizeof(release_token));
  exec_as_b(&config, packet, packet_size, &command, owner_pid);
  return -1;
}

int main(int argc, char **argv, char **envp) {
  (void)envp;
  if (argc != 1 || argv == NULL || argv[0] == NULL || strcmp(argv[0], "symmetry-linux-gate") != 0) _exit(1);
  if (getenv("PATH") == NULL || strcmp(getenv("PATH"), "/usr/bin:/bin") != 0 ||
      getenv("LANG") == NULL || strcmp(getenv("LANG"), "C") != 0) _exit(1);
  extern char **environ;
  if (environ == NULL || environ[0] == NULL || environ[1] == NULL || environ[2] != NULL ||
      strcmp(environ[0], "PATH=/usr/bin:/bin") != 0 || strcmp(environ[1], "LANG=C") != 0 || chdir("/") != 0) _exit(1);
  if (gate_run() != 0) _exit(1);
  _exit(1);
}
