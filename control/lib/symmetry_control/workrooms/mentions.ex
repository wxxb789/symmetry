defmodule SymmetryControl.Workrooms.Mentions do
  @moduledoc """
  Server-derived `@mention` extraction.

  Mentions are read only from top-level prose: fenced code blocks, inline code, and
  blockquoted lines are ignored so a quoted PR body or a pasted snippet can never
  target an agent. Results are lowercased, deduplicated, and sorted for deterministic
  epoch accounting.
  """

  @mention ~r/(?:^|[^A-Za-z0-9_.-])@([A-Za-z0-9](?:[A-Za-z0-9._-]{0,61}[A-Za-z0-9])?)/u
  @fence_open ~r/^\s{0,3}(?<fence>`{3,}|~{3,})/
  @fence_close ~r/^\s{0,3}(?<fence>`{3,}|~{3,})\s*$/

  @spec extract(String.t()) :: [String.t()]
  def extract(body) when is_binary(body) do
    body
    |> String.split(~r/\r?\n/u)
    |> Enum.reduce({[], nil}, &scan_line/2)
    |> elem(0)
    |> Enum.reverse()
    |> Enum.uniq()
    |> Enum.sort()
  end

  def extract(_body), do: []

  defp scan_line(line, {acc, nil}) do
    case Regex.named_captures(@fence_open, line) do
      %{"fence" => fence} -> {acc, String.first(fence)}
      nil -> {append_matches(line, acc), nil}
    end
  end

  defp scan_line(line, {acc, fence_char}) do
    case Regex.named_captures(@fence_close, line) do
      %{"fence" => fence} -> if String.first(fence) == fence_char, do: {acc, nil}, else: {acc, fence_char}
      nil -> {acc, fence_char}
    end
  end

  defp append_matches(line, acc) do
    case Regex.scan(@mention, strip_inline_code(line)) do
      [] -> acc
      matches -> Enum.reduce(matches, acc, fn [_, name], list -> [String.downcase(name) | list] end)
    end
  end

  defp strip_inline_code(line) do
    if line |> String.trim_leading() |> String.starts_with?(">") do
      ""
    else
      Regex.replace(~r/(`+)[^\n]*?\1/u, line, " ")
    end
  end
end
