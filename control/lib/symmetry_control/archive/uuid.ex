defmodule SymmetryControl.Archive.UUID do
  @moduledoc """
  RFC 9562 UUIDv7 generation for immutable archive identities (`turn_id`,
  memory revisions, claims). Time-ordered identifiers keep b-tree inserts
  append-only while still being globally unique per row.
  """

  import Bitwise

  @spec generate() :: String.t()
  def generate do
    milliseconds = System.system_time(:millisecond) &&& 0xFFFFFFFFFFFF
    <<rand_a::12, rand_b::62, _unused::6>> = :crypto.strong_rand_bytes(10)
    Ecto.UUID.load!(<<milliseconds::48, 0x7::4, rand_a::12, 0b10::2, rand_b::62>>)
  end

  @spec dump(binary() | nil) :: binary() | nil
  def dump(nil), do: nil
  def dump(<<_::128>> = value), do: value
  def dump(value) when is_binary(value), do: Ecto.UUID.dump!(value)

  @spec dump_all([binary()]) :: [binary()]
  def dump_all(values) when is_list(values), do: Enum.map(values, &dump/1)
end
