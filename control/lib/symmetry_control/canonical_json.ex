defmodule SymmetryControl.CanonicalJson do
  @moduledoc """
  RFC 8785 JSON Canonicalization Scheme encoding for effect idempotency digests.

  Object members sort by UTF-16 code units, numbers use ECMAScript `Number::toString`
  semantics (shortest round-trip form, exponential outside `1e-6 <= |x| < 1e21`), and no
  insignificant whitespace is emitted. A replayed body therefore matches the stored
  `(run_id, transition_id)` digest regardless of member order or `1.0`-versus-`1` spelling.
  """

  @spec encode(term()) :: binary()
  def encode(value), do: value |> iodata() |> IO.iodata_to_binary()

  @spec sha256(term()) :: binary()
  def sha256(value), do: value |> encode() |> then(&:crypto.hash(:sha256, &1))

  defp iodata(nil), do: "null"
  defp iodata(true), do: "true"
  defp iodata(false), do: "false"
  defp iodata(value) when is_integer(value), do: Integer.to_string(value)
  defp iodata(value) when is_float(value), do: number(value)
  defp iodata(value) when is_binary(value), do: Jason.encode!(value)

  defp iodata(value) when is_list(value) do
    ["[", Enum.map_intersperse(value, ",", &iodata/1), "]"]
  end

  defp iodata(value) when is_map(value) do
    members =
      value
      |> Enum.map(fn {key, member} -> {to_string(key), member} end)
      |> Enum.sort_by(fn {key, _member} -> utf16(key) end)

    encoded = Enum.map(members, fn {key, member} -> [Jason.encode!(key), ":", iodata(member)] end)
    ["{", Enum.intersperse(encoded, ","), "}"]
  end

  defp utf16(key), do: :unicode.characters_to_binary(key, :utf8, {:utf16, :big})

  defp number(value) when value == 0.0, do: "0"

  defp number(value) do
    sign = if value < 0.0, do: "-", else: ""
    {digits, point} = digits_and_point(abs(value))
    sign <> format(digits, point)
  end

  defp digits_and_point(value) do
    {mantissa, exponent} =
      case String.split(:erlang.float_to_binary(value, [:short]), "e") do
        [mantissa] -> {mantissa, 0}
        [mantissa, exponent] -> {mantissa, String.to_integer(exponent)}
      end

    [whole, fraction] = String.split(mantissa, ".")
    digits = String.trim_leading(whole <> fraction, "0")
    leading = String.length(whole <> fraction) - String.length(digits)
    digits = String.trim_trailing(digits, "0")
    digits = if digits == "", do: "0", else: digits
    point = exponent + String.length(whole <> fraction) - String.length(fraction) - leading

    {digits, point}
  end

  defp format(digits, point) do
    length = String.length(digits)

    cond do
      point > 21 ->
        exponential(digits, point)

      point >= length ->
        digits <> String.duplicate("0", point - length)

      point > 0 ->
        String.slice(digits, 0, point) <> "." <> String.slice(digits, point, length - point)

      point > -6 ->
        "0." <> String.duplicate("0", -point) <> digits

      true ->
        exponential(digits, point)
    end
  end

  defp exponential(digits, point) do
    {first, rest} = String.split_at(digits, 1)
    significand = if rest == "", do: first, else: first <> "." <> rest
    exponent = point - 1
    suffix = if exponent >= 0, do: "+" <> Integer.to_string(exponent), else: Integer.to_string(exponent)
    significand <> "e" <> suffix
  end
end
