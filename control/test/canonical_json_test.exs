defmodule SymmetryControl.CanonicalJsonTest do
  use ExUnit.Case, async: true

  alias SymmetryControl.CanonicalJson

  test "numbers follow ECMAScript Number::toString" do
    cases = [
      {0.0, "0"},
      {-0.0, "0"},
      {1.0, "1"},
      {-1.0, "-1"},
      {1.5, "1.5"},
      {-1234.5, "-1234.5"},
      {0.1, "0.1"},
      {100.0, "100"},
      {1.0e20, "100000000000000000000"},
      {1.0e21, "1e+21"},
      {1.0e-6, "0.000001"},
      {1.0e-7, "1e-7"},
      {1.7976931348623157e308, "1.7976931348623157e+308"}
    ]

    for {value, encoded} <- cases do
      assert CanonicalJson.encode(value) == encoded
    end
  end

  test "integers and integral floats canonicalize identically" do
    assert CanonicalJson.sha256(%{"generation" => 1}) == CanonicalJson.sha256(%{"generation" => 1.0})
  end

  test "object members sort by UTF-16 code units, not code points" do
    astral = "\u{10000}"
    bmp = "\uFFFF"

    encoded = CanonicalJson.encode(%{bmp => 1, astral => 2})
    expected = "{" <> Jason.encode!(astral) <> ":2," <> Jason.encode!(bmp) <> ":1}"

    assert encoded == expected
  end

  test "member order and insignificant spelling do not change the digest" do
    left = %{"schema_version" => "symmetry.v2.terminal_transition", "generation" => 3, "state" => "succeeded"}
    right = %{"state" => "succeeded", "generation" => 3.0, "schema_version" => "symmetry.v2.terminal_transition"}

    assert CanonicalJson.sha256(left) == CanonicalJson.sha256(right)

    assert CanonicalJson.encode(left) ==
             ~s({"generation":3,"schema_version":"symmetry.v2.terminal_transition","state":"succeeded"})
  end
end
