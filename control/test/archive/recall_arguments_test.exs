defmodule SymmetryControl.Archive.RecallArgumentsTest do
  use ExUnit.Case, async: true

  alias SymmetryControl.Archive.Recall

  @id "0b0b0b0b-0000-4000-8000-000000000000"

  test "malformed tool arguments are refused as invalid_params without raising" do
    cases = [
      {"symmetry_get_turn", %{"session_id" => @id, "turn_seq" => 1}},
      {"symmetry_get_turn", %{"session_id" => "nope", "incarnation_seq" => 1, "turn_seq" => 1}},
      {"symmetry_get_turn", %{"turn_id" => @id, "max_bytes" => 511}},
      {"symmetry_get_turn", %{"session_id" => @id, "incarnation_seq" => 1, "from_seq" => 3, "to_seq" => 2}},
      {"symmetry_search_turns", %{"query" => "q", "cursor" => "2147483648"}},
      {"symmetry_recall", %{"query" => "q", "cursor" => "m:1,t:2147483648"}},
      {"symmetry_scan", %{"session_id" => @id, "keyword_or_re2" => "a", "cursor" => "s:0"}},
      {"symmetry_scan", %{"session_id" => @id, "keyword_or_re2" => String.duplicate("a", 257)}},
      {"symmetry_sketch", %{"session_id" => @id, "unknown" => true}},
      {"symmetry_get_room_turns", %{"workroom_id" => @id, "from_seq" => 2, "to_seq" => 1}},
      {"symmetry_search_turns", "not an object"}
    ]

    for {tool, args} <- cases do
      assert {:error, %{code: "invalid_params"}} = Recall.validate_arguments(tool, args),
             "#{tool} #{inspect(args)}"
    end
  end
end
