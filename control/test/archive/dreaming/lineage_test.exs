defmodule SymmetryControl.Archive.Dreaming.LineageTest do
  # async: false because the Dream config is application env.
  use SymmetryControl.DataCase, async: false

  alias SymmetryControl.Archive.Dreaming
  alias SymmetryControl.Archive.Dreaming.Lifecycle
  alias SymmetryControl.ArchiveWorld

  setup do
    ArchiveWorld.dream_env()
    {:ok, world: ArchiveWorld.new()}
  end

  defp dream!(world, content, slug) do
    %{turn_ids: [turn_id]} = ArchiveWorld.session!(world, [content])
    {:ok, claim} = Dreaming.claim(world.project_id, owner: "w")
    {:ok, %{"notes" => [note]}} = ArchiveWorld.commit(claim, ArchiveWorld.proposal(claim, slug, content))
    Map.merge(note, %{"source" => turn_id, "claim" => claim})
  end

  defp inputs(revision_id),
    do: "memory_revision_inputs" |> rows(revision_id: revision_id) |> Enum.map(& &1.turn_id) |> Enum.sort()

  test "lineage inputs are not marked as consumed by the run that inherits them", %{world: world} do
    # The note's source belongs to a still-active session, so it is lineage but never gathered.
    %{turn_ids: [source]} =
      ArchiveWorld.session!(world, ["cited"], %{"outcome" => "active"})

    ArchiveWorld.note!(world, inputs: [source])
    dream!(world, "fresh fact", "next")

    assert row!("collected_turns", id: source).dream_committed_at == nil
  end

  test "quarantining a source blanks every revision that descends from it", %{world: world} do
    first = dream!(world, "root fact", "first")
    # The second run is oriented by the first note, so it inherits that note's sources.
    second = dream!(world, "later fact", "second")

    assert first["source"] in second["claim"].prompt["transitive_turn_ids"]
    both = Enum.sort([first["source"], second["source"]])
    assert inputs(second["revision_id"]) == both

    # A title-only human edit keeps the lineage and the citations.
    {:ok, %{"revision_id" => edited}} =
      Lifecycle.edit(ArchiveWorld.member(world), second["note_id"], %{"title" => "Renamed"})

    assert inputs(edited) == both

    {:ok, %{"redacted_revisions" => redacted}} = ArchiveWorld.quarantine(world, [first["source"]])

    descendants = [first["revision_id"], second["revision_id"], edited]
    assert Enum.sort(redacted) == Enum.sort(descendants)

    for id <- descendants do
      assert %{is_quarantined: true, title: "", summary_line: "", body_markdown: ""} =
               row!("memory_revisions", id: id)

      for citation <- rows("memory_citations", revision_id: id) do
        assert %{is_quarantined: true, excerpt: ""} = citation
      end
    end

    assert count("memory_citations", revision_id: edited) == 1
  end
end
