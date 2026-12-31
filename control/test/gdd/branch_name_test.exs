defmodule SymmetryControl.Gdd.BranchNameTest do
  use ExUnit.Case, async: true

  alias SymmetryControl.Gdd.Advance

  test "only safe Git ref names are branches" do
    for name <- ["main", "release/2026", "symmetry/change-1.2_x", String.duplicate("a", 255)] do
      assert Advance.valid_branch?(name), name
    end

    unsafe = [
      "",
      "../escape",
      "a..b",
      "a//b",
      "a@{1}",
      "-x",
      "/x",
      "x/",
      "x.",
      "x.lock",
      "a b",
      String.duplicate("a", 256),
      nil
    ]

    for name <- unsafe, do: refute(Advance.valid_branch?(name), inspect(name))
  end
end
