from __future__ import annotations

import hashlib
import os
import pathlib
from typing import Any

from model_routing_primitives import Refused, sha256_hex

DEPENDENCY_TREE_NAMESPACE = b"symmetry-dependency-tree/v1"


def _is_junction(path: pathlib.Path) -> bool:
    """True for a Windows junction, which is a link but not `path.is_symlink()`."""
    isjunction = getattr(os.path, "isjunction", None)
    return bool(isjunction is not None and isjunction(path))


def _file_content_digest(path: pathlib.Path) -> bytes:
    digest = hashlib.sha256()
    with path.open("rb") as handle:
        for chunk in iter(lambda: handle.read(1 << 20), b""):
            digest.update(chunk)
    return digest.hexdigest().encode("ascii")


def _within(root: pathlib.Path, candidate: pathlib.Path) -> bool:
    try:
        candidate.relative_to(root)
    except ValueError:
        return False
    return True


def _walk_error(error: OSError) -> None:
    # os.walk swallows a directory it cannot list unless onerror refuses: a silently
    # skipped subtree would be an unbound hole in the digest.
    raise Refused(f"cannot walk the dependency tree at {error.filename}: {error}")


def _link_payload(link: pathlib.Path, root: pathlib.Path, seen: frozenset) -> bytes:
    """The digest payload of one link: its text, where it resolves, and any outside content.

    A link inside the tree is bound by the walked entries the target names, and by the
    tree-relative route its chain resolves to: a link that leaves the tree and comes
    back (a junction or symlink hop) can be retargeted to another in-tree directory
    without changing either link's text, and the gates would then execute different
    bytes under the same recorded digest. A link whose resolved target leaves the tree
    is what pnpm's workspace links look like (`@symmetry/contracts -> ../../contracts`):
    the target's own content is executed by the gates, so it is digested here instead
    of being left unbound; a link cycle refuses rather than recursing forever.
    """
    try:
        target_text = os.readlink(link).encode("utf-8", "surrogateescape")
    except OSError as error:
        raise Refused(f"cannot read dependency tree link {link}: {error}") from error
    try:
        resolved = link.resolve(strict=True)
    except (OSError, RuntimeError) as error:
        # `RuntimeError` is a link (or junction) chain that loops: the target never
        # resolves, so the tree cannot be bound and the run is refused, not crashed.
        raise Refused(f"the dependency tree link {link} does not resolve: {error}") from error
    if _within(root, resolved):
        relative = resolved.relative_to(root).as_posix()
        return b"in-tree\0" + target_text + b"\0" + relative.encode("utf-8")
    if resolved in seen:
        raise Refused(f"the dependency tree link {link} resolves into a cycle at {resolved}")
    return b"out-of-tree\0" + target_text + b"\0" + _target_content_digest(resolved, seen | {resolved})


def _target_content_digest(path: pathlib.Path, seen: frozenset) -> bytes:
    """Content digest of one out-of-tree link target (a file, or a directory tree)."""
    if path.is_dir():
        digest = hashlib.sha256()
        digest.update(b"directory\0")
        for relative, kind, payload in _tree_entries(path, seen):
            digest.update(kind.encode("ascii") + b"\0" + relative.encode("utf-8") + b"\0" + payload + b"\n")
        return digest.hexdigest().encode("ascii")
    try:
        return _file_content_digest(path)
    except OSError as error:
        raise Refused(f"cannot read the dependency tree link target {path}: {error}") from error


def _tree_entries(root: pathlib.Path, seen: frozenset) -> list[tuple[str, str, bytes]]:
    """Every file and link under ``root`` as sorted (relative path, kind, payload)."""
    entries: list[tuple[str, str, bytes]] = []
    for walk_root, dirnames, filenames in os.walk(root, followlinks=False, onerror=_walk_error):
        for dirname in list(dirnames):
            candidate = pathlib.Path(walk_root, dirname)
            relative = candidate.relative_to(root).as_posix()
            if candidate.is_symlink() or _is_junction(candidate):
                dirnames.remove(dirname)
                entries.append((relative, "link", _link_payload(candidate, root, seen)))
                continue
            try:
                info = candidate.lstat()
            except OSError as error:
                raise Refused(f"cannot read dependency tree entry {relative}: {error}") from error
            if getattr(info, "st_reparse_tag", 0):
                # A reparse point that is neither a symlink nor a detectable junction
                # cannot be classified, so it refuses instead of being walked into.
                raise Refused(f"unsupported reparse-point directory in the dependency tree: {relative}")
        for name in filenames:
            candidate = pathlib.Path(walk_root, name)
            relative = candidate.relative_to(root).as_posix()
            if candidate.is_symlink():
                entries.append((relative, "link", _link_payload(candidate, root, seen)))
            else:
                try:
                    entries.append((relative, "file", _file_content_digest(candidate)))
                except OSError as error:
                    raise Refused(f"cannot read dependency tree entry {relative}: {error}") from error
    try:
        entries.sort(key=lambda entry: entry[0].encode("utf-8"))
    except UnicodeEncodeError:
        raise Refused("the dependency tree contains a path that is not valid UTF-8") from None
    return entries


def dependency_tree_digest(tree: pathlib.Path) -> tuple[str, int]:
    """Deterministic digest of every file and link of a resolved dependency tree.

    Each entry contributes its relative path (UTF-8 bytes), its kind and its payload in
    one sorted stream, so two trees with the same entries digest identically regardless
    of traversal order: a file contributes its content digest, a link its target text
    plus the tree-relative route it resolves to (an in-tree junction hop cannot be
    retargeted unseen) - and, when the target resolves outside the tree, that target's
    own content digest, because the gates execute it (pnpm's workspace links point at
    source outside the hoisted tree). Directory links are pruned instead of followed (a
    cycle refuses); empty directories are not entries.
    """
    try:
        resolved_tree = tree.resolve()
    except (OSError, RuntimeError) as error:
        # A tree path that is itself a link loop never resolves: refuse, never crash.
        raise Refused(f"the dependency tree is not a readable directory: {error}") from error
    entries = _tree_entries(resolved_tree, frozenset({resolved_tree}))
    digest = hashlib.sha256()
    digest.update(DEPENDENCY_TREE_NAMESPACE + b"\0")
    for relative, kind, payload in entries:
        digest.update(kind.encode("ascii") + b"\0" + relative.encode("utf-8") + b"\0" + payload + b"\n")
    return sha256_hex(digest.digest()), len(entries)


def verify_dependency_tree(run_dir: pathlib.Path, provisioning: dict[str, Any]) -> None:
    """Recompute the recorded dependency-tree digest and refuse a missing or changed tree.

    The recorded route is run-relative, so this re-verification works from the stored run
    directory alone: a tree that was edited, or pruned after the run, refuses instead of
    leaving the recorded binding unverifiable.
    """
    tree = run_dir / provisioning["tree"]
    if not tree.is_dir():
        raise Refused(f"the recorded dependency tree {provisioning['tree']!r} is missing")
    digest, entries = dependency_tree_digest(tree)
    if digest != provisioning["tree_digest"] or entries != provisioning["tree_entries"]:
        raise Refused(
            "the recorded dependency tree changed after it was recorded: "
            f"{digest} over {entries} entries != {provisioning['tree_digest']} over "
            f"{provisioning['tree_entries']} entries"
        )


def _dependency_tree(value: str) -> pathlib.Path:
    tree = pathlib.Path(value)
    try:
        resolved = tree.resolve(strict=True)
    except (OSError, RuntimeError) as error:
        # A tree whose own path is a link loop never resolves; refuse it as unreadable.
        raise Refused(f"the dependency tree is not a readable directory: {error}") from error
    if not resolved.is_dir():
        raise Refused("--tree must name a directory")
    return resolved


def holds_a_package_entry(node_modules: pathlib.Path) -> bool:
    """True when a `node_modules` holds an entry Node could resolve a package from.

    Node walks past a `node_modules` that lacks the package it needs, so "has any
    entry" is not "the tree the gates execute from". Vite's config loader writes its
    temp files into the nearest existing `node_modules` - the placeholder `prepare`
    creates - so a dot-only directory such as `.vite-temp` must not turn that
    placeholder into the resolved tree and refuse the true hoisted binding
    (STD-A03). A package entry is a non-dot directory, the scoped `@name` directory
    a package installs under included; dot entries (`.bin`, `.vite-temp`, `.vite`,
    `.modules.yaml`, ...) and plain files answer for no package.
    """
    try:
        with os.scandir(node_modules) as entries:
            for entry in entries:
                if entry.name.startswith("."):
                    continue
                if entry.is_dir():
                    return True
    except OSError as error:
        raise Refused(f"cannot list the dependency-tree candidate {node_modules}: {error}") from error
    return False


def resolved_dependency_tree(checkout: pathlib.Path, gate_cwd: str) -> pathlib.Path | None:
    """The `node_modules` tree Node reaches first from one gate's cwd, if any.

    Node resolves a module by walking the requiring directory's ancestors and trying
    each `node_modules` directory it passes; a directory holding no package entry
    answers for no package, so the first such directory on the chain is the tree the
    gates execute from (the runbook's hoisted install sits one level above the run
    directory, past the placeholder `prepare` creates - which Vite later fills with
    dot-only temp state). `None` means nothing on the chain holds a package entry,
    so no tree can be bound as the executed one.
    """
    directory = pathlib.Path(checkout, *gate_cwd.split("/"))
    while True:
        candidate = directory / "node_modules"
        if candidate.is_dir() and holds_a_package_entry(candidate):
            try:
                return candidate.resolve()
            except (OSError, RuntimeError) as error:
                raise Refused(f"the dependency tree at {candidate} does not resolve: {error}") from error
        parent = directory.parent
        if parent == directory:
            return None
        directory = parent


def require_resolved_dependency_tree(run_dir: pathlib.Path, task: dict[str, Any], tree: pathlib.Path) -> None:
    """Refuse a bound tree the checkout's gates do not resolve their modules from.

    The recorded binding attests the tree the gates executed from, so the tree must
    be the one each gate's cwd resolves first: a receipt that bound a decoy tree
    would attest a tree no gate ever executed (the F01 review probe). This runs on
    the bind path (where the binding is created) and on `--check` (where a stale
    binding would otherwise keep verifying a tree the gates no longer use).
    """
    checkout = run_dir / "checkout"
    if not checkout.is_dir():
        raise Refused("the run has no checkout to resolve the dependency tree from; run prepare first")
    for gate in task["gates"]:
        resolved = resolved_dependency_tree(checkout, gate["cwd"])
        if resolved is None:
            raise Refused(
                f"the checkout resolves no dependency tree from gate {gate['id']}'s cwd, so "
                f"--tree {tree} is not the tree the gates execute from"
            )
        if resolved != tree:
            raise Refused(
                f"--tree {tree} is not the dependency tree the gates execute from: gate "
                f"{gate['id']} (cwd {gate['cwd']!r}) resolves {resolved} first"
            )
