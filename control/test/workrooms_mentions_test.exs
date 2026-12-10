defmodule SymmetryControl.Workrooms.MentionsTest do
  use ExUnit.Case, async: true

  alias SymmetryControl.Workrooms.Mentions

  test "extracts sorted deduplicated mentions" do
    body = "Hey @Codex and @claude, also @codex. Email a@b.com is not a mention."
    assert Mentions.extract(body) == ["claude", "codex"]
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

  test "extracts mentions from paragraphs, blockquotes, lists, headings, and emphasis" do
    body = """
    # Release @heading

    Paragraph @paragraph with **@emphasis** and @second.

    > Quoted @blockquote prose.

    - Item @list_item
    - Nested
      - @nested_item
    """

    assert Mentions.extract(body) == [
             "blockquote",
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
