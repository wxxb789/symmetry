defmodule SymmetryControl.CanonicalJson do
  @moduledoc """
  Deterministic JSON encoding for external-effect idempotency digests.

  Object members are sorted by code point and encoding never emits insignificant
  whitespace, so a replayed body with different member order still matches the
  stored `(run_id, transition_id)` digest.
  """

  @spec encode(term()) :: binary()
  def encode(value), do: value |> iodata() |> IO.iodata_to_binary()

  @spec sha256(term()) :: binary()
  def sha256(value), do: value |> encode() |> then(&:crypto.hash(:sha256, &1))

  defp iodata(nil), do: "null"
  defp iodata(true), do: "true"
  defp iodata(false), do: "false"
  defp iodata(value) when is_integer(value), do: Integer.to_string(value)
  defp iodata(value) when is_float(value), do: Float.to_string(value)
  defp iodata(value) when is_binary(value), do: Jason.encode!(value)

  defp iodata(value) when is_list(value) do
    ["[", Enum.map_intersperse(value, ",", &iodata/1), "]"]
  end

  defp iodata(value) when is_map(value) do
    members =
      value
      |> Enum.map(fn {key, member} -> {to_string(key), member} end)
      |> Enum.sort_by(&elem(&1, 0))

    encoded =
      Enum.map(members, fn {key, member} -> [Jason.encode!(key), ":", iodata(member)] end)

    ["{", Enum.intersperse(encoded, ","), "}"]
  end
end
