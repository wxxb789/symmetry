defmodule SymmetryControl.Workrooms.MentionsTest do
  use ExUnit.Case, async: true

  alias SymmetryControl.Workrooms.Mentions

  @cases [
    {"lowercases, deduplicates and sorts", "Hey @Codex and @claude_code, also @codex.", ~w(claude_code codex)},
    {"paragraphs, headings, lists, emphasis",
     "# Release @heading\n\nText @paragraph **@emphasis**\n\n- @item\n  - @nested",
     ~w(emphasis heading item nested paragraph)},
    {"link text", "please [ask @bob](https://example.com) now", ~w(bob)},
    {"fenced code", "@a\n\n```\n@x\n```\n\n~~~elixir\n@y\n~~~\n\n@b", ~w(a b)},
    {"longer fence is not closed by a shorter one", "@a\n\n````md\n```\n@x\n```\n````\n\n@b", ~w(a b)},
    {"indented code", "@a\n\n    @x\n    @y\n\n@b", ~w(a b)},
    {"inline code", "@a ``@x`` `@y` @b", ~w(a b)},
    {"blockquote", "before\n\n> @x quoted\n\nafter @bob", ~w(bob)},
    {"HTML comments", "<!-- @x -->\n\nmore <!-- @y --> @bob <!-- @z", ~w(bob)},
    {"URLs and autolinks",
     "https://github.com/@x/repo <https://example.com/@y> mailto:@z [https://e.com/@w](https://e.com) @bob", ~w(bob)},
    {"URL target and URL inside link text",
     "[the repo](https://e.com/@x) [read https://e.com/@y for @bob](https://e.com)", ~w(bob)},
    {"emails and identifier prefixes", "a@b.com <user@example.com> x@codex user@codex.dev @valid", ~w(valid)},
    {"code glued to a mention keeps its last glyph", "foo`x`@a `x`@b `@`c", []},
    {"code followed by space or punctuation is a boundary", "foo`x` @a `@`@b `!`@c", ~w(a b c)},
    {"emphasis boundaries", "@ali*ce* foo*bar*@x foo *bar* @bob", ~w(alice bob)}
  ]

  for {name, body, expected} <- @cases do
    test name do
      assert Mentions.extract(unquote(body)) == unquote(expected)
    end
  end
end
