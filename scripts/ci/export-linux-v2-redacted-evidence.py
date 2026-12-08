#!/usr/bin/env python3
"""Export only named, token-free Linux v2 witness summaries for CI review."""

from __future__ import annotations

import argparse
import contextlib
import hashlib
import json
import os
import pathlib
import re
import stat
import sys
import tempfile

from linux_v2_evidence_schemas import (
    CLEANUP_VEHICLE_WITNESS,
    COMPOSE_DIAGNOSTIC_OBSERVATIONS,
    COMPOSE_DIAGNOSTIC_STAGES,
    COMPOSE_DIAGNOSTICS,
    COMPOSE_REFUSAL_HASHES,
    COMPOSE_REFUSAL_PREDICATES,
    COMPOSE_WITNESSES,
    CONTAINMENT_KINDS,
    CREDENTIAL_GATED_CREDENTIAL_ENVIRONMENT_VARIABLE,
    CREDENTIAL_GATED_DECLARATION_TARGET,
    CREDENTIAL_GATED_LEGS,
    CREDENTIAL_GATED_MODE,
    DAEMON_LOG_MESSAGES,
    DAEMON_LOG_TEXT_VALUES,
    LEGACY_DAEMON_LOG_LABEL,
    LEGACY_DAEMON_LOG_STREAMS,
    LEGACY_DAEMON_LOG_TAIL_BYTES,
    LEGACY_WITNESSES,
    MANUAL_ACK_LOSS_STAGES,
    MANUAL_CASE_SET_FILES,
    MANUAL_RECEIPTS,
    MANUAL_STAGE_HOLDS,
    MANUAL_WITNESSES,
    MAX_EVIDENCE_SIZE,
    PI_DURABILITY_CASE_SETS,
    PI_VEHICLE_INDEPENDENT_WITNESSES,
    fail,
    reject_duplicate_keys,
    require_no_excluded_witness_file,
    validate_document,
)
from linux_v2_legacy_projection import build_daemon_log_document, project_legacy_document
from linux_v2_stale_leaf_timeline import TIMELINE_FILE, valid_timeline

__all__ = [
    "CREDENTIAL_GATED_CREDENTIAL_ENVIRONMENT_VARIABLE",
    "CREDENTIAL_GATED_DECLARATION_TARGET",
    "CREDENTIAL_GATED_LEGS",
    "CREDENTIAL_GATED_MODE",
    "DAEMON_LOG_MESSAGES",
    "DAEMON_LOG_TEXT_VALUES",
    "MANUAL_ACK_LOSS_STAGES",
    "MANUAL_CASE_SET_FILES",
    "MANUAL_RECEIPTS",
    "MANUAL_STAGE_HOLDS",
    "MANUAL_WITNESSES",
    "PI_DURABILITY_CASE_SETS",
    "PI_VEHICLE_INDEPENDENT_WITNESSES",
    "require_no_excluded_witness_file",
    "validate_credential_gated_declaration",
]


def validate_compose_refusal(document: dict, harness: str) -> None:
    required = {
        "version",
        "case",
        "harness",
        "native_version",
        "generation",
        "run_state",
        "failure_stage",
        "probe_returned_err_native_unverified",
        "probe_returned_err_harness_unavailable",
        *COMPOSE_REFUSAL_PREDICATES,
        *COMPOSE_REFUSAL_HASHES,
    }
    if set(document) != required:
        fail("Compose refusal contains unexpected or missing fields")
    if (
        type(document["version"]) is not int
        or document["version"] != 1
        or document["case"] != "rootless_compose_native_work_item_refusal"
        or document["harness"] != harness
    ):
        fail("Compose refusal version, case or harness does not match its fixed filename")
    native_version = "1.5.2" if harness == "pi" else ""
    if (
        document["native_version"] != native_version
        or document["probe_returned_err_native_unverified"] is not (harness == "pi")
        or document["probe_returned_err_harness_unavailable"] is not (harness == "opencode")
    ):
        fail("Compose refusal does not match the production adapter availability projection")
    if (
        type(document["generation"]) is not int
        or not 0 < document["generation"] <= (1 << 63) - 1
        or document["run_state"] != "failed"
        or document["failure_stage"] != "linux_v2_required"
    ):
        fail("Compose refusal does not retain the exact durable failed Run boundary")
    for key in COMPOSE_REFUSAL_HASHES:
        if not isinstance(document[key], str) or not re.fullmatch(r"[a-f0-9]{64}", document[key]):
            fail("Compose refusal does not retain a redacted exact WorkItem/Run/runtime identity")
    if any(document[key] is not True for key in COMPOSE_REFUSAL_PREDICATES):
        fail("Compose refusal is missing a durable claim or no-process-authority predicate")


def validate_compose_diagnostic(document: dict, case: str) -> None:
    required = {"version", "case", "outcome", "stage"}
    if not required <= set(document) or set(document) - required - {"observation"}:
        fail("Compose diagnostic contains unexpected or missing fields")
    if type(document["version"]) is not int or document["version"] != 1 or document["case"] != case:
        fail("Compose diagnostic version or case does not match its fixed filename")
    stage = document["stage"]
    outcome = document["outcome"]
    if not isinstance(stage, str) or stage not in COMPOSE_DIAGNOSTIC_STAGES[case]:
        fail("Compose diagnostic stage is not allowlisted")
    if (
        not isinstance(outcome, str)
        or outcome not in {"passed", "failed"}
        or (outcome == "passed") != (stage == "complete")
    ):
        fail("Compose diagnostic outcome contradicts its stage")
    if "observation" in document:
        observation = document["observation"]
        if not isinstance(observation, str) or observation not in COMPOSE_DIAGNOSTIC_OBSERVATIONS.get(stage, set()):
            fail("Compose diagnostic observation is not allowlisted for its stage")


def read_json_regular(path: pathlib.Path) -> dict:
    raw, _ = read_regular(path, (), validate=False)
    try:
        document = json.loads(raw.decode("utf-8", errors="strict"), object_pairs_hook=reject_duplicate_keys)
    except (UnicodeError, ValueError, json.JSONDecodeError):
        fail("legacy evidence is not strict JSON")
    if not isinstance(document, dict):
        fail("legacy evidence root is not an object")
    # Legacy inputs intentionally contain private raw fields. Parse them strictly,
    # then project only the schema above rather than validating or copying raw bytes.
    return document


def read_regular(
    path: pathlib.Path,
    secret_values: tuple[bytes, ...],
    validate: bool = True,
    diagnostic_owner: tuple[int, int] | None = None,
) -> tuple[bytes, dict | None]:
    maximum_size = 2048 if diagnostic_owner is not None else MAX_EVIDENCE_SIZE
    info = path.lstat()
    if (
        not stat.S_ISREG(info.st_mode)
        or stat.S_IMODE(info.st_mode) != 0o600
        or info.st_size <= 0
        or info.st_size > maximum_size
    ):
        fail("allowlisted source must be a bounded regular file")
    if diagnostic_owner is not None and ((info.st_uid, info.st_gid) != diagnostic_owner or info.st_nlink != 1):
        fail("Compose diagnostic must be a bounded private singly-linked file")
    flags = os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0) | getattr(os, "O_CLOEXEC", 0)
    try:
        fd = os.open(path, flags)
        try:
            opened = os.fstat(fd)
            if not stat.S_ISREG(opened.st_mode) or opened.st_ino != info.st_ino or opened.st_dev != info.st_dev:
                fail("allowlisted source changed during open")
            if diagnostic_owner is not None and (
                (opened.st_uid, opened.st_gid) != diagnostic_owner
                or opened.st_nlink != 1
                or stat.S_IMODE(opened.st_mode) != 0o600
                or opened.st_size > maximum_size
            ):
                fail("Compose diagnostic changed its private file boundary")
            data = bytearray()
            while len(data) <= maximum_size:
                chunk = os.read(fd, min(65536, maximum_size + 1 - len(data)))
                if not chunk:
                    break
                data.extend(chunk)
        finally:
            os.close(fd)
    except OSError:
        fail("allowlisted source could not be read")
    raw = bytes(data)
    if len(raw) != info.st_size:
        fail("allowlisted source changed while being read")
    return raw, validate_document(raw, secret_values) if validate else None


def read_daemon_log_tail(path: pathlib.Path, maximum: int) -> tuple[bytes, bool]:
    """Read at most the last `maximum` bytes of one private daemon log.

    Unlike read_regular this file may be empty and its total size is not
    capped: only the tail is published, and the daemon that wrote it may still
    be appending. The identity re-check keeps the same symlink/short-write
    boundary every other allowlisted source passes; when the read starts
    mid-line, the partial first line is discarded before sanitization.
    """
    info = path.lstat()
    if not stat.S_ISREG(info.st_mode) or stat.S_IMODE(info.st_mode) != 0o600:
        fail("allowlisted daemon log must be a private regular file")
    flags = os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0) | getattr(os, "O_CLOEXEC", 0)
    try:
        fd = os.open(path, flags)
        try:
            opened = os.fstat(fd)
            if not stat.S_ISREG(opened.st_mode) or opened.st_ino != info.st_ino or opened.st_dev != info.st_dev:
                fail("allowlisted daemon log changed during open")
            truncated = opened.st_size > maximum
            os.lseek(fd, max(opened.st_size - maximum, 0), os.SEEK_SET)
            data = bytearray()
            while len(data) < maximum:
                chunk = os.read(fd, maximum - len(data))
                if not chunk:
                    break
                data.extend(chunk)
        finally:
            os.close(fd)
    except OSError:
        fail("allowlisted daemon log could not be read")
    raw = bytes(data)
    if truncated:
        boundary = raw.find(b"\n")
        raw = raw[boundary + 1 :] if boundary >= 0 else b""
    return raw, truncated


def atomic_write(directory: pathlib.Path, name: str, contents: bytes, uid: int, gid: int) -> None:
    temporary_fd, temporary_name = tempfile.mkstemp(prefix=".evidence-", dir=directory)
    try:
        os.fchmod(temporary_fd, 0o600)
        os.fchown(temporary_fd, uid, gid)
        view = memoryview(contents)
        while view:
            written = os.write(temporary_fd, view)
            if written <= 0:
                raise OSError("short write")
            view = view[written:]
        os.fsync(temporary_fd)
        os.close(temporary_fd)
        temporary_fd = -1
        os.replace(temporary_name, directory / name)
    finally:
        if temporary_fd >= 0:
            os.close(temporary_fd)
        with contextlib.suppress(FileNotFoundError):
            os.unlink(temporary_name)


def validate_pi_durability_witnesses(
    case_set: str,
    documents: dict,
    binary: str,
    binary_sha256: str,
    version_line: str,
    source_tree_digest: str,
    credential_gated_targets: frozenset = frozenset(),
) -> None:
    if not credential_gated_targets <= MANUAL_CASE_SET_FILES[case_set]:
        fail("credential-gated declaration names a witness outside its case set")
    expected = MANUAL_CASE_SET_FILES[case_set] - PI_VEHICLE_INDEPENDENT_WITNESSES - credential_gated_targets
    for target in sorted(expected):
        document = documents.get(target)
        if document is None:
            fail(f"pi durability witness is unavailable: {target}")
        if target == CLEANUP_VEHICLE_WITNESS:
            fixture = document.get("fixture")
            if not isinstance(fixture, dict) or fixture.get("runtime_kind") != "pi":
                fail(f"{target} does not record the pi vehicle runtime_kind")
            continue
        subject = document.get("subject")
        if (
            document.get("harness") != "pi"
            or document.get("native_binary") != binary
            or document.get("native_binary_sha256") != binary_sha256
            or document.get("native_version_line") != version_line
        ):
            fail(f"{target} pi durability witness does not bind the staged pi executable")
        if not isinstance(subject, dict) or subject.get("tree_digest") != source_tree_digest:
            fail(f"{target} pi durability witness does not bind --source-tree-digest")


def validate_credential_gated_declaration(document: dict, source_tree_digest: str) -> tuple[str, ...]:
    if set(document) != {"version", "mode", "credential_environment_variable", "harness", "source_tree_digest", "legs"}:
        fail("credential-gated declaration has unexpected or missing fields")
    if (
        type(document["version"]) is not int
        or document["version"] != 1
        or document["mode"] != CREDENTIAL_GATED_MODE
        or document["credential_environment_variable"] != CREDENTIAL_GATED_CREDENTIAL_ENVIRONMENT_VARIABLE
    ):
        fail("credential-gated declaration version, mode or credential variable does not match its fixed shape")
    if document["harness"] != "pi":
        fail("credential-gated declaration must bind the pi harness")
    if document["source_tree_digest"] != source_tree_digest:
        fail("credential-gated declaration does not bind --source-tree-digest")
    legs = document["legs"]
    if not isinstance(legs, list) or len(legs) != len(CREDENTIAL_GATED_LEGS):
        fail("credential-gated declaration must name exactly the pi authentic-provider legs")
    recorded = []
    for leg in legs:
        if not isinstance(leg, dict) or set(leg) != {"case", "test", "outcome", "test_result"}:
            fail("credential-gated declaration leg has unexpected or missing fields")
        if not all(isinstance(value, str) for value in leg.values()):
            fail("credential-gated declaration leg fields must be strings")
        if leg["test_result"] != ("failed" if leg["case"] == "pi_provider_action" else "not_run"):
            fail("credential-gated declaration does not bind the exact failed and unrun tests")
        recorded.append((leg["case"], leg["test"], leg["outcome"]))
    if sorted(recorded) != sorted((case, test, outcome) for case, test, outcome, _ in CREDENTIAL_GATED_LEGS):
        fail("credential-gated declaration legs do not match the exact pi authentic-provider legs")
    return tuple(sorted(case for case, _, _ in recorded))


def validate_credential_gated_witness(
    document: dict,
    target: str,
    case: str,
    test: str,
    source_tree_digest: str,
) -> None:
    if case != "pi_provider_action":
        fail(f"{target} was not run in the credential-gated case set")
    subject = document.get("subject")
    if (
        document.get("harness") != "pi"
        or document.get("case") != test
        or not isinstance(subject, dict)
        or subject.get("tree_digest") != source_tree_digest
        or document.get("provider_action_succeeded") is not False
    ):
        fail(f"{target} does not bind the declared pi provider failure")
    response = document.get("owner_witness_response")
    provider_action = response.get("provider_action") if isinstance(response, dict) else None
    if (
        document.get("owner_witness_outcome") == "completed"
        or (isinstance(response, dict) and response.get("outcome") == "completed")
        or (isinstance(provider_action, dict) and provider_action.get("outcome") == "succeeded")
    ):
        fail(f"{target} contradicts the declared pi provider failure")


def parse_and_validate_arguments() -> tuple[argparse.Namespace, pathlib.Path, int, int, tuple[bytes, ...]]:
    parser = argparse.ArgumentParser()
    parser.add_argument("mode", choices=("manual", "compose", "legacy"))
    parser.add_argument("output_directory")
    parser.add_argument("source_commit")
    parser.add_argument("run_status", choices=("passed", "failed"))
    parser.add_argument("--witness-root")
    parser.add_argument("--receipt-root")
    parser.add_argument("--secret-values-file")
    parser.add_argument("--runner-uid", type=int)
    parser.add_argument("--runner-gid", type=int)
    parser.add_argument("--case-set", choices=tuple(MANUAL_CASE_SET_FILES))
    parser.add_argument("--native-kind")
    parser.add_argument("--native-binary")
    parser.add_argument("--native-binary-sha256")
    parser.add_argument("--native-archive-sha256")
    parser.add_argument("--native-version-line")
    parser.add_argument("--source-tree-digest")
    parser.add_argument("--credential-gated-declaration")
    arguments = parser.parse_args()

    if arguments.credential_gated_declaration is not None:
        if arguments.mode != "manual" or arguments.case_set != "shared":
            fail("a credential-gated declaration is only defined for the manual shared case set")
        if arguments.run_status != "failed":
            fail("a credential-gated case set can never be exported as a passed run")
        if arguments.native_kind != "pi":
            fail("a credential-gated declaration requires --native-kind pi")

    native_kind = arguments.native_kind
    native_values = (
        native_kind,
        arguments.native_binary,
        arguments.native_binary_sha256,
        arguments.native_archive_sha256,
        arguments.native_version_line,
    )
    if any(value is not None for value in native_values) and not all(value is not None for value in native_values):
        fail(
            "native containment export requires --native-kind, --native-binary, --native-binary-sha256, "
            "--native-archive-sha256 and --native-version-line together"
        )
    if native_kind is not None and native_kind not in CONTAINMENT_KINDS and native_kind != "pi":
        fail(f"--native-kind {native_kind} is not a supported native kind")
    if native_kind in CONTAINMENT_KINDS and arguments.case_set != CONTAINMENT_KINDS[native_kind][0]:
        fail(f"--native-kind {native_kind} requires --case-set {CONTAINMENT_KINDS[native_kind][0]}")
    if native_kind == "pi" and arguments.case_set not in PI_DURABILITY_CASE_SETS:
        fail(f"--native-kind pi requires a retargeted durability case set, not {arguments.case_set}")
    if native_kind is not None and arguments.mode != "manual":
        fail("native containment export is available only in manual mode")
    if arguments.source_tree_digest is not None and not re.fullmatch(
        r"sha256:[0-9a-f]{64}", arguments.source_tree_digest
    ):
        fail("--source-tree-digest must be a sha256:<64 hex> tree digest")
    if native_kind is not None and arguments.source_tree_digest is None:
        fail("native containment export requires --source-tree-digest")

    output = pathlib.Path(arguments.output_directory)
    if not output.is_absolute() or output != pathlib.Path(os.path.normpath(str(output))):
        fail("output directory must be canonical and absolute")
    try:
        output_info = output.lstat()
    except OSError:
        fail("output directory is unavailable")
    if not stat.S_ISDIR(output_info.st_mode) or stat.S_ISLNK(output_info.st_mode):
        fail("output directory must be a real directory")
    runner_uid = os.getuid() if arguments.runner_uid is None else arguments.runner_uid
    runner_gid = os.getgid() if arguments.runner_gid is None else arguments.runner_gid
    if os.geteuid() != 0 and (runner_uid != os.getuid() or runner_gid != os.getgid()):
        fail("only root may export evidence on behalf of another user")
    if output_info.st_uid != runner_uid or stat.S_IMODE(output_info.st_mode) != 0o700:
        fail("output directory must be private to the runner")

    secret_values: tuple[bytes, ...] = ()
    if arguments.secret_values_file:
        try:
            secret_values = tuple(
                value for value in pathlib.Path(arguments.secret_values_file).read_bytes().split(b"\0") if value
            )
        except OSError:
            fail("private credential-scan file is unavailable")

    return arguments, output, runner_uid, runner_gid, secret_values


def collect_expected_sources(arguments: argparse.Namespace) -> tuple[list[tuple[pathlib.Path, str]], pathlib.Path, pathlib.Path | None]:
    expected: list[tuple[pathlib.Path, str]] = []
    receipt_root: pathlib.Path | None = None
    if arguments.mode == "manual":
        if not arguments.witness_root or not arguments.receipt_root or not arguments.case_set:
            fail("manual mode requires witness/Control receipt roots and one exact case set")
        witness_root = pathlib.Path(arguments.witness_root)
        receipt_root = pathlib.Path(arguments.receipt_root)
        expected.extend((witness_root / source, target) for source, target in MANUAL_WITNESSES)
        expected.extend(
            (
                witness_root / "stage-replay" / f"TestProductionLinuxV2StageCrashReplayMatrix_{stage}.json",
                f"stage-crash-replay-{stage}.json",
            )
            for stage in MANUAL_STAGE_HOLDS
        )
        expected.extend(
            (
                witness_root / "ack-loss-replay" / f"TestProductionLinuxV2AckLossReplayMatrix_{stage}.json",
                f"ack-loss-replay-{stage}.json",
            )
            for stage in MANUAL_ACK_LOSS_STAGES
        )
        expected.extend((receipt_root / source, target) for source, target in MANUAL_RECEIPTS)
        expected = [
            (source, target) for source, target in expected if target in MANUAL_CASE_SET_FILES[arguments.case_set]
        ]
        require_no_excluded_witness_file((witness_root, receipt_root), tuple(source for source, _ in expected))
    elif arguments.mode == "compose":
        if not arguments.witness_root:
            fail("Compose mode requires the private witness staging directory")
        witness_root = pathlib.Path(arguments.witness_root)
        expected.extend((witness_root / name, name) for name in COMPOSE_WITNESSES)
        expected.extend((witness_root / name, name) for name in COMPOSE_DIAGNOSTICS)
        require_no_excluded_witness_file((witness_root,), tuple(source for source, _ in expected))
    else:
        if not arguments.witness_root:
            fail("legacy mode requires the private witness root")
        if arguments.receipt_root or arguments.case_set:
            fail("legacy mode accepts only --witness-root and optional credential scan input")
        witness_root = pathlib.Path(arguments.witness_root)
        expected.extend((witness_root / name / "witness-evidence.json", f"{name}.json") for name in LEGACY_WITNESSES)
        require_no_excluded_witness_file((witness_root,), tuple(source for source, _ in expected))
    return expected, witness_root, receipt_root


def validate_native_bindings(
    arguments: argparse.Namespace,
    published_documents: dict[str, dict],
    credential_gated_targets: dict[str, tuple[str, str]],
) -> dict | None:
    native_kind = arguments.native_kind
    if native_kind in CONTAINMENT_KINDS:
        document = published_documents.get(CONTAINMENT_KINDS[native_kind][1])
        if document is None:
            fail("containment witness is unavailable")
        containment = document.get("containment")
        if document.get("native_binary") != arguments.native_binary:
            fail("containment witness native_binary does not match --native-binary")
        if document.get("native_binary_sha256") != arguments.native_binary_sha256:
            fail("containment witness native_binary_sha256 does not match --native-binary-sha256")
        if document.get("native_version_line") != arguments.native_version_line:
            fail("containment witness native_version_line does not match --native-version-line")
        if document.get("subject", {}).get("tree_digest") != arguments.source_tree_digest:
            fail("containment witness subject.tree_digest does not match --source-tree-digest")
        if not isinstance(containment, dict) or not isinstance(containment.get("native_open_reached"), bool):
            fail("containment witness does not record a boolean containment.native_open_reached")
        replay_names = MANUAL_CASE_SET_FILES[arguments.case_set] - {CONTAINMENT_KINDS[native_kind][1]}
        if len(replay_names) != 1:
            fail("containment case set does not publish exactly one per-kind replay witness")
        replay_document = published_documents.get(next(iter(replay_names)))
        if replay_document is None:
            fail("containment replay witness is unavailable")
        if (
            replay_document.get("harness") != native_kind
            or replay_document.get("native_version_line") != arguments.native_version_line
        ):
            fail("containment replay witness does not bind the pinned kind and version line")
        return document
    if native_kind == "pi":
        validate_pi_durability_witnesses(
            arguments.case_set,
            published_documents,
            arguments.native_binary,
            arguments.native_binary_sha256,
            arguments.native_version_line,
            arguments.source_tree_digest,
            frozenset(credential_gated_targets),
        )
    return None


def main() -> int:
    arguments, output, runner_uid, runner_gid, secret_values = parse_and_validate_arguments()
    expected, witness_root, receipt_root = collect_expected_sources(arguments)
    native_kind = arguments.native_kind

    credential_gated_cases: tuple[str, ...] = ()
    credential_gated_targets: dict[str, tuple[str, str]] = {}
    credential_gated_receipts: set[str] = set()
    declaration_data = b""
    if arguments.credential_gated_declaration is not None:
        try:
            declaration_data, declaration = read_regular(
                pathlib.Path(arguments.credential_gated_declaration), secret_values
            )
        except FileNotFoundError:
            fail("credential-gated declaration is unavailable")
        credential_gated_cases = validate_credential_gated_declaration(declaration, arguments.source_tree_digest)
        credential_gated_targets = {target: (case, test) for case, test, _, target in CREDENTIAL_GATED_LEGS}
        credential_gated_receipts = {target for _, target in MANUAL_RECEIPTS}
        for child in output.iterdir():
            if child.name in credential_gated_receipts or child.name in credential_gated_targets:
                fail(f"credential-gated evidence destination already exists: {child.name}")

    copied = []
    missing = []
    incomplete_files = []
    failed_diagnostics = []
    published_documents: dict[str, dict] = {}
    expected_destinations = {target for _, target in expected}
    for source, target in expected:
        if pathlib.Path(target).name != target or target == "manifest.json":
            fail("unsafe allowlist entry")
        destination = output / target
        try:
            if target in credential_gated_receipts:
                source.lstat()
                fail(f"Control provider receipt was not produced by the credential-gated case set: {target}")
            if arguments.mode == "legacy":
                document = read_json_regular(source)
                projected = project_legacy_document(document)
                if projected["metadata"]["subject"] != arguments.source_commit.lower():
                    fail("legacy evidence subject does not match the requested source commit")
                if not projected["journal_snapshots"] or not projected["process_snapshots"]:
                    incomplete_files.append(target)
                data = json.dumps(projected, separators=(",", ":"), sort_keys=True).encode("utf-8") + b"\n"
                validate_document(data, secret_values)
            elif arguments.mode == "compose" and target in COMPOSE_DIAGNOSTICS:
                data, document = read_regular(source, secret_values, diagnostic_owner=(runner_uid, runner_gid))
                validate_compose_diagnostic(document, COMPOSE_DIAGNOSTICS[target])
                if document["outcome"] == "failed":
                    failed_diagnostics.append(target)
            elif arguments.mode == "compose" and target in (
                "rootless-compose-pi.json",
                "rootless-compose-opencode.json",
            ):
                data, document = read_regular(source, secret_values)
                validate_compose_refusal(document, "pi" if target == "rootless-compose-pi.json" else "opencode")
            else:
                data, document = read_regular(source, secret_values)
                if target in credential_gated_targets:
                    case, test = credential_gated_targets[target]
                    validate_credential_gated_witness(document, target, case, test, arguments.source_tree_digest)
                if native_kind is not None:
                    published_documents[target] = document
        except FileNotFoundError:
            missing.append(target)
            continue
        if source != destination:
            if destination.exists() or destination.is_symlink():
                fail("evidence destination already exists")
            atomic_write(output, target, data, runner_uid, runner_gid)
        copied.append({"file": target, "bytes": len(data), "sha256": hashlib.sha256(data).hexdigest()})

    if credential_gated_cases:
        destination = output / CREDENTIAL_GATED_DECLARATION_TARGET
        if destination.exists() or destination.is_symlink():
            fail("evidence destination already exists")
        atomic_write(output, CREDENTIAL_GATED_DECLARATION_TARGET, declaration_data, runner_uid, runner_gid)
        copied.append(
            {
                "file": CREDENTIAL_GATED_DECLARATION_TARGET,
                "bytes": len(declaration_data),
                "sha256": hashlib.sha256(declaration_data).hexdigest(),
            }
        )
        expected_destinations.add(CREDENTIAL_GATED_DECLARATION_TARGET)

    if arguments.mode == "manual" and arguments.case_set == "stale_leaf" and receipt_root is not None:
        # A diagnostic can explain a missing witness; it never substitutes for one.
        try:
            data, timeline = read_regular(receipt_root / TIMELINE_FILE, secret_values)
            if len(data) > 4096 or not valid_timeline(timeline):
                raise ValueError("unexpected timeline shape")
            destination = output / TIMELINE_FILE
            if destination.exists() or destination.is_symlink():
                fail("evidence destination already exists")
            atomic_write(output, TIMELINE_FILE, data, runner_uid, runner_gid)
        except FileNotFoundError:
            pass
        except (OSError, ValueError, SystemExit):
            print("optional stale-leaf timeline was not published", file=sys.stderr)
        else:
            copied.append({"file": TIMELINE_FILE, "bytes": len(data), "sha256": hashlib.sha256(data).hexdigest()})
            expected_destinations.add(TIMELINE_FILE)

    containment_document = validate_native_bindings(arguments, published_documents, credential_gated_targets)

    # A failed witness run is the one case whose daemon-side stall the uploaded
    # evidence must explain, so the restarted daemon's log tails are published
    # as sanitized projections. Per-case verdicts are not visible here (the
    # exporter reads files, not the go-test event stream), so the CI's run
    # verdict is the trigger and every case that wrote a restarted-daemon log
    # gets its tail exported.
    if arguments.mode == "legacy" and arguments.run_status == "failed":
        for name in LEGACY_WITNESSES:
            for stream in LEGACY_DAEMON_LOG_STREAMS:
                try:
                    source = witness_root / name / f"{LEGACY_DAEMON_LOG_LABEL}-daemon.{stream}.log"
                    raw, truncated = read_daemon_log_tail(source, LEGACY_DAEMON_LOG_TAIL_BYTES)
                except FileNotFoundError:
                    continue
                target = f"{name}-{LEGACY_DAEMON_LOG_LABEL}-daemon-{stream}.json"
                data = build_daemon_log_document(name, stream, raw, truncated)
                document = validate_document(data, secret_values)
                destination = output / target
                if destination.exists() or destination.is_symlink():
                    fail("evidence destination already exists")
                atomic_write(output, target, data, runner_uid, runner_gid)
                copied.append(
                    {
                        "file": target,
                        "bytes": len(data),
                        "sha256": hashlib.sha256(data).hexdigest(),
                        "kind": "daemon_log_tail",
                        "daemon": document["daemon"],
                        "stream": document["stream"],
                        "truncated": document["truncated"],
                        "records": len(document["messages"]),
                        "dropped_lines": document["dropped_lines"],
                    }
                )
                expected_destinations.add(target)

    for child in output.iterdir():
        if child.name not in expected_destinations and child.name != "manifest.json":
            fail("output directory contains a file outside the allowlist")

    if arguments.mode == "manual" and arguments.case_set == "synthetic_goal_cleanup":
        scope = (
            "INSTALLED SYNTHETIC-GOAL CLEANUP; direct test-scoped Runner/Store/Workspace, "
            "not App end-to-end or Goal/Control acceptance"
        )
    elif arguments.mode == "manual":
        scope = f"production Linux amd64 A/B owner witness case set: {arguments.case_set}"
    elif arguments.mode == "compose":
        scope = "rootless Compose native refusal and unprovisioned owner refusal"
    else:
        scope = "legacy Linux v1 production containment compatibility witnesses; sanitized summaries only"

    incomplete = bool(missing or incomplete_files or failed_diagnostics)
    effective_status = "failed" if arguments.mode in ("legacy", "compose") and incomplete else arguments.run_status
    manifest = {
        "version": 1,
        "source_commit": arguments.source_commit,
        "mode": arguments.mode,
        "status": effective_status,
        "scope": scope,
        "case_set": arguments.case_set if arguments.mode == "manual" else arguments.mode,
        "raw_logs_included": False,
        "raw_journals_included": False,
        "credentials_included": False,
        "files": copied,
        "missing_allowlisted_files": missing,
    }
    if credential_gated_cases:
        manifest["credential_gated"] = {
            "mode": CREDENTIAL_GATED_MODE,
            "declaration": CREDENTIAL_GATED_DECLARATION_TARGET,
            "legs": list(credential_gated_cases),
        }
    if native_kind is not None:
        manifest["native_binary"] = {
            "kind": native_kind,
            "path": arguments.native_binary,
            "sha256": arguments.native_binary_sha256,
            "archive_sha256": arguments.native_archive_sha256,
            "version": arguments.native_version_line,
        }
        manifest["source_tree_digest"] = arguments.source_tree_digest
    if native_kind in CONTAINMENT_KINDS and containment_document is not None:
        manifest["containment"] = {"native_open_reached": containment_document["containment"]["native_open_reached"]}
    if arguments.mode == "legacy":
        manifest["complete"] = not incomplete
        manifest["incomplete_evidence_files"] = incomplete_files
    if arguments.mode == "compose":
        manifest["failed_diagnostic_files"] = failed_diagnostics
    encoded = json.dumps(manifest, separators=(",", ":"), sort_keys=True).encode("utf-8") + b"\n"
    atomic_write(output, "manifest.json", encoded, runner_uid, runner_gid)
    if arguments.run_status == "passed" and failed_diagnostics:
        fail("a successful witness run contains a failed Compose diagnostic")
    if arguments.run_status == "passed" and incomplete:
        fail("a successful witness run omitted required redacted receipts")
    print(f"allowlisted redacted evidence: {len(copied)} files; missing={len(missing)}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
