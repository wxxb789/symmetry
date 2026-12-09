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
      Enum.reduce_while(entries, {[], 0, false}, fn entry, {kept, used, false} ->
        size = entry |> Jason.encode!() |> byte_size()

        if used + size > max_bytes do
          {:halt, {kept, used, true}}
        else
          {:cont, {[entry | kept], used + size, false}}
        end
      end)

    {Enum.reverse(kept), truncated?}
  end

  @spec trim_utf8(binary(), non_neg_integer()) :: binary()
  def trim_utf8(text, max_bytes) do
    {trimmed, _truncated?, _total} = truncate_text(text, max_bytes)
    trimmed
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

  @spec utf8_boundary(binary(), non_neg_integer()) :: non_neg_integer()
  def utf8_boundary(_text, 0), do: 0

  def utf8_boundary(text, cut) do
    cond do
      cut >= byte_size(text) -> byte_size(text)
      :binary.at(text, cut) in 0x80..0xBF -> utf8_boundary(text, cut - 1)
      true -> cut
    end
  end
end
