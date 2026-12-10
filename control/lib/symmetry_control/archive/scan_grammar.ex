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

        collapsed = collapse_wildcards(tokens)

        %{
          raw_start: anchored_start,
          raw_end: anchored_end,
          tokens: collapsed,
          line_patterns: compile_line_patterns(collapsed, anchored_start, anchored_end)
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
  # When the branch contains `k` literal `\n` bytes, splitting the pattern on `\n`
  # yields `[P_0, P_1, ..., P_k]`, where:
  # - `P_0` must match a suffix of `L_i` (and whole `L_i` if `^` with no leading `.*`)
  # - `P_1..P_{k-1}` must match `L_{i+1}..L_{i+k-1}` completely (start & end anchored)
  # - `P_k` must match a prefix of `L_{i+k}` (and whole `L_{i+k}` if `$` with no trailing `.*`)
  # This unifies single-line and multi-line literal-LF matching with exact default
  # RE2 semantics, O(n * (k+1)) linear time, zero backtracking, and zero skipped
  # overlapping match starts (e.g. `a\nx.*end` vs `a\nx a\nx end` -> `true`).
  defp match_branch?(haystack, %{raw_start: raw_start, raw_end: raw_end, line_patterns: line_patterns}) do
    lines = String.split(haystack, "\n")
    pat_count = length(line_patterns)
    line_count = length(lines)

    cond do
      line_count < pat_count ->
        false

      raw_start and raw_end ->
        line_count == pat_count and match_line_window?(lines, line_patterns)

      raw_start ->
        match_line_window?(lines, line_patterns)

      raw_end ->
        lines |> Enum.drop(line_count - pat_count) |> match_line_window?(line_patterns)

      true ->
        match_any_window?(lines, line_patterns, line_count - pat_count + 1)
    end
  end

  defp match_any_window?(_lines, _patterns, 0), do: false

  defp match_any_window?(lines, patterns, remaining) do
    if match_line_window?(lines, patterns) do
      true
    else
      match_any_window?(tl(lines), patterns, remaining - 1)
    end
  end

  defp match_line_window?(_lines, []), do: true

  defp match_line_window?([line | rest_lines], [pat | rest_pats]) do
    match_line_pattern?(line, pat) and match_line_window?(rest_lines, rest_pats)
  end

  defp compile_line_patterns(tokens, raw_start, raw_end) do
    raw_lines = split_tokens_by_lf(tokens)
    last_idx = length(raw_lines) - 1

    raw_lines
    |> Enum.with_index()
    |> Enum.map(fn {line_tokens, idx} ->
      collapsed = collapse_wildcards(line_tokens)
      leading_wild? = match?([:wildcard | _], collapsed)
      trailing_wild? = match?([:wildcard | _], Enum.reverse(collapsed))

      segments =
        Enum.flat_map(collapsed, fn
          {:lit, text} when text != "" -> [text]
          _ -> []
        end)

      first_line? = idx == 0
      last_line? = idx == last_idx
      req_start = if first_line?, do: raw_start, else: true
      req_end = if last_line?, do: raw_end, else: true

      %{
        segments: segments,
        anchored_start: req_start and not leading_wild?,
        anchored_end: req_end and not trailing_wild?
      }
    end)
  end

  defp split_tokens_by_lf(tokens) do
    {rev_lines, cur_rev} =
      Enum.reduce(tokens, {[], []}, fn
        :wildcard, {lines, cur} ->
          {lines, [:wildcard | cur]}

        {:lit, text}, {lines, cur} ->
          case String.split(text, "\n") do
            [single] ->
              {lines, prepend_lit(cur, single)}

            [first | rest] ->
              completed = Enum.reverse(prepend_lit(cur, first))
              {mid_lines, last_seg} = pop_last(rest)
              mid_tokens = Enum.map(mid_lines, &prepend_lit([], &1))
              {Enum.reverse(mid_tokens, [completed | lines]), prepend_lit([], last_seg)}
          end
      end)

    Enum.reverse([Enum.reverse(cur_rev) | rev_lines])
  end

  defp prepend_lit(acc, ""), do: acc
  defp prepend_lit(acc, text), do: [{:lit, text} | acc]

  defp pop_last([only]), do: {[], only}

  defp pop_last([head | tail]) do
    {init, last} = pop_last(tail)
    {[head | init], last}
  end

  defp match_line_pattern?(line, %{segments: [], anchored_start: true, anchored_end: true}) do
    line == ""
  end

  defp match_line_pattern?(_line, %{segments: []}), do: true

  defp match_line_pattern?(line, %{segments: segments, anchored_start: anchored_start, anchored_end: anchored_end}) do
    match_line_segments?(line, segments, anchored_start, anchored_end)
  end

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
end
