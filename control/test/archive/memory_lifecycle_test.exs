defmodule SymmetryControl.Archive.MemoryLifecycleTest do
  use SymmetryControl.DataCase

  alias SymmetryControl.Archive.Dreaming.Lifecycle
  alias SymmetryControl.ArchiveWorld

  setup do
    world = ArchiveWorld.new()
    {:ok, world: world, member: ArchiveWorld.member(world)}
  end

  defp revision(id), do: row!("memory_revisions", id: id)
  defp note(id), do: row!("memory_notes", id: id)

  test "approval verifies the revision, makes it current and reactivates the note", ctx do
    %{note_id: note_id, revision_id: current} =
      ArchiveWorld.note!(ctx.world, state: "proposed_conflict", disposition: "approved")

    proposal = ArchiveWorld.revision!(ctx.world, note_id)

    assert {:ok, %{"state" => "active"}} = Lifecycle.approve(ctx.member, proposal)
    assert %{human_verified: true, disposition: "approved"} = revision(proposal)
    assert %{current_revision_id: ^proposal, state: "active"} = note(note_id)
    assert revision(current).disposition == "superseded"
  end

  test "an edit becomes the current, human-authored revision", ctx do
    %{note_id: note_id} = ArchiveWorld.note!(ctx.world)

    assert {:ok, %{"revision" => 2, "revision_id" => id}} =
             Lifecycle.edit(ctx.member, note_id, %{"title" => "Fixed", "body_markdown" => "b"})

    assert %{authored_by_kind: "human", human_verified: true, title: "Fixed"} = revision(id)
    assert note(note_id).current_revision_id == id
  end

  test "rejecting a pending proposal keeps the note; rejecting the current revision archives it",
       ctx do
    %{note_id: note_id, revision_id: current} =
      ArchiveWorld.note!(ctx.world, state: "proposed_conflict")

    proposal = ArchiveWorld.revision!(ctx.world, note_id)

    assert {:ok, %{"state" => "active"}} = Lifecycle.reject(ctx.member, proposal)
    assert revision(proposal).disposition == "rejected"
    assert Lifecycle.approve(ctx.member, proposal) == {:error, :revision_rejected}

    assert {:ok, %{"state" => "archived"}} = Lifecycle.reject(ctx.member, current)
  end

  test "the list shows a current revision only while recall can return it", ctx do
    %{note_id: visible} = ArchiveWorld.note!(ctx.world, disposition: "approved")
    ArchiveWorld.note!(ctx.world, disposition: "superseded")

    assert {:ok, [%{"note_id" => ^visible}]} = Lifecycle.list(ctx.member)
  end
end
