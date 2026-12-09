defmodule SymmetryControl.Archive.SnippetSpans do
  @moduledoc """
  Plain-text excerpt and grapheme-offset span extraction for PostgreSQL FTS hits.

  Derives exact character spans over original UTF-8 grapheme indices so
  case-folding length changes (e.g. İ, ß) never skew offsets, and emits bounded
  match spans + `match_field` indicators even when PostgreSQL FTS matched via
  English stemming or metadata (`tool_name`, `files_touched`).
  """

  alias SymmetryControl.Archive.Bounds

  @spec resolve(String.t(), map(), String.t(), pos_integer()) :: {String.t(), [[non_neg_integer()]], String.t()}
  def resolve(content, row, query, max_bytes) do
    terms = query_terms(query)
    {content_snippet, content_spans} = snippet_with_spans(content, terms, max_bytes)

    if content_spans == [] do
      case find_metadata_match(row, terms, max_bytes) do
        {meta_snippet, meta_spans, field} ->
          {meta_snippet, meta_spans, field}

        nil ->
          {stem_snippet, stem_spans} = stem_snippet_with_spans(content, terms, max_bytes)

          cond do
            stem_spans != [] ->
              {stem_snippet, stem_spans, "content_text"}

            content_snippet != "" ->
              {content_snippet, non_empty_span(content_snippet, []), "content_text"}

            true ->
              meta = fallback_metadata_excerpt(row, max_bytes)
              {meta, non_empty_span(meta, []), "metadata"}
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
        {_, spans} = snippet_with_spans(excerpt, terms, max_bytes)
        spans = if spans == [], do: stem_spans_in_text(excerpt, terms), else: spans
        {excerpt, non_empty_span(excerpt, spans), "tool_name"}

      files != [] and Enum.any?(files, &terms_match_text?(&1, terms)) ->
        matching_files = Enum.filter(files, &terms_match_text?(&1, terms))
        excerpt = Bounds.trim_utf8("files:" <> Enum.join(Enum.take(matching_files, 5), ", "), max_bytes)
        {_, spans} = snippet_with_spans(excerpt, terms, max_bytes)
        spans = if spans == [], do: stem_spans_in_text(excerpt, terms), else: spans
        {excerpt, non_empty_span(excerpt, spans), "files_touched"}

      true ->
        nil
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

  defp non_empty_span(_text, [_ | _] = spans), do: spans

  defp non_empty_span(text, []) do
    len = String.length(text)
    if len > 0, do: [[0, min(len, 16)]], else: []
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

  defp stem_snippet_with_spans(content, terms, max_bytes) do
    graphemes = String.graphemes(content)
    downcased = Enum.map(graphemes, &String.downcase/1)
    stems = terms |> Enum.map(&stem_prefix/1) |> Enum.filter(&(String.length(&1) >= 3)) |> Enum.uniq()

    anchor_char =
      Enum.find_value(stems, 0, fn stem ->
        case find_grapheme_match(downcased, String.graphemes(stem)) do
          {idx, _len} -> max(idx - div(max_bytes, 4), 0)
          nil -> nil
        end
      end)

    text = slice_from_grapheme(content, graphemes, anchor_char, max_bytes)
    {text, stem_spans_in_text(text, terms)}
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

  defp stem_spans_in_text(text, terms) do
    text_down = text |> String.graphemes() |> Enum.map(&String.downcase/1)
    stems = terms |> Enum.map(&stem_prefix/1) |> Enum.filter(&(String.length(&1) >= 3)) |> Enum.uniq()

    stems
    |> Enum.flat_map(fn stem ->
      case find_grapheme_match(text_down, String.graphemes(stem)) do
        {start_idx, len} ->
          stop_idx = extend_word_end(text_down, start_idx + len)
          [[start_idx, stop_idx]]

        nil ->
          []
      end
    end)
    |> Enum.uniq()
    |> Enum.sort()
  end

  defp extend_word_end(graphemes, idx) do
    case Enum.at(graphemes, idx) do
      nil -> idx
      g -> if Regex.match?(~r/^[[:alnum:]_]$/u, g), do: extend_word_end(graphemes, idx + 1), else: idx
    end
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
