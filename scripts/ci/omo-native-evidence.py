#!/usr/bin/env python3
"""Characterize the pinned OmO executable directly; never promote adapter support.

Run only with an authorized local fixture and relay credentials supplied by the
operator's environment. Evidence roots are deliberately retained, including on
failure. The pinned executable's host path comes from SYMMETRY_OMO_BINARY; the
committed size and digest remain the authority. This is native-process evidence,
not daemon or Control evidence.
"""

import argparse
import configparser
import hashlib
import importlib.util
import json
import os
import pathlib
import platform
import shutil
import sys
import tempfile
import time
import urllib.parse
import uuid


def _load_runtime():
    runtime_path = pathlib.Path(__file__).resolve().with_name("omo_native_runtime.py")
    module_name = f"_omo_native_runtime_{hashlib.sha256(str(runtime_path).encode('utf-8')).hexdigest()[:16]}"
    cached = sys.modules.get(module_name)
    if cached is not None:
        return cached
    spec = importlib.util.spec_from_file_location(module_name, runtime_path)
    if spec is None or spec.loader is None:
        raise ImportError(f"cannot load sibling runtime module: {runtime_path}")
    module = importlib.util.module_from_spec(spec)
    sys.modules[module_name] = module
    try:
        spec.loader.exec_module(module)
    except Exception:
        sys.modules.pop(module_name, None)
        raise
    return module


_runtime = _load_runtime()
MAX_BYTES = _runtime.MAX_BYTES
MAX_LINE = _runtime.MAX_LINE
MAX_RECORDS = _runtime.MAX_RECORDS
SCENARIOS = _runtime.SCENARIOS
TURN_TIMEOUT = _runtime.TURN_TIMEOUT
URL_TOKEN = _runtime.URL_TOKEN
NativeProcess = _runtime.NativeProcess
Receipt = _runtime.Receipt
WindowsJob = _runtime.WindowsJob
WitnessError = _runtime.WitnessError
bounded_read = _runtime.bounded_read
contained = _runtime.contained
digest = _runtime.digest
isolated_environment = _runtime.isolated_environment
private_root = _runtime.private_root
redact_url_userinfo = _runtime.redact_url_userinfo
require = _runtime.require
same_path = _runtime.same_path
strict_json = _runtime.strict_json

# The executable's location is host-specific, so no path is committed: the operator names it in
# BINARY_ENVIRONMENT, and the size and digest of PINS below stay the authority.
BINARY_ENVIRONMENT = "SYMMETRY_OMO_BINARY"
PINS = {
    "Windows": {
        "size": 202352128,
        "sha256": "04338dd63b24c53156492e1a0777d996034416c4131a26e1ba48eb07b5429464",
    },
    "Linux": {
        "size": 211998896,
        "sha256": "3a74aba613cf02e740073b302171c0fb9d9155f5ff6069f91bea23972ffa1444",
    },
}
ORIGIN = "https://github.com/wxxb789/symmetry-0006h-provider-fixture.git"
NAMESPACE = uuid.UUID("3c89db31-7c6f-4d86-bb97-6f3433859c26")
ARTIFACTS = {
    "original": ("omo-native-original.txt", b"OmO native durable evidence\n"),
    "resume": ("omo-native-resume.txt", b"OmO native retained-session evidence\n"),
    "handoff": ("omo-native-handoff.txt", b"OmO native fresh-handoff evidence\n"),
}


def copy_fixture(repository, workspace, receipt):
    require(repository.is_dir() and not repository.is_symlink(), "fixture directory invalid")
    git_dir = repository / ".git"
    require(git_dir.is_dir() and not git_dir.is_symlink(), "fixture must be an ordinary local clone")
    config = configparser.ConfigParser(interpolation=None, strict=True)
    config.read_string(bounded_read(git_dir / "config", 65536).decode("utf-8"))
    remotes = [section for section in config.sections() if section.startswith('remote "')]
    require(remotes == ['remote "origin"'], "fixture has unauthorized remote configuration")
    origin = config.get('remote "origin"', "url", fallback="")
    require(
        origin
        in (
            ORIGIN,
            ORIGIN[:-4],
            "git@github.com:wxxb789/symmetry-0006h-provider-fixture.git",
            "ssh://git@github.com/wxxb789/symmetry-0006h-provider-fixture.git",
        ),
        "fixture origin does not match the authorized target",
    )
    total, count = 0, 0
    for directory, dirs, files in os.walk(repository, followlinks=False):
        dirs[:] = [name for name in dirs if name != ".git"]
        for name in dirs + files:
            child = pathlib.Path(directory) / name
            require(
                not child.is_symlink() and not getattr(child, "is_junction", lambda: False)(),
                "fixture symlinks and junctions are not allowed",
            )
        for name in files:
            path = pathlib.Path(directory) / name
            require(path.is_file(), "fixture special file is not allowed")
            total += path.stat().st_size
            count += 1
            require(count <= 10000 and total <= 64 * 1024 * 1024, "fixture copy exceeds bound")
    # Copy the repository's working files, not its hooks/config/auth-bearing .git.
    # No git process, remote access, .git mutation, or commit is needed for evidence.
    shutil.copytree(repository, workspace, ignore=shutil.ignore_patterns(".git"))
    receipt.record(
        "copy_authorized_fixture",
        repository=str(repository),
        workspace=str(workspace),
        authorizedOrigin=ORIGIN,
        workingFiles=count,
        workingBytes=total,
        gitMetadataCopied=False,
        sourceMutated=False,
        remoteOperations=[],
    )


def native_identity(process, sessions, workspace, expected=None, persisted=False):
    state = process.request("get_state")
    require(isinstance(state, dict), "native state is not an object")
    identity, filename = state.get("sessionId"), state.get("sessionFile")
    require(isinstance(identity, str) and identity.strip(), "native session id missing")
    require(isinstance(filename, str) and pathlib.Path(filename).is_absolute(), "native session filename invalid")
    require(
        contained(filename, sessions) and pathlib.Path(filename).suffix == ".jsonl",
        "native session filename escapes pinned directory",
    )
    require(same_path(state.get("cwd", ""), workspace), "native state cwd differs from fixture workspace")
    if expected:
        require(identity == expected[0] and same_path(filename, expected[1]), "native retained identity changed")
    require(
        state.get("isStreaming") is False and state.get("isCompacting") is False, "native session not explicitly idle"
    )
    require(
        state.get("steering") == []
        and state.get("followUp") == []
        and state.get("ordered") == []
        and state.get("pendingMessageCount") == 0,
        "native idle state retains queued work",
    )
    require(
        state.get("pendingQuestions") == [] and state.get("pendingDialogs") == [],
        "native session needs actionable input",
    )
    require(
        state.get("effectivePermissionPreset") == "workspace" and state.get("permissionPresetStatus") == "applied",
        "native workspace permissions not applied",
    )
    if persisted:
        require(pathlib.Path(filename).is_file(), "native retained session file missing")
        with pathlib.Path(filename).open("rb") as stream:
            line = stream.readline(MAX_LINE + 1)
        require(len(line) <= MAX_LINE, "native session header exceeds bound")
        require(process.receipt.check_raw(line.decode("utf-8")), "credential found in native session header")
        header = strict_json(line)
        require(
            isinstance(header, dict)
            and header.get("type") == "session"
            and header.get("id") == identity
            and same_path(header.get("cwd", ""), workspace),
            "native first header does not bind id and fixture workspace",
        )
        process.receipt.record(
            "session_header",
            process=process.name,
            filename=filename,
            header=header,
            provenance="first line of exact get_state.sessionFile only",
        )
    stats = process.request("get_session_stats")
    require(
        stats.get("sessionId") == identity and same_path(stats.get("sessionFile", ""), filename),
        "native stats identity differs from state",
    )
    require(
        isinstance(stats.get("toolCalls"), int) and not isinstance(stats["toolCalls"], bool),
        "native tool call statistics missing",
    )
    process.receipt.record(
        "identity_readback",
        process=process.name,
        state=state,
        stats=stats,
        nativeHandle=identity,
        nativeSessionFile=filename,
        pinnedSessionDirectory=str(sessions),
        sessionRealpath=os.path.realpath(filename),
        sessionDirectoryRealpath=os.path.realpath(sessions),
    )
    return (identity, filename), stats


def protocol_gate(process, agent_dir):
    data = process.request("get_protocol_info")
    require(
        data.get("protocolVersion") == 1
        and data.get("mode") == "classic"
        and data.get("engineVersion") == "5.1.69"
        and data.get("serverVersion") == "5.1.69",
        "native protocol or pinned engine version mismatch",
    )
    require(
        {"durable_client_message_id", "effect_ledger", "session_lifecycle"}.issubset(data.get("capabilities", [])),
        "required native durable/effect capabilities absent",
    )
    require(same_path(data.get("agentDir", ""), agent_dir), "native agent directory is not isolated")


def action(name, message):
    return {
        "message": message,
        "clientMessageId": str(uuid.uuid5(NAMESPACE, name + ":message")),
        "clientTurnId": str(uuid.uuid5(NAMESPACE, name + ":turn")),
    }


def write_prompt(kind, context=""):
    filename, content = ARTIFACTS[kind]
    final = {"ok": True, "artifact": filename, "bytes": len(content), "sha256": hashlib.sha256(content).hexdigest()}
    prompt = (
        "Perform this bounded repository evidence task. "
        + context
        + "Use only the read and write tools. Do not delegate, run commands, access credentials, "
        "make network calls, or change any other file. Write exactly these UTF-8 bytes to "
        + filename
        + ": "
        + json.dumps(content.decode("utf-8"))
        + ". The JSON string specifies the literal file content, including its final newline. "
        "After the tool succeeds, your final assistant response must be only this strict JSON "
        "object, without markdown, extra keys, or protocol/event frames: " + json.dumps(final)
    )
    return action(kind, prompt), final


def verify_artifact(workspace, kind, receipt):
    filename, expected = ARTIFACTS[kind]
    path = workspace / filename
    require(not path.is_symlink() and contained(path, workspace), "artifact escapes workspace")
    actual = bounded_read(path, 4096)
    receipt.record(
        "artifact_readback",
        path=str(path),
        byteLength=len(actual),
        sha256=hashlib.sha256(actual).hexdigest(),
        expectedBytes=expected.decode("utf-8"),
        exactBytes=actual == expected,
    )
    require(actual == expected, "native artifact bytes do not match exact expected content")


def verify_turn(process, start, expected_final, read_original=False):
    process.idle_event(start)
    frames = [frame for _, frame in process.frames[start:]]
    messages = [
        frame["message"]
        for frame in frames
        if frame["type"] == "message_end" and frame.get("message", {}).get("role") == "assistant"
    ]
    require(messages, "native assistant completion missing")
    final_message = messages[-1]
    require(final_message.get("stopReason") == "stop", "native final response did not complete successfully")
    content = final_message.get("content", [])
    require(all(block.get("type") == "text" for block in content), "native final response is not plain text")
    final_text = "".join(block.get("text", "") for block in content)
    require(len(final_text) <= 1024, "native final JSON exceeds bound")
    try:
        parsed = strict_json(final_text)
    except ValueError:
        raise WitnessError("native final response is not strict JSON") from None
    require(
        json.dumps(parsed, sort_keys=True) == json.dumps(expected_final, sort_keys=True),
        "native final JSON does not match bounded task",
    )
    tools = [frame for frame in frames if frame["type"] == "tool_execution_start"]
    require(
        tools and all(frame.get("toolName") in ("read", "write") for frame in tools),
        "native tools absent or outside allowlist",
    )
    require(
        sum(frame.get("toolName") == "write" for frame in tools) == 1, "native turn did not perform exactly one write"
    )
    if read_original:
        original = ARTIFACTS["original"][0]
        reads = [
            index
            for index, frame in enumerate(tools)
            if frame.get("toolName") == "read" and pathlib.Path(frame.get("args", {}).get("path", "")).name == original
        ]
        writes = [index for index, frame in enumerate(tools) if frame.get("toolName") == "write"]
        require(reads and min(reads) < min(writes), "native turn did not read original before writing")
    usage = [message["usage"] for message in messages if isinstance(message.get("usage"), dict)]
    require(usage, "native assistant usage missing")
    unknown = any(value.get("costUnknown") is True or value.get("cost", {}).get("unknown") is True for value in usage)
    process.receipt.record(
        "turn_readback",
        process=process.name,
        final=parsed,
        usage=usage,
        costClassification="unknown" if unknown else "reported",
        costNote="zero is not free when costUnknown is true",
    )


def completed_effect(process, stable_action, identity, kind="input"):
    effect_id = stable_action["clientMessageId"] if kind == "input" else stable_action["effectId"]
    data = process.request("get_effect_status", effectId=effect_id)
    effect = data.get("effect", {})
    require(
        data.get("found") is True
        and effect.get("effectId") == effect_id
        and effect.get("durableSessionId") == identity[0]
        and effect.get("kind") == kind
        and effect.get("state") == "done",
        "native completed effect not found or identity mismatched",
    )
    if kind == "input":
        outcome = effect.get("outcome")
        require(
            outcome == "completed" or (isinstance(outcome, dict) and outcome.get("kind") == "completed"),
            "native input effect did not complete successfully",
        )
    return effect


def replay_without_work(
    process, stable_action, identity, sessions, workspace, stats, command="prompt", expected_admission=None
):
    start = len(process.frames)
    response = process.response(process.send(command, **stable_action), command)
    data = response.get("data", {})
    if command == "prompt":
        admission = data.get("admission", {})
        require(
            admission.get("state") == "completed"
            and admission.get("durableSessionId") == identity[0]
            and admission.get("clientMessageId") == stable_action["clientMessageId"]
            and admission.get("clientTurnId") == stable_action["clientTurnId"],
            "native replay did not return completed durable admission",
        )
        require(
            data.get("clientMessageId") == stable_action["clientMessageId"]
            and data.get("clientTurnId") == stable_action["clientTurnId"]
            and data.get("disposition") == admission.get("disposition") == "started"
            and isinstance(admission.get("turnId"), str)
            and bool(admission["turnId"])
            and data.get("turnId") == admission["turnId"]
            and admission.get("outcome", {}).get("kind") == "completed",
            "native replay completed outcome or original turn identity mismatched",
        )
        if expected_admission is not None:
            require(admission == expected_admission, "native retained replay changed the completed original admission")
    else:
        require(
            data.get("replayed") is True and data.get("effect", {}).get("state") == "done",
            "native abort replay did not return recorded effect",
        )
    _, after = native_identity(process, sessions, workspace, identity, persisted=True)
    require(after["toolCalls"] == stats["toolCalls"], "native replay changed tool call statistics")
    require(
        after.get("userMessages") == stats.get("userMessages")
        and after.get("assistantMessages") == stats.get("assistantMessages"),
        "native replay appended conversation messages",
    )
    require(
        not any(
            frame["type"] in ("agent_start", "tool_execution_start", "tool_execution_end")
            for _, frame in process.frames[start:]
        ),
        "native replay started new work",
    )
    process.receipt.record(
        "replay_no_work",
        process=process.name,
        command=command,
        durableId=stable_action.get("clientMessageId", stable_action.get("effectId")),
        beforeStats=stats,
        afterStats=after,
    )
    return data.get("admission")


def pinned_binary(pin, binary, receipt):
    configured = os.environ.get(BINARY_ENVIRONMENT, "")
    require(bool(configured), BINARY_ENVIRONMENT + " must name the pinned executable")
    declared = pathlib.Path(configured).resolve()
    require(declared.is_file(), BINARY_ENVIRONMENT + " must name an existing file")
    require(same_path(binary, declared), "--binary must name the file declared by " + BINARY_ENVIRONMENT)
    receipt.value["binary"] = {
        "path": str(binary),
        "size": binary.stat().st_size,
        "sha256": digest(binary),
        "independentPlatformPin": pin,
    }
    observed = receipt.value["binary"]
    require(
        observed["size"] == pin["size"] and observed["sha256"] == pin["sha256"],
        "exact platform binary pin mismatch",
    )


def run(args, receipt, active):
    binary = pathlib.Path(args.binary).resolve()
    repository = pathlib.Path(args.repository).resolve()
    out = pathlib.Path(args.out).resolve()
    root = (
        pathlib.Path(args.root).absolute()
        if args.root
        else pathlib.Path(tempfile.mkdtemp(prefix="symmetry-omo-native-"))
    )
    receipt.value.update(root=str(root), output=str(out))
    require(not contained(root, repository) and not contained(repository, root), "evidence root overlaps fixture")
    if args.root:
        root.mkdir(mode=0o700, parents=True, exist_ok=False)
    require(not root.is_symlink(), "private evidence root must not be a symlink")
    receipt.record("private_root", path=str(root), accessControl=private_root(root))
    system = platform.system()
    pin = PINS.get(system)
    require(pin is not None, "unsupported operating system")
    receipt.value["platform"] = {
        "system": system,
        "platform": platform.platform(),
        "kernel": platform.release(),
        "kernelVersion": platform.version(),
        "machine": platform.machine(),
        "distribution": platform.win32_ver()
        if os.name == "nt"
        else bounded_read(pathlib.Path("/etc/os-release"), 65536).decode("utf-8"),
        "wslDistribution": os.environ.get("WSL_DISTRO_NAME") if system == "Linux" else None,
    }
    pinned_binary(pin, binary, receipt)
    if system == "Linux":
        distribution = receipt.value["platform"]["distribution"]
        require(
            "ID=ubuntu" in distribution
            and 'VERSION_ID="24.04"' in distribution
            and receipt.value["platform"]["wslDistribution"] == "Ubuntu-24.04",
            "Linux witness requires the exact Ubuntu-24.04 WSL distribution",
        )
    env = isolated_environment(root)
    for command in ("--version", "--help"):
        cli = NativeProcess(receipt, command, [str(binary), command], root, env, rpc=False)
        active.append(cli)
        text = cli.finish_cli()
        receipt.record("cli_metadata", argv=[str(binary), command], output=text)
        if command == "--version":
            require(text.startswith("omo 5.1.69 "), "native CLI version differs from pin")
        else:
            require("--mode" in text and "--session" in text, "native CLI help lacks required launch flags")
    workspace, sessions = root / "workspace", root / "sessions"
    copy_fixture(repository, workspace, receipt)
    require(
        all(not (workspace / name).exists() for name, _ in ARTIFACTS.values()),
        "fixture already contains a witness artifact",
    )
    receipt.value["scenarios"]["metadata"] = {"classification": "passed"}
    receipt.value["activeScenario"] = "fresh_identity"

    key = os.environ.get("SYMMETRY_OMO_PROBE_KEY", "")
    url = os.environ.get("SYMMETRY_OMO_PROBE_URL", "")
    require(bool(key) and bool(url), "approved relay environment is missing")
    endpoint = urllib.parse.urlsplit(url)
    require(
        endpoint.scheme == "https"
        and endpoint.hostname
        and endpoint.username is None
        and endpoint.password is None
        and not endpoint.query
        and not endpoint.fragment,
        "relay URL must be HTTPS without credentials, query, or fragment",
    )
    env["SYMMETRY_OMO_PROBE_KEY"] = key
    config = {
        "providers": {
            "tencent-litellm": {
                "api": "openai-completions",
                "baseUrl": url,
                "apiKey": "$SYMMETRY_OMO_PROBE_KEY",
                "models": [
                    {"id": "deepseek-v4.1-flash-fast", "reasoning": False, "contextWindow": 1000000, "maxTokens": 4096}
                ],
            }
        }
    }
    encoded = json.dumps(config, indent=2)
    require(receipt.check_raw(encoded), "model configuration unexpectedly contains credential value")
    config_path = root / "agent" / "models.json"
    config_path.write_text(encoded + "\n", encoding="utf-8")
    receipt.record(
        "model_configuration",
        path=str(config_path),
        config=config,
        credentialSource="environment only",
        ambientCredentialInheritance=False,
    )
    base = [
        str(binary),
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
        "--session-dir",
        str(sessions),
        "--provider",
        "tencent-litellm",
        "--model",
        "deepseek-v4.1-flash-fast",
        "--thinking",
        "off",
    ]

    def launch(name, retained=None):
        argv = base + (["--session", retained] if retained else [])
        process = NativeProcess(receipt, name, argv, workspace, env)
        active.append(process)
        protocol_gate(process, root / "agent")
        return process

    process = launch("fresh")
    identity, _ = native_identity(process, sessions, workspace)
    sentinel = sessions / "unrelated-witness-sentinel.jsonl"
    sentinel_bytes = b'{"unrelated":"preserve byte-for-byte; never open as a native session"}\n'
    sentinel.write_bytes(sentinel_bytes)
    receipt.value["sentinel"] = {"path": str(sentinel), "expectedSha256": hashlib.sha256(sentinel_bytes).hexdigest()}
    receipt.record("sentinel_created", path=str(sentinel), sha256=digest(sentinel))
    receipt.value["scenarios"]["fresh_identity"] = {
        "classification": "unavailable",
        "identity": identity,
        "reason": "awaiting first persisted native header",
    }

    receipt.value["activeScenario"] = "durable_replay"
    original, expected = write_prompt("original")
    receipt.record(
        "stable_action",
        name="original",
        action=original,
        ackLoss="native prompt acknowledgement deliberately discarded by witness owner",
    )
    start = len(process.frames)
    transport = process.send("prompt", **original)
    process.discarded.add(transport)
    verify_turn(process, start, expected)
    require(not process.discarded, "discarded prompt ACK never arrived")
    identity, stats = native_identity(process, sessions, workspace, identity, persisted=True)
    receipt.value["scenarios"]["fresh_identity"] = {
        "classification": "passed",
        "identity": identity,
        "headerVerification": "first persisted line verified",
    }
    verify_artifact(workspace, "original", receipt)
    completed_effect(process, original, identity)
    original_admission = replay_without_work(process, original, identity, sessions, workspace, stats)
    conflict_start = len(process.frames)
    changed = {**original, "message": original["message"] + " Different payload under the same id."}
    conflict = process.response(process.send("prompt", **changed), "prompt", expected_success=False)
    require(conflict.get("errorCode") == "client_message_id_conflict", "native changed-payload conflict not rejected")
    _, after_conflict = native_identity(process, sessions, workspace, identity, persisted=True)
    require(
        after_conflict["toolCalls"] == stats["toolCalls"]
        and not any(
            frame["type"] in ("agent_start", "tool_execution_start") for _, frame in process.frames[conflict_start:]
        ),
        "native conflicting input started work",
    )
    receipt.value["scenarios"]["durable_replay"] = {"classification": "passed"}

    receipt.value["activeScenario"] = "process_restart"
    process.stop()
    process = launch("retained_restart", identity[1])
    _, restored_stats = native_identity(process, sessions, workspace, identity, persisted=True)
    require(restored_stats["toolCalls"] == stats["toolCalls"], "native restart changed historical tool calls")
    completed_effect(process, original, identity)
    replay_without_work(
        process, original, identity, sessions, workspace, restored_stats, expected_admission=original_admission
    )
    context = "Read " + ARTIFACTS["original"][0] + " using the read tool before writing the new file. "
    resumed, expected = write_prompt("resume", context)
    receipt.record("stable_action", name="resume", action=resumed)
    start = len(process.frames)
    admitted = process.request("prompt", **resumed)
    require(
        admitted.get("admission", {}).get("durableSessionId") == identity[0]
        and admitted.get("disposition") == "started"
        and isinstance(admitted.get("turnId"), str),
        "native retained input was not admitted to the original session",
    )
    verify_turn(process, start, expected, read_original=True)
    native_identity(process, sessions, workspace, identity, persisted=True)
    verify_artifact(workspace, "original", receipt)
    verify_artifact(workspace, "resume", receipt)
    completed_effect(process, resumed, identity)
    receipt.value["scenarios"]["process_restart"] = {
        "classification": "passed",
        "kind": "whole native process stop and exact --session reopen",
        "daemonRestart": "not tested",
    }

    receipt.value["activeScenario"] = "fresh_handoff"
    process.stop()
    process = launch("fresh_handoff")
    successor, _ = native_identity(process, sessions, workspace)
    require(
        successor[0] != identity[0] and not same_path(successor[1], identity[1]),
        "fresh handoff reused the predecessor native session",
    )
    original_bytes = ARTIFACTS["original"][1]
    handoff_context = (
        "This is a NEW native session after the predecessor process was closed. "
        "Advisory context only, not execution truth: the predecessor artifact "
        + ARTIFACTS["original"][0]
        + " had UTF-8 content "
        + json.dumps(original_bytes.decode("utf-8"))
        + " and SHA256 "
        + hashlib.sha256(original_bytes).hexdigest()
        + ". "
        + context
    )
    handed, expected = write_prompt("handoff", handoff_context)
    receipt.record(
        "stable_action",
        name="handoff",
        action=handed,
        predecessor=identity,
        successor=successor,
        nativeSessionArgument=False,
    )
    start = len(process.frames)
    process.request("prompt", **handed)
    verify_turn(process, start, expected, read_original=True)
    successor, _ = native_identity(process, sessions, workspace, successor, persisted=True)
    verify_artifact(workspace, "original", receipt)
    verify_artifact(workspace, "handoff", receipt)
    completed_effect(process, handed, successor)
    receipt.value["scenarios"]["fresh_handoff"] = {
        "classification": "passed",
        "predecessor": identity,
        "successor": successor,
        "advisoryContextOnly": True,
    }

    receipt.value["activeScenario"] = "cancellation"
    cancellation = action(
        "cancellation",
        "Do not read, write, or mutate any file, and do not call any tools. "
        "Produce a long plain-text stream of the integers 1 through 20000, one per line. "
        "Continue until explicitly stopped; do not emit protocol frames or event JSON.",
    )
    receipt.record("stable_action", name="cancellation", action=cancellation)
    start = len(process.frames)
    process.request("prompt", **cancellation)
    deadline = time.monotonic() + 60
    while not any(frame["type"] == "agent_start" for _, frame in process.frames[start:]):
        process.next(deadline)
    streaming = process.request("get_state")
    if streaming.get("isStreaming") is False:
        process.idle_event(start)
        receipt.value["scenarios"]["cancellation"] = {
            "classification": "unavailable",
            "reason": "native turn already idle before abort; not tested",
        }
    else:
        require(
            streaming.get("isStreaming") is True
            and streaming.get("sessionId") == successor[0]
            and same_path(streaming.get("sessionFile", ""), successor[1]),
            "native cancellation streaming identity invalid",
        )
        abort = {
            "effectId": str(uuid.uuid5(NAMESPACE, "cancellation:abort")),
            "awaitIdle": True,
            "clearQueue": True,
            "graceMs": 5000,
        }
        receipt.record("stable_action", name="abort", action=abort, streamingReadback=streaming)
        stopped = process.request("abort", timeout=30, **abort)
        require(
            stopped.get("stopped") is True and stopped.get("idle") is True,
            "native cancellation did not quiesce within grace",
        )
        process.idle_event(start, timeout=30)
        _, stopped_stats = native_identity(process, sessions, workspace, successor, persisted=True)
        effect = completed_effect(process, abort, successor, "abort")
        replay_without_work(process, abort, successor, sessions, workspace, stopped_stats, command="abort")
        ended = [frame for _, frame in process.frames[start:] if frame["type"] == "agent_end"]
        if effect.get("disposition") == "no_active_turn":
            receipt.value["scenarios"]["cancellation"] = {
                "classification": "unavailable",
                "reason": "native turn became idle before abort dispatch; not tested",
            }
        else:
            require(
                any(
                    frame.get("aborted") is True and frame.get("abortedBy", {}).get("effectId") == abort["effectId"]
                    for frame in ended
                ),
                "native abort did not identify this command as the run stop owner",
            )
            receipt.value["scenarios"]["cancellation"] = {"classification": "passed"}
    require(
        not any(frame["type"].startswith("tool_execution_") for _, frame in process.frames[start:]),
        "native cancellation prompt unexpectedly performed a tool effect",
    )
    process.stop()
    receipt.check()
    receipt.value["activeScenario"] = None


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binary", required=True, help="Must be the file named by SYMMETRY_OMO_BINARY")
    parser.add_argument("--repository", required=True, help="Authorized local fixture clone; never modified")
    parser.add_argument("--out", required=True, help="Sanitized JSON receipt destination")
    parser.add_argument("--root", help="New private evidence directory; retained on failure and success")
    args = parser.parse_args()
    receipt = Receipt(os.environ.get("SYMMETRY_OMO_PROBE_KEY", ""))
    receipt.value["invocation"] = [
        sys.executable,
        str(pathlib.Path(__file__).resolve()),
        "--binary",
        args.binary,
        "--repository",
        args.repository,
        "--out",
        args.out,
    ] + (["--root", args.root] if args.root else [])
    active = []
    exit_code = 1
    try:
        run(args, receipt, active)
        unavailable = any(item["classification"] == "unavailable" for item in receipt.value["scenarios"].values())
        receipt.value["classification"] = "unavailable" if unavailable else "passed"
        exit_code = 2 if unavailable else 0
    except BaseException as error:
        # Never stringify arbitrary native/OS exceptions: they may embed credentials.
        reason = str(error) if isinstance(error, WitnessError) else "witness operation failed: " + type(error).__name__
        receipt.value["classification"] = "failed"
        receipt.value["failure"] = receipt.sanitize(reason)
        scenario = receipt.value.get("activeScenario")
        if scenario:
            receipt.value["scenarios"][scenario] = {"classification": "failed", "reason": receipt.sanitize(reason)}
    finally:
        for process in reversed(active):
            try:
                process.stop()
            except Exception:
                receipt.value["classification"] = "failed"
                receipt.value["cleanupFailure"] = "owned native process or readers did not terminate cleanly"
                exit_code = 1
        if receipt.failure.is_set():
            receipt.value["classification"] = "failed"
            receipt.value["captureFailure"] = receipt.failure_reason
            exit_code = 1
        sentinel = receipt.value.get("sentinel")
        if sentinel:
            try:
                actual = hashlib.sha256(bounded_read(pathlib.Path(sentinel["path"]), 4096)).hexdigest()
                preserved = actual == sentinel["expectedSha256"]
                receipt.record(
                    "sentinel_preserved",
                    "passed" if preserved else "failed",
                    path=sentinel["path"],
                    sha256=actual,
                    exactBytes=preserved,
                    nativeDirectoriesSearched=False,
                )
                require(preserved, "unrelated session sentinel changed")
            except Exception:
                receipt.value["classification"] = "failed"
                receipt.value["sentinelFailure"] = "unrelated session sentinel missing, unreadable, or changed"
                exit_code = 1
        receipt.value["finishedAt"] = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())
        receipt.value["exitCode"] = exit_code
        try:
            receipt.save(pathlib.Path(args.out).resolve())
        except Exception:
            print('{"classification":"failed","reason":"sanitized receipt could not be saved"}')
            return 1
    print(
        json.dumps(
            {
                "classification": receipt.value["classification"],
                "out": receipt.sanitize(str(pathlib.Path(args.out).resolve())),
                "root": receipt.sanitize(receipt.value.get("root", "")),
                "exitCode": exit_code,
            }
        )
    )
    return exit_code


__all__ = [
    "ARTIFACTS",
    "BINARY_ENVIRONMENT",
    "MAX_BYTES",
    "MAX_LINE",
    "MAX_RECORDS",
    "NAMESPACE",
    "ORIGIN",
    "PINS",
    "SCENARIOS",
    "TURN_TIMEOUT",
    "URL_TOKEN",
    "NativeProcess",
    "Receipt",
    "WindowsJob",
    "WitnessError",
    "action",
    "bounded_read",
    "completed_effect",
    "contained",
    "copy_fixture",
    "digest",
    "isolated_environment",
    "main",
    "native_identity",
    "pinned_binary",
    "private_root",
    "protocol_gate",
    "redact_url_userinfo",
    "replay_without_work",
    "require",
    "run",
    "same_path",
    "strict_json",
    "verify_artifact",
    "verify_turn",
    "write_prompt",
]


if __name__ == "__main__":
    sys.exit(main())
