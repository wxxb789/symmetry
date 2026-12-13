defmodule SymmetryControl.Workrooms.MentionsTest do
  use ExUnit.Case, async: true

  alias SymmetryControl.Workrooms.Mentions

  test "extracts sorted deduplicated mentions" do
    body = "Hey @Codex and @claude_code, also @codex. Email a@b.com is not a mention."
    assert Mentions.extract(body) == ["claude_code", "codex"]
  end

  test "ignores fenced and inline code" do
    body = """
    Please @codex handle this.

    ```
    @inside_fence should not count
    ```

    ~~~elixir
    @tilde_fence
    ~~~

    Inline `@inline` is code.

    Final @pi mention.
    """

    assert Mentions.extract(body) == ["codex", "pi"]
  end

  test "four-backtick fence does not close on a three-backtick line" do
    body = """
    Before @real.

    ````markdown
    ```elixir
    @fake
    ```
    ````

    After @tail.
    """

    assert Mentions.extract(body) == ["real", "tail"]
  end

  test "ignores four-space indented code blocks" do
    body = "Before @real.\n\n    @fake\n    @also_fake\n\nAfter @tail.\n"

    assert Mentions.extract(body) == ["real", "tail"]
  end

  test "ignores multi-backtick inline code spans around prose mentions" do
    body = "Prose @before ``@fake`` and `@also_fake` then @after."

    assert Mentions.extract(body) == ["after", "before"]
  end

  test "ignores blockquoted mentions" do
    assert Mentions.extract("> @alice quoted reply") == []
    assert Mentions.extract("before\n\n> @alice quoted\n\nafter @bob") == ["bob"]
  end

  test "ignores standalone and inline HTML comments" do
    assert Mentions.extract("<!-- @alice -->") == []
    assert Mentions.extract("visible @bob\n\n<!-- @alice -->\n\nmore") == ["bob"]
    assert Mentions.extract("before <!-- @hidden --> after @bob") == ["bob"]
    assert Mentions.extract("before <!-- @hidden") == []
  end

  test "ignores URL text and autolinks" do
    assert Mentions.extract("https://github.com/@alice/repo") == []
    assert Mentions.extract("<https://example.com/@codex>") == []
    assert Mentions.extract("[https://github.com/@alice/repo](https://example.com)") == []
    assert Mentions.extract("see [the repo](https://github.com/@alice/repo) and @bob") == ["bob"]
    assert Mentions.extract("[read https://example.com/@alice for @bob](https://example.com)") == ["bob"]
    assert Mentions.extract("mailto:@alice and @bob") == ["bob"]
    assert Mentions.extract("<user@example.com>") == []
  end

  test "extracts mentions from link text" do
    assert Mentions.extract("please [ask @bob](https://example.com) now") == ["bob"]
  end

  test "respects inline code and emphasis boundaries" do
    assert Mentions.extract("foo`x`@alice") == []
    assert Mentions.extract("foo`x` @alice") == ["alice"]
    assert Mentions.extract("`x`@alice") == []
    assert Mentions.extract("`@`alice") == []
    assert Mentions.extract("`@`@alice") == ["alice"]
    assert Mentions.extract("`!`@alice") == ["alice"]
    assert Mentions.extract("@ali*ce*") == ["alice"]
    assert Mentions.extract("foo*bar*@alice") == []
    assert Mentions.extract("foo *bar* @alice") == ["alice"]
  end

  test "extracts mentions from paragraphs, lists, headings, and emphasis" do
    body = """
    # Release @heading

    Paragraph @paragraph with **@emphasis** and @second.

    - Item @list_item
    - Nested
      - @nested_item
    """

    assert Mentions.extract(body) == [
             "emphasis",
             "heading",
             "list_item",
             "nested_item",
             "paragraph",
             "second"
           ]
  end

  test "does not treat email addresses or words prefixed by identifier characters as mentions" do
    assert Mentions.extract("contact user@codex.dev and @valid") == ["valid"]
    assert Mentions.extract("x@codex") == []
  end
end
