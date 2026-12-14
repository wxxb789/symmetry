defmodule SymmetryControl.Text do
  @moduledoc """
  Byte-bounded text projection for stored payload limits.

  Truncation never splits a UTF-8 sequence, so stored previews stay valid JSON strings
  while honouring the exact byte budget of their column or wire field.
  """

  @spec truncate_utf8_bytes(String.t(), non_neg_integer()) :: String.t()
  def truncate_utf8_bytes(text, limit) when byte_size(text) <= limit, do: text

  def truncate_utf8_bytes(text, limit) do
    text
    |> String.to_charlist()
    |> Enum.reduce_while({[], 0}, fn char, {acc, used} ->
      size = byte_size(<<char::utf8>>)

      if used + size > limit do
        {:halt, {acc, used}}
      else
        {:cont, {[char | acc], used + size}}
      end
    end)
    |> elem(0)
    |> Enum.reverse()
    |> IO.iodata_to_binary()
  end
end
