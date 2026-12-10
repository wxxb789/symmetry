defmodule SymmetryControl.Workrooms.Mentions do
  @moduledoc """
  Server-derived `@mention` extraction.

  Mentions are read from Markdown prose: fenced and indented code blocks plus inline
  code spans are ignored so a pasted snippet can never target an agent. Results are
  lowercased, deduplicated, and sorted for deterministic epoch accounting.
  """

  @mention ~r/(?:^|[^A-Za-z0-9_.-])@([A-Za-z0-9](?:[A-Za-z0-9._-]{0,61}[A-Za-z0-9])?)/u

  @spec extract(String.t()) :: [String.t()]
  def extract(body) when is_binary(body) do
    {_status, ast, _messages} = EarmarkParser.as_ast(body)

    ast
    |> collect([])
    |> Enum.reverse()
    |> Enum.uniq()
    |> Enum.sort()
  end

  def extract(_body), do: []

  defp collect(nodes, acc) when is_list(nodes), do: Enum.reduce(nodes, acc, &collect/2)
  defp collect(text, acc) when is_binary(text), do: append_matches(text, acc)
  defp collect({"pre", _attrs, _children, _meta}, acc), do: acc
  defp collect({"code", _attrs, _children, _meta}, acc), do: acc
  defp collect({_tag, _attrs, children, _meta}, acc), do: collect(children, acc)
  defp collect(_node, acc), do: acc

  defp append_matches(text, acc) do
    Enum.reduce(Regex.scan(@mention, text), acc, fn [_, name], matches ->
      [String.downcase(name) | matches]
    end)
  end
end
