defmodule SymmetryControl.Archive.ScanGrammar do
  @moduledoc """
  Explicit, bounded O(n) linear-time scan grammar for `symmetry_scan`.

  Supported linear glob / anchored-alternation syntax (case-insensitive):
  - Literal substrings
  - `|` alternation between non-empty clauses
  - `.*` or `*` unbounded wildcards within a clause
  - `^` start-of-field and `$` end-of-field anchors (at clause boundaries only;
    `^$` matches ONLY an empty field `""`)
  - Backslash escapes for grammar metacharacters: `\\|`, `\\*`, `\\.`, `\\^`, `\\$`, `\\\\`

  Any unsupported regular expression syntax — character classes (`[...]`),
  groups (`(...)`), quantifiers (`+`, `?`, `{...}`), lone `.` wildcard,
  unsupported escapes (e.g. `\\d`, `\\1`, `\\k<...>`), trailing backslash, or
  mid-clause anchors — is explicitly rejected with `{:error, :invalid}` so
  callers receive JSON-RPC `-32602` instead of misleading literal fallback.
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

  # Wildcards `.*` and `*`
  defp tokenize(<<".*", rest::binary>>, branch, lit, branches) do
    tokenize(rest, [:wildcard | flush_lit(branch, lit)], [], branches)
  end

  defp tokenize(<<"*", rest::binary>>, branch, lit, branches) do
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
  # treating them as literal characters.
  defp tokenize(<<c, _rest::binary>>, _branch, _lit, _branches) when c in [?[, ?], ?(, ?), ?+, ??, ?{, ?}, ?.] do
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

        leading_wild? = match?([:wildcard | _], tokens)
        trailing_wild? = match?([:wildcard | _], Enum.reverse(tokens))

        segments =
          Enum.flat_map(tokens, fn
            {:lit, text} when text != "" -> [text]
            _ -> []
          end)

        %{
          start: anchored_start and not leading_wild?,
          end: anchored_end and not trailing_wild?,
          has_wildcard: Enum.any?(tokens, &(&1 == :wildcard)),
          raw_start: anchored_start,
          raw_end: anchored_end,
          segments: segments
        }
      end)

    {:ok, branches}
  end

  # Anchor-only `^$` (no wildcard, no literal segments) matches ONLY an empty
  # field (`""`), NEVER every non-empty field.
  defp match_branch?(haystack, %{segments: [], has_wildcard: false, raw_start: true, raw_end: true}) do
    haystack == ""
  end

  defp match_branch?(_haystack, %{segments: []}), do: true

  defp match_branch?(haystack, %{start: anchored_start, end: anchored_end, segments: [first | rest]}) do
    cond do
      anchored_start and not String.starts_with?(haystack, first) ->
        false

      anchored_end and rest == [] ->
        if anchored_start, do: haystack == first, else: String.ends_with?(haystack, first)

      anchored_start ->
        match_segments?(haystack, rest, byte_size(first), anchored_end)

      true ->
        match_segments?(haystack, [first | rest], 0, anchored_end)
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
