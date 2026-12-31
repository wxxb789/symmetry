defmodule SymmetryControl.Archive.BoundsTest do
  use ExUnit.Case, async: true
  use ExUnitProperties

  alias SymmetryControl.Archive.Bounds

  property "fit never keeps more than max_bytes and reports what it dropped" do
    entries = list_of(map(string(:alphanumeric, max_length: 60), &%{"text" => &1}), max_length: 6)
    # A shrinker that cannot shrink must not force an oversized entry through.
    shrinkers = member_of([nil, fn entry, _max -> entry end, fn _entry, _max -> %{} end])

    check all(rows <- entries, max_bytes <- integer(0..120), shrink <- shrinkers, max_runs: 100) do
      {kept, truncated?} = Bounds.fit(rows, max_bytes, shrink)
      used = Enum.reduce(kept, 0, &(byte_size(Jason.encode!(&1)) + &2)) + max(length(kept) - 1, 0)

      assert used <= max_bytes
      assert truncated? == (kept != rows)
    end
  end
end
