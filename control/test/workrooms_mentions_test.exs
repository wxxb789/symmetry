defmodule SymmetryControl.Workrooms.MentionsTest do
  use ExUnit.Case, async: true

  alias SymmetryControl.Workrooms.Mentions

  test "extracts sorted deduplicated top-level mentions" do
    body = "Hey @Codex and @claude, also @codex. Email a@b.com is not a mention."
    assert Mentions.extract(body) == ["claude", "codex"]
  end

  test "ignores fenced code, inline code, and quoted lines" do
    body = """
    Please @codex handle this.

    ```
    @inside_fence should not count
    ```

    ~~~elixir
    @tilde_fence
    ~~~

    > @quoted should not count

    Inline `@inline` is prose? No, it is code.

    Final @pi mention.
    """

    assert Mentions.extract(body) == ["codex", "pi"]
  end

  test "does not treat email addresses or words prefixed by identifier characters as mentions" do
    assert Mentions.extract("contact user@codex.dev and @valid") == ["valid"]
    assert Mentions.extract("x@codex") == []
  end
end
