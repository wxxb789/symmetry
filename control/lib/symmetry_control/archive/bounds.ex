defmodule SymmetryControl.Archive.Bounds do
  @moduledoc """
  Hard response ceilings for every recall surface.

  A bound is enforced on the encoded UTF-8 bytes of the entries actually
  returned, not on an estimate. The first entry that would exceed the ceiling is
  dropped and `truncated` is reported so callers can page with `next_cursor`.
  """

  @spec fit([map()], non_neg_integer(), (map(), non_neg_integer() -> map()) | nil) :: {[map()], boolean()}
  def fit(entries, max_bytes, shrink_fun \\ nil) do
    {kept, _used, truncated?} =
      Enum.reduce_while(entries, {[], 0, false}, fn entry, {kept, used, false} ->
        # Account for JSON array comma separator between items.
        sep = if kept == [], do: 0, else: 1
        size = (entry |> Jason.encode!() |> byte_size()) + sep

        cond do
          used + size <= max_bytes ->
            {:cont, {[entry | kept], used + size, false}}

          kept == [] and is_function(shrink_fun, 2) ->
            shrunk = shrink_fun.(entry, max_bytes)
            shrunk_size = byte_size(Jason.encode!(shrunk))

            if shrunk_size <= max_bytes do
              {:halt, {[shrunk], shrunk_size, true}}
            else
              {:halt, {[], 0, true}}
            end

          true ->
            {:halt, {kept, used, true}}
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
