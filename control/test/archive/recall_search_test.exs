defmodule SymmetryControl.Archive.RecallSearchTest do
  use SymmetryControl.DataCase

  alias SymmetryControl.Archive.Dreaming.Lifecycle
  alias SymmetryControl.Archive.Recall
  alias SymmetryControl.ArchiveWorld
  alias SymmetryControl.Fixtures.Archive

  setup do
    world = ArchiveWorld.new()
    {:ok, world: world, credential: ArchiveWorld.recall_credential(world)}
  end

  defp search(credential, tool, args) do
    {:ok, result} = Recall.execute(credential, "symmetry_search_#{tool}", args)
    result[to_string(tool)]
  end

  defp highlighted(%{"snippet" => snippet, "spans" => spans}),
    do: Enum.map(spans, fn [from, to] -> String.slice(snippet, from, to - from) end)

  test "a turn hit carries a plain snippet, character spans and provenance", ctx do
    content = "héllo wörld — ☃ <b>the needle</b> sits here"
    %{id: id, turn_ids: [turn_id]} = ArchiveWorld.session!(ctx.world, [content])

    assert [hit] = search(ctx.credential, :turns, %{"query" => "needle"})
    assert hit["snippet"] =~ "needle"
    refute hit["snippet"] =~ <<0x1E>>
    refute hit["snippet"] =~ <<0x1F>>
    assert highlighted(hit) == ["needle"]

    assert %{"turn_id" => ^turn_id, "session_id" => ^id, "incarnation_seq" => 1, "turn_seq" => 1} = hit
  end

  test "PostgreSQL alone decides which words are highlighted", ctx do
    contents = [
      "the aircraft carried one raft",
      "the service runs nightly",
      "spoof \x1ES1\x1Efake\x1FE1\x1F then quokka"
    ]

    ArchiveWorld.session!(ctx.world, contents)

    for {query, expected} <- [{"raft", ["raft"]}, {"running", ["runs"]}, {"quokka", ["quokka"]}] do
      assert [hit] = search(ctx.credential, :turns, %{"query" => query}), query
      assert highlighted(hit) == expected, query
      refute hit["snippet"] =~ ~r/[\x1E\x1F]/, query
    end
  end

  test "a match outside the content names its field and highlights nothing", ctx do
    ArchiveWorld.session!(ctx.world, [
      Archive.turn(1, "ran it", %{"tool_name" => "Terraform"}),
      Archive.turn(2, "wrote it", %{"files_touched" => ["infra/kestrel.tf"]})
    ])

    for {query, field} <- [{"terraform", "tool_name"}, {"kestrel", "files_touched"}] do
      assert [%{"spans" => [], "matched_in" => ^field, "match_field" => ^field}] =
               search(ctx.credential, :turns, %{"query" => query})
    end
  end

  test "file, repository, branch and outcome filters restrict turn hits", ctx do
    %{turn_ids: [wanted]} =
      ArchiveWorld.session!(
        ctx.world,
        [Archive.turn(1, "marker", %{"files_touched" => ["lib/wanted.ex"]})],
        %{"git_branch" => "feature/a", "outcome" => "failed"}
      )

    other = ArchiveWorld.new(user: ctx.world.user, project_id: ctx.world.project_id)

    ArchiveWorld.session!(other, ["marker"], %{"git_branch" => "main", "outcome" => "succeeded"})

    for filter <- [
          %{"file_path" => "lib/wanted.ex"},
          %{"repository_slug" => ctx.world.repository},
          %{"branch" => "feature/a"},
          %{"outcome" => "failed"}
        ] do
      hits = search(ctx.credential, :turns, Map.put(filter, "query", "marker"))
      assert Enum.map(hits, & &1["turn_id"]) == [wanted], inspect(filter)
    end

    assert length(search(ctx.credential, :turns, %{"query" => "marker"})) == 2
  end

  test "a session hit counts its matching turns and unions the files of all turns", ctx do
    %{id: id} =
      ArchiveWorld.session!(ctx.world, [
        Archive.turn(1, "osprey one"),
        Archive.turn(2, "osprey two", %{"files_touched" => ["a.ex", "b.ex"]}),
        Archive.turn(3, "unrelated", %{"files_touched" => ["b.ex", "c.ex", "d.ex"]})
      ])

    assert [%{"session_id" => ^id, "matching_turns" => 2, "files_touched" => files}] =
             search(ctx.credential, :sessions, %{"query" => "osprey"})

    assert files == ["a.ex", "b.ex", "c.ex", "d.ex"]
  end

  test "memory search and list show only current, live revisions of live notes", ctx do
    note = fn opts -> ArchiveWorld.note!(ctx.world, Keyword.put_new(opts, :body, "heron fact")) end
    approved = note.(disposition: "approved")
    proposed = note.([])
    note.(disposition: "rejected")
    note.(state: "archived")
    note.(state: "superseded")
    # A stale revision of a live note must not surface in place of the current one.
    ArchiveWorld.revision!(ctx.world, approved.note_id, body: "heron stale", disposition: "superseded")

    expected = Enum.sort([approved.revision_id, proposed.revision_id])
    found = search(ctx.credential, :memories, %{"query" => "heron"})
    assert found |> Enum.map(& &1["revision_id"]) |> Enum.sort() == expected

    assert {:ok, listed} = Lifecycle.list(ArchiveWorld.member(ctx.world))
    assert listed |> Enum.map(& &1["revision_id"]) |> Enum.sort() == expected
  end
end
