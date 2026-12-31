defmodule SymmetryControl.CanonicalJsonTest do
  use ExUnit.Case, async: true
  use ExUnitProperties

  alias SymmetryControl.CanonicalJson

  test "numbers follow ECMAScript Number::toString" do
    for {value, encoded} <- [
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
        ] do
      assert CanonicalJson.encode(value) == encoded, "#{inspect(value)}"
    end

    assert CanonicalJson.sha256(%{"exit_code" => 1}) == CanonicalJson.sha256(%{"exit_code" => 1.0})
  end

  test "output carries no insignificant whitespace" do
    assert CanonicalJson.encode(%{"b" => [1, nil, true], "a" => %{"c" => "d e"}}) ==
             ~s({"a":{"c":"d e"},"b":[1,null,true]})
  end

  # U+10000 is a surrogate pair (0xD800 ...) and therefore sorts before U+FFFF,
  # the opposite of code point order.
  property "members sort by UTF-16 code units" do
    key = one_of([string(:printable, max_length: 4), member_of(["\u{10000}", "\uFFFF", "\u{1F600}", "\uE000"])])

    check all(map <- map_of(key, integer(), max_length: 8), max_runs: 50) do
      %Jason.OrderedObject{values: values} = map |> CanonicalJson.encode() |> Jason.decode!(objects: :ordered_objects)
      expected = map |> Map.keys() |> Enum.sort_by(&:unicode.characters_to_binary(&1, :utf8, {:utf16, :big}))

      assert Enum.map(values, &elem(&1, 0)) == expected
    end

    assert CanonicalJson.encode(%{"\uFFFF" => 1, "\u{10000}" => 2}) == ~s({"\u{10000}":2,"\uFFFF":1})
  end
end
