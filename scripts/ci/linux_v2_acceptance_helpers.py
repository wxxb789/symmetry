#!/usr/bin/env python3
"""JSON staging, mutation, and secret-extraction helpers for Linux v2 native acceptance."""

from __future__ import annotations

import hashlib
import json
import os
import pathlib
import sys


def verify_state_dir(args: list[str]) -> None:
    (installed_state_dir,) = args
    if installed_state_dir != "/var/lib/symmetry-v2":
        raise SystemExit("installed OwnerConfig StateDir must be the fixed /var/lib/symmetry-v2 path")
    run_key = "00000000-0000-4000-8000-000000000000" + chr(0) + "1"
    digest = hashlib.sha256(run_key.encode("ascii")).hexdigest()
    if not os.path.isabs(installed_state_dir) or os.path.normpath(installed_state_dir) != installed_state_dir:
        raise SystemExit("installed OwnerConfig StateDir must be canonical and absolute")
    endpoint = os.path.join(installed_state_dir, f"owner-{digest}.sock")
    endpoint_bytes = len(os.fsencode(endpoint))
    if endpoint_bytes >= 100:
        raise SystemExit(
            f"installed recovery endpoint is {endpoint_bytes} bytes, exceeds the <100-byte App limit"
        )
    print(f"Verified installed OwnerConfig recovery endpoint length: {endpoint_bytes} bytes")


def populate_cleanup_fixture(args: list[str]) -> None:
    (
        sibling_keep,
        git_config,
        pack_file,
        nested_file,
        outside_link,
        parent_death_root,
        sibling_target,
        b_uid_str,
        b_gid_str,
    ) = args
    b_uid, b_gid = int(b_uid_str), int(b_gid_str)

    def write_b_file(path: pathlib.Path, data: bytes) -> None:
        path.write_bytes(data)
        os.chown(path, b_uid, b_gid)
        os.chmod(path, 0o644)

    write_b_file(pathlib.Path(sibling_keep), b"keep\n")
    write_b_file(pathlib.Path(git_config), b"[core]\nrepositoryformatversion = 0\n")
    write_b_file(pathlib.Path(pack_file), b"fixture pack\n")
    write_b_file(pathlib.Path(nested_file), b"nested fixture\n")
    link = pathlib.Path(outside_link)
    link.symlink_to(sibling_target)
    os.chown(link, b_uid, b_gid, follow_symlinks=False)

    root = pathlib.Path(parent_death_root)
    write_b_file(root / "--cleanup-first", b"first cleanup entry\n")
    for index in range(20_000):
        write_b_file(root / f"z-later-{index:06d}", b"later cleanup entry\n")


def write_stage_configs(args: list[str]) -> None:
    template_path, output_root, owner_state_dir, *stages = args
    template = json.loads(pathlib.Path(template_path).read_text(encoding="utf-8"))
    root = pathlib.Path(output_root)
    for stage in stages:
        stage_dir = root / stage
        stage_dir.mkdir(parents=True, mode=0o700, exist_ok=True)
        config = dict(template)
        config["state_dir"] = owner_state_dir
        (stage_dir / "config.json").write_text(json.dumps(config, separators=(",", ":")), encoding="utf-8")


def write_containment_stage_configs(args: list[str]) -> None:
    codex_config_path, claude_config_path, fixture_root, owner_state_dir = args
    root = pathlib.Path(fixture_root)
    for kind, config_path in (("codex", codex_config_path), ("claude", claude_config_path)):
        config = json.loads(pathlib.Path(config_path).read_text(encoding="utf-8"))
        config["state_dir"] = owner_state_dir
        stage_dir = root / f"stage-replay-native-release-{kind}" / "native_release"
        stage_dir.mkdir(parents=True, mode=0o700, exist_ok=True)
        (stage_dir / "config.json").write_text(json.dumps(config, separators=(",", ":")), encoding="utf-8")


def write_negative_configs(args: list[str]) -> None:
    template_path, output_root, owner_state_dir, alternate_cgroup_mount, *cases = args
    template = json.loads(pathlib.Path(template_path).read_text(encoding="utf-8"))
    root = pathlib.Path(output_root)
    for case in cases:
        bundle = root / case
        bundle.mkdir(parents=True, mode=0o700, exist_ok=True)
        config = dict(template)
        config["state_dir"] = owner_state_dir
        if case == "alternate_mount":
            config["linux_owner_cgroup_mount"] = alternate_cgroup_mount
        (bundle / "config.json").write_text(json.dumps(config, separators=(",", ":")), encoding="utf-8")
        if case == "stale_journal_run_key":
            (bundle / "unresolved-journal-guard.json").write_text(
                json.dumps(config, separators=(",", ":")), encoding="utf-8"
            )


def write_unprovisioned_config(args: list[str]) -> None:
    template_path, fixture_root, state_root = args
    template = json.loads(pathlib.Path(template_path).read_text(encoding="utf-8"))
    bundle = pathlib.Path(fixture_root) / "unprovisioned"
    bundle.mkdir(parents=True, mode=0o700, exist_ok=True)
    config = dict(template)
    config["state_dir"] = f"{state_root}/unprovisioned"
    (bundle / "config.json").write_text(json.dumps(config, separators=(",", ":")), encoding="utf-8")


def write_daemon_service_config(args: list[str]) -> None:
    template_path, output_path, state_dir, workspace_root, fixture_identity_suffix = args
    config = json.loads(pathlib.Path(template_path).read_text(encoding="utf-8"))
    kind = config["runtime"]["harness_kind"]
    config["state_dir"] = state_dir
    config["machine_name"] = f"symmetry-linux-v2-installed-daemon-service-{fixture_identity_suffix}"
    service_workspace = dict(config["workspaces"]["native"])
    service_workspace["root"] = workspace_root
    config["workspaces"]["daemon-service"] = service_workspace
    config["runtime"]["runtime_key"] = f"symmetry-linux-v2-installed-daemon-service-{fixture_identity_suffix}"
    config["runtime"]["name"] = f"Installed Linux v2 {kind} daemon service smoke {fixture_identity_suffix}"
    config["runtime"]["workspace"] = "daemon-service"
    pathlib.Path(output_path).write_text(json.dumps(config, separators=(",", ":")), encoding="utf-8")


def append_registration_secrets(args: list[str]) -> None:
    token_path, registration_path, identity_path, values_path = map(pathlib.Path, args)
    token = token_path.read_bytes().strip()
    if not token:
        raise SystemExit("machine registration token is empty")
    additional = [token]
    for path in (registration_path, identity_path):
        value = json.loads(path.read_text(encoding="utf-8"))
        for key, item in value.items():
            if "token" in key.lower() and isinstance(item, str) and item:
                additional.append(item.encode("utf-8"))
    with values_path.open("ab") as stream:
        for secret in additional:
            stream.write(secret + b"\0")


def write_installer_daemon_config(args: list[str]) -> None:
    path, _home, repository, state_dir = args
    value = {
        "control_plane_url": "http://127.0.0.1:4000",
        "allow_insecure_http": True,
        "state_dir": state_dir,
        "machine_name": "symmetry-linux-v2-installer",
        "cleanup_timeout_ms": 120000,
        "agent_profiles": {
            "legacy": {
                "command": "/usr/bin/true",
                "args": [],
                "input_mode": "goal",
                "provider_access": False,
                "interactive": False,
                "supervisory_control": False,
                "event_format": "jsonl",
                "env_allowlist": [],
            }
        },
        "workspaces": {
            "legacy": {
                "policy": "existing_checkout",
                "path": repository,
                "repository": "",
                "root": "",
                "ref": "",
                "cleanup": "never",
            }
        },
        "runtime": {
            "runtime_key": "installer",
            "name": "installer",
            "capacity": 1,
            "agent_profile": "legacy",
            "workspace": "legacy",
        },
    }
    with open(path, "w", encoding="utf-8") as stream:
        json.dump(value, stream, separators=(",", ":"))


def set_replay_required(args: list[str]) -> None:
    path = pathlib.Path(args[0])
    request = json.loads(path.read_text(encoding="utf-8"))
    if request.get("replay_required", False) is not False:
        raise SystemExit("new owner request unexpectedly requires replay")
    request["replay_required"] = True
    path.write_text(json.dumps(request, separators=(",", ":")), encoding="utf-8")
    path.chmod(0o600)


def append_request_secrets(args: list[str]) -> None:
    request_path, values_path = map(pathlib.Path, args)
    request = json.loads(request_path.read_text(encoding="utf-8"))
    claim = request.get("claim")
    if not isinstance(claim, dict) or not isinstance(claim.get("lease_token"), str) or not claim["lease_token"]:
        raise SystemExit("owner witness request omitted its exact lease credential")
    secrets = [claim["lease_token"]]
    provider_access = claim.get("provider_access")
    if isinstance(provider_access, dict):
        token = provider_access.get("token")
        if isinstance(token, str) and token:
            secrets.append(token)
    with values_path.open("ab") as stream:
        for secret in secrets:
            stream.write(secret.encode("utf-8") + b"\0")


def write_receipt_context(args: list[str]) -> None:
    source, destination = args
    record = json.loads(pathlib.Path(source).read_text(encoding="utf-8"))
    context = {
        "version": 1,
        "case": record["fixture_case"],
        "work_item_id": record["work_item_id"],
        "task_id": record["task_id"],
        "run_id": record["run_id"],
        "generation": record["generation"],
        "runtime_id": record["runtime_id"],
        "runtime_epoch": record["runtime_epoch"],
        "claim_id": record["claim_id"],
        "resource_id": record["repository_resource_id"],
    }
    path = pathlib.Path(destination)
    path.write_text(json.dumps(context, separators=(",", ":")), encoding="utf-8")
    path.chmod(0o600)
    print(context["run_id"])


def read_run_id(args: list[str]) -> None:
    print(json.loads(pathlib.Path(args[0]).read_text(encoding="utf-8"))["run_id"])


def strip_drop_ack_after(args: list[str]) -> None:
    source, destination, stage = args
    request = json.loads(pathlib.Path(source).read_text(encoding="utf-8"))
    if request["barrier"]["hold_after"] != stage or request.get("drop_ack_after") != stage:
        raise SystemExit("ACK-loss request does not hold its exact drop boundary")
    del request["drop_ack_after"]
    path = pathlib.Path(destination)
    path.write_text(json.dumps(request, separators=(",", ":")), encoding="utf-8")
    path.chmod(0o600)


def mutate_negative_request(args: list[str]) -> None:
    source, destination, mutation, barrier_directory = args
    request = json.loads(pathlib.Path(source).read_text(encoding="utf-8"))
    request["barrier"]["directory"] = barrier_directory
    request["barrier"]["release_file"] = str(pathlib.Path(barrier_directory) / "release")
    request["replay_required"] = True
    if mutation == "fence":
        request["fence"]["runtime_epoch"] += 1
    elif mutation == "subject":
        subject = request["subject"]
        original_commit = subject["commit"]
        replacement = "0" if original_commit[0] != "0" else "1"
        original_tree = subject["tree_digest"]
        tree_replacement = "0" if original_tree[7] != "0" else "1"
        subject["commit"] = replacement + original_commit[1:]
        subject["tree_digest"] = original_tree[:7] + tree_replacement + original_tree[8:]
    else:
        raise SystemExit("unsupported stale owner-witness request mutation")
    path = pathlib.Path(destination)
    path.write_text(json.dumps(request, separators=(",", ":")), encoding="utf-8")
    path.chmod(0o600)


def write_response_loss_selector(args: list[str]) -> None:
    request_path, output_path, drop_response = args
    request = json.loads(pathlib.Path(request_path).read_text(encoding="utf-8"))
    run_key = request.get("run_key")
    if (
        not isinstance(run_key, dict)
        or not isinstance(run_key.get("run_id"), str)
        or not isinstance(run_key.get("generation"), int)
    ):
        raise SystemExit("owner request does not contain an exact RunKey for the helper selector")
    if drop_response not in ("stop", "ack-stop-receipt", "launcher-ready"):
        raise SystemExit("unsupported owner-helper response-loss selector")
    selector = {
        "version": 1,
        "run_id": run_key["run_id"],
        "generation": run_key["generation"],
        "drop_response": drop_response,
    }
    path = pathlib.Path(output_path)
    path.write_text(json.dumps(selector, separators=(",", ":")), encoding="utf-8")
    path.chmod(0o600)


def write_helper_exit_selector(args: list[str]) -> None:
    request_path, output_path, expected_barrier = args
    request = json.loads(pathlib.Path(request_path).read_text(encoding="utf-8"))
    run_key = request.get("run_key")
    barrier = request.get("barrier")
    if request.get("case") != "stage_replay" or request.get("harness") != "pi":
        raise SystemExit("helper-exit request must be an authentic Pi stage_replay Claim")
    if not isinstance(run_key, dict) or not isinstance(run_key.get("run_id"), str) or not run_key["run_id"]:
        raise SystemExit("helper-exit request omitted its exact Control RunID")
    if (
        not isinstance(run_key.get("generation"), int)
        or isinstance(run_key["generation"], bool)
        or run_key["generation"] <= 0
    ):
        raise SystemExit("helper-exit request omitted its positive RunKey generation")
    if (
        not isinstance(barrier, dict)
        or barrier.get("directory") != expected_barrier
        or barrier.get("hold_after") != "checkout_ready"
        or barrier.get("release_file") != expected_barrier + "/release"
    ):
        raise SystemExit("helper-exit request must hold at the exact checkout_ready A barrier")
    selector = {
        "version": 1,
        "run_id": run_key["run_id"],
        "generation": run_key["generation"],
        "helper_action": "crash_after_release_before_register",
        "hold_for_release_file": True,
    }
    path = pathlib.Path(output_path)
    path.write_text(json.dumps(selector, separators=(",", ":")), encoding="utf-8")
    path.chmod(0o600)


COMMANDS = {
    "verify-state-dir": verify_state_dir,
    "populate-cleanup-fixture": populate_cleanup_fixture,
    "write-stage-configs": write_stage_configs,
    "write-containment-stage-configs": write_containment_stage_configs,
    "write-negative-configs": write_negative_configs,
    "write-unprovisioned-config": write_unprovisioned_config,
    "write-daemon-service-config": write_daemon_service_config,
    "append-registration-secrets": append_registration_secrets,
    "write-installer-daemon-config": write_installer_daemon_config,
    "set-replay-required": set_replay_required,
    "append-request-secrets": append_request_secrets,
    "write-receipt-context": write_receipt_context,
    "read-run-id": read_run_id,
    "strip-drop-ack-after": strip_drop_ack_after,
    "mutate-negative-request": mutate_negative_request,
    "write-response-loss-selector": write_response_loss_selector,
    "write-helper-exit-selector": write_helper_exit_selector,
}


def main() -> int:
    if len(sys.argv) < 2 or sys.argv[1] not in COMMANDS:
        raise SystemExit(f"unknown linux v2 acceptance helper command: {sys.argv[1] if len(sys.argv) > 1 else ''}")
    COMMANDS[sys.argv[1]](sys.argv[2:])
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
