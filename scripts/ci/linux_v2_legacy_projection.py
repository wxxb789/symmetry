"""Strict allowlisted projection for legacy Linux v1 evidence and daemon slog tails."""

from __future__ import annotations

import json
import re

from linux_v2_evidence_schemas import (
    BARRIER_KEYS,
    DAEMON_LOG_INT_KEYS,
    DAEMON_LOG_INT_LIMIT,
    DAEMON_LOG_LEVELS,
    DAEMON_LOG_MESSAGES,
    DAEMON_LOG_TEXT_VALUES,
    DAEMON_LOG_TIME,
    EXIT_KEYS,
    HELLO_ANCHOR_KEYS,
    HELLO_KEYS,
    JOURNAL_KEYS,
    LEGACY_DAEMON_LOG_LABEL,
    LEGACY_HELPER_SCAN_CRASH_STAGES,
    LEGACY_NEGATIVE_KEYS,
    LEGACY_REPLAY_KEYS,
    LEGACY_SPINE_KEYS,
    METADATA_KEYS,
    OWNER_KEYS,
    PID_IDENTITY_KEYS,
    PID_REUSE_CRASH_KEYS,
    PID_REUSE_KEYS,
    PROCESS_KEYS,
    RECEIPT_KEYS,
    SAFE_HASH,
    SAFE_TEXT,
    SCAN_KEYS,
    SCAN_PROGRESS_KEYS,
    fail,
    reject_duplicate_keys,
    reject_unknown,
)


def require_object(value, context: str) -> dict:
    if not isinstance(value, dict):
        fail(f"legacy {context} must be an object")
    return value


def safe_text(value, context: str) -> str:
    if not isinstance(value, str) or not SAFE_TEXT.fullmatch(value):
        fail(f"legacy {context} is not a bounded safe value")
    return value


def safe_hash(value, context: str) -> str:
    if not isinstance(value, str) or not SAFE_HASH.fullmatch(value):
        fail(f"legacy {context} is not a source or binary digest")
    return value.lower()


def safe_int(value, context: str) -> int:
    if isinstance(value, bool) or not isinstance(value, int) or value < -1 or value > (1 << 63) - 1:
        fail(f"legacy {context} is not a bounded integer")
    return value


def safe_bool(value, context: str) -> bool:
    if not isinstance(value, bool):
        fail(f"legacy {context} is not boolean")
    return value


def project_metadata(value) -> dict:
    source = require_object(value, "metadata")
    reject_unknown(source, METADATA_KEYS, "metadata")
    required = ("subject", "tree", "tree_sha256", "source_sha256", "binary_sha256")
    if any(key not in source for key in required):
        fail("legacy metadata omits source or binary identity")
    result = {key: safe_hash(source[key], f"metadata.{key}") for key in required}
    for key in ("go_version", "kernel_release", "goos", "goarch", "tree_digest", "dirty_status_sha256"):
        if key in source:
            result[key] = (
                safe_hash(source[key], f"metadata.{key}")
                if key.endswith("sha256") or key == "tree_digest"
                else safe_text(source[key], f"metadata.{key}")
            )
    return result


def project_exit(value, context: str) -> dict:
    source = require_object(value, context)
    reject_unknown(source, EXIT_KEYS, context)
    result = {}
    for key in ("requested_signal", "signal"):
        if key in source:
            result[key] = safe_text(source[key], f"{context}.{key}")
    for key in ("signaled",):
        if key in source:
            result[key] = safe_bool(source[key], f"{context}.{key}")
    if "exit_code" in source:
        result["exit_code"] = safe_int(source["exit_code"], f"{context}.exit_code")
    return result


def project_receipt(value, context: str) -> dict:
    source = require_object(value, context)
    reject_unknown(source, RECEIPT_KEYS, context)
    required = {
        "version",
        "legacy_v1_no_v2_proof",
        "status",
        "target_pid",
        "target_identity",
        "pipe_token_sha256",
        "supervisor_pid",
        "supervisor_identity",
        "active_processes",
    }
    missing = required - set(source)
    if missing:
        fail(f"legacy {context} omits required fields: {', '.join(sorted(missing))}")
    result = {}
    for key, child in source.items():
        if key in ("version", "target_pid", "supervisor_pid", "active_processes"):
            result[key] = safe_int(child, f"{context}.{key}")
        elif key == "legacy_v1_no_v2_proof":
            result[key] = safe_bool(child, f"{context}.{key}")
        elif key.endswith("sha256"):
            result[key] = safe_hash(child, f"{context}.{key}")
        else:
            result[key] = safe_text(child, f"{context}.{key}")
    return result


def project_owner(value, context: str, *, handoff: bool = False) -> dict:
    source = require_object(value, context)
    reject_unknown(source, OWNER_KEYS, context)
    required = {"target_pid", "target_identity", "supervisor_pid", "supervisor_identity", "has_stop_receipt"}
    missing = required - set(source)
    if missing:
        fail(f"legacy {context} omits required fields: {', '.join(sorted(missing))}")
    result = {}
    for key, child in source.items():
        if key in ("target_pid", "supervisor_pid"):
            result[key] = safe_int(child, f"{context}.{key}")
        elif key == "has_stop_receipt":
            result[key] = safe_bool(child, f"{context}.{key}")
        elif key.endswith("sha256"):
            result[key] = safe_hash(child, f"{context}.{key}")
        elif (
            key == "supervisor_identity"
            and child == ""
            and handoff
            and source["supervisor_pid"] == 0
            and source["has_stop_receipt"] is False
        ):
            # A prepared handoff has not bound a supervisor; authority and receipts never use this shape.
            result[key] = ""
        else:
            result[key] = safe_text(child, f"{context}.{key}")
    return result


def project_scan_progress(value, context: str) -> dict:
    source = require_object(value, context)
    reject_unknown(source, SCAN_PROGRESS_KEYS, context)
    return {
        key: safe_text(child, f"{context}.{key}") if key == "failure_kind" else safe_int(child, f"{context}.{key}")
        for key, child in source.items()
    }


def project_scan(value, context: str) -> dict:
    source = require_object(value, context)
    reject_unknown(source, SCAN_KEYS, context)
    result = {}
    for key, child in source.items():
        if key in ("helper", "mirror"):
            result[key] = project_scan_progress(child, f"{context}.{key}")
        elif key in ("target_pid", "supervisor_pid"):
            result[key] = safe_int(child, f"{context}.{key}")
        else:
            result[key] = safe_text(child, f"{context}.{key}")
    return result


def project_journal(value, context: str) -> dict:
    source = require_object(value, context)
    reject_unknown(source, JOURNAL_KEYS, context)
    required = {
        "raw_sha256",
        "generation",
        "local_state",
        "has_process_details",
        "containment_unproven",
        "retain_workspace",
        "pending_events",
        "pending_transitions",
    }
    missing = required - set(source)
    if missing:
        fail(f"legacy {context} omits required fields: {', '.join(sorted(missing))}")
    handoff = source.get("handoff")
    if (
        isinstance(handoff, dict)
        and handoff.get("supervisor_identity") == ""
        and (
            any(key in source for key in ("stop_receipt", "authority", "containment_scans"))
            or source["has_process_details"] is not False
            or source.get("pid", 0) != 0
            or source.get("process_identity", "") != ""
        )
    ):
        fail(f"legacy {context} unbound handoff contradicts bound process, receipt, authority, or scan evidence")
    result = {}
    for key, child in source.items():
        if key in ("path", "run_id", "at", "started_at", "lease_expires_at"):
            continue
        if key in ("generation", "pid", "pending_events", "pending_transitions"):
            result[key] = safe_int(child, f"{context}.{key}")
        elif key in ("has_process_details", "containment_unproven", "retain_workspace"):
            result[key] = safe_bool(child, f"{context}.{key}")
        elif key == "raw_sha256":
            result[key] = safe_hash(child, f"{context}.{key}")
        elif key == "containment_scans":
            result[key] = project_scan(child, f"{context}.{key}")
        elif key == "stop_receipt":
            result[key] = project_receipt(child, f"{context}.{key}")
        elif key in ("handoff", "authority"):
            result[key] = project_owner(child, f"{context}.{key}", handoff=key == "handoff")
        else:
            result[key] = safe_text(child, f"{context}.{key}")
    return result


def project_process(value, context: str) -> dict:
    source = require_object(value, context)
    reject_unknown(source, PROCESS_KEYS, context)
    required = {"role", "pid", "exists"}
    missing = required - set(source)
    if missing:
        fail(f"legacy {context} omits required fields: {', '.join(sorted(missing))}")
    result = {}
    for key, child in source.items():
        if key in ("at", "error"):
            continue
        if key in ("pid", "pgrp", "session", "start_time"):
            result[key] = safe_int(child, f"{context}.{key}")
        elif key == "exists":
            result[key] = safe_bool(child, f"{context}.{key}")
        else:
            result[key] = safe_text(child, f"{context}.{key}")
    return result


def project_assertions(value, context: str) -> dict:
    source = require_object(value, context)
    result = {}
    for key, child in source.items():
        result[safe_text(key, f"{context} key")] = safe_bool(child, f"{context}.{key}")
    return result


def project_barrier(value, context: str) -> dict:
    source = require_object(value, context)
    reject_unknown(source, BARRIER_KEYS, context)
    required = {"generation", "pid", "identity", "receipt"}
    missing = required - set(source)
    if missing:
        fail(f"legacy {context} omits required fields: {', '.join(sorted(missing))}")
    result = {}
    for key, child in source.items():
        if key in ("run_id",):
            continue
        if key in ("generation", "pid"):
            result[key] = safe_int(child, f"{context}.{key}")
        elif key == "receipt":
            result[key] = project_receipt(child, f"{context}.receipt")
        else:
            result[key] = safe_text(child, f"{context}.{key}")
    return result


def project_hello_anchor(value, context: str) -> dict:
    source = require_object(value, context)
    reject_unknown(source, HELLO_ANCHOR_KEYS, context)
    return {
        key: safe_text(child, f"{context}.{key}") if key == "target_identity" else safe_int(child, f"{context}.{key}")
        for key, child in source.items()
    }


def project_hello(value) -> dict:
    source = require_object(value, "helper_hello")
    reject_unknown(source, HELLO_KEYS, "helper_hello")
    result = {}
    for key, child in source.items():
        if key in ("actual", "transmitted"):
            result[key] = project_hello_anchor(child, f"helper_hello.{key}")
        elif key == "supervisor_pid":
            result[key] = safe_int(child, f"helper_hello.{key}")
        else:
            result[key] = safe_text(child, f"helper_hello.{key}")
    return result


def project_pid_identity(value, context: str) -> dict:
    source = require_object(value, context)
    reject_unknown(source, PID_IDENTITY_KEYS, context)
    return {
        key: safe_text(child, f"{context}.{key}") if key == "identity" else safe_int(child, f"{context}.{key}")
        for key, child in source.items()
    }


def project_pid_reuse(value) -> dict:
    source = require_object(value, "pid_reuse")
    reject_unknown(source, PID_REUSE_KEYS, "pid_reuse")
    result = {}
    integer_fields = {
        "parent_pid_namespace_inode",
        "private_pid_namespace_inode",
        "parent_network_namespace_inode",
        "private_network_namespace_inode",
        "namespace_allocator_reset_to",
    }
    boolean_fields = {
        "pidfd_group_signal_supported",
        "owner_stop_before_proof_reached",
        "owner_stop_before_proof_release",
        "recovery_helper_scan_seal_eligible",
        "recovery_helper_scan_seal_eligible_after_proof",
        "recovery_stop_failure_observed",
        "recovery_runtime_registered",
    }
    for key, child in source.items():
        if key in integer_fields:
            result[key] = safe_int(child, f"pid_reuse.{key}")
        elif key in boolean_fields:
            result[key] = safe_bool(child, f"pid_reuse.{key}")
        elif key in ("control_url_sha256", "owner_stop_before_proof_reached_sha256"):
            result[key] = safe_hash(child, f"pid_reuse.{key}")
        elif key in ("original_target", "helper", "replacement"):
            result[key] = project_pid_identity(child, f"pid_reuse.{key}")
        elif key == "assertions":
            result[key] = project_assertions(child, "pid_reuse.assertions")
        elif key == "crash_statuses":
            if not isinstance(child, list):
                fail("legacy pid_reuse.crash_statuses must be a list")
            crashes = []
            for index, item in enumerate(child):
                projected_item = require_object(item, f"pid_reuse.crash_statuses[{index}]")
                reject_unknown(projected_item, PID_REUSE_CRASH_KEYS, f"pid_reuse.crash_statuses[{index}]")
                crashes.append(
                    {
                        "stage": safe_text(projected_item["stage"], "pid_reuse crash stage"),
                        "status": project_exit(projected_item["status"], "pid_reuse crash status"),
                    }
                )
            result[key] = crashes
        elif key == "recovery_daemon_shutdown":
            result[key] = project_exit(child, "pid_reuse.recovery_daemon_shutdown")
        elif key == "output_digests":
            digests = require_object(child, "pid_reuse.output_digests")
            projected = {}
            for name, digest in digests.items():
                safe_name = safe_text(name, "pid_reuse output digest key")
                if not isinstance(digest, str) or not re.fullmatch(r"[0-9]+ bytes sha256[:=][a-fA-F0-9]{64}", digest):
                    fail("legacy output digest is not a byte-count and SHA-256")
                projected[safe_name] = digest.lower()
            result[key] = projected
        elif key in ("owner_stop_proof_result",):
            result[key] = safe_text(child, f"pid_reuse.{key}")
        # IDs, paths, allocator contents, event/log text, flags, and notes are intentionally private.
    return result


def project_daemon_log_record(value) -> dict | None:
    """Project one daemon slog line to its allowlisted, private-free shape.

    The record keeps its time and level whenever both match the shapes the
    daemon's own JSON log handler emits, so the daemon's activity timeline
    survives even when its message text cannot be published. Every other field
    is dropped: identities, paths, error text and any unknown attribute. `msg`
    and the five text fields survive only as literals the daemon code writes.
    """
    if not isinstance(value, dict):
        return None
    time_value = value.get("time")
    level = value.get("level")
    if not (
        isinstance(level, str)
        and level in DAEMON_LOG_LEVELS
        and isinstance(time_value, str)
        and DAEMON_LOG_TIME.fullmatch(time_value)
    ):
        return None
    record = {"time": time_value, "level": level}
    message = value.get("msg")
    if isinstance(message, str) and message in DAEMON_LOG_MESSAGES:
        record["msg"] = message
    for key, allowed in DAEMON_LOG_TEXT_VALUES.items():
        child = value.get(key)
        if isinstance(child, str) and child in allowed:
            record[key] = child
    for key in DAEMON_LOG_INT_KEYS:
        child = value.get(key)
        if (
            isinstance(child, int)
            and not isinstance(child, bool)
            and -DAEMON_LOG_INT_LIMIT < child < DAEMON_LOG_INT_LIMIT
        ):
            record[key] = child
    return record


def sanitize_daemon_log_tail(raw: bytes) -> tuple[list[dict], int]:
    messages = []
    dropped = 0
    for line in raw.split(b"\n"):
        if not line:
            continue
        try:
            value = json.loads(line.decode("utf-8", errors="strict"), object_pairs_hook=reject_duplicate_keys)
        except (UnicodeError, ValueError, json.JSONDecodeError):
            value = None
        record = None if value is None else project_daemon_log_record(value)
        if record is None:
            dropped += 1
            continue
        messages.append(record)
    return messages, dropped


def build_daemon_log_document(case: str, stream: str, raw: bytes, truncated: bool) -> bytes:
    messages, dropped = sanitize_daemon_log_tail(raw)
    document = {
        "version": 1,
        "case": case,
        "daemon": LEGACY_DAEMON_LOG_LABEL,
        "stream": stream,
        "truncated": truncated,
        "dropped_lines": dropped,
        "messages": messages,
    }
    return json.dumps(document, separators=(",", ":"), sort_keys=True).encode("utf-8") + b"\n"


def project_legacy_document(document: dict) -> dict:
    if "raw_journal_snapshots" in document:
        family = "replay"
        allowed = LEGACY_REPLAY_KEYS
    elif "assertions" in document or "pid_reuse" in document or "helper_hello" in document:
        family = "negative"
        allowed = LEGACY_NEGATIVE_KEYS
        if isinstance(document.get("case"), str) and document["case"] in LEGACY_HELPER_SCAN_CRASH_STAGES:
            allowed = allowed | {"stage"}
    else:
        family = "spine"
        allowed = LEGACY_SPINE_KEYS
    reject_unknown(document, allowed, f"{family} evidence")
    required = ("version", "case", "metadata", "journal_snapshots", "process_snapshots")
    if any(key not in document for key in required):
        fail(f"legacy {family} evidence omits required proof fields")
    result = {
        "version": safe_int(document["version"], "version"),
        "family": family,
        "case": safe_text(document["case"], "case"),
        "metadata": project_metadata(document["metadata"]),
    }
    if "stage" in document:
        result["stage"] = safe_text(document["stage"], "stage")
        if (
            result["case"] in LEGACY_HELPER_SCAN_CRASH_STAGES
            and result["stage"] not in LEGACY_HELPER_SCAN_CRASH_STAGES[result["case"]]
        ):
            fail("legacy helper scan crash stage is not allowlisted")
    if "status" in document:
        result["status"] = safe_text(document["status"], "status")
    for key in ("crash", "crash_after_stop_receipt"):
        if key in document:
            result[key] = project_exit(document[key], key)
    if "crash_statuses" in document:
        if not isinstance(document["crash_statuses"], list):
            fail("legacy crash_statuses must be a list")
        result["crash_statuses"] = [
            project_exit(item, f"crash_statuses[{index}]") for index, item in enumerate(document["crash_statuses"])
        ]
    journal_snapshots = document["journal_snapshots"]
    process_snapshots = document["process_snapshots"]
    if journal_snapshots is not None and not isinstance(journal_snapshots, list):
        fail("legacy journal_snapshots must be a list or null")
    if process_snapshots is not None and not isinstance(process_snapshots, list):
        fail("legacy process_snapshots must be a list or null")
    result["journal_snapshots"] = (
        None
        if journal_snapshots is None
        else [project_journal(item, f"journal_snapshots[{index}]") for index, item in enumerate(journal_snapshots)]
    )
    result["process_snapshots"] = (
        None
        if process_snapshots is None
        else [project_process(item, f"process_snapshots[{index}]") for index, item in enumerate(process_snapshots)]
    )
    for key in ("stop_receipt_before_release", "receipt_before_clear"):
        if key in document:
            result[key] = project_receipt(document[key], key)
    for key in ("stop_receipt_reached", "stop_receipt_barrier_reached", "replay_receipt_barrier_reached"):
        if key in document:
            result[key] = project_barrier(document[key], key)
    for key in ("replay_count",):
        if key in document:
            result[key] = safe_int(document[key], key)
    for key in ("exact_receipt_replay", "clear_observed", "response_drop_fired", "duplicate_stop_seen"):
        if key in document:
            result[key] = safe_bool(document[key], key)
    if "response_drop_operation" in document:
        result["response_drop_operation"] = safe_text(document["response_drop_operation"], "response_drop_operation")
    if "assertions" in document:
        result["assertions"] = project_assertions(document["assertions"], "assertions")
    if "helper_hello" in document:
        result["helper_hello"] = project_hello(document["helper_hello"])
    if "pid_reuse" in document:
        result["pid_reuse"] = project_pid_reuse(document["pid_reuse"])
    return result
