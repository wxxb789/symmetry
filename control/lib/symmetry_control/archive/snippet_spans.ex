defmodule SymmetryControl.Archive.SnippetSpans do
  @moduledoc """
  Plain-text excerpt and grapheme-offset span extraction for PostgreSQL FTS hits.

  Uses PostgreSQL's own `ts_headline` sentinel markers (stripped to plain text —
  never HTML) as the authoritative source of FTS lexeme/stem spans over
  `content_text`, with exact case-insensitive grapheme fallback when no
  `content_headline` is provided. NEVER fabricates a highlight span over
  unrelated opening graphemes when no match exists in content: metadata-only
  matches report `spans: []` (or exact metadata spans if matched in metadata)
  paired with `matched_in` / `match_field`.
  """

  alias SymmetryControl.Archive.Bounds

  @start_sel <<0x1E>>
  @stop_sel <<0x1F>>

  @spec resolve(String.t(), map(), String.t(), pos_integer()) :: {String.t(), [[non_neg_integer()]], String.t()}
  def resolve(content, row, query, max_bytes) do
    terms = query_terms(query)
    {content_snippet, content_spans} = snippet_with_spans(content, terms, max_bytes)

    if content_spans == [] do
      case parse_pg_headline(row["content_headline"], max_bytes) do
        {hl_snippet, [_ | _] = hl_spans} ->
          {hl_snippet, hl_spans, "content_text"}

        _ ->
          case find_metadata_match(row, terms, max_bytes) do
            {meta_snippet, field} ->
              # Match occurred in metadata rather than content_text: return
              # `spans: []` (never fabricate spans over unrelated content!).
              {meta_snippet, [], field}

            nil ->
              if content_snippet == "" do
                {fallback_metadata_excerpt(row, max_bytes), [], "metadata"}
              else
                {content_snippet, [], "content_text"}
              end
          end
      end
    else
      {content_snippet, content_spans, "content_text"}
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

  # Parse PostgreSQL `ts_headline(..., 'StartSel=\x1E, StopSel=\x1F, ...')` into
  # plain text (zero markup/control bytes) plus exact UTF-8 grapheme spans.
  defp parse_pg_headline(headline, max_bytes) when is_binary(headline) and headline != "" do
    if String.contains?(headline, @start_sel) and String.contains?(headline, @stop_sel) do
      {plain, spans} = extract_sentinel_spans(headline)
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

  defp parse_pg_headline(_headline, _max_bytes), do: {nil, []}

  defp extract_sentinel_spans(headline) do
    headline
    |> String.graphemes()
    |> Enum.reduce({[], 0, nil, []}, fn
      @start_sel, {chars, idx, _open, spans} ->
        {chars, idx, idx, spans}

      @stop_sel, {chars, idx, open, spans} when is_integer(open) and idx > open ->
        {chars, idx, nil, [[open, idx] | spans]}

      @stop_sel, {chars, idx, _open, spans} ->
        {chars, idx, nil, spans}

      g, {chars, idx, open, spans} ->
        {[g | chars], idx + 1, open, spans}
    end)
    |> then(fn {chars, _idx, _open, spans} ->
      plain = chars |> Enum.reverse() |> IO.iodata_to_binary()
      {plain, Enum.reverse(spans)}
    end)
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
