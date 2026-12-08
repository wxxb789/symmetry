#!/usr/bin/env python3
"""Local exact-binary OmO + production daemon + HTTP Control evidence.

No fake-agent transport, new admissions, paid retries, Control lifecycle command,
operator configuration loading, or credential-bearing argv. The supplied fixture
has already passed real Goal admission. All failure artifacts are retained.
"""

import argparse
import json
import os
import pathlib
import platform
import re
import shutil
import subprocess
import sys

import source_subject
from omo_control_runtime import (
    MAX_BODY,
    Receipt,
    Rejected,
    credential_scan,
    file_identity,
    machine_session_ids,
    read_json,
    require,
    sha,
)
from omo_control_witness import BASELINE, FIXED_ARGS, PINS, run_witness

# `go version -m` build records the daemon identity is read from.
GO_BUILD_SETTINGS = ("vcs", "vcs.revision", "vcs.time", "vcs.modified")
SOURCE_PATHS = [
    "scripts/ci/omo-control-native-evidence.py",
    "scripts/ci/omo_control_runtime.py",
    "scripts/ci/omo_control_witness.py",
    "scripts/ci/source_subject.py",
    "scripts/ci/omo-control-native-fixture.exs",
    "daemon/cmd/symmetry-daemon/main.go",
    "daemon/internal/app/app.go",
    "daemon/internal/app/cleanup_glue.go",
    "daemon/internal/app/commands.go",
    "daemon/internal/app/events.go",
    "daemon/internal/app/goal_admission.go",
    "daemon/internal/app/goal_delivery.go",
    "daemon/internal/app/lease.go",
    "daemon/internal/app/linux_v2_admission.go",
    "daemon/internal/app/native_run.go",
    "daemon/internal/app/native_run_settlement.go",
    "daemon/internal/app/native_run_usage.go",
    "daemon/internal/app/outbox.go",
    "daemon/internal/app/outbox_delivery.go",
    "daemon/internal/app/probe.go",
    "daemon/internal/app/process_recorder.go",
    "daemon/internal/app/recovery_glue.go",
    "daemon/internal/app/run_execution.go",
    "daemon/internal/config/config.go",
    "daemon/internal/control/client.go",
    "daemon/internal/control/client_goal.go",
    "daemon/internal/control/client_provider_action.go",
    "daemon/internal/control/validation.go",
    "daemon/internal/control/validation_context.go",
    "daemon/internal/control/validation_goal.go",
    "daemon/internal/protocol/protocol.go",
    "daemon/internal/protocol/goal_validation.go",
    "daemon/internal/state/state.go",
    "daemon/internal/state/goal_session.go",
    "daemon/internal/state/goal_session_lineage.go",
    "daemon/internal/state/goal_session_transitions.go",
    "daemon/internal/state/goal_session_validation.go",
    "daemon/internal/state/containment_journal.go",
    "daemon/internal/state/identity.go",
    "daemon/internal/state/journal_validation.go",
    "daemon/internal/state/linux_cgroup_journal.go",
    "daemon/internal/state/linux_cgroup_admission.go",
    "daemon/internal/state/linux_cgroup_validation.go",
    "daemon/internal/state/linux_clone_journal.go",
    "daemon/internal/state/linux_clone_validation.go",
    "daemon/internal/state/run_goal_delivery_journal.go",
    "daemon/internal/state/run_journal.go",
    "daemon/internal/state/run_outbox.go",
    "daemon/internal/state/supervisor_handoff_journal.go",
    "daemon/internal/harness/omo/adapter.go",
    "daemon/internal/harness/omo/session_runtime.go",
    "daemon/internal/harness/omo/probe.go",
    "daemon/internal/harness/omo/rpc.go",
    "daemon/internal/harness/omo/profile.go",
    "daemon/internal/harness/omo/validator.go",
    "daemon/internal/linuxpreflight/preflight_linux.go",
    "daemon/internal/linuxpreflight/apparmor_userns_linux.go",
    "daemon/internal/linuxpreflight/state_drain_linux.go",
    "daemon/internal/linuxpreflight/preflight_unsupported.go",
    "daemon/internal/workspace/subject.go",
    "control/lib/symmetry_control/goals.ex",
    "control/lib/symmetry_control/goals/admission.ex",
    "control/lib/symmetry_control/goals/admission/completion.ex",
    "control/lib/symmetry_control/goals/admission/plan.ex",
    "control/lib/symmetry_control/goals/admission/provider_scope.ex",
    "control/lib/symmetry_control/goals/budget.ex",
    "control/lib/symmetry_control/goals/commands.ex",
    "control/lib/symmetry_control/goals/commands/envelope.ex",
    "control/lib/symmetry_control/goals/commands/handlers.ex",
    "control/lib/symmetry_control/goals/context_assembly.ex",
    "control/lib/symmetry_control/goals/contract_validation.ex",
    "control/lib/symmetry_control/goals/contract_validation/schema_store.ex",
    "control/lib/symmetry_control/goals/contract_validation/semantics.ex",
    "control/lib/symmetry_control/goals/decisions.ex",
    "control/lib/symmetry_control/goals/events_receipts.ex",
    "control/lib/symmetry_control/goals/goal_control.ex",
    "control/lib/symmetry_control/goals/handoff.ex",
    "control/lib/symmetry_control/goals/harness_sessions.ex",
    "control/lib/symmetry_control/goals/internal.ex",
    "control/lib/symmetry_control/goals/plan_contracts.ex",
    "control/lib/symmetry_control/goals/reconciliation.ex",
    "control/lib/symmetry_control/goals/reconciliation/candidates.ex",
    "control/lib/symmetry_control/goals/recovery.ex",
    "control/lib/symmetry_control/goals/run_fence.ex",
    "control/lib/symmetry_control/goals/run_fence/evidence.ex",
    "control/lib/symmetry_control/goals/run_fence/usage.ex",
    "control/lib/symmetry_control/goals/settlement.ex",
    "control/lib/symmetry_control/goals/settlement/result_evaluation.ex",
    "control/lib/symmetry_control/goals/validation_outcome.ex",
    "control/lib/symmetry_control/orchestration/transitions.ex",
    "control/lib/symmetry_control/orchestration/transitions/expiry.ex",
    "contracts/v1/task-result.schema.json",
    "daemon/internal/app/command_queue.go",
    "daemon/internal/app/run_lifecycle.go",
    "daemon/internal/app/goal_admission_tx.go",
    "daemon/internal/app/goal_admission_tx_session.go",
    "daemon/internal/app/goal_admission_tx_native.go",
]

__all__ = [
    "BASELINE",
    "FIXED_ARGS",
    "PINS",
    "Receipt",
    "Rejected",
    "SOURCE_PATHS",
    "command_bytes",
    "go_build_source",
    "machine_session_ids",
    "parse_go_build_settings",
    "source_revision",
    "tree_digest",
    "witness",
]


def workspace_files(workspace, git, env, receipt):
    names = command_bytes(
        [str(git), "-C", str(workspace), "ls-files", "--cached", "--others", "-z"], env, workspace, receipt
    )
    files = {}
    for raw in names.split(b"\0"):
        if not raw:
            continue
        name = raw.decode("utf-8", "strict")
        path = workspace / name
        require(
            path.resolve().is_relative_to(workspace) and path.is_file() and not path.is_symlink(),
            "workspace inventory contains missing, escaped or nonregular file",
        )
        identity = file_identity(path)
        files[name] = {key: identity[key] for key in ("bytes", "sha256")}
    return files


def parse_go_build_settings(output):
    """Return the embedded settings `go version -m` printed for one executable.

    Every record is `<kind>\\t<key>[=<value>]`. Only the parsed `build` records
    Go itself reports count, so a decoy `vcs.revision=` blob elsewhere in the
    image cannot win the way it won a byte search. A setting reported twice with
    different values is ambiguous evidence and is rejected, not resolved by
    position.
    """
    fields = {}
    for line in output.splitlines():
        # The tool indents every record line (`\tbuild\tvcs.revision=...`); the
        # header line and any blank line carry no tab-separated record.
        kind, tab, record = line.strip().partition("\t")
        if not tab or kind != "build" or "=" not in record:
            continue
        key, _, value = record.partition("=")
        if key not in GO_BUILD_SETTINGS:
            continue
        if key in fields and fields[key] != value:
            raise Rejected(f"go version -m reported conflicting {key} records for the production daemon binary")
        fields[key] = value
    return fields


def go_build_source(path):
    # `go version -m` is the supported reader for the module and build-setting
    # records Go embeds in ordinary production executables. Absence of a VCS
    # revision stays explicitly unverified, never inferred from the file name.
    go = shutil.which("go")
    require(go is not None, "explicit local Go executable unavailable; daemon build identity is unverified")
    result = subprocess.run([go, "version", "-m", str(path)], capture_output=True, text=True)
    require(result.returncode == 0, "go version -m refused the production daemon binary; build identity is unverified")
    fields = parse_go_build_settings(result.stdout)
    return {
        "embedded_build_info": fields,
        "source_revision": fields.get("vcs.revision", "unverified: production binary lacks embedded VCS revision"),
    }


def command_bytes(argv, env, cwd, receipt):
    # Only local Git/version metadata commands, never a shell, model turn,
    # provider probe, or remote fetch. Capture in RAM before sanitization.
    result = subprocess.run(argv, env=env, cwd=cwd, capture_output=True, timeout=20, check=False)
    receipt.event(
        "metadata_command",
        argv=argv,
        cwd=str(cwd),
        returncode=result.returncode,
        stdout_digest=sha(result.stdout),
        stderr_digest=sha(result.stderr),
    )
    require(result.returncode == 0, "local metadata command failed; output contents withheld")
    require(len(result.stdout) <= MAX_BODY, "local metadata output exceeds bound")
    return result.stdout


ATTESTATION_REFUSALS = {
    "declared_path_set_mismatch": "invalid parent source attestation identity or path set",
    "declared_entry_shape": "parent source attestation differs from actual source blob: {detail}",
    "declared_content_mismatch": "parent source attestation differs from actual source blob: {detail}",
}
TREE_REFUSALS = {
    "tree_entry_not_a_file": "fixture tree contains non-file effects",
    "invalid_tree_record": "fixture tree listing is unreadable",
}


def source_revision(source, git, env, receipt, attestation=None):
    files = source_subject.declared_file_identities(source, SOURCE_PATHS)
    if attestation is None:
        revision = source_subject.head_revision(
            lambda *arguments: command_bytes([str(git), "-C", str(source), *arguments], env, source, receipt)
        )
        provenance = {"kind": "local_git_head", "platform": platform.system()}
    else:
        # A Windows worktree's gitdir spelling is not a Linux Git checkout.
        # The parent supplies its observed HEAD and freezes every relevant
        # source blob; this runner verifies content, never a claimed pass.
        value = read_json(attestation)
        require(
            set(value) == {"source_revision", "source_files", "origin"}
            and value["origin"] == "parent-observed-Windows-Git-HEAD-and-source-blobs"
            and isinstance(value["source_revision"], str)
            and re.fullmatch(r"[0-9a-f]{40}", value["source_revision"]),
            "invalid parent source attestation identity or path set",
        )
        try:
            source_subject.verify_declared_file_set(SOURCE_PATHS, value["source_files"], files)
        except source_subject.Refused as refusal:
            raise Rejected(ATTESTATION_REFUSALS[refusal.code].format(detail=refusal.detail)) from refusal
        revision = value["source_revision"]
        provenance = {
            "kind": value["origin"],
            "attestation": file_identity(attestation),
            "content_verified_on": platform.system(),
            "local_git_head": "not exercised",
        }
    receipt.value["source_revision"] = revision
    receipt.value["source_revision_provenance"] = provenance
    receipt.value["source_files"] = files


def tree_digest(repository, commit, git, env, receipt):
    listing = command_bytes(
        [str(git), "-C", str(repository), "ls-tree", "-r", "-z", "--full-tree", commit], env, repository, receipt
    )

    def read_object(object_id):
        return command_bytes(
            [str(git), "-C", str(repository), "cat-file", "blob", object_id.decode()], env, repository, receipt
        )

    try:
        return source_subject.committed_tree_digest(
            source_subject.tree_records(listing), read_object, modes=source_subject.FILE_MODES
        )
    except source_subject.Refused as refusal:
        raise Rejected(TREE_REFUSALS[refusal.code]) from refusal


def witness(args, receipt):
    return run_witness(
        args,
        receipt,
        source_root=pathlib.Path(__file__).resolve().parents[2],
        source_revision=source_revision,
        go_build_source=go_build_source,
        tree_digest=tree_digest,
        command_bytes=command_bytes,
        workspace_files=workspace_files,
    )


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for option in ("daemon", "native-binary", "repository", "fixture-json", "out"):
        parser.add_argument("--" + option, required=True, type=pathlib.Path)
    parser.add_argument("--control-url", required=True)
    parser.add_argument("--host-label", required=True, choices=("Windows", "Ubuntu-24.04"))
    parser.add_argument("--git", help="explicit local Git executable; never an agent shim")
    parser.add_argument(
        "--source-attestation",
        type=pathlib.Path,
        help="parent-observed HEAD and exact source blobs for cross-platform worktree metadata",
    )
    parser.add_argument("--deadline", type=int, default=240, choices=range(30, 601), metavar="30..600")
    parser.add_argument("--restart-boundary", choices=("stop-ack", "attach-commit"), default="stop-ack")
    parser.add_argument(
        "--control-restart-trigger", help="parent-written JSON receipt path; runner never executes a service command"
    )
    parser.add_argument(
        "--db-readback-trigger",
        help=(
            "parent-written paired fixture readback JSON, requested after reconnect; "
            "no DB connection string or runner-owned SQL process"
        ),
    )
    args = parser.parse_args()
    # New output roots prevent a previous partial paid effect being overwritten
    # or replayed as a new admission. State remains private and never exported.
    args.out.mkdir(parents=True, mode=0o700, exist_ok=False)
    receipt = Receipt(
        args.out.resolve() / "receipt.json",
        [
            os.environ.get(name, "")
            for name in ("SYMMETRY_OMO_PROBE_KEY", "SYMMETRY_ENROLLMENT_TOKEN", "SYMMETRY_OPERATOR_TOKEN")
        ],
    )
    receipt.value["invocation"] = [sys.executable, str(pathlib.Path(__file__).resolve()), *sys.argv[1:]]
    try:
        witness(args, receipt)
    except Exception as exc:
        receipt.value["classification"] = "witness_failed"
        receipt.value["passed"] = False
        receipt.value["failures"].append(
            {"type": type(exc).__name__, "detail": receipt.clean(str(exc)), "credential_bearing_traceback": "withheld"}
        )
    finally:
        try:
            scan = credential_scan(args.out.resolve(), os.environ.get("SYMMETRY_OMO_PROBE_KEY", ""))
            receipt.value["credential_scan"] = scan
            if scan["classification"] == "failed":
                receipt.value["classification"] = "credential_exposure_detected"
                receipt.value["passed"] = False
        except Exception as exc:
            receipt.value["credential_scan"] = {"classification": "failed", "error_type": type(exc).__name__}
            receipt.value["classification"] = "witness_failed"
            receipt.value["passed"] = False
        receipt.value["retained_private_root"] = str(args.out.resolve())
        receipt.save()
    print(
        json.dumps(
            {
                "classification": receipt.value["classification"],
                "passed": receipt.value["passed"],
                "receipt": str(receipt.path),
                "usage": "unknown",
            }
        )
    )
    return 0 if receipt.value["passed"] else 1


if __name__ == "__main__":
    sys.exit(main())
