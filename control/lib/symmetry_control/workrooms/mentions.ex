defmodule SymmetryControl.Workrooms.Mentions do
  @moduledoc """
  Server-derived `@mention` extraction.

  Mentions are read only from top-level unquoted Markdown prose: fenced and indented
  code blocks, inline code, blockquotes, HTML comments, and URL text are ignored so a
  pasted snippet or quoted reply can never target an agent. Results are lowercased,
  deduplicated, and sorted for deterministic epoch accounting.
  """

  @mention ~r/(?:^|[^A-Za-z0-9_.-])@([A-Za-z0-9](?:[A-Za-z0-9._-]{0,61}[A-Za-z0-9])?)/u
  @html_comment ~r/<!--.*?(?:-->|\z)/su
  @whitespace ~r/\s/u
  @name_char ~r/^[A-Za-z0-9_.-]$/u
  @block_tags ~w(p h1 h2 h3 h4 h5 h6 ul ol li dl dt dd table thead tbody tr th td hr div section article aside nav header footer main figure figcaption details summary)

  @spec extract(String.t()) :: [String.t()]
  def extract(body) when is_binary(body) do
    {_status, ast, _messages} = EarmarkParser.as_ast(body)
    prose = ast |> Enum.map_join("\n", &render/1) |> strip_html_comments()
    url_ranges = url_ranges(prose)

    @mention
    |> Regex.scan(prose, return: :index)
    |> Enum.reduce([], fn [{_, _}, {name_start, name_length}], acc ->
      if url_offset?(url_ranges, name_start - 1) do
        acc
      else
        [prose |> binary_part(name_start, name_length) |> String.downcase() | acc]
      end
    end)
    |> Enum.reverse()
    |> Enum.uniq()
    |> Enum.sort()
  end

  def extract(_body), do: []

  defp render(nodes) when is_list(nodes), do: Enum.map_join(nodes, "", &render/1)
  defp render(text) when is_binary(text), do: text
  defp render({:comment, _attrs, _children, _meta}), do: ""
  defp render({"blockquote", _attrs, _children, _meta}), do: "\n"
  defp render({"pre", _attrs, _children, _meta}), do: "\n"
  defp render({"script", _attrs, _children, _meta}), do: "\n"
  defp render({"style", _attrs, _children, _meta}), do: "\n"
  defp render({"code", _attrs, children, _meta}), do: code_boundary(children)
  defp render({"br", _attrs, _children, _meta}), do: "\n"
  defp render({"a", attrs, children, _meta}), do: if(url_link?(attrs, children), do: " ", else: render(children))

  defp render({tag, _attrs, children, _meta}) when tag in @block_tags do
    "\n" <> render(children) <> "\n"
  end

  defp render({_tag, _attrs, children, _meta}), do: render(children)
  defp render(_node), do: ""

  defp strip_html_comments(text), do: Regex.replace(@html_comment, text, " ")

  # Inline code contributes an unmatchable barrier plus its final glyph so an
  # adjacent token keeps the boundary rendered by Markdown without scanning code.
  defp code_boundary(children) do
    case text_content(children) do
      "" -> "\u0001 "
      text -> code_glyph(String.last(text))
    end
  end

  defp code_glyph(glyph) when is_binary(glyph) do
    if Regex.match?(@name_char, glyph), do: "\u0001" <> glyph, else: "\u0001 "
  end

  defp text_content(nodes) when is_list(nodes), do: Enum.map_join(nodes, "", &text_content/1)
  defp text_content(text) when is_binary(text), do: text
  defp text_content({_tag, _attrs, children, _meta}), do: text_content(children)
  defp text_content(_node), do: ""

  defp url_link?(attrs, children) do
    text = text_content(children)
    href = href(attrs)

    text == href or mailto_text?(href, text) or
      (text != "" and not Regex.match?(@whitespace, text) and url_token?(text))
  end

  defp mailto_text?("mailto:" <> address, text), do: address == text
  defp mailto_text?(_href, _text), do: false

  defp href(attrs) do
    case List.keyfind(attrs, "href", 0) do
      {"href", value} -> value
      nil -> nil
    end
  end

  defp url_ranges(text) do
    if String.contains?(text, "//") or String.contains?(text, "mailto:") or String.contains?(text, "www.") do
      ~r/[^\s]+/u
      |> Regex.scan(text, return: :index)
      |> Enum.flat_map(fn [{start, length}] ->
        token = binary_part(text, start, length)

        if url_token?(token) do
          [{start, start + length}]
        else
          []
        end
      end)
    else
      []
    end
  end

  defp url_token?(token) do
    String.contains?(token, "://") or String.starts_with?(token, "mailto:") or
      String.starts_with?(token, "www.") or String.starts_with?(token, "//")
  end

  defp url_offset?(ranges, offset), do: Enum.any?(ranges, fn {start, stop} -> offset >= start and offset < stop end)
end
