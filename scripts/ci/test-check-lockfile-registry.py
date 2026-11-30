#!/usr/bin/env python3
"""Unit tests for the lockfile registry provenance check.

The lockfile fixtures reproduce the shape pnpm 12 writes for a lockfileVersion 9
lockfile: a multi-document stream (the `---` split), block mappings whose keys are
plain or single-quoted, one flow collection per line, and block sequences. Their
tarball URLs are the only difference between the canonical fixture and the mirror
fixture, so a test that fails for one of them fails on registry provenance and nothing
else. The third shape is the one pnpm 12 writes when every tarball URL is
reconstructible from the registry it was configured with: no `tarball` entry at all.

No test reads the repository's own lockfile: each passes the lockfile it means, the
registry it means, and the repository configuration it means.

The differential test at the end cross-checks the check's own YAML reader against
PyYAML when that module is importable. PyYAML is an extra oracle.
"""

import contextlib
import os
import pathlib
import shutil
import subprocess
import sys
import tempfile
import unittest

import citest

SCRIPT = pathlib.Path(__file__).with_name("check-lockfile-registry.py")
CHECK = citest.load_gate(SCRIPT, "check_lockfile_registry")

CANONICAL = "registry.npmjs.org"
MIRROR = "ms-feed.pkgs.example"
CANONICAL_REGISTRY = f"https://{CANONICAL}/"
MIRROR_REGISTRY = f"https://{MIRROR}/"
PATH_REGISTRY = f"https://{CANONICAL}/npm/"
BAD_PORT_REGISTRY = f"https://{CANONICAL}:bad/"
WORKSPACE = "pnpm-workspace.yaml"
NPMRC = ".npmrc"
RADIX_ROUTE = "@radix-ui:registry"
OTHER_ROUTE = "@other:registry"
FLAG_SOURCE = "flag: --registry"
NO_DEFAULT = "no registry route is declared by --registry or the install root's pnpm-workspace.yaml or .npmrc"
DIRECTORY = object()

# The testimony boundary an independent review requires the gate to print verbatim whenever the
# lockfile records no tarball URL. Held here as this suite's own literal, not read from the gate.
TESTIMONY = (
    "When the lockfile records no tarball URLs, the gate cannot bind any individual package to a tarball URL. "
    "It reports the effective install registry only; it does not establish which registry generated the lockfile, "
    "verify integrity, or attest to what bytes were fetched."
)

CANONICAL_NPMRC = f"registry={CANONICAL_REGISTRY}\n"
SILENT_WORKSPACE = 'packages:\n  - "."\n'

CANONICAL_LOCKFILE = f"""\
---
lockfileVersion: '9.0'

importers:

  .:
    devDependencies:
      left-pad:
        specifier: 1.3.0
        version: 1.3.0
    packageManagerDependencies:
      pnpm:
        specifier: 12.17.0
        version: 12.17.0

packages:

  left-pad@1.3.0:
    resolution: {{integrity: sha512-aaa==, tarball: https://{CANONICAL}/left-pad/-/left-pad-1.3.0.tgz}}
    engines: {{node: '>= 0.10.0'}}

---
lockfileVersion: '9.0'

settings:
  autoInstallPeers: false
  excludeLinksFromLockfile: false

onlyBuiltDependencies:
  - esbuild
  - '@napi-rs/wasm-runtime'

importers:

  .:
    dependencies:
      right-pad:
        specifier: 2.0.0
        version: 2.0.0

packages:

  right-pad@2.0.0:
    resolution: {{integrity: sha512-bbb==, tarball: https://{CANONICAL}/right-pad/-/right-pad-2.0.0.tgz}}
    cpu: [x64]
    os: [linux, darwin]

snapshots:

  right-pad@2.0.0: {{}}
"""

MIRROR_LOCKFILE = f"""\
---
lockfileVersion: '9.0'

packages:

  left-pad@1.3.0:
    resolution: {{integrity: sha512-aaa==, tarball: https://{CANONICAL}/left-pad/-/left-pad-1.3.0.tgz}}

---
lockfileVersion: '9.0'

packages:

  right-pad@2.0.0:
    resolution: {{integrity: sha512-bbb==, tarball: https://{MIRROR}/right-pad/-/right-pad-2.0.0.tgz}}

  '@scope/pkg@3.1.0':
    resolution: {{integrity: sha512-ccc==, tarball: https://{MIRROR}/@scope/pkg/-/pkg-3.1.0.tgz}}

snapshots:

  right-pad@2.0.0: {{}}
"""

UNPROVEN_LOCKFILE = f"""\
---
lockfileVersion: '9.0'

importers:

  .:
    devDependencies:
      jscpd:
        specifier: 5.4.3
        version: 5.4.3

packages:

  jscpd@5.4.3:
    resolution: {{integrity: sha512-2Ult/j407sgAx4Z8kW4nOB3wfGwvtyKyPN9XE+tbvNEP/QemBN8pijKtG6zC+8nfMuIiiWjNcez7VZo5ZjJRtA==}}
    engines: {{node: '>=18'}}
    hasBin: true

---
lockfileVersion: '9.0'

settings:
  autoInstallPeers: false
  excludeLinksFromLockfile: false

packages:

  jscpd@5.4.3:
    resolution: {{integrity: sha512-2Ult/j407sgAx4Z8kW4nOB3wfGwvtyKyPN9XE+tbvNEP/QemBN8pijKtG6zC+8nfMuIiiWjNcez7VZo5ZjJRtA==}}
    cpu: [x64]
    os: [linux]
    libc: [glibc]

  '@radix-ui/react-dialog@1.0.0':
    resolution: {{integrity: sha512-ddd==}}
    engines: {{node: '>=18'}}

snapshots:

  jscpd@5.4.3: {{}}
  '@radix-ui/react-dialog@1.0.0': {{}}
"""

NESTED_LOCKFILE = f"""\
---
lockfileVersion: '9.0'

settings:
  tarball-url: https://{MIRROR}/decoy/-/decoy-1.0.0.tgz

packages:

  wrapper@4.0.0:
    resolution: {{tarball: https://{CANONICAL}/wrapper/-/wrapper-4.0.0.tgz}}
    hasBin: true

snapshots:

  wrapper@4.0.0:
    dependencies:
      nested-pad@2.0.0:
        resolution: {{tarball: https://{CANONICAL}/nested-pad/-/nested-pad-2.0.0.tgz}}
"""

ONE_LOCKFILE = f"""\
---
lockfileVersion: '9.0'

packages:

  left-pad@1.3.0:
    resolution: {{integrity: sha512-aaa==, tarball: https://{CANONICAL}/left-pad/-/left-pad-1.3.0.tgz}}
"""

AUDIT_ZERO = """\
lockfileVersion: '9.0'
packages:
  '@radix-ui/react-dialog@1.0.0':
    resolution: {integrity: sha512-ddd==}
"""
RADIX_TARBALL = f"https://{CANONICAL}/@radix-ui/react-dialog/-/react-dialog-1.0.0.tgz"
ONE_SCOPE_LOCKFILE = UNPROVEN_LOCKFILE.replace("sha512-ddd==}", f"sha512-ddd==, tarball: {RADIX_TARBALL}}}")
AUDIT_ONE = AUDIT_ZERO.replace("sha512-ddd==}", f"sha512-ddd==, tarball: {RADIX_TARBALL}}}")
URL_ARMS = (("UNPROVEN_LOCKFILE", UNPROVEN_LOCKFILE), ("One", ONE_LOCKFILE))
AUDIT_ARMS = (("AuditZero", AUDIT_ZERO), ("AuditOne", AUDIT_ONE))


def workspace_routes(default=None, scope=None):
    default_line = f"registry: {default}\n" if default is not None else ""
    scope_section = f"registries:\n  '@radix-ui': {scope}\n" if scope is not None else ""
    return default_line + scope_section


def registry_source(source):
    return f"repo {source.name}: {source}" if isinstance(source, pathlib.Path) else source


def conflict_reason(root, route, winner, loser):
    return (
        f"{route} declared but overridden: {winner} (from {registry_source(root / WORKSPACE)}); "
        f"{loser} (from {registry_source(root / NPMRC)})"
    )


def no_declaration_report(root):
    return (
        f"install registry: none declared (from no declaration: {root / WORKSPACE} and {root / NPMRC}; "
        f"not an input: {CANONICAL_REGISTRY})"
    )


def unusable_workspace_report(root):
    return f"install registry: none usable (from {registry_source(root / WORKSPACE)}; not an input: {CANONICAL_REGISTRY})"


# Availability handles: the switch a job sets once PyYAML is pinned, the exact stderr notice a run
# without the module prints, and the phrase the switch-forced failure carries (asserted by tests).
REQUIRE_PYYAML_ENV = "SYMMETRY_REQUIRE_PYYAML"
ABSENCE_NOTICE = "PyYAML differential oracle skipped: module not importable"
SKIP_REASON = "PyYAML is the optional cross-check oracle, not the contract"
REQUIRE_NOTICE = "requires the PyYAML differential oracle"


class RecordedStderr:
    """A process cannot read back its own stderr, so the module-level probe writes through this wrapper."""

    def __init__(self, stream):
        self.text = ""
        self._stream = stream

    def write(self, text):
        self.text += text
        return self._stream.write(text)

    def flush(self):
        self._stream.flush()


def load_optional_pyyaml():

    try:
        import yaml
    except ImportError:
        print(ABSENCE_NOTICE, file=sys.stderr)
        return None
    return yaml


ABSENCE_REPORT = RecordedStderr(sys.stderr)
with contextlib.redirect_stderr(ABSENCE_REPORT):
    PYYAML = load_optional_pyyaml()
REQUIRE_PYYAML = os.environ.get(REQUIRE_PYYAML_ENV) == "1"


def pyyaml_tarballs(text):
    """The same `(entry path, value)` extraction, done by PyYAML."""

    found = []

    def collect(node, trail):
        if trail[-1] == "tarball":
            found.append((".".join(trail), str(node)))
            return
        if isinstance(node, dict):
            for key, value in node.items():
                collect(value, [*trail, str(key)])
        elif isinstance(node, list):
            for index, value in enumerate(node):
                collect(value, [*trail, f"[{index}]"])

    for index, document in enumerate(PYYAML.safe_load_all(text)):
        collect(document, [f"document {index}"])
    return found


class LockfileTestCase(unittest.TestCase):
    def write_lockfile(self, text, name="pnpm-lock.yaml"):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        path = pathlib.Path(directory.name, name)
        path.write_bytes(text.encode("utf-8"))
        return path

    def repository_root(self, workspace=None, npmrc=None):
        root = pathlib.Path(tempfile.mkdtemp()).resolve()
        self.addCleanup(shutil.rmtree, root, ignore_errors=True)
        for name, value in ((WORKSPACE, workspace), (NPMRC, npmrc)):
            if value is DIRECTORY:
                (root / name).mkdir()
            elif value is not None:
                (root / name).write_bytes(value.encode("utf-8") if isinstance(value, str) else value)
        return root

    def copy_gate(self, root):
        script = root / "scripts" / "ci" / SCRIPT.name
        script.parent.mkdir(parents=True)
        shutil.copy2(SCRIPT, script)
        return script

    def run_at_root(self, text=UNPROVEN_LOCKFILE, *, workspace=None, npmrc=None, flag=None):
        root = self.repository_root(workspace, npmrc)
        path = root / "pnpm-lock.yaml"
        path.write_bytes(text.encode("utf-8"))
        args = () if flag is None else ("--registry", flag)
        result = citest.run_gate(
            self.copy_gate(root), *args, cwd=root, encoding="utf-8", env={**os.environ, "PYTHONUTF8": "1"}
        )
        return result, path, root

    def assert_reports(self, stream, *routes, empty=None):
        expected = [f"install registry: {route}={value} (from {registry_source(source)})" for route, value, source in routes]
        if empty is not None:
            expected.append(empty)
        self.assertEqual(
            [line for line in stream.splitlines(keepends=True) if line.startswith("install registry:")],
            [f"{line}\n" for line in expected],
            stream,
        )

    def assert_pass(self, result, path, *routes):
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stderr, "")
        assignments = ", ".join(f"{route}={value}" for route, value, _ in routes)
        self.assertEqual(
            result.stdout.splitlines(keepends=True)[:2],
            [
                f"{path} records no tarball URL: its registry provenance is unproven by URL, and every recorded "
                f"entry is reconstructible from the install registry {assignments}, which `pnpm install "
                "--frozen-lockfile` rebuilds each tarball URL from\n",
                f"{TESTIMONY}\n",
            ],
            result.stdout,
        )
        for unexpected in ("verified", "declared but overridden", "conflicting duplicate declarations"):
            self.assertNotIn(unexpected, result.stdout)
        self.assert_reports(result.stdout, *routes)

    def assert_resolution(self, resolution, *routes, default_declared=True, refusals=()):
        self.assertEqual(
            [(route, declaration.value, declaration.source) for route, declaration in resolution.routes.items()],
            [(route, value, registry_source(source)) for route, value, source in routes],
        )
        self.assertEqual(resolution.default_declared, default_declared)
        self.assertEqual(resolution.refusals, list(refusals))


class CheckTests(LockfileTestCase):
    def assert_no_zero_url_outcome(self, stream):
        for unexpected in ("records no tarball URL", "unproven by URL", TESTIMONY):
            self.assertNotIn(unexpected, stream)

    def assert_failed_closed(self, result, *reasons):
        self.assertEqual(result.returncode, 2, result.stderr)
        self.assertEqual(result.stdout, "")
        self.assertTrue(result.stderr.startswith("cannot verify lockfile registry provenance:"), result.stderr)
        for reason in reasons:
            self.assertIn(reason, result.stderr)
        self.assert_no_zero_url_outcome(result.stderr)
        self.assertNotIn("verified every recorded tarball URL", result.stderr)

    def assert_declaration_preflight(self, result, *reasons):
        self.assert_failed_closed(result, *reasons)
        self.assert_reports(result.stderr)

    def assert_reason(self, stream, reason):
        self.assertIn(f"  {reason}\n", stream.splitlines(keepends=True))

    def assert_refuse(self, result, path, *reasons):
        self.assertEqual(result.returncode, 2, result.stderr)
        self.assertEqual(result.stdout, "")
        lines = result.stderr.splitlines(keepends=True)
        self.assertEqual(
            lines[:1],
            [
                f"cannot verify lockfile registry provenance: {path} records no tarball URL and its "
                "install registry is not established as canonical, so every recorded entry would be rebuilt "
                "from a registry this check must not vouch for\n"
            ],
            result.stderr,
        )
        self.assertIn(f"{TESTIMONY}\n", lines)
        self.assertNotIn("verified every recorded tarball URL", result.stderr)
        self.assertNotIn("unproven by URL", result.stderr)
        for reason in reasons:
            self.assert_reason(result.stderr, reason)

    def assert_noncanonical(self, stream, route, value, *, default_declared=True):
        self.assert_reason(stream, f"{route}={value} is not {CANONICAL}")
        if default_declared:
            self.assertNotIn(NO_DEFAULT, stream)

    def assert_conflict(self, stream, root, route, winner, loser):
        self.assertEqual(
            [line.lstrip() for line in stream.splitlines() if line.lstrip().startswith(f"{route} declared but overridden:")],
            [conflict_reason(root, route, winner, loser)],
            stream,
        )

    def assert_verified(self, result, path, count):
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stderr, "")
        lines = result.stdout.splitlines(keepends=True)
        self.assertEqual(
            lines[:1], [f"verified every recorded tarball URL in {path} sits on {CANONICAL}: {count} entries checked\n"]
        )
        self.assert_no_zero_url_outcome(result.stdout)
        self.assertTrue(all(line.startswith("install registry: ") for line in lines[1:]), result.stdout)

    def assert_recorded_failure(self, result):
        self.assertEqual(result.returncode, 1, result.stdout + result.stderr)
        self.assertEqual(result.stdout, "")
        self.assert_no_zero_url_outcome(result.stderr)

    def test_canonical_registry_fixture_passes(self):
        path = self.write_lockfile(CANONICAL_LOCKFILE)
        result = citest.run_gate(SCRIPT, "--lockfile", str(path), "--registry", CANONICAL_REGISTRY)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stderr, "")
        self.assertEqual(
            result.stdout,
            f"verified every recorded tarball URL in {path} sits on {CANONICAL}: 2 entries checked\n"
            f"install registry: registry={CANONICAL_REGISTRY} (from flag: --registry)\n",
        )
        self.assertNotIn("records no tarball URL", result.stdout)
        self.assertNotIn(TESTIMONY, result.stdout)

    def test_mirror_host_fixture_fails_and_names_every_offending_entry(self):
        path = self.write_lockfile(MIRROR_LOCKFILE)
        result = citest.run_gate(SCRIPT, "--lockfile", str(path), "--registry", CANONICAL_REGISTRY)
        self.assert_recorded_failure(result)
        self.assertIn(f"2 of 3 recorded tarball URL(s) in {path} are not on {CANONICAL}", result.stderr)
        self.assertIn("document 1.packages.right-pad@2.0.0.resolution.tarball", result.stderr)
        self.assertIn(f"https://{MIRROR}/right-pad/-/right-pad-2.0.0.tgz", result.stderr)
        self.assertIn("document 1.packages.@scope/pkg@3.1.0.resolution.tarball", result.stderr)
        self.assertIn(f"https://{MIRROR}/@scope/pkg/-/pkg-3.1.0.tgz", result.stderr)
        self.assertNotIn(f"https://{CANONICAL}/left-pad/-/left-pad-1.3.0.tgz", result.stderr)
        self.assertIn(f"install registry: registry={CANONICAL_REGISTRY} (from flag: --registry)", result.stderr)

    def test_missing_lockfile_fails_closed(self):
        missing = self.repository_root() / "absent-pnpm-lock.yaml"
        result = citest.run_gate(SCRIPT, "--lockfile", str(missing))
        self.assert_failed_closed(result, "cannot read")

    def test_empty_lockfile_fails_closed(self):
        path = self.write_lockfile("")
        result = citest.run_gate(SCRIPT, "--lockfile", str(path))
        self.assert_failed_closed(result, "is empty")

    def test_lockfile_without_any_tarball_entry_is_unproven_by_url_when_the_registry_is_canonical(self):
        path = self.write_lockfile(UNPROVEN_LOCKFILE)
        result = citest.run_gate(SCRIPT, "--lockfile", str(path), "--registry", CANONICAL_REGISTRY)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stderr, "")
        self.assertEqual(
            result.stdout,
            f"{path} records no tarball URL: its registry provenance is unproven by URL, and every recorded "
            f"entry is reconstructible from the install registry registry={CANONICAL_REGISTRY}, which `pnpm install "
            "--frozen-lockfile` rebuilds each tarball URL from\n"
            f"{TESTIMONY}\n"
            f"install registry: registry={CANONICAL_REGISTRY} (from flag: --registry)\n",
        )
        self.assertNotIn("verified", result.stdout)

    def test_lockfile_without_any_tarball_entry_fails_closed_when_the_registry_is_not_canonical(self):
        path = self.write_lockfile(UNPROVEN_LOCKFILE)
        result = citest.run_gate(SCRIPT, "--lockfile", str(path), "--registry", MIRROR_REGISTRY)
        self.assert_refuse(result, path)
        self.assert_noncanonical(result.stderr, "registry", MIRROR_REGISTRY)
        self.assert_reports(result.stderr, ("registry", MIRROR_REGISTRY, FLAG_SOURCE))

    def test_a_canonical_registry_with_a_port_fails_closed_for_a_lockfile_without_any_tarball_entry(self):
        path = self.write_lockfile(UNPROVEN_LOCKFILE)
        value = f"https://{CANONICAL}:8443/"
        result = citest.run_gate(SCRIPT, "--lockfile", str(path), "--registry", value)
        self.assert_refuse(result, path)
        self.assert_noncanonical(result.stderr, "registry", value)
        self.assert_reports(result.stderr, ("registry", value, FLAG_SOURCE))

    def test_a_blank_registry_fails_closed_for_a_lockfile_without_any_tarball_entry(self):
        path = self.write_lockfile(UNPROVEN_LOCKFILE)
        result = citest.run_gate(SCRIPT, "--lockfile", str(path), "--registry", "")
        self.assert_refuse(result, path)
        self.assert_noncanonical(result.stderr, "registry", "")
        self.assert_reports(result.stderr, ("registry", "", FLAG_SOURCE))

    def test_a_workspace_registry_mirror_fails_closed_for_a_lockfile_without_any_tarball_entry(self):
        result, path, root = self.run_at_root(workspace=workspace_routes(MIRROR_REGISTRY))
        self.assert_refuse(result, path)
        self.assert_noncanonical(result.stderr, "registry", MIRROR_REGISTRY)
        self.assert_reports(result.stderr, ("registry", MIRROR_REGISTRY, root / WORKSPACE))

    def test_a_workspace_canonical_registry_is_an_accepted_input_of_the_unproven_row(self):
        result, path, root = self.run_at_root(workspace=workspace_routes(CANONICAL_REGISTRY))
        self.assert_pass(result, path, ("registry", CANONICAL_REGISTRY, root / WORKSPACE))

    def test_a_registry_route_for_a_scope_the_lockfile_uses_fails_closed_when_it_is_not_canonical(self):
        self.assertIn("@radix-ui/react-dialog@1.0.0", UNPROVEN_LOCKFILE)
        result, path, root = self.run_at_root(workspace=workspace_routes(CANONICAL_REGISTRY, MIRROR_REGISTRY))
        self.assert_refuse(result, path)
        self.assert_noncanonical(result.stderr, RADIX_ROUTE, MIRROR_REGISTRY)
        self.assertNotIn(f"registry={CANONICAL_REGISTRY} is not", result.stderr)
        self.assertNotIn("declared but overridden", result.stderr)
        self.assert_reports(
            result.stderr, ("registry", CANONICAL_REGISTRY, root / WORKSPACE), (RADIX_ROUTE, MIRROR_REGISTRY, root / WORKSPACE)
        )

    def test_a_canonical_scope_route_passes_the_unproven_row(self):
        result, path, root = self.run_at_root(workspace=workspace_routes(CANONICAL_REGISTRY, CANONICAL_REGISTRY))
        self.assert_pass(
            result, path, ("registry", CANONICAL_REGISTRY, root / WORKSPACE), (RADIX_ROUTE, CANONICAL_REGISTRY, root / WORKSPACE)
        )

    def test_a_scope_route_without_a_registry_route_fails_closed_for_a_lockfile_without_any_tarball_entry(self):
        for source, workspace, npmrc in (
            (WORKSPACE, workspace_routes(scope=CANONICAL_REGISTRY), None),
            (NPMRC, None, f"{RADIX_ROUTE}={CANONICAL_REGISTRY}\n"),
        ):
            with self.subTest(source=source):
                result, path, root = self.run_at_root(workspace=workspace, npmrc=npmrc)
                self.assert_refuse(result, path, NO_DEFAULT)
                self.assert_reports(result.stderr, (RADIX_ROUTE, CANONICAL_REGISTRY, root / source))

    def test_a_workspace_declaration_without_a_usable_value_fails_closed(self):
        cases = (
            ("registry:\n", "pnpm-workspace.yaml declares the registry route without a usable value"),
            ("registry: {a: b}\n", "pnpm-workspace.yaml declares the registry route without a usable value"),
            ("registry: nope\nregistries:\n  - '@radix-ui'\n", "pnpm-workspace.yaml registries is not a mapping"),
            ("registry: nope\nregistries:\n  '@radix-ui': ''\n", "pnpm-workspace.yaml registries.@radix-ui declares no usable registry"),
        )
        for workspace, reason in cases:
            with self.subTest(workspace=workspace):
                result, path, _ = self.run_at_root(workspace=workspace)
                self.assert_refuse(result, path)
                self.assertIn(reason, result.stderr)
                self.assertNotIn(NO_DEFAULT, result.stderr)

    def test_an_unparseable_workspace_declaration_fails_closed(self):
        result, _, _ = self.run_at_root(workspace="registry: &anchor\n")
        self.assert_declaration_preflight(result, "pnpm-workspace.yaml is outside the parseable subset")

    def test_two_declarations_of_the_default_route_that_disagree_fail_closed(self):
        for case, winner, loser, npmrc in (
            ("C", CANONICAL_REGISTRY, MIRROR_REGISTRY, f"registry={MIRROR_REGISTRY}\n"),
            ("D", MIRROR_REGISTRY, CANONICAL_REGISTRY, CANONICAL_NPMRC),
            ("D-canonical", CANONICAL_REGISTRY, PATH_REGISTRY, f"registry={PATH_REGISTRY}\n"),
            ("D-equal", CANONICAL_REGISTRY, CANONICAL_REGISTRY, CANONICAL_NPMRC),
            ("D-equal-quoted", CANONICAL_REGISTRY, CANONICAL_REGISTRY, f'registry = "{CANONICAL_REGISTRY}"\n'),
        ):
            with self.subTest(case=case):
                result, path, root = self.run_at_root(workspace=workspace_routes(winner), npmrc=npmrc)
                report = ("registry", winner, root / WORKSPACE)
                if winner == loser:
                    self.assert_pass(result, path, report)
                else:
                    self.assert_refuse(result, path)
                    self.assert_conflict(result.stderr, root, "registry", winner, loser)
                    self.assert_reports(result.stderr, report)
                    self.assertNotIn(NO_DEFAULT, result.stderr)

    def test_a_canonical_npmrc_registry_is_the_fallback_when_the_workspace_file_declares_none(self):
        for case, workspace in (("A", SILENT_WORKSPACE), ("E", None)):
            with self.subTest(case=case):
                result, path, root = self.run_at_root(workspace=workspace, npmrc=CANONICAL_NPMRC)
                self.assert_pass(result, path, ("registry", CANONICAL_REGISTRY, root / NPMRC))

    def test_mixed_install_registry_routes_keep_their_own_sources(self):
        for case, workspace, npmrc, scope, default_file, scope_file in (
            ("H", f'registries:\n  "@radix-ui": {CANONICAL_REGISTRY}\n', CANONICAL_NPMRC,
             CANONICAL_REGISTRY, NPMRC, WORKSPACE),
            ("L", workspace_routes(CANONICAL_REGISTRY), f"{RADIX_ROUTE}={CANONICAL_REGISTRY}\n",
             CANONICAL_REGISTRY, WORKSPACE, NPMRC),
            ("L-distinct", workspace_routes(CANONICAL_REGISTRY), f"{RADIX_ROUTE}={PATH_REGISTRY}\n",
             PATH_REGISTRY, WORKSPACE, NPMRC),
        ):
            with self.subTest(case=case):
                result, path, root = self.run_at_root(workspace=workspace, npmrc=npmrc)
                self.assert_pass(result, path, ("registry", CANONICAL_REGISTRY, root / default_file), (RADIX_ROUTE, scope, root / scope_file))

    def test_two_scoped_declarations_that_disagree_fail_closed(self):
        for case, winner, loser, assigned in (
            ("S-winner", CANONICAL_REGISTRY, MIRROR_REGISTRY, MIRROR_REGISTRY),
            ("S-reverse", MIRROR_REGISTRY, CANONICAL_REGISTRY, CANONICAL_REGISTRY),
            ("S-canonical", CANONICAL_REGISTRY, PATH_REGISTRY, PATH_REGISTRY),
            ("S-equal", CANONICAL_REGISTRY, CANONICAL_REGISTRY, CANONICAL_REGISTRY),
            ("S-equal-quoted", CANONICAL_REGISTRY, CANONICAL_REGISTRY, f"'{CANONICAL_REGISTRY}'"),
        ):
            with self.subTest(case=case):
                separator = " = " if case == "S-equal-quoted" else "="
                result, path, root = self.run_at_root(
                    workspace=workspace_routes(CANONICAL_REGISTRY, winner), npmrc=f"{RADIX_ROUTE}{separator}{assigned}\n"
                )
                reports = (("registry", CANONICAL_REGISTRY, root / WORKSPACE), (RADIX_ROUTE, winner, root / WORKSPACE))
                if winner == loser:
                    self.assert_pass(result, path, *reports)
                else:
                    self.assert_refuse(result, path)
                    self.assert_conflict(result.stderr, root, RADIX_ROUTE, winner, loser)
                    self.assert_reports(result.stderr, *reports)
                    self.assertNotIn(NO_DEFAULT, result.stderr)

    def test_recorded_url_verdict_ignores_registry_disagreement(self):
        for case, lockfile, workspace, npmrc, scoped in (
            ("U-default", ONE_LOCKFILE, workspace_routes(CANONICAL_REGISTRY), f"registry={MIRROR_REGISTRY}\n", False),
            ("U-scope", ONE_SCOPE_LOCKFILE, workspace_routes(CANONICAL_REGISTRY, CANONICAL_REGISTRY),
             f"{RADIX_ROUTE}={MIRROR_REGISTRY}\n", True),
        ):
            with self.subTest(case=case):
                result, path, root = self.run_at_root(lockfile, workspace=workspace, npmrc=npmrc)
                self.assert_verified(result, path, 1)
                reports = [("registry", CANONICAL_REGISTRY, root / WORKSPACE)]
                if scoped:
                    reports.append((RADIX_ROUTE, CANONICAL_REGISTRY, root / WORKSPACE))
                self.assert_reports(result.stdout, *reports)
                self.assertNotIn("declared but overridden", result.stdout)

    def test_an_unmatched_npmrc_scope_is_resolved_when_workspace_declares_another_scope(self):
        workspace = f"registry: {CANONICAL_REGISTRY}\nregistries:\n  '@other': {CANONICAL_REGISTRY}\n"
        for case, value in (("X-canonical", PATH_REGISTRY), ("X-mirror", MIRROR_REGISTRY)):
            with self.subTest(case=case):
                result, path, root = self.run_at_root(workspace=workspace, npmrc=f"{RADIX_ROUTE}={value}\n")
                reports = (
                    ("registry", CANONICAL_REGISTRY, root / WORKSPACE),
                    (OTHER_ROUTE, CANONICAL_REGISTRY, root / WORKSPACE),
                    (RADIX_ROUTE, value, root / NPMRC),
                )
                if case == "X-canonical":
                    self.assert_pass(result, path, *reports)
                else:
                    self.assert_refuse(result, path)
                    self.assert_noncanonical(result.stderr, RADIX_ROUTE, value)
                    self.assert_reports(result.stderr, *reports)

    def test_noncanonical_npmrc_fallback_refuses_by_route(self):
        for case, workspace, npmrc, route, source in (
            ("B", SILENT_WORKSPACE, f"registry={MIRROR_REGISTRY}\n", "registry", NPMRC),
            ("I", workspace_routes(CANONICAL_REGISTRY), f"{RADIX_ROUTE}={MIRROR_REGISTRY}\n", RADIX_ROUTE, NPMRC),
            ("J", None, f"{RADIX_ROUTE}={MIRROR_REGISTRY}\n", RADIX_ROUTE, NPMRC),
            ("X-unused", workspace_routes(CANONICAL_REGISTRY, PATH_REGISTRY) + f"  '@other': {MIRROR_REGISTRY}\n",
             None, OTHER_ROUTE, WORKSPACE),
        ):
            with self.subTest(case=case):
                result, path, root = self.run_at_root(workspace=workspace, npmrc=npmrc)
                self.assert_refuse(result, path)
                self.assert_noncanonical(result.stderr, route, MIRROR_REGISTRY, default_declared=case != "J")
                reports = []
                if case == "J":
                    self.assert_reason(result.stderr, NO_DEFAULT)
                if case in ("I", "X-unused"):
                    reports.append(("registry", CANONICAL_REGISTRY, root / WORKSPACE))
                if case == "X-unused":
                    self.assertNotIn("@other/", UNPROVEN_LOCKFILE)
                    reports.append((RADIX_ROUTE, PATH_REGISTRY, root / WORKSPACE))
                reports.append((route, MIRROR_REGISTRY, root / source))
                self.assert_reports(result.stderr, *reports)

    def test_quoted_npmrc_scope_keys_are_bound(self):
        for case, key in (
            ("R-quoted-original-false-green", f'"{RADIX_ROUTE}"'),
            ("R-quoted-single-scope", f"'{RADIX_ROUTE}'"),
            ("R-quoted-whitespace", f'  "{RADIX_ROUTE}" \t'),
            ("R-quoted-mixed-case", '"@RaDiX-Ui:ReGiStRy"'),
            ("R-quoted-leading-bom", f'\ufeff"{RADIX_ROUTE}"'),
        ):
            with self.subTest(case=case):
                result, path, root = self.run_at_root(
                    workspace=workspace_routes(CANONICAL_REGISTRY), npmrc=f"{key}={MIRROR_REGISTRY}\n"
                )
                self.assert_refuse(result, path, f"{RADIX_ROUTE}={MIRROR_REGISTRY} is not {CANONICAL}")
                self.assert_reports(
                    result.stderr,
                    ("registry", CANONICAL_REGISTRY, root / WORKSPACE), (RADIX_ROUTE, MIRROR_REGISTRY, root / NPMRC),
                )

    def test_quoted_npmrc_canonical_routes_remain_usable(self):
        for quote in ("'", '"'):
            with self.subTest(quote=quote):
                result, path, root = self.run_at_root(
                    workspace=SILENT_WORKSPACE,
                    npmrc=f"{quote}registry{quote}={CANONICAL_REGISTRY}\n"
                    f"{quote}{RADIX_ROUTE}{quote}={CANONICAL_REGISTRY}\n"
                    '"strict-ssl"=true\nstrict-ssl # registry is a comment=true\n',
                )
                self.assert_pass(
                    result, path,
                    ("registry", CANONICAL_REGISTRY, root / NPMRC), (RADIX_ROUTE, CANONICAL_REGISTRY, root / NPMRC),
                )

    def test_unbindable_npmrc_registry_keys_are_named_only_on_the_zero_url_arm(self):
        for case, key in (
            ("R-space-before-colon", "@radix-ui :registry"),
            ("R-space-after-colon", '"@radix-ui: registry"'),
            ("R-space-inside-quotes", '" registry "'),
            ("R-unterminated-double", '"@radix-ui:registry'),
            ("R-unterminated-single", "'registry"),
            ("R-mismatched-quotes", "'registry\""),
            ("R-escaped-quote", r'"@radix-ui\":registry"'),
            ("R-unicode-escaped", r'"\u0072\u0065\u0067\u0069\u0073\u0074\u0072\u0079"'),
            ("R-nested-quotes", "'\"registry\"'"),
            ("R-array", '"@radix-ui:registry[]"'),
            ("R-inline-key-comment", "registry # comment before assignment"),
            ("R-empty-scope", "@:registry"),
            ("R-extra-colon", "@radix-ui:extra:registry"),
            ("R-section-shaped", "[registry]"),
        ):
            for arm, lockfile in URL_ARMS:
                with self.subTest(case=case, arm=arm):
                    result, path, root = self.run_at_root(
                        lockfile, workspace=workspace_routes(CANONICAL_REGISTRY), npmrc=f"{key}={MIRROR_REGISTRY}\n"
                    )
                    reason = f"unsupported registry route key {key!r} in {root / NPMRC}"
                    if arm == "One":
                        self.assert_verified(result, path, 1)
                        self.assertNotIn(reason, result.stdout)
                        stream = result.stdout
                    else:
                        self.assert_refuse(result, path, reason)
                        stream = result.stderr
                    self.assert_reports(stream, ("registry", CANONICAL_REGISTRY, root / WORKSPACE))

    def test_quoted_npmrc_incomplete_and_named_routes_are_refused(self):
        key = f'"{RADIX_ROUTE}"'
        for line, reason in (
            (key, f".npmrc: line {key!r} names a registry route without a value"),
            ("'registry'=", '.npmrc: line "\'registry\'=" declares the registry route with an empty value'),
            ('"//sample.example/:registry"=https://registry.npmjs.org/',
             ".npmrc: named route //sample.example/:registry does not resolve to a scope this check can bind"),
            ('"//sample.example/"=local-setting',
             '.npmrc: line \'"//sample.example/"\' configures a registry credential or host override this check cannot bind'),
        ):
            with self.subTest(line=line):
                result, path, root = self.run_at_root(
                    workspace=workspace_routes(CANONICAL_REGISTRY), npmrc=f"{line}\n"
                )
                self.assert_refuse(result, path, reason)
                self.assert_reports(result.stderr, ("registry", CANONICAL_REGISTRY, root / WORKSPACE))

    def test_npmrc_duplicates_use_the_decoded_route_identity(self):
        for case, value in (("R-quoted-equal", CANONICAL_REGISTRY), ("R-quoted-conflict", PATH_REGISTRY)):
            with self.subTest(case=case):
                result, path, root = self.run_at_root(
                    workspace=workspace_routes(CANONICAL_REGISTRY),
                    npmrc=f"{RADIX_ROUTE}={value}\n'{RADIX_ROUTE.upper()}' = \"{CANONICAL_REGISTRY}\"\n",
                )
                reports = (("registry", CANONICAL_REGISTRY, root / WORKSPACE), (RADIX_ROUTE, CANONICAL_REGISTRY, root / NPMRC))
                if case == "R-quoted-equal":
                    self.assert_pass(result, path, *reports)
                else:
                    self.assert_refuse(
                        result, path, f"{RADIX_ROUTE} has conflicting duplicate declarations in repo {NPMRC}: "
                        f"{root / NPMRC}: {PATH_REGISTRY}; {CANONICAL_REGISTRY}",
                    )
                    self.assert_reports(result.stderr, *reports)

    def test_default_and_scope_disagreements_are_both_reported(self):
        with self.subTest(case="CS"):
            result, path, root = self.run_at_root(
                workspace=workspace_routes(CANONICAL_REGISTRY, PATH_REGISTRY),
                npmrc=f"registry={PATH_REGISTRY}\n{RADIX_ROUTE}={CANONICAL_REGISTRY}\n",
            )
            self.assert_refuse(result, path)
            self.assert_conflict(result.stderr, root, "registry", CANONICAL_REGISTRY, PATH_REGISTRY)
            self.assert_conflict(result.stderr, root, RADIX_ROUTE, PATH_REGISTRY, CANONICAL_REGISTRY)
            self.assert_reports(
                result.stderr, ("registry", CANONICAL_REGISTRY, root / WORKSPACE), (RADIX_ROUTE, PATH_REGISTRY, root / WORKSPACE)
            )

    def test_a_registry_credential_or_named_route_in_a_repository_npmrc_fails_closed(self):
        cases = (
            (
                "//registry.npmjs.org/:_authToken=secret",
                "  .npmrc: line '//registry.npmjs.org/:_authToken=secret' configures a registry credential or host override",
            ),
            ("_auth=secret", "  .npmrc: line '_auth=secret' configures a registry credential or host override"),
            (
                "@radix-ui:email=ops@example.com",
                "  .npmrc: line '@radix-ui:email=ops@example.com' configures a registry credential or host override",
            ),
            (
                f"//registry.npmjs.org/:registry={CANONICAL_REGISTRY}",
                "  .npmrc: named route //registry.npmjs.org/:registry does not resolve to a scope",
            ),
        )
        for line, expected in cases:
            with self.subTest(line=line):
                result, path, root = self.run_at_root(
                    workspace=f"registry: {CANONICAL_REGISTRY}\n", npmrc=f"{line}\n"
                )
                self.assert_refuse(result, path)
                self.assertIn(expected, result.stderr)
                self.assert_reports(result.stderr, ("registry", CANONICAL_REGISTRY, root / WORKSPACE))

    def test_incomplete_npmrc_assignments_refuse_only_the_zero_url_arm(self):
        for npmrc, reason in (
            ("registry\n", ".npmrc: line 'registry' names a registry route without a value"),
            ("registry=\n", ".npmrc: line 'registry=' declares the registry route with an empty value"),
        ):
            for name, lockfile in URL_ARMS:
                with self.subTest(assignment=npmrc.strip(), lockfile=name):
                    result, path, root = self.run_at_root(lockfile, workspace=workspace_routes(CANONICAL_REGISTRY), npmrc=npmrc)
                    if name == "One":
                        self.assert_verified(result, path, 1)
                        self.assertNotIn(reason, result.stdout)
                        stream = result.stdout
                    else:
                        self.assert_refuse(result, path)
                        self.assertIn(reason, result.stderr)
                        stream = result.stderr
                    self.assert_reports(stream, ("registry", CANONICAL_REGISTRY, root / WORKSPACE))

    def test_an_empty_workspace_file_fails_closed(self):
        for workspace in ("", "# only comments\n"):
            for name, lockfile in URL_ARMS:
                with self.subTest(workspace=workspace, lockfile=name):
                    result, _, _ = self.run_at_root(lockfile, workspace=workspace)
                    self.assert_declaration_preflight(
                        result, "pnpm-workspace.yaml is outside the parseable subset", "carries no YAML document"
                    )

    def test_an_install_root_without_declarations_fails_closed_for_a_lockfile_without_any_tarball_entry(self):
        with self.subTest(case="G"):
            result, path, root = self.run_at_root()
            self.assert_refuse(result, path, NO_DEFAULT)
            self.assert_reports(result.stderr, empty=no_declaration_report(root))

    def test_an_install_root_without_declarations_leaves_a_recorded_url_lockfile_green(self):
        with self.subTest(case="URL-neither"):
            result, path, root = self.run_at_root(CANONICAL_LOCKFILE)
            self.assert_verified(result, path, 2)
            self.assert_reports(result.stdout, empty=no_declaration_report(root))

    def test_recorded_url_verdict_reports_npmrc_fallback(self):
        with self.subTest(case="K"):
            result, path, root = self.run_at_root(ONE_LOCKFILE, npmrc=CANONICAL_NPMRC)
            self.assert_verified(result, path, 1)
            self.assert_reports(result.stdout, ("registry", CANONICAL_REGISTRY, root / NPMRC))

    def test_an_unreadable_workspace_file_fails_closed_for_any_lockfile(self):
        for poison, reason in ((DIRECTORY, "cannot read"), (b"\xff", "is not UTF-8 text")):
            for name, text in (("canonical", CANONICAL_LOCKFILE), ("unproven", UNPROVEN_LOCKFILE)):
                with self.subTest(lockfile=name, reason=reason):
                    result, _, root = self.run_at_root(text, workspace=poison, npmrc=CANONICAL_NPMRC)
                    self.assert_declaration_preflight(result, reason, str(root / WORKSPACE))

    def test_an_unreadable_repository_npmrc_fails_closed_for_any_lockfile(self):
        for poison, reason in ((DIRECTORY, "cannot read"), (b"\xff", "is not UTF-8 text")):
            for name, text in (("canonical", CANONICAL_LOCKFILE), ("unproven", UNPROVEN_LOCKFILE)):
                with self.subTest(lockfile=name, reason=reason):
                    result, _, root = self.run_at_root(text, workspace=workspace_routes(CANONICAL_REGISTRY), npmrc=poison)
                    self.assert_declaration_preflight(result, reason, str(root / NPMRC))

    def test_malformed_install_route_does_not_change_recorded_url_verdict(self):
        for fixture, workspace, npmrc in (
            ("BadPort", None, f"registry={BAD_PORT_REGISTRY}\n"),
            ("Section", f"registry: {CANONICAL_REGISTRY}\nregistries: []\n", f"{RADIX_ROUTE}={CANONICAL_REGISTRY}\n"),
            ("Parse-W", "registry: &anchor\n", CANONICAL_NPMRC),
        ):
            for name, lockfile in URL_ARMS:
                recorded = name == "One"
                case = fixture if fixture == "Parse-W" else f"{fixture}-{'URL' if recorded else 'zero'}"
                with self.subTest(case=case, lockfile=name):
                    result, path, root = self.run_at_root(lockfile, workspace=workspace, npmrc=npmrc)
                    if fixture == "Parse-W":
                        self.assert_declaration_preflight(
                            result, "pnpm-workspace.yaml is outside the parseable subset",
                            "unquoted scalar starts with a YAML indicator", "&anchor",
                        )
                        continue
                    if recorded:
                        self.assert_verified(result, path, 1)
                    else:
                        self.assert_refuse(result, path)
                    stream = result.stdout if recorded else result.stderr
                    if fixture == "BadPort":
                        if not recorded:
                            self.assert_noncanonical(stream, "registry", BAD_PORT_REGISTRY)
                        self.assertNotIn("Traceback", stream)
                        self.assertNotIn("ValueError", stream)
                        self.assert_reports(stream, ("registry", BAD_PORT_REGISTRY, root / NPMRC))
                    else:
                        reason = "pnpm-workspace.yaml registries is not a mapping of scope to registry"
                        if recorded:
                            self.assertNotIn(reason, stream)
                        else:
                            self.assert_reason(stream, reason)
                        self.assert_reports(stream, ("registry", CANONICAL_REGISTRY, root / WORKSPACE))

    def test_registry_flag_replaces_both_files_even_when_blank(self):
        workspace = workspace_routes(MIRROR_REGISTRY, MIRROR_REGISTRY)
        npmrc = CANONICAL_NPMRC + f"{RADIX_ROUTE}={MIRROR_REGISTRY}\n"
        for case, flag in (("F-valid", CANONICAL_REGISTRY), ("F-blank", "")):
            with self.subTest(case=case):
                result, path, _ = self.run_at_root(workspace=workspace, npmrc=npmrc, flag=flag)
                if flag:
                    self.assert_pass(result, path, ("registry", flag, FLAG_SOURCE))
                else:
                    self.assert_refuse(result, path)
                    self.assert_noncanonical(result.stderr, "registry", flag)
                    self.assert_reports(result.stderr, ("registry", flag, FLAG_SOURCE))
                    self.assertNotIn("declared but overridden", result.stderr)

    def test_explicit_registry_flag_skips_declaration_file_reads(self):
        for case, workspace, npmrc in (
            ("F-read-W-directory", DIRECTORY, CANONICAL_NPMRC),
            ("F-read-R-directory", workspace_routes(CANONICAL_REGISTRY), DIRECTORY),
            ("F-read-W-parse", "registry: &anchor\n", CANONICAL_NPMRC),
            ("F-read-W-decode", b"\xff", CANONICAL_NPMRC),
            ("F-read-R-decode", workspace_routes(CANONICAL_REGISTRY), b"\xff"),
        ):
            with self.subTest(case=case):
                result, path, _ = self.run_at_root(workspace=workspace, npmrc=npmrc, flag=CANONICAL_REGISTRY)
                self.assert_pass(result, path, ("registry", CANONICAL_REGISTRY, FLAG_SOURCE))

    def test_npmrc_fallback_uses_install_root_without_a_flag(self):
        for case in ("Root-default", "Root-explicit"):
            with self.subTest(case=case):
                parent = self.repository_root()
                root, cwd, home, external = (parent / name for name in ("root", "cwd", "home", "external"))
                for directory in (root, cwd, home, external):
                    directory.mkdir()
                (root / NPMRC).write_bytes(CANONICAL_NPMRC.encode("utf-8"))
                (cwd / NPMRC).write_bytes(f"registry={MIRROR_REGISTRY}\n".encode("utf-8"))
                (home / NPMRC).write_bytes(b"registry=https://home-decoy.example.invalid/\n")
                (cwd / "pnpm-lock.yaml").write_bytes(b"packages: &poison\n")
                env = {**os.environ, "HOME": str(home), "USERPROFILE": str(home), "PYTHONUTF8": "1"}
                if os.name == "nt":
                    env.update(HOMEDRIVE=home.drive, HOMEPATH=str(home)[len(home.drive):])
                path = root / "pnpm-lock.yaml"
                args = ()
                reports = [("registry", CANONICAL_REGISTRY, root / NPMRC)]
                if case == "Root-explicit":
                    path.write_bytes(b"packages: &poison\n")
                    (root / WORKSPACE).write_bytes(workspace_routes(scope=PATH_REGISTRY).encode("utf-8"))
                    for directory in (cwd, home, external):
                        (directory / WORKSPACE).write_bytes(workspace_routes(scope=MIRROR_REGISTRY).encode("utf-8"))
                    (external / NPMRC).write_bytes(b"registry=https://lock-decoy.example.invalid/\n")
                    path = external / "pinned.yaml"
                    args = ("--lockfile", str(path))
                    reports.append((RADIX_ROUTE, PATH_REGISTRY, root / WORKSPACE))
                path.write_bytes(UNPROVEN_LOCKFILE.encode("utf-8"))
                result = citest.run_gate(self.copy_gate(root), *args, cwd=cwd, env=env, encoding="utf-8")
                self.assert_pass(result, path, *reports)

    def test_duplicate_npmrc_registry_assignment_is_refused(self):
        for route in ("registry", RADIX_ROUTE):
            for case, values in (
                ("R-duplicate-mirror", (MIRROR_REGISTRY, CANONICAL_REGISTRY)),
                ("R-duplicate-reverse", (CANONICAL_REGISTRY, MIRROR_REGISTRY)),
                ("R-duplicate-canonical", (PATH_REGISTRY, CANONICAL_REGISTRY)),
                ("R-duplicate-sticky", (CANONICAL_REGISTRY, PATH_REGISTRY, PATH_REGISTRY)),
                ("R-duplicate-repeat-back", (PATH_REGISTRY, CANONICAL_REGISTRY, PATH_REGISTRY)),
                ("R-duplicate-shadowed", (MIRROR_REGISTRY, CANONICAL_REGISTRY)),
                ("R-duplicate-and-cross-file", (MIRROR_REGISTRY, PATH_REGISTRY)),
                ("R-duplicate-equal", (CANONICAL_REGISTRY, CANONICAL_REGISTRY)),
                ("R-duplicate-URL", (MIRROR_REGISTRY, CANONICAL_REGISTRY)),
            ):
                with self.subTest(case=case, route=route):
                    shadowed = case in ("R-duplicate-shadowed", "R-duplicate-and-cross-file")
                    scoped = route == RADIX_ROUTE
                    workspace = workspace_routes(
                        CANONICAL_REGISTRY if scoped or shadowed else None,
                        CANONICAL_REGISTRY if scoped and shadowed else None,
                    ) or None
                    npmrc = "".join(f"{route}={value}\n" for value in values)
                    if case == "R-duplicate-equal":
                        npmrc = f'{route}={values[0]}\n{route.upper()} = "{values[1]}"\n'
                    lockfile = ONE_LOCKFILE if case == "R-duplicate-URL" else UNPROVEN_LOCKFILE
                    result, path, root = self.run_at_root(lockfile, workspace=workspace, npmrc=npmrc)
                    reports = [("registry", CANONICAL_REGISTRY, root / WORKSPACE)] if scoped else []
                    reports.append((route, CANONICAL_REGISTRY if shadowed else values[-1], root / (WORKSPACE if shadowed else NPMRC)))
                    if case == "R-duplicate-equal":
                        self.assert_pass(result, path, *reports)
                    elif case == "R-duplicate-URL":
                        self.assert_verified(result, path, 1)
                        self.assert_reports(result.stdout, *reports)
                        self.assertNotIn("conflicting duplicate declarations", result.stdout)
                        self.assertNotIn("declared but overridden", result.stdout)
                    else:
                        self.assert_refuse(result, path)
                        self.assertEqual(
                            [line for line in result.stderr.splitlines() if "has conflicting duplicate declarations" in line],
                            [f"  {route} has conflicting duplicate declarations in repo .npmrc: "
                             f"{root / NPMRC}: {values[0]}; {values[1]}"],
                            result.stderr,
                        )
                        self.assert_reports(result.stderr, *reports)
                        self.assertNotIn(NO_DEFAULT, result.stderr)
                        if case == "R-duplicate-and-cross-file":
                            self.assert_conflict(result.stderr, root, route, CANONICAL_REGISTRY, values[-1])
                        else:
                            self.assertNotIn("declared but overridden", result.stderr)

    def test_duplicate_workspace_routes_are_preflight_failures(self):
        scope_npmrc = f"{RADIX_ROUTE}={CANONICAL_REGISTRY}\n"
        for case, workspace, npmrc, key in (
            ("W-duplicate-exact", f"registry: {MIRROR_REGISTRY}\nregistry: {CANONICAL_REGISTRY}\n", None, "registry"),
            ("W-duplicate-alias-default", f'registry: {CANONICAL_REGISTRY}\n"registry": {CANONICAL_REGISTRY}\n',
             CANONICAL_NPMRC, "registry"),
            ("W-duplicate-alias-section", f'registry: {CANONICAL_REGISTRY}\nregistries: {{}}\n"registries": {{}}\n',
             scope_npmrc, "registries"),
            ("W-duplicate-alias-scope", workspace_routes(CANONICAL_REGISTRY, CANONICAL_REGISTRY) + f'  "@radix-ui": {CANONICAL_REGISTRY}\n',
             scope_npmrc, "@radix-ui"),
            ("W-duplicate-alias-scope-flow", f'registry: {CANONICAL_REGISTRY}\nregistries: '
             f'{{ \'@radix-ui\': {CANONICAL_REGISTRY}, "@radix-ui": {CANONICAL_REGISTRY} }}\n', scope_npmrc, "@radix-ui"),
            ("W-duplicate-BOM-alias", b"\xef\xbb\xbf" + f'"registry": {CANONICAL_REGISTRY}\nregistry: {CANONICAL_REGISTRY}\n'.encode("utf-8"),
             CANONICAL_NPMRC, "registry"),
        ):
            for name, lockfile in URL_ARMS:
                with self.subTest(case=case, lockfile=name):
                    result, _, _ = self.run_at_root(lockfile, workspace=workspace, npmrc=npmrc)
                    self.assert_declaration_preflight(
                        result, "pnpm-workspace.yaml is outside the parseable subset", repr(key), "repeats inside one mapping"
                    )

    def test_quoted_workspace_route_keys_are_bound_or_refused(self):
        default = workspace_routes(CANONICAL_REGISTRY)
        scope_npmrc = f"{RADIX_ROUTE}={CANONICAL_REGISTRY}\n"
        for case, workspace, npmrc, route, winner in (
            ("Q-default", f'"registry": {MIRROR_REGISTRY}\n', CANONICAL_NPMRC, "registry", MIRROR_REGISTRY),
            ("Q-section", default + f'"registries":\n  \'@radix-ui\': {MIRROR_REGISTRY}\n', None, RADIX_ROUTE, MIRROR_REGISTRY),
            ("Q-section-flow", default + f'"registries": {{ "@radix-ui": {MIRROR_REGISTRY} }}\n', None, RADIX_ROUTE, MIRROR_REGISTRY),
            ("Q-scope", default + f'registries:\n  "@radix-ui": {MIRROR_REGISTRY}\n', scope_npmrc, RADIX_ROUTE, MIRROR_REGISTRY),
            ("Q-flow", default + f'registries: {{ "@radix-ui": {PATH_REGISTRY} }}\n', scope_npmrc, RADIX_ROUTE, PATH_REGISTRY),
            ("Q-flow-single", default + f"registries: {{ '@radix-ui': {PATH_REGISTRY} }}\n", scope_npmrc, RADIX_ROUTE, PATH_REGISTRY),
            ("Q-double-quoted-value", f'registry: "{CANONICAL_REGISTRY}"\n', CANONICAL_NPMRC, "registry", f'"{CANONICAL_REGISTRY}"'),
        ):
            with self.subTest(case=case):
                lockfile = AUDIT_ZERO if case == "Q-double-quoted-value" else UNPROVEN_LOCKFILE
                result, path, root = self.run_at_root(lockfile, workspace=workspace, npmrc=npmrc)
                self.assert_refuse(result, path)
                if npmrc is not None:
                    self.assert_conflict(result.stderr, root, route, winner, CANONICAL_REGISTRY)
                if winner != PATH_REGISTRY:
                    self.assert_noncanonical(result.stderr, route, winner)
                reports = [("registry", CANONICAL_REGISTRY, root / WORKSPACE)] if route == RADIX_ROUTE else []
                reports.append((route, winner, root / WORKSPACE))
                self.assert_reports(result.stderr, *reports)

        for case, workspace, npmrc, scope_source in (
            ("Q-single-top", f"'registry': {CANONICAL_REGISTRY}\n'registries': {{ '@radix-ui': {PATH_REGISTRY} }}\n",
             None, WORKSPACE),
            ("Q-literal", default + f"'\"registry\"': {MIRROR_REGISTRY}\n'\"registries\"': {{ '@radix-ui': {MIRROR_REGISTRY} }}\n",
             f"{RADIX_ROUTE}={PATH_REGISTRY}\n", NPMRC),
        ):
            with self.subTest(case=case):
                result, path, root = self.run_at_root(workspace=workspace, npmrc=npmrc)
                self.assert_pass(result, path, ("registry", CANONICAL_REGISTRY, root / WORKSPACE), (RADIX_ROUTE, PATH_REGISTRY, root / scope_source))
                self.assertNotIn(MIRROR_REGISTRY, result.stdout)
                self.assertNotIn("repeats inside one mapping", result.stdout)

        for name, lockfile in AUDIT_ARMS:
            with self.subTest(case="Q-literal-with-real-double", lockfile=name):
                workspace = f'"registry": {CANONICAL_REGISTRY}\n\'"registry"\': {MIRROR_REGISTRY}\n'
                result, path, root = self.run_at_root(lockfile, workspace=workspace, npmrc=CANONICAL_NPMRC)
                report = ("registry", CANONICAL_REGISTRY, root / WORKSPACE)
                if name == "AuditOne":
                    self.assert_verified(result, path, 1)
                    self.assert_reports(result.stdout, report)
                else:
                    self.assert_pass(result, path, report)
                for unexpected in (MIRROR_REGISTRY, "declared but overridden", "repeats inside one mapping"):
                    self.assertNotIn(unexpected, result.stdout)

        for case, workspace in (
            ("Q-literal-scope-block", default + f'registries:\n  "@radix-ui": {PATH_REGISTRY}\n  \'"@radix-ui"\': {MIRROR_REGISTRY}\n'),
            ("Q-literal-scope-flow", default + f'registries: {{ "@radix-ui": {PATH_REGISTRY}, \'"@radix-ui"\': {MIRROR_REGISTRY} }}\n'),
        ):
            for name, lockfile in AUDIT_ARMS:
                with self.subTest(case=case, lockfile=name):
                    result, path, root = self.run_at_root(lockfile, workspace=workspace)
                    reports = (("registry", CANONICAL_REGISTRY, root / WORKSPACE), (RADIX_ROUTE, PATH_REGISTRY, root / WORKSPACE))
                    if name == "AuditOne":
                        self.assert_verified(result, path, 1)
                        self.assert_reports(result.stdout, *reports)
                    else:
                        self.assert_pass(result, path, *reports)
                    self.assertNotIn(MIRROR_REGISTRY, result.stdout)

        raw_default = r'"reg\u0069stry"'
        raw_scope = r'"\x40radix-ui"'
        raw_comment = r'"escaped\" # still inside"'
        both_npmrc = CANONICAL_NPMRC + scope_npmrc
        top = f"{raw_default}: {MIRROR_REGISTRY}\n"
        for case, workspace, npmrc, key, default_source, arms in (
            ("Q-unsupported-default", top, CANONICAL_NPMRC, raw_default, None, URL_ARMS),
            ("Q-unsupported-scope", default + f"registries:\n  {raw_scope}: {MIRROR_REGISTRY}\n", scope_npmrc, raw_scope, WORKSPACE, URL_ARMS),
            ("Q-unsupported-scope-flow", default + f"registries: {{ {raw_scope}: {MIRROR_REGISTRY} }}\n", scope_npmrc, raw_scope, WORKSPACE, URL_ARMS),
            ("Q-unsupported-top-blocks-both", top, both_npmrc, raw_default, None, AUDIT_ARMS),
            ("Q-unsupported-nested-keeps-default", f"registries:\n  {raw_scope}: {MIRROR_REGISTRY}\n", both_npmrc, raw_scope, NPMRC, AUDIT_ARMS),
            ("Q-unsupported-nested-keeps-default-flow", f"registries: {{ {raw_scope}: {MIRROR_REGISTRY} }}\n", both_npmrc, raw_scope, NPMRC, AUDIT_ARMS),
            ("Q-escaped-comment", default + f"{raw_comment}: {MIRROR_REGISTRY}\n", CANONICAL_NPMRC, raw_comment, WORKSPACE, AUDIT_ARMS),
            ("Q-escaped-comment-nested-flow", f"registries: {{ {raw_comment}: {MIRROR_REGISTRY} }}\n", both_npmrc, raw_comment, NPMRC, AUDIT_ARMS),
        ):
            for name, lockfile in arms:
                label = "Q-unsupported-URL" if name == "One" else case
                with self.subTest(case=label, fixture=case, lockfile=name):
                    result, path, root = self.run_at_root(lockfile, workspace=workspace, npmrc=npmrc)
                    if name in ("One", "AuditOne"):
                        self.assert_verified(result, path, 1)
                        stream = result.stdout
                        self.assertNotIn("unsupported workspace route key", stream)
                    else:
                        self.assert_refuse(result, path)
                        stream = result.stderr
                        reasons = [line for line in stream.splitlines() if "unsupported workspace route key" in line]
                        self.assertEqual(len(reasons), 1, stream)
                        self.assertIn(key, reasons[0])
                        self.assertIn(str(root / WORKSPACE), reasons[0])
                        self.assertNotIn(NO_DEFAULT, stream)
                        self.assertNotIn("carries no `key: value` separator", stream)
                    if default_source is None:
                        self.assertNotIn(f"from repo .npmrc: {root / NPMRC}", stream)
                        self.assertNotIn("install registry: registry=", stream)
                        self.assertNotIn(f"install registry: {RADIX_ROUTE}=", stream)
                    else:
                        self.assert_reports(stream, ("registry", CANONICAL_REGISTRY, root / default_source))

        for route, workspace, npmrc, reason in (
            ("registry", "registry:\n", CANONICAL_NPMRC, "pnpm-workspace.yaml declares the registry route without a usable value"),
            (RADIX_ROUTE, default + "registries:\n  '@radix-ui': ''\n", scope_npmrc, "pnpm-workspace.yaml registries.@radix-ui declares no usable registry"),
        ):
            with self.subTest(case="Q-unusable", route=route):
                result, path, root = self.run_at_root(workspace=workspace, npmrc=npmrc)
                self.assert_refuse(result, path, reason)
                self.assertNotIn(NO_DEFAULT, result.stderr)
                if route == "registry":
                    self.assert_reports(result.stderr, empty=unusable_workspace_report(root))
                else:
                    self.assert_reports(result.stderr, ("registry", CANONICAL_REGISTRY, root / WORKSPACE))

        for case, workspace in (
            ("Q-plain-scope", default + f"registries:\n  @radix-ui: {MIRROR_REGISTRY}\n"),
            ("Q-plain-scope-flow", default + f"registries: {{ @radix-ui: {MIRROR_REGISTRY} }}\n"),
        ):
            for name, lockfile in URL_ARMS:
                with self.subTest(case=case, lockfile=name):
                    result, _, _ = self.run_at_root(lockfile, workspace=workspace, npmrc=scope_npmrc)
                    self.assert_declaration_preflight(
                        result, "pnpm-workspace.yaml is outside the parseable subset",
                        "unquoted scalar starts with a YAML indicator", "@radix-ui",
                    )

    def test_workspace_comments_respect_lexical_quotes(self):
        value = CANONICAL_REGISTRY + "teams/o'hare/"
        with self.subTest(case="plain-apostrophe-before-comment"):
            result, path, root = self.run_at_root(
                workspace=f"registry: {value} # default route\n", npmrc=f"registry={value}\n",
            )
            self.assert_pass(result, path, ("registry", value, root / WORKSPACE))
        with self.subTest(case="plain-apostrophe-before-flow-key"):
            raw = r'"escaped\" # still inside"'
            workspace = f"registries: {{ '@radix-ui': {value}, {raw}: {MIRROR_REGISTRY} }} # scopes\n"
            result, path, root = self.run_at_root(workspace=workspace, npmrc=CANONICAL_NPMRC)
            self.assert_refuse(result, path, f"unsupported workspace route key {raw} in {root / WORKSPACE}")
            self.assert_reports(
                result.stderr, ("registry", CANONICAL_REGISTRY, root / NPMRC), (RADIX_ROUTE, value, root / WORKSPACE)
            )

    def test_workspace_file_boundary_preserves_or_refuses_routes(self):
        bom = b"\xef\xbb\xbf"
        for case, workspace, npmrc, arms in (
            ("BOM-scope", bom + (workspace_routes(scope=MIRROR_REGISTRY) + workspace_routes(CANONICAL_REGISTRY)).encode("utf-8"),
             f"{RADIX_ROUTE}={CANONICAL_REGISTRY}\n", AUDIT_ARMS),
            ("BOM-default", bom + workspace_routes(MIRROR_REGISTRY).encode("utf-8"), CANONICAL_NPMRC, AUDIT_ARMS),
            ("W-one-document", f"---\nregistry: {CANONICAL_REGISTRY}\n---\n", f"{RADIX_ROUTE}={PATH_REGISTRY}\n", URL_ARMS),
            ("W-two-documents", workspace_routes(CANONICAL_REGISTRY) + "---\n" + workspace_routes(scope=MIRROR_REGISTRY),
             f"{RADIX_ROUTE}={CANONICAL_REGISTRY}\n", URL_ARMS),
        ):
            for name, lockfile in arms:
                with self.subTest(case=case, lockfile=name):
                    result, path, root = self.run_at_root(lockfile, workspace=workspace, npmrc=npmrc)
                    if case == "W-two-documents":
                        reason = "pnpm-workspace.yaml is outside the parseable subset: expected exactly one nonempty mapping document, found 2"
                        self.assert_declaration_preflight(result, reason)
                        self.assertEqual(result.stderr, f"cannot verify lockfile registry provenance: {reason}\n")
                        continue
                    recorded = name in ("One", "AuditOne")
                    if case == "W-one-document":
                        reports = (("registry", CANONICAL_REGISTRY, root / WORKSPACE), (RADIX_ROUTE, PATH_REGISTRY, root / NPMRC))
                        if recorded:
                            self.assert_verified(result, path, 1)
                            self.assert_reports(result.stdout, *reports)
                        else:
                            self.assert_pass(result, path, *reports)
                        continue
                    route = RADIX_ROUTE if case == "BOM-scope" else "registry"
                    reports = [("registry", CANONICAL_REGISTRY, root / WORKSPACE)] if route == RADIX_ROUTE else []
                    reports.append((route, MIRROR_REGISTRY, root / WORKSPACE))
                    if recorded:
                        self.assert_verified(result, path, 1)
                        self.assert_reports(result.stdout, *reports)
                        self.assertNotIn("declared but overridden", result.stdout)
                    else:
                        self.assert_refuse(result, path)
                        self.assert_noncanonical(result.stderr, route, MIRROR_REGISTRY)
                        self.assert_conflict(result.stderr, root, route, MIRROR_REGISTRY, CANONICAL_REGISTRY)
                        self.assert_reports(result.stderr, *reports)

    def test_lockfile_reader_does_not_inherit_workspace_key_binding(self):
        for case, key, workspace in (
            ("Q-lockfile-subset", "lockfileVersion", workspace_routes(CANONICAL_REGISTRY)),
            ("Q-lockfile-flow-subset", "tarball", None),
        ):
            for quoted in (True, False):
                with self.subTest(case=case, quoted=quoted):
                    lockfile = ONE_LOCKFILE.replace(f"{key}:", f'"{key}":', 1) if quoted else ONE_LOCKFILE
                    result, path, root = self.run_at_root(lockfile, workspace=workspace)
                    if quoted and key == "lockfileVersion":
                        self.assert_failed_closed(result, f"{path} carries no lockfileVersion, so it is not a pnpm lockfile")
                    elif quoted:
                        self.assert_refuse(result, path, NO_DEFAULT)
                        self.assert_reports(result.stderr, empty=no_declaration_report(root))
                    else:
                        self.assert_verified(result, path, 1)
                        if workspace is None:
                            self.assert_reports(result.stdout, empty=no_declaration_report(root))
                        else:
                            self.assert_reports(result.stdout, ("registry", CANONICAL_REGISTRY, root / WORKSPACE))

    def test_recorded_off_policy_url_ignores_registry_declaration_refusals(self):
        with self.subTest(case="URL-off-policy-with-duplicate"):
            mirror_tarball = f"https://{MIRROR}/left-pad/-/left-pad-1.3.0.tgz"
            lockfile = AUDIT_ONE + f"  left-pad@1.3.0:\n    resolution: {{tarball: {mirror_tarball}}}\n"
            result, path, root = self.run_at_root(lockfile, npmrc=f"registry={MIRROR_REGISTRY}\n" + CANONICAL_NPMRC)
            self.assert_recorded_failure(result)
            self.assertEqual(
                result.stderr,
                f"1 of 2 recorded tarball URL(s) in {path} are not on {CANONICAL}:\n"
                "  document 0.packages.left-pad@1.3.0.resolution.tarball: "
                f"recorded tarball host {MIRROR} is not {CANONICAL}: {mirror_tarball}\n"
                f"install registry: registry={CANONICAL_REGISTRY} (from repo .npmrc: {root / NPMRC})\n",
            )

    def test_unreadable_or_non_utf8_lockfile_fails_closed(self):
        root = self.repository_root()
        script = self.copy_gate(root)
        directory = root / "lock-directory.yaml"
        directory.mkdir()
        invalid = root / "invalid.yaml"
        invalid.write_bytes(b"\xff")
        for path, reason in ((directory, "cannot read"), (invalid, "is not UTF-8 text")):
            with self.subTest(reason=reason):
                result = citest.run_gate(script, "--lockfile", str(path), cwd=root, encoding="utf-8")
                self.assert_failed_closed(result, reason, str(path))

    def test_lockfile_without_lockfile_version_fails_closed(self):
        path = self.write_lockfile(
            f"packages:\n\n  left-pad@1.3.0:\n    resolution: "
            f"{{tarball: https://{CANONICAL}/left-pad/-/left-pad-1.3.0.tgz}}\n"
        )
        result = citest.run_gate(SCRIPT, "--lockfile", str(path))
        self.assert_failed_closed(result, "carries no lockfileVersion")

    def test_non_mapping_document_fails_closed(self):
        path = self.write_lockfile("---\n- left-pad\n")
        result = citest.run_gate(SCRIPT, "--lockfile", str(path))
        self.assert_failed_closed(result, "document is not a mapping")

    def test_tab_indentation_fails_closed(self):
        path = self.write_lockfile("lockfileVersion: '9.0'\n\tpackages: {}\n")
        result = citest.run_gate(SCRIPT, "--lockfile", str(path))
        self.assert_failed_closed(result, "tab used for indentation")

    def test_anchor_fails_closed(self):
        path = self.write_lockfile("lockfileVersion: '9.0'\n\npackages:\n\n  left-pad@1.3.0: &left-pad\n")
        result = citest.run_gate(SCRIPT, "--lockfile", str(path))
        self.assert_failed_closed(result, "unquoted scalar starts with a YAML indicator")

    def test_block_scalar_fails_closed(self):
        path = self.write_lockfile("lockfileVersion: '9.0'\n\npackages:\n\n  left-pad@1.3.0:\n    resolution: |\n")
        result = citest.run_gate(SCRIPT, "--lockfile", str(path))
        self.assert_failed_closed(result, "block scalars are outside the lockfile subset")

    def test_duplicated_key_fails_closed(self):
        path = self.write_lockfile(
            "lockfileVersion: '9.0'\n\npackages:\n\n  left-pad@1.3.0:\n"
            "    resolution: {}\n  left-pad@1.3.0:\n    resolution: {}\n"
        )
        result = citest.run_gate(SCRIPT, "--lockfile", str(path))
        self.assert_failed_closed(result, "repeats inside one mapping")

    def test_unclosed_flow_collection_fails_closed(self):
        path = self.write_lockfile(
            "lockfileVersion: '9.0'\n\npackages:\n\n  left-pad@1.3.0:\n    resolution: {integrity: sha512-aaa==\n"
        )
        result = citest.run_gate(SCRIPT, "--lockfile", str(path))
        self.assert_failed_closed(result, "flow mapping does not close on its line")

    def test_line_without_key_separator_fails_closed(self):
        path = self.write_lockfile("lockfileVersion: '9.0'\n\npackages:\n  left-pad\n")
        result = citest.run_gate(SCRIPT, "--lockfile", str(path))
        self.assert_failed_closed(result, "carries no `key: value` separator")

    def test_non_https_tarball_fails(self):
        path = self.write_lockfile(
            "lockfileVersion: '9.0'\n\npackages:\n\n  left-pad@1.3.0:\n"
            f"    resolution: {{tarball: http://{CANONICAL}/left-pad/-/left-pad-1.3.0.tgz}}\n"
        )
        result = citest.run_gate(SCRIPT, "--lockfile", str(path))
        self.assert_recorded_failure(result)
        self.assertIn("is not https", result.stderr)

    def test_tarball_on_the_canonical_host_with_another_port_fails(self):
        path = self.write_lockfile(
            "lockfileVersion: '9.0'\n\npackages:\n\n  left-pad@1.3.0:\n"
            f"    resolution: {{tarball: https://{CANONICAL}:8443/left-pad/-/left-pad-1.3.0.tgz}}\n"
        )
        result = citest.run_gate(SCRIPT, "--lockfile", str(path))
        self.assert_recorded_failure(result)
        self.assertIn(f"{CANONICAL}:8443", result.stderr)

    def test_tarball_without_a_host_fails(self):
        path = self.write_lockfile(
            "lockfileVersion: '9.0'\n\npackages:\n\n  left-pad@1.3.0:\n"
            "    resolution: {tarball: https:///left-pad-1.3.0.tgz}\n"
        )
        result = citest.run_gate(SCRIPT, "--lockfile", str(path))
        self.assert_recorded_failure(result)
        self.assertIn("<none>", result.stderr)

    def test_tarball_that_is_a_collection_fails(self):
        path = self.write_lockfile(
            "lockfileVersion: '9.0'\n\npackages:\n\n  left-pad@1.3.0:\n"
            "    resolution: {tarball: {integrity: sha512-aaa==}}\n"
        )
        result = citest.run_gate(SCRIPT, "--lockfile", str(path))
        self.assert_recorded_failure(result)
        self.assertIn("is a collection, not a URL", result.stderr)

    def test_empty_tarball_fails(self):
        path = self.write_lockfile(
            "lockfileVersion: '9.0'\n\npackages:\n\n  left-pad@1.3.0:\n    resolution: {tarball: ''}\n"
        )
        result = citest.run_gate(SCRIPT, "--lockfile", str(path))
        self.assert_recorded_failure(result)
        self.assertIn("recorded tarball is empty", result.stderr)

    def test_the_gate_ignores_a_lockfile_in_the_working_directory(self):
        path = self.write_lockfile(CANONICAL_LOCKFILE)
        elsewhere = self.repository_root()
        (elsewhere / "pnpm-lock.yaml").write_text("packages: &poison\n", encoding="utf-8")
        result = citest.run_gate(
            SCRIPT, "--lockfile", str(path), "--registry", CANONICAL_REGISTRY, cwd=elsewhere
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(
            result.stdout,
            f"verified every recorded tarball URL in {path} sits on {CANONICAL}: 2 entries checked\n"
            f"install registry: registry={CANONICAL_REGISTRY} (from flag: --registry)\n",
        )


class ReaderTests(LockfileTestCase):
    def test_reader_parses_the_pnpm_lockfile_shape(self):
        documents = CHECK.parse_documents(CANONICAL_LOCKFILE)
        self.assertEqual(len(documents), 2)
        first, second = documents
        self.assertEqual(
            first.entries["lockfileVersion"].value,
            "9.0",
        )
        resolution = first.entries["packages"].entries["left-pad@1.3.0"].entries["resolution"]
        self.assertEqual(resolution.entries["integrity"].value, "sha512-aaa==")
        self.assertEqual(
            resolution.entries["tarball"].value,
            f"https://{CANONICAL}/left-pad/-/left-pad-1.3.0.tgz",
        )
        self.assertEqual(
            second.entries["onlyBuiltDependencies"].items[0].value,
            "esbuild",
        )
        self.assertEqual(
            second.entries["onlyBuiltDependencies"].items[1].value,
            "@napi-rs/wasm-runtime",
        )
        self.assertEqual(
            [item.value for item in second.entries["packages"].entries["right-pad@2.0.0"].entries["os"].items],
            ["linux", "darwin"],
        )

    def test_reader_returns_recorded_tarballs_in_document_order(self):
        self.assertEqual(
            [(path, node.value) for path, node in CHECK.recorded_tarballs(CHECK.parse_documents(CANONICAL_LOCKFILE))],
            [
                (
                    "document 0.packages.left-pad@1.3.0.resolution.tarball",
                    f"https://{CANONICAL}/left-pad/-/left-pad-1.3.0.tgz",
                ),
                (
                    "document 1.packages.right-pad@2.0.0.resolution.tarball",
                    f"https://{CANONICAL}/right-pad/-/right-pad-2.0.0.tgz",
                ),
            ],
        )

    def test_reader_accepts_a_lockfile_that_records_no_tarball_url(self):
        documents = CHECK.load_lockfile(self.write_lockfile(UNPROVEN_LOCKFILE))
        self.assertGreaterEqual(len(documents), 2)
        self.assertEqual(documents[0].entries["lockfileVersion"].value, "9.0")
        self.assertEqual(CHECK.recorded_tarballs(documents), [])


class OracleVisibilityTests(unittest.TestCase):
    def test_the_absence_of_the_differential_oracle_is_reported(self):

        if PYYAML is None:
            self.assertEqual(ABSENCE_REPORT.text, f"{ABSENCE_NOTICE}\n")
        else:
            self.assertNotIn(ABSENCE_NOTICE, ABSENCE_REPORT.text)

    def test_the_require_switch_turns_absence_into_a_failure(self):
        """`-S` hides site-packages, so the switched subprocess runs without PyYAML."""
        result = subprocess.run(
            [sys.executable, "-S", __file__, "DifferentialTests"],
            capture_output=True,
            text=True,
            check=False,
            env={**os.environ, REQUIRE_PYYAML_ENV: "1"},
        )
        self.assertNotEqual(result.returncode, 0, result.stderr)
        self.assertIn(REQUIRE_NOTICE, result.stderr)


@unittest.skipUnless(PYYAML is not None or REQUIRE_PYYAML, SKIP_REASON)
class DifferentialTests(unittest.TestCase):
    def test_reader_and_pyyaml_extract_the_same_entries(self):
        self.assertIsNotNone(
            PYYAML,
            f"{REQUIRE_PYYAML_ENV}=1 {REQUIRE_NOTICE}, and it is not importable",
        )
        fixtures = {
            "canonical": CANONICAL_LOCKFILE,
            "mirror": MIRROR_LOCKFILE,
            "nested": NESTED_LOCKFILE,
        }
        for name, text in fixtures.items():
            with self.subTest(fixture=name):
                entries = [(path, node.value) for path, node in CHECK.recorded_tarballs(CHECK.parse_documents(text))]
                self.assertEqual(entries, pyyaml_tarballs(text))
                self.assertGreater(len(entries), 0, f"the {name} fixture must exercise at least one tarball URL")


class RegistryResolutionTests(LockfileTestCase):
    def test_the_explicit_flag_wins_over_the_workspace_file(self):
        root = self.repository_root(workspace=workspace_routes(MIRROR_REGISTRY))
        self.assert_resolution(
            CHECK.resolve_install_registries(CANONICAL_REGISTRY, root), ("registry", CANONICAL_REGISTRY, FLAG_SOURCE)
        )

    def test_a_blank_explicit_flag_is_read_as_given(self):
        root = self.repository_root(workspace=workspace_routes(MIRROR_REGISTRY))
        self.assert_resolution(CHECK.resolve_install_registries("", root), ("registry", "", FLAG_SOURCE))

    def test_the_workspace_file_supplies_every_route_and_names_its_path(self):
        root = self.repository_root(workspace=f"# comment\npackages:\n  - \".\"\nregistry: {MIRROR_REGISTRY}\n")
        self.assert_resolution(CHECK.resolve_install_registries(None, root), ("registry", MIRROR_REGISTRY, root / WORKSPACE))

    def test_the_workspace_scoped_routes_are_read_in_document_order(self):
        root = self.repository_root(
            workspace=workspace_routes(MIRROR_REGISTRY, CANONICAL_REGISTRY) + f"  '@other': {PATH_REGISTRY}\n"
        )
        self.assert_resolution(
            CHECK.resolve_install_registries(None, root),
            ("registry", MIRROR_REGISTRY, root / WORKSPACE),
            (RADIX_ROUTE, CANONICAL_REGISTRY, root / WORKSPACE),
            (OTHER_ROUTE, PATH_REGISTRY, root / WORKSPACE),
        )

    def test_a_repository_npmrc_scope_fills_only_its_missing_workspace_route(self):
        for case, npmrc, scope in (
            ("L", f"{RADIX_ROUTE}={CANONICAL_REGISTRY}\n", CANONICAL_REGISTRY),
            ("conflicting-default-and-mirror-scope", f"registry={MIRROR_REGISTRY}\n{RADIX_ROUTE}={MIRROR_REGISTRY}\n", MIRROR_REGISTRY),
        ):
            with self.subTest(case=case):
                root = self.repository_root(workspace=workspace_routes(CANONICAL_REGISTRY), npmrc=npmrc)
                resolution = CHECK.resolve_install_registries(None, root)
                refusals = []
                if case != "L":
                    refusals.append(conflict_reason(root, "registry", CANONICAL_REGISTRY, MIRROR_REGISTRY))
                self.assert_resolution(
                    resolution, ("registry", CANONICAL_REGISTRY, root / WORKSPACE), (RADIX_ROUTE, scope, root / NPMRC),
                    refusals=refusals,
                )
                expected = refusals + ([f"{RADIX_ROUTE}={MIRROR_REGISTRY} is not {CANONICAL}"] if case != "L" else [])
                self.assertCountEqual(CHECK._install_registry_refusals(resolution), expected)

    def test_a_route_duplicated_in_the_workspace_file_fails_closed(self):
        root = self.repository_root(workspace=f"registry: {MIRROR_REGISTRY}\nregistry: {CANONICAL_REGISTRY}\n")
        with self.assertRaises(CHECK.UnusableConfiguration) as refused:
            CHECK.resolve_install_registries(None, root)
        self.assertIn("repeats inside one mapping", str(refused.exception))

    def test_an_unreadable_workspace_file_is_refused(self):
        root = self.repository_root()
        (root / "pnpm-workspace.yaml").mkdir()
        with self.assertRaises(CHECK.UnusableConfiguration) as refused:
            CHECK.resolve_install_registries(None, root)
        self.assertIn("cannot read", str(refused.exception))
        self.assertIn(str(root / WORKSPACE), str(refused.exception))

    def test_an_unreadable_repository_npmrc_is_refused(self):
        root = self.repository_root(workspace=f"registry: {CANONICAL_REGISTRY}\n")
        (root / ".npmrc").mkdir()
        with self.assertRaises(CHECK.UnusableConfiguration) as refused:
            CHECK.resolve_install_registries(None, root)
        self.assertIn("cannot read", str(refused.exception))
        self.assertIn(str(root / NPMRC), str(refused.exception))

    def test_an_unusable_workspace_file_is_refused(self):
        for workspace, reason in (
            ("registry: &anchor\n", "outside the parseable subset"),
            ("- packages\n", "is not a mapping"),
        ):
            with self.subTest(workspace=workspace):
                root = self.repository_root(workspace=workspace)
                with self.assertRaises(CHECK.UnusableConfiguration) as refused:
                    CHECK.resolve_install_registries(None, root)
                self.assertIn(reason, str(refused.exception))

    def test_no_declaration_is_no_input_and_names_the_built_in_default_as_context_only(self):
        for workspace in (None, SILENT_WORKSPACE):
            with self.subTest(workspace=workspace):
                root = self.repository_root(workspace=workspace)
                resolution = CHECK.resolve_install_registries(None, root)
                self.assert_resolution(resolution, default_declared=False)
                self.assertEqual(resolution.empty_report, no_declaration_report(root))
        with self.subTest(workspace="registry:\n"):
            root = self.repository_root(workspace="registry:\n")
            resolution = CHECK.resolve_install_registries(None, root)
            reason = "pnpm-workspace.yaml declares the registry route without a usable value"
            self.assert_resolution(resolution, refusals=(reason,))
            self.assertEqual(resolution.empty_report, unusable_workspace_report(root))
            self.assertEqual(CHECK._install_registry_refusals(resolution), [reason])

    def test_install_registry_refusals_cover_a_missing_default_route_and_a_non_canonical_route(self):
        for workspace, expected in (
            (None, [NO_DEFAULT]),
            (workspace_routes(CANONICAL_REGISTRY), []),
            (workspace_routes(CANONICAL_REGISTRY, MIRROR_REGISTRY), [f"{RADIX_ROUTE}={MIRROR_REGISTRY} is not {CANONICAL}"]),
        ):
            with self.subTest(workspace=workspace):
                resolution = CHECK.resolve_install_registries(None, self.repository_root(workspace=workspace))
                self.assertEqual(CHECK._install_registry_refusals(resolution), expected)
        canonical = CHECK.resolve_install_registries(CANONICAL_REGISTRY, self.repository_root())
        canonical.refusals.append("declared refusal")
        self.assertEqual(CHECK._install_registry_refusals(canonical), ["declared refusal"])

    def test_canonicality_requires_https_the_canonical_host_and_no_port(self):
        for value in (CANONICAL_REGISTRY, PATH_REGISTRY):
            with self.subTest(value=value):
                self.assertTrue(CHECK.is_canonical_registry(value))
        for value in (f"http://{CANONICAL}/", f"https://{CANONICAL}:8443/", MIRROR_REGISTRY, CANONICAL, "", BAD_PORT_REGISTRY):
            with self.subTest(value=value):
                self.assertFalse(CHECK.is_canonical_registry(value))


class ImageInstallTests(LockfileTestCase):
    def assert_shipped_workspace_default(self, shipped):
        text = shipped.read_text(encoding="utf-8")
        self.assertIn(f"registry: {CANONICAL_REGISTRY}", text)
        declarations = CHECK._workspace_routes(text, shipped)
        self.assertEqual((declarations.routes, declarations.refusals), ({"registry": CANONICAL_REGISTRY}, []))

    def test_the_shipped_workspace_file_declares_the_canonical_registry_for_the_default_invocation(self):
        root = CHECK.REPOSITORY_ROOT
        shipped = root / WORKSPACE
        self.assert_shipped_workspace_default(shipped)
        self.assertIn(f"registry={CANONICAL_REGISTRY}", (root / NPMRC).read_text(encoding="utf-8").splitlines())
        self.assert_resolution(CHECK.resolve_install_registries(None, root), ("registry", CANONICAL_REGISTRY, shipped))
        path = self.write_lockfile(UNPROVEN_LOCKFILE)
        result = citest.run_gate(SCRIPT, "--lockfile", str(path))
        self.assert_pass(result, path, ("registry", CANONICAL_REGISTRY, shipped))

    def test_the_image_copies_both_registry_declarations_before_install(self):
        root = CHECK.REPOSITORY_ROOT
        directive = (root / "docker" / "control.Dockerfile").read_text(encoding="utf-8").splitlines()
        workdir = next(n for n, line in enumerate(directive) if line.strip() == "WORKDIR /workspace")
        copies = [
            n
            for n, line in enumerate(directive)
            if (tokens := line.split()) and tokens[0] == "COPY" and tokens[-1] == "./"
            and WORKSPACE in tokens[1:-1] and NPMRC in tokens[1:-1]
        ]
        install = next(n for n, line in enumerate(directive) if line.strip() == "RUN pnpm install --frozen-lockfile")
        self.assertEqual(len(copies), 1, directive)
        self.assertLess(workdir, copies[0])
        self.assertLess(copies[0], install)
        self.assert_shipped_workspace_default(root / WORKSPACE)


class RepositoryIndependenceTests(unittest.TestCase):
    def test_the_suite_reads_no_repository_lockfile(self):
        name = pathlib.Path(__file__).name
        with tempfile.TemporaryDirectory() as directory:
            ci = pathlib.Path(directory, "scripts", "ci")
            ci.mkdir(parents=True)
            for sibling in ("check-lockfile-registry.py", "citest.py", name):
                shutil.copy2(pathlib.Path(__file__).with_name(sibling), ci / sibling)
            # The shipped registry declaration travels with the copy, so only the lockfile is poison.
            root = pathlib.Path(__file__).parents[2]
            for shipped in (".npmrc", "pnpm-workspace.yaml"):
                shutil.copy2(root / shipped, pathlib.Path(directory, shipped))
            (pathlib.Path(directory) / "docker").mkdir()
            shutil.copy2(root / "docker" / "control.Dockerfile", pathlib.Path(directory, "docker", "control.Dockerfile"))
            # A repository lockfile no test may read: outside the parseable subset, so any read refuses.
            pathlib.Path(directory, "pnpm-lock.yaml").write_text("packages: &poison\n", encoding="utf-8")
            result = subprocess.run(
                [sys.executable, str(ci / name), "CheckTests", "ReaderTests", "DifferentialTests",
                 "RegistryResolutionTests", "ImageInstallTests"],
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)


if __name__ == "__main__":
    unittest.main()
