/*
 * Shared wire protocol constants, types, socket framing, release packet
 * decoding, and owner/lease fence primitives for the static Linux/amd64 A gate.
 * Included by gate.c as part of the single static translation unit so existing
 * production build commands and test-owned probe translation units continue to
 * compile gate.c directly with unchanged libc interception semantics.
 */
#ifndef SYMMETRY_LINUX_GATE_WIRE_H
#define SYMMETRY_LINUX_GATE_WIRE_H

enum {
  RELEASE_FD = 4,
  SYNC_FD = 5,
  OWNER_PIDFD = 6,
  EXEC_STATUS_FD = 7,
  IMAGE_FD = 3,
  WIRE_VERSION = 1,
  FRAME_GATE_READY = 3,
  FRAME_GATE_MAP = 4,
  FRAME_GATE_PARKED = 5,
  FRAME_RELEASE = 6,
  FRAME_EXEC_ATTEMPT = 7,
  FRAME_EXEC_FAILURE = 8,
  FRAME_BOOTSTRAP_EXEC_ATTEMPT = 20,
  FRAME_CLONE_BOOTSTRAP_FAILURE = 24,
  CLONE_FAILURE_REQUEST_STAGE = 1,
  CLONE_FAILURE_EXEC_STAGE = 7,
  CLONE_FAILURE_GATE_CLOSE_STAGE = 8,
  CLONE_FAILURE_GATE_DROP_STAGE = 9,
  CLONE_FAILURE_GATE_PARENT_DEATH_STAGE = 10,
  CLONE_FAILURE_GATE_FENCE_STAGE = 11,
  CLONE_FAILURE_GATE_DROP_GROUPS_STAGE = 12,
  CLONE_FAILURE_GATE_DROP_BOUNDING_SET_STAGE = 13,
  CLONE_FAILURE_GATE_DROP_CREDENTIALS_STAGE = 14,
  CLONE_FAILURE_GATE_DROP_CAPABILITIES_STAGE = 15,
  CLONE_FAILURE_GATE_DROP_AMBIENT_STAGE = 16,
  CLONE_FAILURE_GATE_DROP_NO_NEW_PRIVS_STAGE = 17,
  CLONE_FAILURE_GATE_DROP_STATUS_STAGE = 18,
  RELEASE_WIRE_VERSION = 2,
  RELEASE_CLONE_WIRE_VERSION = 3,
  CLONE_STATUS_WIRE_VERSION = 3,
  GATE_READY_SIZE = 16,
  GATE_MAP_SIZE = 60,
  GATE_PARKED_SIZE = 16,
  RELEASE_HEADER_SIZE = 60,
  RELEASE_STDIO_FD_COUNT = 3,
  RELEASE_FD_COUNT = 4,
  EXEC_ATTEMPT_SIZE = 28,
  EXEC_FAILURE_SIZE = 16,
  CLONE_ATTEMPT_SIZE = 28,
  CLONE_FAILURE_SIZE = 20,
  MAX_RELEASE_SIZE = 128 * 1024,
  MAX_COMMAND_STRING = 64 * 1024,
  MAX_COMMAND_VECTOR = 128,
  USERNS_WAIT_MS = 10000,
  RELEASE_WAIT_MS = 300000,
};

static const unsigned char WIRE_MAGIC[8] = {'S', 'Y', 'M', 'L', 'A', '0', '0', '1'};

struct owner_config {
  uint32_t a_uid;
  uint32_t a_gid;
  uint32_t b_uid;
  uint32_t b_gid;
};

struct byte_span {
  const unsigned char *data;
  uint32_t length;
};

struct release_command {
  struct byte_span path;
  struct byte_span cwd;
  struct byte_span argv[MAX_COMMAND_VECTOR];
  struct byte_span env[MAX_COMMAND_VECTOR];
  uint32_t argc;
  uint32_t envc;
  int stdio_fds[RELEASE_STDIO_FD_COUNT];
  int owner_pipe_fd;
  uint64_t lease_deadline_ns;
  uint16_t release_version;
  int clone_mode;
  const unsigned char *clone_grant;
  uint32_t clone_grant_size;
};

static uint16_t load_u16(const unsigned char *value) {
  return (uint16_t)value[0] | (uint16_t)((uint16_t)value[1] << 8);
}

static uint32_t load_u32(const unsigned char *value) {
  return (uint32_t)value[0] | ((uint32_t)value[1] << 8) |
      ((uint32_t)value[2] << 16) | ((uint32_t)value[3] << 24);
}

static uint64_t load_u64(const unsigned char *value) {
  return (uint64_t)load_u32(value) | ((uint64_t)load_u32(value + 4) << 32);
}

static void store_u16(unsigned char *value, uint16_t number) {
  value[0] = (unsigned char)number;
  value[1] = (unsigned char)(number >> 8);
}

static void store_u32(unsigned char *value, uint32_t number) {
  value[0] = (unsigned char)number;
  value[1] = (unsigned char)(number >> 8);
  value[2] = (unsigned char)(number >> 16);
  value[3] = (unsigned char)(number >> 24);
}

static void store_u64(unsigned char *value, uint64_t number) {
  store_u32(value, (uint32_t)number);
  store_u32(value + 4, (uint32_t)(number >> 32));
}

static int fixed_header(const unsigned char *packet, size_t size, uint16_t type) {
  return packet != NULL && size >= 12 && memcmp(packet, WIRE_MAGIC, sizeof(WIRE_MAGIC)) == 0 &&
      load_u16(packet + 8) == WIRE_VERSION && load_u16(packet + 10) == type;
}

static int fixed_release_header(const unsigned char *packet, size_t size) {
  uint16_t version;
  if (packet == NULL || size < 12 || memcmp(packet, WIRE_MAGIC, sizeof(WIRE_MAGIC)) != 0) return 0;
  version = load_u16(packet + 8);
  return (version == RELEASE_WIRE_VERSION || version == RELEASE_CLONE_WIRE_VERSION) &&
      load_u16(packet + 10) == FRAME_RELEASE;
}

static int check_seqpacket(int fd) {
  int type = 0;
  socklen_t length = sizeof(type);
  if (getsockopt(fd, SOL_SOCKET, SO_TYPE, &type, &length) != 0) return -1;
  if (length != sizeof(type) || type != SOCK_SEQPACKET) {
    errno = EPERM;
    return -1;
  }
  return 0;
}

static int get_peer(int fd, struct ucred *peer) {
  socklen_t length = sizeof(*peer);
  if (getsockopt(fd, SOL_SOCKET, SO_PEERCRED, peer, &length) != 0) return -1;
  if (length != sizeof(*peer)) {
    errno = EPROTO;
    return -1;
  }
  return 0;
}

static int pidfd_signal_zero(int fd) {
  return (int)syscall(SYS_pidfd_send_signal, fd, 0, NULL, 0);
}

static int pidfd_pid(int fd, pid_t *pid_out) {
  char path[64];
  int length = snprintf(path, sizeof(path), "/proc/self/fdinfo/%d", fd);
  if (length < 0 || (size_t)length >= sizeof(path)) {
    errno = EINVAL;
    return -1;
  }
  int info = open(path, O_RDONLY | O_CLOEXEC | O_NOFOLLOW);
  if (info < 0) return -1;
  char data[2048];
  ssize_t count;
  do {
    count = read(info, data, sizeof(data) - 1);
  } while (count < 0 && errno == EINTR);
  int saved_errno = errno;
  close(info);
  errno = saved_errno;
  if (count <= 0) return -1;
  data[count] = '\0';
  char *line = data;
  while (line != NULL && *line != '\0') {
    char *next = strchr(line, '\n');
    if (next != NULL) *next++ = '\0';
    if (strncmp(line, "Pid:", 4) == 0) {
      char *end = NULL;
      errno = 0;
      long value = strtol(line + 4, &end, 10);
      while (end != NULL && (*end == ' ' || *end == '\t')) ++end;
      if (errno != 0 || end == line + 4 || end == NULL || *end != '\0' || value <= 1 || value > INT32_MAX) {
        errno = EPROTO;
        return -1;
      }
      *pid_out = (pid_t)value;
      return 0;
    }
    line = next;
  }
  errno = EINVAL;
  return -1;
}

static int set_cloexec(int fd) {
  int flags = fcntl(fd, F_GETFD);
  if (flags < 0) return -1;
  return fcntl(fd, F_SETFD, flags | FD_CLOEXEC);
}

static int unset_cloexec(int fd) {
  int flags = fcntl(fd, F_GETFD);
  if (flags < 0) return -1;
  return fcntl(fd, F_SETFD, flags & ~FD_CLOEXEC);
}

static int send_packet(int fd, const unsigned char *packet, size_t size) {
  struct iovec iov = {.iov_base = (void *)packet, .iov_len = size};
  struct msghdr message;
  memset(&message, 0, sizeof(message));
  message.msg_iov = &iov;
  message.msg_iovlen = 1;
  ssize_t count;
  do {
    count = sendmsg(fd, &message, MSG_NOSIGNAL);
  } while (count < 0 && errno == EINTR);
  if (count < 0) return -1;
  if ((size_t)count != size) {
    errno = EIO;
    return -1;
  }
  return 0;
}

static void send_exec_failure(int error_number) {
  unsigned char packet[EXEC_FAILURE_SIZE];
  memset(packet, 0, sizeof(packet));
  memcpy(packet, WIRE_MAGIC, 8);
  store_u16(packet + 8, WIRE_VERSION);
  store_u16(packet + 10, FRAME_EXEC_FAILURE);
  store_u32(packet + 12, (uint32_t)(error_number > 0 ? error_number : EPERM));
  (void)send_packet(EXEC_STATUS_FD, packet, sizeof(packet));
}

static void send_clone_bootstrap_failure(uint32_t stage, int error_number) {
  unsigned char packet[CLONE_FAILURE_SIZE];
  memset(packet, 0, sizeof(packet));
  memcpy(packet, WIRE_MAGIC, 8);
  store_u16(packet + 8, CLONE_STATUS_WIRE_VERSION);
  store_u16(packet + 10, FRAME_CLONE_BOOTSTRAP_FAILURE);
  store_u32(packet + 12, stage);
  store_u32(packet + 16, (uint32_t)(error_number > 0 ? error_number : EPERM));
  (void)send_packet(EXEC_STATUS_FD, packet, sizeof(packet));
}

/* A clone release's read accepts the v3 clone family only, so the pre-clone
 * guards report in that family; the stage names the guard, never the caller. */
static void send_preclone_failure(const struct release_command *command, uint32_t stage, int error_number) {
  if (command->clone_mode) {
    send_clone_bootstrap_failure(stage, error_number);
  } else {
    send_exec_failure(error_number);
  }
}

static int receive_packet(int fd, unsigned char *packet, size_t capacity, size_t *size_out, int timeout_ms) {
  struct pollfd pfd = {.fd = fd, .events = POLLIN | POLLHUP | POLLERR};
  int ready;
  do {
    ready = poll(&pfd, 1, timeout_ms);
  } while (ready < 0 && errno == EINTR);
  if (ready <= 0) {
    if (ready == 0) errno = ETIMEDOUT;
    return -1;
  }
  unsigned char ancillary[CMSG_SPACE(sizeof(int) * 4)];
  struct iovec iov = {.iov_base = packet, .iov_len = capacity};
  struct msghdr message;
  memset(&message, 0, sizeof(message));
  message.msg_iov = &iov;
  message.msg_iovlen = 1;
  message.msg_control = ancillary;
  message.msg_controllen = sizeof(ancillary);
  ssize_t count;
  do {
    count = recvmsg(fd, &message, MSG_CMSG_CLOEXEC);
  } while (count < 0 && errno == EINTR);
  if (count < 0) return -1;
  int unexpected_fds[16];
  size_t unexpected_count = 0;
  int has_control = 0;
  for (struct cmsghdr *control = CMSG_FIRSTHDR(&message); control != NULL; control = CMSG_NXTHDR(&message, control)) {
    has_control = 1;
    if (control->cmsg_level == SOL_SOCKET && control->cmsg_type == SCM_RIGHTS && control->cmsg_len >= CMSG_LEN(sizeof(int))) {
      size_t number = (control->cmsg_len - CMSG_LEN(0)) / sizeof(int);
      int *received = (int *)CMSG_DATA(control);
      for (size_t index = 0; index < number; ++index) {
        if (unexpected_count < sizeof(unexpected_fds) / sizeof(unexpected_fds[0])) unexpected_fds[unexpected_count++] = received[index];
        else close(received[index]);
      }
    }
  }
  for (size_t index = 0; index < unexpected_count; ++index) close(unexpected_fds[index]);
  if (has_control || unexpected_count != 0 || (message.msg_flags & (MSG_TRUNC | MSG_CTRUNC)) != 0 || count == 0 || (size_t)count > capacity) {
    errno = EPROTO;
    return -1;
  }
  *size_out = (size_t)count;
  return 0;
}

static void close_fd_array(int *fds, size_t count) {
  for (size_t index = 0; index < count; ++index) close(fds[index]);
}

static int receive_release_packet(int fd, unsigned char *packet, size_t capacity,
    size_t *size_out, int release_fds[RELEASE_FD_COUNT]) {
  struct pollfd pfd = {.fd = fd, .events = POLLIN | POLLHUP | POLLERR};
  int ready;
  do {
    ready = poll(&pfd, 1, USERNS_WAIT_MS);
  } while (ready < 0 && errno == EINTR);
  if (ready <= 0) {
    if (ready == 0) errno = ETIMEDOUT;
    return -1;
  }
  unsigned char ancillary[CMSG_SPACE(sizeof(int) * 16)];
  struct iovec iov = {.iov_base = packet, .iov_len = capacity};
  struct msghdr message;
  memset(&message, 0, sizeof(message));
  message.msg_iov = &iov;
  message.msg_iovlen = 1;
  message.msg_control = ancillary;
  message.msg_controllen = sizeof(ancillary);
  ssize_t count;
  do {
    count = recvmsg(fd, &message, MSG_CMSG_CLOEXEC);
  } while (count < 0 && errno == EINTR);
  if (count < 0) return -1;

  int received[16];
  size_t received_count = 0;
  size_t control_count = 0;
  size_t rights_messages = 0;
  int invalid_control = 0;
  for (struct cmsghdr *control = CMSG_FIRSTHDR(&message); control != NULL; control = CMSG_NXTHDR(&message, control)) {
    ++control_count;
    if (control->cmsg_level != SOL_SOCKET || control->cmsg_type != SCM_RIGHTS || control->cmsg_len < CMSG_LEN(0)) {
      invalid_control = 1;
      continue;
    }
    ++rights_messages;
    size_t number = (control->cmsg_len - CMSG_LEN(0)) / sizeof(int);
    int *descriptors = (int *)CMSG_DATA(control);
    for (size_t index = 0; index < number; ++index) {
      if (received_count < sizeof(received) / sizeof(received[0])) received[received_count++] = descriptors[index];
      else close(descriptors[index]);
    }
  }
  if (invalid_control || control_count != 1 || rights_messages != 1 || received_count != RELEASE_FD_COUNT ||
      (message.msg_flags & (MSG_TRUNC | MSG_CTRUNC)) != 0 || count == 0 || (size_t)count > capacity) {
    close_fd_array(received, received_count);
    errno = EPROTO;
    return -1;
  }
  for (size_t index = 0; index < RELEASE_FD_COUNT; ++index) release_fds[index] = received[index];
  *size_out = (size_t)count;
  return 0;
}

static int validate_stdio_pipe(int fd, int expected_access, struct stat *identity) {
  int descriptor_flags = fcntl(fd, F_GETFD);
  int status_flags = fcntl(fd, F_GETFL);
  if (fd < 3 || descriptor_flags < 0 || (descriptor_flags & FD_CLOEXEC) == 0 || status_flags < 0 ||
      (status_flags & O_ACCMODE) != expected_access || fstat(fd, identity) != 0 || !S_ISFIFO(identity->st_mode)) {
    errno = EPERM;
    return -1;
  }
  return 0;
}

static int validate_owner_pipe(int fd, struct stat *identity) {
  int descriptor_flags = fcntl(fd, F_GETFD);
  int status_flags = fcntl(fd, F_GETFL);
  if (fd < 3 || descriptor_flags < 0 || (descriptor_flags & FD_CLOEXEC) == 0 || status_flags < 0 ||
      (status_flags & O_ACCMODE) != O_RDONLY || (status_flags & O_PATH) != 0 ||
      fstat(fd, identity) != 0 || !S_ISFIFO(identity->st_mode)) {
    /* A verified the host-UID/GID ownership before SCM_RIGHTS transfer. Inside
     * this B-only namespace A's host ID is intentionally unmapped. */
    errno = EPERM;
    return -1;
  }
  return 0;
}

static int install_native_stdio(int pipe_fds[RELEASE_STDIO_FD_COUNT]) {
  for (int target = STDIN_FILENO; target <= STDERR_FILENO; ++target) {
    if (pipe_fds[target] < 3 || dup2(pipe_fds[target], target) < 0) return -1;
  }
  int close_error = 0;
  for (size_t index = 0; index < RELEASE_STDIO_FD_COUNT; ++index) {
    if (close(pipe_fds[index]) != 0) close_error = 1;
    pipe_fds[index] = -1;
  }
  if (close_error) return -1;
  return 0;
}

static int wait_peer_eof(int fd, pid_t owner_pid, int owner_pidfd, int timeout_ms) {
  uint64_t deadline;
  struct timespec now;
  if (clock_gettime(CLOCK_MONOTONIC, &now) != 0) return -1;
  deadline = (uint64_t)now.tv_sec * 1000u + (uint64_t)now.tv_nsec / 1000000u + (uint64_t)timeout_ms;
  for (;;) {
    if (getppid() != owner_pid || pidfd_signal_zero(owner_pidfd) != 0) {
      errno = ESRCH;
      return -1;
    }
    if (clock_gettime(CLOCK_MONOTONIC, &now) != 0) return -1;
    uint64_t current = (uint64_t)now.tv_sec * 1000u + (uint64_t)now.tv_nsec / 1000000u;
    if (current >= deadline) {
      errno = ETIMEDOUT;
      return -1;
    }
    int remaining = (int)(deadline - current);
    if (remaining > 100) remaining = 100;
    struct pollfd fds[2] = {
      {.fd = fd, .events = POLLIN | POLLHUP | POLLERR},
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
    if (fds[0].revents & POLLIN) {
      unsigned char byte;
      ssize_t count = recv(fd, &byte, sizeof(byte), MSG_DONTWAIT | MSG_PEEK);
      if (count > 0) {
        errno = EPROTO;
        return -1;
      }
      if (count < 0 && errno != EAGAIN && errno != EWOULDBLOCK && errno != EINTR) return -1;
      if (count == 0 && (fds[0].revents & POLLHUP)) return 0;
    }
    if (fds[0].revents & POLLHUP) return 0;
    if (fds[0].revents & POLLERR) {
      errno = EIO;
      return -1;
    }
  }
}

static int check_parent(pid_t owner_pid, int owner_pidfd) {
  if (getppid() != owner_pid) {
    errno = ESRCH;
    return -1;
  }
  return pidfd_signal_zero(owner_pidfd);
}

/* After B drop, signal-zero against A's pidfd is not permitted. Polling the
 * retained CLOEXEC pidfd is passive and needs no signal permission. */
static int check_owner_after_drop(pid_t owner_pid, int owner_pidfd) {
  if (getppid() != owner_pid) {
    errno = ESRCH;
    return -1;
  }
  struct pollfd owner = {.fd = owner_pidfd, .events = POLLIN | POLLHUP | POLLERR};
  int ready;
  do {
    ready = poll(&owner, 1, 0);
  } while (ready < 0 && errno == EINTR);
  if (ready < 0) return -1;
  if (ready != 0 || owner.revents != 0) {
    errno = ESRCH;
    return -1;
  }
  return 0;
}

static int check_exec_guard(pid_t owner_pid, int owner_pidfd, int owner_pipe_fd,
    int exec_status_fd, uint64_t lease_deadline_ns) {
  struct timespec now;
  if (lease_deadline_ns == 0 || clock_gettime(CLOCK_MONOTONIC, &now) != 0) return -1;
  if (now.tv_sec < 0 || now.tv_nsec < 0 || now.tv_nsec >= 1000000000L ||
      (uint64_t)now.tv_sec > (UINT64_MAX - (uint64_t)now.tv_nsec) / UINT64_C(1000000000)) {
    errno = EINVAL;
    return -1;
  }
  uint64_t current_ns = (uint64_t)now.tv_sec * UINT64_C(1000000000) + (uint64_t)now.tv_nsec;
  if (current_ns >= lease_deadline_ns) {
    errno = ETIMEDOUT;
    return -1;
  }
  if (check_owner_after_drop(owner_pid, owner_pidfd) != 0) return -1;

  struct pollfd owner_pipe = {.fd = owner_pipe_fd, .events = POLLIN | POLLHUP | POLLERR};
  int ready;
  do {
    ready = poll(&owner_pipe, 1, 0);
  } while (ready < 0 && errno == EINTR);
  if (ready < 0) return -1;
  if (ready != 0 || owner_pipe.revents != 0) {
    errno = ECANCELED;
    return -1;
  }

  unsigned char unexpected;
  ssize_t count;
  do {
    count = recv(exec_status_fd, &unexpected, sizeof(unexpected), MSG_PEEK | MSG_DONTWAIT);
  } while (count < 0 && errno == EINTR);
  if (count >= 0) {
    errno = ECANCELED;
    return -1;
  }
  if (errno == EAGAIN || errno == EWOULDBLOCK) return 0;
  return -1;
}

static int read_span(const unsigned char *body, size_t size, size_t *position,
    struct byte_span *span, uint32_t *total) {
  if (*position > size || size - *position < 4) return -1;
  uint32_t length = load_u32(body + *position);
  *position += 4;
  if (length > MAX_COMMAND_STRING || (size_t)length > size - *position) return -1;
  const unsigned char *value = body + *position;
  if (memchr(value, 0, length) != NULL) return -1;
  if (*total > MAX_RELEASE_SIZE - RELEASE_HEADER_SIZE - length) return -1;
  *total += length;
  span->data = value;
  span->length = length;
  *position += length;
  return 0;
}

static int read_count(const unsigned char *body, size_t size, size_t *position, uint32_t *count) {
  if (*position > size || size - *position < 4) return -1;
  *count = load_u32(body + *position);
  *position += 4;
  return 0;
}

static char *span_string(const struct byte_span *span) {
  char *value = (char *)malloc((size_t)span->length + 1);
  if (value == NULL) return NULL;
  memcpy(value, span->data, span->length);
  value[span->length] = '\0';
  return value;
}

static int read_release(pid_t owner_pid, int owner_pidfd, struct owner_config *config,
    unsigned char *token, unsigned char **packet_out, size_t *packet_size_out,
    struct release_command *command) {
  (void)config;
  unsigned char *packet = (unsigned char *)malloc(MAX_RELEASE_SIZE + 1);
  if (packet == NULL) return -1;
  size_t packet_size = 0;
  int release_fds[RELEASE_FD_COUNT] = {-1, -1, -1, -1};
  if (receive_release_packet(RELEASE_FD, packet, MAX_RELEASE_SIZE + 1, &packet_size, release_fds) != 0) {
    free(packet);
    return -1;
  }
  if (packet_size < RELEASE_HEADER_SIZE || packet_size > MAX_RELEASE_SIZE ||
      !fixed_release_header(packet, packet_size) ||
      load_u32(packet + 44) != packet_size - RELEASE_HEADER_SIZE ||
      load_u32(packet + 48) != RELEASE_FD_COUNT) goto invalid;
  uint16_t release_version = load_u16(packet + 8);
  uint64_t lease_deadline_ns = load_u64(packet + 52);
  if (lease_deadline_ns == 0) goto invalid;
  struct stat pipe_stat[RELEASE_STDIO_FD_COUNT];
  struct stat owner_pipe_stat;
  if (validate_stdio_pipe(release_fds[0], O_RDONLY, &pipe_stat[0]) != 0 ||
      validate_stdio_pipe(release_fds[1], O_WRONLY, &pipe_stat[1]) != 0 ||
      validate_stdio_pipe(release_fds[2], O_WRONLY, &pipe_stat[2]) != 0 ||
      validate_owner_pipe(release_fds[3], &owner_pipe_stat) != 0) goto invalid;
  for (size_t index = 0; index < RELEASE_STDIO_FD_COUNT; ++index) {
    for (size_t prior = 0; prior < index; ++prior) {
      if (pipe_stat[index].st_dev == pipe_stat[prior].st_dev && pipe_stat[index].st_ino == pipe_stat[prior].st_ino) goto invalid;
    }
    if (pipe_stat[index].st_dev == owner_pipe_stat.st_dev && pipe_stat[index].st_ino == owner_pipe_stat.st_ino) goto invalid;
  }
  unsigned difference = 0;
  for (size_t index = 0; index < 32; ++index) difference |= (unsigned)(packet[12 + index] ^ token[index]);
  if (difference != 0) {
    errno = EACCES;
    goto invalid;
  }

  const unsigned char *body = packet + RELEASE_HEADER_SIZE;
  size_t body_size = packet_size - RELEASE_HEADER_SIZE;
  size_t position = 0;
  uint32_t total = 0;
  if (read_span(body, body_size, &position, &command->path, &total) != 0 ||
      command->path.length == 0 || command->path.length > MAX_COMMAND_STRING ||
      command->path.data[0] != '/' ||
      (command->path.length == 1 && command->path.data[0] == '/')) goto invalid;
  if (read_count(body, body_size, &position, &command->argc) != 0 ||
      command->argc == 0 || command->argc > MAX_COMMAND_VECTOR) goto invalid;
  for (uint32_t index = 0; index < command->argc; ++index) {
    if (read_span(body, body_size, &position, &command->argv[index], &total) != 0 || command->argv[index].length == 0) goto invalid;
  }
  if (read_count(body, body_size, &position, &command->envc) != 0 || command->envc > MAX_COMMAND_VECTOR) goto invalid;
  for (uint32_t index = 0; index < command->envc; ++index) {
    struct byte_span *entry = &command->env[index];
    if (read_span(body, body_size, &position, entry, &total) != 0) goto invalid;
    const unsigned char *equals = (const unsigned char *)memchr(entry->data, '=', entry->length);
    if (equals == NULL || equals == entry->data) goto invalid;
    size_t key_length = (size_t)(equals - entry->data);
    for (uint32_t prior = 0; prior < index; ++prior) {
      const unsigned char *prior_equals = (const unsigned char *)memchr(command->env[prior].data, '=', command->env[prior].length);
      if (prior_equals == NULL) goto invalid;
      size_t prior_key_length = (size_t)(prior_equals - command->env[prior].data);
      if (key_length == prior_key_length && memcmp(entry->data, command->env[prior].data, key_length) == 0) goto invalid;
    }
  }
  if (read_span(body, body_size, &position, &command->cwd, &total) != 0 ||
      command->cwd.length == 0 || command->cwd.data[0] != '/') goto invalid;
  command->clone_mode = release_version == RELEASE_CLONE_WIRE_VERSION;
  if (command->clone_mode) {
    uint32_t clone_size = 0;
    if (read_count(body, body_size, &position, &clone_size) != 0 || clone_size == 0 ||
        (size_t)clone_size != body_size - position || memchr(body + position, 0, clone_size) != NULL ||
        body[position] != '{') goto invalid;
    command->clone_grant = body + position;
    command->clone_grant_size = clone_size;
    position += clone_size;
  }
  if (position != body_size) goto invalid;
  if (check_parent(owner_pid, owner_pidfd) != 0) goto invalid;
  if (wait_peer_eof(RELEASE_FD, owner_pid, owner_pidfd, USERNS_WAIT_MS) != 0) goto invalid;
  /* RELEASE is the only source of command-specific descriptors after the
   * fixed trusted image opens. Accept exactly three distinct FIFO stdio ends
   * in their required directions plus one distinct read-only owner FIFO;
   * cgroup control files are not in this list and are rejected before
   * exec_as_b drops credentials. */
  for (size_t index = 0; index < RELEASE_STDIO_FD_COUNT; ++index) command->stdio_fds[index] = release_fds[index];
  command->owner_pipe_fd = release_fds[3];
  command->lease_deadline_ns = lease_deadline_ns;
  command->release_version = release_version;
  *packet_out = packet;
  *packet_size_out = packet_size;
  return 0;

invalid:
  close_fd_array(release_fds, RELEASE_FD_COUNT);
  memset(packet, 0, packet_size);
  free(packet);
  errno = EPROTO;
  return -1;
}

#endif
