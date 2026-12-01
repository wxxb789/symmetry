#!/usr/bin/env python3

import json
import pathlib
import subprocess
import sys
import unittest

import citest
from testsupport.gitfixture import FixtureRepo

SCRIPT = pathlib.Path(__file__).with_name("jscpd-changed.py")
ROOT = SCRIPT.resolve().parents[2]
CONFIG = ROOT / ".jscpd.json"
JSCPD_PACKAGE = ROOT / "node_modules" / "jscpd"


def clone_block(prefix: str) -> str:
    return "\n".join(
        f"    {prefix}_{index} = compute_{index}(payload, options) + offset_{index} * {index + 1}"
        for index in range(12)
    )


CLONE = clone_block("value")
FILLER = "\n".join(f"    step_{index} = transform(payload, options, {index})" for index in range(20))
CLEAN = """\
def untouched(payload, options):
    total = 0
    for entry in payload.entries:
        total += entry.weight(options.scale)
    return total
"""
OUTBOX_ACK = """\
	updated, delivered, err := daemon.deliverAppliedInputAcknowledgement(ctx, journal)
	journal = updated
	if err != nil {
		return err
	}
	if delivered {
		updated, err := daemon.deliverPendingEvents(ctx, journal)
		journal = updated
		if err != nil {
			return err
		}
"""


class JscpdChangedTests(FixtureRepo, unittest.TestCase):
    REPOSITORY_PREFIX = "jscpd-changed-"

    def setUp(self) -> None:
        super().setUp()
        self.write(".jscpd.json", CONFIG.read_text(encoding="utf-8"))

    def write_config(self, document: dict) -> None:
        citest.write_json(self.repo / ".jscpd.json", document)

    def gate(self, *arguments: str, env: dict | None = None) -> subprocess.CompletedProcess:
        return citest.run_gate(SCRIPT, "--repo", str(self.repo), *arguments, env=env)

    def base_and_head(self) -> tuple[str, str]:
        return self.git_text("rev-parse", "HEAD~1"), self.git_text("rev-parse", "HEAD")

    def commit_index(self, message: str) -> str:
        self.git("commit", "--quiet", "-m", message)
        return self.git_text("rev-parse", "HEAD")

    def seed_clone_pair(self) -> None:
        self.write("src/source.py", f"def build():\n{CLONE}\n    return value_0\n")
        self.write("src/left.py", "def left():\n    return 1\n")
        self.write("src/clean.py", CLEAN)
        self.commit("base")

    def seed_twin_pair(self) -> None:
        self.write("src/source.py", f"def build():\n{CLONE}\n    return value_0\n")
        self.write("src/twin.py", f"def twin():\n{CLONE}\n    return value_0\n")

    def test_a_changed_file_carrying_a_new_clone_is_refused(self) -> None:
        self.seed_clone_pair()
        self.write("src/left.py", f"def left():\n{CLONE}\n    return value_0\n")
        self.commit("head")
        base, head = self.base_and_head()
        completed = self.gate("--base", base, "--head", head)
        self.assertEqual(completed.returncode, 1, completed.stderr)
        self.assertIn("src/left.py", completed.stderr)
        self.assertIn("src/source.py", completed.stderr)
        self.assertIn("deduplicate", completed.stderr)

    def test_a_clean_changed_file_is_green(self) -> None:
        self.seed_clone_pair()
        self.write("src/clean.py", CLEAN + "\ndef added():\n    return 2\n")
        self.commit("head")
        base, head = self.base_and_head()
        completed = self.gate("--base", base, "--head", head)
        self.assertEqual(completed.returncode, 0, completed.stderr)
        self.assertIn("none new", completed.stdout)

    def test_a_reformat_that_only_rewrites_a_clone_is_tolerated(self) -> None:
        self.seed_twin_pair()
        self.commit("base")
        reflowed = "\n".join(line.strip() for line in CLONE.splitlines())
        self.write("src/source.py", f"def build():\n{reflowed}\n    return value_0\n")
        self.commit("head")
        base, head = self.base_and_head()
        completed = self.gate("--base", base, "--head", head)
        self.assertEqual(completed.returncode, 0, completed.stderr)
        self.assertIn("1 tolerated among the added lines", completed.stdout)

    def test_a_block_moved_inside_its_file_is_tolerated(self) -> None:
        self.seed_twin_pair()
        self.commit("base")
        self.write("src/source.py", f"def build():\n    return 1\n\ndef moved():\n{CLONE}\n    return value_0\n")
        self.commit("head")
        base, head = self.base_and_head()
        completed = self.gate("--base", base, "--head", head)
        self.assertEqual(completed.returncode, 0, completed.stderr)
        self.assertIn("1 tolerated among the added lines", completed.stdout)

    def test_partial_moves_preserve_near_identical_outbox_pairs(self) -> None:
        for variant in ("indentation", "continue"):
            with self.subTest(variant=variant):
                self.create_repository()
                self.write(".jscpd.json", CONFIG.read_text(encoding="utf-8"))
                first = OUTBOX_ACK + ("\t\tcontinue\n" if variant == "continue" else "") + "\t}\n"
                nested = "".join("\t" + line for line in first.splitlines(keepends=True))
                second = OUTBOX_ACK + "\t}\n"
                pair = (
                    "func deliverLive() error {\n\tfor active {\n" + nested + "\t}\n\treturn nil\n}\n\n"
                    "func deliverReplay() error {\n" + second + "\treturn nil\n}\n"
                )
                retained = "package app\n\nfunc keepOutbox() int { return 83 }\n"
                self.write("src/outbox.go", retained + "\n" + pair)
                base = self.commit("base")
                self.write("src/outbox.go", retained)
                self.write("src/outbox_delivery.go", "package app\n\n" + pair)
                head = self.commit("split outbox")
                self.assertEqual(
                    self.git_text("diff", "--name-status", base, head), "M\tsrc/outbox.go\nA\tsrc/outbox_delivery.go"
                )
                completed = self.gate("--base", base, "--head", head)
                self.assertEqual(completed.returncode, 0, completed.stderr)
                self.assertEqual(completed.stderr, "")
                self.assertEqual(
                    completed.stdout,
                    "jscpd-changed: 2 changed file(s), 2 scanned source(s), 1 clone(s) in the corpus, "
                    "0 tolerated among the added lines, none new\n",
                )

    def test_a_new_file_without_deleted_content_is_refused(self) -> None:
        self.write("src/clean.py", CLEAN)
        base = self.commit("base")
        self.write(
            "src/added.py", f"def first():\n{CLONE}\n    return value_0\n\ndef second():\n{CLONE}\n    return value_0\n"
        )
        head = self.commit("add two new copies")
        completed = self.gate("--base", base, "--head", head)
        self.assertEqual(completed.returncode, 1, completed.stdout)
        self.assertIn("src/added.py:16-29 (new content), src/added.py:1-14 (new content)", completed.stderr)

    def test_a_partial_move_cannot_pay_for_a_second_copy(self) -> None:
        copied = f"def implementation():\n{CLONE}\n    return value_0\n"
        self.write("src/source.py", CLEAN + "\n" + copied)
        base = self.commit("base")
        self.write("src/source.py", CLEAN)
        self.write("src/added.py", copied + "\n" + copied)
        head = self.commit("move and copy")
        completed = self.gate("--base", base, "--head", head)
        self.assertEqual(completed.returncode, 1, completed.stdout)
        self.assertIn("src/added.py:16-29 (new content), src/added.py:1-14 (new content)", completed.stderr)

    def test_sparse_deletions_do_not_break_up_a_new_clone(self) -> None:
        line = CLONE.splitlines()[5]
        self.write("elsewhere/donor.py", CLEAN + f"\ndef donor_one():\n{line}\n\ndef donor_two():\n{line}\n")
        base = self.commit("two deletion credits for one line only")
        self.write("elsewhere/donor.py", CLEAN)
        self.write(
            "src/added.py", f"def first():\n{CLONE}\n    return value_0\n\ndef second():\n{CLONE}\n    return value_0\n"
        )
        head = self.commit("two new long copies with one common line")
        completed = self.gate("--base", base, "--head", head)
        self.assertEqual(completed.returncode, 1, completed.stdout)
        self.assertIn("src/added.py:16-29 (new content), src/added.py:1-14 (new content)", completed.stderr)

    def test_deleted_text_in_an_unrelated_path_can_cover_new_file_lines(self) -> None:
        transferred = f"def unrelated():\n{CLONE}\n    return value_0\n"
        self.write("src/source.py", f"def first():\n{CLONE}\n    return value_0\n")
        self.write("elsewhere/lifecycle.py", CLEAN + "\n" + transferred)
        base = self.commit("base")
        self.write("src/added.py", transferred)
        without_deletion = self.commit("add another implementation")
        refused = self.gate("--base", base, "--head", without_deletion)
        self.assertEqual(refused.returncode, 1, refused.stdout)
        self.assertIn("src/added.py:1-14 (new content)", refused.stderr)

        self.git("switch", "--quiet", "-c", "with-deletion", base)
        self.write("elsewhere/lifecycle.py", CLEAN)
        self.write("src/added.py", transferred)
        head = self.commit("retire one implementation and add another")
        completed = self.gate("--base", base, "--head", head)
        self.assertEqual(completed.returncode, 0, completed.stderr)
        self.assertEqual(completed.stderr, "")
        self.assertEqual(
            completed.stdout,
            "jscpd-changed: 2 changed file(s), 3 scanned source(s), 1 clone(s) in the corpus, "
            "0 tolerated among the added lines, none new\n",
        )

    def test_scattered_line_credits_still_cover_a_full_new_copy(self) -> None:
        # Pinned known limit, not desired behaviour: credit is per line, order-free and global, so
        # deletions that never formed a block can fully cover a newly created copy of an untouched
        # file. The independent binding review of the partial-move fix measured exactly this shape
        # (`scattered_donor_full`: base refused, head tolerates) and asked for it to be pinned here
        # with the reason named, so that a future tightening is a deliberate decision: if this test
        # starts failing with a refused run, the credit rule was tightened and the test must be
        # updated in the same change.
        transferred = f"def copy():\n{CLONE}\n    return value_0\n"
        transferred_lines = transferred.splitlines()
        scattered = {
            "donor_one": range(0, len(transferred_lines), 2),
            "donor_two": range(1, len(transferred_lines), 2),
        }
        self.write("src/source.py", f"def first():\n{CLONE}\n    return value_0\n")
        for name, indices in scattered.items():
            body = "\n".join(
                f"    marker_{name}_{index} = {index}\n{transferred_lines[index]}"
                for index in indices
            )
            self.write(f"elsewhere/{name}.py", f"def {name}():\n{body}\n    return 0\n")
        base = self.commit("base")

        self.write("src/added.py", transferred)
        control = self.commit("add the copy while the donors keep their lines")
        refused = self.gate("--base", base, "--head", control)
        self.assertEqual(refused.returncode, 1, refused.stdout)
        self.assertIn("src/added.py:1-14 (new content)", refused.stderr)

        self.git("switch", "--quiet", "-c", "scattered", base)
        for name, indices in scattered.items():
            body = "\n".join(f"    marker_{name}_{index} = {index}" for index in indices)
            self.write(f"elsewhere/{name}.py", f"def {name}():\n{body}\n    return 0\n")
        self.write("src/added.py", transferred)
        head = self.commit("scatter the donor lines and add a full copy")

        completed = self.gate("--base", base, "--head", head)

        self.assertEqual(completed.returncode, 0, completed.stderr)
        self.assertEqual(completed.stderr, "")
        self.assertRegex(completed.stdout, r"[1-9]\d* clone\(s\) in the corpus")
        self.assertIn("0 tolerated among the added lines, none new", completed.stdout)

    def test_a_range_cannot_borrow_deleted_lines_from_an_earlier_commit(self) -> None:
        transferred = f"def later():\n{CLONE}\n    return value_0\n"
        self.write("src/source.py", f"def first():\n{CLONE}\n    return value_0\n")
        self.write("elsewhere/lifecycle.py", CLEAN + "\n" + transferred)
        base = self.commit("base")
        self.write("elsewhere/lifecycle.py", CLEAN)
        self.commit("retire one implementation")
        self.write("src/added.py", transferred)
        head = self.commit("write a copy in a later commit")
        completed = self.gate("--base", base, "--head", head)
        self.assertEqual(completed.returncode, 1, completed.stdout)
        self.assertIn("src/added.py:1-14 (new content)", completed.stderr)

    def test_a_whole_file_deletion_cannot_fund_a_partial_move(self) -> None:
        transferred = f"def replacement():\n{CLONE}\n    return value_0\n"
        self.write("src/source.py", f"def first():\n{CLONE}\n    return value_0\n")
        self.write("elsewhere/retired.py", FILLER * 8 + "\n" + transferred)
        base = self.commit("base")
        self.git("rm", "--quiet", "elsewhere/retired.py")
        self.write("src/added.py", transferred)
        head = self.commit("retire an entire file and add a copy elsewhere")
        self.assertEqual(
            self.git_text("diff", "--name-status", base, head), "D\telsewhere/retired.py\nA\tsrc/added.py"
        )
        completed = self.gate("--base", base, "--head", head)
        self.assertEqual(completed.returncode, 1, completed.stdout)
        self.assertIn("src/added.py:1-14 (new content)", completed.stderr)

    def test_blank_lines_inside_a_cloned_block_are_not_new_content(self) -> None:
        self.seed_twin_pair()
        self.commit("base")
        self.write("src/source.py", f"def build():\n{CLONE}\n" + "\n" * 12 + "    return value_0\n")
        self.commit("head")
        base, head = self.base_and_head()
        completed = self.gate("--base", base, "--head", head)
        self.assertEqual(completed.returncode, 0, completed.stderr)
        self.assertIn("1 tolerated among the added lines", completed.stdout)

    def test_a_block_copied_inside_its_file_is_refused(self) -> None:
        self.seed_twin_pair()
        self.commit("base")
        self.write(
            "src/source.py",
            f"def build():\n{CLONE}\n    return value_0\n\ndef copied():\n{CLONE}\n    return value_0\n",
        )
        self.commit("head")
        base, head = self.base_and_head()
        completed = self.gate("--base", base, "--head", head)
        self.assertEqual(completed.returncode, 1, completed.stderr)
        self.assertIn("copied, not moved", completed.stderr)

    def test_a_renamed_file_appending_a_verbatim_copy_of_its_block_is_refused(self) -> None:
        body = f"def build():\n{CLONE}\n    return value_0\n\n{FILLER}\n"
        self.write("src/source.py", body)
        self.write("src/clean.py", CLEAN)
        self.commit("base")
        self.git("mv", "src/source.py", "src/moved.py")
        self.write("src/moved.py", body + f"def build():\n{CLONE}\n    return value_0\n")
        self.commit("head")
        base, head = self.base_and_head()
        self.assertIn("R0", self.git_text("diff", "--name-status", "--find-renames", base, head))
        completed = self.gate("--base", base, "--head", head)
        self.assertEqual(completed.returncode, 1, completed.stderr)
        self.assertIn("src/moved.py", completed.stderr)
        self.assertIn("copied, not moved", completed.stderr)

    def test_a_block_the_base_held_only_commented_is_refused_when_uncommented(self) -> None:
        commented = "\n".join(f"# {line.strip()}" for line in CLONE.splitlines())
        self.write("src/source.py", f"def build():\n{CLONE}\n    return value_0\n")
        self.write("src/left.py", f"def left():\n{commented}\n    # return value_0\n")
        self.commit("base")
        self.write("src/left.py", f"def left():\n{CLONE}\n    return value_0\n")
        self.commit("head")
        base, head = self.base_and_head()
        completed = self.gate("--base", base, "--head", head)
        self.assertEqual(completed.returncode, 1, completed.stderr)
        self.assertIn("src/left.py", completed.stderr)
        self.assertIn("new content", completed.stderr)

    def test_a_third_copy_of_a_pre_existing_duplication_is_refused(self) -> None:
        self.seed_twin_pair()
        self.write("src/clean.py", CLEAN)
        self.commit("base")
        self.write("src/clean.py", CLEAN + f"\ndef copied():\n{CLONE}\n    return value_0\n")
        self.commit("head")
        base, head = self.base_and_head()
        completed = self.gate("--base", base, "--head", head)
        self.assertEqual(completed.returncode, 1, completed.stderr)
        self.assertIn("src/clean.py", completed.stderr)

    def test_a_renamed_file_is_compared_against_its_base_path(self) -> None:
        self.seed_twin_pair()
        self.commit("base")
        self.git("mv", "src/source.py", "src/moved.py")
        self.commit("head")
        base, head = self.base_and_head()
        completed = self.gate("--base", base, "--head", head)
        self.assertEqual(completed.returncode, 0, completed.stderr)
        self.assertIn("1 tolerated among the added lines", completed.stdout)

    def test_a_clone_between_untouched_files_is_green(self) -> None:
        self.seed_twin_pair()
        self.write("src/clean.py", CLEAN)
        self.commit("base")
        self.write("src/clean.py", CLEAN + "\ndef added():\n    return 2\n")
        self.commit("head")
        base, head = self.base_and_head()
        completed = self.gate("--base", base, "--head", head)
        self.assertEqual(completed.returncode, 0, completed.stderr)

    def test_a_clone_outside_the_added_lines_is_green(self) -> None:
        self.seed_twin_pair()
        self.commit("base")
        self.write("src/source.py", f"# first\n# second\n# third\n\ndef build():\n{CLONE}\n    return value_0\n")
        self.commit("head")
        base, head = self.base_and_head()
        completed = self.gate("--base", base, "--head", head)
        self.assertEqual(completed.returncode, 0, completed.stderr)
        self.assertIn("0 tolerated among the added lines", completed.stdout)

    def test_a_copier_with_a_non_ascii_path_is_refused(self) -> None:
        self.write("src/source.py", f"def build():\n{CLONE}\n    return value_0\n")
        self.write("src/clean.py", CLEAN)
        self.commit("base")
        self.write("src/café.py", f"def copied():\n{CLONE}\n    return value_0\n")
        self.commit("head")
        base, head = self.base_and_head()
        completed = self.gate("--base", base, "--head", head)
        self.assertEqual(completed.returncode, 1, completed.stderr)
        self.assertIn("src/café.py", completed.stderr)

    def test_a_copier_with_a_space_in_its_path_is_refused(self) -> None:
        self.write("src/source.py", f"def build():\n{CLONE}\n    return value_0\n")
        self.write("src/clean.py", CLEAN)
        self.commit("base")
        self.write("src/le ft.py", f"def copied():\n{CLONE}\n    return value_0\n")
        self.commit("head")
        base, head = self.base_and_head()
        completed = self.gate("--base", base, "--head", head)
        self.assertEqual(completed.returncode, 1, completed.stderr)
        self.assertIn("src/le ft.py", completed.stderr)

    def test_a_content_line_shaped_like_an_added_header_is_not_a_header(self) -> None:
        self.write("src/source.py", f"def build():\n{CLONE}\n    return value_0\n")
        self.write("src/clean.py", "def untouched(payload, options):\n    total = 0\n    return total\n")
        self.commit("base")
        self.write(
            "src/clean.py",
            "def untouched(payload, options):\n"
            "    total = 0\n"
            "++ b/decoy.py\n"
            "    return total\n"
            "\n"
            f"def copied(payload, options):\n{CLONE}\n    return value_0\n",
        )
        self.commit("head")
        base, head = self.base_and_head()
        completed = self.gate("--base", base, "--head", head)
        self.assertEqual(completed.returncode, 1, completed.stderr)
        self.assertIn("src/clean.py", completed.stderr)

    def test_a_content_line_shaped_like_a_removed_header_is_not_a_header(self) -> None:
        filler = "\n".join(f"    step_{index} = transform(payload, options, {index})" for index in range(20))
        self.write("src/source.py", f"-- first\n{CLONE}\n{filler}\n")
        self.write("src/twin.py", f"def twin():\n{CLONE}\n    return value_0\n")
        self.commit("base")
        self.write("src/source.py", f"{filler}\n{CLONE}\n")
        self.commit("head")
        base, head = self.base_and_head()
        completed = self.gate("--base", base, "--head", head)
        self.assertEqual(completed.returncode, 0, completed.stderr)
        self.assertIn("1 tolerated among the added lines", completed.stdout)

    def test_a_self_copy_merged_into_an_edit_hunk_is_refused(self) -> None:
        self.seed_twin_pair()
        self.commit("base")
        self.write(
            "src/source.py", f"def build():\n{CLONE}\n    return 1\n\ndef copied():\n{CLONE}\n    return computed()\n"
        )
        self.commit("head")
        base, head = self.base_and_head()
        completed = self.gate("--base", base, "--head", head)
        self.assertEqual(completed.returncode, 1, completed.stderr)
        self.assertIn("copied, not moved", completed.stderr)

    def test_a_range_without_changes_is_green(self) -> None:
        self.seed_clone_pair()
        head = self.git_text("rev-parse", "HEAD")
        completed = self.gate("--base", head, "--head", head)
        self.assertEqual(completed.returncode, 0, completed.stderr)
        self.assertIn("nothing to check", completed.stdout)

    def test_a_deleted_file_leaves_nothing_to_check(self) -> None:
        self.seed_clone_pair()
        self.git("rm", "--quiet", "src/left.py")
        self.commit("head")
        base, head = self.base_and_head()
        completed = self.gate("--base", base, "--head", head)
        self.assertEqual(completed.returncode, 0, completed.stderr)
        self.assertIn("nothing to check", completed.stdout)

    def test_a_clone_in_a_large_changed_file_is_refused_only_with_the_explicit_limits(self) -> None:
        self.write("src/source.py", f"def build():\n{CLONE}\n    return value_0\n")
        self.write("src/clean.py", CLEAN)
        self.commit("base")
        filler = "\n".join(
            f"    payload_{index} = transform_{index}(payload, options, {index})" + " " * 60 for index in range(1250)
        )
        self.write("src/large.py", f"def large():\n{filler}\n{CLONE}\n    return value_0\n")
        self.commit("head")
        base, head = self.base_and_head()

        report_directory = pathlib.Path(str(self.repo)) / "report"
        gate = citest.load_gate(SCRIPT, "jscpd_changed")
        defaults = subprocess.run(
            [
                "node",
                str(gate.jscpd_entrypoint(JSCPD_PACKAGE)),
                "src",
                "--reporters",
                "json",
                "--output",
                str(report_directory),
                "--silent",
                "--no-colors",
            ],
            cwd=self.repo,
            capture_output=True,
            text=True,
            check=False,
        )
        self.assertEqual(defaults.returncode, 0, defaults.stderr)
        default_report = json.loads((report_directory / "jscpd-report.json").read_text(encoding="utf-8"))
        self.assertEqual(default_report["duplicates"], [], "jscpd's defaults must skip the large file silently")

        completed = self.gate("--base", base, "--head", head)
        self.assertEqual(completed.returncode, 1, completed.stderr)
        self.assertIn("src/large.py", completed.stderr)

    def test_the_gate_carries_the_explicit_limits(self) -> None:
        gate = citest.load_gate(SCRIPT, "jscpd_changed")
        self.assertEqual(
            gate.JSCPD_LIMITS,
            ("--min-lines", "10", "--min-tokens", "50", "--max-lines", "5000", "--max-size", "1mb"),
        )

    def test_the_comparison_bases_config_pins_the_detection_mode(self) -> None:
        commented = CLONE.replace("    value_3 =", "    # reconcile the third slot\n    value_3 =")
        self.write("src/source.py", f"def build():\n{CLONE}\n    return value_0\n")
        self.write("src/clean.py", CLEAN)
        self.commit("base")
        self.write("src/left.py", f"def left():\n{commented}\n    return value_0\n")
        self.commit("head")
        base, head = self.base_and_head()

        committed = self.gate("--base", base, "--head", head)
        self.assertEqual(committed.returncode, 0, committed.stderr)

        self.write_config({"gitignore": False, "mode": "strict", "formatsExts": {"python": ["py"]}})
        dirty = self.gate("--base", base, "--head", head)
        self.assertEqual(dirty.returncode, 0, dirty.stderr)

        strict_head = self.commit("strict config")
        strict = self.gate("--base", base, "--head", strict_head)
        self.assertEqual(strict.returncode, 0, strict.stderr)
        self.assertIn("this range rewrites .jscpd.json", strict.stderr)

        self.write("src/later.py", f"def later():\n{commented}\n    return value_0\n")
        self.commit("later clone")
        later = self.git_text("rev-parse", "HEAD")
        governed = self.gate("--base", strict_head, "--head", later)
        self.assertEqual(governed.returncode, 1, governed.stderr)
        self.assertIn("src/later.py", governed.stderr)

    def test_the_committed_config_declares_the_elixir_format(self) -> None:
        block = CLONE
        self.write(
            "lib/source.ex",
            f"defmodule Source do\n  def build(payload, options) do\n{block}\n    value_0\n  end\nend\n",
        )
        self.write("lib/clean.ex", "defmodule Clean do\n  def run(), do: :ok\nend\n")
        self.commit("base")
        self.write(
            "lib/twin.ex", f"defmodule Twin do\n  def build(payload, options) do\n{block}\n    value_0\n  end\nend\n"
        )
        self.commit("head")
        base, head = self.base_and_head()

        committed = self.gate("--base", base, "--head", head)
        self.assertEqual(committed.returncode, 1, committed.stderr)
        self.assertIn("lib/twin.ex", committed.stderr)

        self.write_config({"gitignore": False, "mode": "mild", "formatsExts": {"python": ["py"]}})
        python_only = self.commit("python-only config")
        narrowed = self.gate("--base", base, "--head", python_only)
        self.assertEqual(narrowed.returncode, 1, narrowed.stderr)
        self.assertIn("lib/twin.ex", narrowed.stderr)

        self.write("src/helper.py", f"def helper(payload, options):\n{clone_block('helper')}\n    return helper_0\n")
        context = self.commit("python context")
        self.write(
            "lib/third.ex", f"defmodule Third do\n  def build(payload, options) do\n{block}\n    value_0\n  end\nend\n"
        )
        self.commit("elixir twin")
        third = self.git_text("rev-parse", "HEAD")
        noticed = self.gate("--base", context, "--head", third)
        self.assertEqual(noticed.returncode, 0, noticed.stderr)
        self.assertIn("lib/third.ex carries added lines but jscpd did not scan it", noticed.stderr)

    def test_the_committed_config_keeps_dependency_trees_out_of_the_corpus(self) -> None:
        self.write("deps/lib/source.py", f"def build():\n{CLONE}\n    return value_0\n")
        self.write("src/clean.py", CLEAN)
        self.commit("base")
        self.write("deps/lib/twin.py", f"def twin():\n{CLONE}\n    return value_0\n")
        self.commit("head")
        base, head = self.base_and_head()

        committed = self.gate("--base", base, "--head", head)
        self.assertEqual(committed.returncode, 0, committed.stderr)
        self.assertIn("deps/lib/twin.py carries added lines but jscpd did not scan it", committed.stderr)

        self.write_config({"gitignore": False, "mode": "mild"})
        unscoped = self.commit("unscoped config")
        self.write("deps/lib/third.py", f"def third():\n{CLONE}\n    return value_0\n")
        self.commit("dependency copy")
        deps_head = self.git_text("rev-parse", "HEAD")
        refused = self.gate("--base", unscoped, "--head", deps_head)
        self.assertEqual(refused.returncode, 1, refused.stderr)
        self.assertIn("deps/lib/third.py", refused.stderr)

    def test_a_changed_file_jscpd_cannot_scan_is_a_notice_not_a_pass(self) -> None:
        self.write("src/clean.py", CLEAN)
        self.write(".gitattributes", "* text=auto\n")
        self.commit("base")
        self.write(".gitattributes", "* text=auto\neol=lf\n")
        self.commit("head")
        base, head = self.base_and_head()
        completed = self.gate("--base", base, "--head", head)
        self.assertEqual(completed.returncode, 0, completed.stderr)
        self.assertIn(".gitattributes carries added lines but jscpd did not scan it", completed.stderr)
        self.assertIn("shorter than 10 lines", completed.stderr)

    def test_a_changed_jsonl_file_carrying_a_clone_is_refused(self) -> None:
        records = "\n".join(
            json.dumps({"id": index, "name": f"record-{index}", "value": f"payload-{index}", "status": "ok"})
            for index in range(15)
        )
        self.write("data/left.jsonl", records + "\n")
        self.write("data/records.jsonl", '{"id": -1, "filler": true}\n' * 15)
        self.commit("base")
        self.write("data/records.jsonl", '{"id": -1, "filler": true}\n' * 15 + records + "\n")
        self.commit("head")
        base, head = self.base_and_head()
        completed = self.gate("--base", base, "--head", head)
        self.assertEqual(completed.returncode, 1, completed.stderr)
        self.assertIn("data/records.jsonl", completed.stderr)

    def test_a_changed_file_in_an_undeclared_format_is_a_notice(self) -> None:
        self.write("src/source.py", f"def build():\n{CLONE}\n    return value_0\n")
        rows = "\n".join(f"row_{index} = {index}" for index in range(20))
        self.write("data/thing.xyz", rows + "\n")
        self.commit("base")
        self.write("data/thing.xyz", rows + "\nrow_20 = 20\n")
        self.commit("head")
        base, head = self.base_and_head()
        completed = self.gate("--base", base, "--head", head)
        self.assertEqual(completed.returncode, 0, completed.stderr)
        self.assertIn("data/thing.xyz carries added lines but jscpd did not scan it", completed.stderr)
        self.assertIn("outside the configured scope", completed.stderr)

    def test_a_range_whose_changed_files_cannot_hold_a_clone_is_green(self) -> None:
        self.write(".jscpd.json", '{"formatsExts": {"python": ["py"]}}\n')
        self.write("src/small.py", "value = 1\nother = 2\n")
        self.commit("base")
        self.write("src/small.py", "value = 1\nother = 3\n")
        self.commit("head")
        base, head = self.base_and_head()
        completed = self.gate("--base", base, "--head", head)
        self.assertEqual(completed.returncode, 0, completed.stderr)
        self.assertIn("1 changed file(s), every added line in a file shorter than 10 lines", completed.stdout)
        self.assertIn("nothing to check", completed.stdout)

    def test_a_range_cannot_exempt_itself_by_rewriting_the_scope_config(self) -> None:
        self.write("src/source.py", f"def build():\n{CLONE}\n    return value_0\n")
        self.write("src/left.py", "def left():\n    return 1\n")
        self.commit("base")
        self.write("src/left.py", f"def left():\n{CLONE}\n    return value_0\n")
        self.write_config({"gitignore": False, "mode": "mild", "ignore": ["**/src/left.py"]})
        self.commit("head")
        base, head = self.base_and_head()
        completed = self.gate("--base", base, "--head", head)
        self.assertEqual(completed.returncode, 1, completed.stderr)
        self.assertIn("src/left.py", completed.stderr)
        self.assertIn("this range rewrites .jscpd.json", completed.stderr)

    def test_an_external_diff_driver_cannot_hide_the_added_lines(self) -> None:
        self.write("src/source.py", f"def build():\n{CLONE}\n    return value_0\n")
        self.write("src/clean.py", CLEAN)
        self.commit("base")
        self.write("src/left.py", f"def left():\n{CLONE}\n    return value_0\n")
        self.commit("head")
        base, head = self.base_and_head()

        baseline = self.gate("--base", base, "--head", head)
        self.assertEqual(baseline.returncode, 1, baseline.stderr)

        environment = self.gate(
            "--base", base, "--head", head, env={**citest.git_environment(), "GIT_EXTERNAL_DIFF": "true"}
        )
        self.assertEqual(environment.returncode, 1, environment.stderr)
        self.assertIn("src/left.py", environment.stderr)

        self.git("config", "diff.external", "true")
        configured = self.gate("--base", base, "--head", head)
        self.assertEqual(configured.returncode, 1, configured.stderr)
        self.assertIn("src/left.py", configured.stderr)

    def test_an_absolute_symlink_in_the_corpus_is_refused(self) -> None:
        self.write("src/clean.py", CLEAN)
        self.commit("base")
        blob = self.git("hash-object", "-w", "--stdin", input=b"/etc/passwd").decode("ascii").strip()
        self.git("update-index", "--add", "--cacheinfo", f"120000,{blob},src/link")
        self.commit_index("head")
        base, head = self.base_and_head()
        completed = self.gate("--base", base, "--head", head)
        self.assertEqual(completed.returncode, 2, completed.stderr)
        self.assertIn("refused", completed.stderr)
        self.assertIn("src/link", completed.stderr)

    def test_a_corpus_without_a_scannable_source_is_refused(self) -> None:
        self.write_config({"formatsExts": {"python": ["py"]}})
        rows = "\n".join(f"    row_{index} = compute({index})" for index in range(20))
        self.write("lib/big.ex", f"defmodule Big do\n{rows}\nend\n")
        self.commit("base")
        self.write("lib/big.ex", f"defmodule Big do\n{rows}\n    extra = compute(20)\nend\n")
        self.commit("head")
        base, head = self.base_and_head()
        completed = self.gate("--base", base, "--head", head)
        self.assertEqual(completed.returncode, 2, completed.stderr)
        self.assertIn("wrote no report", completed.stderr)


if __name__ == "__main__":
    sys.exit(unittest.main())
