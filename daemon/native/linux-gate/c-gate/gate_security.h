/*
 * Trusted image pinning, procfs FD/thread census, B-credential drop and
 * credential-fact verification for the static Linux/amd64 A gate.
 * Included by gate.c as part of the single static translation unit.
 */
#ifndef SYMMETRY_LINUX_GATE_SECURITY_H
#define SYMMETRY_LINUX_GATE_SECURITY_H

static int clone_bootstrap_image_fd = -1;
static int clone_git_image_fd = -1;
static struct stat clone_bootstrap_image_stat;

static int verify_root_directory(const char *path) {
  int fd = open(path, O_RDONLY | O_DIRECTORY | O_CLOEXEC | O_NOFOLLOW);
  if (fd < 0) return -1;
  struct stat st;
  int valid = fstat(fd, &st) == 0 && S_ISDIR(st.st_mode) && st.st_uid == 0 && st.st_gid == 0 &&
      (st.st_mode & 0022) == 0;
  int saved_errno = errno;
  close(fd);
  errno = valid ? saved_errno : EPERM;
  return valid ? 0 : -1;
}

static int verify_amd64_elf_fd(int fd, int require_static) {
  Elf64_Ehdr header;
  ssize_t count;
  do {
    count = pread(fd, &header, sizeof(header), 0);
  } while (count < 0 && errno == EINTR);
  if (count != (ssize_t)sizeof(header) || memcmp(header.e_ident, ELFMAG, SELFMAG) != 0 ||
      header.e_ident[EI_CLASS] != ELFCLASS64 || header.e_ident[EI_DATA] != ELFDATA2LSB ||
      header.e_machine != EM_X86_64 || header.e_phentsize != sizeof(Elf64_Phdr) || header.e_phnum > 128) {
    errno = ENOEXEC;
    return -1;
  }
  for (uint16_t index = 0; index < header.e_phnum; ++index) {
    Elf64_Phdr program;
    off_t offset = (off_t)header.e_phoff + (off_t)index * (off_t)header.e_phentsize;
    do {
      count = pread(fd, &program, sizeof(program), offset);
    } while (count < 0 && errno == EINTR);
    if (count != (ssize_t)sizeof(program)) {
      errno = ENOEXEC;
      return -1;
    }
    if (require_static && program.p_type == PT_INTERP) {
      errno = ENOEXEC;
      return -1;
    }
  }
  return 0;
}

static int open_trusted_image_at(int directory_fd, const char *name, int require_static) {
  int fd = openat(directory_fd, name, O_RDONLY | O_CLOEXEC | O_NOFOLLOW);
  if (fd < 0) return -1;
  struct stat st;
  if (fstat(fd, &st) != 0 || !S_ISREG(st.st_mode) || st.st_uid != 0 || st.st_gid != 0 ||
      (st.st_mode & 06022) != 0 || (st.st_mode & 0111) == 0 || st.st_nlink != 1 ||
      verify_amd64_elf_fd(fd, require_static) != 0) {
    int saved_errno = errno == 0 ? EPERM : errno;
    close(fd);
    errno = saved_errno;
    return -1;
  }
  return fd;
}

static int open_clone_bootstrap_images(void) {
  const char *trusted_directories[] = {"/usr", "/usr/libexec", "/usr/libexec/symmetry", "/usr/bin"};
  for (size_t index = 0; index < sizeof(trusted_directories) / sizeof(trusted_directories[0]); ++index) {
    if (verify_root_directory(trusted_directories[index]) != 0) return -1;
  }
  int symmetry = open("/usr/libexec/symmetry", O_RDONLY | O_DIRECTORY | O_CLOEXEC | O_NOFOLLOW);
  if (symmetry < 0) return -1;
  clone_bootstrap_image_fd = open_trusted_image_at(symmetry, "symmetry-linux-clone-bootstrap", 1);
  int saved_errno = errno;
  close(symmetry);
  errno = saved_errno;
  if (clone_bootstrap_image_fd < 0 || fstat(clone_bootstrap_image_fd, &clone_bootstrap_image_stat) != 0) return -1;
  int bin = open("/usr/bin", O_RDONLY | O_DIRECTORY | O_CLOEXEC | O_NOFOLLOW);
  if (bin < 0) return -1;
  clone_git_image_fd = open_trusted_image_at(bin, "git", 0);
  saved_errno = errno;
  close(bin);
  errno = saved_errno;
  if (clone_git_image_fd < 0) return -1;
  return 0;
}

static int open_native_image(const struct byte_span *path, struct stat *status) {
  char *filename = span_string(path);
  if (filename == NULL) {
    errno = ENOMEM;
    return -1;
  }
  int fd = open(filename, O_RDONLY | O_CLOEXEC | O_NOFOLLOW);
  int saved_errno = errno;
  free(filename);
  errno = saved_errno;
  if (fd < 0) return -1;
  if (fstat(fd, status) != 0 || !S_ISREG(status->st_mode) || (status->st_mode & 0111) == 0) {
    int error_number = errno == 0 ? EACCES : errno;
    close(fd);
    errno = error_number;
    return -1;
  }
  unsigned char elf[20];
  ssize_t count;
  do {
    count = pread(fd, elf, sizeof(elf), 0);
  } while (count < 0 && errno == EINTR);
  uint16_t expected_machine;
#if defined(__x86_64__)
  expected_machine = EM_X86_64;
#else
#error "the Linux A gate supports only amd64"
#endif
  if (count != (ssize_t)sizeof(elf) || memcmp(elf, "\177ELF", 4) != 0 || elf[4] != 2 || elf[5] != 1 ||
      load_u16(elf + 18) != expected_machine || (load_u16(elf + 16) != 2 && load_u16(elf + 16) != 3)) {
    close(fd);
    errno = ENOEXEC;
    return -1;
  }
  return fd;
}

static int check_zero_groups(void) {
  int count = getgroups(0, NULL);
  return count == 0 ? 0 : -1;
}

static int parse_proc_numeric_name(const char *name, long minimum, long *value_out) {
  if (name[0] < '0' || name[0] > '9') {
    errno = EPROTO;
    return -1;
  }
  char *end = NULL;
  errno = 0;
  long value = strtol(name, &end, 10);
  if (errno != 0 || end == name || *end != '\0' || value < minimum || value > INT32_MAX) {
    errno = EPROTO;
    return -1;
  }
  *value_out = value;
  return 0;
}

static int verify_single_threaded(void) {
  DIR *tasks = opendir("/proc/self/task");
  if (tasks == NULL) return -1;
  int result = 0;
  int task_count = 0;
  struct dirent *entry;
  for (;;) {
    errno = 0;
    entry = readdir(tasks);
    if (entry == NULL) {
      if (errno != 0) result = -1;
      break;
    }
    if (strcmp(entry->d_name, ".") == 0 || strcmp(entry->d_name, "..") == 0) continue;
    long tid;
    if (parse_proc_numeric_name(entry->d_name, 1, &tid) != 0 || tid != (long)getpid() || ++task_count != 1) {
      errno = EPERM;
      result = -1;
      break;
    }
  }
  if (result == 0 && task_count != 1) {
    errno = EPERM;
    result = -1;
  }
  int saved_errno = errno;
  if (closedir(tasks) != 0 && result == 0) {
    result = -1;
    saved_errno = errno;
  }
  errno = saved_errno;
  return result;
}

static int reject_unexpected_inherited_fds(void) {
  /* execve starts this static gate as one thread, and it creates no threads
   * before this census. That keeps the FD table stable while procfs is read. */
  if (verify_single_threaded() != 0) return -1;
  DIR *directory = opendir("/proc/self/fd");
  if (directory == NULL) return -1;
  int directory_fd = dirfd(directory);
  if (directory_fd != IMAGE_FD) {
    int saved_errno = EPROTO;
    closedir(directory);
    errno = saved_errno;
    return -1;
  }
  int result = 0;
  struct dirent *entry;
  for (;;) {
    errno = 0;
    entry = readdir(directory);
    if (entry == NULL) {
      if (errno != 0) result = -1;
      break;
    }
    if (strcmp(entry->d_name, ".") == 0 || strcmp(entry->d_name, "..") == 0) continue;
    long descriptor;
    if (parse_proc_numeric_name(entry->d_name, 0, &descriptor) != 0) {
      result = -1;
      break;
    }
    if (descriptor != directory_fd && descriptor > EXEC_STATUS_FD) {
      errno = EPERM;
      result = -1;
      break;
    }
  }
  int saved_errno = errno;
  if (closedir(directory) != 0 && result == 0) {
    result = -1;
    saved_errno = errno;
  }
  errno = saved_errno;
  return result;
}

static int set_capabilities_zero(void) {
  struct __user_cap_header_struct header = {
    .version = _LINUX_CAPABILITY_VERSION_3,
    .pid = 0,
  };
  struct __user_cap_data_struct data[2];
  memset(data, 0, sizeof(data));
  return (int)syscall(SYS_capset, &header, data);
}

static int drop_capability_bounding_set(void) {
  int fd = open("/proc/sys/kernel/cap_last_cap", O_RDONLY | O_CLOEXEC | O_NOFOLLOW);
  if (fd < 0) return -1;
  char data[32];
  ssize_t count;
  do {
    count = read(fd, data, sizeof(data) - 1);
  } while (count < 0 && errno == EINTR);
  int saved_errno = errno;
  close(fd);
  errno = saved_errno;
  if (count <= 0) return -1;
  data[count] = '\0';
  char *end = NULL;
  errno = 0;
  long last = strtol(data, &end, 10);
  if (errno != 0 || end == data || last < 0 || last > 63) {
    errno = EINVAL;
    return -1;
  }
  for (long capability = 0; capability <= last; ++capability) {
    if (prctl(PR_CAPBSET_DROP, capability, 0, 0, 0) != 0) return -1;
  }
  return 0;
}

static int read_self_status(void) {
  int fd = open("/proc/self/status", O_RDONLY | O_CLOEXEC | O_NOFOLLOW);
  if (fd < 0) return -1;
  char data[16384];
  ssize_t count;
  do {
    count = read(fd, data, sizeof(data) - 1);
  } while (count < 0 && errno == EINTR);
  int saved_errno = errno;
  close(fd);
  errno = saved_errno;
  if (count <= 0 || count >= (ssize_t)sizeof(data) - 1) return -1;
  data[count] = '\0';
  int seen = 0;
  char *save = NULL;
  for (char *line = strtok_r(data, "\n", &save); line != NULL; line = strtok_r(NULL, "\n", &save)) {
    if (strncmp(line, "Uid:", 4) == 0 || strncmp(line, "Gid:", 4) == 0) {
      int is_uid = line[0] == 'U';
      char *cursor = line + 4;
      // /proc/self/status reports IDs in the gate's user namespace. The
      // fixed map binds namespace ID 1 to host BUID/BGID.
      uint32_t expected = 1;
      for (int index = 0; index < 4; ++index) {
        while (*cursor == ' ' || *cursor == '\t') ++cursor;
        if (*cursor < '0' || *cursor > '9') return -1;
        errno = 0;
        char *end = NULL;
        unsigned long value = strtoul(cursor, &end, 10);
        if (errno != 0 || end == cursor || value != expected) return -1;
        cursor = end;
      }
      if (is_uid) seen |= 1;
      else seen |= 2;
    } else if (strncmp(line, "Groups:", 7) == 0) {
      char *cursor = line + 7;
      while (*cursor == ' ' || *cursor == '\t') ++cursor;
      if (*cursor != '\0') return -1;
      seen |= 4;
    } else if (strncmp(line, "CapEff:", 7) == 0 || strncmp(line, "CapPrm:", 7) == 0 ||
        strncmp(line, "CapInh:", 7) == 0 || strncmp(line, "CapBnd:", 7) == 0 ||
        strncmp(line, "CapAmb:", 7) == 0) {
      char *cursor = line + 7;
      while (*cursor == ' ' || *cursor == '\t') ++cursor;
      if (*cursor != '0') return -1;
      ++cursor;
      while (*cursor == '0') ++cursor;
      if (*cursor != '\0') return -1;
      if (strncmp(line, "CapEff:", 7) == 0) seen |= 8;
      if (strncmp(line, "CapPrm:", 7) == 0) seen |= 16;
      if (strncmp(line, "CapInh:", 7) == 0) seen |= 32;
      if (strncmp(line, "CapBnd:", 7) == 0) seen |= 64;
      if (strncmp(line, "CapAmb:", 7) == 0) seen |= 128;
    } else if (strncmp(line, "NoNewPrivs:", 11) == 0) {
      char *cursor = line + 11;
      while (*cursor == ' ' || *cursor == '\t') ++cursor;
      if (*cursor != '1' || cursor[1] != '\0') return -1;
      seen |= 256;
    }
  }
  if (seen != 511) {
    errno = EPERM;
    return -1;
  }
  return 0;
}

static int drop_to_b(void) {
  if (check_zero_groups() != 0 || drop_capability_bounding_set() != 0 ||
      prctl(PR_SET_KEEPCAPS, 0, 0, 0, 0) != 0 ||
      setresgid(1, 1, 1) != 0 || setresuid(1, 1, 1) != 0 ||
      prctl(PR_SET_DUMPABLE, 0, 0, 0, 0) != 0 || set_capabilities_zero() != 0) return -1;
#ifdef PR_CAP_AMBIENT
  if (prctl(PR_CAP_AMBIENT, PR_CAP_AMBIENT_CLEAR_ALL, 0, 0, 0) != 0 && errno != EINVAL) return -1;
#endif
  if (prctl(PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0) != 0) return -1;
  uid_t ruid, euid, suid;
  gid_t rgid, egid, sgid;
  if (getresuid(&ruid, &euid, &suid) != 0 || ruid != 1 || euid != 1 || suid != 1 ||
      getresgid(&rgid, &egid, &sgid) != 0 || rgid != 1 || egid != 1 || sgid != 1 ||
      check_zero_groups() != 0 || read_self_status() != 0) return -1;
  return 0;
}

/* Re-derives the first unsatisfied credential fact in drop_to_b's own order;
 * read-only, it only selects the stage label. */
static uint32_t classify_drop_failure(void) {
  int groups = getgroups(0, NULL);
  if (groups < 0) return 0;
  if (groups != 0) return CLONE_FAILURE_GATE_DROP_GROUPS_STAGE;
  for (long capability = 0; capability <= 63; ++capability) {
    int bounded = prctl(PR_CAPBSET_READ, capability, 0, 0, 0);
    if (bounded == 1) return CLONE_FAILURE_GATE_DROP_BOUNDING_SET_STAGE;
    if (bounded < 0 && errno != EINVAL) return 0;
  }
  uid_t ruid, euid, suid;
  gid_t rgid, egid, sgid;
  if (getresuid(&ruid, &euid, &suid) != 0 || getresgid(&rgid, &egid, &sgid) != 0) return 0;
  if (ruid != 1 || euid != 1 || suid != 1 || rgid != 1 || egid != 1 || sgid != 1) {
    return CLONE_FAILURE_GATE_DROP_CREDENTIALS_STAGE;
  }
  struct __user_cap_header_struct header = {
    .version = _LINUX_CAPABILITY_VERSION_3,
    .pid = 0,
  };
  struct __user_cap_data_struct data[2];
  memset(data, 0, sizeof(data));
  if (syscall(SYS_capget, &header, data) != 0) return 0;
  for (int index = 0; index < 2; ++index) {
    if (data[index].effective != 0 || data[index].permitted != 0 || data[index].inheritable != 0) {
      return CLONE_FAILURE_GATE_DROP_CAPABILITIES_STAGE;
    }
  }
#ifdef PR_CAP_AMBIENT
  for (long capability = 0; capability <= 63; ++capability) {
    int ambient = prctl(PR_CAP_AMBIENT, PR_CAP_AMBIENT_IS_SET, capability, 0, 0);
    if (ambient == 1) return CLONE_FAILURE_GATE_DROP_AMBIENT_STAGE;
    if (ambient < 0 && errno != EINVAL) return 0;
  }
#endif
  if (prctl(PR_GET_NO_NEW_PRIVS, 0, 0, 0, 0) != 1) return CLONE_FAILURE_GATE_DROP_NO_NEW_PRIVS_STAGE;
  if (read_self_status() != 0) return CLONE_FAILURE_GATE_DROP_STATUS_STAGE;
  return 0;
}

#endif
