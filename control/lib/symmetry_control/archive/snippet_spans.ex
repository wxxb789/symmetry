defmodule SymmetryControl.Archive.SnippetSpans do
  @moduledoc """
  Plain-text excerpt and grapheme-offset span extraction for PostgreSQL FTS hits.

  For FTS-backed content, PostgreSQL's own `ts_headline` unique sentinel markers
  (stripped to plain text — never HTML) are the SOLE authority for highlight
  spans over `content_text`. We NEVER run a literal substring fast path ahead
  of PG's headline (so querying `raft` against `"aircraft ... raft"` highlights
  the FTS lexeme `raft`, never the substring inside `"aircraft"`), and we NEVER
  fabricate highlight spans when no match exists in content: metadata-only
  matches report `spans: []` paired with `matched_in` / `match_field`.
  """

  alias SymmetryControl.Archive.Bounds

  @start_sel <<0x1E>>
  @stop_sel <<0x1F>>

  @spec resolve(String.t(), map(), String.t(), pos_integer(), {String.t(), String.t()}) ::
          {String.t(), [[non_neg_integer()]], String.t()}
  def resolve(content, row, query, max_bytes, sentinels \\ {@start_sel, @stop_sel}) do
    terms = query_terms(query)
    headline = row["content_headline"]

    case parse_pg_headline(headline, max_bytes, sentinels) do
      {hl_snippet, [_ | _] = hl_spans} ->
        # PG ts_headline produced authoritative FTS lexeme spans — ALWAYS use them.
        {hl_snippet, hl_spans, "content_text"}

      _ when is_binary(headline) ->
        # FTS-backed row where PG ts_headline found NO lexeme match in content_text:
        # check metadata first, never synthesize a fake literal substring span!
        case find_metadata_match(row, terms, max_bytes) do
          {meta_snippet, field} ->
            {meta_snippet, [], field}

          nil ->
            {plain_content, _cut?, _total} = Bounds.truncate_text(content || "", max_bytes)

            if plain_content == "" do
              {fallback_metadata_excerpt(row, max_bytes), [], "metadata"}
            else
              {plain_content, [], "content_text"}
            end
        end

      _ ->
        # Non-FTS callers without `content_headline`: fall back to exact grapheme match.
        {content_snippet, content_spans} = snippet_with_spans(content || "", terms, max_bytes)

        if content_spans == [] do
          case find_metadata_match(row, terms, max_bytes) do
            {meta_snippet, field} ->
              {meta_snippet, [], field}

            nil ->
              if content_snippet == "" do
                {fallback_metadata_excerpt(row, max_bytes), [], "metadata"}
              else
                {content_snippet, [], "content_text"}
              end
          end
        else
          {content_snippet, content_spans, "content_text"}
        end
    end
  end

  @spec snippet(String.t(), String.t(), pos_integer()) :: String.t()
  def snippet(content, query, max_bytes) do
    {text, _spans} = snippet_with_spans(content, query_terms(query), max_bytes)
    text
  end

  defp find_metadata_match(row, terms, max_bytes) do
    tool = row["tool_name"] || ""
    files = row["files_touched"] || []

    cond do
      tool != "" and terms_match_text?(tool, terms) ->
        excerpt = Bounds.trim_utf8("tool:" <> tool, max_bytes)
        {excerpt, "tool_name"}

      files != [] and Enum.any?(files, &terms_match_text?(&1, terms)) ->
        matching_files = Enum.filter(files, &terms_match_text?(&1, terms))
        excerpt = Bounds.trim_utf8("files:" <> Enum.join(Enum.take(matching_files, 5), ", "), max_bytes)
        {excerpt, "files_touched"}

      true ->
        nil
    end
  end

  # Parse PostgreSQL `ts_headline(..., 'StartSel=..., StopSel=..., ...')` into
  # plain text (zero sentinel bytes) plus exact UTF-8 grapheme spans.
  defp parse_pg_headline(headline, max_bytes, {start_sel, stop_sel}) when is_binary(headline) and headline != "" do
    if String.contains?(headline, start_sel) and String.contains?(headline, stop_sel) do
      {plain, spans} = extract_sentinel_spans(headline, start_sel, stop_sel)
      {trimmed, _cut?, _total} = Bounds.truncate_text(plain, max_bytes)
      trimmed_len = String.length(trimmed)

      bounded_spans =
        spans
        |> Enum.filter(fn [s, e] -> s < trimmed_len and e > s end)
        |> Enum.map(fn [s, e] -> [s, min(e, trimmed_len)] end)

      {trimmed, bounded_spans}
    else
      {nil, []}
    end
  end

  defp parse_pg_headline(_headline, _max_bytes, _sentinels), do: {nil, []}

  defp extract_sentinel_spans(headline, start_sel, stop_sel) do
    do_extract_spans(headline, start_sel, stop_sel, [], 0, nil, [])
  end

  defp do_extract_spans(<<>>, _start_sel, _stop_sel, parts, _idx, _open, spans) do
    plain = parts |> Enum.reverse() |> IO.iodata_to_binary()
    {plain, Enum.reverse(spans)}
  end

  defp do_extract_spans(rest, start_sel, stop_sel, parts, idx, open, spans) do
    start_len = byte_size(start_sel)
    stop_len = byte_size(stop_sel)

    cond do
      byte_size(rest) >= start_len and binary_part(rest, 0, start_len) == start_sel ->
        tail = binary_part(rest, start_len, byte_size(rest) - start_len)
        do_extract_spans(tail, start_sel, stop_sel, parts, idx, idx, spans)

      byte_size(rest) >= stop_len and binary_part(rest, 0, stop_len) == stop_sel ->
        tail = binary_part(rest, stop_len, byte_size(rest) - stop_len)

        next_spans =
          if is_integer(open) and idx > open, do: [[open, idx] | spans], else: spans

        do_extract_spans(tail, start_sel, stop_sel, parts, idx, nil, next_spans)

      true ->
        case String.next_grapheme(rest) do
          {g, tail} -> do_extract_spans(tail, start_sel, stop_sel, [g | parts], idx + 1, open, spans)
          nil -> do_extract_spans(<<>>, start_sel, stop_sel, parts, idx, open, spans)
        end
    end
  end

  defp terms_match_text?(text, terms) do
    down = String.downcase(text)

    Enum.any?(terms, fn term ->
      String.contains?(down, term) or stem_match_in_down?(down, term)
    end)
  end

  defp stem_match_in_down?(down, term) do
    stem = stem_prefix(term)
    byte_size(stem) >= 3 and String.contains?(down, stem)
  end

  defp fallback_metadata_excerpt(row, max_bytes) do
    parts =
      Enum.reject(
        [
          if(is_binary(row["tool_name"]) and row["tool_name"] != "", do: "tool:" <> row["tool_name"]),
          case row["files_touched"] do
            [_ | _] = files -> "files:" <> Enum.join(Enum.take(files, 5), ", ")
            _ -> nil
          end
        ],
        &is_nil/1
      )

    parts |> Enum.join(" ") |> Bounds.trim_utf8(max_bytes)
  end

  defp snippet_with_spans(content, terms, max_bytes) when is_list(terms) do
    graphemes = String.graphemes(content)
    downcased_graphemes = Enum.map(graphemes, &String.downcase/1)

    anchor_char =
      Enum.find_value(terms, 0, fn term ->
        case find_grapheme_match(downcased_graphemes, String.graphemes(term)) do
          {idx, _len} -> max(idx - div(max_bytes, 4), 0)
          nil -> nil
        end
      end)

    text = slice_from_grapheme(content, graphemes, anchor_char, max_bytes)
    text_down = text |> String.graphemes() |> Enum.map(&String.downcase/1)

    spans =
      terms
      |> Enum.flat_map(fn term ->
        case find_grapheme_match(text_down, String.graphemes(term)) do
          {start_idx, len} -> [[start_idx, start_idx + len]]
          nil -> []
        end
      end)
      |> Enum.uniq()
      |> Enum.sort()

    {text, spans}
  end

  defp slice_from_grapheme(content, graphemes, anchor_char, max_bytes) do
    start_byte =
      graphemes
      |> Enum.take(anchor_char)
      |> IO.iodata_to_binary()
      |> byte_size()

    slice_source =
      if start_byte < byte_size(content) do
        binary_part(content, start_byte, byte_size(content) - start_byte)
      else
        content
      end

    {text, _truncated, _total} = Bounds.truncate_text(slice_source, max_bytes)
    text
  end

  defp stem_prefix(term) do
    down = String.downcase(term)

    stripped =
      cond do
        String.ends_with?(down, "ing") and String.length(down) > 5 -> String.slice(down, 0..-4//1)
        String.ends_with?(down, "ies") and String.length(down) > 5 -> String.slice(down, 0..-4//1)
        String.ends_with?(down, "ed") and String.length(down) > 4 -> String.slice(down, 0..-3//1)
        String.ends_with?(down, "es") and String.length(down) > 4 -> String.slice(down, 0..-3//1)
        String.ends_with?(down, "s") and String.length(down) > 3 -> String.slice(down, 0..-2//1)
        true -> down
      end

    if String.length(stripped) >= 3, do: stripped, else: down
  end

  defp find_grapheme_match(_haystack, []), do: nil

  defp find_grapheme_match(haystack, needle) do
    needle_len = length(needle)
    hay_len = length(haystack)

    if needle_len > hay_len do
      nil
    else
      do_find_grapheme(haystack, needle, needle_len, 0, hay_len - needle_len)
    end
  end

  defp do_find_grapheme(_haystack, _needle, _len, idx, max_idx) when idx > max_idx, do: nil

  defp do_find_grapheme(haystack, needle, len, idx, max_idx) do
    if Enum.take(haystack, len) == needle do
      {idx, len}
    else
      do_find_grapheme(tl(haystack), needle, len, idx + 1, max_idx)
    end
  end

  defp query_terms(query) when is_binary(query) do
    query
    |> String.downcase()
    |> String.replace(~r/["()*:^|&!-]+/u, " ")
    |> String.split(~r/\s+/u, trim: true)
    |> Enum.reject(&(byte_size(&1) < 2))
    |> Enum.uniq()
    |> Enum.take(8)
  end

  defp query_terms(_), do: []
end
