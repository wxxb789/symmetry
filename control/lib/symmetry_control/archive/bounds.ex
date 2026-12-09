defmodule SymmetryControl.Archive.Bounds do
  @moduledoc """
  Hard response ceilings for every recall surface.

  A bound is enforced on the encoded UTF-8 bytes of the entries actually
  returned, not on an estimate. The first entry that would exceed the ceiling is
  dropped and `truncated` is reported so callers can page with `next_cursor`.
  """

  @spec fit([map()], non_neg_integer()) :: {[map()], boolean()}
  def fit(entries, max_bytes) do
    {kept, _used, truncated?} =
      Enum.reduce(entries, {[], 0, false}, fn entry, {kept, used, truncated?} ->
        size = entry |> Jason.encode!() |> byte_size()

        cond do
          truncated? -> {kept, used, true}
          used + size > max_bytes -> {kept, used, true}
          true -> {[entry | kept], used + size, false}
        end
      end)

    {Enum.reverse(kept), truncated?}
  end

  @spec truncate_text(binary(), non_neg_integer()) :: {binary(), boolean(), non_neg_integer()}
  def truncate_text(text, max_bytes) do
    total = byte_size(text)

    if total <= max_bytes do
      {text, false, total}
    else
      cut = utf8_boundary(text, max_bytes)
      {binary_part(text, 0, cut), true, total}
    end
  end

  defp utf8_boundary(_text, 0), do: 0

  defp utf8_boundary(text, cut) do
    cond do
      cut >= byte_size(text) -> byte_size(text)
      byte_at(text, cut) in 0x80..0xBF -> utf8_boundary(text, cut - 1)
      true -> cut
    end
  end

  defp byte_at(text, index) do
    :binary.at(text, index)
  rescue
    ArgumentError -> 0
  end
end
