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

        case collapsed do
          [{:lit, literal}] ->
            %{
              kind: :literal,
              raw_start: anchored_start,
              raw_end: anchored_end,
              literal: literal,
              compiled: :binary.compile_pattern(literal)
            }

          _ ->
            line_patterns = compile_line_patterns(collapsed, anchored_start, anchored_end)
            {empty_runs, non_empty_checks} = partition_window_checks(line_patterns)
            required_literals = collect_required_literals(line_patterns)
            compiled_runs = compile_literal_line_runs(line_patterns)
            pats_tuple = List.to_tuple(line_patterns)

            {wildcard_checks, exact_checks} =
              Enum.split_with(non_empty_checks, fn idx ->
                match?(%{has_wildcard: true}, elem(pats_tuple, idx))
              end)

            %{
              kind: :wildcard,
              raw_start: anchored_start,
              raw_end: anchored_end,
              tokens: collapsed,
              line_patterns: line_patterns,
              pats_tuple: pats_tuple,
              pat_count: length(line_patterns),
              empty_runs: empty_runs,
              ordered_checks: wildcard_checks ++ exact_checks,
              required_literals: required_literals,
              compiled_runs: compiled_runs
            }
        end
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
  defp match_branch?(haystack, %{kind: :wildcard, tokens: [], raw_start: true, raw_end: true}) do
    haystack == ""
  end

  defp match_branch?(_haystack, %{kind: :wildcard, tokens: []}), do: true

  # Wildcard-only `.*` with default RE2 anchors:
  # - `^.*$` matches iff haystack contains NO `\n`
  # - `.*`, `^.*`, `.*$` always match (since `.*` can match `""` at start/end)
  defp match_branch?(haystack, %{kind: :wildcard, tokens: [:wildcard], raw_start: true, raw_end: true}) do
    not String.contains?(haystack, "\n")
  end

  defp match_branch?(_haystack, %{kind: :wildcard, tokens: [:wildcard]}), do: true

  # Literal-only branch (no `.*` wildcard): direct compiled binary match with
  # exact `^`/`$` boundary checks. Zero line-splitting and zero window loops.
  defp match_branch?(haystack, %{kind: :literal, raw_start: true, raw_end: true, literal: lit}) do
    haystack == lit
  end

  defp match_branch?(haystack, %{kind: :literal, raw_start: true, raw_end: false, literal: lit}) do
    String.starts_with?(haystack, lit)
  end

  defp match_branch?(haystack, %{kind: :literal, raw_start: false, raw_end: true, literal: lit}) do
    String.ends_with?(haystack, lit)
  end

  defp match_branch?(haystack, %{kind: :literal, raw_start: false, raw_end: false, compiled: compiled}) do
    :binary.match(haystack, compiled) != :nomatch
  end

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
  # RE2 semantics, zero backtracking, and zero skipped overlapping match starts
  # (e.g. `a\nx.*end` vs `a\nx a\nx end` -> `true`).
  #
  # For unanchored branches:
  # - Single-line patterns (`pat_count == 1`) prefilter with the anchor literal
  #   and test each line once (`O(n)`).
  # - Multi-line patterns with a non-empty literal anchor jump directly to
  #   candidate window starts via `:binary.matches/2` on the longest literal
  #   segment (precompiled) instead of rechecking every start line.
  # - Multi-line patterns with NO non-empty literal segments (only `.*` and `\n`)
  #   match via a single O(L) prefix-sum scan of empty-line runs.
  defp match_branch?(haystack, %{kind: :wildcard, required_literals: req_lits, compiled_runs: compiled_runs} = branch) do
    if Enum.all?(compiled_runs, fn {_idx, compiled} -> :binary.match(haystack, compiled) != :nomatch end) and
         Enum.all?(req_lits, fn {_idx, compiled} -> :binary.match(haystack, compiled) != :nomatch end) do
      match_wildcard_lines?(haystack, branch)
    else
      false
    end
  end

  defp match_wildcard_lines?(
         haystack,
         %{
           raw_start: raw_start,
           raw_end: raw_end,
           line_patterns: line_patterns,
           pat_count: pat_count,
           required_literals: required_literals
         } = branch
       ) do
    lines = String.split(haystack, "\n")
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

      pat_count == 1 ->
        [pat] = line_patterns
        Enum.any?(lines, &match_line_pattern?(&1, pat))

      required_literals != [] ->
        match_anchored_windows?(haystack, lines, line_count, branch)

      true ->
        match_literal_free_windows?(lines, line_count, branch)
    end
  end

  defp match_anchored_windows?(haystack, lines, line_count, %{
         pats_tuple: pats_tuple,
         pat_count: pat_count,
         empty_runs: empty_runs,
         ordered_checks: ordered_checks,
         required_literals: required_literals
       }) do
    # Pick the rarest single-line required literal in THIS haystack!
    # Single-line segments never contain `\n`, so `:binary.matches/2` is
    # guaranteed to hit every line containing that segment (zero missed
    # overlapping multi-line starts even on periodic runs like `x\nx\nx`!).
    {anchor_idx, matches} = pick_rarest_anchor(haystack, required_literals)

    if matches == [] do
      false
    else
      lf_positions = haystack |> :binary.matches("\n") |> Enum.map(&elem(&1, 0))
      max_start = line_count - pat_count
      candidates = candidate_starts(matches, lf_positions, anchor_idx, max_start)

      if candidates == [] do
        false
      else
        lines_tuple = List.to_tuple(lines)
        prefix_tuple = if empty_runs == [], do: nil, else: build_non_empty_prefix(lines)

        Enum.any?(candidates, fn start ->
          match_empty_runs?(prefix_tuple, start, empty_runs) and
            match_indexed_checks?(lines_tuple, pats_tuple, start, ordered_checks)
        end)
      end
    end
  end

  defp pick_rarest_anchor(haystack, required_literals) do
    required_literals
    |> Enum.reduce_while(nil, fn {idx, compiled}, best ->
      matches = :binary.matches(haystack, compiled)

      case {matches, best} do
        {[], _} ->
          {:halt, {idx, []}}

        {[_single], _} ->
          {:halt, {idx, matches}}

        {_, nil} ->
          {:cont, {idx, matches, length(matches)}}

        {_, {_b_idx, _b_matches, b_len}} ->
          m_len = length(matches)
          if m_len < b_len, do: {:cont, {idx, matches, m_len}}, else: {:cont, best}
      end
    end)
    |> case do
      {idx, matches} -> {idx, matches}
      {idx, matches, _len} -> {idx, matches}
    end
  end

  # Collects unique required literal segments (preferring longest first) as
  # `{line_idx, compiled_pattern}` pairs for O(n) prefiltering and rarest-anchor
  # selection.
  defp collect_required_literals(line_patterns) do
    line_patterns
    |> Enum.with_index()
    |> Enum.flat_map(fn {%{segments: segments}, idx} ->
      Enum.map(segments, fn seg -> {idx, seg, byte_size(seg)} end)
    end)
    |> Enum.uniq_by(fn {_idx, seg, _len} -> seg end)
    |> Enum.sort_by(fn {_idx, _seg, len} -> -len end)
    |> Enum.map(fn {idx, seg, _len} -> {idx, :binary.compile_pattern(seg)} end)
  end

  # Compiles any contiguous run of >= 2 literal-only lines (no `.*` wildcard on
  # those lines) into a single exact multi-line binary pattern anchored at the
  # run's starting line index. Note: because `:binary.matches/2` returns
  # non-overlapping matches, only emit a run as an anchor when it cannot overlap
  # itself across line boundaries — or equivalently, when every valid occurrence
  # is non-overlapping. To preserve 100% exact RE2 semantics even on periodic
  # runs like `x\nx\nx` against `x\nx\nx\nx`, we keep `compiled_runs` strictly
  # as an O(n) prefilter (necessary condition), and only use single-line
  # non-overlapping-safe segments (or non-periodic runs) as candidate anchors!
  defp compile_literal_line_runs(line_patterns) do
    {runs, cur} =
      line_patterns
      |> Enum.with_index()
      |> Enum.reduce({[], nil}, fn
        {%{has_wildcard: false, segments: [lit]}, idx}, {acc, nil} ->
          {acc, {idx, [lit]}}

        {%{has_wildcard: false, segments: []}, _idx}, {acc, {start, lits}} ->
          {acc, {start, ["" | lits]}}

        {%{has_wildcard: false, segments: [lit]}, _idx}, {acc, {start, lits}} ->
          {acc, {start, [lit | lits]}}

        {_, _idx}, {acc, nil} ->
          {acc, nil}

        {_, _idx}, {acc, run} ->
          {[run | acc], nil}
      end)

    runs = if cur, do: [cur | runs], else: runs

    runs
    |> Enum.filter(fn {_start, lits} -> length(lits) >= 2 end)
    |> Enum.map(fn {start, rev_lits} ->
      joined = rev_lits |> Enum.reverse() |> Enum.join("\n")
      {start, joined, byte_size(joined)}
    end)
    |> Enum.filter(fn {_start, joined, _len} -> joined != "" end)
    |> Enum.sort_by(fn {_start, _joined, len} -> -len end)
    |> Enum.map(fn {start, joined, _len} -> {start, :binary.compile_pattern(joined)} end)
  end

  # Maps sorted `{pos, _len}` occurrences of the anchor literal to deduplicated
  # candidate window start indices `line_idx - anchor_idx` in a single O(M + L)
  # merge pass against the sorted LF byte offsets.
  defp candidate_starts(matches, lf_positions, anchor_idx, max_start) do
    {rev_starts, _lfs, _line_idx, _last} =
      Enum.reduce(matches, {[], lf_positions, 0, -1}, fn {pos, _len}, {acc, lfs, line_idx, last} ->
        {rem_lfs, next_line_idx} = advance_lf(lfs, pos, line_idx)
        start = next_line_idx - anchor_idx

        if start >= 0 and start <= max_start and start != last do
          {[start | acc], rem_lfs, next_line_idx, start}
        else
          {acc, rem_lfs, next_line_idx, last}
        end
      end)

    Enum.reverse(rev_starts)
  end

  defp advance_lf([lf_pos | rest], pos, line_idx) when lf_pos < pos do
    advance_lf(rest, pos, line_idx + 1)
  end

  defp advance_lf(lfs, _pos, line_idx), do: {lfs, line_idx}

  # Partitions window line checks into:
  # - contiguous empty-line runs (`segments: []`, `anchored_start: true`, `anchored_end: true`)
  #   verified in O(1) each via `prefix_tuple`,
  # - non-trivial pattern line indices (those with non-empty `segments`) checked directly.
  # Lines with `segments: []` and not both-anchored match any line unconditionally and need no check.
  defp partition_window_checks(line_patterns) do
    req_empty =
      Enum.map(line_patterns, fn
        %{segments: [], anchored_start: true, anchored_end: true} -> true
        _ -> false
      end)

    non_empty_indices =
      line_patterns
      |> Enum.with_index()
      |> Enum.flat_map(fn
        {%{segments: []}, _idx} -> []
        {_, idx} -> [idx]
      end)

    {empty_runs(req_empty), non_empty_indices}
  end

  defp match_empty_runs?(_prefix_tuple, _start, []), do: true

  defp match_empty_runs?(prefix_tuple, start, runs) do
    Enum.all?(runs, fn {off, len} ->
      elem(prefix_tuple, start + off + len) == elem(prefix_tuple, start + off)
    end)
  end

  defp match_indexed_checks?(_lines_tuple, _pats_tuple, _start, []), do: true

  defp match_indexed_checks?(lines_tuple, pats_tuple, start, [idx | rest]) do
    if match_line_pattern?(elem(lines_tuple, start + idx), elem(pats_tuple, idx)) do
      match_indexed_checks?(lines_tuple, pats_tuple, start, rest)
    else
      false
    end
  end

  # For multi-line patterns whose every line has `segments: []` (only `.*` and
  # `\n`), each pattern line either requires `line == ""` (when both start and
  # end anchored) or matches any line. Note that `P_1..P_{k-1}` are ALWAYS
  # start+end anchored unless a `.*` appears on that line; specifically,
  # `P_i` requires empty iff `anchored_start and anchored_end`.
  # Build a bitmask/count of required empty offsets in O(L) with zero nested
  # rechecking when all required positions are contiguous, or via prefix sums
  # over the non-empty line indicator for any contiguous empty runs.
  defp match_literal_free_windows?(lines, line_count, %{pat_count: pat_count, empty_runs: empty_runs}) do
    if empty_runs == [] do
      true
    else
      prefix_tuple = build_non_empty_prefix(lines)
      max_start = line_count - pat_count

      Enum.any?(0..max_start, fn start ->
        match_empty_runs?(prefix_tuple, start, empty_runs)
      end)
    end
  end

  defp empty_runs(req_empty) do
    {runs, cur} =
      req_empty
      |> Enum.with_index()
      |> Enum.reduce({[], nil}, fn
        {true, idx}, {acc, nil} -> {acc, {idx, 1}}
        {true, _idx}, {acc, {start, len}} -> {acc, {start, len + 1}}
        {false, _idx}, {acc, nil} -> {acc, nil}
        {false, _idx}, {acc, run} -> {[run | acc], nil}
      end)

    runs = if cur, do: [cur | runs], else: runs
    Enum.reverse(runs)
  end

  defp build_non_empty_prefix(lines) do
    {rev_prefix, _sum} =
      Enum.reduce(lines, {[0], 0}, fn line, {acc, sum} ->
        next = if line == "", do: sum, else: sum + 1
        {[next | acc], next}
      end)

    rev_prefix |> Enum.reverse() |> List.to_tuple()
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
        anchored_end: req_end and not trailing_wild?,
        has_wildcard: Enum.member?(collapsed, :wildcard)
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
