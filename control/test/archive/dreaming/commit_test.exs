defmodule SymmetryControl.Archive.Dreaming.CommitTest do
  # async: false because the Dream config is application env.
  use SymmetryControl.DataCase, async: false

  alias SymmetryControl.Archive.Dreaming
  alias SymmetryControl.ArchiveWorld

  setup do
    ArchiveWorld.dream_env()
    world = ArchiveWorld.new()
    %{turn_ids: [turn_id]} = ArchiveWorld.session!(world, ["the archive is append-only"])
    {:ok, claim} = Dreaming.claim(world.project_id, owner: "w")
    {:ok, world: world, claim: claim, turn_id: turn_id}
  end

  defp proposal(ctx, slug \\ "note", excerpt \\ "append-only"), do: ArchiveWorld.proposal(ctx.claim, slug, excerpt)

  defp revisions(ctx), do: count("memory_revisions", project_id: ctx.world.project_id)

  test "commit publishes a cited revision, marks turns and finishes claim and attempt", ctx do
    assert {:ok, %{"notes" => [%{"state" => "active", "revision_id" => id}]}} =
             ArchiveWorld.commit(ctx.claim, proposal(ctx))

    assert %{authored_by_kind: "dream_worker", disposition: "proposed", title: "Title note"} =
             row!("memory_revisions", id: id)

    assert %{excerpt: "append-only", turn_id: turn_id} = row!("memory_citations", revision_id: id)
    assert turn_id == ctx.turn_id
    assert [%{turn_id: ^turn_id}] = rows("memory_revision_inputs", revision_id: id)
    assert row!("collected_turns", id: turn_id).dream_committed_at
    assert row!("dream_batch_claims", id: ctx.claim.claim_id).state == "succeeded"
    assert row!("dream_claim_attempts", claim_attempt_id: ctx.claim.attempt_id).finished_at
  end

  test "uncited or non-verbatim output writes nothing and leaves the claim held", ctx do
    for {excerpt, reason} <- [{nil, :zero_citation}, {"mutable", :invalid_citation}] do
      proposal = ArchiveWorld.proposal(ctx.claim, "note", excerpt)
      assert ArchiveWorld.commit(ctx.claim, proposal) == {:error, reason}
    end

    assert revisions(ctx) == 0
    assert row!("dream_batch_claims", id: ctx.claim.claim_id).state == "claimed"
  end

  test "only the current owner and attempt may commit", ctx do
    for stale <- [%{ctx.claim | owner: "other"}, %{ctx.claim | attempt_id: Ecto.UUID.generate()}] do
      assert ArchiveWorld.commit(stale, proposal(ctx)) == {:error, :stale_claim}
    end

    assert revisions(ctx) == 0
  end

  test "quarantined inputs publish nothing", ctx do
    proposal = proposal(ctx)
    {:ok, _} = ArchiveWorld.quarantine(ctx.world, [ctx.turn_id])

    assert ArchiveWorld.commit(ctx.claim, proposal) == {:error, :quarantined_input}
    assert revisions(ctx) == 0
  end

  test "output against a human-verified note waits as a conflict; newer output supersedes it",
       ctx do
    %{note_id: note_id, revision_id: human} =
      ArchiveWorld.note!(ctx.world, slug: "note", author: "human", disposition: "approved")

    assert {:ok, %{"notes" => [%{"state" => "proposed_conflict"}]}} =
             ArchiveWorld.commit(ctx.claim, proposal(ctx))

    assert row!("memory_notes", id: note_id).current_revision_id == human
  end

  test "a newer proposal supersedes the current proposed one", ctx do
    %{note_id: note_id, revision_id: previous} = ArchiveWorld.note!(ctx.world, slug: "note")

    {:ok, %{"notes" => [%{"revision_id" => id}]}} = ArchiveWorld.commit(ctx.claim, proposal(ctx))

    assert row!("memory_notes", id: note_id).current_revision_id == id
    assert row!("memory_revisions", id: previous).disposition == "superseded"
  end

  test "an archived note is never revived", ctx do
    %{note_id: note_id} = ArchiveWorld.note!(ctx.world, slug: "note", state: "archived")

    assert {:ok, %{"notes" => [%{"state" => "archived"}]}} =
             ArchiveWorld.commit(ctx.claim, proposal(ctx))

    assert row!("memory_notes", id: note_id).state == "archived"
  end
end
