from __future__ import annotations

import fnmatch
import hashlib
import json
import math
import pathlib
import re
from collections.abc import Iterable
from typing import Any

SCHEMA = "symmetry-model-routing-evaluation/v1"

STAGES = ("exploration", "implementation", "verification", "review", "repair", "failed_attempt")
SEVERITIES = ("critical", "major", "minor", "info")
FINDING_STATUSES = ("open", "resolved")


MAX_TASK_BYTES = 1 << 20
MAX_ROUTES_BYTES = 1 << 16
MAX_RECORD_BYTES = 1 << 20
MAX_USAGE_BYTES = 8 << 20
MAX_RECEIPT_BYTES = 16 << 20


MAX_PROVISIONING_LOG_BYTES = 8 << 20


PROVISIONING_LOG_PATH = "provisioning/install.log"

COMMIT_PATTERN = re.compile(r"^[0-9a-f]{40}$")
IDENTIFIER_PATTERN = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$")
ATTEMPT_PATTERN = re.compile(r"^attempt-[0-9]{4,}$")
DIGEST_PATTERN = re.compile(r"^sha256:[0-9a-f]{64}$")
SECRET_KEY_PATTERN = re.compile(
    r"(^|[^a-z0-9])(api[_-]?key|apikey|secret|password|passwd|token|bearer"
    r"|private[_-]?key|access[_-]?key)([^a-z0-9]|$)",
    re.IGNORECASE,
)
GATE_ENV_NAME_PATTERN = re.compile(r"^[A-Z][A-Z0-9_]{1,63}$")
MEASURED_NAME_PATTERN = re.compile(r"^[a-z][a-z0-9_]{0,39}$")


TEST_SEGMENTS = {"test", "tests", "__tests__"}
TEST_FILE_PATTERN = re.compile(
    r"(_test\.go$|^test_.*\.py$|_test\.py$|^test_.*\.exs$|_test\.exs$"
    r"|\.test\.[^/]+$|\.spec\.[^/]+$)"
)
PROTECTED_PREFIXES = (".github/", "contracts/", ".agents/skills/")
PROTECTED_BASENAMES = {"AGENTS.md", "CLAUDE.md"}

TASK_KEYS = {
    "task_id",
    "base",
    "language",
    "risk_class",
    "workflow",
    "outcome",
    "explanations",
    "allowed_paths",
    "protected_paths",
    "gates",
}
GATE_KEYS = {
    "id",
    "cwd",
    "argv",
    "go_tests",
    "go_package",
    "exunit_tests",
    "exunit_files",
    "vitest_tests",
    "vitest_files",
    "env",
}
REQUIRED_GATE_KEYS = {"id", "cwd", "argv"}
ROUTES_KEYS = {"worker", "reviewer"}
ROLE_KEYS = {"model_id", "provenance", "credential_route", "authorization_ref"}
RUN_KEYS = {
    "schema",
    "task_id",
    "base",
    "source",
    "head",
    "base_tree_digest",
    "task_sha256",
    "routes_sha256",
    "environment",
    "review_sha256",
    "usage_sha256",
}
REQUIRED_RUN_KEYS = {
    "schema",
    "task_id",
    "base",
    "source",
    "head",
    "base_tree_digest",
    "task_sha256",
    "routes_sha256",
    "environment",
}
ENVIRONMENT_KEYS = {"platform", "machine", "python_version", "git_version"}
PROVISIONING_KEYS = {
    "tree",
    "tree_digest",
    "tree_entries",
    "install_log",
    "install_log_source",
    "install_log_sha256",
    "install_log_bytes",
}
SEALED_KEYS = {
    "schema",
    "task_id",
    "base",
    "head",
    "manifest_digest",
    "content_revision",
    "subject_hash",
    "file_count",
    "changed_paths",
}
CHANGE_KEYS = {"path", "status"}
REVIEW_KEYS = {
    "subject_hash",
    "routes_sha256",
    "check_attempt_id",
    "check_evidence_sha256",
    "reviewer",
    "worker",
    "verdict",
    "gate_weakening",
    "findings",
    "explanations",
}
REVIEWER_KEYS = {"model_id", "session_ref"}
WORKER_KEYS = {"model_id", "session_refs"}
FINDING_KEYS = {"id", "severity", "status", "description"}
USAGE_KEYS = {"phases", "repair_count", "wall_time"}
PHASE_KEYS = {
    "stage",
    "session_ref",
    "non_model_reason",
    "model_ids",
    "prompt_hashes",
    "tokens",
    "reported_cost",
    "estimated_cost",
    "cost_provenance",
    "price_version",
    "wall_time",
}
TOKEN_KEYS = {"input", "output", "cached"}
# The extractor in model-routing-omp-usage.py emits these per-field observed
# subtotals for partial sessions; keep both lists in sync with its TOKEN_FIELDS,
# COST_FIELDS and assistant-message counters.
KNOWN_SUBTOTAL_MESSAGE_KEYS = (
    "assistant_messages",
    "assistant_messages_with_usage",
    "assistant_messages_with_cost_total",
)
KNOWN_SUBTOTAL_TOKEN_FIELDS = (
    "input",
    "output",
    "cacheRead",
    "cacheWrite",
    "cached",
    "totalTokens",
    "reasoningTokens",
)
KNOWN_SUBTOTAL_COST_FIELDS = ("input", "output", "cacheRead", "cacheWrite", "total")
KNOWN_SUBTOTAL_ENTRY_KEYS = {"sum", "messages"}
PHASE_OPTIONAL_KEYS = {"metadata", "limitations", "known_subtotals"}
MODEL_ID_KEYS = {"model", "provider", "api", "assistant_messages"}
PROMPT_HASH_KEYS = {"kind", "sha256", "index"}
PROMPT_HASH_REQUIRED_KEYS = {"kind", "sha256"}
SHA256_FIELD_PATTERN = re.compile(r"^(sha256:)?[0-9a-f]{64}$")
ATTEMPT_KEYS = {
    "schema",
    "attempt_id",
    "task_id",
    "task_sha256",
    "routes_sha256",
    "subject_hash",
    "complete",
    "passed",
    "gates",
    "dependency_provisioning",
}
# The provisioning view is optional on read so an attempt written before this member
# existed still parses (its `None` then refuses any run that binds a later tree).
REQUIRED_ATTEMPT_KEYS = ATTEMPT_KEYS - {"dependency_provisioning"}
ATTEMPT_ENTRY_KEYS = {
    "id",
    "passed",
    "result_sha256",
    "stdout_sha256",
    "stderr_sha256",
    "validator_exit_code",
    "validator_stdout_sha256",
    "validator_stderr_sha256",
}


class Refused(Exception):
    """A refusal that must never be recorded as accepted evidence."""


def sha256_hex(raw: bytes) -> str:
    return "sha256:" + hashlib.sha256(raw).hexdigest()


def strict_json(raw: bytes, source: str, limit: int) -> Any:
    if len(raw) > limit:
        raise Refused(f"{source} exceeds {limit} bytes")
    try:
        text = raw.decode("utf-8", errors="strict")
    except UnicodeDecodeError:
        raise Refused(f"{source} is not valid UTF-8") from None

    def object_pairs(pairs: list[tuple[str, Any]]) -> dict[str, Any]:
        value: dict[str, Any] = {}
        for key, item in pairs:
            if key in value:
                raise Refused(f"{source} repeats the JSON key {key!r}")
            value[key] = item
        return value

    def parse_number(text_value: str) -> float:
        value = float(text_value)
        if not math.isfinite(value):
            raise Refused(f"{source} contains a nonfinite number")
        return value

    def parse_constant(name: str) -> float:
        raise Refused(f"{source} contains the non-JSON constant {name}")

    try:
        return json.loads(
            text,
            object_pairs_hook=object_pairs,
            parse_float=parse_number,
            parse_constant=parse_constant,
        )
    except json.JSONDecodeError as error:
        raise Refused(f"{source} is not valid JSON: {error}") from error
    except ValueError:
        # `json.loads` refuses an integer literal past its conversion-digit limit
        # with a plain ValueError; that is a refusal about the document's numbers,
        # not a crash.
        raise Refused(f"{source} carries an integer outside the supported range") from None
    except RecursionError:
        raise Refused(f"{source} nests too deeply") from None


def contains_non_finite(value: Any) -> bool:
    """Whether one serializable structure holds a nan or infinity float anywhere.

    The classifier gives a non-finite value its own refusal message and keeps the
    encoder's `ValueError` from being read as one: `allow_nan=False` reports a
    nan or inf float and a finite integer past Python's conversion-digit limit
    through the same exception class.
    """

    if isinstance(value, float):
        return not math.isfinite(value)
    if isinstance(value, dict):
        return any(contains_non_finite(item) for item in value.values())
    if isinstance(value, list):
        return any(contains_non_finite(item) for item in value)
    return False


def canonical_json(value: Any) -> bytes:
    try:
        if contains_non_finite(value):
            raise Refused("value contains a non-finite number")
        text = json.dumps(value, indent=2, sort_keys=True, ensure_ascii=False, allow_nan=False)
    except RecursionError:
        raise Refused("value nests too deeply to serialize") from None
    except UnicodeEncodeError:
        raise Refused("value contains text that is not valid UTF-8") from None
    except ValueError:
        # `allow_nan=False` would report a nan or inf float here, and every one was
        # checked above; what remains is a value Python cannot serialize - an integer
        # past its conversion-digit limit - which must not be called non-finite.
        raise Refused("value contains a number outside the serializable range") from None
    try:
        return text.encode("utf-8") + b"\n"
    except UnicodeEncodeError:
        raise Refused("value contains text that is not valid UTF-8") from None


def read_bytes(path: pathlib.Path, limit: int, source: str) -> bytes:
    try:
        with open(path, "rb") as stream:
            raw = stream.read(limit + 1)
    except OSError as error:
        raise Refused(f"cannot read {source} at {path}: {error}") from error
    if len(raw) > limit:
        raise Refused(f"{source} at {path} exceeds {limit} bytes")
    return raw


def write_bytes(path: pathlib.Path, raw: bytes) -> None:
    try:
        path.parent.mkdir(parents=True, exist_ok=True)
        with open(path, "wb") as stream:
            stream.write(raw)
    except OSError as error:
        raise Refused(f"cannot write {path}: {error}") from error


def write_json(path: pathlib.Path, value: Any) -> bytes:
    raw = canonical_json(value)
    write_bytes(path, raw)
    return raw


def scan_no_secret_keys(value: Any, source: str, path: str = "$") -> None:
    if isinstance(value, dict):
        for key, item in value.items():
            if SECRET_KEY_PATTERN.search(key):
                raise Refused(
                    f"{source} contains a secret-like key at {path}.{key}; "
                    "evaluation metadata records routes and provenance, never secrets"
                )
            scan_no_secret_keys(item, source, f"{path}.{key}")
    elif isinstance(value, list):
        for index, item in enumerate(value):
            scan_no_secret_keys(item, source, f"{path}[{index}]")


def require_object(value: Any, source: str, allowed: set[str], required: set[str]) -> dict[str, Any]:
    if not isinstance(value, dict):
        raise Refused(f"{source} must be a JSON object")
    unexpected = sorted(set(value) - allowed)
    if unexpected:
        raise Refused(f"{source} has unexpected keys: {', '.join(unexpected)}")
    missing = sorted(required - set(value))
    if missing:
        raise Refused(f"{source} is missing keys: {', '.join(missing)}")
    return value


def require_text(value: Any, source: str, max_length: int = 4096) -> str:
    if not isinstance(value, str) or not value:
        raise Refused(f"{source} must be a non-empty string")
    if len(value) > max_length:
        raise Refused(f"{source} exceeds {max_length} characters")
    return value


def require_optional_text(value: Any, source: str, max_length: int = 4096) -> str | None:
    if value is None:
        return None
    return require_text(value, source, max_length)


def require_identifier(value: Any, source: str) -> str:
    text = require_text(value, source, 128)
    if not IDENTIFIER_PATTERN.fullmatch(text):
        raise Refused(f"{source} must match {IDENTIFIER_PATTERN.pattern}")
    return text


def require_commit(value: Any, source: str) -> str:
    if not isinstance(value, str) or not COMMIT_PATTERN.fullmatch(value):
        raise Refused(f"{source} must be a 40-hex commit id")
    return value


def require_digest(value: Any, source: str) -> str:
    if not isinstance(value, str) or not DIGEST_PATTERN.fullmatch(value):
        raise Refused(f"{source} must be a sha256:<64 hex> digest")
    return value


def require_optional_digest(value: Any, source: str) -> str | None:
    if value is None:
        return None
    return require_digest(value, source)


def require_bool(value: Any, source: str) -> bool:
    if not isinstance(value, bool):
        raise Refused(f"{source} must be a JSON boolean")
    return value


def require_integer(value: Any, source: str, minimum: int = 0) -> int:
    if isinstance(value, bool) or not isinstance(value, int) or value < minimum:
        raise Refused(f"{source} must be an integer >= {minimum}")
    return value


def require_optional_integer(value: Any, source: str, minimum: int = 0) -> int | None:
    if value is None:
        return None
    return require_integer(value, source, minimum)


def require_number(value: Any, source: str, minimum: float = 0.0) -> float | int:
    if isinstance(value, bool) or not isinstance(value, (int, float)):
        raise Refused(f"{source} must be a number >= {minimum}")
    try:
        number = float(value)
    except OverflowError:
        # A JSON integer beyond float range must refuse as a value: converting it for
        # the finiteness check must not escape validation as an uncaught traceback.
        raise Refused(f"{source} must be a finite number >= {minimum}") from None
    if not math.isfinite(number) or number < minimum:
        raise Refused(f"{source} must be a finite number >= {minimum}")
    return value


def require_optional_number(value: Any, source: str, minimum: float = 0.0) -> float | int | None:
    if value is None:
        return None
    return require_number(value, source, minimum)


def number_sum(values: Iterable[int | float], source: str) -> int | float:
    """Sum validated numbers, refusing an int/float mix beyond the float range.

    Every addend passed a finite-number check on its own, but Python converts an int
    to float when it meets a float total, and an int or int total beyond float range
    raises OverflowError there; it must refuse as a value instead of escaping as an
    uncaught traceback. The built-in `sum` is the summation: its own semantics (the
    compensated float path on this interpreter) are what every derived total has
    always been computed with, and only its OverflowError becomes a refusal. A float
    total that reaches infinity is refused later by canonical_json when the receipt
    is serialized.
    """
    try:
        return sum(values)
    except OverflowError:
        raise Refused(f"{source} exceeds the finite number range") from None


def require_value_in(value: Any, source: str, allowed: Iterable[str]) -> str:
    options = tuple(allowed)
    if not isinstance(value, str) or value not in options:
        raise Refused(f"{source} must be one of: {', '.join(options)}")
    return value


def require_text_list(value: Any, source: str, minimum: int, unique: bool, max_length: int = 4096) -> list[str]:
    if not isinstance(value, list) or len(value) < minimum:
        raise Refused(f"{source} must be a list with at least {minimum} entries")
    items = [require_text(item, f"{source} entry", max_length) for item in value]
    if unique and len(set(items)) != len(items):
        raise Refused(f"{source} entries must be unique")
    return items


def require_string_mapping(value: Any, source: str) -> dict[str, str]:
    if not isinstance(value, dict):
        raise Refused(f"{source} must be a JSON object")
    result: dict[str, str] = {}
    for key, item in value.items():
        if not isinstance(key, str) or not key or not isinstance(item, str):
            raise Refused(f"{source} must map non-empty strings to strings")
        result[key] = item
    return result


def require_relative_path(value: Any, source: str, allow_glob: bool) -> str:
    text = require_text(value, source, 512)
    if "\\" in text:
        raise Refused(f"{source} must use forward slashes: {text!r}")
    if text.startswith("/") or re.match(r"^[A-Za-z]:", text):
        raise Refused(f"{source} must be relative: {text!r}")
    if any(part in ("", ".", "..") for part in text.split("/")):
        raise Refused(f"{source} must not contain empty, '.' or '..' segments: {text!r}")
    if not allow_glob and any(character in text for character in "*?[]"):
        raise Refused(f"{source} must be an exact path without glob characters: {text!r}")
    return text


def require_path_list(value: Any, source: str, allow_glob: bool) -> list[str]:
    if not isinstance(value, list):
        raise Refused(f"{source} must be a list of relative paths")
    paths = [require_relative_path(item, f"{source} entry", allow_glob) for item in value]
    if len(set(paths)) != len(paths):
        raise Refused(f"{source} entries must be unique")
    return paths


def segments_match(pattern: tuple[str, ...], parts: tuple[str, ...]) -> bool:
    if not pattern:
        return not parts
    head = pattern[0]
    if head == "**":
        return any(segments_match(pattern[1:], parts[index:]) for index in range(len(parts) + 1))
    if not parts:
        return False
    if not fnmatch.fnmatchcase(parts[0], head):
        return False
    return segments_match(pattern[1:], parts[1:])


class PathMatcher:
    """Match gitignore-style patterns against forward-slash relative paths.

    A pattern is matched segment by segment: an exact segment matches itself and
    each segment supports the ``*``/``?``/``[..]`` fnmatch wildcards, while ``**``
    matches any number of segments at any depth (including none). A pattern that
    contains a ``/`` is anchored at the checkout root; a pattern without a ``/``
    matches the basename at any depth, so ``notes.md`` matches both ``notes.md``
    and ``docs/notes.md``.
    """

    def __init__(self, patterns: Iterable[str]):
        self.patterns = []
        for pattern in patterns:
            parts = tuple(pattern.split("/"))
            if "/" not in pattern:
                parts = ("**", *parts)
            self.patterns.append(parts)

    def matches(self, path: str) -> bool:
        parts = tuple(path.split("/"))
        return any(segments_match(pattern, parts) for pattern in self.patterns)


def is_test_path(path: str) -> bool:
    parts = path.split("/")
    if any(segment in TEST_SEGMENTS for segment in parts[:-1]):
        return True
    return bool(TEST_FILE_PATTERN.search(parts[-1]))


def is_protected_asset(path: str) -> bool:
    if any(path.startswith(prefix) for prefix in PROTECTED_PREFIXES):
        return True
    return path.rsplit("/", 1)[-1] in PROTECTED_BASENAMES
