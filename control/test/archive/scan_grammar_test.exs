defmodule SymmetryControl.Archive.ScanGrammarTest do
  use ExUnit.Case, async: true
  use ExUnitProperties

  alias SymmetryControl.Archive.ScanGrammar

  defp matches?(pattern, text, tool \\ "none") do
    {:ok, matcher} = ScanGrammar.compile(pattern)
    matcher.(text, tool)
  end

  test "accepts literals, alternation, .*, string anchors and escaped metacharacters" do
    cases = [
      {"Need", "a needle", true},
      {"cat|dog", "hotdog", true},
      {"a.*c", "abbbc", true},
      {"a.*c", "a\nc", false},
      {"^ab", "abc", true},
      {"^ab", "x\nab", false},
      {"bc$", "abc", true},
      {"bc$", "bc\n", false},
      {"a\\|b", "a|b", true},
      {"a\\|b", "a", false},
      {"foo\\*bar", "foo*bar", true},
      {"foo\\*bar", "fooXbar", false},
      {"x\nx\nx", "x\nx\nx\nx", true},
      {"a\nx.*end", "a\nx a\nx end", true},
      {"a\n\nb", "a\n\nb", true},
      {"a\n\nb", "a\nc\nb", false}
    ]

    for {pattern, text, expected} <- cases do
      assert matches?(pattern, text) == expected, inspect({pattern, text})
    end
  end

  test "^$ matches only when the content or the tool field is empty" do
    assert matches?("^$", "", "bash")
    assert matches?("^$", "text", "")
    refute matches?("^$", "text", "bash")
  end

  test "rejects every other regex construct instead of treating it literally" do
    for pattern <- [
          "[ab]",
          "(a)",
          "a+",
          "a?",
          "a{2}",
          "a.b",
          "foo*",
          "*bar",
          "\\d",
          "\\1",
          "(?=a)",
          "a^b",
          "a$b",
          "a|",
          "|a",
          "a\\",
          ""
        ] do
      assert ScanGrammar.compile(pattern) == {:error, :invalid}, inspect(pattern)
    end
  end

  property "agrees with a regex engine on the accepted subset" do
    atom = member_of(["a", "b", "\n", ".*"])

    branch =
      gen all(
            start <- member_of(["", "^"]),
            atoms <- list_of(atom, min_length: 1, max_length: 5),
            stop <- member_of(["", "$"])
          ) do
        {start, Enum.join(atoms), stop}
      end

    text = map(list_of(member_of(["a", "b", "\n"]), max_length: 10), &Enum.join/1)

    check all(
            branches <- list_of(branch, min_length: 1, max_length: 2),
            text <- text,
            max_runs: 500
          ) do
      pattern = Enum.map_join(branches, "|", fn {start, body, stop} -> start <> body <> stop end)

      # PCRE's `$` also matches before a final newline; RE2's does not.
      reference =
        Enum.map_join(branches, "|", fn {start, body, stop} ->
          start <> body <> if(stop == "$", do: "\\z", else: "")
        end)

      expected = Regex.match?(Regex.compile!(reference), text)

      # The same text in both fields, so only one field's semantics are compared.
      assert matches?(pattern, text, text) == expected, inspect({pattern, text})
    end
  end

  # A backtracking matcher needs ~n^5 steps for the first case and would hit the timeout.
  @tag timeout: 5_000
  test "adversarial patterns over large turns stay linear and still find a late hit" do
    refute matches?("a.*a.*a.*a.*a.*b", "b" <> String.duplicate("a", 32_768))

    text = String.duplicate("x\n", 16_000) <> "x\ny"
    assert matches?(String.duplicate("x\n", 100) <> "y", text)
    refute matches?(String.duplicate("x\n", 100) <> "z|y\ny", text)
  end
end
