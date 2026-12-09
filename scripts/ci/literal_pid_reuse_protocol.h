#ifndef SYMMETRY_LITERAL_PID_REUSE_PROTOCOL_H
#define SYMMETRY_LITERAL_PID_REUSE_PROTOCOL_H

#include <errno.h>
#include <fcntl.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <sys/types.h>
#include <unistd.h>

#define MAX_JSON 16384
#define MAX_TOKENS 512
#define MAX_PATH 2048
#define MAX_TEXT 256

enum token_type { TOK_OBJECT, TOK_STRING, TOK_PRIMITIVE };

struct token {
  enum token_type type;
  size_t start;
  size_t end;
  size_t next;
  int parent;
};

struct parser {
  const char *text;
  size_t length;
  size_t cursor;
  struct token tokens[MAX_TOKENS];
  size_t count;
};

struct request {
  char run_id[MAX_TEXT];
  char claim_id[MAX_TEXT];
  char old_identity_sha256[65];
  char boot_id[37];
  char leaf_parent_path[MAX_PATH];
  char leaf_name[MAX_TEXT];
  uint64_t generation;
  uint64_t runtime_epoch;
  uint64_t pid_namespace_device;
  uint64_t pid_namespace_inode;
  uint64_t leaf_mount_id;
  uint64_t leaf_parent_device;
  uint64_t leaf_parent_inode;
  uint64_t leaf_device;
  uint64_t leaf_inode;
  pid_t dead_target_pid;
};

struct cleanup_request {
  char run_id[MAX_TEXT];
  char replacement_identity_sha256[65];
  uint64_t generation;
  pid_t replacement_pid;
};

struct cleanup_acknowledgement {
  char run_id[MAX_TEXT];
  uint64_t generation;
};

struct live_child {
  pid_t pid;
  int pidfd;
  char identity_sha256[65];
};

struct sha256_state {
  uint32_t h[8];
  uint64_t bits;
  unsigned char block[64];
  size_t used;
};

static const uint32_t sha256_k[64] = {
    0x428a2f98, 0x71374491, 0xb5c0fbcf, 0xe9b5dba5, 0x3956c25b, 0x59f111f1,
    0x923f82a4, 0xab1c5ed5, 0xd807aa98, 0x12835b01, 0x243185be, 0x550c7dc3,
    0x72be5d74, 0x80deb1fe, 0x9bdc06a7, 0xc19bf174, 0xe49b69c1, 0xefbe4786,
    0x0fc19dc6, 0x240ca1cc, 0x2de92c6f, 0x4a7484aa, 0x5cb0a9dc, 0x76f988da,
    0x983e5152, 0xa831c66d, 0xb00327c8, 0xbf597fc7, 0xc6e00bf3, 0xd5a79147,
    0x06ca6351, 0x14292967, 0x27b70a85, 0x2e1b2138, 0x4d2c6dfc, 0x53380d13,
    0x650a7354, 0x766a0abb, 0x81c2c92e, 0x92722c85, 0xa2bfe8a1, 0xa81a664b,
    0xc24b8b70, 0xc76c51a3, 0xd192e819, 0xd6990624, 0xf40e3585, 0x106aa070,
    0x19a4c116, 0x1e376c08, 0x2748774c, 0x34b0bcb5, 0x391c0cb3, 0x4ed8aa4a,
    0x5b9cca4f, 0x682e6ff3, 0x748f82ee, 0x78a5636f, 0x84c87814, 0x8cc70208,
    0x90befffa, 0xa4506ceb, 0xbef9a3f7, 0xc67178f2};

static const char *errno_name(int error) {
  switch (error) {
    case EACCES: return "EACCES";
    case EALREADY: return "EALREADY";
    case EBUSY: return "EBUSY";
    case EEXIST: return "EEXIST";
    case EINVAL: return "EINVAL";
    case EIO: return "EIO";
    case ENOENT: return "ENOENT";
    case ENOSYS: return "ENOSYS";
    case EPERM: return "EPERM";
    case EPROTO: return "EPROTO";
    case ESRCH: return "ESRCH";
    case ESTALE: return "ESTALE";
    case ETIMEDOUT: return "ETIMEDOUT";
    case EXDEV: return "EXDEV";
    case EOVERFLOW: return "EOVERFLOW";
    default: return "UNKNOWN";
  }
}

static void fail(const char *stage, int error) {
  fprintf(stderr, "literal-pid-reuse-helper: stage=%s errno=%d (%s)\n",
          stage, error, errno_name(error));
  exit(1);
}

static int is_hex(const char *value, size_t length) {
  for (size_t i = 0; i < length; i++) {
    char c = value[i];
    if (!((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f'))) return 0;
  }
  return 1;
}

static int safe_component(const char *value) {
  if (!value[0] || strcmp(value, ".") == 0 || strcmp(value, "..") == 0) return 0;
  for (const unsigned char *p = (const unsigned char *)value; *p; p++) {
    if (!((*p >= 'a' && *p <= 'z') || (*p >= 'A' && *p <= 'Z') ||
          (*p >= '0' && *p <= '9') || *p == '_' || *p == '-' || *p == '.'))
      return 0;
  }
  return 1;
}

static void skip_ws(struct parser *p) {
  while (p->cursor < p->length &&
         (p->text[p->cursor] == ' ' || p->text[p->cursor] == '\n' ||
          p->text[p->cursor] == '\r' || p->text[p->cursor] == '\t'))
    p->cursor++;
}

static size_t add_token(struct parser *p, enum token_type type, size_t start,
                        int parent) {
  if (p->count >= MAX_TOKENS) fail("json-token-limit", E2BIG);
  size_t index = p->count++;
  p->tokens[index] = (struct token){.type = type,
                                    .start = start,
                                    .end = start,
                                    .next = index + 1,
                                    .parent = parent};
  return index;
}

static size_t parse_string(struct parser *p, int parent) {
  if (p->cursor >= p->length || p->text[p->cursor] != '"')
    fail("json-string", EINVAL);
  p->cursor++;
  size_t start = p->cursor;
  size_t index = add_token(p, TOK_STRING, start, parent);
  while (p->cursor < p->length && p->text[p->cursor] != '"') {
    unsigned char c = (unsigned char)p->text[p->cursor];
    if (c == '\\' || c < 0x20) fail("json-string-escape", EINVAL);
    p->cursor++;
  }
  if (p->cursor >= p->length) fail("json-string-end", EINVAL);
  p->tokens[index].end = p->cursor;
  p->cursor++;
  p->tokens[index].next = p->count;
  return index;
}

static size_t parse_value(struct parser *p, int parent, unsigned depth) {
  if (depth > 16) fail("json-depth", E2BIG);
  skip_ws(p);
  if (p->cursor >= p->length) fail("json-value", EINVAL);
  char c = p->text[p->cursor];
  if (c == '"') return parse_string(p, parent);
  if (c == '{') {
    size_t index = add_token(p, TOK_OBJECT, p->cursor, parent);
    p->cursor++;
    skip_ws(p);
    if (p->cursor < p->length && p->text[p->cursor] == '}') {
      p->cursor++;
      p->tokens[index].end = p->cursor;
      p->tokens[index].next = p->count;
      return index;
    }
    for (;;) {
      skip_ws(p);
      size_t key = parse_string(p, (int)index);
      (void)key;
      skip_ws(p);
      if (p->cursor >= p->length || p->text[p->cursor++] != ':')
        fail("json-colon", EINVAL);
      parse_value(p, (int)index, depth + 1);
      skip_ws(p);
      if (p->cursor >= p->length) fail("json-object-end", EINVAL);
      char separator = p->text[p->cursor++];
      if (separator == '}') break;
      if (separator != ',') fail("json-object-separator", EINVAL);
    }
    p->tokens[index].end = p->cursor;
    p->tokens[index].next = p->count;
    return index;
  }
  if (c == '[' || c == ']' || c == '}') fail("json-array-unsupported", EINVAL);
  size_t start = p->cursor;
  while (p->cursor < p->length && p->text[p->cursor] != ',' &&
         p->text[p->cursor] != '}' && p->text[p->cursor] != ']' &&
         p->text[p->cursor] != ' ' && p->text[p->cursor] != '\n' &&
         p->text[p->cursor] != '\r' && p->text[p->cursor] != '\t')
    p->cursor++;
  if (p->cursor == start) fail("json-primitive", EINVAL);
  size_t index = add_token(p, TOK_PRIMITIVE, start, parent);
  p->tokens[index].end = p->cursor;
  p->tokens[index].next = p->count;
  return index;
}

static size_t parse_json(struct parser *p) {
  skip_ws(p);
  size_t root = parse_value(p, -1, 0);
  skip_ws(p);
  if (p->cursor != p->length || p->tokens[root].type != TOK_OBJECT)
    fail("json-trailing-data", EINVAL);
  return root;
}

static int token_equals(const struct parser *p, size_t index, const char *value) {
  const struct token *t = &p->tokens[index];
  size_t length = strlen(value);
  return t->type == TOK_STRING && t->end - t->start == length &&
         memcmp(p->text + t->start, value, length) == 0;
}

static size_t optional_object_field(const struct parser *p, size_t object,
                                    const char *field) {
  if (object >= p->count || p->tokens[object].type != TOK_OBJECT)
    fail("json-object-required", EINVAL);
  size_t found = SIZE_MAX;
  for (size_t i = object + 1; i < p->tokens[object].next;) {
    size_t key = i;
    if (key + 1 >= p->tokens[object].next || p->tokens[key].parent != (int)object)
      fail("json-object-pair", EINVAL);
    size_t value = key + 1;
    if (token_equals(p, key, field)) {
      if (found != SIZE_MAX) fail("json-duplicate-key", EINVAL);
      found = value;
    }
    i = p->tokens[value].next;
  }
  return found;
}

static size_t object_field(const struct parser *p, size_t object,
                           const char *field) {
  size_t found = optional_object_field(p, object, field);
  if (found == SIZE_MAX) fail("json-required-field", EINVAL);
  return found;
}

static void copy_string(const struct parser *p, size_t token, char *out,
                        size_t capacity, const char *label) {
  const struct token *t = &p->tokens[token];
  size_t length = t->end - t->start;
  if (t->type != TOK_STRING || length == 0 || length >= capacity)
    fail(label, EINVAL);
  memcpy(out, p->text + t->start, length);
  out[length] = '\0';
}

static uint64_t token_uint(const struct parser *p, size_t token,
                           const char *label) {
  const struct token *t = &p->tokens[token];
  if (t->type != TOK_PRIMITIVE || t->end == t->start ||
      (t->end - t->start > 1 && p->text[t->start] == '0'))
    fail(label, EINVAL);
  uint64_t value = 0;
  for (size_t i = t->start; i < t->end; i++) {
    char c = p->text[i];
    if (c < '0' || c > '9' || value > (UINT64_MAX - (uint64_t)(c - '0')) / 10)
      fail(label, EINVAL);
    value = value * 10 + (uint64_t)(c - '0');
  }
  return value;
}

static void json_escape(const char *source, char *dest, size_t capacity) {
  size_t out = 0;
  for (const unsigned char *p = (const unsigned char *)source; *p; p++) {
    if (*p == '"' || *p == '\\') {
      if (out + 2 >= capacity) fail("json-output-size", E2BIG);
      dest[out++] = '\\'; dest[out++] = (char)*p;
    } else if (*p < 0x20) {
      if (out + 6 >= capacity) fail("json-output-size", E2BIG);
      int n = snprintf(dest + out, capacity - out, "\\u%04x", *p);
      if (n != 6) fail("json-output-size", EIO);
      out += 6;
    } else {
      if (out + 1 >= capacity) fail("json-output-size", E2BIG);
      dest[out++] = (char)*p;
    }
  }
  dest[out] = '\0';
}

static void read_json_at(int dirfd, const char *name, uid_t owner, gid_t group,
                         char *buffer, size_t capacity, size_t *length_out) {
  int fd = openat(dirfd, name, O_RDONLY | O_CLOEXEC | O_NOFOLLOW | O_NONBLOCK);
  if (fd < 0) fail("request-open", errno);
  struct stat st;
  if (fstat(fd, &st) != 0) fail("request-stat", errno);
  if (!S_ISREG(st.st_mode) || st.st_uid != owner || st.st_gid != group ||
      (st.st_mode & 07777) != 0600 || st.st_nlink != 1 || st.st_size <= 0 ||
      (uint64_t)st.st_size >= capacity || (uint64_t)st.st_size > MAX_JSON)
    fail("request-file-policy", EINVAL);
  size_t length = 0;
  while (length < (size_t)st.st_size) {
    ssize_t n = read(fd, buffer + length, (size_t)st.st_size - length);
    if (n < 0 && errno == EINTR) continue;
    if (n <= 0) fail("request-read", n == 0 ? EIO : errno);
    length += (size_t)n;
  }
  struct stat after;
  if (fstat(fd, &after) != 0 || after.st_size != st.st_size ||
      after.st_ino != st.st_ino || after.st_dev != st.st_dev)
    fail("request-changed-during-read", EAGAIN);
  close(fd);
  buffer[length] = '\0';
  *length_out = length;
}

static struct request parse_create_request(const char *json, size_t length) {
  struct parser p = {.text = json, .length = length};
  size_t root = parse_json(&p);
  struct request r = {0};
  if (token_uint(&p, object_field(&p, root, "version"), "request-version") != 1 ||
      !token_equals(&p, object_field(&p, root, "op"), "create") ||
      !token_equals(&p, object_field(&p, root, "case"), "literal_pid_reuse"))
    fail("request-contract", EINVAL);
  size_t run = object_field(&p, root, "run_key");
  size_t fence = object_field(&p, root, "fence");
  size_t leaf = object_field(&p, root, "leaf");
  copy_string(&p, object_field(&p, run, "run_id"), r.run_id, sizeof(r.run_id), "run-id");
  r.generation = token_uint(&p, object_field(&p, run, "generation"), "run-generation");
  char fence_run_id[MAX_TEXT];
  copy_string(&p, object_field(&p, fence, "runtime_id"), fence_run_id,
              sizeof(fence_run_id), "fence-runtime-id");
  if (strlen(fence_run_id) != 36 || r.generation == 0) fail("run-fence", EINVAL);
  r.runtime_epoch = token_uint(&p, object_field(&p, fence, "runtime_epoch"), "runtime-epoch");
  uint64_t fence_generation = token_uint(&p, object_field(&p, fence, "generation"), "fence-generation");
  copy_string(&p, object_field(&p, fence, "claim_id"), r.claim_id, sizeof(r.claim_id), "claim-id");
  if (fence_generation != r.generation || r.runtime_epoch == 0 ||
      strlen(r.claim_id) != 36)
    fail("run-fence-binding", EINVAL);
  uint64_t target = token_uint(&p, object_field(&p, root, "dead_target_pid"), "dead-target-pid");
  if (target < 2 || target > INT32_MAX) fail("dead-target-pid", EINVAL);
  r.dead_target_pid = (pid_t)target;
  copy_string(&p, object_field(&p, root, "old_identity_sha256"), r.old_identity_sha256,
              sizeof(r.old_identity_sha256), "old-identity-sha256");
  if (strlen(r.old_identity_sha256) != 64 || !is_hex(r.old_identity_sha256, 64))
    fail("old-identity-sha256", EINVAL);
  copy_string(&p, object_field(&p, root, "boot_id"), r.boot_id, sizeof(r.boot_id), "boot-id");
  uint64_t nsdev = token_uint(&p, object_field(&p, root, "pid_namespace_device"), "pid-namespace-device");
  uint64_t nsino = token_uint(&p, object_field(&p, root, "pid_namespace_inode"), "pid-namespace-inode");
  r.pid_namespace_device = nsdev;
  r.pid_namespace_inode = nsino;
  r.leaf_mount_id = token_uint(&p, object_field(&p, leaf, "mount_id"), "leaf-mount-id");
  r.leaf_parent_device = token_uint(&p, object_field(&p, leaf, "parent_device"), "leaf-parent-device");
  r.leaf_parent_inode = token_uint(&p, object_field(&p, leaf, "parent_inode"), "leaf-parent-inode");
  copy_string(&p, object_field(&p, leaf, "parent_path"), r.leaf_parent_path,
              sizeof(r.leaf_parent_path), "leaf-parent-path");
  copy_string(&p, object_field(&p, leaf, "name"), r.leaf_name, sizeof(r.leaf_name), "leaf-name");
  r.leaf_device = token_uint(&p, object_field(&p, leaf, "device"), "leaf-device");
  r.leaf_inode = token_uint(&p, object_field(&p, leaf, "inode"), "leaf-inode");
  if (!safe_component(r.leaf_name) || r.leaf_mount_id == 0 || r.leaf_parent_inode == 0 ||
      r.leaf_inode == 0 || r.leaf_device == 0 || r.leaf_parent_device == 0 ||
      r.pid_namespace_inode == 0)
    fail("leaf-identity", EINVAL);
  return r;
}

static struct cleanup_request parse_cleanup_request(const char *json, size_t length) {
  struct parser p = {.text = json, .length = length};
  size_t root = parse_json(&p);
  struct cleanup_request r = {0};
  if (token_uint(&p, object_field(&p, root, "version"), "cleanup-version") != 1 ||
      !token_equals(&p, object_field(&p, root, "op"), "kill_reap") ||
      !token_equals(&p, object_field(&p, root, "case"), "literal_pid_reuse"))
    fail("cleanup-contract", EINVAL);
  size_t run = object_field(&p, root, "run_key");
  copy_string(&p, object_field(&p, run, "run_id"), r.run_id, sizeof(r.run_id), "cleanup-run-id");
  r.generation = token_uint(&p, object_field(&p, run, "generation"), "cleanup-generation");
  size_t pid_field = optional_object_field(&p, root, "replacement_pid");
  size_t hash_field = optional_object_field(&p, root, "replacement_identity_sha256");
  if (pid_field != SIZE_MAX) {
    uint64_t pid = token_uint(&p, pid_field, "cleanup-pid");
    if (pid < 2 || pid > INT32_MAX) fail("cleanup-pid", EINVAL);
    r.replacement_pid = (pid_t)pid;
  }
  if (hash_field != SIZE_MAX) {
    copy_string(&p, hash_field, r.replacement_identity_sha256,
                sizeof(r.replacement_identity_sha256), "cleanup-identity-sha256");
    if (strlen(r.replacement_identity_sha256) != 64 ||
        !is_hex(r.replacement_identity_sha256, 64))
      fail("cleanup-identity-sha256", EINVAL);
  }
  if (r.generation == 0 ||
      ((r.replacement_pid == 0) != (r.replacement_identity_sha256[0] == '\0')))
    fail("cleanup-binding", EINVAL);
  return r;
}

static struct cleanup_acknowledgement parse_cleanup_acknowledgement(
    const char *json, size_t length) {
  struct parser p = {.text = json, .length = length};
  size_t root = parse_json(&p);
  struct cleanup_acknowledgement ack = {0};
  if (token_uint(&p, object_field(&p, root, "version"), "cleanup-ack-version") != 1 ||
      !token_equals(&p, object_field(&p, root, "op"), "ack_cleanup") ||
      !token_equals(&p, object_field(&p, root, "case"), "literal_pid_reuse") ||
      !token_equals(&p, object_field(&p, root, "status"), "acknowledged"))
    fail("cleanup-ack-contract", EINVAL);
  size_t run = object_field(&p, root, "run_key");
  copy_string(&p, object_field(&p, run, "run_id"), ack.run_id,
              sizeof(ack.run_id), "cleanup-ack-run-id");
  ack.generation = token_uint(&p, object_field(&p, run, "generation"),
                              "cleanup-ack-generation");
  if (ack.generation == 0) fail("cleanup-ack-run-key", EINVAL);
  return ack;
}

static uint32_t rotate_right(uint32_t x, unsigned n) { return (x >> n) | (x << (32 - n)); }

static void sha256_transform(struct sha256_state *s, const unsigned char *block) {
  uint32_t w[64];
  for (int i = 0; i < 16; i++)
    w[i] = ((uint32_t)block[i * 4] << 24) | ((uint32_t)block[i * 4 + 1] << 16) |
           ((uint32_t)block[i * 4 + 2] << 8) | block[i * 4 + 3];
  for (int i = 16; i < 64; i++) {
    uint32_t x = w[i - 15], y = w[i - 2];
    uint32_t a = rotate_right(x, 7) ^ rotate_right(x, 18) ^ (x >> 3);
    uint32_t b = rotate_right(y, 17) ^ rotate_right(y, 19) ^ (y >> 10);
    w[i] = w[i - 16] + a + w[i - 7] + b;
  }
  uint32_t a = s->h[0], b = s->h[1], c = s->h[2], d = s->h[3];
  uint32_t e = s->h[4], f = s->h[5], g = s->h[6], h = s->h[7];
  for (int i = 0; i < 64; i++) {
    uint32_t s1 = rotate_right(e, 6) ^ rotate_right(e, 11) ^ rotate_right(e, 25);
    uint32_t ch = (e & f) ^ (~e & g);
    uint32_t t1 = h + s1 + ch + sha256_k[i] + w[i];
    uint32_t s0 = rotate_right(a, 2) ^ rotate_right(a, 13) ^ rotate_right(a, 22);
    uint32_t maj = (a & b) ^ (a & c) ^ (b & c);
    uint32_t t2 = s0 + maj;
    h = g; g = f; f = e; e = d + t1; d = c; c = b; b = a; a = t1 + t2;
  }
  s->h[0] += a; s->h[1] += b; s->h[2] += c; s->h[3] += d;
  s->h[4] += e; s->h[5] += f; s->h[6] += g; s->h[7] += h;
}

static void sha256_init(struct sha256_state *s) {
  *s = (struct sha256_state){.h = {0x6a09e667, 0xbb67ae85, 0x3c6ef372, 0xa54ff53a,
                                    0x510e527f, 0x9b05688c, 0x1f83d9ab, 0x5be0cd19}};
}

static void sha256_update(struct sha256_state *s, const void *data, size_t length) {
  const unsigned char *p = data;
  s->bits += (uint64_t)length * 8;
  while (length) {
    size_t take = 64 - s->used;
    if (take > length) take = length;
    memcpy(s->block + s->used, p, take);
    s->used += take; p += take; length -= take;
    if (s->used == 64) { sha256_transform(s, s->block); s->used = 0; }
  }
}

static void sha256_final(struct sha256_state *s, unsigned char digest[32]) {
  uint64_t bits = s->bits;
  unsigned char one = 0x80;
  sha256_update(s, &one, 1);
  unsigned char zero = 0;
  while (s->used != 56) sha256_update(s, &zero, 1);
  unsigned char length[8];
  for (int i = 0; i < 8; i++) length[7 - i] = (unsigned char)(bits >> (i * 8));
  sha256_update(s, length, sizeof(length));
  for (int i = 0; i < 8; i++) {
    digest[i * 4] = (unsigned char)(s->h[i] >> 24);
    digest[i * 4 + 1] = (unsigned char)(s->h[i] >> 16);
    digest[i * 4 + 2] = (unsigned char)(s->h[i] >> 8);
    digest[i * 4 + 3] = (unsigned char)s->h[i];
  }
}

static void sha256_hex(const char *text, char out[65]) {
  static const char hex[] = "0123456789abcdef";
  struct sha256_state s;
  unsigned char digest[32];
  sha256_init(&s);
  sha256_update(&s, text, strlen(text));
  sha256_final(&s, digest);
  for (int i = 0; i < 32; i++) { out[i * 2] = hex[digest[i] >> 4]; out[i * 2 + 1] = hex[digest[i] & 15]; }
  out[64] = '\0';
}

#endif
