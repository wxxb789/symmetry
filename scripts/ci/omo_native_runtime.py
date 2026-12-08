"""Isolated process, Windows job containment, and redacted receipt capture for omo-native-evidence.py."""

import contextlib
import ctypes
import hashlib
import json
import os
import pathlib
import queue
import re
import signal
import subprocess
import threading
import time
import urllib.parse
import uuid

SCENARIOS = ("metadata", "fresh_identity", "durable_replay", "process_restart", "fresh_handoff", "cancellation")
MAX_LINE = 1024 * 1024
MAX_RECORDS = 30000
MAX_BYTES = 48 * 1024 * 1024
TURN_TIMEOUT = 180


class WitnessError(Exception):
    """Only constant, nonsecret diagnostic messages belong in this exception."""


def require(condition, message):
    if not condition:
        raise WitnessError(message)


def strict_json(text):
    def object_pairs(pairs):
        value = {}
        for key, item in pairs:
            require(key not in value, "duplicate key in native JSON")
            value[key] = item
        return value

    def invalid_constant(_):
        raise WitnessError("non-JSON numeric constant in native JSON")

    return json.loads(text, object_pairs_hook=object_pairs, parse_constant=invalid_constant)


def digest(path):
    value = hashlib.sha256()
    with path.open("rb") as stream:
        for chunk in iter(lambda: stream.read(1024 * 1024), b""):
            value.update(chunk)
    return value.hexdigest()


def bounded_read(path, limit=MAX_LINE):
    with path.open("rb") as stream:
        value = stream.read(limit + 1)
    require(len(value) <= limit, "local evidence file exceeds bound")
    return value


def same_path(left, right):
    return os.path.normcase(os.path.realpath(left)) == os.path.normcase(os.path.realpath(right))


def contained(path, directory):
    try:
        pathlib.Path(path).resolve().relative_to(pathlib.Path(directory).resolve())
        return True
    except (ValueError, OSError):
        return False


def private_root(root):
    if os.name != "nt":
        root.chmod(0o700)
        return "owner-only POSIX directory mode 0700"
    from ctypes import wintypes

    security = ctypes.WinDLL("advapi32", use_last_error=True)
    kernel = ctypes.WinDLL("kernel32", use_last_error=True)
    security.ConvertStringSecurityDescriptorToSecurityDescriptorW.argtypes = [
        wintypes.LPCWSTR,
        wintypes.DWORD,
        ctypes.POINTER(ctypes.c_void_p),
        ctypes.c_void_p,
    ]
    security.SetFileSecurityW.argtypes = [wintypes.LPCWSTR, wintypes.DWORD, ctypes.c_void_p]
    kernel.LocalFree.argtypes = [ctypes.c_void_p]
    descriptor = ctypes.c_void_p()
    require(
        bool(
            security.ConvertStringSecurityDescriptorToSecurityDescriptorW(
                "D:P(A;OICI;FA;;;OW)(A;OICI;FA;;;SY)", 1, ctypes.byref(descriptor), None
            )
        ),
        "private Windows root security descriptor creation failed",
    )
    try:
        require(
            bool(security.SetFileSecurityW(str(root), 0x80000004, descriptor)),
            "private Windows root ACL application failed",
        )
    finally:
        kernel.LocalFree(descriptor)
    return "protected inheritable Windows owner-rights and SYSTEM DACL"


# A URL inside captured output can carry a foreign credential. The scan is
# deliberately narrow: it only redacts the authority, and it keeps the rest of
# the URL so the observation stays readable.
URL_TOKEN = re.compile(r"https?://[^\s\"'<>\\]+")


def redact_url_userinfo(text):
    """Replace the userinfo of every URL in `text` with a fixed marker.

    `urllib.parse.urlsplit` splits the authority at its *last* `@`, so a
    password that itself contains `@` is still recognised as userinfo and the
    rebuilt authority keeps only the host and port. The former
    `(https?://)[^\\s/@\"<>]+:[^\\s/@\"<>]+@` pattern stopped at the first `@`,
    which turned `https://alice:p@s:w0rd@control.internal/x` into
    `https://[REDACTED]@s:w0rd@control.internal/x` and leaked the password tail.
    """

    def redact(match):
        token = match.group(0)
        try:
            parsed = urllib.parse.urlsplit(token)
        except ValueError:
            # An authority the standard parser rejects is evidence of nothing.
            return "[REDACTED]"
        if not parsed.username and not parsed.password:
            return token
        authority = parsed.netloc.rpartition("@")[2]
        return urllib.parse.urlunsplit(
            (parsed.scheme, "[REDACTED]@" + authority, parsed.path, parsed.query, parsed.fragment)
        )

    return URL_TOKEN.sub(redact, text)


class Receipt:
    def __init__(self, secret):
        self.secret_forms = (
            tuple({secret, json.dumps(secret)[1:-1], urllib.parse.quote(secret, safe="")}) if secret else ()
        )
        self.lock = threading.Lock()
        self.failure = threading.Event()
        self.failure_reason = None
        self.size = 0
        self.value = {
            "schemaVersion": 1,
            "evidenceScope": "direct native RPC with a local authorized fixture",
            "testedProfile": {
                "tools": ["read", "write"],
                "permissionPreset": "workspace",
                "cancellation": "model streaming only; no child-tool cancellation",
            },
            "notProven": [
                "Symmetry daemon restart",
                "Control integration",
                "adapter capabilities",
                "bash/terminal child-tool cancellation",
                "arbitrary detached-tool containment",
            ],
            "capabilityPromotion": "none; operator acceptance required",
            "startedAt": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
            "classification": "unavailable",
            "activeScenario": "metadata",
            "scenarios": {name: {"classification": "unavailable", "reason": "not reached"} for name in SCENARIOS},
            "observations": [],
        }

    def sanitize(self, text):
        for secret in self.secret_forms:
            if secret:
                text = text.replace(secret, "[REDACTED]")
        # A foreign credential-bearing URL is never useful as evidence.
        return redact_url_userinfo(text)

    def check_raw(self, text):
        return not any(secret and secret in text for secret in self.secret_forms)

    def fail_capture(self, reason):
        with self.lock:
            if self.failure_reason is None:
                self.failure_reason = reason
        self.failure.set()

    def record(self, operation, classification="passed", **data):
        # Check before keeping ANY raw native output or exception in evidence.
        encoded = json.dumps(data, ensure_ascii=True)
        clean = self.check_raw(encoded)
        sanitized = self.sanitize(encoded)
        with self.lock:
            if len(self.value["observations"]) >= MAX_RECORDS or self.size + len(sanitized) > MAX_BYTES:
                self.failure_reason = self.failure_reason or "evidence record bound exceeded"
                self.failure.set()
                return None
            observation = {
                "index": len(self.value["observations"]),
                "elapsedMonotonic": time.monotonic(),
                "operation": operation,
                "classification": classification,
                **json.loads(sanitized),
            }
            self.value["observations"].append(observation)
            self.size += len(sanitized)
        if not clean:
            self.fail_capture("credential detected in captured output; redacted before persistence")
        return observation

    def check(self):
        if self.failure.is_set():
            raise WitnessError(self.failure_reason or "native capture failed")

    def save(self, out):
        encoded = json.dumps(self.value, indent=2, ensure_ascii=True)
        require(self.check_raw(encoded), "credential found in receipt serialization")
        encoded = self.sanitize(encoded)
        require(self.check_raw(encoded), "credential redaction failed")
        out.parent.mkdir(parents=True, exist_ok=True)
        with out.open("w", encoding="utf-8", newline="\n") as stream:
            stream.write(encoded + "\n")
        if os.name != "nt":
            out.chmod(0o600)


class WindowsJob:
    """Own only this suspended child and its descendants, including pipe reapers."""

    def __init__(self):
        from ctypes import wintypes

        class BasicLimit(ctypes.Structure):
            _fields_ = [
                ("PerProcessUserTimeLimit", ctypes.c_longlong),
                ("PerJobUserTimeLimit", ctypes.c_longlong),
                ("LimitFlags", wintypes.DWORD),
                ("MinimumWorkingSetSize", ctypes.c_size_t),
                ("MaximumWorkingSetSize", ctypes.c_size_t),
                ("ActiveProcessLimit", wintypes.DWORD),
                ("Affinity", ctypes.c_size_t),
                ("PriorityClass", wintypes.DWORD),
                ("SchedulingClass", wintypes.DWORD),
            ]

        class IoCounters(ctypes.Structure):
            _fields_ = [
                (name, ctypes.c_ulonglong)
                for name in (
                    "ReadOperationCount",
                    "WriteOperationCount",
                    "OtherOperationCount",
                    "ReadTransferCount",
                    "WriteTransferCount",
                    "OtherTransferCount",
                )
            ]

        class ExtendedLimit(ctypes.Structure):
            _fields_ = [
                ("BasicLimitInformation", BasicLimit),
                ("IoInfo", IoCounters),
                ("ProcessMemoryLimit", ctypes.c_size_t),
                ("JobMemoryLimit", ctypes.c_size_t),
                ("PeakProcessMemoryUsed", ctypes.c_size_t),
                ("PeakJobMemoryUsed", ctypes.c_size_t),
            ]

        self.kernel = ctypes.WinDLL("kernel32", use_last_error=True)
        self.kernel.CreateJobObjectW.argtypes = [ctypes.c_void_p, wintypes.LPCWSTR]
        self.kernel.CreateJobObjectW.restype = wintypes.HANDLE
        self.kernel.SetInformationJobObject.argtypes = [wintypes.HANDLE, ctypes.c_int, ctypes.c_void_p, wintypes.DWORD]
        self.kernel.AssignProcessToJobObject.argtypes = [wintypes.HANDLE, wintypes.HANDLE]
        self.kernel.TerminateJobObject.argtypes = [wintypes.HANDLE, wintypes.UINT]
        self.kernel.CloseHandle.argtypes = [wintypes.HANDLE]
        self.handle = self.kernel.CreateJobObjectW(None, None)
        require(bool(self.handle), "Windows job creation failed")
        limits = ExtendedLimit()
        limits.BasicLimitInformation.LimitFlags = 0x2000  # JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
        if not self.kernel.SetInformationJobObject(self.handle, 9, ctypes.byref(limits), ctypes.sizeof(limits)):
            self.close()
            raise WitnessError("Windows descendant cleanup configuration failed")

    def attach_and_resume(self, process):
        from ctypes import wintypes

        require(
            bool(self.kernel.AssignProcessToJobObject(self.handle, int(process._handle))),
            "Windows child job assignment failed",
        )

        class ThreadEntry(ctypes.Structure):
            _fields_ = [
                ("dwSize", wintypes.DWORD),
                ("cntUsage", wintypes.DWORD),
                ("th32ThreadID", wintypes.DWORD),
                ("th32OwnerProcessID", wintypes.DWORD),
                ("tpBasePri", wintypes.LONG),
                ("tpDeltaPri", wintypes.LONG),
                ("dwFlags", wintypes.DWORD),
            ]

        self.kernel.CreateToolhelp32Snapshot.argtypes = [wintypes.DWORD, wintypes.DWORD]
        self.kernel.CreateToolhelp32Snapshot.restype = wintypes.HANDLE
        self.kernel.Thread32First.argtypes = [wintypes.HANDLE, ctypes.POINTER(ThreadEntry)]
        self.kernel.Thread32Next.argtypes = [wintypes.HANDLE, ctypes.POINTER(ThreadEntry)]
        self.kernel.OpenThread.argtypes = [wintypes.DWORD, wintypes.BOOL, wintypes.DWORD]
        self.kernel.OpenThread.restype = wintypes.HANDLE
        self.kernel.ResumeThread.argtypes = [wintypes.HANDLE]
        self.kernel.ResumeThread.restype = wintypes.DWORD
        snapshot = self.kernel.CreateToolhelp32Snapshot(4, 0)  # TH32CS_SNAPTHREAD
        require(snapshot not in (None, ctypes.c_void_p(-1).value), "Windows thread snapshot failed")
        resumed = []
        try:
            entry = ThreadEntry()
            entry.dwSize = ctypes.sizeof(entry)
            present = self.kernel.Thread32First(snapshot, ctypes.byref(entry))
            while present:
                if entry.th32OwnerProcessID == process.pid:
                    thread = self.kernel.OpenThread(2, False, entry.th32ThreadID)
                    require(bool(thread), "Windows owned thread open failed")
                    try:
                        previous_count = self.kernel.ResumeThread(thread)
                        require(previous_count != 0xFFFFFFFF, "Windows owned thread resume failed")
                        resumed.append({"threadId": entry.th32ThreadID, "previousSuspendCount": previous_count})
                    finally:
                        self.kernel.CloseHandle(thread)
                present = self.kernel.Thread32Next(snapshot, ctypes.byref(entry))
        finally:
            self.kernel.CloseHandle(snapshot)
        require(
            any(item["previousSuspendCount"] == 1 for item in resumed),
            "Windows suspended child primary thread was not resumed",
        )
        return resumed

    def terminate(self):
        require(bool(self.kernel.TerminateJobObject(self.handle, 1)), "Windows job termination failed")

    def close(self):
        if self.handle:
            self.kernel.CloseHandle(self.handle)
            self.handle = None


class NativeProcess:
    def __init__(self, receipt, name, argv, cwd, env, rpc=True):
        self.receipt, self.name, self.rpc = receipt, name, rpc
        self.queue = queue.Queue(maxsize=MAX_RECORDS)
        self.frames = []
        self.stdout = []
        self.discarded = set()
        self.process = None
        self.job = None
        self.threads = []
        self.closed = False
        receipt.record(
            "launch",
            process=name,
            argv=argv,
            cwd=str(cwd),
            environmentKeys=sorted(env),
            shell=False,
            cleanup="Windows owned job" if os.name == "nt" else "owned process group",
        )
        try:
            self.job = WindowsJob() if os.name == "nt" else None
            self.process = subprocess.Popen(
                argv,
                cwd=cwd,
                env=env,
                stdin=subprocess.PIPE,
                stdout=subprocess.PIPE,
                stderr=subprocess.PIPE,
                shell=False,
                creationflags=0x4 if os.name == "nt" else 0,  # CREATE_SUSPENDED
                start_new_session=os.name != "nt",
            )
            if self.job:
                resumed_threads = self.job.attach_and_resume(self.process)
                receipt.record(
                    "windows_owned_threads_resumed", process=name, pid=self.process.pid, threads=resumed_threads
                )
            receipt.record("process_identity", process=name, pid=self.process.pid)
            for label, stream in (("stdout", self.process.stdout), ("stderr", self.process.stderr)):
                thread = threading.Thread(target=self.consume, args=(label, stream), daemon=True)
                thread.start()
                self.threads.append(thread)
        except Exception:
            if self.process:
                self.process.kill()
                self.process.wait(timeout=10)
                for stream in (self.process.stdin, self.process.stdout, self.process.stderr):
                    stream.close()
            if self.job:
                self.job.close()
            raise

    def consume(self, label, stream):
        try:
            while True:
                line = stream.readline(MAX_LINE + 1)
                if not line:
                    return
                if len(line) > MAX_LINE:
                    self.receipt.fail_capture("native output line exceeds bound")
                    continue
                try:
                    text = line.decode("utf-8").rstrip("\r\n")
                except UnicodeDecodeError:
                    self.receipt.fail_capture("native " + label + " output is not valid UTF-8")
                    self.receipt.record(
                        "native_output", "failed", process=self.name, stream=label, error="invalid UTF-8"
                    )
                    continue
                if not self.receipt.check_raw(text):
                    self.receipt.fail_capture("credential detected in native output; redacted before persistence")
                text = self.receipt.sanitize(text)
                frame = None
                if label == "stdout" and self.rpc:
                    try:
                        frame = strict_json(text)
                        require(
                            isinstance(frame, dict) and isinstance(frame.get("type"), str),
                            "malformed native frame identity",
                        )
                    except (ValueError, WitnessError):
                        self.receipt.record("native_output", "failed", process=self.name, stream=label, raw=text)
                        self.receipt.fail_capture("invalid native JSON frame")
                        continue
                observation = self.receipt.record(
                    "native_output", process=self.name, stream=label, raw=text, frame=frame
                )
                if observation is None:
                    continue
                if label == "stdout":
                    if not self.rpc:
                        self.stdout.append(text)
                    else:
                        try:
                            self.queue.put_nowait((observation["index"], frame))
                        except queue.Full:
                            self.receipt.fail_capture("native reader queue exceeds bound")
        except Exception:
            self.receipt.fail_capture("native output reader failed")

    def send(self, command, **fields):
        self.receipt.check()
        value = {"id": str(uuid.uuid4()), "type": command, **fields}
        encoded = (json.dumps(value, ensure_ascii=True) + "\n").encode("utf-8")
        require(len(encoded) <= 4096, "native request exceeds single-pipe-buffer bound")
        self.receipt.record("request", process=self.name, argvCommand=command, request=value)
        require(self.process.poll() is None, "native process exited before request")
        # Commands are small and sent serially while the independent readers drain.
        sent = self.process.stdin.write(encoded)
        require(sent == len(encoded), "incomplete native request write")
        self.process.stdin.flush()
        return value["id"]

    def next(self, deadline):
        while time.monotonic() < deadline:
            self.receipt.check()
            try:
                index, frame = self.queue.get(timeout=min(0.2, max(0.001, deadline - time.monotonic())))
            except queue.Empty:
                require(self.process.poll() is None, "native process exited while awaiting frame")
                continue
            self.frames.append((index, frame))
            if frame["type"] == "extension_ui_request":
                require(
                    frame.get("method") in ("setWidget", "setStatus", "notify"),
                    "actionable native UI request refused unattended evidence",
                )
            if frame["type"] == "response":
                require(
                    isinstance(frame.get("id"), str)
                    and isinstance(frame.get("command"), str)
                    and isinstance(frame.get("success"), bool),
                    "malformed native response identity",
                )
                if frame["id"] in self.discarded:
                    self.receipt.record(
                        "discard_prompt_ack",
                        process=self.name,
                        transportId=frame["id"],
                        nativeObservation=index,
                        ownership="not delivered to witness request owner",
                    )
                    self.discarded.remove(frame["id"])
                    continue
            if frame["type"] == "tool_execution_end":
                require(frame.get("isError") is not True, "native tool effect failed")
            if frame["type"] == "message_end" and frame.get("message", {}).get("role") == "assistant":
                require(frame["message"].get("stopReason") != "error", "native provider turn failed")
            return index, frame
        raise WitnessError("native observation deadline exceeded")

    def response(self, request_id, command, timeout=60, expected_success=True):
        deadline = time.monotonic() + timeout
        while True:
            _, frame = self.next(deadline)
            if frame["type"] == "response":
                require(
                    frame["id"] == request_id and frame["command"] == command, "unexpected native response identity"
                )
                require(frame["success"] is expected_success, "native command refused or unexpectedly accepted")
                return frame

    def request(self, command, timeout=60, expected_success=True, **fields):
        return self.response(self.send(command, **fields), command, timeout, expected_success).get("data", {})

    def idle_event(self, start, timeout=TURN_TIMEOUT):
        deadline = time.monotonic() + timeout
        cursor, idle = start, False
        while not idle:
            while cursor < len(self.frames) and not idle:
                idle = self.frames[cursor][1]["type"] == "agent_idle"
                cursor += 1
            if not idle:
                self.next(deadline)
        kinds = [frame["type"] for _, frame in self.frames[start:]]
        require("agent_start" in kinds, "no native agent_start observed")
        require("agent_end" in kinds and "agent_settled" in kinds, "native settlement events missing")
        require(
            kinds.index("agent_start")
            < kinds.index("agent_end")
            < kinds.index("agent_settled")
            < kinds.index("agent_idle"),
            "native settlement order invalid",
        )

    def finish_cli(self):
        try:
            self.process.wait(timeout=120)
        except subprocess.TimeoutExpired:
            raise WitnessError("native CLI metadata deadline exceeded") from None
        self.stop()
        self.receipt.check()
        require(self.process.returncode == 0, "native CLI metadata command failed")
        return "\n".join(self.stdout)

    def stop(self):
        if self.closed:
            return
        self.closed = True
        error = None
        try:
            if self.job:
                self.job.terminate()
            else:
                with contextlib.suppress(ProcessLookupError):
                    os.killpg(self.process.pid, signal.SIGTERM)
            try:
                self.process.wait(timeout=10)
            except subprocess.TimeoutExpired:
                if self.job:
                    self.job.terminate()
                else:
                    os.killpg(self.process.pid, signal.SIGKILL)
                self.process.wait(timeout=10)
            if not self.job:
                with contextlib.suppress(ProcessLookupError):
                    os.killpg(self.process.pid, signal.SIGKILL)
        except Exception:
            error = "native process cleanup failed"
        finally:
            if self.job:
                self.job.close()
            if self.process.poll() is None:
                try:
                    self.process.kill()
                    self.process.wait(timeout=10)
                except Exception:
                    error = "owned native process did not exit after cleanup"
            if self.process.stdin:
                self.process.stdin.close()
            for thread in self.threads:
                thread.join(timeout=10)
            if any(thread.is_alive() for thread in self.threads):
                error = "native pipe reader did not drain after owned descendant termination"
            else:
                self.process.stdout.close()
                self.process.stderr.close()
            self.receipt.record(
                "process_stop",
                "failed" if error else "passed",
                process=self.name,
                pid=self.process.pid,
                exitCode=self.process.poll(),
                readersDrained=not any(thread.is_alive() for thread in self.threads),
            )
        if error:
            raise WitnessError(error)


def isolated_environment(root):
    # Never inherit provider credentials, proxy settings, git settings, NODE_OPTIONS,
    # certificate overrides, or the real user's agent/config directories.
    allowed = {"SYSTEMROOT", "WINDIR", "COMSPEC", "PATHEXT"} if os.name == "nt" else set()
    env = {key: value for key, value in os.environ.items() if key.upper() in allowed}
    home, temp = root / "home", root / "temp"
    env.update(
        HOME=str(home),
        USERPROFILE=str(home),
        APPDATA=str(home / "AppData/Roaming"),
        LOCALAPPDATA=str(home / "AppData/Local"),
        XDG_CONFIG_HOME=str(home / ".config"),
        XDG_CACHE_HOME=str(home / ".cache"),
        XDG_DATA_HOME=str(home / ".local/share"),
        TEMP=str(temp),
        TMP=str(temp),
        TMPDIR=str(temp),
        OMO_CODING_AGENT_DIR=str(root / "agent"),
        DO_NOT_TRACK="1",
        OMO_DISABLE_POSTHOG="1",
        LANG="C.UTF-8",
        LC_ALL="C.UTF-8",
    )
    if os.name == "nt":
        env["PATH"] = str(pathlib.Path(env.get("SystemRoot", env.get("SYSTEMROOT", "C:/Windows"))) / "System32")
    else:
        env["PATH"] = "/usr/bin:/bin"
    for path in (
        home,
        temp,
        root / "agent",
        root / "sessions",
        home / "AppData/Roaming",
        home / "AppData/Local",
        home / ".config",
        home / ".cache",
        home / ".local/share",
    ):
        path.mkdir(mode=0o700, parents=True, exist_ok=True)
    return env
