"""Read the stale-leaf fixture's private state as A; emit only timing and presence."""

import hashlib
import json
import os
import pathlib
import re
import stat
import sys
import time

TIMELINE_FILE = "stale-leaf-timeline.json"
MARKER_FILES = (
    "reservation_durable.json", "create_started.json", "leaf_bound.json", "helper_bound.json",
    "launcher_bound.json", "gate_bound.json", "handoff_prepared.json", "handoff_committed.json",
    "lease_armed.json", "checkout_ready.json", "native_release.json", "native_turn_started.json",
    "detached_child_live.json", "stop_receipt_durable.json", "leaf_removed.json", "journal_cleared.json",
    "release",
)
RECEIPT_PARENTS = ("containment_authority", "containment_handoff")
MAX_PRIVATE_BYTES = 2 << 20
RUN_ID = re.compile(r"[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}", re.IGNORECASE | re.ASCII)


def read_private_object(path: pathlib.Path) -> tuple[dict, int]:
    fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    with os.fdopen(fd, "rb") as stream:
        info = os.fstat(stream.fileno())
        if not stat.S_ISREG(info.st_mode) or info.st_size > MAX_PRIVATE_BYTES:
            raise ValueError("unavailable private object")
        raw = stream.read(MAX_PRIVATE_BYTES + 1)
        if len(raw) != info.st_size or os.fstat(stream.fileno()).st_mtime_ns != info.st_mtime_ns:
            raise ValueError("private object changed while being read")
        document = json.loads(raw)
        if not isinstance(document, dict):
            raise ValueError("invalid private object")
        return document, info.st_mtime_ns


def journal_snapshot(request: pathlib.Path, journals: pathlib.Path) -> dict | None:
    try:
        document, _ = read_private_object(request)
        key = document["run_key"]
        run_id, generation = key["run_id"], key["generation"]
        if not isinstance(run_id, str) or not RUN_ID.fullmatch(run_id):
            return None
        if type(generation) is not int or not 0 < generation < (1 << 63):
            return None
        # Match the Store's exact RunKey filename, and also bind the decoded journal.
        digest = hashlib.sha256(f"{run_id}\0{generation}".encode("ascii")).hexdigest()
        try:
            journal, mtime_ns = read_private_object(journals / f"journal-{digest}.json")
        except FileNotFoundError:
            journal, mtime_ns = {}, None
        journal_generation = journal.get("generation")
        if mtime_ns is not None and (
            journal.get("run_id") != run_id or type(journal_generation) is not int or journal_generation != generation
        ):
            return None
        result = {"mtime_unix_ns": mtime_ns}
        for field in RECEIPT_PARENTS:
            parent = journal.get(field)
            result[f"{field}_stop_receipt"] = isinstance(parent, dict) and isinstance(parent.get("stop_receipt"), dict)
        return result
    except (OSError, ValueError, TypeError, KeyError, RecursionError):
        return None


def marker_snapshot(directory: pathlib.Path) -> dict | None:
    markers = {}
    try:
        if not stat.S_ISDIR(directory.lstat().st_mode):
            return None
        for name in MARKER_FILES:
            try:
                info = (directory / name).lstat()
            except FileNotFoundError:
                continue
            if stat.S_ISREG(info.st_mode):
                markers[name] = info.st_mtime_ns
    except OSError:
        return None
    return markers


def valid_timeline(document: dict) -> bool:
    def timestamp(value: object) -> bool:
        return type(value) is int and 0 < value < (1 << 63)

    if set(document) != {"captured_at_unix_ns", "markers", "journal"} or not timestamp(document["captured_at_unix_ns"]):
        return False
    markers, journal = document["markers"], document["journal"]
    if markers is not None and (
        not isinstance(markers, dict) or not all(name in MARKER_FILES and timestamp(at) for name, at in markers.items())
    ):
        return False
    receipt_fields = {f"{field}_stop_receipt" for field in RECEIPT_PARENTS}
    if journal is None:
        return True
    if not isinstance(journal, dict) or set(journal) != receipt_fields | {"mtime_unix_ns"}:
        return False
    if not all(type(journal[field]) is bool for field in receipt_fields):
        return False
    mtime = journal["mtime_unix_ns"]
    return timestamp(mtime) or (mtime is None and not any(journal[field] for field in receipt_fields))


if __name__ == "__main__":
    request_path, markers_path, journals_path = map(pathlib.Path, sys.argv[1:])
    print(json.dumps({
        "captured_at_unix_ns": time.time_ns(),
        "markers": marker_snapshot(markers_path),
        "journal": journal_snapshot(request_path, journals_path),
    }, separators=(",", ":"), sort_keys=True))
