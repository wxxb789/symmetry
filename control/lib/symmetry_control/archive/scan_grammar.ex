defmodule SymmetryControl.Archive.ScanGrammar do
  @moduledoc """
  Explicit, bounded O(n) linear-time scan grammar for `symmetry_scan`.

  Strictly RE2-equivalent safe linear subset (case-insensitive):
  - Literal substrings
  - `|` alternation between non-empty clauses
  - `.*` default RE2 wildcard within a clause (matches any characters EXCEPT `\n`)
  - `^` start-of-string and `$` end-of-string anchors (default RE2 non-multiline
    mode; `^$` matches ONLY an empty field `""`)
  - Backslash escapes for grammar metacharacters: `\\|`, `\\*`, `\\.`, `\\^`, `\\$`, `\\\\`

  Any unsupported RE2 syntax — bare `*` (not preceded by `.` or `\\`),
  character classes (`[...]`), groups (`(...)`), quantifiers (`+`, `?`,
  `{...}`), lone `.` wildcard,
  unsupported escapes (e.g. `\\d`, `\\1`, `\\k<...>`), trailing backslash, or
  mid-clause anchors — is explicitly rejected with `{:error, :invalid}` so
  callers receive JSON-RPC `-32602` instead of non-RE2 glob or literal fallback.
  """

  @max_pattern_bytes 256

  @spec compile(term()) :: {:ok, (String.t(), String.t() -> boolean())} | {:error, :invalid}
  def compile(nil), do: {:error, :invalid}
  def compile(""), do: {:error, :invalid}

  def compile(pattern) when is_binary(pattern) do
    if byte_size(pattern) > @max_pattern_bytes do
      {:error, :invalid}
    else
      with {:ok, raw_branches} <- split_branches(pattern),
           {:ok, branches} <- compile_branches(raw_branches) do
        {:ok,
         fn text, tool ->
           down_text = String.downcase(text)
           down_tool = String.downcase(tool)

           Enum.any?(branches, fn branch ->
             match_branch?(down_text, branch) or match_branch?(down_tool, branch)
           end)
         end}
      end
    end
  end

  def compile(_), do: {:error, :invalid}

  defp split_branches(pattern) do
    case tokenize(pattern, [], [], []) do
      {:ok, branches} ->
        if branches == [] or Enum.any?(branches, &(&1 == [])), do: {:error, :invalid}, else: {:ok, branches}

      :error ->
        {:error, :invalid}
    end
  end

  # Tokenizes into a list of branches, each branch being a list of tokens:
  # `:anchor_start`, `:anchor_end`, `:wildcard`, `{:lit, char}`.
  defp tokenize(<<>>, current_branch, current_lit, branches) do
    branch = flush_lit(current_branch, current_lit)
    {:ok, Enum.reverse([Enum.reverse(branch) | branches])}
  end

  # Backslash escapes: only grammar metacharacters are allowed.
  defp tokenize(<<"\\", c, rest::binary>>, branch, lit, branches) when c in [?|, ?*, ?., ?^, ?$, ?\\] do
    tokenize(rest, branch, [<<c>> | lit], branches)
  end

  defp tokenize(<<"\\", _rest::binary>>, _branch, _lit, _branches), do: :error

  # Alternation `|`
  defp tokenize(<<"|", rest::binary>>, branch, lit, branches) do
    finished = branch |> flush_lit(lit) |> Enum.reverse()
    if finished == [], do: :error, else: tokenize(rest, [], [], [finished | branches])
  end

  # RE2 wildcard `.*` (bare `*` is NOT a glob wildcard in RE2 and is rejected below)
  defp tokenize(<<".*", rest::binary>>, branch, lit, branches) do
    tokenize(rest, [:wildcard | flush_lit(branch, lit)], [], branches)
  end

  # Anchors `^` and `$`
  defp tokenize(<<"^", rest::binary>>, branch, lit, branches) do
    if branch == [] and lit == [] do
      tokenize(rest, [:anchor_start], [], branches)
    else
      :error
    end
  end

  defp tokenize(<<"$", rest::binary>>, branch, lit, branches) do
    case rest do
      <<>> -> tokenize(<<>>, [:anchor_end | flush_lit(branch, lit)], [], branches)
      <<"|", _::binary>> -> tokenize(rest, [:anchor_end | flush_lit(branch, lit)], [], branches)
      _ -> :error
    end
  end

  # Reject unsupported regex metacharacters explicitly instead of silently
  # treating them as literal characters or non-RE2 globs.
  defp tokenize(<<c, _rest::binary>>, _branch, _lit, _branches) when c in [?*, ?[, ?], ?(, ?), ?+, ??, ?{, ?}, ?.] do
    :error
  end

  defp tokenize(pattern, branch, lit, branches) do
    case String.next_grapheme(pattern) do
      {g, rest} -> tokenize(rest, branch, [g | lit], branches)
      nil -> :error
    end
  end

  defp flush_lit(branch, []), do: branch

  defp flush_lit(branch, lit) do
    text = lit |> Enum.reverse() |> IO.iodata_to_binary() |> String.downcase()
    [{:lit, text} | branch]
  end

  defp compile_branches(raw_branches) do
    branches =
      Enum.map(raw_branches, fn tokens ->
        {anchored_start, tokens} =
          case tokens do
            [:anchor_start | rest] -> {true, rest}
            _ -> {false, tokens}
          end

        {anchored_end, tokens} =
          case Enum.reverse(tokens) do
            [:anchor_end | rest_rev] -> {true, Enum.reverse(rest_rev)}
            _ -> {false, tokens}
          end

        %{
          raw_start: anchored_start,
          raw_end: anchored_end,
          tokens: collapse_wildcards(tokens)
        }
      end)

    {:ok, branches}
  end

  defp collapse_wildcards(tokens) do
    tokens
    |> Enum.reduce([], fn
      :wildcard, [:wildcard | _] = acc -> acc
      token, acc -> [token | acc]
    end)
    |> Enum.reverse()
  end

  # Anchor-only `^$` (no wildcard, no literal segments) matches ONLY an empty
  # field (`""`), NEVER every non-empty field.
  defp match_branch?(haystack, %{tokens: [], raw_start: true, raw_end: true}) do
    haystack == ""
  end

  defp match_branch?(_haystack, %{tokens: []}), do: true

  # Wildcard-only `.*` with default RE2 anchors:
  # - `^.*$` matches iff haystack contains NO `\n`
  # - `.*`, `^.*`, `.*$` always match (since `.*` can match `""` at start/end)
  defp match_branch?(haystack, %{tokens: [:wildcard], raw_start: true, raw_end: true}) do
    not String.contains?(haystack, "\n")
  end

  defp match_branch?(_haystack, %{tokens: [:wildcard]}), do: true

  # Default RE2 (non-multiline, non-dotall): `.*` never crosses `\n`, while `^`
  # and `$` anchor to the full string start/end. When the branch contains no
  # literal `\n`, a match MUST lie wholly inside a single `\n`-delimited line:
  # - `^` requires the match to be on the first line (`idx == 0`)
  # - `$` requires the match to be on the last line (`idx == last`)
  # When the branch contains literal `\n` bytes, we match directly on the full
  # haystack while enforcing zero `\n` bytes inside every `.*` gap.
  defp match_branch?(haystack, %{raw_start: raw_start, raw_end: raw_end, tokens: tokens}) do
    has_literal_lf? =
      Enum.any?(tokens, fn
        {:lit, s} -> String.contains?(s, "\n")
        _ -> false
      end)

    if has_literal_lf? do
      match_tokens_full?(haystack, tokens, raw_start, raw_end)
    else
      match_tokens_by_line?(haystack, tokens, raw_start, raw_end)
    end
  end

  defp match_tokens_by_line?(haystack, tokens, raw_start, raw_end) do
    lines = String.split(haystack, "\n")

    candidate_lines =
      cond do
        raw_start and raw_end ->
          case lines do
            [single] -> [single]
            _ -> []
          end

        raw_start ->
          [hd(lines)]

        raw_end ->
          [List.last(lines)]

        true ->
          lines
      end

    leading_wild? = match?([:wildcard | _], tokens)
    trailing_wild? = match?([:wildcard | _], Enum.reverse(tokens))

    segments =
      Enum.flat_map(tokens, fn
        {:lit, text} when text != "" -> [text]
        _ -> []
      end)

    anchored_start = raw_start and not leading_wild?
    anchored_end = raw_end and not trailing_wild?

    Enum.any?(candidate_lines, fn line ->
      match_line_segments?(line, segments, anchored_start, anchored_end)
    end)
  end

  defp match_line_segments?(_line, [], _anchored_start, _anchored_end), do: true

  defp match_line_segments?(line, [first | rest], anchored_start, anchored_end) do
    cond do
      anchored_start and not String.starts_with?(line, first) ->
        false

      anchored_end and rest == [] ->
        if anchored_start, do: line == first, else: String.ends_with?(line, first)

      anchored_start ->
        match_segments?(line, rest, byte_size(first), anchored_end)

      true ->
        match_segments?(line, [first | rest], 0, anchored_end)
    end
  end

  defp match_segments?(_haystack, [], _pos, _anchored_end), do: true

  defp match_segments?(haystack, [last], pos, true) do
    hay_len = byte_size(haystack)
    seg_len = byte_size(last)
    hay_len - pos >= seg_len and binary_part(haystack, hay_len - seg_len, seg_len) == last
  end

  defp match_segments?(haystack, [seg | rest], pos, anchored_end) do
    remaining = byte_size(haystack) - pos

    if remaining < byte_size(seg) do
      false
    else
      case :binary.match(haystack, seg, scope: {pos, remaining}) do
        {found, len} -> match_segments?(haystack, rest, found + len, anchored_end)
        :nomatch -> false
      end
    end
  end

  # Fallback for patterns containing explicit literal `\n` characters: enforce
  # zero `\n` bytes inside every `.*` wildcard gap in linear O(n) time.
  defp match_tokens_full?(haystack, tokens, raw_start, raw_end) do
    leading_wild? = match?([:wildcard | _], tokens)
    trailing_wild? = match?([:wildcard | _], Enum.reverse(tokens))

    segments =
      Enum.flat_map(tokens, fn
        {:lit, text} when text != "" -> [text]
        _ -> []
      end)

    case segments do
      [] ->
        true

      [first | rest] ->
        cond do
          raw_start and not leading_wild? ->
            String.starts_with?(haystack, first) and
              match_full_rest?(haystack, rest, byte_size(first), raw_end, trailing_wild?)

          raw_start and leading_wild? ->
            # Leading `^.*<first>` must reach `<first>` before the first `\n`.
            limit = first_lf_pos(haystack, 0)

            case find_segment_before(haystack, first, 0, limit) do
              {:ok, next_pos} -> match_full_rest?(haystack, rest, next_pos, raw_end, trailing_wild?)
              :nomatch -> false
            end

          true ->
            match_full_unanchored?(haystack, first, rest, 0, raw_end, trailing_wild?)
        end
    end
  end

  defp match_full_unanchored?(haystack, first, rest, pos, raw_end, trailing_wild?) do
    remaining = byte_size(haystack) - pos

    if remaining < byte_size(first) do
      false
    else
      case :binary.match(haystack, first, scope: {pos, remaining}) do
        {found, len} ->
          if match_full_rest?(haystack, rest, found + len, raw_end, trailing_wild?) do
            true
          else
            # Advance past the next `\n` after `found` so we never do O(n^2) retries
            # within the same line while preserving linear-time completeness.
            next_lf = first_lf_pos(haystack, found + len)

            if next_lf < byte_size(haystack) do
              match_full_unanchored?(haystack, first, rest, next_lf + 1, raw_end, trailing_wild?)
            else
              false
            end
          end

        :nomatch ->
          false
      end
    end
  end

  defp match_full_rest?(haystack, [], pos, true, false), do: pos == byte_size(haystack)

  defp match_full_rest?(haystack, [], pos, true, true) do
    first_lf_pos(haystack, pos) == byte_size(haystack)
  end

  defp match_full_rest?(_haystack, [], _pos, false, _trailing_wild?), do: true

  defp match_full_rest?(haystack, [last], pos, true, false) do
    hay_len = byte_size(haystack)
    seg_len = byte_size(last)
    start = hay_len - seg_len
    start >= pos and binary_part(haystack, start, seg_len) == last and first_lf_pos(haystack, pos) >= start
  end

  defp match_full_rest?(haystack, [seg | rest], pos, raw_end, trailing_wild?) do
    limit = first_lf_pos(haystack, pos)

    case find_segment_before(haystack, seg, pos, limit) do
      {:ok, next_pos} -> match_full_rest?(haystack, rest, next_pos, raw_end, trailing_wild?)
      :nomatch -> false
    end
  end

  defp first_lf_pos(haystack, pos) do
    remaining = byte_size(haystack) - pos

    if remaining <= 0 do
      byte_size(haystack)
    else
      case :binary.match(haystack, "\n", scope: {pos, remaining}) do
        {lf_pos, 1} -> lf_pos
        :nomatch -> byte_size(haystack)
      end
    end
  end

  defp find_segment_before(haystack, seg, pos, max_start) do
    seg_len = byte_size(seg)
    hay_len = byte_size(haystack)
    scope_end = min(hay_len, max_start + seg_len)
    scope_len = scope_end - pos

    if scope_len < seg_len do
      :nomatch
    else
      case :binary.match(haystack, seg, scope: {pos, scope_len}) do
        {found, len} when found <= max_start -> {:ok, found + len}
        _ -> :nomatch
      end
    end
  end
end
