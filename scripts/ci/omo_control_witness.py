"""Witness orchestration for local OmO + production daemon + HTTP Control evidence."""

import hashlib
import json
import os
import pathlib
import platform
import shutil
import sys
import urllib.parse
import uuid

from omo_control_runtime import (
    DaemonProcess,
    LossProxy,
    Rejected,
    api_json,
    canonical,
    file_identity,
    history,
    http_request,
    isolated_environment,
    local_url,
    machine_session_ids,
    native_readback,
    observe,
    parse_json,
    process_marker,
    read_json,
    replay_attachment,
    require,
    sha,
    snapshots,
)

BASELINE = {
    "commit": "6adc9ef1a2f704590ee4172cecb4e0bb6c70408c",
    "tree_digest": "sha256:1831626e62b934f63cf3abd59d3e5ed73e5a21d898eccd6e7d349ae116a39d92",
}
PINS = {
    "Windows": (202352128, "04338dd63b24c53156492e1a0777d996034416c4131a26e1ba48eb07b5429464"),
    "Linux": (211998896, "3a74aba613cf02e740073b302171c0fb9d9155f5ff6069f91bea23972ffa1444"),
}
FIXED_ARGS = [
    "--mode",
    "rpc",
    "--no-extensions",
    "--no-skills",
    "--no-context-files",
    "--no-prompt-templates",
    "--no-themes",
    "--permission-preset",
    "workspace",
    "--tools",
    "read,write",
]


def _verify_host_and_fixture(
    args,
    receipt,
    root,
    binary,
    daemon,
    repository,
    source,
    *,
    source_revision,
    go_build_source,
    tree_digest,
    command_bytes,
):
    origin = local_url(args.control_url)
    require(platform.system() in PINS, "only independently qualified Windows and named WSL Linux hosts are supported")
    require(
        binary.is_file() and daemon.is_file() and repository.is_dir(), "required real executable/repository missing"
    )
    native_identity = file_identity(binary)
    expected_size, expected_hash = PINS[platform.system()]
    receipt.value["executables"] = {
        "native": native_identity,
        "daemon": file_identity(daemon),
        "python": file_identity(pathlib.Path(sys.executable).resolve()),
    }
    require(
        (native_identity["bytes"], native_identity["sha256"]) == (expected_size, "sha256:" + expected_hash),
        "native executable does not match this OS exact pin",
    )
    receipt.value["host"] = {
        "system": platform.system(),
        "release": platform.release(),
        "version": platform.version(),
        "machine": platform.machine(),
        "host_label": args.host_label,
    }
    if platform.system() == "Linux":
        distro = pathlib.Path("/etc/os-release").read_text()
        receipt.value["host"]["os_release"] = distro
        receipt.value["host"]["wsl_distribution"] = os.environ.get("WSL_DISTRO_NAME")
        require(
            args.host_label == "Ubuntu-24.04"
            and os.environ.get("WSL_DISTRO_NAME") == "Ubuntu-24.04"
            and "ID=ubuntu" in distro
            and 'VERSION_ID="24.04"' in distro
            and "microsoft" in platform.release().lower(),
            "Linux evidence must execute directly in named WSL Ubuntu-24.04; no Windows qualification inheritance",
        )
    else:
        require(args.host_label == "Windows", "Windows host label required")
    for name in (
        "SYMMETRY_OMO_PROBE_KEY",
        "SYMMETRY_OMO_PROBE_URL",
        "SYMMETRY_ENROLLMENT_TOKEN",
        "SYMMETRY_OPERATOR_TOKEN",
    ):
        require(bool(os.environ.get(name)), "missing named environment " + name)
    relay = urllib.parse.urlsplit(os.environ["SYMMETRY_OMO_PROBE_URL"])
    require(
        relay.scheme == "https"
        and relay.hostname
        and not relay.username
        and not relay.password
        and not relay.query
        and not relay.fragment,
        "relay requires HTTPS without credential/query/fragment",
    )
    git = pathlib.Path(args.git or shutil.which("git") or "").resolve()
    require(git.is_file(), "explicit local Git executable unavailable")
    receipt.value["executables"]["git"] = file_identity(git)
    env = isolated_environment(root, git)
    source_revision(source, git, env, receipt, args.source_attestation)
    receipt.value["daemon_build_source"] = go_build_source(daemon)
    receipt.value["acceptance_authority"] = (
        "parent; this receipt qualifies only its observed platform and selected recovery boundary"
    )
    fixture = read_json(args.fixture_json)
    subject = fixture.get("subject", {})
    require(
        set(subject) == {"resource_id", "commit", "tree_digest"}
        and {key: subject[key] for key in BASELINE} == BASELINE
        and str(uuid.UUID(subject["resource_id"])) == subject["resource_id"],
        "actual domain Subject identity/baseline mismatch",
    )
    require(
        fixture.get("classification") == "operator_fixture_admitted"
        and fixture.get("repository_resource_id") == subject["resource_id"]
        and fixture.get("user_goal_acceptance") is False
        and fixture.get("authorized_origin") == "wxxb789/symmetry-0006h-provider-fixture",
        "fixture authority/Subject mismatch",
    )
    admission = fixture["admission"]
    require(
        admission["subject"] == subject
        and admission["admission_id"] == fixture["admission_id"]
        and admission["session_mode"] == "fresh"
        and admission["limits"]["max_turns"] == 1
        and admission["provider_scope"] is None
        and admission["limits"]["max_cost_microusd"] is None,
        "fixture lacks exact bounded native Goal admission",
    )
    receipt.snapshot("operator-fixture", fixture)
    require(
        tree_digest(repository, subject["commit"], git, env, receipt) == subject["tree_digest"],
        "actual committed fixture tree differs from approved Subject",
    )
    origin_url = (
        command_bytes([str(git), "-C", str(repository), "remote", "get-url", "origin"], env, repository, receipt)
        .decode()
        .strip()
    )
    require(
        origin_url
        in (
            "https://github.com/wxxb789/symmetry-0006h-provider-fixture.git",
            "https://github.com/wxxb789/symmetry-0006h-provider-fixture",
        ),
        "repository origin is not the approved credential-free clone",
    )
    version = command_bytes([str(binary), "--version"], env, root, receipt).decode().strip()
    receipt.value["native_version_line"] = version
    require(
        version == "omo 5.1.69 (engine: senpi 2026.11.10-2; scheme nodef)", "complete native version identity mismatch"
    )
    return origin, native_identity, git, env, fixture, subject, admission


def _write_agent_and_daemon_config(args, receipt, root, binary, repository, env, fixture, subject, proxy_url):
    # Endpoint is public owner-approved dynamic configuration, not guessed.
    # Only apiKey uses native-supported named environment-reference semantics.
    models = {
        "providers": {
            "tencent-litellm": {
                "api": "openai-completions",
                "baseUrl": os.environ["SYMMETRY_OMO_PROBE_URL"],
                "apiKey": "$SYMMETRY_OMO_PROBE_KEY",
                "models": [
                    {"id": "deepseek-v4.1-flash-fast", "reasoning": False, "contextWindow": 1000000, "maxTokens": 4096}
                ],
            }
        }
    }
    (root / "agent" / "models.json").write_text(json.dumps(models, indent=2) + "\n", encoding="utf-8")
    receipt.value["model_configuration"] = models
    profile_args = [
        "--session-dir",
        str(root / "sessions"),
        "--provider",
        "tencent-litellm",
        "--model",
        "deepseek-v4.1-flash-fast",
        "--thinking",
        "off",
    ]
    receipt.value["native_argv_contract"] = [str(binary), *FIXED_ARGS, *profile_args]
    receipt.value["native_argv_provenance"] = (
        "production omo/profile.go fixed RPC arguments plus exact daemon profile; "
        "process marker/header readback corroborates launch"
    )
    config = {
        "control_plane_url": proxy_url,
        "allow_insecure_http": True,
        "state_dir": str(root / "state"),
        "machine_name": "omo-control-" + fixture["fixture_label"],
        "cleanup_timeout_ms": 15000,
        "agent_profiles": {
            fixture["model_profile"]: {
                "command": str(binary),
                "args": profile_args,
                "native_model": "deepseek-v4.1-flash-fast",
                "native_model_provider": "tencent-litellm",
                "input_mode": "json",
                "provider_access": False,
                "interactive": False,
                "supervisory_control": False,
                "event_format": "jsonl",
                "env_allowlist": [name for name in sorted(env) if name != "SYMMETRY_ENROLLMENT_TOKEN"],
            }
        },
        "workspaces": {
            fixture["workspace"]: {
                "policy": "git_worktree",
                "repository": str(repository),
                "root": str(root / "workspaces"),
                "ref": subject["commit"],
                "cleanup": "never",
            }
        },
        "runtime": {
            "runtime_key": "omo-control-" + fixture["fixture_label"],
            "name": "OmO Control evidence",
            "capacity": 1,
            "agent_profile": fixture["model_profile"],
            "workspace": fixture["workspace"],
            "repository_resource_id": subject["resource_id"],
            "harness_kind": "omo",
            "harness_version": "5.1.69",
            "adapter_version": "omo-rpc-v1",
            "adapter_protocol_version": 1,
        },
    }
    config_path = root / "daemon.json"
    config_path.write_text(json.dumps(config, indent=2) + "\n", encoding="utf-8")
    receipt.value["daemon_configuration"] = config
    receipt.value["paths"] = {
        "private_root": str(root),
        "repository": str(repository),
        "fixture": str(args.fixture_json.resolve()),
        "config": str(config_path),
    }
    return config, config_path


def _verify_control_and_db_readback(
    args,
    receipt,
    origin,
    proxy,
    second,
    root,
    config,
    identity,
    fixture,
    subject,
    admission,
    task,
    session,
):
    task_id = fixture["task_id"]
    operator = os.environ["SYMMETRY_OPERATOR_TOKEN"]
    stop = proxy.stop
    require(stop is not None, "Control never accepted exact stop certificate")
    stop_response = parse_json(stop["response"], "committed stop receipt")["session_stopped"]
    require(
        all(
            session["stop_certificate"][key] == stop_response[key]
            for key in ("receipt_id", "run_id", "session_id", "local_handle_id", "binding_id")
        )
        and stop_response["state"] == "available"
        and stop_response["active_run_id"] is None,
        "local exact stop certificate differs from committed released Control identity",
    )
    require(
        session["run_id"] == task["run_id"] and session["generation"] == task["generation"],
        "recovery produced another run/generation",
    )
    replay_attachment(proxy, origin, receipt, "attachment-after-reconnect")
    transitions = history(origin, task_id, "transitions", operator, receipt)
    events = history(origin, task_id, "events", operator, receipt)
    receipt.snapshot("control-task-history", {"transitions": transitions, "events": events})
    terminal = [item for item in transitions if item.get("state") in ("completed", "failed", "cancelled")]
    require(len(terminal) == 1, "terminal history is not exactly one immutable original-run result")
    receipt.snapshot(
        "goal-readback", api_json(origin, "GET", "/api/v1/goals/" + fixture["goal_id"], operator, receipt)
    )
    context = api_json(
        origin,
        "GET",
        "/api/v1/goals/" + fixture["goal_id"] + "/contexts/" + fixture["context_snapshot_id"],
        operator,
        receipt,
    )
    receipt.snapshot("context-readback", context)
    require(
        context.get("subject") == subject
        and context.get("content_hash") == admission["context_hash"]
        and context.get("snapshot_id") == admission["context_snapshot_id"],
        "real authorized context readback differs from admitted immutable identity",
    )
    runtime_page = api_json(origin, "GET", "/api/v1/runtimes", operator, receipt)
    selected = [
        item for item in runtime_page["runtimes"] if item["runtime_key"] == config["runtime"]["runtime_key"]
    ]
    require(
        len(selected) == 1
        and selected[0]["machine_id"] == identity["machine_id"]
        and selected[0]["repository_resource_id"] == subject["resource_id"],
        "real registered runtime Subject/machine mismatch",
    )
    receipt.snapshot("runtime-readback", selected[0])
    receipt.snapshot("registrations", proxy.registrations)
    require(len(proxy.registrations) >= 2, "daemon restart lacks two actual successful registrations")
    registrations = []
    for item in proxy.registrations:
        machine_id, daemon_instance_id = machine_session_ids(item["path"])
        require(machine_id == identity["machine_id"], "registration changed durable machine identity")
        returned = item["response"].get("runtimes")
        declared = item["request"].get("runtimes")
        require(
            isinstance(returned, list)
            and len(returned) == 1
            and isinstance(returned[0], dict)
            and isinstance(declared, list)
            and len(declared) == 1
            and isinstance(declared[0], dict),
            "registration lacks the exact declared/returned runtime identity",
        )
        runtime = returned[0]
        require(
            runtime.get("runtime_key") == config["runtime"]["runtime_key"] == declared[0].get("runtime_key")
            and runtime.get("runtime_id") == selected[0]["runtime_id"]
            and type(runtime.get("runtime_epoch")) is int
            and runtime["runtime_epoch"] > 0,
            "registration returned a missing/mismatched runtime identity or epoch",
        )
        registrations.append(
            {
                "machine_id": machine_id,
                "daemon_instance_id": daemon_instance_id,
                "path": item["path"],
                "runtime_id": runtime["runtime_id"],
                "runtime_epoch": runtime["runtime_epoch"],
            }
        )
    require(
        registrations[0]["path"] != registrations[-1]["path"]
        and registrations[-1]["runtime_epoch"] > registrations[0]["runtime_epoch"],
        "hard restart lacks distinct daemon-session endpoints and advancing Control runtime epoch",
    )
    receipt.snapshot("registration-recovery-proof", registrations)
    require(
        session["control_attachment_receipt_id"]
        == parse_json(proxy.attach["response"], "committed attachment receipt")["session"]["attachment_receipt_id"],
        "local native session lost the original immutable Control attachment identity",
    )
    native = (
        native_readback(session, root, receipt)
        if session.get("native_session_filename") and pathlib.Path(session["native_session_filename"]).is_file()
        else None
    )
    receipt.value["recovery_classes"].update(
        {
            "attach_committed_response_loss": proxy.attach_dropped.is_set(),
            "daemon_hard_restart_same_state": True,
            "historical_attach_exact_readback_replay": True,
            "restart_boundary": args.restart_boundary,
            "retained_resume_new_admission": "not exercised",
            "fresh_handoff": "not exercised",
            "paid_retry": "never performed",
        }
    )
    receipt.value["authority_boundary"] = (
        "local test-fixture plan approvals only; native progress is not acceptance of the user's requested Goal"
    )
    if args.db_readback_trigger:
        request_path = root / "parent-db-readback-request.json"
        request_path.write_text(
            json.dumps(
                {
                    "operation": "read-only-paired-fixture-readback",
                    "task_id": task_id,
                    "goal_id": fixture["goal_id"],
                    "run_id": task["run_id"],
                    "fixture_path": str(args.fixture_json.resolve()),
                }
            )
            + "\n",
            encoding="utf-8",
        )
        receipt.event("external_db_readback_requested", path=str(request_path), task_id=task_id)
        trigger = pathlib.Path(args.db_readback_trigger)
        db = observe(
            "parent-owned authoritative DB readback",
            lambda: read_json(trigger) if trigger.is_file() else None,
            120,
            second.process,
        )
        receipt.snapshot("authoritative-db-readback", db)
        require(
            db.get("classification") == "authoritative_db_readback"
            and db.get("task_id") == task_id
            and db.get("admission") == admission
            and db.get("task_admission_count") == 1
            and len(db.get("runs", [])) == 1,
            "authoritative DB readback lacks one exact task/admission/run",
        )
        db_run = db["runs"][0]
        require(
            db_run["run_id"] == task["run_id"]
            and db_run["generation"] == task["generation"]
            and db_run["harness_session_id"] == session["control_session_id"]
            and db_run["harness_binding_id"] == session["binding_id"]
            and len(db_run["attach_receipts"]) == 1
            and len(db_run["stop_receipts"]) == 1
            and db_run["stop_receipts"][0]["id"] == session["stop_certificate"]["receipt_id"],
            "DB readback changed durable attachment/stop identity or duplicated effects",
        )
        receipt.value["db_evidence"] = (
            "parent-produced direct read-only PostgreSQL rows cross-checked with actual daemon and HTTP identities"
        )
    else:
        receipt.value["db_evidence"] = (
            "not included; parent must run paired fixture readback and integrate; no direct SQL claim"
        )
    return native


def _verify_completed_turn_outcome(
    args,
    receipt,
    proxy,
    root,
    git,
    env,
    fixture,
    subject,
    task,
    session,
    native,
    initial_workspace,
    before_files,
    *,
    tree_digest,
    command_bytes,
    workspace_files,
):
    if args.restart_boundary == "attach-commit":
        receipt.value["classification"] = "conservative_attach_crash_recovery"
        receipt.value["result_class"] = task["state"]
        require(
            task["state"] in ("failed", "cancelled"),
            "attach-boundary restart unexpectedly reported semantic success",
        )
        require(
            native is None or native["user_input_count"] == 0,
            "attach-boundary crash admitted paid input unexpectedly",
        )
        require(
            not (pathlib.Path(session["workspace_path"]) / fixture["expected_artifact"]["path"]).exists(),
            "attach-boundary crash performed the paid artifact effect",
        )
        require(
            len(list((root / "sessions").rglob("*.jsonl"))) <= 1,
            "attach-boundary recovery created duplicate native sessions",
        )
        receipt.value["passed"] = True
        receipt.value["limitations"] = [
            "No provider turn can be claimed at a pre-StartTurn attach crash; "
            "active native turn reattachment is not implemented."
        ]
        return
    require(task["state"] == "completed", "original real provider task did not complete: " + task["state"])
    require(
        len(list((root / "state" / "sessions").glob("session-*.json"))) == 1
        and len(list((root / "sessions").rglob("*.jsonl"))) == 1,
        "recovery created a duplicate native session/effect owner",
    )
    require(
        native is not None and native["user_input_count"] == 1,
        "native session lacks exactly one real admitted user input",
    )
    require(
        sum(1 for item in native["tool_results"] if item.get("toolName") == "write" and not item.get("isError"))
        == 1
        and any(item.get("toolName") == "read" and not item.get("isError") for item in native["tool_results"]),
        "provider-mediated read/write effect missing or duplicated",
    )
    require(
        any(
            item.get("provider") == "tencent-litellm" and item.get("model") == "deepseek-v4.1-flash-fast"
            for item in native["assistant_messages"]
        ),
        "actual native messages do not attest approved provider/model",
    )
    result = task.get("result", {}).get("task_result")
    require(
        isinstance(result, dict)
        and result.get("kind") == "progress"
        and result.get("subject") == subject
        and result.get("subject_hash") == sha(canonical(subject)),
        "actual Control TaskResult is missing or Subject differs",
    )
    workspace = pathlib.Path(session["workspace_path"]).resolve()
    require(workspace == initial_workspace, "post-recovery workspace differs from preinput session")
    artifact = workspace / fixture["expected_artifact"]["path"]
    require(artifact.is_file() and not artifact.is_symlink(), "real repository artifact missing")
    actual = artifact.read_bytes()
    require(
        actual == fixture["expected_artifact"]["utf8"].encode()
        and sha(actual) == fixture["expected_artifact"]["content_digest"],
        "actual artifact bytes differ from approved bounded work",
    )
    receipt.snapshot(
        "artifact-readback",
        {
            "file": file_identity(artifact),
            "utf8": actual.decode(),
            "admitted_committed_subject": subject,
            "uncommitted_local_effect": True,
            "accepted_outcome": False,
        },
    )
    require(
        tree_digest(workspace, subject["commit"], git, env, receipt) == subject["tree_digest"],
        "baseline committed Subject changed",
    )
    dirty = command_bytes(
        [str(git), "-C", str(workspace), "status", "--porcelain=v1", "--untracked-files=all"],
        env,
        workspace,
        receipt,
    )
    receipt.snapshot("workspace-status", {"porcelain": dirty.decode()})
    after_files = workspace_files(workspace, git, env, receipt)
    expected_files = dict(before_files)
    expected_files[fixture["expected_artifact"]["path"]] = {"bytes": len(actual), "sha256": sha(actual)}
    receipt.snapshot("workspace-after-native-input", {"files": after_files})
    require(after_files == expected_files, "native turn changed files outside one authorized artifact")
    require(not proxy.errors, "proxy encountered malformed or invalid authoritative evidence; contents withheld")
    receipt.value["classification"] = "real_native_goal_daemon_control_recovery"
    receipt.value["result_class"] = "completed_progress_not_goal_acceptance"
    receipt.value["passed"] = True
    receipt.value["recovery_classes"]["stop_committed_ack_loss_exact_daemon_replay"] = (
        proxy.stop_replayed.is_set() if args.restart_boundary == "stop-ack" else "not injected"
    )
    receipt.value["limitations"] = [
        "Active native turn reattachment is not exercised or claimed.",
        "Artifact is a preserved uncommitted local file; "
        "progress references the exact committed baseline, not a fabricated candidate commit.",
        "Authoritative DB readback uses a separately invoked parent-owned fixture script, "
        "never a runner-owned service command.",
        "Usage/billing and hard-cost enforcement remain unknown/unverified.",
    ]


def run_witness(
    args,
    receipt,
    *,
    source_root,
    source_revision,
    go_build_source,
    tree_digest,
    command_bytes,
    workspace_files,
):
    root, binary, daemon = args.out.resolve(), args.native_binary.resolve(), args.daemon.resolve()
    repository = args.repository.resolve()
    require(root.is_dir() and not root.is_symlink(), "invalid private output root")
    origin, native_identity, git, env, fixture, subject, admission = _verify_host_and_fixture(
        args,
        receipt,
        root,
        binary,
        daemon,
        repository,
        source_root,
        source_revision=source_revision,
        go_build_source=go_build_source,
        tree_digest=tree_digest,
        command_bytes=command_bytes,
    )
    proxy = LossProxy(origin, receipt, args.restart_boundary)
    processes = []
    try:
        config, config_path = _write_agent_and_daemon_config(
            args, receipt, root, binary, repository, env, fixture, subject, proxy.url
        )
        first = DaemonProcess(daemon, config_path, root, env, receipt, "first-daemon")
        processes.append(first)
        observe("first registration", lambda: proxy.registrations, 45, first.process)
        require((root / "state" / "identity.json").is_file(), "production daemon machine identity not persisted")
        identity = read_json(root / "state" / "identity.json")
        receipt.snapshot("machine-identity", identity)
        observe("committed attach before response loss", proxy.attach_committed.is_set, 90, first.process)
        initial = snapshots(root, fixture["task_id"])
        receipt.snapshot("pre-recovery-journals", initial)
        native_markers = []
        for journal in initial["runs"]:
            if journal.get("pid", 0) > 0:
                marker = process_marker(journal["pid"])
                marker["journal_process_identity"] = journal["process_identity"]
                marker["run_id"] = journal["run_id"]
                marker["generation"] = journal["generation"]
                native_markers.append(marker)
        receipt.snapshot("native-process-markers", native_markers)
        require(len(native_markers) == 1, "one exact native process marker was not observable at committed attach")
        receipt.event(
            "native_process_marker_observed",
            boundary="attach committed; response still held before intentional loss",
            run_id=native_markers[0]["run_id"],
            generation=native_markers[0]["generation"],
        )
        if platform.system() == "Linux":
            # The pinned self-contained client may re-exec its own cached image.
            # Bind the running executable's bytes, not argv[0]'s path spelling;
            # every actual argument still must equal the admitted fixed profile.
            actual = native_markers[0]
            require(
                actual["actual_executable"]["bytes"] == native_identity["bytes"]
                and actual["actual_executable"]["sha256"] == native_identity["sha256"]
                and actual["actual_argv"][1:] == receipt.value["native_argv_contract"][1:],
                "actual Linux executed native image or arguments differ from the pinned admitted profile",
            )
        receipt.value["native_effect_identity"] = {
            "admission_id": admission["admission_id"],
            "client_message_id": "symmetry-input-" + hashlib.sha256(admission["admission_id"].encode()).hexdigest(),
            "client_turn_id": "symmetry-turn-" + hashlib.sha256(admission["admission_id"].encode()).hexdigest(),
            "source": "actual Control admission and daemon Goal session journal",
        }
        require(len(initial["sessions"]) == 1, "preinput fixture must have one actual native session")
        initial_workspace = pathlib.Path(initial["sessions"][0]["workspace_path"]).resolve()
        require(
            initial_workspace.is_relative_to((root / "workspaces").resolve()),
            "preinput workspace escaped isolated daemon root",
        )
        before_files = workspace_files(initial_workspace, git, env, receipt)
        require(
            fixture["expected_artifact"]["path"] not in before_files,
            "authorized output already exists before native input",
        )
        receipt.snapshot(
            "workspace-before-native-input",
            {"files": before_files, "boundary": "attach committed; response held before native input"},
        )
        proxy.attach_observed.set()
        observe("committed attach response loss", proxy.attach_dropped.is_set, 15, first.process)
        if args.restart_boundary == "attach-commit":
            first.stop(hard=True)
            receipt.value["recovery_classes"]["active_turn_resume"] = (
                "not requested; production restart is conservative stop/reconcile, no new paid admission"
            )
        else:

            def attachment_continued():
                if proxy.attach_readback.is_set():
                    return True
                data = snapshots(root, fixture["task_id"])
                if any(item.get("terminal_state") in ("failed", "cancelled") for item in data["runs"]):
                    receipt.snapshot("attach-loss-terminal-journals", data)
                    receipt.value["result_class"] = "original_run_settled_before_attach_readback"
                    raise Rejected(
                        "production daemon settled the original Run before same-daemon attach readback; "
                        "preserved native state requires parent inspection, never a new paid admission"
                    )
                return False

            observe("daemon attachment readback before actual turn", attachment_continued, 45, first.process)
            observe("committed physical-stop certificate", proxy.stop_committed.is_set, args.deadline, first.process)
            before = snapshots(root, fixture["task_id"])
            receipt.snapshot("pre-crash-journals", before)
            require(len(before["sessions"]) == 1, "fixture must have one actual native session")
            require(
                before["sessions"][0].get("session_state") == "unavailable",
                "committed stop lacks local known-stopped session state",
            )
            original_run = parse_json(proxy.attach["response"], "committed attach identity")["session"]["run_id"]
            before_runs = [item for item in before["runs"] if item["run_id"] == original_run]
            require(
                len(before_runs) == 1
                and before_runs[0].get("pid", 0) == 0
                and not before_runs[0].get("process_identity")
                and not before_runs[0].get("containment_unproven"),
                "native physical-stop marker was not durably cleared before committed stop ACK crash",
            )
            attach_body = parse_json(proxy.attach["body"], "committed attach request")
            stop_body = parse_json(proxy.stop["body"], "committed stop request")
            require(
                all(
                    attach_body[key] == stop_body[key]
                    for key in ("runtime_id", "runtime_epoch", "generation", "claim_id", "lease_token")
                ),
                "stop certificate changed the original exact attachment fence",
            )
            receipt.value["native_before_restart"] = native_readback(before["sessions"][0], root, receipt)
            first.stop(hard=True)
        receipt.value["recovery_classes"]["restart_boundary"] = args.restart_boundary
        replay_attachment(proxy, origin, receipt, "attachment-after-crash")
        # No Control command is executed here. Optional parent-trigger receipt
        # must attest a real externally owned restart before we reconnect.
        if args.control_restart_trigger:
            request_id = str(uuid.uuid4())
            request_path = root / "parent-control-restart-request.json"
            request_path.write_text(
                json.dumps(
                    {"request_id": request_id, "operation": "restart-task-owned-Control", "daemon_stopped": True}
                )
                + "\n",
                encoding="utf-8",
            )
            receipt.event("external_control_restart_requested", path=str(request_path), request_id=request_id)
            trigger = pathlib.Path(args.control_restart_trigger)
            attest = observe(
                "parent-owned Control restart receipt", lambda: read_json(trigger) if trigger.is_file() else None, 120
            )
            require(
                attest.get("request_id") == request_id
                and attest.get("restarted") is True
                and attest.get("before_identity")
                and attest.get("after_identity")
                and attest["before_identity"] != attest["after_identity"],
                "external Control restart lacks distinct service identity attestation",
            )
            receipt.snapshot("parent-control-restart", attest)
            replay_attachment(proxy, origin, receipt, "attachment-after-control-restart")
            receipt.value["recovery_classes"]["control_restart"] = (
                "external parent identity-attested restart plus real HTTP durable attachment readback"
            )
        else:
            receipt.value["recovery_classes"]["control_restart"] = "not exercised; no external parent trigger supplied"
        env.pop("SYMMETRY_ENROLLMENT_TOKEN", None)
        proxy.release.set()
        second = DaemonProcess(daemon, config_path, root, env, receipt, "second-daemon")
        processes.append(second)
        observe(
            "restart registration", lambda: len({item["path"] for item in proxy.registrations}) >= 2, 45, second.process
        )
        if args.restart_boundary == "stop-ack":
            observe("production daemon exact stopped receipt replay", proxy.stop_replayed.is_set, 75, second.process)
        machine_after = read_json(root / "state" / "identity.json")
        require(machine_after == identity, "hard restart changed durable machine identity")
        task_id = fixture["task_id"]
        operator = os.environ["SYMMETRY_OPERATOR_TOKEN"]

        def settled_task():
            status, raw = http_request(origin, "GET", "/api/v1/tasks/" + task_id, operator)
            require(status == 200, "real task polling failed HTTP " + str(status))
            value = parse_json(raw, "authoritative Task readback")
            require(
                value.get("task_id") == task_id and isinstance(value.get("state"), str) and value["state"],
                "Task readback lacks the original task identity/state",
            )
            return value if value.get("state") in ("completed", "failed", "cancelled") else None

        task = observe("original task terminal recovery", settled_task, 90, second.process)
        receipt.snapshot("task-readback", task)
        final = observe(
            "local exact stopped certificate after restart",
            lambda: (
                (data if len(data["sessions"]) == 1 and data["sessions"][0].get("stop_certificate") else None)
                if (data := snapshots(root, task_id))
                else None
            ),
            75,
            second.process,
        )
        receipt.snapshot("post-restart-journals", final)
        session = final["sessions"][0]
        native = _verify_control_and_db_readback(
            args,
            receipt,
            origin,
            proxy,
            second,
            root,
            config,
            identity,
            fixture,
            subject,
            admission,
            task,
            session,
        )
        _verify_completed_turn_outcome(
            args,
            receipt,
            proxy,
            root,
            git,
            env,
            fixture,
            subject,
            task,
            session,
            native,
            initial_workspace,
            before_files,
            tree_digest=tree_digest,
            command_bytes=command_bytes,
            workspace_files=workspace_files,
        )
    finally:
        for process in reversed(processes):
            try:
                process.stop()
            except Exception as exc:
                receipt.value["failures"].append(
                    {"stage": "daemon_drain", "type": type(exc).__name__, "detail": receipt.clean(str(exc))}
                )
                receipt.value["passed"] = False
                receipt.value["classification"] = "witness_failed"
                if process.process.poll() is None:
                    try:
                        process.stop(hard=True)
                    except Exception as stop_exc:
                        receipt.value["failures"].append(
                            {
                                "stage": "daemon_hard_drain",
                                "type": type(stop_exc).__name__,
                                "detail": receipt.clean(str(stop_exc)),
                            }
                        )
        all_drained = all(
            process.process.poll() is not None and not any(thread.is_alive() for thread in process.threads)
            for process in processes
        )
        if not all_drained:
            receipt.value["passed"] = False
            receipt.value["classification"] = "witness_failed"
            receipt.value["failures"].append(
                {"stage": "cleanup_barrier", "detail": "daemon stop/drain unproven; proxy barriers remain closed"}
            )
        proxy.close(release_barriers=all_drained)
        receipt.snapshot(
            "proxy-http-calls",
            {"calls": proxy.calls, "errors": proxy.errors, "barriers_released_after_daemon_drain": all_drained},
        )
        if proxy.errors:
            receipt.value["passed"] = False
            receipt.value["classification"] = "witness_failed"
