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
import io
import os
import pathlib
import shutil
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

import citest

SCRIPT = pathlib.Path(__file__).with_name("check-lockfile-registry.py")
CHECK = citest.load_gate(SCRIPT, "check_lockfile_registry")

CANONICAL = "registry.npmjs.org"
MIRROR = "ms-feed.pkgs.example"
CANONICAL_REGISTRY = f"https://{CANONICAL}/"
MIRROR_REGISTRY = f"https://{MIRROR}/"

# The testimony boundary an independent review requires the gate to print verbatim whenever the
# lockfile records no tarball URL. Held here as this suite's own literal, not read from the gate.
TESTIMONY = (
    "When the lockfile records no tarball URLs, the gate cannot bind any individual package to a tarball URL. "
    "It reports the effective install registry only; it does not establish which registry generated the lockfile, "
    "verify integrity, or attest to what bytes were fetched."
)

SHIPPED_NPMRC = f"registry={CANONICAL_REGISTRY}\n"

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
        root = pathlib.Path(tempfile.mkdtemp())
        self.addCleanup(shutil.rmtree, root, ignore_errors=True)
        if workspace is not None:
            (root / "pnpm-workspace.yaml").write_text(workspace, encoding="utf-8")
        if npmrc is not None:
            (root / ".npmrc").write_text(npmrc, encoding="utf-8")
        return root

    def run_in_process(self, arguments):
        out, err = io.StringIO(), io.StringIO()
        with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
            code = CHECK.main(arguments)
        return code, out.getvalue(), err.getvalue()


class CheckTests(LockfileTestCase):
    def assert_failed_closed(self, result, reason):
        self.assertEqual(result.returncode, 2, result.stderr)
        self.assertIn("cannot verify lockfile registry provenance", result.stderr)
        self.assertIn(reason, result.stderr)
        self.assertEqual(result.stdout, "")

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
        self.assertEqual(result.returncode, 1, result.stdout)
        self.assertEqual(result.stdout, "")
        self.assertIn(f"2 of 3 recorded tarball URL(s) in {path} are not on {CANONICAL}", result.stderr)
        self.assertIn("document 1.packages.right-pad@2.0.0.resolution.tarball", result.stderr)
        self.assertIn(f"https://{MIRROR}/right-pad/-/right-pad-2.0.0.tgz", result.stderr)
        self.assertIn("document 1.packages.@scope/pkg@3.1.0.resolution.tarball", result.stderr)
        self.assertIn(f"https://{MIRROR}/@scope/pkg/-/pkg-3.1.0.tgz", result.stderr)
        self.assertNotIn(f"https://{CANONICAL}/left-pad/-/left-pad-1.3.0.tgz", result.stderr)
        self.assertIn(f"install registry: registry={CANONICAL_REGISTRY} (from flag: --registry)", result.stderr)

    def test_missing_lockfile_fails_closed(self):
        missing = pathlib.Path(tempfile.gettempdir(), "absent-pnpm-lock.yaml")
        missing.unlink(missing_ok=True)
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
        self.assert_failed_closed(result, "records no tarball URL")
        self.assertIn("its install registry is not established as canonical", result.stderr)
        self.assertIn(f"registry={MIRROR_REGISTRY} is not {CANONICAL}", result.stderr)
        self.assertIn(TESTIMONY, result.stderr)
        self.assertIn(f"install registry: registry={MIRROR_REGISTRY} (from flag: --registry)", result.stderr)

    def test_a_canonical_registry_with_a_port_fails_closed_for_a_lockfile_without_any_tarball_entry(self):
        path = self.write_lockfile(UNPROVEN_LOCKFILE)
        result = citest.run_gate(SCRIPT, "--lockfile", str(path), "--registry", f"https://{CANONICAL}:8443/")
        self.assert_failed_closed(result, "records no tarball URL")
        self.assertIn(f"registry=https://{CANONICAL}:8443/ is not {CANONICAL}", result.stderr)
        self.assertIn(f"install registry: registry=https://{CANONICAL}:8443/ (from flag: --registry)", result.stderr)

    def test_a_blank_registry_fails_closed_for_a_lockfile_without_any_tarball_entry(self):
        path = self.write_lockfile(UNPROVEN_LOCKFILE)
        result = citest.run_gate(SCRIPT, "--lockfile", str(path), "--registry", "")
        self.assert_failed_closed(result, "records no tarball URL")
        self.assertIn("install registry: registry= (from flag: --registry)", result.stderr)

    def test_a_workspace_registry_mirror_fails_closed_for_a_lockfile_without_any_tarball_entry(self):
        path = self.write_lockfile(UNPROVEN_LOCKFILE)
        root = self.repository_root(workspace=f"registry: {MIRROR_REGISTRY}\n")
        with mock.patch.object(CHECK, "REPOSITORY_ROOT", root):
            code, out, err = self.run_in_process(["--lockfile", str(path)])
        self.assertEqual(code, 2, err)
        self.assertEqual(out, "")
        self.assertIn("cannot verify lockfile registry provenance", err)
        self.assertIn("records no tarball URL", err)
        self.assertIn(f"  registry={MIRROR_REGISTRY} is not {CANONICAL}", err)
        self.assertIn(TESTIMONY, err)
        self.assertIn(
            f"install registry: registry={MIRROR_REGISTRY} (from repo pnpm-workspace.yaml: "
            f"{root / 'pnpm-workspace.yaml'})",
            err,
        )

    def test_a_workspace_canonical_registry_is_an_accepted_input_of_the_unproven_row(self):
        path = self.write_lockfile(UNPROVEN_LOCKFILE)
        root = self.repository_root(workspace=f"registry: {CANONICAL_REGISTRY}\n")
        with mock.patch.object(CHECK, "REPOSITORY_ROOT", root):
            code, out, err = self.run_in_process(["--lockfile", str(path)])
        self.assertEqual(code, 0, err)
        self.assertEqual(err, "")
        self.assertIn("its registry provenance is unproven by URL", out)
        self.assertIn(TESTIMONY, out)
        self.assertIn(
            f"install registry: registry={CANONICAL_REGISTRY} (from repo pnpm-workspace.yaml: "
            f"{root / 'pnpm-workspace.yaml'})",
            out,
        )

    def test_a_registry_route_for_a_scope_the_lockfile_uses_fails_closed_when_it_is_not_canonical(self):
        path = self.write_lockfile(UNPROVEN_LOCKFILE)
        root = self.repository_root(
            workspace=f"registry: {CANONICAL_REGISTRY}\nregistries:\n  '@radix-ui': {MIRROR_REGISTRY}\n"
        )
        with mock.patch.object(CHECK, "REPOSITORY_ROOT", root):
            code, out, err = self.run_in_process(["--lockfile", str(path)])
        self.assertEqual(code, 2, err)
        self.assertEqual(out, "")
        self.assertIn("@radix-ui/react-dialog@1.0.0", UNPROVEN_LOCKFILE)
        self.assertIn(f"  @radix-ui:registry={MIRROR_REGISTRY} is not {CANONICAL}", err)
        self.assertNotIn(f"registry={CANONICAL_REGISTRY} is not", err)
        self.assertIn(TESTIMONY, err)

    def test_a_canonical_scope_route_passes_the_unproven_row(self):
        path = self.write_lockfile(UNPROVEN_LOCKFILE)
        root = self.repository_root(
            workspace=f"registry: {CANONICAL_REGISTRY}\nregistries:\n  '@radix-ui': {CANONICAL_REGISTRY}\n"
        )
        with mock.patch.object(CHECK, "REPOSITORY_ROOT", root):
            code, out, err = self.run_in_process(["--lockfile", str(path)])
        self.assertEqual(code, 0, err)
        self.assertEqual(err, "")
        self.assertIn(f"install registry: registry={CANONICAL_REGISTRY} (from repo pnpm-workspace.yaml:", out)
        self.assertIn(f"install registry: @radix-ui:registry={CANONICAL_REGISTRY} (from repo pnpm-workspace.yaml:", out)
        self.assertIn(TESTIMONY, out)

    def test_a_scope_route_without_a_registry_route_fails_closed_for_a_lockfile_without_any_tarball_entry(self):
        path = self.write_lockfile(UNPROVEN_LOCKFILE)
        root = self.repository_root(workspace=f"registries:\n  '@radix-ui': {CANONICAL_REGISTRY}\n")
        with mock.patch.object(CHECK, "REPOSITORY_ROOT", root):
            code, out, err = self.run_in_process(["--lockfile", str(path)])
        self.assertEqual(code, 2, err)
        self.assertEqual(out, "")
        self.assertIn("no registry route is declared by --registry or the install root's pnpm-workspace.yaml", err)
        self.assertIn(TESTIMONY, err)

    def test_a_workspace_declaration_without_a_usable_value_fails_closed(self):
        path = self.write_lockfile(UNPROVEN_LOCKFILE)
        cases = (
            ("registry:\n", "pnpm-workspace.yaml declares the registry route without a usable value"),
            ("registry: {a: b}\n", "pnpm-workspace.yaml declares the registry route without a usable value"),
            ("registry: nope\nregistries:\n  - '@radix-ui'\n", "pnpm-workspace.yaml registries is not a mapping"),
            ("registry: nope\nregistries:\n  '@radix-ui': ''\n", "pnpm-workspace.yaml registries.@radix-ui declares no usable registry"),
        )
        for workspace, reason in cases:
            with self.subTest(workspace=workspace):
                root = self.repository_root(workspace=workspace)
                with mock.patch.object(CHECK, "REPOSITORY_ROOT", root):
                    code, out, err = self.run_in_process(["--lockfile", str(path)])
                self.assertEqual(code, 2, err)
                self.assertEqual(out, "")
                self.assertIn(reason, err)
                self.assertIn(TESTIMONY, err)

    def test_an_unparseable_workspace_declaration_fails_closed(self):
        path = self.write_lockfile(UNPROVEN_LOCKFILE)
        root = self.repository_root(workspace="registry: &anchor\n")
        with mock.patch.object(CHECK, "REPOSITORY_ROOT", root):
            code, out, err = self.run_in_process(["--lockfile", str(path)])
        self.assertEqual(code, 2, err)
        self.assertEqual(out, "")
        self.assertIn("pnpm-workspace.yaml is outside the parseable subset", err)

    def test_a_repository_npmrc_mirror_cannot_help_a_zero_url_lockfile(self):
        path = self.write_lockfile(UNPROVEN_LOCKFILE)
        root = self.repository_root(
            workspace=f"registry: {CANONICAL_REGISTRY}\n", npmrc=f"registry={MIRROR_REGISTRY}\n"
        )
        with mock.patch.object(CHECK, "REPOSITORY_ROOT", root):
            code, out, err = self.run_in_process(["--lockfile", str(path)])
        self.assertEqual(code, 2, err)
        self.assertEqual(out, "")
        self.assertIn(f"  .npmrc: registry={MIRROR_REGISTRY} is not {CANONICAL}", err)
        self.assertIn(TESTIMONY, err)

    def test_a_repository_npmrc_alone_cannot_declare_the_install_registry(self):
        path = self.write_lockfile(UNPROVEN_LOCKFILE)
        root = self.repository_root(npmrc=f"registry={CANONICAL_REGISTRY}\n")
        with mock.patch.object(CHECK, "REPOSITORY_ROOT", root):
            code, out, err = self.run_in_process(["--lockfile", str(path)])
        self.assertEqual(code, 2, err)
        self.assertEqual(out, "")
        self.assertIn("no registry route is declared by --registry or the install root's pnpm-workspace.yaml", err)
        self.assertIn(f"pnpm-workspace.yaml absent at {root}", err)
        self.assertIn(TESTIMONY, err)

    def test_a_registry_credential_or_named_route_in_a_repository_npmrc_fails_closed(self):
        path = self.write_lockfile(UNPROVEN_LOCKFILE)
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
                root = self.repository_root(
                    workspace=f"registry: {CANONICAL_REGISTRY}\n", npmrc=f"{line}\n"
                )
                with mock.patch.object(CHECK, "REPOSITORY_ROOT", root):
                    code, out, err = self.run_in_process(["--lockfile", str(path)])
                self.assertEqual(code, 2, err)
                self.assertEqual(out, "")
                self.assertIn(expected, err)
                self.assertIn(TESTIMONY, err)

    def test_an_empty_workspace_file_fails_closed(self):
        path = self.write_lockfile(UNPROVEN_LOCKFILE)
        for workspace in ("", "# only comments\n"):
            with self.subTest(workspace=workspace):
                root = self.repository_root(workspace=workspace)
                with mock.patch.object(CHECK, "REPOSITORY_ROOT", root):
                    code, out, err = self.run_in_process(["--lockfile", str(path)])
                self.assertEqual(code, 2, err)
                self.assertEqual(out, "")
                self.assertIn("pnpm-workspace.yaml is outside the parseable subset", err)

    def test_an_install_root_without_a_workspace_file_fails_closed_for_a_lockfile_without_any_tarball_entry(self):
        path = self.write_lockfile(UNPROVEN_LOCKFILE)
        root = self.repository_root()
        with mock.patch.object(CHECK, "REPOSITORY_ROOT", root):
            code, out, err = self.run_in_process(["--lockfile", str(path)])
        self.assertEqual(code, 2, err)
        self.assertEqual(out, "")
        self.assertIn("no registry route is declared by --registry or the install root's pnpm-workspace.yaml", err)
        self.assertIn(TESTIMONY, err)
        self.assertIn(
            f"install registry: none declared (from no declaration: pnpm-workspace.yaml absent at {root}; not an input: "
            f"{CANONICAL_REGISTRY})",
            err,
        )

    def test_an_install_root_without_a_workspace_file_leaves_a_recorded_url_lockfile_green(self):
        path = self.write_lockfile(CANONICAL_LOCKFILE)
        root = self.repository_root()
        with mock.patch.object(CHECK, "REPOSITORY_ROOT", root):
            code, out, err = self.run_in_process(["--lockfile", str(path)])
        self.assertEqual(code, 0, err)
        self.assertEqual(err, "")
        self.assertIn(f"verified every recorded tarball URL in {path} sits on {CANONICAL}: 2 entries checked", out)
        self.assertIn("install registry: none declared (from no declaration: pnpm-workspace.yaml absent at", out)
        self.assertNotIn(TESTIMONY, out)

    def test_an_unreadable_workspace_file_fails_closed_for_any_lockfile(self):
        root = self.repository_root()
        (root / "pnpm-workspace.yaml").mkdir()
        for name, text in (("canonical", CANONICAL_LOCKFILE), ("unproven", UNPROVEN_LOCKFILE)):
            with self.subTest(lockfile=name):
                path = self.write_lockfile(text)
                with mock.patch.object(CHECK, "REPOSITORY_ROOT", root):
                    code, out, err = self.run_in_process(["--lockfile", str(path)])
                self.assertEqual(code, 2, err)
                self.assertEqual(out, "")
                self.assertIn("cannot read", err)

    def test_an_unreadable_repository_npmrc_fails_closed_for_any_lockfile(self):
        root = self.repository_root()
        (root / ".npmrc").mkdir()
        for name, text in (("canonical", CANONICAL_LOCKFILE), ("unproven", UNPROVEN_LOCKFILE)):
            with self.subTest(lockfile=name):
                path = self.write_lockfile(text)
                with mock.patch.object(CHECK, "REPOSITORY_ROOT", root):
                    code, out, err = self.run_in_process(["--lockfile", str(path)])
                self.assertEqual(code, 2, err)
                self.assertEqual(out, "")
                self.assertIn("cannot read", err)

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
        self.assertEqual(result.returncode, 1, result.stdout)
        self.assertIn("is not https", result.stderr)

    def test_tarball_on_the_canonical_host_with_another_port_fails(self):
        path = self.write_lockfile(
            "lockfileVersion: '9.0'\n\npackages:\n\n  left-pad@1.3.0:\n"
            f"    resolution: {{tarball: https://{CANONICAL}:8443/left-pad/-/left-pad-1.3.0.tgz}}\n"
        )
        result = citest.run_gate(SCRIPT, "--lockfile", str(path))
        self.assertEqual(result.returncode, 1, result.stdout)
        self.assertIn(f"{CANONICAL}:8443", result.stderr)

    def test_tarball_without_a_host_fails(self):
        path = self.write_lockfile(
            "lockfileVersion: '9.0'\n\npackages:\n\n  left-pad@1.3.0:\n"
            "    resolution: {tarball: https:///left-pad-1.3.0.tgz}\n"
        )
        result = citest.run_gate(SCRIPT, "--lockfile", str(path))
        self.assertEqual(result.returncode, 1, result.stdout)
        self.assertIn("<none>", result.stderr)

    def test_tarball_that_is_a_collection_fails(self):
        path = self.write_lockfile(
            "lockfileVersion: '9.0'\n\npackages:\n\n  left-pad@1.3.0:\n"
            "    resolution: {tarball: {integrity: sha512-aaa==}}\n"
        )
        result = citest.run_gate(SCRIPT, "--lockfile", str(path))
        self.assertEqual(result.returncode, 1, result.stdout)
        self.assertIn("is a collection, not a URL", result.stderr)

    def test_empty_tarball_fails(self):
        path = self.write_lockfile(
            "lockfileVersion: '9.0'\n\npackages:\n\n  left-pad@1.3.0:\n    resolution: {tarball: ''}\n"
        )
        result = citest.run_gate(SCRIPT, "--lockfile", str(path))
        self.assertEqual(result.returncode, 1, result.stdout)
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
        root = self.repository_root(workspace=f"registry: {MIRROR_REGISTRY}\n")
        self.assertEqual(
            CHECK.resolve_install_registries(CANONICAL_REGISTRY, root),
            ([("registry", CANONICAL_REGISTRY)], "flag: --registry", []),
        )

    def test_a_blank_explicit_flag_is_read_as_given(self):
        root = self.repository_root(workspace=f"registry: {MIRROR_REGISTRY}\n")
        self.assertEqual(CHECK.resolve_install_registries("", root), ([("registry", "")], "flag: --registry", []))

    def test_the_workspace_file_supplies_every_route_and_names_its_path(self):
        root = self.repository_root(workspace=f"# comment\npackages:\n  - \".\"\nregistry: {MIRROR_REGISTRY}\n")
        self.assertEqual(
            CHECK.resolve_install_registries(None, root),
            ([("registry", MIRROR_REGISTRY)], f"repo pnpm-workspace.yaml: {root / 'pnpm-workspace.yaml'}", []),
        )

    def test_the_workspace_scoped_routes_are_read_in_document_order(self):
        root = self.repository_root(
            workspace=f"registry: {MIRROR_REGISTRY}\nregistries:\n  '@radix-ui': {CANONICAL_REGISTRY}\n"
        )
        self.assertEqual(
            CHECK.resolve_install_registries(None, root),
            (
                [("registry", MIRROR_REGISTRY), ("@radix-ui:registry", CANONICAL_REGISTRY)],
                f"repo pnpm-workspace.yaml: {root / 'pnpm-workspace.yaml'}",
                [],
            ),
        )

    def test_a_repository_npmrc_route_only_ever_refuses(self):
        root = self.repository_root(
            workspace=f"registry: {CANONICAL_REGISTRY}\n",
            npmrc=f"registry={MIRROR_REGISTRY}\n@radix-ui:registry={MIRROR_REGISTRY}\n",
        )
        self.assertEqual(
            CHECK.resolve_install_registries(None, root),
            (
                [("registry", CANONICAL_REGISTRY)],
                f"repo pnpm-workspace.yaml: {root / 'pnpm-workspace.yaml'}",
                [
                    f".npmrc: registry={MIRROR_REGISTRY} is not {CANONICAL}",
                    f".npmrc: @radix-ui:registry={MIRROR_REGISTRY} is not {CANONICAL}",
                ],
            ),
        )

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

    def test_an_unreadable_repository_npmrc_is_refused(self):
        root = self.repository_root(workspace=f"registry: {CANONICAL_REGISTRY}\n")
        (root / ".npmrc").mkdir()
        with self.assertRaises(CHECK.UnusableConfiguration) as refused:
            CHECK.resolve_install_registries(None, root)
        self.assertIn("cannot read", str(refused.exception))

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
        cases = (
            (None, []),
            ("packages:\n  - \".\"\n", []),
            ("registry:\n", ["pnpm-workspace.yaml declares the registry route without a usable value"]),
        )
        for workspace, expected in cases:
            with self.subTest(workspace=workspace):
                routes, source, refusals = CHECK.resolve_install_registries(None, self.repository_root(workspace))
                self.assertEqual(routes, [])
                self.assertIn("no declaration", source)
                self.assertIn(f"not an input: {CANONICAL_REGISTRY}", source)
                self.assertEqual(refusals, expected)

    def test_install_registry_refusals_cover_a_missing_default_route_and_a_non_canonical_route(self):
        self.assertEqual(
            CHECK._install_registry_refusals([], []),
            ["no registry route is declared by --registry or the install root's pnpm-workspace.yaml"],
        )
        self.assertEqual(CHECK._install_registry_refusals([("registry", CANONICAL_REGISTRY)], []), [])
        self.assertEqual(
            CHECK._install_registry_refusals([("registry", CANONICAL_REGISTRY), ("@radix-ui:registry", MIRROR_REGISTRY)], []),
            [f"@radix-ui:registry={MIRROR_REGISTRY} is not {CANONICAL}"],
        )
        self.assertEqual(
            CHECK._install_registry_refusals([("registry", CANONICAL_REGISTRY)], ["declared refusal"]),
            ["declared refusal"],
        )

    def test_canonicality_requires_https_the_canonical_host_and_no_port(self):
        self.assertTrue(CHECK.is_canonical_registry(CANONICAL_REGISTRY))
        self.assertTrue(CHECK.is_canonical_registry(f"https://{CANONICAL}/npm/"))
        self.assertFalse(CHECK.is_canonical_registry(f"http://{CANONICAL}/"))
        self.assertFalse(CHECK.is_canonical_registry(f"https://{CANONICAL}:8443/"))
        self.assertFalse(CHECK.is_canonical_registry(MIRROR_REGISTRY))
        self.assertFalse(CHECK.is_canonical_registry(CANONICAL))
        self.assertFalse(CHECK.is_canonical_registry(""))


class ImageInstallTests(LockfileTestCase):
    def test_the_shipped_workspace_file_declares_the_canonical_registry_for_the_default_invocation(self):
        shipped = CHECK.REPOSITORY_ROOT / "pnpm-workspace.yaml"
        declared = shipped.read_text(encoding="utf-8")
        self.assertIn(f"registry: {CANONICAL_REGISTRY}", declared)
        self.assertEqual(CHECK._workspace_routes(declared), ([("registry", CANONICAL_REGISTRY)], []), shipped)
        path = self.write_lockfile(UNPROVEN_LOCKFILE)
        result = citest.run_gate(SCRIPT, "--lockfile", str(path))
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stderr, "")
        self.assertIn(f"reconstructible from the install registry registry={CANONICAL_REGISTRY}", result.stdout)
        self.assertIn(TESTIMONY, result.stdout)
        self.assertIn(
            f"install registry: registry={CANONICAL_REGISTRY} (from repo pnpm-workspace.yaml: {shipped})",
            result.stdout,
        )

    def test_the_image_install_reads_the_committed_registry_declaration(self):
        root = CHECK.REPOSITORY_ROOT
        directive = (root / "docker" / "control.Dockerfile").read_text(encoding="utf-8").splitlines()
        workdir = next(n for n, line in enumerate(directive) if line.strip() == "WORKDIR /workspace")
        copies = [
            n
            for n, line in enumerate(directive)
            if line.startswith("COPY ")
            and "pnpm-workspace.yaml" in line.split()
            and ".npmrc" in line.split()
        ]
        install = next(n for n, line in enumerate(directive) if line.strip() == "RUN pnpm install --frozen-lockfile")
        self.assertEqual(len(copies), 1, directive)
        self.assertLess(workdir, copies[0])
        self.assertLess(copies[0], install)
        declaration = (root / "pnpm-workspace.yaml").read_text(encoding="utf-8")
        self.assertEqual(CHECK._workspace_routes(declaration)[0], [("registry", CANONICAL_REGISTRY)])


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
