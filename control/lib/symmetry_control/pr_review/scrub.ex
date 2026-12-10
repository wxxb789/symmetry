defmodule SymmetryControl.PrReview.Scrub do
  @moduledoc """
  Unified Mode 3 PR review export path policy, unified diff filtering, and
  pre-egress credential scrubbing shared by `PrReview.Packet` and `PrReview.Reviewer`.
  """

  alias SymmetryControl.Workrooms.Support

  @max_diff_bytes 262_144
  @max_file_bytes 65_536
  @max_metadata_bytes 8_192
  @excluded_prefixes [".git/", ".agents/", ".claude/", ".codex/", ".opencode/", ".github/hooks/", "hooks/", "skills/"]
  @excluded_names [".mcp.json", ".env", ".env.local", ".env.production", "id_rsa", "id_ed25519"]

  # P1-10: Pre-egress credential & secret scrubbing patterns aligned with the daemon scrubber,
  # covering common tokens, Bearer/Basic headers, private keys, AND quoted/unquoted
  # JSON/YAML/TOML/env credential assignments (`"api_key": "..."`, `'secret': '...'`, `token=...`).
  @sensitive_key_names ~s(api[_-]?key|secret[_-]?key|access[_-]?token|auth[_-]?token|client[_-]?secret|private[_-]?key|password|passwd|pwd|db_password|secret|token)

  @yaml_block_scalar_header_regex ~r/(?i)^([ \t]*)(?:[-+*][ \t]+)?["']?(?:#{@sensitive_key_names})["']?\s*:\s*(?:[|>][+-]?[0-9]*|&[A-Za-z0-9_-]+)?(?:\s+#.*)?\r?$/
  @yaml_inline_block_scalar_regex ~r/(?i)(?:^|\n)([ \t]*)(?:[-+*][ \t]+)?["']?(?:#{@sensitive_key_names})["']?\s*:\s*[|>][+-]?[0-9]*(?:\s+#.*)?\r?\n/

  @secret_scrub_patterns [
    ~r/-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z0-9 ]*PRIVATE KEY-----/,
    ~r/\bsk-ant-[A-Za-z0-9_\-]{16,}\b/,
    ~r/\bsk-proj-[A-Za-z0-9_\-]{16,}\b/,
    ~r/\bsk-[A-Za-z0-9_\-]{20,}\b/,
    ~r/\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{20,}\b/,
    ~r/\bgithub_pat_[A-Za-z0-9_]{20,}\b/,
    ~r/\bglpat-[A-Za-z0-9_\-]{16,}\b/,
    ~r/\bxox[baprs]-[A-Za-z0-9\-]{10,}\b/,
    ~r/\bAKIA[0-9A-Z]{16}\b/,
    ~r/\bsig=[A-Za-z0-9%+\/=_\-]{20,}/,
    ~r/\beyJ[A-Za-z0-9_\-]{8,}\.[A-Za-z0-9_\-]{8,}\.[A-Za-z0-9_\-]{8,}\b/,
    ~r/\bsym_(?:inst|run|sess|recall|ws)_[A-Za-z0-9_\-]{16,}\b/,
    ~r/(?i)\bBearer\s+[A-Za-z0-9._\-~+\/]+=*/,
    ~r/(?i)\bBasic\s+[A-Za-z0-9+\/=]{12,}/,
    ~r/(?i)(["']?\b(?:#{@sensitive_key_names})\b["']?\s*[:=]\s*)(?:(["'])(?:(?!\2)[^\\]|\\.)+\2|[^\s"',;}{\\]+)/
  ]

  @doc """
  Recursively scrubs decoded structured packet values BEFORE JSON encoding (P1-10).
  Fails closed with `{:error, :egress_scrub_withheld}` if any value is non-UTF-8 binary
  or unsupported type.

  Only the known `"diff"` field uses `:diff` mode; all blobs, docs, metadata, and
  other fields default strictly to `:plain` mode so YAML `---` document markers or
  leading spaces are NEVER treated as unified diff prefixes!
  """
  @spec scrub_structured(term()) :: {:ok, term()} | {:error, :egress_scrub_withheld}
  def scrub_structured(value), do: scrub_structured(value, :plain)

  defp scrub_structured(value, mode) when is_binary(value) do
    if String.valid?(value) and not String.contains?(value, <<0>>) do
      {:ok, scrub_secrets(value, mode: mode)}
    else
      {:error, :egress_scrub_withheld}
    end
  end

  defp scrub_structured(value, _mode) when is_map(value) do
    Enum.reduce_while(value, {:ok, %{}}, fn {k, v}, {:ok, acc} ->
      field_mode = if k == "diff", do: :diff, else: :plain

      with {:ok, sk} <- scrub_map_key(k),
           {:ok, sv} <- scrub_structured(v, field_mode) do
        {:cont, {:ok, Map.put(acc, sk, sv)}}
      else
        {:error, reason} -> {:halt, {:error, reason}}
      end
    end)
  end

  defp scrub_structured(value, _mode) when is_list(value) do
    value
    |> Enum.reduce_while({:ok, []}, fn item, {:ok, acc} ->
      case scrub_structured(item, :plain) do
        {:ok, scrubbed} -> {:cont, {:ok, [scrubbed | acc]}}
        {:error, reason} -> {:halt, {:error, reason}}
      end
    end)
    |> case do
      {:ok, list} -> {:ok, Enum.reverse(list)}
      {:error, reason} -> {:error, reason}
    end
  end

  defp scrub_structured(value, _mode) when is_number(value) or is_boolean(value) or is_nil(value), do: {:ok, value}
  defp scrub_structured(_unsupported, _mode), do: {:error, :egress_scrub_withheld}

  @doc """
  Post-scrub fail-closed verification over the final serialized egress payload (P1-10).
  Rejects with `{:error, :egress_scrub_withheld}` if ANY configured secret literal (of ANY
  non-empty length!) or high-confidence secret pattern still survives, or if invalid UTF-8.
  """
  @spec verify_safe_egress(binary(), keyword()) :: :ok | {:error, :egress_scrub_withheld}
  def verify_safe_egress(text, opts \\ [])

  def verify_safe_egress(text, opts) when is_binary(text) do
    mode = Keyword.get(opts, :mode, :plain)

    cond do
      not String.valid?(text) or String.contains?(text, <<0>>) ->
        {:error, :egress_scrub_withheld}

      Enum.any?(configured_provider_secrets(), &String.contains?(text, &1)) ->
        {:error, :egress_scrub_withheld}

      has_unredacted_yaml_multiline_secret?(text, mode) ->
        {:error, :egress_scrub_withheld}

      Enum.any?(@secret_scrub_patterns, fn regex ->
        regex
        |> Regex.scan(text)
        |> Enum.any?(fn [match | _] -> not String.contains?(match, "[REDACTED:SECRET]") end)
      end) ->
        {:error, :egress_scrub_withheld}

      true ->
        :ok
    end
  end

  def verify_safe_egress(_other, _opts), do: {:error, :egress_scrub_withheld}

  @doc """
  Recursively verifies every decoded string leaf in a scrubbed structured value
  against `verify_safe_egress/1` BEFORE encoding so nested JSON/YAML/TOML snippets
  inside string fields are checked directly without JSON-escaping ambiguity (P1-10).
  """
  @spec verify_safe_structured(term()) :: :ok | {:error, :egress_scrub_withheld}
  def verify_safe_structured(value), do: verify_safe_structured(value, :plain)

  defp verify_safe_structured(value, mode) when is_binary(value), do: verify_safe_egress(value, mode: mode)

  defp verify_safe_structured(value, _mode) when is_map(value) do
    Enum.reduce_while(value, :ok, fn {k, v}, :ok ->
      field_mode = if k == "diff", do: :diff, else: :plain

      with :ok <- verify_safe_egress(k, mode: :plain),
           :ok <- verify_safe_structured(v, field_mode) do
        {:cont, :ok}
      else
        {:error, reason} -> {:halt, {:error, reason}}
      end
    end)
  end

  defp verify_safe_structured(value, _mode) when is_list(value) do
    Enum.reduce_while(value, :ok, fn item, :ok ->
      case verify_safe_structured(item, :plain) do
        :ok -> {:cont, :ok}
        {:error, reason} -> {:halt, {:error, reason}}
      end
    end)
  end

  defp verify_safe_structured(value, _mode) when is_number(value) or is_boolean(value) or is_nil(value), do: :ok
  defp verify_safe_structured(_other, _mode), do: {:error, :egress_scrub_withheld}

  defp scrub_map_key(key) when is_binary(key) do
    if String.valid?(key) and not String.contains?(key, <<0>>) do
      {:ok, scrub_secrets(key, mode: :plain)}
    else
      {:error, :egress_scrub_withheld}
    end
  end

  defp scrub_map_key(_other), do: {:error, :egress_scrub_withheld}

  @doc """
  Scrubs known secret patterns and configured credentials from egress packet text (P1-10).

  `opts`:
  - `mode: :plain` (default): never strips leading `---`, `+`, `-`, or ` ` as unified diff markers.
  - `mode: :diff`: strips unified diff prefixes ONLY for actual diff hunks.
  """
  @spec scrub_secrets(String.t(), keyword()) :: String.t()
  def scrub_secrets(text, opts \\ [])

  def scrub_secrets(text, opts) when is_binary(text) do
    mode = Keyword.get(opts, :mode, :plain)
    # P1-10: Scrub multiline YAML block-scalar & indented sensitive-key blocks BEFORE
    # single-line assignment scrubbing so block headers (`api_key: |`, `token: >-`, etc.)
    # NEVER lose their context and leave indented secret lines behind!
    multiline_scrubbed = scrub_yaml_multiline_secrets(text, mode)

    scrubbed_patterns =
      Enum.reduce(@secret_scrub_patterns, multiline_scrubbed, fn regex, acc ->
        Regex.replace(regex, acc, fn match ->
          if String.contains?(match, "[REDACTED:SECRET]") do
            match
          else
            "[REDACTED:SECRET]"
          end
        end)
      end)

    Enum.reduce(configured_provider_secrets(), scrubbed_patterns, fn secret, acc ->
      String.replace(acc, secret, "[REDACTED:SECRET]")
    end)
  end

  def scrub_secrets(other, _opts), do: other

  # P1-10: Scrubs YAML block-scalar (`|`, `>`, `|-`, `>-`, `|+`, `>+`) and indented
  # multiline sensitive-key blocks. Diff-prefix stripping is gated EXPLICITLY on
  # `mode == :diff` — NEVER inferred from arbitrary punctuation like YAML `---` markers!
  defp scrub_yaml_multiline_secrets(text, mode) do
    lines = String.split(text, "\n")
    diff_mode? = mode == :diff

    {rev_lines, _state} =
      Enum.reduce(lines, {[], :normal}, fn line, {acc, state} ->
        {diff_prefix, content} = split_diff_line_prefix(line, diff_mode?)

        case state do
          {:in_block, base_indent} ->
            cond do
              diff_mode? and diff_section_boundary?(line) ->
                {[line | acc], :normal}

              String.trim(content) == "" ->
                {[line | acc], {:in_block, base_indent}}

              leading_indent_width(content) > base_indent ->
                {[diff_prefix <> "[REDACTED:SECRET]" | acc], {:in_block, base_indent}}

              true ->
                process_yaml_header_line(line, diff_prefix, content, acc)
            end

          :normal ->
            if diff_mode? and diff_section_boundary?(line) do
              {[line | acc], :normal}
            else
              process_yaml_header_line(line, diff_prefix, content, acc)
            end
        end
      end)

    rev_lines |> Enum.reverse() |> Enum.join("\n")
  end

  defp process_yaml_header_line(line, diff_prefix, content, acc) do
    case Regex.run(@yaml_block_scalar_header_regex, content) do
      [_full, indent] ->
        base_indent = leading_indent_width(indent)
        {[diff_prefix <> indent <> "[REDACTED:SECRET]" | acc], {:in_block, base_indent}}

      nil ->
        {[line | acc], :normal}
    end
  end

  defp has_unredacted_yaml_multiline_secret?(text, mode) do
    if Regex.match?(@yaml_inline_block_scalar_regex, text) do
      true
    else
      lines = String.split(text, "\n")
      diff_mode? = mode == :diff

      {found?, _state} =
        Enum.reduce_while(lines, {false, :normal}, fn line, {_found, state} ->
          {_diff_prefix, content} = split_diff_line_prefix(line, diff_mode?)

          case state do
            {:in_block, base_indent} ->
              cond do
                diff_mode? and diff_section_boundary?(line) ->
                  {:cont, {false, :normal}}

                String.trim(content) == "" ->
                  {:cont, {false, {:in_block, base_indent}}}

                leading_indent_width(content) > base_indent ->
                  if String.contains?(content, "[REDACTED:SECRET]") do
                    {:cont, {false, {:in_block, base_indent}}}
                  else
                    {:halt, {true, :done}}
                  end

                true ->
                  {:cont, {false, next_yaml_scan_state(content)}}
              end

            :normal ->
              next_state =
                if diff_mode? and diff_section_boundary?(line),
                  do: :normal,
                  else: next_yaml_scan_state(content)

              {:cont, {false, next_state}}
          end
        end)

      found?
    end
  end

  defp next_yaml_scan_state(content) do
    case Regex.run(@yaml_block_scalar_header_regex, content) do
      [_full, indent] -> {:in_block, leading_indent_width(indent)}
      nil -> :normal
    end
  end

  # P1-10: Strip the 1-byte unified-diff marker (` `, `+`, or `-`) ONLY in explicit `:diff`
  # mode; in `:plain` mode NEVER strip leading `---`, `+`, `-`, or ` ` so plain YAML
  # documents with `---` separators and indented block scalars stay intact!
  defp split_diff_line_prefix(<<prefix::binary-size(1), rest::binary>>, true) when prefix in [" ", "+", "-"],
    do: {prefix, rest}

  defp split_diff_line_prefix(line, _diff_mode?), do: {"", line}

  defp diff_section_boundary?(line) do
    String.starts_with?(line, "diff --git ") or
      String.starts_with?(line, "@@ ") or
      String.starts_with?(line, "--- ") or
      String.starts_with?(line, "+++ ")
  end

  defp leading_indent_width(str) do
    str
    |> String.graphemes()
    |> Enum.take_while(&(&1 in [" ", "\t"]))
    |> Enum.reduce(0, fn
      "\t", acc -> acc + 2
      " ", acc -> acc + 1
    end)
  end

  @doc """
  ONE unified export permission decision shared across BOTH diff hunks AND changed-file /
  doc blobs (P1-10): checks prohibited paths AND trusted `exportable_to_pr_review` doc
  consent on BOTH old_path (if present) and new_path.
  """
  @spec allowed_export_path?(String.t() | nil, String.t() | nil) :: boolean()
  def allowed_export_path?(old_path, new_path) do
    usable_change_entry?(new_path, old_path) and
      doc_consent_allowed?(new_path) and
      (is_nil(old_path) or old_path == "" or doc_consent_allowed?(old_path))
  end

  @doc "True when `path` resides under `docs/`."
  @spec doc_path?(term()) :: boolean()
  def doc_path?(path) when is_binary(path) do
    path |> String.trim_leading("/") |> String.starts_with?("docs/")
  end

  def doc_path?(_path), do: false

  @doc "Filters raw unified git diff sections through `allowed_export_path?/2`."
  @spec filter_unified_diff(String.t()) :: String.t()
  def filter_unified_diff(raw_diff) when is_binary(raw_diff) do
    raw_diff
    |> String.split(~r/(?=^diff --git )/m, trim: true)
    |> Enum.filter(&diff_section_allowed?/1)
    |> Enum.join("")
  end

  @doc "Computes a unified diff section between base and head text."
  @spec build_unified_diff_section(String.t(), String.t(), String.t() | nil, String.t() | nil) :: String.t()
  def build_unified_diff_section(old_path, new_path, base_text, head_text) do
    build_typed_diff_section(old_path, new_path, side_state(base_text), side_state(head_text))
  end

  # P1-09: Distinguish absent-by-change-type (`:absent` -> `/dev/null`) from
  # present-but-unrepresentable (`{:omitted, reason}` -> explicit marker, NEVER `/dev/null`!).
  @doc false
  def build_typed_diff_section(old_path, new_path, base_side, head_side) do
    case {base_side, head_side} do
      {{:omitted, reason}, _} ->
        omitted_diff_section(old_path, new_path, reason)

      {_, {:omitted, reason}} ->
        omitted_diff_section(old_path, new_path, reason)

      {:absent, :absent} ->
        ""

      {b, h} ->
        base_text = unwrap_side(b)
        head_text = unwrap_side(h)
        old_lines = split_diff_lines(base_text)
        new_lines = split_diff_lines(head_text)
        old_hdr = if b == :absent, do: "/dev/null", else: "a/#{old_path}"
        new_hdr = if h == :absent, do: "/dev/null", else: "b/#{new_path}"

        body_lines =
          old_lines
          |> List.myers_difference(new_lines)
          |> Enum.flat_map(fn
            {:eq, lines} -> Enum.map(lines, &(" " <> &1))
            {:del, lines} -> Enum.map(lines, &("-" <> &1))
            {:ins, lines} -> Enum.map(lines, &("+" <> &1))
          end)

        old_start = if old_lines == [], do: 0, else: 1
        new_start = if new_lines == [], do: 0, else: 1

        "diff --git a/#{old_path} b/#{new_path}\n" <>
          "--- #{old_hdr}\n" <>
          "+++ #{new_hdr}\n" <>
          "@@ -#{old_start},#{length(old_lines)} +#{new_start},#{length(new_lines)} @@\n" <>
          Enum.join(body_lines, "\n") <> "\n"
    end
  end

  defp omitted_diff_section(old_path, new_path, reason) do
    "diff --git a/#{old_path} b/#{new_path}\n" <>
      "--- a/#{old_path}\n" <>
      "+++ b/#{new_path}\n" <>
      "[binary/oversized blob omitted: #{reason}]\n"
  end

  defp side_state(nil), do: :absent
  defp side_state(text) when is_binary(text), do: {:text, text}

  defp unwrap_side(:absent), do: nil
  defp unwrap_side({:text, text}), do: text

  @doc "Bounds diff bytes cleanly at `@max_diff_bytes`."
  @spec bound_diff(String.t()) :: String.t()
  def bound_diff(diff) do
    marker = "\n[truncated at #{@max_diff_bytes} bytes]\n"

    if byte_size(diff) > @max_diff_bytes do
      Support.truncate_utf8_bytes(diff, @max_diff_bytes - byte_size(marker)) <> marker
    else
      diff
    end
  end

  @doc "Scrubs untrusted metadata fields and frames them inside `<untrusted-pr-data>`."
  @spec untrusted_metadata(map()) :: String.t()
  def untrusted_metadata(fields) do
    scrubbed = Map.new(fields, fn {k, v} -> {k, scrub_secrets(to_string(v || ""))} end)

    escape = fn value, limit ->
      (value || "")
      |> to_string()
      |> String.replace("</untrusted-pr-data>", "&lt;/untrusted-pr-data&gt;")
      |> String.replace("<untrusted-pr-data>", "&lt;untrusted-pr-data&gt;")
      |> String.replace("</exported-pr-packet>", "&lt;/exported-pr-packet&gt;")
      |> Support.truncate_utf8_bytes(limit)
    end

    open_tag = "<untrusted-pr-data>\n"
    close_tag = "\n</untrusted-pr-data>\n"

    header =
      "repository: " <>
        escape.(scrubbed.repository, 512) <>
        "\nauthor: " <>
        escape.(scrubbed.author, 256) <>
        "\ntitle: " <>
        escape.(scrubbed.title, 512) <>
        "\nbody: "

    overhead = byte_size(open_tag) + byte_size(header) + byte_size(close_tag)
    body_budget = max(@max_metadata_bytes - overhead, 0)
    body = escape.(scrubbed.body, body_budget)

    open_tag <> header <> body <> close_tag
  end

  @doc "Builds one bounded, scrubbed blob entry."
  @spec build_blob_entry(String.t(), binary()) :: {:ok, map() | nil}
  def build_blob_entry(path, decoded) do
    cond do
      byte_size(decoded) > @max_file_bytes ->
        {:ok, nil}

      not String.valid?(decoded) ->
        {:ok, nil}

      true ->
        scrubbed_path = scrub_secrets(path)
        scrubbed = scrub_secrets(decoded)

        {:ok,
         %{
           "path" => scrubbed_path,
           "blob_sha256" => Base.encode16(:crypto.hash(:sha256, scrubbed), case: :lower),
           "size" => byte_size(scrubbed),
           "content" => scrubbed
         }}
    end
  end

  defp diff_section_allowed?(section) do
    case Regex.run(~r/^diff --git a\/(.+?) b\/(.+?)$/m, section) do
      [_full, old_path, new_path] ->
        allowed_export_path?(String.trim(old_path), String.trim(new_path))

      _other ->
        String.trim(section) == ""
    end
  end

  defp split_diff_lines(nil), do: []
  defp split_diff_lines(""), do: []
  defp split_diff_lines(text), do: text |> String.trim_trailing("\n") |> String.split("\n")

  defp doc_consent_allowed?(path) do
    if doc_path?(path), do: exportable_doc_path?(path), else: true
  end

  defp usable_change_entry?(path, nil), do: usable_path?(path)
  defp usable_change_entry?(path, ""), do: usable_path?(path)
  defp usable_change_entry?(path, prev), do: usable_path?(path) and usable_path?(prev)

  defp usable_path?(path) when is_binary(path) and path != "" do
    normalized = String.trim_leading(path, "/")
    basename = normalized |> String.split("/") |> List.last()

    not String.starts_with?(normalized, @excluded_prefixes) and
      not Enum.any?(@excluded_prefixes, &String.contains?(normalized, "/" <> &1)) and
      basename not in @excluded_names and
      not String.starts_with?(basename, ".env.") and
      not String.contains?(normalized, "..") and
      byte_size(normalized) <= 512
  end

  defp usable_path?(_path), do: false

  defp exportable_doc_path?(path) when is_binary(path) do
    allowed =
      :symmetry_control
      |> Application.get_env(:pr_review, [])
      |> Keyword.get(:exportable_to_pr_review, [])

    is_list(allowed) and path in allowed and String.ends_with?(path, ".md")
  end

  defp configured_provider_secrets do
    cfg = Application.get_env(:symmetry_control, :pr_review, [])
    providers = Keyword.get(cfg, :providers, %{})

    # P1-10: Scrub configured secret literals of ANY non-empty length (no 8-byte floor!).
    [cfg[:api_key], get_in(providers, [:github, :token]), get_in(providers, [:azure_devops, :token])]
    |> Enum.filter(&(is_binary(&1) and String.trim(&1) != ""))
    |> Enum.uniq()
    |> Enum.sort_by(&byte_size/1, :desc)
  end
end
