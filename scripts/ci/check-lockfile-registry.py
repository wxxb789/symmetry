#!/usr/bin/env python3
"""Fail when pnpm-lock.yaml records tarball URLs outside the canonical registry.

Why this exists
---------------
`pnpm install --frozen-lockfile` fetches every package from the tarball URL the
lockfile records and rejects the lockfile (ERR_PNPM_TARBALL_URL_MISMATCH) when a
recorded URL does not belong to the registry pnpm is configured with. A lockfile
regenerated while a host-level `~/.npmrc` pointed at a package-feed mirror
therefore passed every local run and failed only in CI, inside the install the
supply chain depends on (run 44050937524, `contracts` and `compose` jobs). This
check reads the lockfile before anything installs and fails on the offending
entries instead.

How the lockfile is read
------------------------
The lockfile is parsed as a YAML stream, never scanned as text. `parse_documents`
builds mappings, sequences and scalars out of the document structure: document
separators, indentation-scoped block mappings and block sequences, flow mappings
and flow sequences, single-quoted and plain scalars. Every `tarball` entry is then
read out of that tree, and each value is split with `urllib.parse.urlsplit`, so the
host compared is the URL's own host component. No regular expression and no
substring search decides what a tarball URL is or where it points.

The parser accepts the closed subset of YAML that pnpm emits for a lockfileVersion
9 lockfile: a stream of documents, block mappings, block sequences, one flow
collection per line, single-quoted and plain scalars, no comments. Everything
outside that subset — a directive, an anchor or an alias, a tag, a block scalar, a
tab-indented line, a flow collection that does not close on its line, a key that
repeats inside one mapping, a line that carries no `key: value` separator — raises
`UnusableLockfile`. This check never guesses about a lockfile it cannot parse.

Decision table
--------------
Read `registry:` and individual `registries:` scopes from `pnpm-workspace.yaml`.
For each route absent there, consider `registry=` or `@scope:registry=` in `.npmrc`.
An unusable or unsupported workspace declaration does not license fallback. The
gate-only `--registry <url>` replaces the entire declaration set, bypassing both
file reads even when blank. It does not describe pnpm install-flag precedence.
Both files are read at the install root determined from this script, independent
of cwd and `--lockfile`. User settings, the environment, pnpm and the network are
not inputs. The built-in default is context only. Each resolved route is reported
with the input that supplied it.

Exit 2, the check cannot testify about this lockfile at all: the lockfile is
missing, unreadable, empty, outside the parseable subset, its document is not a
mapping, or it carries no `lockfileVersion`; the install root's `pnpm-workspace.yaml`
or `.npmrc` cannot be read or fails to parse; or the lockfile records zero `tarball`
entries and the registry cannot be established as canonical. On that arm, require
an explicit canonical default and canonical scopes, and refuse different parsed
values for the same route across files or within `.npmrc`. Equal parsed values
are not conflicts. Workspace duplicate keys are parse failures on either arm.

Exit 1, the lockfile violates the policy: a recorded tarball URL is not on the
canonical registry host, or is not a non-empty string, or carries no host, or is
not `https`. Every offending entry is printed as `<entry path>: <reason>`.

Exit 0: every recorded tarball URL sits on the canonical registry host, and the
number of checked entries is printed; or the lockfile records zero `tarball` entries
and every declared route is canonical, in which case the run prints a named line
saying the provenance is unproven by URL and naming the routes every entry would be
rebuilt from, followed by the testimony boundary. That line is not a verification of
any URL and must not be read as one.

Testimony boundary, printed on the zero-URL decision after successful preflight:
"When the lockfile records no tarball URLs, the gate cannot bind any individual package to a tarball URL. It reports the effective install registry only; it does not establish which registry generated the lockfile, verify integrity, or attest to what bytes were fetched."

On the zero-tarball arm, refuse unusable declarations, unsupported workspace
route keys, and unbound `.npmrc` overrides by name, including host and credential
settings (`_auth`, `_password`, `username`, `email`). Validate every declared scope,
not just scopes present in the lockfile. These declaration-policy refusals do not
change the verdict for a usable lockfile with recorded tarball URLs.

Deliberately not covered: integrity hashes; which registry a lockfile that records
no tarball URL was generated from; and install-level registry overrides that reach
pnpm only through the environment or an install flag rather than through the install
root's declaration files. See docs/TODO.md.
"""

from __future__ import annotations

import argparse
import json
import re
import sys
from pathlib import Path
from typing import Literal, NamedTuple
from urllib.parse import urlsplit

CANONICAL_REGISTRY_HOST = "registry.npmjs.org"
CANONICAL_REGISTRY = f"https://{CANONICAL_REGISTRY_HOST}/"
NPMRC_NAME = ".npmrc"
WORKSPACE_NAME = "pnpm-workspace.yaml"
REGISTRY_ROUTE = "registry"
REGISTRIES_KEY = "registries"
CREDENTIAL_ROUTE_MARKERS = ("_auth", "_password", ":username", ":email")
NPMRC_REGISTRY_KEY = re.compile(r"""^(?:[\s\["'\\]*|[^#;]*:\s*["'\\]*)registry(?![\w.-])""")
REPOSITORY_ROOT = Path(__file__).resolve().parents[2]
DEFAULT_LOCKFILE = REPOSITORY_ROOT / "pnpm-lock.yaml"
UNPROVEN_TESTIMONY = (
    "When the lockfile records no tarball URLs, the gate cannot bind any individual package to a tarball URL. "
    "It reports the effective install registry only; it does not establish which registry generated the lockfile, "
    "verify integrity, or attest to what bytes were fetched."
)

# A plain (unquoted) YAML scalar may not start with one of these; the lockfile
# quotes such values, and an unquoted one would be an anchor, an alias, a tag, a
# directive or a block scalar rather than the scalar it looks like.
PLAIN_SCALAR_RESERVED_STARTS = ("&", "*", "!", "%", "@", "`", "|", ">")
_WorkspaceLevel = Literal["root", "scopes"]


class UnusableLockfile(Exception):
    """The lockfile cannot be read as the closed YAML subset pnpm emits."""


class UnusableConfiguration(Exception):
    """The registry the lockfile would be installed from cannot be resolved."""


class Mapping:
    """A YAML mapping; entries keep document order and reject repeated keys."""

    def __init__(self, line_number: int) -> None:
        self.line_number = line_number
        self.entries: dict[str, object] = {}
        self.unsupported_keys: dict[str, None] | None = None

    def add(self, key: str, value: object, line_number: int, *, unsupported: bool = False) -> None:
        if unsupported:
            if self.unsupported_keys is None:
                self.unsupported_keys = {}
            if key in self.unsupported_keys:
                raise UnusableLockfile(f"line {line_number}: key {key!r} repeats inside one mapping")
            self.unsupported_keys[key] = None
            return
        if key in self.entries:
            raise UnusableLockfile(f"line {line_number}: key {key!r} repeats inside one mapping")
        self.entries[key] = value


class Sequence:
    """A YAML sequence."""

    def __init__(self, line_number: int) -> None:
        self.line_number = line_number
        self.items: list[object] = []


class Scalar:
    """A YAML scalar, kept as the text the document carried."""

    def __init__(self, value: str) -> None:
        self.value = value


class _Reader:
    """Position in the content lines of one document."""

    def __init__(self, lines: list[tuple[int, str]]) -> None:
        self.lines = lines
        self.index = 0

    def peek(self) -> tuple[int, str] | None:
        return self.lines[self.index] if self.index < len(self.lines) else None

    def take(self) -> tuple[int, str]:
        line = self.lines[self.index]
        self.index += 1
        return line


def _indent(text: str) -> int:
    return len(text) - len(text.lstrip(" "))


def _strip_trailing_comment(text: str) -> str:
    quote = ""
    for position, character in enumerate(text):
        if quote:
            if character == quote:
                quote = ""
            continue
        if character in "'\"":
            quote = character
        elif character == "#" and (position == 0 or text[position - 1] == " "):
            return text[:position]
    return text


def _strip_workspace_comment(text: str) -> str:
    quote = ""
    escaped = False
    at_token_start = True
    flow_depth = 0
    for position, character in enumerate(text):
        following = text[position + 1 : position + 2]
        if quote:
            if escaped:
                escaped = False
            elif quote == '"' and character == "\\":
                escaped = True
            elif quote == "'" and character == following == "'":
                escaped = True
            elif character == quote:
                quote = ""
            continue
        if character == "#" and (position == 0 or text[position - 1] in " \t"):
            return text[:position]
        if character in " \t":
            continue
        if at_token_start and character in "'\"":
            quote = character
        elif at_token_start and character in "[{":
            flow_depth += 1
            continue
        elif flow_depth and character in "]}":
            flow_depth -= 1
        elif flow_depth and character == ",":
            at_token_start = True
            continue
        elif character == ":" and (following in " \t,}" or (position and text[position - 1] in "'\"")):
            at_token_start = True
            continue
        at_token_start = False
    return text


def _body(text: str, *, workspace_keys: bool = False) -> str:
    """The line's content without its indentation."""

    content = _strip_workspace_comment(text) if workspace_keys else _strip_trailing_comment(text)
    return content.lstrip(" ").rstrip()


def _is_sequence_entry(content: str) -> bool:
    return content == "-" or content.startswith("- ")


def _split_documents(text: str) -> list[list[tuple[int, str]]]:
    documents: list[list[tuple[int, str]]] = [[]]
    for number, raw in enumerate(text.split("\n"), start=1):
        line = raw.rstrip("\r")
        indentation = line[: len(line) - len(line.lstrip(" \t"))]
        if "\t" in indentation:
            raise UnusableLockfile(f"line {number}: tab used for indentation")
        content = _body(line)
        if content.startswith("---") or content.startswith("..."):
            if content not in ("---", "..."):
                raise UnusableLockfile(f"line {number}: document marker carries inline content: {content!r}")
            documents.append([])
            continue
        if content.startswith("%"):
            raise UnusableLockfile(f"line {number}: YAML directives are not supported")
        documents[-1].append((number, line))
    return documents


def parse_documents(text: str) -> list[Mapping]:
    """Parse a YAML stream into one mapping per document."""

    return _parse_documents(text)


def _parse_documents(text: str, workspace_level: _WorkspaceLevel | None = None) -> list[Mapping]:
    documents: list[Mapping] = []
    for lines in _split_documents(text):
        content_lines = [(number, line) for number, line in lines if _body(line)]
        if not content_lines:
            continue
        reader = _Reader(content_lines)
        node = _parse_block(reader, _indent(content_lines[0][1]), workspace_level)
        if reader.peek() is not None:
            number, line = reader.peek()
            raise UnusableLockfile(f"line {number}: trailing content: {line.strip()!r}")
        if not isinstance(node, Mapping):
            raise UnusableLockfile(f"line {node.line_number}: document is not a mapping")
        documents.append(node)
    if not documents:
        raise UnusableLockfile("the lockfile carries no YAML document")
    return documents


def _parse_block(reader: _Reader, indent: int, workspace_level: _WorkspaceLevel | None = None) -> object:
    line = reader.peek()
    assert line is not None
    if _is_sequence_entry(_body(line[1])):
        return _parse_sequence(reader, indent)
    if workspace_level == "root" and line[1].lstrip(" ").startswith("{"):
        raise UnusableLockfile(f"line {line[0]}: workspace document must be a block mapping")
    return _parse_mapping(reader, indent, workspace_level)


def _parse_mapping(reader: _Reader, indent: int, workspace_level: _WorkspaceLevel | None) -> Mapping:
    mapping = Mapping(reader.peek()[0] if reader.peek() else 0)
    while True:
        line = reader.peek()
        if line is None:
            return mapping
        number, text = line
        if _indent(text) < indent:
            return mapping
        if _indent(text) > indent:
            raise UnusableLockfile(
                f"line {number}: unexpected indentation {_indent(text)} inside a mapping at indentation {indent}"
            )
        content = _body(text, workspace_keys=workspace_level is not None)
        if _is_sequence_entry(content):
            raise UnusableLockfile(f"line {number}: sequence entry inside a mapping: {content!r}")
        unsupported = False
        if workspace_level is not None and content.startswith('"'):
            key, remainder, unsupported = _workspace_double_quoted_key(content, number)
            if not remainder.startswith(":"):
                raise UnusableLockfile(f"line {number}: quoted key without a separator")
            value_text = remainder[1:].strip()
        else:
            key, value_text = _split_key(content, number)
        scope_keys = workspace_level == "root" and not unsupported and key == REGISTRIES_KEY
        reader.take()
        value = _parse_value(reader, indent, value_text, number, scope_keys=scope_keys)
        mapping.add(key, value, number, unsupported=unsupported)


def _parse_value(reader: _Reader, indent: int, value_text: str, number: int, *, scope_keys: bool) -> object:
    if value_text:
        return _parse_inline_value(value_text, number, scope_keys=scope_keys)
    following = reader.peek()
    if following is None:
        return Scalar("")
    if _indent(following[1]) > indent:
        return _parse_block(reader, _indent(following[1]), "scopes" if scope_keys else None)
    if _indent(following[1]) == indent and _is_sequence_entry(_body(following[1])):
        return _parse_sequence(reader, indent)
    return Scalar("")


def _parse_sequence(reader: _Reader, indent: int) -> Sequence:
    sequence = Sequence(reader.peek()[0] if reader.peek() else 0)
    while True:
        line = reader.peek()
        if line is None:
            return sequence
        number, text = line
        if _indent(text) != indent:
            return sequence
        content = _body(text)
        if not _is_sequence_entry(content):
            return sequence
        item_text = content[1:].strip()
        reader.take()
        if not item_text:
            following = reader.peek()
            if following is None or _indent(following[1]) <= indent:
                raise UnusableLockfile(f"line {number}: sequence entry carries no value")
            sequence.items.append(_parse_block(reader, _indent(following[1])))
            continue
        if not item_text.startswith(("'", "{", "[")) and (": " in item_text or item_text.endswith(":")):
            raise UnusableLockfile(
                f"line {number}: mappings inline in a sequence entry are outside the lockfile subset: {item_text!r}"
            )
        sequence.items.append(_parse_inline_value(item_text, number))


def _split_key(content: str, number: int) -> tuple[str, str]:
    if content.startswith("'"):
        key, remainder = _parse_single_quoted(content, number)
        if not remainder.startswith(":"):
            raise UnusableLockfile(f"line {number}: quoted key without a separator")
        return key, remainder[1:].strip()
    for position, character in enumerate(content):
        if character == ":" and (position + 1 == len(content) or content[position + 1] == " "):
            key = content[:position].strip()
            if not key:
                raise UnusableLockfile(f"line {number}: empty mapping key")
            _reject_unquoted_marker(key, number)
            return key, content[position + 1 :].strip()
    raise UnusableLockfile(f"line {number}: line carries no `key: value` separator: {content!r}")


def _parse_single_quoted(text: str, number: int) -> tuple[str, str]:
    value: list[str] = []
    position = 1
    while position < len(text):
        character = text[position]
        if character == "'":
            if position + 1 < len(text) and text[position + 1] == "'":
                value.append("'")
                position += 2
                continue
            return "".join(value), text[position + 1 :].strip()
        value.append(character)
        position += 1
    raise UnusableLockfile(f"line {number}: single-quoted scalar is not closed")


def _workspace_double_quoted_key(text: str, number: int) -> tuple[str, str, bool]:
    position = 1
    unsupported = False
    while position < len(text):
        character = text[position]
        if character == '"':
            key = text[: position + 1] if unsupported else text[1:position]
            return key, text[position + 1 :].lstrip(), unsupported
        if character == "\\":
            unsupported = True
            position += 2
        else:
            position += 1
    raise UnusableLockfile(f"line {number}: double-quoted workspace key is not closed")


def _reject_unquoted_marker(text: str, number: int) -> None:
    if text.startswith(PLAIN_SCALAR_RESERVED_STARTS):
        raise UnusableLockfile(f"line {number}: unquoted scalar starts with a YAML indicator: {text!r}")


def _parse_inline_value(text: str, number: int, *, scope_keys: bool = False) -> object:
    value = text.strip()
    if not value:
        raise UnusableLockfile(f"line {number}: value is empty after the separator")
    if value.startswith("{"):
        node, remainder = _parse_flow_mapping(value, number, scope_keys=scope_keys)
        _reject_trailing(remainder, number)
        return node
    if value.startswith("["):
        node, remainder = _parse_flow_sequence(value, number)
        _reject_trailing(remainder, number)
        return node
    if value.startswith(("|", ">")):
        raise UnusableLockfile(f"line {number}: block scalars are outside the lockfile subset")
    if value.startswith("'"):
        scalar, remainder = _parse_single_quoted(value, number)
        _reject_trailing(remainder, number)
        return Scalar(scalar)
    if ": " in value or value.endswith(":"):
        raise UnusableLockfile(f"line {number}: unquoted scalar is ambiguous with a mapping: {value!r}")
    _reject_unquoted_marker(value, number)
    return Scalar(value)


def _reject_trailing(remainder: str, number: int) -> None:
    if remainder.strip():
        raise UnusableLockfile(f"line {number}: unexpected content after a value: {remainder.strip()!r}")


def _skip_spaces(text: str, position: int) -> int:
    while position < len(text) and text[position] == " ":
        position += 1
    return position


def _parse_flow_mapping(text: str, number: int, *, scope_keys: bool = False) -> tuple[Mapping, str]:
    mapping = Mapping(number)
    position = _skip_spaces(text, 1)
    if position < len(text) and text[position] == "}":
        return mapping, text[position + 1 :]
    while True:
        if position >= len(text):
            raise UnusableLockfile(f"line {number}: flow mapping does not close on its line")
        unsupported = False
        if scope_keys and text[position] == '"':
            key, remainder, unsupported = _workspace_double_quoted_key(text[position:], number)
            position = len(text) - len(remainder)
        elif text[position] == "'":
            key, remainder = _parse_single_quoted(text[position:], number)
            position = len(text) - len(remainder)
        else:
            separator = None
            for candidate in range(position, len(text)):
                if text[candidate] == ":" and (candidate + 1 == len(text) or text[candidate + 1] in " ,}"):
                    separator = candidate
                    break
            if separator is None:
                raise UnusableLockfile(
                    f"line {number}: flow mapping entry carries no key separator: {text[position:]!r}"
                )
            key = text[position:separator].strip()
            position = separator
            if not key:
                raise UnusableLockfile(f"line {number}: empty flow mapping key")
            _reject_unquoted_marker(key, number)
        if position >= len(text) or text[position] != ":":
            raise UnusableLockfile(f"line {number}: flow mapping key is not followed by its separator")
        position = _skip_spaces(text, position + 1)
        value, position = _parse_flow_value(text, position, number)
        mapping.add(key, value, number, unsupported=unsupported)
        position = _skip_spaces(text, position)
        if position >= len(text):
            raise UnusableLockfile(f"line {number}: flow mapping does not close on its line")
        if text[position] == ",":
            position = _skip_spaces(text, position + 1)
            if position < len(text) and text[position] == "}":
                return mapping, text[position + 1 :]
            continue
        if text[position] == "}":
            return mapping, text[position + 1 :]
        raise UnusableLockfile(f"line {number}: flow mapping entry is not followed by `,` or `}}`: {text[position:]!r}")


def _parse_flow_sequence(text: str, number: int) -> tuple[Sequence, str]:
    sequence = Sequence(number)
    position = _skip_spaces(text, 1)
    if position < len(text) and text[position] == "]":
        return sequence, text[position + 1 :]
    while True:
        value, position = _parse_flow_value(text, position, number)
        sequence.items.append(value)
        position = _skip_spaces(text, position)
        if position >= len(text):
            raise UnusableLockfile(f"line {number}: flow sequence does not close on its line")
        if text[position] == ",":
            position = _skip_spaces(text, position + 1)
            if position < len(text) and text[position] == "]":
                return sequence, text[position + 1 :]
            continue
        if text[position] == "]":
            return sequence, text[position + 1 :]
        raise UnusableLockfile(f"line {number}: flow sequence entry is not followed by `,` or `]`: {text[position:]!r}")


def _parse_flow_value(text: str, position: int, number: int) -> tuple[object, int]:
    if position >= len(text):
        raise UnusableLockfile(f"line {number}: flow collection entry carries no value")
    character = text[position]
    if character == "{":
        node, remainder = _parse_flow_mapping(text[position:], number)
        return node, len(text) - len(remainder)
    if character == "[":
        node, remainder = _parse_flow_sequence(text[position:], number)
        return node, len(text) - len(remainder)
    if character == "'":
        value, remainder = _parse_single_quoted(text[position:], number)
        return Scalar(value), len(text) - len(remainder)
    stop = len(text)
    for candidate in range(position, len(text)):
        if text[candidate] in ",]}":
            stop = candidate
            break
    value = text[position:stop].strip()
    if not value:
        raise UnusableLockfile(f"line {number}: flow collection entry carries no value")
    if value.startswith(PLAIN_SCALAR_RESERVED_STARTS):
        raise UnusableLockfile(f"line {number}: unquoted scalar starts with a YAML indicator: {value!r}")
    if ": " in value:
        raise UnusableLockfile(f"line {number}: unquoted flow scalar is ambiguous with a mapping: {value!r}")
    return Scalar(value), stop


def recorded_tarballs(documents: list[Mapping]) -> list[tuple[str, object]]:
    """Return `(entry path, node)` for every `tarball` key, in document order."""

    found: list[tuple[str, object]] = []
    for index, document in enumerate(documents):
        _collect_tarballs(document, [f"document {index}"], found)
    return found


def load_lockfile(path: Path) -> list[Mapping]:
    """Read and structurally validate the lockfile, or raise `UnusableLockfile`."""

    try:
        text = path.read_text(encoding="utf-8")
    except OSError as error:
        raise UnusableLockfile(f"cannot read {path}: {error}") from error
    except UnicodeDecodeError as error:
        raise UnusableLockfile(f"{path} is not UTF-8 text: {error}") from error
    if not text.strip():
        raise UnusableLockfile(f"{path} is empty")
    documents = parse_documents(text)
    if not any(
        isinstance(document.entries.get("lockfileVersion"), Scalar)
        and document.entries["lockfileVersion"].value.strip()
        for document in documents
    ):
        raise UnusableLockfile(f"{path} carries no lockfileVersion, so it is not a pnpm lockfile")
    return documents


def classify(entry_path: str, node: object, canonical_host: str = CANONICAL_REGISTRY_HOST) -> str | None:
    """Return why this recorded tarball URL is off-registry, or `None` when it is not."""

    if not isinstance(node, Scalar):
        return f"{entry_path}: recorded tarball is a collection, not a URL"
    value = node.value.strip()
    if not value:
        return f"{entry_path}: recorded tarball is empty"
    try:
        parts = urlsplit(value)
    except ValueError as error:
        return f"{entry_path}: recorded tarball does not parse as a URL: {value} ({error})"
    if parts.scheme != "https":
        return f"{entry_path}: recorded tarball is not https: {value}"
    if parts.hostname != canonical_host or parts.port is not None:
        host = parts.hostname or "<none>"
        port = f":{parts.port}" if parts.port is not None else ""
        return f"{entry_path}: recorded tarball host {host}{port} is not {canonical_host}: {value}"
    return None


def _collect_tarballs(node: object, trail: list[str], found: list[tuple[str, object]]) -> None:
    if trail[-1] == "tarball":
        found.append((".".join(trail), node))
        return
    if isinstance(node, Mapping):
        for key, value in node.entries.items():
            _collect_tarballs(value, [*trail, key], found)
    elif isinstance(node, Sequence):
        for index, item in enumerate(node.items):
            _collect_tarballs(item, [*trail, f"[{index}]"], found)


def _npmrc_key(key: str) -> tuple[str, bool]:
    paired = len(key) >= 2 and key[0] == key[-1] and key[0] in "\"'"
    spelling = key[1:-1] if paired else key
    if not any(char in spelling for char in "\"'\\"):
        return spelling.lower(), True
    # INI can expose a registry key through JSON escapes or nested quotes.
    # Use the decoded name to identify these routes, but don't bind them.
    encoded = spelling if paired and key[0] == "'" else key
    if encoded.startswith('"'):
        try:
            return json.loads(encoded).lower(), False
        except ValueError:
            pass
    return spelling.lower(), False


def _npmrc_declarations(text: str, path: Path) -> tuple[dict[str, str | None], list[str]]:
    routes: dict[str, str | None] = {}
    duplicates: set[str] = set()
    refusals: list[str] = []
    for line in text.removeprefix("\ufeff").splitlines():
        entry = line.strip()
        if not entry or entry.startswith(("#", ";")):
            continue
        key, separator, assigned = entry.partition("=")
        key = key.strip()
        route, simple = _npmrc_key(key)
        registry_key = route == REGISTRY_ROUTE or route.endswith(f":{REGISTRY_ROUTE}")
        scoped = route.startswith("@") and registry_key
        if scoped:
            scope = route.removesuffix(f":{REGISTRY_ROUTE}")
            simple = simple and len(scope) > 1 and not any(char.isspace() or char in ":[]#;" for char in scope)
        if (not simple or not registry_key) and (registry_key or NPMRC_REGISTRY_KEY.match(route)):
            refusals.append(f"unsupported registry route key {key!r} in {path}")
            continue
        ordinary = route == REGISTRY_ROUTE or scoped
        assigned = assigned.strip()
        if len(assigned) >= 2 and assigned[0] == assigned[-1] and assigned[0] in "\"'":
            assigned = assigned[1:-1]
        if not separator:
            if REGISTRY_ROUTE in route:
                refusals.append(f"{NPMRC_NAME}: line {entry!r} names a registry route without a value")
            if ordinary:
                routes.setdefault(route, None)
            continue
        if registry_key:
            if not assigned:
                refusals.append(f"{NPMRC_NAME}: line {entry!r} declares the {route} route with an empty value")
                if ordinary:
                    routes.setdefault(route, None)
            elif ordinary:
                previous = routes.get(route)
                if previous is not None and previous != assigned and route not in duplicates:
                    refusals.append(
                        f"{route} has conflicting duplicate declarations in repo {NPMRC_NAME}: "
                        f"{path}: {previous}; {assigned}"
                    )
                    duplicates.add(route)
                routes[route] = assigned
            else:
                refusals.append(f"{NPMRC_NAME}: named route {route} does not resolve to a scope this check can bind")
            continue
        if route.startswith("//") or any(marker in route for marker in CREDENTIAL_ROUTE_MARKERS):
            override = key if key.startswith(("\"", "'")) else entry
            refusals.append(
                f"{NPMRC_NAME}: line {override!r} configures a registry credential or host override this check cannot bind"
            )
    return routes, refusals


class _WorkspaceRoutes(NamedTuple):
    routes: dict[str, str | None]
    default_blocked: bool
    scopes_blocked: bool
    refusals: list[str]


def _workspace_routes(text: str, path: Path) -> _WorkspaceRoutes:
    try:
        documents = _parse_documents(text.removeprefix("\ufeff"), "root")
        if len(documents) != 1:
            raise UnusableLockfile(f"expected exactly one nonempty mapping document, found {len(documents)}")
    except UnusableLockfile as error:
        raise UnusableConfiguration(f"{WORKSPACE_NAME} is outside the parseable subset: {error}") from error
    document = documents[0]
    routes: dict[str, str | None] = {}
    refusals: list[str] = []
    default_blocked = scopes_blocked = bool(document.unsupported_keys)
    if document.unsupported_keys:
        refusals.extend(f"unsupported workspace route key {key} in {path}" for key in document.unsupported_keys)
    declared = document.entries.get(REGISTRY_ROUTE)
    if declared is not None:
        routes[REGISTRY_ROUTE] = (declared.value.strip() or None) if isinstance(declared, Scalar) else None
        if routes[REGISTRY_ROUTE] is None:
            refusals.append(f"{WORKSPACE_NAME} declares the {REGISTRY_ROUTE} route without a usable value")
    scoped = document.entries.get(REGISTRIES_KEY)
    if scoped is not None and not isinstance(scoped, Mapping):
        refusals.append(f"{WORKSPACE_NAME} {REGISTRIES_KEY} is not a mapping of scope to registry")
        scopes_blocked = True
    elif isinstance(scoped, Mapping):
        if scoped.unsupported_keys:
            scopes_blocked = True
            refusals.extend(f"unsupported workspace route key {key} in {path}" for key in scoped.unsupported_keys)
        for scope, value in scoped.entries.items():
            if not scope.startswith("@"):
                continue
            route = f"{scope}:{REGISTRY_ROUTE}"
            routes[route] = (value.value.strip() or None) if isinstance(value, Scalar) else None
            if routes[route] is None:
                refusals.append(f"{WORKSPACE_NAME} {REGISTRIES_KEY}.{scope} declares no usable registry")
    return _WorkspaceRoutes(routes, default_blocked, scopes_blocked, refusals)


class _RegistryDeclaration(NamedTuple):
    value: str
    source: str


class _RegistryResolution(NamedTuple):
    routes: dict[str, _RegistryDeclaration]
    default_declared: bool
    refusals: list[str]
    empty_report: str


def _read_declaration(path: Path) -> str | None:
    try:
        return path.read_text(encoding="utf-8")
    except FileNotFoundError:
        return None
    except OSError as error:
        raise UnusableConfiguration(f"cannot read {path}: {error}") from error
    except UnicodeDecodeError as error:
        raise UnusableConfiguration(f"{path} is not UTF-8 text: {error}") from error


def resolve_install_registries(
    explicit: str | None, repository_root: Path | None = None
) -> _RegistryResolution:
    """Resolve each route from the workspace or, only on its absence, from .npmrc."""
    if explicit is not None:
        return _RegistryResolution({REGISTRY_ROUTE: _RegistryDeclaration(explicit, "flag: --registry")}, True, [], "")
    root = REPOSITORY_ROOT if repository_root is None else repository_root
    workspace = root / WORKSPACE_NAME
    npmrc = root / NPMRC_NAME
    workspace_source = f"repo {WORKSPACE_NAME}: {workspace}"
    npmrc_source = f"repo {NPMRC_NAME}: {npmrc}"
    workspace_text = _read_declaration(workspace)
    declared = (
        _WorkspaceRoutes({}, False, False, [])
        if workspace_text is None
        else _workspace_routes(workspace_text, workspace)
    )
    npmrc_text = _read_declaration(npmrc)
    npmrc_routes, npmrc_refusals = _npmrc_declarations(npmrc_text, npmrc) if npmrc_text is not None else ({}, [])
    refusals = [*declared.refusals, *npmrc_refusals]
    routes = {
        route: _RegistryDeclaration(value, workspace_source)
        for route, value in declared.routes.items()
        if value is not None
    }
    for route, value in npmrc_routes.items():
        if value is None:
            continue
        if route in declared.routes:
            winner = routes.get(route)
            if winner is not None and winner.value != value:
                refusals.append(
                    f"{route} declared but overridden: {winner.value} (from {winner.source}); "
                    f"{value} (from {npmrc_source})"
                )
        elif not (declared.default_blocked if route == REGISTRY_ROUTE else declared.scopes_blocked):
            routes[route] = _RegistryDeclaration(value, npmrc_source)

    default = routes.pop(REGISTRY_ROUTE, None)
    if default is not None:
        routes = {REGISTRY_ROUTE: default, **routes}
    default_declared = declared.default_blocked or REGISTRY_ROUTE in declared.routes or REGISTRY_ROUTE in npmrc_routes
    empty_report = ""
    if not routes:
        if declared.routes or declared.default_blocked or declared.scopes_blocked:
            empty_report = f"install registry: none usable (from {workspace_source}; not an input: {CANONICAL_REGISTRY})"
        elif npmrc_routes:
            empty_report = f"install registry: none usable (from {npmrc_source}; not an input: {CANONICAL_REGISTRY})"
        else:
            empty_report = (
                f"install registry: none declared (from no declaration: {workspace} and {npmrc}; "
                f"not an input: {CANONICAL_REGISTRY})"
            )
    return _RegistryResolution(routes, default_declared, refusals, empty_report)


def is_canonical_registry(registry: str) -> bool:
    try:
        parts = urlsplit(registry)
        return parts.scheme == "https" and parts.hostname == CANONICAL_REGISTRY_HOST and parts.port is None
    except ValueError:
        return False


def _registry_reports(resolution: _RegistryResolution) -> list[str]:
    if not resolution.routes:
        return [resolution.empty_report]
    return [f"install registry: {route}={value} (from {source})" for route, (value, source) in resolution.routes.items()]


def _install_registry_refusals(resolution: _RegistryResolution) -> list[str]:
    refusals = list(resolution.refusals)
    if not resolution.default_declared:
        refusals.append(
            f"no {REGISTRY_ROUTE} route is declared by --registry or the install root's {WORKSPACE_NAME} or {NPMRC_NAME}"
        )
    for route, (value, _) in resolution.routes.items():
        if not is_canonical_registry(value):
            refusals.append(f"{route}={value} is not {CANONICAL_REGISTRY_HOST}")
    return refusals


def _parse_arguments(argv: list[str] | None) -> argparse.Namespace:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument(
        "--lockfile",
        type=Path,
        default=DEFAULT_LOCKFILE,
        help="pnpm lockfile to verify (default: the repository's pnpm-lock.yaml)",
    )
    parser.add_argument(
        "--registry",
        default=None,
        help=(
            "gate-only override that bypasses both declaration files; otherwise use install-root "
            "pnpm-workspace.yaml with .npmrc fallback only for absent routes"
        ),
    )
    return parser.parse_args(argv)


def main(argv: list[str] | None = None) -> int:
    args = _parse_arguments(argv)
    try:
        resolution = resolve_install_registries(args.registry)
    except UnusableConfiguration as error:
        print(f"cannot verify lockfile registry provenance: {error}", file=sys.stderr)
        return 2
    reports = _registry_reports(resolution)
    try:
        entries = recorded_tarballs(load_lockfile(args.lockfile))
    except UnusableLockfile as error:
        print(f"cannot verify lockfile registry provenance: {error}", file=sys.stderr)
        for report in reports:
            print(report, file=sys.stderr)
        return 2
    if not entries:
        refusals = _install_registry_refusals(resolution)
        if refusals:
            print(
                f"cannot verify lockfile registry provenance: {args.lockfile} records no tarball URL and its "
                "install registry is not established as canonical, so every recorded entry would be rebuilt "
                "from a registry this check must not vouch for",
                file=sys.stderr,
            )
            for refusal in refusals:
                print(f"  {refusal}", file=sys.stderr)
            print(UNPROVEN_TESTIMONY, file=sys.stderr)
            for report in reports:
                print(report, file=sys.stderr)
            return 2
        declared = ", ".join(f"{route}={declaration.value}" for route, declaration in resolution.routes.items())
        print(
            f"{args.lockfile} records no tarball URL: its registry provenance is unproven by URL, and every "
            f"recorded entry is reconstructible from the install registry {declared}, which `pnpm install "
            "--frozen-lockfile` rebuilds each tarball URL from"
        )
        print(UNPROVEN_TESTIMONY)
        for report in reports:
            print(report)
        return 0
    problems = [
        problem for problem in (classify(entry_path, node) for entry_path, node in entries) if problem is not None
    ]
    if problems:
        print(
            f"{len(problems)} of {len(entries)} recorded tarball URL(s) in "
            f"{args.lockfile} are not on {CANONICAL_REGISTRY_HOST}:",
            file=sys.stderr,
        )
        for problem in problems:
            print(f"  {problem}", file=sys.stderr)
        for report in reports:
            print(report, file=sys.stderr)
        return 1
    print(
        f"verified every recorded tarball URL in {args.lockfile} sits on "
        f"{CANONICAL_REGISTRY_HOST}: {len(entries)} entries checked"
    )
    for report in reports:
        print(report)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
