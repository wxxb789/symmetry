"""Runtime primitives for OmO + production daemon + HTTP Control evidence.

Provides the strict JSON/redaction receipt, bounded HTTP proxy with
attach-response drop and stop-ACK gate, isolated environment builder,
process marker inspection, daemon subprocess supervisor, and Control API
readback helpers.
"""

import base64
import contextlib
import ctypes
import hashlib
import http.client
import http.server
import ipaddress
import json
import os
import pathlib
import re
import socket
import subprocess
import sys
import threading
import time
import urllib.parse
import uuid

import source_subject

MAX_BODY = 16 << 20
SECRET_FIELDS = {
    "authorization",
    "machine_token",
    "lease_token",
    "enrollment_token",
    "operator_token",
    "api_key",
    "apikey",
    "secret",
    "pipe_token",
}
# The registration endpoint Control exposes for one machine session. The
# identifiers are parsed and validated as UUIDs below; a pattern that only
# matched `[0-9a-f-]+` accepted `----` and `-` as a machine and session.
MACHINE_SESSION_ENDPOINT = re.compile(r"/api/v1/machines/([^/]+)/sessions/([^/]+)")

sha = source_subject.sha256_digest
file_identity = source_subject.file_identity


class Rejected(Exception):
    pass


def require(condition, reason):
    if not condition:
        raise Rejected(reason)


def canonical_uuid(value, label):
    """Return `value` when it is the canonical hyphenated UUID Control emits."""
    try:
        parsed = str(uuid.UUID(value))
    except (AttributeError, TypeError, ValueError):
        raise Rejected(
            f"successful registration has an invalid daemon-session endpoint: {label} is not a UUID"
        ) from None
    require(
        parsed == value.lower(),
        f"successful registration has an invalid daemon-session endpoint: {label} is not a canonical hyphenated UUID",
    )
    return parsed


def machine_session_ids(path):
    """Return the validated machine and daemon-session identifiers of `path`."""
    match = MACHINE_SESSION_ENDPOINT.fullmatch(path)
    require(match is not None, "successful registration has an invalid daemon-session endpoint")
    return canonical_uuid(match.group(1), "machine id"), canonical_uuid(match.group(2), "session id")


def canonical(value):
    return json.dumps(value, sort_keys=True, separators=(",", ":"), ensure_ascii=False, allow_nan=False).encode("utf-8")


def credential_scan(root, secret):
    needles = [
        item.encode()
        for item in (
            secret,
            urllib.parse.quote(secret, safe=""),
            base64.b64encode(secret.encode()).decode(),
            json.dumps(secret)[1:-1],
        )
        if item
    ]
    if not needles:
        return {"classification": "not_exercised", "reason": "no provider credential supplied"}
    tail_size = max(map(len, needles)) - 1
    files, exposed = 0, []
    for path in root.rglob("*"):
        if not path.is_file() or path.is_symlink():
            continue
        files += 1
        carry = b""
        with path.open("rb") as stream:
            for chunk in iter(lambda: stream.read(1 << 20), b""):
                joined = carry + chunk
                if any(needle in joined for needle in needles):
                    exposed.append({"path": str(path), "contents": "withheld"})
                    break
                carry = joined[-tail_size:] if tail_size else b""
    return {
        "classification": "failed" if exposed else "passed",
        "files_scanned": files,
        "exposures": exposed,
        "scope": "private runner files after production daemon drain; never an environment dump",
    }


def parse_json(data, source):
    def object_pairs(pairs):
        result = {}
        for key, value in pairs:
            require(key not in result, source + ": duplicate JSON field rejected; raw contents withheld")
            result[key] = value
        return result

    def reject_constant(_value):
        raise Rejected(source + ": non-finite JSON value rejected; raw contents withheld")

    try:
        text = data.decode("utf-8", "strict") if isinstance(data, bytes) else data
        value = json.loads(text, object_pairs_hook=object_pairs, parse_constant=reject_constant)
        require(isinstance(value, dict), source + ": authoritative JSON object required")
        canonical(value).decode("utf-8", "strict")
        return value
    except (UnicodeError, ValueError):
        raise Rejected(source + ": invalid UTF-8/JSON rejected; raw contents withheld") from None


def read_json(path):
    require(path.stat().st_size <= MAX_BODY, "JSON artifact exceeds bounded size")
    with path.open("rb") as stream:
        data = stream.read(MAX_BODY + 1)
    require(len(data) <= MAX_BODY, "JSON artifact exceeds bounded size")
    return parse_json(data, "local JSON artifact")


class Receipt:
    def __init__(self, path, secrets):
        self.path = path
        self.lock = threading.RLock()
        self.secrets = set()
        for secret in secrets:
            if secret:
                self.secrets.update(
                    (
                        secret,
                        urllib.parse.quote(secret, safe=""),
                        base64.b64encode(secret.encode()).decode(),
                        json.dumps(secret)[1:-1],
                    )
                )
        self.value = {
            "schema_version": 1,
            "classification": "running",
            "passed": False,
            "events": [],
            "usage": {"classification": "unknown", "billing_verified": False, "hard_cost_verified": False},
            "recovery_classes": {},
            "failures": [],
        }

    def clean(self, value):
        if isinstance(value, dict):
            return {
                key: (
                    {"redacted": True, "sha256": sha(str(item).encode())}
                    if key.lower() in SECRET_FIELDS
                    else self.clean(item)
                )
                for key, item in value.items()
            }
        if isinstance(value, list):
            return [self.clean(item) for item in value]
        if isinstance(value, str):
            for secret in sorted(self.secrets, key=len, reverse=True):
                value = value.replace(secret, "[REDACTED]")
        return value

    def save(self):
        with self.lock:
            encoded = json.dumps(self.clean(self.value), indent=2, ensure_ascii=False) + "\n"
            tmp = self.path.with_suffix(".pending")
            tmp.write_text(encoded, encoding="utf-8")
            os.replace(tmp, self.path)

    def event(self, kind, **fields):
        with self.lock:
            self.value["events"].append(self.clean({"at": time.time(), "kind": kind, **fields}))
            self.save()
            if kind in ("external_control_restart_requested", "external_db_readback_requested"):
                print(json.dumps(self.clean({"event": kind, **fields})), flush=True)

    def snapshot(self, name, value):
        with self.lock:
            path = self.path.parent / (name + ".json")
            path.write_text(json.dumps(self.clean(value), indent=2) + "\n", encoding="utf-8")
            self.value.setdefault("artifacts", {})[name] = file_identity(path)
            self.save()


def local_url(value):
    parsed = urllib.parse.urlsplit(value)
    require(
        parsed.scheme == "http"
        and parsed.hostname
        and parsed.port
        and not parsed.username
        and not parsed.password
        and not parsed.query
        and not parsed.fragment
        and parsed.path in ("", "/"),
        "Control requires explicit plain local HTTP origin, no credential/path/query",
    )
    # Windows loopback and parent-selected WSL host/gateway are local transport;
    # public addresses and DNS-based proxy redirection are never accepted.
    if parsed.hostname != "localhost":
        address = ipaddress.ip_address(parsed.hostname)
        require(address.is_loopback or address.is_private, "Control target is not local/private")
    return parsed


def http_request(origin, method, path, token, body=None):
    connection = http.client.HTTPConnection(origin.hostname, origin.port, timeout=12)
    headers = {"Authorization": "Bearer " + token, "Accept": "application/json"}
    if body is not None:
        headers["Content-Type"] = "application/json"
    try:
        connection.request(method, path, body, headers)
        response = connection.getresponse()
        payload = response.read(MAX_BODY + 1)
        require(len(payload) <= MAX_BODY, "Control response exceeds bound")
        return response.status, payload
    finally:
        connection.close()


class LossProxy:
    """Drop only the first committed attach response; gate one stop ACK.

    Requests/fences are kept in RAM to replay exact bytes. Auth headers are
    never serialized. The stop response gate is not a fabricated failure or
    second dropped-attach injection: it locates a committed stop/unknown ACK
    crash window after the original real paid turn has physically stopped.
    """

    def __init__(self, origin, receipt, boundary):
        self.origin, self.receipt, self.boundary = origin, receipt, boundary
        self.lock = threading.RLock()
        self.attach = None
        self.stop = None
        self.attach_committed = threading.Event()
        self.attach_dropped = threading.Event()
        self.attach_readback = threading.Event()
        self.attach_observed = threading.Event()
        self.stop_committed = threading.Event()
        self.stop_replayed = threading.Event()
        self.release = threading.Event()
        self.registrations = []
        self.calls = []
        self.errors = []
        owner = self

        class Handler(http.server.BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def log_message(self, *_args):
                pass

            def handle(self):
                try:
                    super().handle()
                except (ConnectionResetError, BrokenPipeError):
                    self.close_connection = True

            def do_GET(self):
                owner.handle(self)

            do_POST = do_PUT = do_PATCH = do_GET

        class Server(http.server.ThreadingHTTPServer):
            def handle_error(self, _request, _client_address):
                # socketserver's default prints a raw traceback outside
                # owner.handle; record only a bounded sanitized failure.
                exc = sys.exc_info()[1]
                if isinstance(exc, (ConnectionResetError, BrokenPipeError)):
                    return
                with owner.lock:
                    owner.errors.append(
                        {
                            "type": type(exc).__name__,
                            "stage": "proxy_handler",
                            "detail": "unexpected request-handler failure; contents withheld",
                        }
                    )

        self.server = Server(("127.0.0.1", 0), Handler)
        self.server.daemon_threads = True
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        self.thread.start()
        self.url = "http://127.0.0.1:" + str(self.server.server_port)

    def handle(self, handler):
        try:
            require(not handler.headers.get("Transfer-Encoding"), "unexpected chunked request")
            length = int(handler.headers.get("Content-Length", "0"))
            require(0 <= length <= MAX_BODY, "proxy request size exceeds bound")
            body = handler.rfile.read(length)
            require(len(body) == length, "short proxy request")
            path = handler.path
            require(path.startswith("/api/v1/") or path.startswith("/socket/"), "unexpected proxy endpoint")
            if "Upgrade" in handler.headers:
                # An explicitly unsupported websocket transport is not malformed
                # authoritative evidence; the real daemon owns polling fallback.
                handler.close_connection = True
                return
            if self.attach_dropped.is_set() and re.fullmatch(r"/api/v1/runs/[^/]+/session(?:\?.*)?", path):
                gate = self.release if self.boundary == "attach-commit" else self.attach_observed
                require(gate.wait(120), "attach observation/readback barrier deadline expired")
            token = handler.headers.get("Authorization", "")
            # Headers stay in RAM only. Forward no ambient cookie/proxy headers.
            conn = http.client.HTTPConnection(self.origin.hostname, self.origin.port, timeout=12)
            try:
                headers = {
                    key: value
                    for key, value in handler.headers.items()
                    if key.lower() in {"authorization", "content-type", "accept", "idempotency-key"}
                }
                conn.request(handler.command, path, body if length else None, headers)
                response = conn.getresponse()
                payload = response.read(MAX_BODY + 1)
                status = response.status
                require(len(payload) <= MAX_BODY, "proxy response size exceeds bound")
            finally:
                conn.close()
            attach_path = bool(re.fullmatch(r"/api/v1/runs/[^/]+/session", path.split("?")[0]))
            stop_path = bool(re.fullmatch(r"/api/v1/runs/[^/]+/session/stopped", path))
            call = {
                "method": handler.command,
                "path": path.split("?")[0],
                "status": status,
                "request_digest": sha(body),
                "response_digest": sha(payload),
            }
            drop = hold = False
            with self.lock:
                self.calls.append(call)
                if handler.command == "PUT" and "/machines/" in path and "/sessions/" in path and 200 <= status < 300:
                    machine_id, session_id = machine_session_ids(path)
                    registration = {
                        "path": path,
                        "machine_id": machine_id,
                        "session_id": session_id,
                        "request": parse_json(body, "registration request"),
                        "response": parse_json(payload, "registration response"),
                    }
                    require(
                        isinstance(registration["request"], dict) and isinstance(registration["response"], dict),
                        "successful registration lacks authoritative JSON objects",
                    )
                    self.registrations.append(registration)
                    self.receipt.event("production_registration_committed", **call, registration=registration)
                if attach_path and handler.command == "PUT" and status in (200, 201) and self.attach is None:
                    self.attach = {"path": path, "body": body, "authorization": token, "response": payload}
                    drop = True
                    self.receipt.event(
                        "attach_committed_response_held_for_marker",
                        **call,
                        request=parse_json(body, "attach request"),
                        response=parse_json(payload, "attach response"),
                    )
                    self.attach_committed.set()
                if attach_path and handler.command == "GET" and status == 200:
                    self.receipt.event(
                        "daemon_attachment_readback", **call, response=parse_json(payload, "attach readback")
                    )
                    self.attach_readback.set()
                if stop_path and handler.command == "PUT" and status in (200, 201):
                    if self.stop is None:
                        self.stop = {"path": path, "body": body, "authorization": token, "response": payload}
                        self.receipt.event(
                            "stop_certificate_committed_before_ack",
                            **call,
                            request=parse_json(body, "stop request"),
                            response=parse_json(payload, "stop response"),
                        )
                        self.stop_committed.set()
                        hold = self.boundary == "stop-ack"
                    else:
                        require(body == self.stop["body"], "daemon stop replay changed original exact fence/body")
                        require(
                            parse_json(payload, "stop replay")
                            == parse_json(self.stop["response"], "initial stop response"),
                            "daemon stop replay changed immutable receipt",
                        )
                        self.receipt.event(
                            "daemon_stop_replay",
                            **call,
                            same_request=body == self.stop["body"],
                            response=parse_json(payload, "stop replay response"),
                        )
                        self.stop_replayed.set()
                        hold = not self.release.is_set() and self.boundary == "stop-ack"
                if (
                    "/transitions/" in path
                    or path.endswith("/context")
                    or path.endswith("/evidence")
                    or path.endswith("/usage")
                ):
                    self.receipt.event(
                        "control_execution_http",
                        **call,
                        request=parse_json(body, "execution request") if body else None,
                        response=parse_json(payload, "execution response") if payload else None,
                    )
            if drop:
                require(self.attach_observed.wait(120), "pre-loss native marker observation deadline expired")
                handler.close_connection = True
                handler.connection.shutdown(socket.SHUT_RDWR)
                handler.connection.close()
                self.receipt.event("attach_committed_response_lost", **call)
                self.attach_dropped.set()
                return
            if hold:
                require(self.release.wait(120), "stop ACK gate deadline exceeded")
            handler.send_response(status)
            handler.send_header("Content-Type", "application/json")
            handler.send_header("Content-Length", str(len(payload)))
            handler.end_headers()
            handler.wfile.write(payload)
        except (BrokenPipeError, ConnectionResetError, OSError):
            handler.close_connection = True
        except Exception as exc:
            with self.lock:
                self.errors.append(
                    {"type": type(exc).__name__, "detail": self.receipt.clean(str(exc)), "raw_contents": "withheld"}
                )
            handler.close_connection = True

    def close(self, release_barriers=True):
        if release_barriers:
            self.attach_observed.set()
            self.release.set()
        self.server.shutdown()
        self.server.server_close()
        self.thread.join(5)


def observe(reason, condition, seconds, process=None):
    deadline = time.monotonic() + seconds
    delay = 0.05
    while True:
        value = condition()
        if value:
            return value
        if process is not None:
            require(process.poll() is None, reason + ": production daemon exited")
        remaining = deadline - time.monotonic()
        require(remaining > 0, reason + ": deadline expired")
        threading.Event().wait(min(delay, remaining))
        delay = min(delay * 1.4, 0.75)


def isolated_environment(root, git):
    allowed = {"SYSTEMROOT", "WINDIR", "COMSPEC", "PATHEXT"} if os.name == "nt" else set()
    env = {key: value for key, value in os.environ.items() if key.upper() in allowed}
    home, temp, agent = root / "home", root / "temp", root / "agent"
    env.update(
        HOME=str(home),
        USERPROFILE=str(home),
        APPDATA=str(home / "AppData/Roaming"),
        LOCALAPPDATA=str(home / "AppData/Local"),
        XDG_CONFIG_HOME=str(home / ".config"),
        XDG_CACHE_HOME=str(home / ".cache"),
        XDG_DATA_HOME=str(home / ".local/share"),
        XDG_STATE_HOME=str(home / ".local/state"),
        TEMP=str(temp),
        TMP=str(temp),
        TMPDIR=str(temp),
        OMO_CODING_AGENT_DIR=str(agent),
        DO_NOT_TRACK="1",
        OMO_DISABLE_POSTHOG="1",
        LANG="C.UTF-8",
        LC_ALL="C.UTF-8",
        GIT_CONFIG_NOSYSTEM="1",
        GIT_CONFIG_GLOBAL=os.devnull,
        GIT_TERMINAL_PROMPT="0",
        GIT_NO_REPLACE_OBJECTS="1",
    )
    system_path = (
        str(pathlib.Path(env.get("SystemRoot", "C:/Windows")) / "System32") if os.name == "nt" else "/usr/bin:/bin"
    )
    env["PATH"] = str(git.parent) + os.pathsep + system_path
    for directory in [
        home,
        temp,
        agent,
        root / "sessions",
        root / "state",
        root / "workspaces",
        pathlib.Path(env["APPDATA"]),
        pathlib.Path(env["LOCALAPPDATA"]),
        pathlib.Path(env["XDG_CONFIG_HOME"]),
        pathlib.Path(env["XDG_CACHE_HOME"]),
        pathlib.Path(env["XDG_DATA_HOME"]),
        pathlib.Path(env["XDG_STATE_HOME"]),
    ]:
        directory.mkdir(parents=True, mode=0o700, exist_ok=True)
    for name in ("SYMMETRY_OMO_PROBE_KEY", "SYMMETRY_OMO_PROBE_URL", "SYMMETRY_ENROLLMENT_TOKEN"):
        env[name] = os.environ[name]
    return env


def process_marker(pid):
    if os.name == "nt":
        kernel = ctypes.WinDLL("kernel32", use_last_error=True)
        kernel.OpenProcess.restype = ctypes.c_void_p
        handle = kernel.OpenProcess(0x1000, False, pid)
        require(handle, "cannot read Windows process creation identity")
        try:
            values = [ctypes.c_uint64() for _ in range(4)]
            require(
                kernel.GetProcessTimes(ctypes.c_void_p(handle), *(ctypes.byref(value) for value in values)),
                "cannot read Windows process times",
            )

            class UnicodeString(ctypes.Structure):
                _fields_ = [("length", ctypes.c_ushort), ("maximum", ctypes.c_ushort), ("buffer", ctypes.c_void_p)]

            storage = ctypes.create_string_buffer(128 << 10)
            returned = ctypes.c_ulong()
            status = ctypes.WinDLL("ntdll").NtQueryInformationProcess(
                ctypes.c_void_p(handle), 60, ctypes.byref(storage), ctypes.sizeof(storage), ctypes.byref(returned)
            )
            require(status == 0, "cannot query actual Windows process command line")
            command = UnicodeString.from_buffer(storage)
            address = ctypes.addressof(storage)
            require(
                command.buffer
                and address <= command.buffer
                and command.length % 2 == 0
                and command.buffer + command.length <= address + ctypes.sizeof(storage),
                "Windows process command line response is invalid",
            )
            try:
                command_line = ctypes.string_at(command.buffer, command.length).decode("utf-16-le", "strict")
            except UnicodeDecodeError:
                raise Rejected(
                    "Windows process command line identity is invalid UTF-16; raw contents withheld"
                ) from None
            return {"pid": pid, "creation_filetime": values[0].value, "actual_command_line": command_line}
        finally:
            kernel.CloseHandle(ctypes.c_void_p(handle))
    stat = pathlib.Path("/proc") / str(pid) / "stat"
    raw = stat.read_text(encoding="utf-8", errors="strict")
    start_ticks = raw[raw.rfind(")") + 2 :].split()[19]
    executable = pathlib.Path("/proc") / str(pid) / "exe"
    image = file_identity(executable)
    target = os.readlink(executable)
    argv = [
        arg.decode("utf-8", "strict")
        for arg in (pathlib.Path("/proc") / str(pid) / "cmdline").read_bytes().split(b"\0")
        if arg
    ]
    after = stat.read_text(encoding="utf-8", errors="strict")
    require(
        after[after.rfind(")") + 2 :].split()[19] == start_ticks,
        "process identity changed while capturing executed image",
    )
    return {
        "pid": pid,
        "start_ticks": start_ticks,
        "actual_executable": image,
        "actual_executable_target": target,
        "actual_argv": argv,
        "kernel_boot_id": pathlib.Path("/proc/sys/kernel/random/boot_id").read_text().strip(),
    }


class DaemonProcess:
    def __init__(self, binary, config, root, env, receipt, label):
        self.receipt, self.label = receipt, label
        self.threads = []
        self.capture_errors = []
        self.capture_lock = threading.Lock()
        self.process = subprocess.Popen(
            [str(binary), "-config", str(config)],
            cwd=root,
            env=env,
            stdin=subprocess.DEVNULL,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
        )
        for name, pipe in [("stdout", self.process.stdout), ("stderr", self.process.stderr)]:
            thread = threading.Thread(
                target=self.capture, args=(pipe, root / (label + "." + name + ".log"), name), daemon=True
            )
            thread.start()
            self.threads.append(thread)
        try:
            receipt.event(
                "production_daemon_started",
                label=label,
                argv=[str(binary), "-config", str(config)],
                process=process_marker(self.process.pid),
                cwd=str(root),
                environment_names=sorted(env),
            )
        except Exception:
            self.stop(hard=True)
            raise

    def capture_failure(self, stream, reason):
        error = {"label": self.label, "stream": stream, "reason": reason, "raw_contents": "withheld"}
        with self.capture_lock:
            if error in self.capture_errors:
                return
            self.capture_errors.append(error)
        with self.receipt.lock:
            self.receipt.value["passed"] = False
            self.receipt.value["failures"].append({"stage": "daemon_capture", **error})
        # The in-memory failure still survives finalization; sink failure
        # cannot stop either native-output pipe from being drained.
        with contextlib.suppress(OSError):
            self.receipt.event("daemon_capture_failed", **error)

    def capture(self, pipe, path, stream):
        log = None
        try:
            try:
                log = path.open("w", encoding="utf-8", errors="strict")
            except OSError:
                self.capture_failure(stream, "log sink could not be opened")
            while True:
                line = pipe.readline((1 << 20) + 1)
                if not line:
                    break
                if len(line) > 1 << 20:
                    self.capture_failure(stream, "oversized log record rejected")
                    while line and not line.endswith(b"\n"):
                        line = pipe.readline((1 << 20) + 1)
                    continue
                try:
                    text = line.decode("utf-8", "strict")
                except UnicodeDecodeError:
                    self.capture_failure(stream, "invalid UTF-8 log record rejected")
                    continue
                if log is not None:
                    try:
                        log.write(self.receipt.clean(text))
                        log.flush()
                    except OSError:
                        self.capture_failure(stream, "log sink write failed")
                        try:
                            log.close()
                        except OSError:
                            self.capture_failure(stream, "log sink close failed")
                        log = None
        except Exception:
            self.capture_failure(stream, "log pipe drain failed")
        finally:
            if log is not None:
                try:
                    log.close()
                except OSError:
                    self.capture_failure(stream, "log sink close failed")
            pipe.close()

    def stop(self, hard=False):
        if self.process.poll() is None:
            if hard:
                self.process.kill()  # Kill the daemon only; its production owner reconciles native containment.
            elif os.name != "nt":
                self.process.terminate()
            else:
                self.process.kill()
            self.process.wait(timeout=20)
        for thread in self.threads:
            thread.join(20)
        require(not any(thread.is_alive() for thread in self.threads), "daemon log pipes did not drain")
        self.receipt.event(
            "production_daemon_stopped",
            label=self.label,
            hard=hard,
            returncode=self.process.returncode,
            pid=self.process.pid,
            capture_failed=bool(self.capture_errors),
        )
        require(not self.capture_errors, self.label + ": strict stream capture failed; raw contents withheld")


def snapshots(root, task_id):
    sessions = [read_json(path) for path in (root / "state" / "sessions").rglob("session-*.json")]
    for item in sessions:
        require(
            all(
                isinstance(item.get(key), str) and item[key]
                for key in ("task_id", "goal_id", "run_id", "local_handle_id", "admission_id", "launch_intent_id")
            )
            and type(item.get("generation")) is int
            and item["generation"] > 0
            and isinstance(item.get("session_state"), str)
            and item["session_state"]
            and item["task_id"] == task_id,
            "authoritative session journal lacks required durable identity",
        )
    runs = [read_json(path) for path in (root / "state" / "runs").glob("journal-*.json")]
    for item in runs:
        require(
            isinstance(item.get("run_id"), str)
            and item["run_id"]
            and type(item.get("generation")) is int
            and item["generation"] > 0
            and isinstance(item.get("work"), dict)
            and isinstance(item["work"].get("input"), dict)
            and item["work"]["input"].get("schema_version") == "symmetry.admission.v1"
            and isinstance(item["work"]["input"].get("admission_id"), str)
            and item["work"]["input"]["admission_id"],
            "authoritative run journal lacks required durable admission identity",
        )
    return {"sessions": sessions, "runs": runs}


def native_readback(session, root, receipt):
    path = pathlib.Path(session["native_session_filename"]).resolve()
    require(path.is_relative_to((root / "sessions").resolve()), "native session escaped isolated directory")
    require(path.is_file() and path.stat().st_size <= MAX_BODY, "native session missing or oversized")
    records = [
        parse_json(line, "native session record")
        for line in path.read_text(encoding="utf-8", errors="strict").splitlines()
        if line
    ]
    require(
        records
        and records[0].get("type") == "session"
        and records[0].get("version") == 3
        and records[0].get("id") == session["native_session_id"]
        and pathlib.Path(records[0]["cwd"]).resolve() == pathlib.Path(session["workspace_path"]).resolve(),
        "native header differs from actual durable session/workspace identity",
    )
    require(
        all(isinstance(entry.get("type"), str) and entry["type"] for entry in records),
        "native session record lacks required record identity",
    )
    require(
        all(isinstance(entry.get("message"), dict) for entry in records if entry["type"] == "message"),
        "native session contains a malformed authoritative message record",
    )
    messages = [entry["message"] for entry in records if entry["type"] == "message"]
    require(
        all(isinstance(message.get("role"), str) and message["role"] for message in messages),
        "native session message lacks required role identity",
    )
    users = [message for message in messages if message.get("role") == "user"]
    tools = [message for message in messages if message.get("role") == "toolResult"]
    assistants = [message for message in messages if message.get("role") == "assistant"]
    value = {
        "file": file_identity(path),
        "header": records[0],
        "user_input_count": len(users),
        "tool_results": tools,
        "assistant_messages": assistants,
        "client_message_id": "symmetry-input-" + hashlib.sha256(session["admission_id"].encode()).hexdigest(),
        "client_turn_id": "symmetry-turn-" + hashlib.sha256(session["admission_id"].encode()).hexdigest(),
        "identity_derivation": (
            "actual Control admission_id persisted in GoalSessionJournal; not runner-generated authority"
        ),
        "custom_records": [entry for entry in records if entry.get("type") == "custom"],
    }
    receipt.snapshot("native-session-readback", value)
    return value


def api_json(origin, method, path, token, receipt, body=None):
    status, data = http_request(origin, method, path, token, body)
    value = parse_json(data, "Control HTTP response") if data else None
    receipt.event(
        "operator_or_exact_machine_readback",
        method=method,
        path=path.split("?")[0],
        status=status,
        request_digest=sha(body or b""),
        response=value,
    )
    require(status in (200, 201), "real Control readback rejected HTTP " + str(status))
    return value


def history(origin, task_id, surface, token, receipt):
    values, cursor = [], None
    for _ in range(100):
        query = {"limit": "100"}
        if cursor:
            query["after"] = cursor
        page = api_json(
            origin,
            "GET",
            "/api/v1/tasks/" + task_id + "/" + surface + "?" + urllib.parse.urlencode(query),
            token,
            receipt,
        )
        require(isinstance(page.get(surface), list), "invalid real Control history page")
        values.extend(page[surface])
        next_cursor = page.get("next_after")
        if not next_cursor:
            return values
        require(next_cursor != cursor, "history cursor did not advance")
        cursor = next_cursor
    raise Rejected("history page bound exceeded")


def replay_attachment(proxy, origin, receipt, label):
    attach = proxy.attach
    require(attach is not None, "no actual committed attach request to replay")
    body = parse_json(attach["body"], "historical attach request")
    token = attach["authorization"].removeprefix("Bearer ")
    fence = {key: body[key] for key in ("runtime_id", "runtime_epoch", "generation", "claim_id", "lease_token")}
    query = urllib.parse.urlencode(fence)
    readback = api_json(origin, "GET", attach["path"] + "?" + query, token, receipt)
    replay = api_json(origin, "PUT", attach["path"], token, receipt, attach["body"])
    initial = parse_json(attach["response"], "historical attach response")
    require(readback == initial and replay == initial, "immutable historical attachment readback/replay differs")
    receipt.snapshot(
        label,
        {
            "initial": initial,
            "readback": readback,
            "replay": replay,
            "exact_request_digest": sha(attach["body"]),
            "same_response": True,
        },
    )
